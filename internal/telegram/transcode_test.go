package telegram

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/backtraxe/downloader-go/internal/logging"
)

// recordingRunner 记录调用并按约定造出 ffmpeg 的输出文件。
func recordingRunner(t *testing.T, calls *[][]string) Runner {
	t.Helper()
	return func(_ context.Context, name string, args ...string) ([]byte, []byte, error) {
		*calls = append(*calls, append([]string{name}, args...))
		if name == "ffprobe" {
			return []byte("10.0\n"), nil, nil
		}
		out := args[len(args)-1]
		if err := os.WriteFile(out, []byte("out"), 0o600); err != nil {
			return nil, nil, err
		}
		return nil, nil, nil
	}
}

func joinCall(call []string) string { return strings.Join(call, " ") }

// writeTestJPEG 写出一个可被 image.DecodeConfig 识别的真实 JPEG，
// 避免测试数据因文件头无法识别而被当成需要转码的图片。
func writeTestJPEG(t *testing.T, path string, width, height int) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := jpeg.Encode(f, image.NewRGBA(image.Rect(0, 0, width, height)), nil); err != nil {
		t.Fatal(err)
	}
}

// heicMagic 是足以被文件头识别为 HEIC 的最小前缀。
func heicMagic() []byte {
	return append([]byte{0x00, 0x00, 0x00, 0x18}, []byte("ftypheic")...)
}

func TestPreparePhotoHEICUsesHEIFConvert(t *testing.T) {
	var logs bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(logging.New(&logs, slog.LevelInfo))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })

	dir := t.TempDir()
	src := filepath.Join(dir, "a.heic")
	if err := os.WriteFile(src, heicMagic(), 0o600); err != nil {
		t.Fatal(err)
	}
	var calls [][]string
	u := &Uploader{FFmpeg: "ffmpeg", WorkDir: t.TempDir(), Run: recordingRunner(t, &calls)}
	got, asDoc, err := u.PreparePhoto(context.Background(), src)
	if err != nil || asDoc || !strings.HasSuffix(got, ".jpg") {
		t.Fatalf("%s %v %v", got, asDoc, err)
	}
	if len(calls) != 1 || calls[0][0] != "heif-convert" || !strings.Contains(joinCall(calls[0]), "-q 90") {
		t.Fatalf("HEIF must be assembled by libheif before JPEG preparation: %v", calls)
	}
	if strings.Contains(joinCall(calls[0]), "-frames:v") {
		t.Fatalf("single-tile ffmpeg decoding must not be used: %v", calls)
	}
	if st, err := os.Stat(got); err != nil || st.Size() == 0 {
		t.Fatalf("output missing: %v", err)
	}
	logText := logs.String()
	for _, want := range []string{"使用 libheif 转换图片", "format=heic", "libheif 转换完成", "cost="} {
		if !strings.Contains(logText, want) {
			t.Fatalf("conversion diagnostics missing %q: %q", want, logText)
		}
	}
}

func TestPreparePhotoHEICRetriesChildBoxLimit(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "many-properties.heic")
	if err := os.WriteFile(src, heicMagic(), 0o600); err != nil {
		t.Fatal(err)
	}
	var calls [][]string
	u := &Uploader{WorkDir: t.TempDir(), Run: func(_ context.Context, name string, args ...string) ([]byte, []byte, error) {
		calls = append(calls, append([]string{name}, args...))
		if len(calls) == 1 {
			return nil, []byte("Could not read HEIF/AVIF file: Memory allocation error: Security limit exceeded: Maximum number of child boxes (100) in 'ipco' box exceeded."), errors.New("exit status 1")
		}
		writeTestJPEG(t, args[len(args)-1], 1200, 800)
		return nil, nil, nil
	}}

	got, asDoc, err := u.PreparePhoto(context.Background(), src)
	if err != nil || asDoc || got == src {
		t.Fatalf("security-limit retry should produce a JPEG: %s %v %v", got, asDoc, err)
	}
	if len(calls) != 2 {
		t.Fatalf("expected one normal conversion and one retry, got %v", calls)
	}
	if strings.Contains(joinCall(calls[0]), "--disable-limits") {
		t.Fatalf("normal conversion must keep libheif security limits: %v", calls[0])
	}
	if !strings.HasPrefix(joinCall(calls[1]), "heif-convert --disable-limits -q 90 ") {
		t.Fatalf("retry must disable libheif limits for the rejected file: %v", calls[1])
	}
}

func TestPreparePhotoHEICRechecksConvertedDimensions(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "wide.heic")
	if err := os.WriteFile(src, heicMagic(), 0o600); err != nil {
		t.Fatal(err)
	}
	var calls [][]string
	call := 0
	u := &Uploader{
		FFmpeg:  "ffmpeg",
		WorkDir: t.TempDir(),
		Run: func(_ context.Context, name string, args ...string) ([]byte, []byte, error) {
			calls = append(calls, append([]string{name}, args...))
			// 首次转换产出宽高和超限但宽高比正常的 JPEG；缩放阶梯再产出小图。
			w, h := 10000, 1000
			if call > 0 {
				w, h = 100, 100
			}
			call++
			out := args[len(args)-1]
			f, err := os.Create(out)
			if err != nil {
				return nil, nil, err
			}
			defer f.Close()
			return nil, nil, jpeg.Encode(f, image.NewRGBA(image.Rect(0, 0, w, h)), nil)
		},
	}
	got, asDoc, err := u.PreparePhoto(context.Background(), src)
	if err != nil || asDoc || !strings.HasSuffix(got, ".jpg") {
		t.Fatalf("%s %v %v", got, asDoc, err)
	}
	if len(calls) < 2 {
		t.Fatalf("converted JPEG dimensions were not re-checked: %v", calls)
	}
	scaling := joinCall(calls[1])
	if !strings.Contains(scaling, "-filter_complex [0:v]scale=") || !strings.Contains(scaling, "-map [out]") {
		t.Fatalf("scaling must use a single complex filtergraph: %v", calls)
	}
	if strings.Contains(scaling, " -vf ") {
		t.Fatalf("simple -vf conflicts with automatic rotation: %v", calls)
	}
	// 已完成 HEIF→JPEG 后，再压缩或缩放必须以完整 JPEG 为输入，不能重新
	// 解码原始 HEIC 并让局部图块覆盖第一份正确产物。
	inputIndex := -1
	for i, arg := range calls[1] {
		if arg == "-i" {
			inputIndex = i + 1
			break
		}
	}
	if inputIndex < 0 || calls[1][inputIndex] != got {
		t.Fatalf("later ffmpeg stage must read the converted JPEG %q: %v", got, calls[1])
	}
}

func TestPreparePhotoNormalUnchanged(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "a.jpg")
	writeTestJPEG(t, src, 100, 100)
	u := &Uploader{WorkDir: t.TempDir(), Run: func(context.Context, string, ...string) ([]byte, []byte, error) {
		t.Fatal("ffmpeg should not run for a small photo")
		return nil, nil, nil
	}}
	got, asDoc, err := u.PreparePhoto(context.Background(), src)
	if err != nil || asDoc || got != src {
		t.Fatalf("%s %v %v", got, asDoc, err)
	}
}

// TestPreparePhotoConvertsWebPDisguisedAsJPEG 验证按文件头而不是扩展名
// 判断格式：小红书等站点会把 WebP 原图存成 .jpg，直接进相册会触发
// IMAGE_PROCESS_FAILED。
func TestPreparePhotoConvertsWebPDisguisedAsJPEG(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "a.jpg")
	webp := append([]byte("RIFF\x00\x00\x00\x00WEBP"), []byte("VP8 ")...)
	if err := os.WriteFile(src, webp, 0o600); err != nil {
		t.Fatal(err)
	}
	var calls [][]string
	u := &Uploader{FFmpeg: "ffmpeg", WorkDir: t.TempDir(), Run: recordingRunner(t, &calls)}
	got, asDoc, err := u.PreparePhoto(context.Background(), src)
	if err != nil || asDoc || got == src {
		t.Fatalf("%s %v %v", got, asDoc, err)
	}
	if len(calls) != 1 || !strings.Contains(joinCall(calls[0]), "-frames:v") {
		t.Fatalf("webp was not converted: %v", calls)
	}
}

func TestPreparePhotoExtremeAspectRatioBecomesDocument(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "long.jpg")
	writeTestJPEG(t, src, 100, 3000)
	u := &Uploader{WorkDir: t.TempDir(), Run: func(context.Context, string, ...string) ([]byte, []byte, error) {
		t.Fatal("ffmpeg should not run when the aspect ratio cannot be fixed by scaling")
		return nil, nil, nil
	}}
	got, asDoc, err := u.PreparePhoto(context.Background(), src)
	if err != nil || !asDoc || got != src {
		t.Fatalf("%s %v %v", got, asDoc, err)
	}
}

func TestPreparePhotoOversizedFallback(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "big.jpg")
	f, err := os.Create(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxPhotoBytes + 1); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	u := &Uploader{FFmpeg: "ffmpeg", WorkDir: t.TempDir(), Run: func(context.Context, string, ...string) ([]byte, []byte, error) {
		return nil, []byte("boom"), errors.New("ffmpeg failed")
	}}
	got, asDoc, err := u.PreparePhoto(context.Background(), src)
	if err != nil || !asDoc || got != src {
		t.Fatalf("%s %v %v", got, asDoc, err)
	}
}

func TestPreparePhotoHEIFConvertFailureDoesNotUseSingleTileFallback(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "a.heic")
	if err := os.WriteFile(src, heicMagic(), 0o600); err != nil {
		t.Fatal(err)
	}
	var calls [][]string
	u := &Uploader{FFmpeg: "ffmpeg", WorkDir: t.TempDir(), Run: func(_ context.Context, name string, args ...string) ([]byte, []byte, error) {
		calls = append(calls, append([]string{name}, args...))
		return nil, []byte("unsupported tile layout"), errors.New("decoder failed")
	}}
	got, asDoc, err := u.PreparePhoto(context.Background(), src)
	if err != nil || !asDoc || got != src {
		t.Fatalf("%s %v %v", got, asDoc, err)
	}
	if len(calls) != 1 || calls[0][0] != "heif-convert" {
		t.Fatalf("must not silently fall back to a partial image: %v", calls)
	}
}

func TestPreparePhotoDowngradeLogsReason(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logging.New(&logs, slog.LevelWarn))
	t.Cleanup(func() { slog.SetDefault(previous) })

	dir := t.TempDir()
	src := filepath.Join(dir, "large.jpg")
	f, err := os.Create(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxPhotoBytes + 1); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	u := &Uploader{FFmpeg: "ffmpeg", WorkDir: t.TempDir(), Run: func(context.Context, string, ...string) ([]byte, []byte, error) {
		return nil, []byte("codec not available"), errors.New("decoder failed")
	}}
	got, asDoc, err := u.PreparePhoto(context.Background(), src)
	if err != nil || !asDoc || got != src {
		t.Fatalf("%s %v %v", got, asDoc, err)
	}
	out := logs.String()
	if !strings.Contains(out, "按文件发送") || !strings.Contains(out, "codec not available") {
		t.Fatalf("missing downgrade reason: %q", out)
	}
}

func splitRunner(t *testing.T, calls *[][]string, sizes []int64) Runner {
	t.Helper()
	return func(_ context.Context, name string, args ...string) ([]byte, []byte, error) {
		*calls = append(*calls, append([]string{name}, args...))
		if name == "ffprobe" {
			return []byte("120.0\n"), nil, nil
		}
		pattern := args[len(args)-1]
		prefix := strings.TrimSuffix(pattern, "%03d.mp4")
		for i, size := range sizes {
			path := fmt.Sprintf("%s%03d.mp4", prefix, i)
			f, err := os.Create(path)
			if err != nil {
				return nil, nil, err
			}
			if err := f.Truncate(size); err != nil {
				f.Close()
				return nil, nil, err
			}
			if err := f.Close(); err != nil {
				return nil, nil, err
			}
		}
		return []byte("progress=end\n"), nil, nil
	}
}

func TestSplitVideoCreatesPlayableSegments(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "[Live] v.mp4")
	f, err := os.Create(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(100 << 20); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	var calls [][]string
	u := &Uploader{
		FFprobe: "ffprobe",
		FFmpeg:  "ffmpeg",
		WorkDir: t.TempDir(),
		Run:     splitRunner(t, &calls, []int64{1 << 20, 1 << 20}),
	}
	segments, err := u.SplitVideo(context.Background(), src, videoSplitTargetBytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(segments) != 2 {
		t.Fatalf("segments=%v", segments)
	}
	if len(calls) != 2 {
		t.Fatalf("calls=%v", calls)
	}
	ffmpeg := joinCall(calls[1])
	for _, want := range []string{"-c copy", "-f segment", "-segment_time", "-reset_timestamps 1"} {
		if !strings.Contains(ffmpeg, want) {
			t.Fatalf("ffmpeg args %q missing %q", ffmpeg, want)
		}
	}
	if strings.Contains(ffmpeg, "libx264") || strings.Contains(ffmpeg, "-b:v") {
		t.Fatalf("split must not re-encode: %s", ffmpeg)
	}
}

func TestSplitVideoReSplitsOversizedSegment(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "v.mp4")
	f, err := os.Create(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(100 << 20); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	ffmpegCalls := 0
	u := &Uploader{
		FFprobe: "ffprobe",
		FFmpeg:  "ffmpeg",
		WorkDir: t.TempDir(),
		Run: func(_ context.Context, name string, args ...string) ([]byte, []byte, error) {
			if name == "ffprobe" {
				return []byte("120.0\n"), nil, nil
			}
			ffmpegCalls++
			pattern := args[len(args)-1]
			prefix := strings.TrimSuffix(pattern, "%03d.mp4")
			sizes := []int64{1 << 20, 1 << 20}
			if ffmpegCalls == 1 {
				sizes = []int64{60 << 20}
			}
			for i, size := range sizes {
				path := fmt.Sprintf("%s%03d.mp4", prefix, i)
				f, err := os.Create(path)
				if err != nil {
					return nil, nil, err
				}
				if err := f.Truncate(size); err != nil {
					f.Close()
					return nil, nil, err
				}
				if err := f.Close(); err != nil {
					return nil, nil, err
				}
			}
			return []byte("progress=end\n"), nil, nil
		},
	}
	segments, err := u.SplitVideo(context.Background(), src, videoSplitTargetBytes)
	if err != nil {
		t.Fatal(err)
	}
	if len(segments) != 2 || ffmpegCalls != 2 {
		t.Fatalf("segments=%v ffmpegCalls=%d", segments, ffmpegCalls)
	}
	for _, segment := range segments {
		info, err := os.Stat(segment)
		if err != nil || info.Size() > maxUploadBytes {
			t.Fatalf("segment %s size=%v err=%v", segment, info.Size(), err)
		}
	}
}

func TestSplitVideoBadDuration(t *testing.T) {
	u := &Uploader{FFprobe: "ffprobe", FFmpeg: "ffmpeg", Run: func(context.Context, string, ...string) ([]byte, []byte, error) {
		return []byte("not-a-number\n"), nil, nil
	}}
	if _, err := u.SplitVideo(context.Background(), "v.mp4", videoSplitTargetBytes); err == nil {
		t.Fatal("want error")
	}
}

func TestSplitVideoMissingTools(t *testing.T) {
	u := &Uploader{FFprobe: "ffprobe", FFmpeg: "ffmpeg", Run: func(context.Context, string, ...string) ([]byte, []byte, error) {
		return nil, nil, errors.New("executable file not found")
	}}
	if _, err := u.SplitVideo(context.Background(), "v.mp4", videoSplitTargetBytes); err == nil {
		t.Fatal("want error")
	}
}
func TestFFmpegProgressHelper(t *testing.T) {
	if os.Getenv("GO_WANT_FFMPEG_PROGRESS_HELPER") != "1" {
		return
	}
	_, _ = os.Stdout.WriteString("out_time_us=5000000\ntotal_size=123\nspeed=2.0x\nprogress=end\n")
	os.Exit(0)
}

func TestRunFFmpegWithProgressProduction(t *testing.T) {
	t.Setenv("GO_WANT_FFMPEG_PROGRESS_HELPER", "1")
	u := &Uploader{FFmpeg: os.Args[0]}
	var got []ffmpegProgress
	err := u.runFFmpegWithProgress(
		context.Background(),
		[]string{"-test.run=^TestFFmpegProgressHelper$"},
		10*time.Second,
		func(p ffmpegProgress) { got = append(got, p) },
	)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("progress=%+v", got)
	}
	p := got[0]
	if !p.End || p.OutTime != 5*time.Second || p.Size != 123 || p.Speed != "2.0x" || p.Percent != 50 {
		t.Fatalf("unexpected progress: %+v", p)
	}
}

func TestParseFFmpegProgress(t *testing.T) {
	tests := []struct {
		name string
		line string
		want time.Duration
	}{
		{"microseconds", "out_time_us=2500000", 2500 * time.Millisecond},
		{"legacy microseconds", "out_time_ms=2500000", 2500 * time.Millisecond},
		{"clock", "out_time=00:00:05.500000", 5500 * time.Millisecond},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []ffmpegProgress
			parseFFmpegProgress(
				strings.NewReader(tt.line+"\ntotal_size=42\nspeed=1.5x\nprogress=continue\n"),
				11*time.Second,
				func(p ffmpegProgress) { got = append(got, p) },
			)
			if len(got) != 1 {
				t.Fatalf("progress=%+v", got)
			}
			p := got[0]
			if p.OutTime != tt.want || p.Size != 42 || p.Speed != "1.5x" || p.End {
				t.Fatalf("unexpected progress: %+v", p)
			}
			wantPercent := float64(tt.want) / float64(11*time.Second) * 100
			if p.Percent < wantPercent-0.1 || p.Percent > wantPercent+0.1 {
				t.Fatalf("percent=%v, want about %.1f", p.Percent, wantPercent)
			}
		})
	}
}

func TestFFmpegProgressReporterLogs(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logging.New(&logs, slog.LevelInfo))
	t.Cleanup(func() { slog.SetDefault(previous) })

	reporter := &ffmpegProgressReporter{
		ctx:   context.Background(),
		path:  "v.mp4",
		total: 10 * time.Second,
		last:  time.Now().Add(-time.Hour),
	}
	reporter.report(ffmpegProgress{
		OutTime: 5 * time.Second,
		Percent: 50,
		Size:    123,
		Speed:   "2.0x",
	})
	out := logs.String()
	for _, want := range []string{"视频切分中", "progress=50.0%", "speed=2.0x", "size=123"} {
		if !strings.Contains(out, want) {
			t.Fatalf("log %q missing %q", out, want)
		}
	}
}

func TestSplitVideoLogsStartAndCost(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logging.New(&logs, slog.LevelInfo))
	t.Cleanup(func() { slog.SetDefault(previous) })

	dir := t.TempDir()
	src := filepath.Join(dir, "v.mp4")
	if err := os.WriteFile(src, []byte("video"), 0o600); err != nil {
		t.Fatal(err)
	}
	var calls [][]string
	u := &Uploader{
		FFprobe: "ffprobe",
		FFmpeg:  "ffmpeg",
		WorkDir: t.TempDir(),
		Run:     recordingRunner(t, &calls),
	}
	if _, err := u.SplitVideo(context.Background(), src, videoSplitTargetBytes); err != nil {
		t.Fatal(err)
	}
	out := logs.String()
	for _, want := range []string{"开始切分视频", "视频切分参数", "视频切分完成", "cost="} {
		if !strings.Contains(out, want) {
			t.Fatalf("log %q missing %q", out, want)
		}
	}
}
