// Package ytdlp 以子进程方式封装 Termux 管理的 yt-dlp，仅负责探测元数据与
// 取回文件路径，不内嵌 Python 或 yt-dlp 本体。
//
// 口径沿用 Python 版 core/downloader.py：先 -J 探测 uploader，再按
// download/<site>[/<author>]/%(title).200B.%(ext)s 下载；Cookie 文件存在且
// 非空时才传 --cookies。所有产物路径只从 yt-dlp 的 stdout 读取并校验存在。
package ytdlp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/backtraxe/downloader-go/internal/fsutil"
	"github.com/backtraxe/downloader-go/internal/history"
	"github.com/backtraxe/downloader-go/internal/result"
	"github.com/backtraxe/downloader-go/internal/sites"
)

// Runner 执行一次 yt-dlp 调用，分别返回 stdout 与 stderr。
//
// 抽成函数类型便于测试注入，生产实现见 New。err 为子进程退出错误。
type Runner func(ctx context.Context, args ...string) (stdout, stderr []byte, err error)

// Downloader 是 yt-dlp 后端的配置与执行入口。
type Downloader struct {
	Bin     string
	DataDir string
	Run     Runner
	// History 用于 Bilibili 按 BV 号记录作品；nil 时退回 yt-dlp 文件 mtime 去重。
	History *history.Store

	// Bilibili 用户主页批量参数；<=0 使用默认值。
	UserLimit     int
	UserPageSize  int
	UserPageDelay time.Duration
	UserWorkDelay time.Duration
}

// New 返回使用 PATH 中 yt-dlp 的生产实例。
func New(dataDir string) *Downloader {
	d := &Downloader{Bin: "yt-dlp", DataDir: dataDir, History: history.Open(dataDir)}
	d.Run = func(ctx context.Context, args ...string) ([]byte, []byte, error) {
		var stdout, stderr bytes.Buffer
		cmd := exec.CommandContext(ctx, d.Bin, args...)
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		return stdout.Bytes(), stderr.Bytes(), err
	}
	return d
}

// probeInfo 是 -J 输出中本后端需要的字段。
//
// Formats 用于区分普通视频与 Instagram 图文帖：图文帖没有视频格式，原图
// 只出现在 Thumbnails（图集则在每个 Entries 元素里）。
type probeInfo struct {
	ID         string            `json:"id"`
	Title      string            `json:"title"`
	Uploader   string            `json:"uploader"`
	UploaderID string            `json:"uploader_id"`
	Channel    string            `json:"channel"`
	ChannelID  string            `json:"channel_id"`
	Ext        string            `json:"ext"`
	Formats    []json.RawMessage `json:"formats"`
	Thumbnails []json.RawMessage `json:"thumbnails"`
	Entries    []probeInfo       `json:"entries"`
}

// author 返回用于目录与 #作者 标签的作者名。
//
// Instagram 的 uploader 是显示名（full_name），可能为空；channel 是稳定的
// 用户名，作为回退可以避免 caption 丢失作者标签。图集顶层缺失时继续看
// 第一个带作者的 entry。
func (p probeInfo) author() string {
	for _, candidate := range []string{p.Uploader, p.Channel, p.UploaderID} {
		s := strings.TrimSpace(candidate)
		// YouTube 的 channel 是频道 URL，不能拿来当作者名。
		if s == "" || strings.Contains(s, "://") {
			continue
		}
		return s
	}
	for _, entry := range p.Entries {
		if s := entry.author(); s != "" {
			return s
		}
	}
	return ""
}

// authorHandle 返回用于 caption 标签的平台号：
// Bilibili 用 UP 主 UID，YouTube 用频道 ID（缺失时回退 uploader handle）。
func (p probeInfo) authorHandle(site string) string {
	switch site {
	case "bilibili":
		for _, candidate := range []string{p.UploaderID, p.ChannelID} {
			if id := normalizeBilibiliUID(candidate); id != "" {
				return id
			}
		}
	case "youtube":
		if id := strings.TrimSpace(p.ChannelID); id != "" {
			return id
		}
		if handle := strings.TrimSpace(p.UploaderID); handle != "" {
			return strings.TrimPrefix(handle, "@")
		}
	}
	if site == "bilibili" || site == "youtube" {
		for _, entry := range p.Entries {
			if id := entry.authorHandle(site); id != "" {
				return id
			}
		}
	}
	return ""
}

func normalizeBilibiliUID(raw string) string {
	value := strings.TrimSpace(raw)
	if value == "" {
		return ""
	}
	if strings.Contains(value, "://") || strings.Contains(value, "/") {
		trimmed := strings.TrimRight(value, "/")
		if index := strings.LastIndex(trimmed, "/"); index >= 0 {
			value = trimmed[index+1:]
		}
	}
	return strings.TrimSpace(value)
}

func isHistorySite(site string) bool {
	return site == "bilibili" || site == "youtube"
}

// captionTextForSite 返回 caption 展示的内容文本。Bilibili 的 caption
// 内容行直接取自标题，其中 # 会变成 Telegram 话题标签，因此统一显示为 $；
// 目录名、Title 字段与历史记录标题保持原文不变。
func captionTextForSite(site, text string) string {
	if site == "bilibili" {
		return strings.ReplaceAll(text, "#", "$")
	}
	return text
}

// authorID 返回历史记录与 Post 使用的稳定平台作者 ID。
func (p probeInfo) authorID(site string) string {
	switch site {
	case "bilibili":
		return normalizeBilibiliUID(p.UploaderID)
	case "youtube":
		if id := strings.TrimSpace(p.ChannelID); id != "" {
			return id
		}
		return strings.TrimPrefix(strings.TrimSpace(p.UploaderID), "@")
	default:
		return ""
	}
}

// hasVideoFormats 递归判断探测结果是否含可下载的视频格式。
func (p probeInfo) hasVideoFormats() bool {
	if len(p.Formats) > 0 {
		return true
	}
	for _, entry := range p.Entries {
		if entry.hasVideoFormats() {
			return true
		}
	}
	return false
}

// hasImages 递归判断探测结果是否含可下载的图片（缩略图即原图）。
func (p probeInfo) hasImages() bool {
	if len(p.Thumbnails) > 0 {
		return true
	}
	for _, entry := range p.Entries {
		if entry.hasImages() {
			return true
		}
	}
	return false
}

// mtimeGuard 吸收文件系统时间戳精度（部分文件系统只有秒级），避免刚写入
// 的文件因为 mtime 被截断而误判为“早于下载开始”。
const mtimeGuard = 2 * time.Second

// Download 先探测元数据拿作者，再下载并返回实际写入的文件路径。
//
// force=true 时追加 --force-overwrites 覆盖已存在文件。重复链接时 yt-dlp
// 可能不重写文件、只打印旧路径，因此记录下载开始时刻：全部输出文件都早于
// 该时刻即判定为此前已下载，返回 Skipped 且不填 Files。多次输出（如分片
// 合并）仍归入同一个 Post；播放列表的多 Post 语义不在本任务范围内。
func (d *Downloader) Download(ctx context.Context, rawURL string, force bool) result.Result {
	site := sites.Detect(rawURL)
	cookies := d.cookieArgs(site)

	probeArgs := []string{"-J", "--skip-download", "--no-warnings"}
	// Instagram 图文帖没有视频格式，提取器默认直接报“There is no video in
	// this post”。放行该错误才能拿到 thumbnails 元数据，供下面的图片分支
	// 使用；其他站点保持严格探测。
	if site == "instagram" {
		probeArgs = append(probeArgs, "--ignore-no-formats-error")
	}
	probeArgs = append(probeArgs, cookies...)
	probeArgs = append(probeArgs, rawURL)
	stdout, stderr, err := d.Run(ctx, probeArgs...)
	if err != nil {
		return failed(err, stderr)
	}

	var info probeInfo
	if err := json.Unmarshal(stdout, &info); err != nil {
		return result.Result{
			Status:  result.Failed,
			Message: fmt.Sprintf("解析 yt-dlp 探测结果失败: %v", err),
		}
	}

	// Instagram 图文帖（单图或图集）没有视频格式，改走缩略图通道下载原图。
	if site == "instagram" && !info.hasVideoFormats() && info.hasImages() {
		return d.downloadImages(ctx, rawURL, site, info, force)
	}

	// 作者为空时省略目录层，避免产生 untitled/ 之类占位目录。
	author := fsutil.SanitizeFilename(info.author(), "", 80)
	title := strings.TrimSpace(info.Title)
	if title == "" {
		title = "untitled"
	}
	if isHistorySite(site) {
		if skipped, ok := d.historyExisting(site, info, author, title, force); ok {
			return skipped
		}
	}

	parts := []string{d.DataDir, "download", site}
	if author != "" {
		parts = append(parts, author)
	}
	fileTemplate := "%(title).200B.%(ext)s"
	if isHistorySite(site) {
		fileTemplate = "%(title).200B_%(id)s.%(ext)s"
	}
	parts = append(parts, fileTemplate)
	outtmpl := filepath.Join(parts...)

	args := []string{
		"--no-warnings",
		"--newline",
		"-o", outtmpl,
		"--merge-output-format", "mp4",
		"--concurrent-fragments", "3",
		"--retries", "10",
		"--fragment-retries", "10",
		"--print", "after_move:filepath",
	}
	if force {
		args = append(args, "--force-overwrites")
	}
	args = append(args, cookies...)
	args = append(args, rawURL)

	// 下载开始时刻用于区分“本次新写入”与“此前已存在”。
	start := time.Now()
	stdout, stderr, err = d.Run(ctx, args...)
	if err != nil {
		return failed(err, stderr)
	}

	files := existingFiles(stdout)
	if len(files) == 0 {
		msg := tail(string(stderr), 500)
		if msg == "" {
			msg = "yt-dlp 未输出已下载文件路径"
		}
		return result.Result{Status: result.Failed, Message: "下载失败: " + msg}
	}

	res := buildResult(site, author, info.authorHandle(site), title, files, start, force)
	d.finishHistory(ctx, site, info, author, title, &res, files)
	return res
}

// downloadImages 用 yt-dlp 的缩略图通道下载 Instagram 图文帖。
//
// Instagram 的图片帖没有视频格式，yt-dlp 默认会以 “There is no video in
// this post” 失败；但探测结果里带 thumbnails（图集在每个 entry 里）。
// --ignore-no-formats-error 让流程继续，--skip-download + --write-thumbnail
// 把每张原图落盘，--print before_dl:thumbnails.-1.filepath 取回实际路径。
//
// 图集所有 entry 共用同一个标题，因此文件名追加 %(id)s，避免互相覆盖。
func (d *Downloader) downloadImages(ctx context.Context, rawURL, site string, info probeInfo, force bool) result.Result {
	author := fsutil.SanitizeFilename(info.author(), "", 80)
	title := strings.TrimSpace(info.Title)
	if title == "" {
		title = "untitled"
	}

	parts := []string{d.DataDir, "download", site}
	if author != "" {
		parts = append(parts, author)
	}
	parts = append(parts, "%(title).200B_%(id)s.%(ext)s")
	outtmpl := filepath.Join(parts...)

	args := []string{
		"--no-warnings",
		"--newline",
		"--ignore-no-formats-error",
		"--skip-download",
		"--write-thumbnail",
		"-o", outtmpl,
		"--print", "before_dl:thumbnails.-1.filepath",
	}
	if force {
		args = append(args, "--force-overwrites")
	}
	args = append(args, d.cookieArgs(site)...)
	args = append(args, rawURL)

	start := time.Now()
	stdout, stderr, err := d.Run(ctx, args...)
	if err != nil {
		return failed(err, stderr)
	}

	files := existingFiles(stdout)
	if len(files) == 0 {
		msg := tail(string(stderr), 500)
		if msg == "" {
			msg = "yt-dlp 未输出已下载图片路径"
		}
		return result.Result{Status: result.Failed, Message: "下载失败: " + msg}
	}

	return buildResult(site, author, info.authorHandle(site), title, files, start, force)
}

// historyExisting 按站点作品 ID（Bilibili 为 BV 号、YouTube 为视频 ID）
// 命中完整历史时直接返回 skipped。
func (d *Downloader) historyExisting(site string, info probeInfo, author, title string, force bool) (result.Result, bool) {
	if force || d.History == nil || strings.TrimSpace(info.ID) == "" {
		return result.Result{}, false
	}
	workKey := history.WorkKey(site, info.authorID(site), info.ID)
	if workKey == "" {
		return result.Result{}, false
	}
	rec, ok, err := d.History.ExistingWork(workKey)
	if err != nil || !ok {
		return result.Result{}, false
	}
	if rec.Title != "" {
		title = rec.Title
	}
	if rec.Author != "" {
		author = rec.Author
	}
	captionText := rec.CaptionText
	if captionText == "" {
		captionText = title
	}
	return result.Result{
		Status:  result.Skipped,
		Message: "已下载过: " + title,
		Posts: []result.Post{{
			Site:         site,
			WorkID:       info.ID,
			AuthorID:     info.authorID(site),
			Author:       author,
			AuthorHandle: info.authorHandle(site),
			Title:        title,
			CaptionText:  captionTextForSite(site, captionText),
			Status:       result.Skipped,
		}},
	}, true
}

// finishHistory 为 Bilibili / YouTube 补充作品 ID 元数据并写入历史去重记录。
func (d *Downloader) finishHistory(ctx context.Context, site string, info probeInfo, author, title string, res *result.Result, files []string) {
	if !isHistorySite(site) {
		return
	}
	workID := strings.TrimSpace(info.ID)
	if workID == "" {
		return
	}
	for index := range res.Posts {
		res.Posts[index].WorkID = workID
		res.Posts[index].AuthorID = info.authorID(site)
	}
	if d.History == nil || (res.Status != result.Downloaded && res.Status != result.Skipped) {
		return
	}
	workKey := history.WorkKey(site, info.authorID(site), workID)
	if workKey == "" {
		return
	}
	now := time.Now().UTC()
	err := d.History.Update(workKey, func(rec *history.WorkRecord) {
		rec.Site = site
		rec.WorkID = workID
		rec.AuthorID = info.authorID(site)
		rec.Author = author
		rec.AuthorHandle = info.authorHandle(site)
		rec.Title = title
		rec.CaptionText = captionTextForSite(site, title)
		if rec.Files == nil {
			rec.Files = make(map[string]history.FileRecord)
		}
		for index, path := range files {
			role := fmt.Sprintf("file:%03d", index+1)
			if record, recordErr := d.History.NewFileRecord(role, path); recordErr == nil {
				rec.Files[role] = record
			}
		}
		rec.LastStatus = string(res.Status)
		rec.LastError = ""
		rec.Attempts++
		rec.LastAttemptAt = now
		rec.LastSuccessAt = now
		rec.Complete = true
	})
	if err != nil {
		slog.WarnContext(ctx, "记录视频下载历史失败", "work", workKey, "error", err)
	}
}

// buildResult 判定本次是否真的写入文件，并组装统一的 Result/Post。
//
// 全部产物都早于下载开始时刻时视为此前已下载（yt-dlp 会打印旧路径），
// 返回 Skipped 且不填 Files。
func buildResult(site, author, authorHandle, title string, files []string, start time.Time, force bool) result.Result {
	if !force && filesPredate(files, start) {
		return result.Result{
			Status:  result.Skipped,
			Message: "已下载过: " + title,
			Posts: []result.Post{{
				Site:         site,
				Author:       author,
				AuthorHandle: authorHandle,
				Title:        title,
				CaptionText:  captionTextForSite(site, title),
				Status:       result.Skipped,
			}},
		}
	}

	return result.Result{
		Status:  result.Downloaded,
		Message: "已下载: " + title,
		Posts: []result.Post{{
			Site:         site,
			Author:       author,
			AuthorHandle: authorHandle,
			Title:        title,
			CaptionText:  captionTextForSite(site, title),
			Status:       result.Downloaded,
			Files:        files,
		}},
	}
}

// cookieArgs 返回 Cookie 参数；文件不存在、是目录或为空时返回 nil。
//
// 只传路径，绝不读取或输出 Cookie 内容。
func (d *Downloader) cookieArgs(site string) []string {
	path := sites.CookiePath(d.DataDir, site)
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Size() == 0 {
		return nil
	}
	return []string{"--cookies", path}
}

// existingFiles 从 stdout 逐行提取真实存在的文件路径，相对路径按当前工作
// 目录解析。yt-dlp 的进度/提示行会被 Stat 自然过滤掉。
func existingFiles(stdout []byte) []string {
	var files []string
	for _, line := range strings.Split(string(stdout), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		path := line
		if !filepath.IsAbs(path) {
			abs, err := filepath.Abs(path)
			if err != nil {
				continue
			}
			path = abs
		}
		info, err := os.Stat(path)
		if err != nil || info.IsDir() {
			continue
		}
		files = append(files, path)
	}
	return files
}

// filesPredate 报告所有文件是否都明显早于下载开始时刻。
//
// 任一文件无法 stat 或 mtime 不早于 cutoff 都返回 false：宁可重复上传，
// 也不把本次真正写入的文件误报为“已下载过”。
func filesPredate(files []string, start time.Time) bool {
	if len(files) == 0 {
		return false
	}
	cutoff := start.Add(-mtimeGuard)
	for _, path := range files {
		info, err := os.Stat(path)
		if err != nil {
			return false
		}
		if !info.ModTime().Before(cutoff) {
			return false
		}
	}
	return true
}

// failed 把子进程错误映射成可读提示，保留 stderr 尾部便于排查。
func failed(err error, stderr []byte) result.Result {
	text := strings.TrimSpace(string(stderr))
	combined := strings.ToLower(err.Error() + "\n" + text)

	switch {
	case errors.Is(err, exec.ErrNotFound) || strings.Contains(combined, "executable file not found"):
		return result.Result{
			Status:  result.Failed,
			Message: "未找到 yt-dlp，请在 Termux 中运行 pkg install yt-dlp 安装",
		}
	case strings.Contains(combined, "fresh cookies"):
		// yt-dlp 的抖音详情接口缺少签名，文案像 Cookie 过期，实际刷新无效。
		return result.Result{
			Status:  result.Failed,
			Message: "抖音视频详情接口存在签名拦截（Argus/a_bogus），刷新 Cookie 无效",
		}
	case strings.Contains(combined, "sign in"),
		strings.Contains(combined, "login"),
		strings.Contains(combined, "cookies"):
		return result.Result{
			Status:  result.Failed,
			Message: "该内容可能需要登录或 Cookie 失效，请检查 cookies/<站点>.txt",
		}
	}

	if text == "" {
		text = err.Error()
	}
	return result.Result{Status: result.Failed, Message: "下载失败: " + tail(text, 500)}
}

// tail 按 rune 截取末尾 n 个字符，避免切断 UTF-8 序列。
func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[len(runes)-n:])
}
