package ytdlp

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/backtraxe/downloader-go/internal/history"
	"github.com/backtraxe/downloader-go/internal/progress"
	"github.com/backtraxe/downloader-go/internal/result"
)

const (
	defaultBilibiliUserLimit     = 50
	defaultBilibiliUserPageSize  = 30
	defaultBilibiliUserPageDelay = 1500 * time.Millisecond
	defaultBilibiliUserWorkDelay = 500 * time.Millisecond
)

var (
	bilibiliSpacePattern = regexp.MustCompile(`(?i)^https?://(?:space\.bilibili\.com/(\d+)|(?:www\.|m\.)?bilibili\.com/space/(\d+))`)
	bilibiliBVPattern    = regexp.MustCompile(`^BV[0-9A-Za-z]+$`)
)

// IsBilibiliUserProfileURL 判断是否为 Bilibili 用户主页。
func IsBilibiliUserProfileURL(rawURL string) bool {
	return BilibiliUserID(rawURL) != ""
}

// BilibiliUserID 提取 Bilibili 用户主页 URL 中的 UID。
func BilibiliUserID(rawURL string) string {
	match := bilibiliSpacePattern.FindStringSubmatch(strings.TrimSpace(rawURL))
	if len(match) < 3 {
		return ""
	}
	if match[1] != "" {
		return match[1]
	}
	return match[2]
}

func (d *Downloader) userLimit() int {
	if d.UserLimit > 0 {
		return d.UserLimit
	}
	return defaultBilibiliUserLimit
}

func (d *Downloader) userPageSize() int {
	if d.UserPageSize > 0 {
		return d.UserPageSize
	}
	return defaultBilibiliUserPageSize
}

func (d *Downloader) userPageDelay() time.Duration {
	if d.UserPageDelay > 0 {
		return d.UserPageDelay
	}
	return defaultBilibiliUserPageDelay
}

func (d *Downloader) userWorkDelay() time.Duration {
	if d.UserWorkDelay > 0 {
		return d.UserWorkDelay
	}
	return defaultBilibiliUserWorkDelay
}

// DownloadUser 下载指定 Bilibili 用户主页的新视频。
//
// 通过 yt-dlp 的 flat playlist 枚举投稿列表，按作品顺序逐条调用 Download，
// 复用单个作品的 BV 号历史去重与输出目录规则；每次默认最多处理 50 个未
// 跳过作品，并把列表偏移游标保存在 history.json 的 authors 中。
func (d *Downloader) DownloadUser(ctx context.Context, rawURL string, force bool) result.Result {
	if ctx == nil {
		ctx = context.Background()
	}
	if d == nil || d.Run == nil {
		return result.Result{Status: result.Failed, Message: "yt-dlp 后端未配置"}
	}
	mid := BilibiliUserID(rawURL)
	if mid == "" {
		return result.Result{Status: result.Failed, Message: "无法从 Bilibili 主页 URL 提取 UID"}
	}
	authorKey := history.AuthorKey("bilibili", mid)
	// cursor 始终是作品列表页的起始偏移（0 起始，页大小即 pageSize），
	// 中途达到单次上限时回退到本页起点，下次运行靠历史记录跳过已处理项。
	cursor := 0
	if d.History != nil {
		if rec, ok, err := d.History.GetAuthor(authorKey); err == nil && ok && rec.HasMore {
			if saved, parseErr := strconv.Atoi(rec.Cursor); parseErr == nil && saved > 0 {
				cursor = saved
			}
		}
	}
	progress.Report(ctx, "开始批量下载 Bilibili 用户作品："+rawURL)

	var posts []result.Post
	var counts result.Counts
	processed := 0
	pageSize := d.userPageSize()

	for page := 0; ; page++ {
		if page > 0 && !d.waitUser(ctx, d.userPageDelay()) {
			break
		}
		pageStart := cursor
		entries, err := d.fetchUserEntries(ctx, rawURL, pageStart, pageSize)
		if err != nil {
			if len(posts) == 0 {
				return result.Result{Status: result.Failed, Message: "获取 Bilibili 用户作品列表失败: " + err.Error()}
			}
			counts.Failed++
			break
		}
		if len(entries) == 0 {
			d.saveUserCursor(authorKey, mid, "", false)
			break
		}

		limitReached := false
		pageCompleted := true
		lastResolved := -1
		for index, entry := range entries {
			if ctx.Err() != nil {
				pageCompleted = false
				break
			}
			workID := strings.TrimSpace(entry.ID)
			if workID == "" || !bilibiliBVPattern.MatchString(workID) {
				// 合集等隐藏合集条目不是单个 BV 视频，跳过但不影响游标推进。
				continue
			}
			lastResolved = index
			if d.History != nil && !force {
				if rec, ok, err := d.History.ExistingWork(history.WorkKey("bilibili", "", workID)); err == nil && ok {
					title := rec.Title
					if title == "" {
						title = workID
					}
					captionText := rec.CaptionText
					if captionText == "" {
						captionText = title
					}
					posts = append(posts, result.Post{
						Site:         "bilibili",
						WorkID:       workID,
						AuthorID:     rec.AuthorID,
						Author:       rec.Author,
						AuthorHandle: rec.AuthorHandle,
						Title:        title,
						CaptionText:  captionTextForSite("bilibili", captionText),
						Status:       result.Skipped,
					})
					counts.Skipped++
					slog.InfoContext(ctx, "Bilibili 用户作品跳过（历史已下载）",
						"uid", mid, "work", workID, "processed", processed, "skipped", counts.Skipped)
					continue
				}
			}
			res := d.Download(ctx, "https://www.bilibili.com/video/"+workID, force)
			posts = append(posts, res.Posts...)
			addUserCounts(&counts, res.Status)
			if res.Status != result.Skipped {
				processed++
			}
			slog.InfoContext(ctx, "Bilibili 用户作品进度",
				"uid", mid, "work", workID, "status", res.Status,
				"processed", processed, "skipped", counts.Skipped)
			if processed >= d.userLimit() {
				limitReached = true
				if index < len(entries)-1 {
					pageCompleted = false
				}
				break
			}
			if res.Status != result.Skipped && index < len(entries)-1 && !d.waitUser(ctx, d.userWorkDelay()) {
				pageCompleted = false
				break
			}
		}
		progress.Report(ctx, fmt.Sprintf("Bilibili 用户主页：已处理 %d 个作品，跳过 %d 个", processed, counts.Skipped))

		if limitReached || !pageCompleted {
			nextIndex := lastResolved + 1
			if nextIndex < len(entries) {
				// 本页还没有处理完，保留本页起始偏移，下次重取本页并由历史跳过已处理项。
				d.saveUserCursor(authorKey, mid, strconv.Itoa(pageStart), true)
			} else if len(entries) < pageSize {
				d.saveUserCursor(authorKey, mid, "", false)
			} else {
				d.saveUserCursor(authorKey, mid, strconv.Itoa(pageStart+len(entries)), true)
			}
			break
		}
		if len(entries) < pageSize {
			d.saveUserCursor(authorKey, mid, "", false)
			break
		}
		cursor = pageStart + len(entries)
		d.saveUserCursor(authorKey, mid, strconv.Itoa(cursor), true)
	}

	res := result.FromCounts(counts)
	res.Posts = posts
	if len(posts) == 0 && res.Status == result.NoMedia {
		res.Message = "用户主页未返回作品"
	}
	return res
}

type userListEntry struct {
	ID string `json:"id"`
}

type userListProbe struct {
	Entries []userListEntry `json:"entries"`
}

func (d *Downloader) fetchUserEntries(ctx context.Context, rawURL string, cursor, pageSize int) ([]userListEntry, error) {
	args := []string{
		"-J",
		"--flat-playlist",
		"--skip-download",
		"--no-warnings",
		"-I", fmt.Sprintf("%d:%d", cursor+1, cursor+pageSize),
	}
	args = append(args, d.cookieArgs("bilibili")...)
	args = append(args, rawURL)
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 && !d.waitUser(ctx, time.Duration(attempt)*time.Second) {
			break
		}
		stdout, stderr, err := d.Run(ctx, args...)
		if entries, parseErr := parseUserEntries(stdout); parseErr == nil && (err == nil || len(entries) > 0) {
			return entries, nil
		}
		if err != nil {
			msg := tail(string(stderr), 500)
			if msg != "" {
				lastErr = fmt.Errorf("%w: %s", err, msg)
			} else {
				lastErr = err
			}
			continue
		}
		return nil, fmt.Errorf("解析 yt-dlp 主页列表失败")
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("获取主页列表被取消")
	}
	return nil, lastErr
}

func parseUserEntries(stdout []byte) ([]userListEntry, error) {
	var probe userListProbe
	if err := json.Unmarshal(stdout, &probe); err != nil {
		return nil, err
	}
	return probe.Entries, nil
}

func (d *Downloader) saveUserCursor(authorKey, mid, cursor string, hasMore bool) {
	if d.History == nil || authorKey == "" {
		return
	}
	_ = d.History.SaveAuthor(history.AuthorRecord{
		Key:      authorKey,
		Site:     "bilibili",
		AuthorID: mid,
		Cursor:   cursor,
		HasMore:  hasMore,
	})
}

func (d *Downloader) waitUser(ctx context.Context, delay time.Duration) bool {
	if delay <= 0 {
		return true
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func addUserCounts(counts *result.Counts, status result.Status) {
	switch status {
	case result.Downloaded:
		counts.Downloaded++
	case result.Skipped:
		counts.Skipped++
	case result.Partial:
		counts.Downloaded++
		counts.Failed++
	case result.Failed:
		counts.Failed++
	case result.NoMedia:
		counts.Filtered++
	}
}
