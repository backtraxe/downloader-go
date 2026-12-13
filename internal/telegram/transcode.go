package telegram

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/backtraxe/downloader-go/internal/media"
)

// Bot API 与预览处理相关阈值，与 Python 版 telegram/upload.py 一致。
const (
	// maxUploadBytes 是官方 Bot API 的单文件上限。
	maxUploadBytes = 50 << 20
	// maxPhotoBytes 是 Telegram photo 的上限，超过改按 document 发送。
	maxPhotoBytes = 10 << 20
	// videoSplitTargetBytes 是大视频时间片的目标体积（45MiB，给封装留余量）。
	videoSplitTargetBytes = 45 << 20
	// videoSplitMaxDepth 限制超限片段递归细分的次数。
	videoSplitMaxDepth = 3
	// maxPhotoDimSum 是照片宽高像素和的预览上限，超出先等比缩小。
	maxPhotoDimSum = 10000
	// maxPhotoAspectRatio 是 Telegram 照片的宽高比上限（长边/短边）。
	maxPhotoAspectRatio = 20
	// maxPhotoCompressRounds 是大图逐轮缩放的上限。
	maxPhotoCompressRounds = 8
	// photoScaleFactor 是每轮缩放比例。
	photoScaleFactor = 0.85
	// ffmpegProgressLogInterval 限制视频切分进度日志频率。
	ffmpegProgressLogInterval = 5 * time.Second
)

// jpegQualities 是 ffmpeg 的 JPEG 质量阶梯（值越小质量越高）。
var jpegQualities = []string{"2", "4", "6"}

// Runner 执行外部命令并返回 stdout/stderr。测试注入假实现即可离线运行。
type Runner func(ctx context.Context, name string, args ...string) (stdout, stderr []byte, err error)

// PreparePhoto 在需要时把照片转成 Telegram 可接受的 JPEG 预览。
//
// 判断依据是文件头而不是扩展名：小红书等站点常把 WebP/HEIC 原图保存成
// .jpg，按扩展名放行会在 sendMediaGroup 里触发 IMAGE_PROCESS_FAILED。
// JPEG/PNG 原样发送；WebP、HEIC/HEIF、AVIF、无法识别或无法读取尺寸的
// 图片，以及体积 >10MB、宽高和 >10000 的图片，交给 ffmpeg 转成 JPEG。
// 宽高比超过 Telegram 上限 20 时等比缩放无法修复，直接按文件发送。
// ffmpeg 缺失、执行失败或压缩后仍超标时返回原始路径且 asDocument=true，
// 由调用方降级为文件发送；这种情况不返回 error。
//
// 返回的 prepared 与 path 不同时是临时产物，由调用方负责删除。
func (u *Uploader) PreparePhoto(ctx context.Context, path string) (prepared string, asDocument bool, err error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", false, fmt.Errorf("telegram: stat %s: %w", path, err)
	}

	format := media.DetectImageFormat(path)
	slog.InfoContext(ctx, "识别图片格式", "path", path, "format", format)
	unsupported := format != media.ImageFormatJPEG && format != media.ImageFormatPNG
	width, height, dimsKnown := photoDimensions(path)
	// JPEG/PNG 也可能损坏或使用 Go 无法解码的变体；读不出尺寸时交给
	// ffmpeg 验证，避免把坏图直接塞进相册。
	if !unsupported && !dimsKnown {
		unsupported = true
	}

	oversized := info.Size() > maxPhotoBytes
	if dimsKnown {
		if width+height > maxPhotoDimSum || exceedsAspectRatio(width, height) {
			oversized = true
		}
	}
	if !unsupported && !oversized {
		return path, false, nil
	}
	// 长图等比缩放后宽高比不变，无法满足 Telegram 限制，按文件发送。
	if dimsKnown && exceedsAspectRatio(width, height) {
		slog.WarnContext(ctx, "图片宽高比超限，按文件发送",
			"path", path, "width", width, "height", height)
		return path, true, nil
	}

	out, ok := u.compressPhoto(ctx, path, format, width, height, dimsKnown)
	if !ok {
		return path, true, nil
	}
	return out, false, nil
}

// exceedsAspectRatio 判断长边/短边是否超过 Telegram 照片上限。
func exceedsAspectRatio(width, height int) bool {
	if width <= 0 || height <= 0 {
		return false
	}
	if width < height {
		width, height = height, width
	}
	return width > maxPhotoAspectRatio*height
}

// compressPhoto 执行格式转换或大图缩放/质量阶梯。
//
// HEIC/AVIF 先经 libheif 的 heif-convert 正确装配图块，WebP 等其余格式
// 由 ffmpeg 导出单帧 JPEG，再重新量尺寸；其余情况直接按体积与宽高和做
// 缩放/质量阶梯。返回 ok=false 表示所需外部工具不可用、失败或仍超限。
func (u *Uploader) compressPhoto(ctx context.Context, path string, format media.ImageFormat, width, height int, dimsKnown bool) (string, bool) {
	started := time.Now()
	inputSize := int64(0)
	if info, statErr := os.Stat(path); statErr == nil {
		inputSize = info.Size()
	}
	slog.InfoContext(ctx, "开始处理图片",
		"path", path, "format", format, "size", inputSize,
		"width", width, "height", height)

	convert := format != media.ImageFormatJPEG && format != media.ImageFormatPNG
	failureReason := "转换后的尺寸或体积仍不符合 Telegram 限制"
	success := false
	defer func() {
		cost := time.Since(started).Round(time.Millisecond)
		if success {
			slog.InfoContext(ctx, "图片处理完成", "path", path, "cost", cost)
			return
		}
		slog.WarnContext(ctx, "图片转码失败，按文件发送",
			"path", path, "reason", failureReason, "cost", cost)
	}()

	out, err := u.workFile(path, ".jpg")
	if err != nil {
		failureReason = err.Error()
		return "", false
	}
	defer func() {
		if !success {
			_ = os.Remove(out)
		}
	}()
	base := []string{"-hide_banner", "-loglevel", "error", "-y", "-i", path, "-frames:v", "1"}

	if convert {
		if format == media.ImageFormatHEIC || format == media.ImageFormatAVIF {
			// 分块 HEIF 需要 libheif 组装主图；ffmpeg 单帧取某个 hvc1
			// 图像项会产生局部预览，不能作为正确回退路径。
			if err := u.runHEIFConvert(ctx, path, out); err != nil {
				failureReason = err.Error()
				return "", false
			}
		} else {
			args := append(append([]string{}, base...), "-q:v", "2", out)
			if err := u.runFFmpeg(ctx, args); err != nil {
				failureReason = err.Error()
				return "", false
			}
		}
		// JPEG 产物也要重新量尺寸：宽幅全景可能体积达标但宽高和超限，
		// 极端长图也可能仍超过 Telegram 的宽高比限制。
		if convertedW, convertedH, known := photoDimensions(out); known {
			slog.InfoContext(ctx, "图片转换结果尺寸",
				"path", out, "width", convertedW, "height", convertedH)
			if exceedsAspectRatio(convertedW, convertedH) {
				failureReason = "转换后的宽高比仍超出 Telegram 限制"
				return "", false
			}
			width, height, dimsKnown = convertedW, convertedH, true
		}
		if sizeAtMost(out, maxPhotoBytes) && (!dimsKnown || width+height <= maxPhotoDimSum) {
			success = true
			return out, true
		}

		// 如果第一轮转换后的 JPEG 仍超标，接下来必须以这份完整 JPEG 为输入。
		// 否则 ffmpeg 会再次从原始 HEIF 选出一个 hvc1 图块，覆盖正确的产物。
		base = []string{"-hide_banner", "-loglevel", "error", "-y", "-i", out, "-frames:v", "1"}
	}

	canScale := dimsKnown && width+height > maxPhotoDimSum
	curW, curH := width, height
	if canScale {
		scale := float64(maxPhotoDimSum) / float64(width+height)
		curW = maxInt(1, int(float64(width)*scale))
		curH = maxInt(1, int(float64(height)*scale))
	}
	rounds := 1
	if canScale {
		rounds = maxPhotoCompressRounds
	}
	for round := 0; round < rounds; round++ {
		for _, quality := range jpegQualities {
			args := append([]string{}, base...)
			if canScale {
				// 某些 HEIC 会让 ffmpeg 自动插入旋转滤镜；再叠加简单 -vf
				// 会让 MJPEG 输出报 simple/complex filtering 冲突。所有滤镜统一
				// 放在同一个 filter_complex 中，自动旋转才能与缩放兼容。
				args = append(args,
					"-filter_complex", fmt.Sprintf("[0:v]scale=%d:%d[out]", curW, curH),
					"-map", "[out]",
				)
			}
			args = append(args, "-q:v", quality, out)
			if err := u.runFFmpeg(ctx, args); err != nil {
				failureReason = err.Error()
				return "", false
			}
			if sizeAtMost(out, maxPhotoBytes) {
				success = true
				return out, true
			}
		}
		if !canScale {
			break
		}
		curW = maxInt(1, int(float64(curW)*photoScaleFactor))
		curH = maxInt(1, int(float64(curH)*photoScaleFactor))
	}
	return "", false
}

// SplitVideo 按 45MiB 目标体积把大视频切成可播放的时间片。
//
// 先用 ffprobe 读取时长，按文件体积估算每片秒数；ffmpeg 使用流复制
// （不压缩）和 segment muxer 在关键帧处切分。每个产物都会检查大小，
// 超过 Telegram 50MiB 限制的片段会用更短时长继续细分。
func (u *Uploader) SplitVideo(ctx context.Context, path string, targetBytes int64) (segments []string, retErr error) {
	started := time.Now()
	if targetBytes <= 0 {
		targetBytes = videoSplitTargetBytes
	}
	inputSize := int64(0)
	if info, statErr := os.Stat(path); statErr == nil {
		inputSize = info.Size()
	}
	slog.InfoContext(ctx, "开始切分视频",
		"path", path, "size", inputSize, "target", targetBytes)
	success := false
	defer func() {
		cost := time.Since(started).Round(time.Millisecond)
		if retErr != nil {
			slog.WarnContext(ctx, "视频切分失败", "path", path, "error", retErr, "cost", cost)
			return
		}
		if success {
			slog.InfoContext(ctx, "视频切分完成",
				"path", path, "segments", len(segments), "cost", cost)
		}
	}()

	segments, retErr = u.splitVideo(ctx, path, targetBytes, 0)
	success = retErr == nil
	return segments, retErr
}

// probeDuration 用 ffprobe 读取媒体时长。
func (u *Uploader) probeDuration(ctx context.Context, path string) (time.Duration, error) {
	probe := u.FFprobe
	if probe == "" {
		probe = "ffprobe"
	}
	stdout, stderr, err := u.run(ctx, probe,
		"-v", "error",
		"-show_entries", "format=duration",
		"-of", "default=nw=1:nk=1",
		path,
	)
	if err != nil {
		return 0, fmt.Errorf("telegram: ffprobe %s: %w%s", path, err, stderrSuffix(stderr))
	}
	seconds, err := strconv.ParseFloat(strings.TrimSpace(string(stdout)), 64)
	if err != nil || seconds <= 0 {
		return 0, fmt.Errorf("telegram: ffprobe %s: invalid duration %q", path, strings.TrimSpace(string(stdout)))
	}
	return time.Duration(seconds * float64(time.Second)), nil
}

type segmentRange struct {
	start time.Duration
	end   time.Duration
}

// segmentRanges 按成片实际时长计算累计时间范围；任一片探测失败返回 nil。
func (u *Uploader) segmentRanges(ctx context.Context, segments []string) []segmentRange {
	ranges := make([]segmentRange, len(segments))
	var start time.Duration
	for i, segment := range segments {
		duration, err := u.probeDuration(ctx, segment)
		if err != nil {
			return nil
		}
		ranges[i] = segmentRange{start: start, end: start + duration}
		start += duration
	}
	return ranges
}

// splitVideo 执行一次时间片切分，并递归细分超过 50MiB 的产物。
func (u *Uploader) splitVideo(ctx context.Context, path string, targetBytes int64, depth int) ([]string, error) {
	if targetBytes <= 0 {
		targetBytes = videoSplitTargetBytes
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("telegram: stat %s: %w", path, err)
	}
	if info.Size() == 0 {
		return nil, fmt.Errorf("telegram: 视频为空: %s", path)
	}

	totalDuration, err := u.probeDuration(ctx, path)
	if err != nil {
		return nil, err
	}
	duration := totalDuration.Seconds()
	segmentSeconds := float64(targetBytes) * duration / float64(info.Size())
	if segmentSeconds < 0.05 {
		segmentSeconds = 0.05
	}
	slog.InfoContext(ctx, "视频切分参数",
		"path", path, "duration", totalDuration, "size", info.Size(),
		"segment_seconds", segmentSeconds, "depth", depth)

	// workFile 使用固定安全前缀，避免源文件名中的 []、*、? 被
	// filepath.Glob 当成元字符，导致片段枚举或清理失败。
	placeholder, err := u.workFile("", ".mp4")
	if err != nil {
		return nil, err
	}
	pattern := strings.TrimSuffix(placeholder, filepath.Ext(placeholder)) + "_%03d.mp4"
	globPattern := strings.TrimSuffix(pattern, "%03d.mp4") + "*.mp4"
	reporter := &ffmpegProgressReporter{
		ctx: ctx, path: path, total: totalDuration, last: time.Now(),
	}
	args := []string{
		"-hide_banner", "-loglevel", "error", "-nostats",
		"-progress", "pipe:1",
		"-y",
		"-i", path,
		"-map", "0:v:0", "-map", "0:a:0?",
		"-c", "copy",
		"-f", "segment",
		"-segment_time", strconv.FormatFloat(segmentSeconds, 'f', 3, 64),
		"-reset_timestamps", "1",
		pattern,
	}
	if err := u.runFFmpegWithProgress(ctx, args, totalDuration, reporter.report); err != nil {
		cleanupSplitFiles(globPattern, nil)
		return nil, err
	}

	matches, err := filepath.Glob(globPattern)
	if err != nil {
		return nil, fmt.Errorf("telegram: 枚举切分产物: %w", err)
	}
	sort.Strings(matches)
	segments := make([]string, 0, len(matches))
	for _, match := range matches {
		segmentInfo, statErr := os.Stat(match)
		if statErr == nil && segmentInfo.Size() > 0 {
			segments = append(segments, match)
			continue
		}
		_ = os.Remove(match)
	}
	if len(segments) == 0 {
		return nil, errors.New("telegram: ffmpeg 未生成视频片段")
	}

	final := make([]string, 0, len(segments))
	cleanup := func() {
		cleanupSplitFiles(globPattern, final)
	}
	for _, segment := range segments {
		segmentInfo, statErr := os.Stat(segment)
		if statErr != nil {
			cleanup()
			return nil, fmt.Errorf("telegram: stat 切分片段 %s: %w", segment, statErr)
		}
		if segmentInfo.Size() <= maxUploadBytes {
			final = append(final, segment)
			continue
		}
		if depth >= videoSplitMaxDepth {
			cleanup()
			return nil, fmt.Errorf("telegram: 切分片段 %s 仍超过 %d 字节", segment, maxUploadBytes)
		}
		slog.InfoContext(ctx, "片段超过大小限制，继续细分",
			"path", segment, "size", segmentInfo.Size(), "depth", depth+1)
		sub, err := u.splitVideo(ctx, segment, targetBytes/2, depth+1)
		if err != nil {
			cleanup()
			return nil, err
		}
		_ = os.Remove(segment)
		final = append(final, sub...)
	}
	return final, nil
}

// cleanupSplitFiles 清理切分产物；final 中的文件也属于本轮临时产物。
func cleanupSplitFiles(globPattern string, final []string) {
	matches, _ := filepath.Glob(globPattern)
	for _, path := range matches {
		_ = os.Remove(path)
	}
	for _, path := range final {
		_ = os.Remove(path)
	}
}

// run 执行外部命令；Run 为空时用 exec.CommandContext。
func (u *Uploader) run(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
	if u.Run != nil {
		return u.Run(ctx, name, args...)
	}
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

// runFFmpeg 以配置的 ffmpeg 路径（默认 "ffmpeg"）执行命令。
func (u *Uploader) runFFmpeg(ctx context.Context, args []string) error {
	ffmpeg := u.FFmpeg
	if ffmpeg == "" {
		ffmpeg = "ffmpeg"
	}
	_, stderr, err := u.run(ctx, ffmpeg, args...)
	if err != nil {
		return fmt.Errorf("telegram: ffmpeg: %w%s", err, stderrSuffix(stderr))
	}
	return nil
}

// ffmpegProgress 是 -progress pipe:1 输出的一帧进度。
type ffmpegProgress struct {
	OutTime time.Duration
	Percent float64
	Size    int64
	Speed   string
	End     bool
}

// ffmpegProgressReporter 按固定间隔输出切分进度，避免刷屏。
type ffmpegProgressReporter struct {
	ctx   context.Context
	path  string
	total time.Duration
	last  time.Time
}

func (r *ffmpegProgressReporter) report(p ffmpegProgress) {
	if p.End {
		return
	}
	now := time.Now()
	if !r.last.IsZero() && now.Sub(r.last) < ffmpegProgressLogInterval {
		return
	}
	r.last = now

	attrs := []any{"path", r.path, "out_time", p.OutTime}
	if r.total > 0 {
		attrs = append(attrs, "progress", fmt.Sprintf("%.1f%%", p.Percent))
	}
	if p.Speed != "" {
		attrs = append(attrs, "speed", p.Speed)
	}
	if p.Size > 0 {
		attrs = append(attrs, "size", p.Size)
	}
	slog.InfoContext(r.ctx, "视频切分中", attrs...)
}

// runFFmpegWithProgress 执行 ffmpeg，并在生产环境下实时读取 -progress。

// 测试注入 Runner 时仍走同一解析逻辑；生产环境从 stdout 流式读取，避免
// 长视频切分期间没有任何输出。
func (u *Uploader) runFFmpegWithProgress(ctx context.Context, args []string, total time.Duration, onProgress func(ffmpegProgress)) error {
	ffmpeg := u.FFmpeg
	if ffmpeg == "" {
		ffmpeg = "ffmpeg"
	}
	if u.Run != nil {
		stdout, stderr, err := u.run(ctx, ffmpeg, args...)
		parseFFmpegProgress(bytes.NewReader(stdout), total, onProgress)
		if err != nil {
			return fmt.Errorf("telegram: ffmpeg: %w%s", err, stderrSuffix(stderr))
		}
		return nil
	}

	cmd := exec.CommandContext(ctx, ffmpeg, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("telegram: ffmpeg stdout: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("telegram: ffmpeg: %w%s", err, stderrSuffix(stderr.Bytes()))
	}
	parseFFmpegProgress(stdout, total, onProgress)
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("telegram: ffmpeg: %w%s", err, stderrSuffix(stderr.Bytes()))
	}
	return nil
}

// parseFFmpegProgress 解析 -progress pipe:1 的 key=value 块。

// out_time_us/out_time_ms 实际都以微秒表示；部分版本只给 out_time，需额外
// 解析。每遇到 progress= 才回调，保证拿到的是完整的一帧进度。
func parseFFmpegProgress(r io.Reader, total time.Duration, report func(ffmpegProgress)) {
	if r == nil {
		return
	}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	values := make(map[string]string)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		values[key] = value
		if key != "progress" {
			continue
		}

		p := ffmpegProgress{
			OutTime: parseFFmpegOutTime(values),
			Speed:   values["speed"],
			End:     value == "end",
		}
		if size, err := strconv.ParseInt(values["total_size"], 10, 64); err == nil {
			p.Size = size
		}
		if total > 0 {
			p.Percent = float64(p.OutTime) / float64(total) * 100
			if p.Percent < 0 {
				p.Percent = 0
			} else if p.Percent > 100 {
				p.Percent = 100
			}
		}
		if report != nil {
			report(p)
		}
		values = make(map[string]string)
	}
}

func parseFFmpegOutTime(values map[string]string) time.Duration {
	for _, key := range []string{"out_time_us", "out_time_ms"} {
		if raw := values[key]; raw != "" {
			if micros, err := strconv.ParseInt(raw, 10, 64); err == nil {
				return time.Duration(micros) * time.Microsecond
			}
		}
	}
	if raw := values["out_time"]; raw != "" {
		if d, ok := parseClockDuration(raw); ok {
			return d
		}
	}
	return 0
}

// parseClockDuration 解析 ffmpeg 的 HH:MM:SS[.fraction] 时间戳。
func parseClockDuration(raw string) (time.Duration, bool) {
	parts := strings.Split(raw, ":")
	if len(parts) != 3 {
		return 0, false
	}
	hours, errH := strconv.ParseInt(parts[0], 10, 64)
	minutes, errM := strconv.ParseInt(parts[1], 10, 64)
	secParts := strings.SplitN(parts[2], ".", 2)
	seconds, errS := strconv.ParseInt(secParts[0], 10, 64)
	if errH != nil || errM != nil || errS != nil {
		return 0, false
	}
	var nanos int64
	if len(secParts) == 2 {
		fraction := secParts[1]
		if len(fraction) > 9 {
			fraction = fraction[:9]
		}
		for len(fraction) < 9 {
			fraction += "0"
		}
		nanos, _ = strconv.ParseInt(fraction, 10, 64)
	}
	return time.Duration(hours)*time.Hour +
		time.Duration(minutes)*time.Minute +
		time.Duration(seconds)*time.Second +
		time.Duration(nanos)*time.Nanosecond, true
}

func (u *Uploader) runHEIFConvert(ctx context.Context, path, out string) (retErr error) {
	started := time.Now()
	success := false
	defer func() {
		cost := time.Since(started).Round(time.Millisecond)
		if retErr != nil {
			slog.WarnContext(ctx, "libheif 转换失败", "path", path, "error", retErr, "cost", cost)
			return
		}
		if success {
			slog.InfoContext(ctx, "libheif 转换完成", "path", path, "cost", cost)
		}
	}()

	tool := u.HEIFConvert
	if tool == "" {
		tool = "heif-convert"
	}
	slog.InfoContext(ctx, "使用 libheif 转换图片", "path", path, "tool", tool)
	args := []string{"-q", "90", path, out}
	_, stderr, err := u.run(ctx, tool, args...)
	if err != nil {
		message := string(stderr)
		childBoxLimit := strings.Contains(message, "Security limit exceeded") &&
			strings.Contains(message, "Maximum number of child boxes") &&
			strings.Contains(message, "'ipco'")
		if !childBoxLimit {
			return fmt.Errorf("telegram: heif-convert: %w%s", err, stderrSuffix(stderr))
		}
		slog.WarnContext(ctx, "HEIF 属性子盒超过 libheif 默认限制，关闭安全限制重试", "path", path, "tool", tool)
		_, stderr, err = u.run(ctx, tool, append([]string{"--disable-limits"}, args...)...)
		if err != nil {
			return fmt.Errorf("telegram: heif-convert: %w%s", err, stderrSuffix(stderr))
		}
	}
	success = true
	return nil
}

// workFile 在 WorkDir 生成一个该来源文件专属的输出名。
//
// WorkDir 为空时落在系统临时目录；用 CreateTemp 占位后删除，交给
// ffmpeg 创建，避免覆盖同名源文件。
func (u *Uploader) workFile(src, ext string) (string, error) {
	dir := u.WorkDir
	if dir == "" {
		dir = os.TempDir()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("telegram: create work dir %s: %w", dir, err)
	}
	stem := strings.TrimSuffix(filepath.Base(src), filepath.Ext(src))
	if stem == "" {
		stem = "media"
	}
	f, err := os.CreateTemp(dir, stem+"-*"+ext)
	if err != nil {
		return "", fmt.Errorf("telegram: allocate output in %s: %w", dir, err)
	}
	name := f.Name()
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("telegram: close placeholder %s: %w", name, err)
	}
	if err := os.Remove(name); err != nil {
		return "", fmt.Errorf("telegram: remove placeholder %s: %w", name, err)
	}
	return name, nil
}

// photoDimensions 读取图片宽高；格式不支持或读取失败时 known=false。
func photoDimensions(path string) (width, height int, known bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, false
	}
	defer f.Close()
	return media.DecodeDimensions(f)
}

// sizeAtMost 判断文件存在且不超过 limit。
func sizeAtMost(path string, limit int64) bool {
	info, err := os.Stat(path)
	return err == nil && info.Size() > 0 && info.Size() <= limit
}

// stderrSuffix 把 stderr 尾部拼进错误信息，便于诊断 ffmpeg 失败原因。
func stderrSuffix(stderr []byte) string {
	msg := strings.TrimSpace(string(stderr))
	if msg == "" {
		return ""
	}
	if len(msg) > 512 {
		msg = msg[len(msg)-512:]
	}
	return ": " + msg
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
