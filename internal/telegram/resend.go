package telegram

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/backtraxe/downloader-go/internal/history"
	"github.com/backtraxe/downloader-go/internal/result"
	"github.com/backtraxe/downloader-go/internal/sites"
	"github.com/backtraxe/downloader-go/internal/urlutil"
)

var (
	xhsNoteIDPattern   = regexp.MustCompile(`(?i)/(?:explore|discovery/item|notes)/([0-9a-f]{24})`)
	douyinIDPattern    = regexp.MustCompile(`/(?:note|video)/(\d+)`)
	bilibiliBVPattern  = regexp.MustCompile(`/video/(BV[0-9A-Za-z]+)`)
	youtubeIDPattern   = regexp.MustCompile(`(?:youtu\.be/|youtube\.com/(?:shorts/|live/|embed/))([0-9A-Za-z_-]{11})`)
	youtubePostPattern = regexp.MustCompile(`/post/([0-9A-Za-z_-]+)`)
)

const resendUsageText = "用法：/resend <链接或本地路径>"

// handleResend 强制重新上传已下载的本地文件，不触发下载。
func (b *Bot) handleResend(ctx context.Context, chatID, arg string) error {
	if b.Uploader == nil {
		return b.reply(ctx, chatID, "上传器未配置")
	}
	links := urlutil.ExtractURLs(arg)
	if len(links) == 0 {
		return b.resendPath(ctx, chatID, arg)
	}
	for _, link := range links {
		if err := b.resendLink(ctx, chatID, link); err != nil {
			return err
		}
	}
	return nil
}

func (b *Bot) resendPath(ctx context.Context, chatID, path string) error {
	sent, skipped, err := UploadPath(ctx, b.Uploader, chatID, path, "")
	if err != nil {
		return b.reply(ctx, chatID, "重新上传失败："+err.Error())
	}
	msg := fmt.Sprintf("重新上传完成：%d 项已回传", sent)
	if len(skipped) > 0 {
		msg += fmt.Sprintf("，%d 项超限跳过", len(skipped))
	}
	return b.reply(ctx, chatID, msg)
}

func (b *Bot) resendLink(ctx context.Context, chatID, link string) error {
	site, workID, err := b.resolveWork(ctx, link)
	if err != nil {
		return b.reply(ctx, chatID, "重新上传失败："+err.Error())
	}
	store := history.Open(b.DataDir)
	rec, found, err := store.Get(history.WorkKey(site, "", workID))
	if err != nil {
		return b.reply(ctx, chatID, "读取下载历史失败："+err.Error())
	}
	if !found {
		return b.reply(ctx, chatID, "没有找到该链接的本地下载记录："+link)
	}
	files := existingRecordFiles(b.DataDir, rec)
	if len(files) == 0 {
		return b.reply(ctx, chatID, "本地文件已不存在："+link)
	}
	title := rec.Title
	if title == "" {
		title = workID
	}
	captionText := rec.CaptionText
	if captionText == "" {
		captionText = title
	}
	captionText = strings.ReplaceAll(captionText, "#", "$")
	post := result.Post{
		Site:         site,
		WorkID:       workID,
		AuthorID:     rec.AuthorID,
		Author:       rec.Author,
		AuthorHandle: rec.AuthorHandle,
		Title:        title,
		CaptionText:  captionText,
		Status:       result.Downloaded,
		Files:        files,
	}
	sent, skipped, sendErr := b.Uploader.Send(ctx, chatID, post)
	if sendErr != nil {
		b.rememberFailedUploads(chatID, link, []result.Post{post}, 1)
		return b.reply(ctx, chatID, "重新上传失败："+sendErr.Error())
	}
	msg := fmt.Sprintf("重新上传完成：%d 项已回传", sent)
	if len(skipped) > 0 {
		msg += fmt.Sprintf("，%d 项超限跳过", len(skipped))
	}
	return b.reply(ctx, chatID, msg)
}

func (b *Bot) resolveWork(ctx context.Context, link string) (string, string, error) {
	target := link
	if b.HTTP != nil {
		target = urlutil.ResolveShortLinkWithRetry(ctx, b.HTTP, target, 3, nil)
	}
	target = unwrapLoginURL(target)
	site, workID := workIDFromURL(target)
	if workID == "" {
		return "", "", fmt.Errorf("无法从链接定位本地作品：%s", link)
	}
	return site, workID, nil
}

func unwrapLoginURL(rawURL string) string {
	current := rawURL
	for range 3 {
		u, err := url.Parse(current)
		if err != nil || !strings.Contains(strings.ToLower(u.Path), "login") {
			break
		}
		target := u.Query().Get("redirectPath")
		if target == "" {
			break
		}
		if decoded, err := url.QueryUnescape(target); err == nil {
			target = decoded
		}
		if target == "" || target == current {
			break
		}
		current = target
	}
	return current
}

func workIDFromURL(rawURL string) (string, string) {
	site := sites.Detect(rawURL)
	switch site {
	case "xiaohongshu":
		if match := xhsNoteIDPattern.FindStringSubmatch(rawURL); len(match) > 1 {
			return site, strings.ToLower(match[1])
		}
	case "douyin":
		if match := douyinIDPattern.FindStringSubmatch(rawURL); len(match) > 1 {
			return site, match[1]
		}
	case "bilibili":
		if match := bilibiliBVPattern.FindStringSubmatch(rawURL); len(match) > 1 {
			return site, match[1]
		}
		if u, err := url.Parse(rawURL); err == nil {
			if bv := strings.TrimSpace(u.Query().Get("bvid")); bv != "" {
				return site, bv
			}
		}
	case "youtube":
		if match := youtubePostPattern.FindStringSubmatch(rawURL); len(match) > 1 {
			return site, match[1]
		}
		if match := youtubeIDPattern.FindStringSubmatch(rawURL); len(match) > 1 {
			return site, match[1]
		}
		if u, err := url.Parse(rawURL); err == nil {
			if id := strings.TrimSpace(u.Query().Get("v")); id != "" {
				return site, id
			}
		}
	}
	return site, ""
}

func existingRecordFiles(dataDir string, rec history.WorkRecord) []string {
	roles := make([]string, 0, len(rec.Files))
	for role := range rec.Files {
		roles = append(roles, role)
	}
	sort.Strings(roles)
	files := make([]string, 0, len(roles))
	for _, role := range roles {
		file := rec.Files[role]
		path := file.Path
		if path == "" {
			continue
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(dataDir, filepath.FromSlash(path))
		}
		info, err := os.Stat(path)
		if err != nil || info.IsDir() {
			continue
		}
		files = append(files, path)
	}
	return files
}
