package telegram

import (
	"context"
	"errors"
	"fmt"
	"github.com/backtraxe/downloader-go/internal/result"
	"github.com/backtraxe/downloader-go/internal/tgapi"
	"log/slog"
	"os"
	"strings"
	"time"
)

const (
	// albumSize 是 sendMediaGroup 单组上限。
	albumSize = 10
	// albumPayloadBytes 限制单组媒体文件总大小，并为 multipart 封装预留 1MiB。
	albumPayloadBytes = maxUploadBytes - 1<<20
)

// Uploader 把一次下载结果中的文件上传到 Telegram。
//
// FFmpeg/FFprobe/HEIFConvert 为空时使用 PATH 中的同名命令；
// Run 为空时直接执行外部命令。WorkDir 是转码产物的落盘目录，为空时使用
// 系统临时目录。
type Uploader struct {
	API         *tgapi.Client
	FFmpeg      string
	FFprobe     string
	HEIFConvert string
	Run         Runner
	WorkDir     string
	// KeepGenerated 用于诊断时保留转换后的临时图片；默认发送后清理。
	KeepGenerated bool
}

// SendOptions 控制单次上传行为。
type SendOptions struct {
	// CaptionIndex 是相册每项分组内 caption 的 1 起始位置；默认或越界时钳制到有效位置。
	CaptionIndex int
}

// Send 上传 post.Files，并保留每组首项带 caption 的默认行为。
func (u *Uploader) Send(ctx context.Context, chatID string, post result.Post) (sent int, skipped []string, err error) {
	return u.SendWithOptions(ctx, chatID, post, SendOptions{})
}

// SendWithOptions 上传 post.Files 并返回成功文件数与被跳过的本地路径。
//
// 照片先经 PreparePhoto：需转码且成功的进相册，失败的原样按 document
// 发送。视频超过 50MB 时按 45MiB 目标切成可播放时间片，切分失败或片段
// 仍超限则加入 skipped。其余文件逐个按 document 发送。相册每组由
// CaptionIndex 指定的一项带 BuildCaption 生成的说明。
func (u *Uploader) SendWithOptions(ctx context.Context, chatID string, post result.Post, opts SendOptions) (sent int, skipped []string, err error) {
	skipped = []string{}
	if u.API == nil {
		return 0, skipped, errors.New("telegram: nil API client")
	}
	title := post.CaptionText
	if title == "" {
		title = post.Title
	}
	caption := BuildCaption(post.Site, post.Author, post.AuthorHandle, title)

	var media []FileInfo
	var splitMedia []FileInfo
	var documents []string
	var generated []string
	defer func() {
		if u.KeepGenerated {
			return
		}
		for _, path := range generated {
			_ = os.Remove(path)
		}
	}()

	for _, path := range post.Files {
		info, statErr := os.Stat(path)
		if statErr != nil {
			return sent, skipped, fmt.Errorf("telegram: stat %s: %w", path, statErr)
		}
		switch Classify(path) {
		case Photo:
			prepared, asDocument, prepErr := u.PreparePhoto(ctx, path)
			if prepErr != nil {
				return sent, skipped, prepErr
			}
			if prepared != path {
				generated = append(generated, prepared)
			}
			if asDocument {
				if info.Size() > maxUploadBytes {
					skipped = append(skipped, path)
				} else {
					documents = append(documents, path)
				}
				continue
			}
			if prepared != path {
				info, statErr = os.Stat(prepared)
				if statErr != nil {
					return sent, skipped, fmt.Errorf("telegram: stat %s: %w", prepared, statErr)
				}
			}
			media = append(media, FileInfo{Path: prepared, Size: info.Size(), Kind: Photo})
		case Video:
			if info.Size() > maxUploadBytes {
				segments, splitErr := u.SplitVideo(ctx, path, videoSplitTargetBytes)
				if splitErr != nil {
					slog.WarnContext(ctx, "视频切分失败，已跳过",
						"path", path, "error", splitErr)
					skipped = append(skipped, path)
					continue
				}
				if len(segments) == 0 {
					skipped = append(skipped, path)
					continue
				}
				generated = append(generated, segments...)
				total := len(segments)
				var ranges []segmentRange
				if total > 1 {
					ranges = u.segmentRanges(ctx, segments)
					if len(ranges) == 0 {
						slog.WarnContext(ctx, "读取切分片段时长失败，分段标记将省略时间范围", "path", path)
					}
				}
				for i, segment := range segments {
					segmentInfo, statErr := os.Stat(segment)
					if statErr != nil {
						return sent, skipped, fmt.Errorf("telegram: stat %s: %w", segment, statErr)
					}
					info := FileInfo{
						Path: segment, Size: segmentInfo.Size(), Kind: Video,
						SegmentIndex: i + 1, SegmentTotal: total,
					}
					if len(ranges) == total {
						info.SegmentStart = ranges[i].start
						info.SegmentEnd = ranges[i].end
						info.HasSegmentRange = true
					}
					splitMedia = append(splitMedia, info)
				}
				continue
			}
			media = append(media, FileInfo{Path: path, Size: info.Size(), Kind: Video})
		default:
			if info.Size() > maxUploadBytes {
				skipped = append(skipped, path)
			} else {
				documents = append(documents, path)
			}
		}
	}

	for _, group := range PlanGroups(media, albumSize) {
		for len(group) > 0 {
			n := 1
			payloadBytes := group[0].Size
			for n < len(group) && payloadBytes+group[n].Size <= albumPayloadBytes {
				payloadBytes += group[n].Size
				n++
			}
			sentInGroup, err := u.sendGroup(ctx, chatID, group[:n], caption, captionPosition(n, opts.CaptionIndex))
			sent += sentInGroup
			if err != nil {
				return sent, skipped, err
			}
			group = group[n:]
		}
	}

	// 切分片段逐个发送，确保每个片段都带有完整说明与分段标注；相册
	// 对多条媒体只稳定展示一条说明，会导致后续片段看不到文本。
	for _, file := range splitMedia {
		if err := u.sendSingle(ctx, chatID, file, captionForFile(file, caption)); err != nil {
			return sent, skipped, err
		}
		sent++
	}

	for _, path := range documents {
		fields := map[string]string{"chat_id": chatID}
		if caption != "" {
			fields["caption"] = caption
		}
		if _, err := u.API.CallMultipart(ctx, "sendDocument", fields, map[string]string{"document": path}); err != nil {
			return sent, skipped, err
		}
		sent++
	}

	return sent, skipped, nil
}

// captionPosition 将 1 起始的 caption 位置钳制到分组内并返回 0 起始下标。
func captionPosition(groupSize, requested int) int {
	if groupSize <= 0 || requested <= 1 {
		return 0
	}
	if requested > groupSize {
		return groupSize - 1
	}
	return requested - 1
}

// captionForFile 合并基础 caption 与切分片段标注，并按 Telegram 上限截断。
func captionForFile(file FileInfo, base string) string {
	caption := base
	if file.SegmentTotal > 1 && file.SegmentIndex > 0 {
		label := fmt.Sprintf("分段 %d/%d", file.SegmentIndex, file.SegmentTotal)
		if file.HasSegmentRange {
			label += " " + formatTimestamp(file.SegmentStart) + "-" + formatTimestamp(file.SegmentEnd)
		}
		if caption == "" {
			caption = label
		} else {
			caption += "\n" + label
		}
	}
	return truncateCaption(caption)
}

// formatTimestamp 把时长格式化为 HH:MM:SS，用于分段范围标注。
func formatTimestamp(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	total := int64(d.Round(time.Second) / time.Second)
	return fmt.Sprintf("%02d:%02d:%02d", total/3600, (total%3600)/60, total%60)
}

// sendGroup 发送一个相册分组。
//
// 单项由 sendSingle 直接发送。多项走 sendMediaGroup；相册对图片格式的
// 处理比单张更严格，整组失败且原因是图片处理时，逐项重发，避免一张坏图
// 中断整批。逐项发送时仍由 captionIndex 选择携带基础 caption 的一项，
// 切分片段额外标注 分段 i/n。
func (u *Uploader) sendGroup(ctx context.Context, chatID string, group []FileInfo, caption string, captionIndex int) (int, error) {
	if len(group) == 1 {
		if err := u.sendSingle(ctx, chatID, group[0], captionForFile(group[0], caption)); err != nil {
			return 0, err
		}
		return 1, nil
	}

	items := make([]tgapi.Media, 0, len(group))
	for i, file := range group {
		base := ""
		if i == captionIndex {
			base = caption
		}
		items = append(items, tgapi.Media{
			Kind:    kindName(file.Kind),
			Path:    file.Path,
			Caption: captionForFile(file, base),
		})
	}
	if _, err := u.API.SendMediaGroup(ctx, chatID, items); err != nil {
		if !isImageProcessingError(err) {
			return 0, err
		}
		sent := 0
		for i, file := range group {
			base := ""
			if i == captionIndex {
				base = caption
			}
			if err := u.sendSingle(ctx, chatID, file, captionForFile(file, base)); err != nil {
				return sent, err
			}
			sent++
		}
		return sent, nil
	}
	return len(group), nil
}

// sendSingle 按单张照片或视频发送。
//
// sendPhoto 遇到图片处理失败时降级为 document，保证单个文件仍能送达；
// 其他错误（鉴权、网络等）原样返回。
func (u *Uploader) sendSingle(ctx context.Context, chatID string, file FileInfo, caption string) error {
	method, field := "sendPhoto", "photo"
	if file.Kind == Video {
		method, field = "sendVideo", "video"
	}
	fields := map[string]string{"chat_id": chatID}
	if caption != "" {
		fields["caption"] = caption
	}
	_, err := u.API.CallMultipart(ctx, method, fields, map[string]string{field: file.Path})
	if err == nil {
		return nil
	}
	if method != "sendPhoto" || !isImageProcessingError(err) {
		return err
	}

	docFields := map[string]string{"chat_id": chatID}
	if caption != "" {
		docFields["caption"] = caption
	}
	_, docErr := u.API.CallMultipart(ctx, "sendDocument", docFields, map[string]string{"document": file.Path})
	return docErr
}

// isImageProcessingError 判断 Telegram 是否因图片解码/尺寸问题拒绝请求。
//
// 这类错误与文件内容有关，换 document 方式发送通常可以成功；其他 400
// （如 chat 不存在、caption 超长）不能靠降级解决。
func isImageProcessingError(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "image_process_failed") ||
		strings.Contains(text, "photo_invalid_dimensions")
}
