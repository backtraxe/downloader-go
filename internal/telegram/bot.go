package telegram

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/backtraxe/downloader-go/internal/config"
	"github.com/backtraxe/downloader-go/internal/httpclient"
	"github.com/backtraxe/downloader-go/internal/logging"
	"github.com/backtraxe/downloader-go/internal/progress"
	"github.com/backtraxe/downloader-go/internal/result"
	"github.com/backtraxe/downloader-go/internal/tgapi"
	"github.com/backtraxe/downloader-go/internal/urlutil"
)

const (
	// pollTimeoutSeconds 是长轮询 getUpdates 的 timeout 参数。
	pollTimeoutSeconds = 25
	// startupTimeoutSeconds 用于启动时拉取积压消息，不等待新消息。
	startupTimeoutSeconds = 0
	// startupTimeout 限制启动时拉取积压消息的时长。
	startupTimeout = 15 * time.Second
	// pollTimeout 限制单次长轮询的时长；比 timeout 参数留出网络余量。
	pollTimeout = 40 * time.Second
	// retryDelay 是 getUpdates 首次失败后的重试间隔。
	retryDelay = 5 * time.Second
	// maxPollRetryDelay 是连续失败时的最大退避，避免固定短间隔刷日志。
	maxPollRetryDelay = 60 * time.Second
	// requestTimeout 限制单次前台 Telegram 调用（发消息、删除）。
	requestTimeout = 60 * time.Second

	// helpText 是 /start 与 /help 的回复。
	helpText = "发链接即可：小红书 / 抖音图文或视频 / bilibili / youtube / instagram / x / 任意网页。产物会以相册或视频回传，caption 带 #作者 与平台号标签方便搜索。\n/caption N <链接> 指定每组 caption 位置。\n/force [N] <链接> 强制重下并回传，可选指定 caption 位置。\n/reupload [链接] 重新上传失败产物；带链接只重传该链接，不带链接重传本聊天全部失败记录\n/resend <链接或路径> 强制重新上传已下载的本地文件（不重新下载）"
	// noURLText 是消息中没有链接时的回复。
	noURLText = "没识别到链接，直接发链接（可带分享文案）即可。"
	// captionUsageText 是非法 /caption 命令的用法提示。
	captionUsageText = "用法：/caption N <链接>"
	// skippedText 是内容此前已下载过时的回复。
	skippedText = "没有新产物——该内容此前已下载过"
	// noNewFilesText 是下载状态成功但没有产物时的回复。
	noNewFilesText = "没有新产物——可能此前已下载过，或产物被过滤。"
	// reuploadUsageText 是 /reupload 参数非法时的用法提示。
	reuploadUsageText = "用法：/reupload [链接]"
	// noFailedUploadText 是没有可重试产物时的回复。
	noFailedUploadText = "没有可重新上传的失败记录。"
)

// Bot 是长轮询机器人：收到链接后下载并把产物回传到同一聊天。
//
// Config 提供 token、白名单与过程消息 TTL；Dispatch 与 Uploader 分别
// 负责下载和上传，测试可替换为替身。AfterFunc 默认 time.AfterFunc，
// 测试可注入以观察删除调度。
// failedUpload 保存某链接一次上传失败的产物，供 /reupload 直接重试。
type failedUpload struct {
	link         string
	posts        []result.Post
	captionIndex int
}

type Bot struct {
	API       *tgapi.Client
	Config    config.Telegram
	DataDir   string
	Dispatch  func(ctx context.Context, url string, force bool) result.Result
	Uploader  *Uploader
	HTTP      *httpclient.Client
	AfterFunc func(time.Duration, func()) *time.Timer

	failedMu      sync.Mutex
	failedUploads map[string][]failedUpload
}

// postKey 为失败产物生成去重键：优先站点作品 ID，缺失时用文件列表。
func postKey(post result.Post) string {
	if post.WorkID != "" {
		return post.Site + "\x00" + post.WorkID
	}
	return strings.Join(post.Files, "\x00")
}

// rememberFailedUploads 保存某链接上传失败的产物；同链接同作品覆盖旧记录。
func (b *Bot) rememberFailedUploads(chatID, link string, posts []result.Post, captionIndex int) {
	if len(posts) == 0 {
		return
	}
	b.failedMu.Lock()
	defer b.failedMu.Unlock()
	if b.failedUploads == nil {
		b.failedUploads = make(map[string][]failedUpload)
	}
	entries := b.failedUploads[chatID]
	index := -1
	for i := range entries {
		if entries[i].link == link {
			index = i
			break
		}
	}
	if index < 0 {
		entries = append(entries, failedUpload{link: link})
		index = len(entries) - 1
	}
	entry := &entries[index]
	for _, post := range posts {
		key := postKey(post)
		replaced := false
		for i, existing := range entry.posts {
			if postKey(existing) == key {
				entry.posts[i] = post
				replaced = true
				break
			}
		}
		if !replaced {
			entry.posts = append(entry.posts, post)
		}
	}
	entry.captionIndex = captionIndex
	b.failedUploads[chatID] = entries
}

// failedUploadsFor 返回某聊天全部待重试记录副本。
func (b *Bot) failedUploadsFor(chatID string) []failedUpload {
	b.failedMu.Lock()
	defer b.failedMu.Unlock()
	entries := b.failedUploads[chatID]
	out := make([]failedUpload, 0, len(entries))
	for _, entry := range entries {
		entry.posts = append([]result.Post(nil), entry.posts...)
		out = append(out, entry)
	}
	return out
}

// replaceFailedUploads 用重试后仍失败的记录替换该聊天的全部记录。
func (b *Bot) replaceFailedUploads(chatID string, entries []failedUpload) {
	b.failedMu.Lock()
	defer b.failedMu.Unlock()
	if len(entries) == 0 {
		delete(b.failedUploads, chatID)
		return
	}
	if b.failedUploads == nil {
		b.failedUploads = make(map[string][]failedUpload)
	}
	copied := make([]failedUpload, 0, len(entries))
	for _, entry := range entries {
		entry.posts = append([]result.Post(nil), entry.posts...)
		copied = append(copied, entry)
	}
	b.failedUploads[chatID] = copied
}

// handleReupload 重新上传失败产物；links 为空时重试本聊天全部失败记录。
func (b *Bot) handleReupload(ctx context.Context, chatID string, links []string) error {
	entries := b.failedUploadsFor(chatID)
	if len(entries) == 0 {
		return b.reply(ctx, chatID, noFailedUploadText)
	}
	if b.Uploader == nil {
		return b.reply(ctx, chatID, "上传器未配置")
	}

	selected := make(map[int]bool)
	if len(links) == 0 {
		for i := range entries {
			selected[i] = true
		}
	} else {
		for _, link := range links {
			found := false
			for i := range entries {
				if entries[i].link == link {
					selected[i] = true
					found = true
					break
				}
			}
			if !found {
				if err := b.reply(ctx, chatID, "没有找到该链接的失败记录："+link); err != nil {
					return err
				}
			}
		}
		if len(selected) == 0 {
			return nil
		}
	}

	sent := 0
	remainingSelected := 0
	var remaining []failedUpload
	var skippedPaths []string
	for i, entry := range entries {
		if !selected[i] {
			remaining = append(remaining, entry)
			continue
		}
		var failedPosts []result.Post
		for _, post := range entry.posts {
			n, skipped, err := b.Uploader.SendWithOptions(ctx, chatID, post, SendOptions{CaptionIndex: entry.captionIndex})
			sent += n
			skippedPaths = append(skippedPaths, skipped...)
			if err != nil {
				failedPosts = append(failedPosts, post)
				if replyErr := b.reply(ctx, chatID, "重新上传失败："+err.Error()); replyErr != nil {
					return replyErr
				}
			}
		}
		if len(failedPosts) > 0 {
			remainingSelected++
			remaining = append(remaining, failedUpload{
				link:         entry.link,
				posts:        failedPosts,
				captionIndex: entry.captionIndex,
			})
		}
	}
	b.replaceFailedUploads(chatID, remaining)
	if remainingSelected == 0 {
		msg := fmt.Sprintf("重新上传完成：%d 项已回传", sent)
		if len(skippedPaths) > 0 {
			msg += fmt.Sprintf("，%d 项超限跳过", len(skippedPaths))
		}
		return b.reply(ctx, chatID, msg)
	}
	if sent > 0 {
		return b.reply(ctx, chatID, fmt.Sprintf(
			"重新上传部分成功：%d 项已回传，%d 个链接仍失败，可再次 /reupload", sent, remainingSelected))
	}
	return b.reply(ctx, chatID, fmt.Sprintf(
		"重新上传失败：%d 个链接仍失败，可再次 /reupload", remainingSelected))
}

// Run 启动长轮询循环，直到 ctx 被取消。
//
// 启动时先拉取一次积压更新并把 offset 推进到最新，避免重启后重复下载
// 历史链接；后续 getUpdates 失败按 5/10/20/40/60 秒退避，成功后重置。
// 轮询耗时会记录到日志，ctx 取消时返回 nil。
func (b *Bot) Run(ctx context.Context) error {
	offset, err := b.initialOffset(ctx)
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return nil
	}
	consecutiveFailures := 0
	for {
		// 每轮长轮询单独限时：半开连接不会让循环永久卡住，超时后退避重试。
		pollCtx, cancel := context.WithTimeout(ctx, pollTimeout)
		started := time.Now()
		updates, err := b.API.GetUpdates(pollCtx, offset, pollTimeoutSeconds)
		cancel()
		cost := time.Since(started).Round(time.Millisecond)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			consecutiveFailures++
			wait := pollRetryDelay(consecutiveFailures)
			slog.WarnContext(ctx, "getUpdates 失败，稍后重试",
				"error", err, "cost", cost,
				"failures", consecutiveFailures, "retry_after", wait)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(wait):
			}
			continue
		}
		if consecutiveFailures > 0 {
			slog.InfoContext(ctx, "getUpdates 恢复",
				"cost", cost, "previous_failures", consecutiveFailures)
			consecutiveFailures = 0
		}
		for _, update := range updates {
			offset = update.UpdateID + 1
			msg := update.Message
			if msg == nil {
				msg = update.ChannelPost
			}
			if msg == nil {
				continue
			}
			if err := b.HandleMessage(ctx, *msg); err != nil {
				if ctx.Err() != nil {
					return nil
				}
				slog.WarnContext(ctx, "处理消息失败", "error", err)
			}
		}
	}
}

// pollRetryDelay 计算连续失败后的退避：5、10、20、40、60，之后保持 60 秒。
func pollRetryDelay(failures int) time.Duration {
	if failures <= 1 {
		return retryDelay
	}
	if failures >= 5 {
		return maxPollRetryDelay
	}
	return retryDelay << uint(failures-1)
}

// initialOffset 拉取一次积压更新并返回下一个 offset。
func (b *Bot) initialOffset(ctx context.Context) (int64, error) {
	if b.API == nil {
		return 0, errors.New("telegram bot: nil API client")
	}
	startCtx, cancel := context.WithTimeout(ctx, startupTimeout)
	defer cancel()
	updates, err := b.API.GetUpdates(startCtx, 0, startupTimeoutSeconds)
	if err != nil {
		return 0, err
	}
	var offset int64
	for _, update := range updates {
		if next := update.UpdateID + 1; next > offset {
			offset = next
		}
	}
	return offset, nil
}

// parseShareCommand 解析消息首字段中的单次下载命令，并返回剩余分享文案。
func parseShareCommand(text string) (remaining string, force bool, captionIndex int, valid bool) {
	captionIndex = 1
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return text, false, captionIndex, true
	}
	if fields[0] == "/force" {
		remainingFields := fields[1:]
		if len(remainingFields) > 0 {
			if index, err := strconv.Atoi(remainingFields[0]); err == nil {
				captionIndex = index
				remainingFields = remainingFields[1:]
			}
		}
		return strings.Join(remainingFields, " "), true, captionIndex, true
	}
	if fields[0] != "/caption" {
		return text, false, captionIndex, true
	}
	if len(fields) < 2 {
		return "", false, captionIndex, false
	}
	index, err := strconv.Atoi(fields[1])
	if err != nil {
		return "", false, captionIndex, false
	}
	remaining = strings.Join(fields[2:], " ")
	if len(urlutil.ExtractURLs(remaining)) == 0 {
		return "", false, captionIndex, false
	}
	return remaining, false, index, true
}

// HandleMessage 处理一条私聊/群聊消息或频道帖子。
func (b *Bot) HandleMessage(ctx context.Context, msg tgapi.Message) error {
	chatID := msg.Chat.ID.String()
	text := strings.TrimSpace(msg.Text)

	if strings.HasPrefix(text, "/start") || strings.HasPrefix(text, "/help") {
		return b.reply(ctx, chatID, helpText)
	}
	// 频道里只有管理员能发帖，且匿名管理员没有 from，无法匹配白名单。
	if msg.Chat.Type != "channel" && !b.allowed(msg.From.ID) {
		return b.reply(ctx, chatID, fmt.Sprintf("未授权用户。把你的用户 id 发给维护者加入白名单：%d", msg.From.ID))
	}
	if text == "" {
		return nil
	}
	if fields := strings.Fields(text); len(fields) > 0 && fields[0] == "/reupload" {
		links := urlutil.ExtractURLs(strings.Join(fields[1:], " "))
		if len(fields) > 1 && len(links) == 0 {
			return b.reply(ctx, chatID, reuploadUsageText)
		}
		return b.handleReupload(ctx, chatID, links)
	}
	if fields := strings.Fields(text); len(fields) > 0 && fields[0] == "/resend" {
		arg := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(text), "/resend"))
		if arg == "" {
			return b.reply(ctx, chatID, resendUsageText)
		}
		return b.handleResend(ctx, chatID, arg)
	}

	// 仅识别独立的首字段命令；/forceable 和 /captionable 仍按普通链接消息处理。
	remaining, force, captionIndex, valid := parseShareCommand(text)
	if !valid {
		return b.reply(ctx, chatID, captionUsageText)
	}
	text = remaining

	urls := urlutil.ExtractURLs(text)
	if len(urls) == 0 {
		return b.reply(ctx, chatID, noURLText)
	}

	for _, link := range urls {
		// 单条链接 = 一个请求：下载与上传日志共享同一 [rXXXXXXX] ID。
		baseCtx, _ := logging.WithRequest(ctx)
		reqCtx := progress.WithReporter(baseCtx, func(message string) {
			_ = b.reply(baseCtx, chatID, message)
		})
		slog.InfoContext(reqCtx, "收到链接", "link", link)
		if err := b.reply(reqCtx, chatID, "开始下载："+link); err != nil {
			return err
		}

		downloadStarted := time.Now()
		res := b.Dispatch(reqCtx, link, force)
		slog.InfoContext(reqCtx, "下载完成",
			"status", res.Status, "cost", time.Since(downloadStarted).Round(time.Millisecond))
		switch res.Status {
		case result.Failed:
			detail := res.Message
			if detail == "" {
				detail = "未知原因"
			}
			slog.WarnContext(reqCtx, "下载失败", "error", detail)
			if err := b.reply(reqCtx, chatID, "下载失败："+detail); err != nil {
				return err
			}
			continue
		case result.NoMedia:
			message := "没有找到可下载的媒体。"
			if res.Message != "" {
				message = "没有找到可下载的媒体：" + res.Message
			}
			if err := b.reply(reqCtx, chatID, message); err != nil {
				return err
			}
			continue
		case result.Skipped:
			if err := b.reply(reqCtx, chatID, skippedText); err != nil {
				return err
			}
			continue
		}

		if len(res.Posts) == 0 {
			if err := b.reply(reqCtx, chatID, noNewFilesText); err != nil {
				return err
			}
			continue
		}

		sent, failed := 0, 0
		var skippedPaths []string
		uploadStarted := time.Now()
		for _, post := range res.Posts {
			n, skippedFiles, err := b.Uploader.SendWithOptions(reqCtx, chatID, post, SendOptions{CaptionIndex: captionIndex})
			sent += n
			skippedPaths = append(skippedPaths, skippedFiles...)
			if err != nil {
				b.rememberFailedUploads(chatID, link, []result.Post{post}, captionIndex)
				// skipped 是超限等明确未发送项，不应计入失败；其余才是
				// 本次未回传（出错或未尝试）的文件数。切分后 n 是输出片段数，
				// 可能大于源文件数，此时至少记 1 个失败，避免误报“完成”。
				notSent := len(post.Files) - n - len(skippedFiles)
				if notSent < 1 {
					notSent = 1
				}
				failed += notSent
				if replyErr := b.reply(reqCtx, chatID, "上传失败："+err.Error()); replyErr != nil {
					return replyErr
				}
				continue
			}
		}
		slog.InfoContext(reqCtx, "上传完成",
			"sent", sent, "failed", failed, "skipped", len(skippedPaths),
			"cost", time.Since(uploadStarted).Round(time.Millisecond))

		completion := fmt.Sprintf("完成：%d 项已回传", sent)
		if failed > 0 {
			if sent > 0 {
				completion = fmt.Sprintf("部分回传成功：%d 项已回传，%d 项失败", sent, failed)
			} else {
				completion = fmt.Sprintf("上传失败：%d 项未回传", failed)
			}
		}
		if len(skippedPaths) > 0 {
			completion += fmt.Sprintf("，%d 项超限跳过", len(skippedPaths))
		}
		if failed > 0 {
			completion += "；发送 /reupload 可重新上传"
		}
		if (res.Status == result.Partial || res.Status == result.Failed) && res.Message != "" {
			completion += "（" + res.Message + "）"
		}
		if err := b.reply(reqCtx, chatID, completion); err != nil {
			return err
		}
		// 跳过项逐个列出本地路径，方便用户手动搬运；每条占一行。
		if len(skippedPaths) > 0 {
			lines := make([]string, 0, len(skippedPaths))
			for _, path := range skippedPaths {
				lines = append(lines, "超 50MB 已跳过（文件在 "+path+"）")
			}
			if err := b.reply(reqCtx, chatID, strings.Join(lines, "\n")); err != nil {
				return err
			}
		}
	}
	if b.Config.DeleteIncomingMessages {
		// 与 bot 过程提示消息共用 TTL，但单独调度，确保用户原文也在其中。
		b.scheduleDelete(ctx, chatID, msg.MessageID, b.Config.TTL())
	}
	return nil
}

// reply 发送文字消息；TTL > 0 且拿到 message_id 时调度删除。
// 媒体消息不经过这里，因此不会被自动删除。
func (b *Bot) reply(ctx context.Context, chatID, text string) error {
	if b.API == nil {
		return errors.New("telegram bot: nil API client")
	}
	sendCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	msg, err := b.API.SendMessage(sendCtx, chatID, text)
	cancel()
	if err != nil {
		return err
	}
	ttl := b.Config.TTL()
	if ttl > 0 {
		b.scheduleDelete(ctx, chatID, msg.MessageID, ttl)
	}
	return nil
}

// scheduleDelete 按 TTL 异步删除一条过程消息或用户原文。
// 删除失败只影响清理（尤其是群聊/频道权限），不改变下载上传结果。
func (b *Bot) scheduleDelete(ctx context.Context, chatID string, messageID int64, ttl int) {
	if ttl <= 0 || messageID == 0 {
		return
	}
	after := b.AfterFunc
	if after == nil {
		after = time.AfterFunc
	}
	after(time.Duration(ttl)*time.Second, func() {
		deleteCtx, cancel := context.WithTimeout(context.Background(), requestTimeout)
		defer cancel()
		if err := b.API.DeleteMessage(deleteCtx, chatID, messageID); err != nil {
			slog.WarnContext(ctx, "删除消息失败", "message_id", messageID, "error", err)
		}
	})
}

// allowed 判断用户是否在白名单中；名单为空时拒绝所有用户。
func (b *Bot) allowed(userID int64) bool {
	for _, id := range b.Config.AllowedUsers {
		if id == userID {
			return true
		}
	}
	return false
}
