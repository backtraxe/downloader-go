package xhs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/backtraxe/downloader-go/internal/fsutil"
	"github.com/backtraxe/downloader-go/internal/history"
	"github.com/backtraxe/downloader-go/internal/httpclient"
	"github.com/backtraxe/downloader-go/internal/media"
	"github.com/backtraxe/downloader-go/internal/result"
)

const (
	xhsSite      = "xiaohongshu"
	downloadRoot = "download"

	// maxPageBytes 限制单次页面响应体，避免异常响应打满内存。
	maxPageBytes = 16 << 20

	// downloadConcurrency 压低同账号并发媒体请求，降低小红书风控概率。
	downloadConcurrency = 2

	// pageAttempts 是页面请求的总尝试次数（含首次）；瞬时网络错误与
	// 429/5xx 按 pageBackoff 退避。
	pageAttempts = 3

	// pageDelayMin / pageDelayMax 是连续两个笔记页请求之间的随机间隔。
	pageDelayMin = 2 * time.Second
	pageDelayMax = 5 * time.Second
)

// pageBackoff 是页面请求失败后每次重试前的等待时间。
var pageBackoff = []time.Duration{300 * time.Millisecond, 600 * time.Millisecond}

// directNoteHosts 是小红书直链站点根域名。短链域名（xhslink.com/.cn）
// 不在此列：短链的 token 只存在于 302 目标里，不能做事前 token 预检。
var directNoteHosts = []string{"xiaohongshu.com", "rednote.com"}

// isDirectNoteURL 判断 rawURL 是否为小红书直链站点。
func isDirectNoteURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, root := range directNoteHosts {
		if host == root || strings.HasSuffix(host, "."+root) {
			return true
		}
	}
	return false
}

// unwrapLoginRedirect 提取登录页 redirectPath 中的原始地址。
//
// 小红书短链常先 302 到笔记/主页，未登录时再跳到
// /login?redirectPath=<原始地址>。只看最终 URL 会丢失目标，因此回解
// 登录参数；多层登录跳转最多解 3 次。
func unwrapLoginRedirect(rawURL string) string {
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

// isNotePageURL 判断 URL 路径是否为带作品 ID 的笔记页。
func isNotePageURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	return notePathPattern.MatchString(strings.TrimRight(u.Path, "/"))
}

type Downloader struct {
	HTTP    *httpclient.Client
	DataDir string
	History *history.Store

	// UserLimit 是单次用户主页批量下载未跳过作品上限；<=0 使用默认 50。
	UserLimit int
	// UserPageDelay 是用户作品分页间隔；<=0 使用默认 2 秒。
	UserPageDelay time.Duration

	// pageMu 保护 lastPageAt，限制进程内连续笔记页请求的节奏。
	pageMu   sync.Mutex
	lastPage time.Time
}

// Download 下载小红书笔记的全部媒体（图片、实况视频、笔记级视频）。
//
// 链接必须带 xsec_token：裸 /explore/<id> 会被风控落地到 404，报“笔记已
// 删除”会误导用户。失效短链（重定向到首页且无笔记数据）单独提示。
func (d *Downloader) Download(ctx context.Context, rawURL, cookie string, force bool) result.Result {
	if ctx == nil {
		ctx = context.Background()
	}
	if d == nil || d.HTTP == nil {
		return failed("下载客户端未配置")
	}
	rawURL = unwrapLoginRedirect(rawURL)
	// 主页链接与笔记链接共用下载入口，直接交回主页批量流程，避免被
	// 当作笔记页（短链展开后同样可能落到 /user/profile/）。
	if IsUserProfileURL(rawURL) {
		return d.DownloadUser(ctx, rawURL, cookie, force)
	}

	// token 门禁只对直链生效：裸 /explore/<id> 的 404 落地页与“笔记已删除”
	// 共用页面与文案，先请求再判断会把缺参数误报成笔记不存在。
	// xhslink 短链的 token 只存在于 302 目标里，必须跳过本地预检先跟随跳转。
	if isDirectNoteURL(rawURL) && !HasXsecToken(rawURL) {
		return failed("链接必须带 xsec_token（请在 App 内重新分享该笔记获取完整链接）")
	}

	// 短链分两步抓取：Go 的 http.Client 在重定向跨域名时会丢弃手动设置的
	// Cookie 头，若在 302 请求上直接带 Cookie，最终笔记页拿不到登录态。
	// 先不带 Cookie 解析出最终 URL，再带 Cookie 请求一次。
	pageURL := rawURL
	if !isDirectNoteURL(rawURL) {
		resolved, err := d.resolveShortLink(ctx, rawURL)
		if err != nil {
			return failed("请求失败（网络异常或 Cookie/风控问题）")
		}
		pageURL = resolved
	}
	pageURL = unwrapLoginRedirect(pageURL)
	if IsUserProfileURL(pageURL) {
		return d.DownloadUser(ctx, pageURL, cookie, force)
	}

	if !d.waitPage(ctx) {
		return failed("请求等待时被取消")
	}

	body, finalURL, status, err := d.fetchPage(ctx, pageURL, cookie)
	if err != nil {
		return failed("请求失败（网络异常或 Cookie/风控问题）")
	}
	html := string(body)
	if finalURL == "" {
		finalURL = rawURL
	}

	if status == 461 || status == 471 || detectRiskControl(html, finalURL) {
		return failed("触发风控拦截或 Cookie 已失效（请在浏览器完成验证或刷新 Cookie 后重试）")
	}
	// 缺 token/过期 token 被风控落地（error_code=300031）必须先于
	// “笔记不存在”判定，否则会把链接问题误报为笔记已删除。
	if detectMissingXsecToken(html, finalURL) {
		return failed("链接缺少 xsec_token（请用 App 重新分享）")
	}
	if detectNoteNotFound(html, finalURL) {
		return failed("笔记已被删除或不存在")
	}
	// 其余 4xx/5xx 不进入首页/结构判定，避免把服务端错误误报成链接失效。
	if status >= http.StatusBadRequest {
		return failed(fmt.Sprintf("请求失败（HTTP %d）", status))
	}
	// 失效短链被 307 到首页：页面 200 正常、noteDetailMap 为空。
	// 首页判定必须先于 token 判定，否则过期短链会被误报成缺 token。
	if IsHomepageLanding(finalURL, html) {
		return failed("分享链接已失效（重定向到了首页）——短链会过期，请在 App 内重新分享该笔记获取新链接")
	}
	// 短链跳到笔记页但 302 目标仍没有 token：此时才提示 token。
	if isNotePageURL(finalURL) && !HasXsecToken(finalURL) {
		return failed("链接缺少 xsec_token（请用 App 重新分享）")
	}

	note, err := ParseInitialState(html)
	if err != nil {
		switch {
		case errors.Is(err, ErrNoNoteData):
			return failed("提取详情失败（页面结构可能已更新）")
		case errors.Is(err, ErrNoInitialState):
			return failed("未找到页面数据（页面结构变更或 Cookie 失效）")
		default:
			return failed("解析页面数据失败: " + err.Error())
		}
	}

	// 视频笔记但没取到直链时给出可定位的告警：streams 为空表示页面结构
	// 变更；非空表示现有编码/字段都没命中，需按这些键补充解析。
	if note.hasVideo && note.VideoURL == "" {
		slog.Warn("笔记包含视频但未取到播放地址",
			"note", note.ID, "streams", note.videoStreamKeys)
	}

	baseTitle := resolveBasename(note)
	safeTitle := baseTitle
	if note.ID != "" {
		safeTitle = baseTitle + "_" + note.ID
	}
	root := filepath.Join(d.DataDir, downloadRoot)
	dir := fsutil.BuildDownloadDir(root, xhsSite, safeTitle, note.Author)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return failed("创建目录失败: " + err.Error())
	}

	tasks := buildTasks(note, dir)
	workKey := history.WorkKey(xhsSite, note.AuthorID, note.ID)
	counts, files, records := d.downloadTasks(ctx, tasks, workKey, finalURL, force)

	res := result.FromCounts(counts)
	d.recordHistory(workKey, note, res, records)
	res.Posts = []result.Post{{
		Site:     xhsSite,
		WorkID:   note.ID,
		AuthorID: note.AuthorID,
		Author:   note.Author,
		Title:    baseTitle,
		Status:   res.Status,
		Files:    files,
	}}
	return res
}

// resolveShortLink 不带 Cookie 请求短链，跟随重定向后返回最终 URL。
//
// 只看最终地址，不读取响应体：页面内容随后带着 Cookie 再请求一次。
// 瞬时网络错误与 429/5xx 按 pageBackoff 重试，策略与 fetchPage 一致。
func (d *Downloader) resolveShortLink(ctx context.Context, rawURL string) (string, error) {
	var lastErr error
	status := 0
	for attempt := 0; attempt < pageAttempts; attempt++ {
		resp, err := d.HTTP.Get(ctx, httpclient.Request{
			URL:    ensureHTTPS(rawURL),
			Header: pageHeaders(),
		})
		if err != nil {
			lastErr = err
			if d.canRetry(ctx, attempt) && httpclient.IsTransient(err) {
				time.Sleep(backoffFor(attempt))
				continue
			}
			return "", err
		}
		status = resp.StatusCode
		finalURL := rawURL
		if resp.URL != nil && resp.URL.String() != "" {
			finalURL = resp.URL.String()
		}
		_ = resp.Close()
		if d.canRetry(ctx, attempt) && httpclient.IsTransientStatus(status) {
			time.Sleep(backoffFor(attempt))
			continue
		}
		return finalURL, nil
	}
	return "", lastErr
}

// fetchPage 请求笔记页并跟随重定向，返回响应体、最终 URL 与状态码。
func (d *Downloader) fetchPage(ctx context.Context, rawURL, cookie string) ([]byte, string, int, error) {
	var lastErr error
	status := 0
	for attempt := 0; attempt < pageAttempts; attempt++ {
		resp, err := d.HTTP.Get(ctx, httpclient.Request{
			URL:    ensureHTTPS(rawURL),
			Header: pageHeaders(),
			Cookie: cookie,
		})
		if err != nil {
			lastErr = err
			if d.canRetry(ctx, attempt) && httpclient.IsTransient(err) {
				time.Sleep(backoffFor(attempt))
				continue
			}
			return nil, "", 0, err
		}

		body, readErr := resp.ReadAll(maxPageBytes)
		status = resp.StatusCode
		finalURL := ""
		if resp.URL != nil {
			finalURL = resp.URL.String()
		}
		_ = resp.Close()
		if readErr != nil {
			lastErr = readErr
			if d.canRetry(ctx, attempt) && httpclient.IsTransient(readErr) {
				time.Sleep(backoffFor(attempt))
				continue
			}
			return nil, finalURL, status, readErr
		}
		if d.canRetry(ctx, attempt) && httpclient.IsTransientStatus(status) {
			time.Sleep(backoffFor(attempt))
			continue
		}
		return body, finalURL, status, nil
	}
	return nil, "", status, lastErr
}

// canRetry 判断当前失败是否还有下一次尝试机会（上下文取消即停止）。
func (d *Downloader) canRetry(ctx context.Context, attempt int) bool {
	return attempt < pageAttempts-1 && ctx.Err() == nil
}

// backoffFor 取第 attempt 次失败后的等待时间；表耗尽时沿用最后一档。
func backoffFor(attempt int) time.Duration {
	if len(pageBackoff) == 0 {
		return 0
	}
	if attempt < 0 {
		attempt = 0
	}
	if attempt >= len(pageBackoff) {
		attempt = len(pageBackoff) - 1
	}
	return pageBackoff[attempt]
}

// waitPage 让连续笔记页请求间隔 2–5 秒，返回是否可以继续。
func (d *Downloader) waitPage(ctx context.Context) bool {
	d.pageMu.Lock()
	defer d.pageMu.Unlock()

	if !d.lastPage.IsZero() {
		target := pageDelayMin + time.Duration(rand.N(int(pageDelayMax-pageDelayMin)))
		if wait := target - time.Since(d.lastPage); wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return false
			case <-timer.C:
			}
		}
	}
	d.lastPage = time.Now()
	return true
}

type mediaTask struct {
	url    string
	target string
	role   string
}

// buildTasks 按 Python 版顺序构造下载任务：
// 图片按 001.ext 编号，实况视频沿用图片序号，笔记级视频为 video.mp4。
func buildTasks(note *Note, dir string) []mediaTask {
	tasks := make([]mediaTask, 0, len(note.Images)+len(note.LivePairs)+1)
	for index, image := range note.Images {
		number := index + 1
		if image.URL != "" {
			ext := image.Ext
			if ext == "" {
				ext = ".jpg"
			}
			tasks = append(tasks, mediaTask{
				url:    ensureHTTPS(image.URL),
				target: filepath.Join(dir, fmt.Sprintf("%03d%s", number, ext)),
				role:   fmt.Sprintf("image:%03d", number),
			})
		}
		if index < len(note.liveByIndex) && note.liveByIndex[index] != "" {
			tasks = append(tasks, mediaTask{
				url:    ensureHTTPS(note.liveByIndex[index]),
				target: filepath.Join(dir, fmt.Sprintf("%03d.mp4", number)),
				role:   fmt.Sprintf("live:%03d", number),
			})
		}
	}
	if note.VideoURL != "" {
		tasks = append(tasks, mediaTask{
			url:    ensureHTTPS(note.VideoURL),
			target: filepath.Join(dir, "video.mp4"),
			role:   "video:001",
		})
	}
	return tasks
}

// outcome 是单个媒体任务的下载结论。
type outcome int

const (
	outcomeDownloaded outcome = iota
	outcomeSkipped
	outcomeFailed
)

func (d *Downloader) downloadTasks(ctx context.Context, tasks []mediaTask, workKey, referer string, force bool) (result.Counts, []string, map[string]history.FileRecord) {
	var counts result.Counts
	records := make(map[string]history.FileRecord)
	if len(tasks) == 0 {
		return counts, nil, records
	}

	type taskResult struct {
		index   int
		outcome outcome
		saved   string
		role    string
	}

	header := mediaHeaders(referer)
	jobs := make(chan int)
	results := make(chan taskResult, len(tasks))

	workers := downloadConcurrency
	if len(tasks) < workers {
		workers = len(tasks)
	}
	var wg sync.WaitGroup
	for worker := 0; worker < workers; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for index := range jobs {
				got, saved := d.downloadOne(ctx, tasks[index], workKey, header, force)
				results <- taskResult{
					index: index, outcome: got, saved: saved, role: tasks[index].role,
				}
			}
		}()
	}
	for index := range tasks {
		jobs <- index
	}
	close(jobs)
	wg.Wait()
	close(results)

	saved := make([]string, len(tasks))
	kept := make([]bool, len(tasks))
	for item := range results {
		switch item.outcome {
		case outcomeDownloaded:
			counts.Downloaded++
			saved[item.index] = item.saved
			kept[item.index] = true
		case outcomeSkipped:
			counts.Skipped++
		case outcomeFailed:
			counts.Failed++
		}
		if item.outcome != outcomeFailed && d.History != nil && item.saved != "" {
			if record, err := d.History.NewFileRecord(item.role, item.saved); err == nil {
				records[item.role] = record
			}
		}
	}

	files := make([]string, 0, counts.Downloaded)
	for index, ok := range kept {
		if ok {
			files = append(files, saved[index])
		}
	}
	return counts, files, records
}

// downloadOne 处理单个媒体任务：历史去重、幂等判断、下载与 HTML 拦截。
func (d *Downloader) downloadOne(ctx context.Context, task mediaTask, workKey string, header http.Header, force bool) (outcome, string) {
	if !force {
		if d.History != nil && workKey != "" {
			if path, ok, err := d.History.ExistingFile(workKey, task.role); err == nil && ok {
				return outcomeSkipped, path
			}
		}
		// 同一序号已有同类扩展名产物即视为已下载，避免重复链接产生 001_1
		// 副本；图片与实况视频（001.png / 001.mp4）互不冒充。
		if path, exists := fsutil.ExistingByStem(task.target); exists {
			return outcomeSkipped, path
		}
	}
	saved, err := d.HTTP.DownloadFile(ctx, task.url, task.target, httpclient.DownloadOptions{
		Header: header,
		Force:  force,
		Filter: rejectHTML,
	})
	if err != nil {
		return outcomeFailed, ""
	}
	return outcomeDownloaded, saved
}

// recordHistory 更新作品历史；失败只告警，不影响下载结果。
func (d *Downloader) recordHistory(workKey string, note *Note, res result.Result, records map[string]history.FileRecord) {
	if d.History == nil || workKey == "" {
		return
	}
	now := time.Now().UTC()
	err := d.History.Update(workKey, func(rec *history.WorkRecord) {
		rec.Site = xhsSite
		rec.WorkID = note.ID
		rec.AuthorID = note.AuthorID
		rec.Author = note.Author
		rec.Title = resolveBasename(note)
		if rec.Files == nil {
			rec.Files = make(map[string]history.FileRecord)
		}
		for role, record := range records {
			rec.Files[role] = record
		}
		rec.LastStatus = string(res.Status)
		rec.LastError = ""
		if res.Status == result.Failed {
			rec.LastError = res.Message
		}
		rec.Attempts++
		rec.LastAttemptAt = now
		if res.Status == result.Downloaded || res.Status == result.Partial {
			rec.LastSuccessAt = now
		}
		rec.Complete = res.Status != result.Failed && res.Status != result.Partial
	})
	if err != nil {
		slog.Warn("记录下载历史失败", "work", workKey, "error", err)
	}
}

// rejectHTML 把防盗链/风控拦截返回的 HTML 响应判为失败（不重试）。
func rejectHTML(contentType string) error {
	if media.IsHTMLContent(contentType) {
		return errors.New("被拦截：响应为 HTML（非媒体直链）")
	}
	return nil
}

// pageHeaders 是笔记页请求头。UA 由注入的 httpclient Profile 提供，
// 不在此硬编码，避免与 TLS 指纹版本错配。
func pageHeaders() http.Header {
	header := http.Header{}
	header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8")
	header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
	header.Set("Sec-Ch-Ua-Platform", `"Windows"`)
	header.Set("Referer", "https://www.xiaohongshu.com/")
	return header
}

// mediaHeaders 是媒体下载请求头：Referer 为页面最终 URL。媒体直链来自
// 已通过 Cookie 打开的笔记页，下载时不携带登录态，避免把大流量 CDN
// 请求计入账号画像；UA 同样交给 httpclient Profile。
func mediaHeaders(referer string) http.Header {
	header := http.Header{}
	if referer != "" {
		header.Set("Referer", referer)
	}
	return header
}

// resolveBasename 解析目录基名：title → desc（前 30 字）→ tagList → "xhs"。
func resolveBasename(note *Note) string {
	if title := strings.TrimSpace(note.Title); title != "" {
		if cleaned := fsutil.SanitizeFilename(title, "", 0); cleaned != "" {
			return cleaned
		}
	}

	if desc := strings.TrimSpace(note.Desc); desc != "" {
		desc = tagMarkerPattern.ReplaceAllString(desc, "#$1")
		if runes := []rune(desc); len(runes) > 30 {
			desc = string(runes[:30])
		}
		if cleaned := fsutil.SanitizeFilename(desc, "", 0); cleaned != "" {
			return cleaned
		}
	}

	if len(note.tags) > 0 {
		parts := make([]string, len(note.tags))
		for index, tag := range note.tags {
			parts[index] = "#" + tag
		}
		if cleaned := fsutil.SanitizeFilename(strings.Join(parts, "_"), "", 0); cleaned != "" {
			return cleaned
		}
	}
	return "xhs"
}

// detectRiskControl 综合状态码、文案与重定向落地页判断是否触发风控。
//
// 重定向只看 host+path，不看 query：小红书 404 落地页的 query 带
// verifyMsg=，全串匹配会误报成验证页并掩盖真实原因。
func detectRiskControl(html, finalURL string) bool {
	if strings.Contains(html, "验证码") || strings.Contains(html, "访问过于频繁") {
		return true
	}
	u, err := url.Parse(strings.ToLower(finalURL))
	if err != nil {
		return false
	}
	hostpath := u.Host + u.Path
	return strings.Contains(hostpath, "verify") ||
		strings.Contains(hostpath, "/login") ||
		strings.Contains(hostpath, "captcha")
}

// detectMissingXsecToken 检测裸/过期 token 被风控落到 404 页（300031）。
func detectMissingXsecToken(html, finalURL string) bool {
	lower := strings.ToLower(finalURL)
	if strings.Contains(lower, "error_code=300031") {
		return true
	}
	return strings.Contains(html, "当前笔记暂时无法浏览")
}

// detectNoteNotFound 检测笔记已删除/不存在而落地到 404 页。
func detectNoteNotFound(html, finalURL string) bool {
	lower := strings.ToLower(finalURL)
	if strings.Contains(lower, "/404") ||
		strings.Contains(lower, "errorcode=-510001") ||
		strings.Contains(lower, "errorcode=-510000") {
		return true
	}
	return strings.Contains(html, "你访问的页面不见了")
}

// failed 生成统一的失败结果。
func failed(message string) result.Result {
	return result.Result{Status: result.Failed, Message: message}
}
