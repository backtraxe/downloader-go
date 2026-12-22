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
	"strconv"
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
	// 5xx 按 pageBackoff 退避，406/429/461/471 直接进入风控冷却。
	pageAttempts = 3

	// pageDelayMin / pageDelayMax 是连续两个笔记页请求之间的随机间隔。
	pageDelayMin = 3 * time.Second
	pageDelayMax = 8 * time.Second

	// defaultRiskCooldown 是命中风控后的进程内冷却时间。
	defaultRiskCooldown = 10 * time.Minute
)

// errRiskControl 标记命中风控，调用方应停止后续请求。
var errRiskControl = errors.New("xiaohongshu risk control")

// errLoginRequired 标记登录态已失效／被强制下线。
var errLoginRequired = errors.New("xiaohongshu login required")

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

	// UserLimit 是单次用户主页批量下载未跳过作品上限；<=0 使用默认 20。
	UserLimit int
	// UserPageDelay 是用户作品分页间隔；<=0 使用默认 4 秒。
	UserPageDelay time.Duration
	// PageDelayMin/PageDelayMax 是笔记页请求间隔；<=0 使用默认 3–8 秒。
	PageDelayMin time.Duration
	PageDelayMax time.Duration

	// pageMu 保护 lastPageAt，限制进程内连续笔记页请求的节奏。
	pageMu   sync.Mutex
	lastPage time.Time

	// riskMu 保护 riskUntil/riskReason/riskVerifyURL；命中风控后进程内暂停请求。
	riskMu        sync.Mutex
	riskUntil     time.Time
	riskReason    string
	riskVerifyURL string
}

// riskBlocked 返回当前是否处于风控冷却期及可直接展示的提示。
func (d *Downloader) riskBlocked() (string, bool) {
	if d == nil {
		return "", false
	}
	d.riskMu.Lock()
	defer d.riskMu.Unlock()
	if d.riskUntil.IsZero() {
		return "", false
	}
	remaining := time.Until(d.riskUntil)
	if remaining <= 0 {
		d.riskUntil = time.Time{}
		d.riskReason = ""
		d.riskVerifyURL = ""
		return "", false
	}
	msg := fmt.Sprintf("小红书风控冷却中（%s），%s 后再试；请先在浏览器完成验证或刷新 Cookie",
		d.riskReason, remaining.Round(time.Second))
	if d.riskVerifyURL != "" {
		msg += "；验证链接：" + d.riskVerifyURL
	}
	return msg, true
}

// noteRisk 记录一次风控命中，冷却期内不再发起新的小红书请求。
func (d *Downloader) noteRisk(reason string, retryAfter time.Duration, verifyURL string) {
	if d == nil {
		return
	}
	if retryAfter < 0 {
		retryAfter = 0
	}
	if retryAfter > time.Hour {
		retryAfter = time.Hour
	}
	cooldown := defaultRiskCooldown
	if retryAfter > cooldown {
		cooldown = retryAfter
	}
	d.riskMu.Lock()
	defer d.riskMu.Unlock()
	until := time.Now().Add(cooldown)
	if until.After(d.riskUntil) {
		d.riskUntil = until
		d.riskReason = reason
	}
	if verifyURL != "" {
		d.riskVerifyURL = verifyURL
	}
}

// verifyLinkFromURL 在最终落地页是验证码页时直接返回该链接。
func verifyLinkFromURL(rawURL string) string {
	u, err := url.Parse(strings.ToLower(rawURL))
	if err != nil {
		return ""
	}
	if strings.Contains(u.Host+u.Path, "/website-login/captcha") || strings.Contains(u.Host+u.Path, "/website-login/verify") {
		return rawURL
	}
	return ""
}

// isRiskStatus 判断是否应立即停止重试并进入冷却的状态码。
func isRiskStatus(code int) bool {
	return code == http.StatusNotAcceptable || code == http.StatusTooManyRequests || code == 461 || code == 471
}

// riskVerifyURL 从 461/471 响应头提取人工验证链接；缺少 uuid 时返回空。
func riskVerifyURL(status int, header http.Header) string {
	uuid := strings.TrimSpace(header.Get("verifyuuid"))
	if uuid == "" {
		return ""
	}
	query := url.Values{}
	query.Set("redirectPath", "https://www.xiaohongshu.com/explore")
	query.Set("verifyUuid", uuid)
	if verifyType := strings.TrimSpace(header.Get("verifytype")); verifyType != "" {
		query.Set("verifyType", verifyType)
	}
	query.Set("verifyBiz", strconv.Itoa(status))
	return "https://www.xiaohongshu.com/website-login/captcha?" + query.Encode()
}

// Download 下载小红书笔记的全部媒体（图片、实况视频、笔记级视频）。
//
// 链接必须带 xsec_token：裸 /explore/<id> 会被风控落地到 404，报“笔记已
// 删除”会误导用户。失效短链（重定向到首页且无笔记数据）单独提示。
func (d *Downloader) Download(ctx context.Context, rawURL, cookie string, force bool) result.Result {
	return d.download(ctx, rawURL, cookie, force, "", true)
}

// download 是 Download 的实现；defaultHandle 来自主页批量流程已知的小红书号，
// allowProfileFetch 控制笔记缺少 redId 时是否补请求作者主页。
func (d *Downloader) download(ctx context.Context, rawURL, cookie string, force bool, defaultHandle string, allowProfileFetch bool) result.Result {
	if ctx == nil {
		ctx = context.Background()
	}
	if d == nil || d.HTTP == nil {
		return failed("下载客户端未配置")
	}
	if msg, blocked := d.riskBlocked(); blocked {
		return failed(msg)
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
			if errors.Is(err, errRiskControl) {
				if msg, blocked := d.riskBlocked(); blocked {
					return failed(msg)
				}
				return failed("触发小红书风控，已暂停请求，请稍后重试或刷新 Cookie")
			}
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

	if isRiskStatus(status) {
		if msg, blocked := d.riskBlocked(); blocked {
			return failed(msg)
		}
		return failed(fmt.Sprintf("触发风控拦截（HTTP %d），请在浏览器完成验证或刷新 Cookie 后重试", status))
	}
	if detectRiskControl(html, finalURL) {
		if reason := riskPageReason(html, finalURL); reason != "" {
			d.noteRisk(reason, 0, verifyLinkFromURL(finalURL))
			if msg, blocked := d.riskBlocked(); blocked {
				return failed(msg)
			}
			return failed("触发风控拦截或 Cookie 已失效（请在浏览器完成验证或刷新 Cookie 后重试）")
		}
		d.noteRisk("登录态失效", 0, "")
		return failed("小红书登录态已失效（Cookie 失效或被强制下线），请重新登录浏览器并导入新 Cookie")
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

	baseTitle, fromBody := resolveBasenameSource(note)
	captionText := baseTitle
	if fromBody {
		captionText = strings.ReplaceAll(captionText, "#", "$")
	}
	workKey := history.WorkKey(xhsSite, note.AuthorID, note.ID)
	if !force && d.History != nil && workKey != "" {
		if rec, ok, err := d.History.ExistingWork(workKey); err == nil && ok {
			handle := rec.AuthorHandle
			if handle == "" {
				handle = note.AuthorHandle
			}
			if handle == "" {
				handle = defaultHandle
			}
			if handle == "" {
				handle = note.AuthorID
			}
			author := rec.Author
			if author == "" {
				author = note.Author
			}
			authorID := rec.AuthorID
			if authorID == "" {
				authorID = note.AuthorID
			}
			historyTitle := rec.Title
			if historyTitle == "" {
				historyTitle = baseTitle
			}
			historyCaption := rec.CaptionText
			if historyCaption == "" {
				historyCaption = captionText
			}
			return result.Result{
				Status:  result.Skipped,
				Message: "已下载过",
				Posts: []result.Post{{
					Site:         xhsSite,
					WorkID:       note.ID,
					AuthorID:     authorID,
					Author:       author,
					AuthorHandle: handle,
					Title:        historyTitle,
					CaptionText:  historyCaption,
					Status:       result.Skipped,
				}},
			}
		}
	}

	if note.AuthorHandle == "" {
		note.AuthorHandle = defaultHandle
	}
	if note.AuthorHandle == "" && allowProfileFetch && note.AuthorID != "" {
		// 优先用作者 xsecToken；笔记 URL 的 xsec_token 属于笔记本身，
		// 用到主页链接上可能落登录页或首页，解析出错误的小红书号。
		token := note.AuthorToken
		if token == "" {
			if u, err := url.Parse(finalURL); err == nil {
				token = u.Query().Get("xsec_token")
			}
		}
		profileURL := xhsProfilePageURL(xhsUserNoteBase, note.AuthorID, token)
		note.AuthorHandle = d.fetchProfileRedID(ctx, profileURL, cookie)
	}

	// 视频笔记但没取到直链时给出可定位的告警：streams 为空表示页面结构
	// 变更；非空表示现有编码/字段都没命中，需按这些键补充解析。
	if note.hasVideo && note.VideoURL == "" {
		slog.Warn("笔记包含视频但未取到播放地址",
			"note", note.ID, "streams", note.videoStreamKeys)
	}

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
	counts, files, records := d.downloadTasks(ctx, tasks, workKey, finalURL, force)

	res := result.FromCounts(counts)
	d.recordHistory(workKey, note, res, records)
	res.Posts = []result.Post{{
		Site:         xhsSite,
		WorkID:       note.ID,
		AuthorID:     note.AuthorID,
		Author:       note.Author,
		AuthorHandle: note.AuthorHandle,
		Title:        baseTitle,
		CaptionText:  captionText,
		Status:       res.Status,
		Files:        files,
	}}
	return res
}

// resolveShortLink 不带 Cookie 请求短链，跟随重定向后返回最终 URL。
//
// 只看最终地址，不读取响应体：页面内容随后带着 Cookie 再请求一次。
// 瞬时网络错误与 5xx 按 pageBackoff 重试；406/429/461/471 直接进入风控冷却。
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
		if isRiskStatus(status) {
			verifyURL := riskVerifyURL(status, resp.Header)
			if verifyURL == "" {
				verifyURL = verifyLinkFromURL(finalURL)
			}
			d.noteRisk(fmt.Sprintf("HTTP %d", status), retryAfter(resp.Header), verifyURL)
			_ = resp.Close()
			return "", errRiskControl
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
	cookieHeader := d.cookieForHost(hostOf(rawURL), cookie)
	var lastErr error
	status := 0
	for attempt := 0; attempt < pageAttempts; attempt++ {
		resp, err := d.HTTP.Get(ctx, httpclient.Request{
			URL:    ensureHTTPS(rawURL),
			Header: pageHeaders(),
			Cookie: cookieHeader,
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
		if isRiskStatus(status) {
			verifyURL := riskVerifyURL(status, resp.Header)
			if verifyURL == "" {
				verifyURL = verifyLinkFromURL(finalURL)
			}
			d.noteRisk(fmt.Sprintf("HTTP %d", status), retryAfter(resp.Header), verifyURL)
			return body, finalURL, status, nil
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

// retryAfter 解析 Retry-After，支持秒数与 HTTP 日期；无效时返回 0。
func retryAfter(header http.Header) time.Duration {
	if header == nil {
		return 0
	}
	value := strings.TrimSpace(header.Get("Retry-After"))
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds <= 0 {
			return 0
		}
		return time.Duration(seconds) * time.Second
	}
	if when, err := http.ParseTime(value); err == nil {
		if d := time.Until(when); d > 0 {
			return d
		}
	}
	return 0
}

// pageDelays 返回笔记页请求间隔，配置非法时回退到默认 2–5 秒。
func (d *Downloader) pageDelays() (time.Duration, time.Duration) {
	minDelay, maxDelay := pageDelayMin, pageDelayMax
	if d.PageDelayMin > 0 {
		minDelay = d.PageDelayMin
	}
	if d.PageDelayMax > 0 {
		maxDelay = d.PageDelayMax
	}
	if maxDelay < minDelay {
		maxDelay = minDelay
	}
	return minDelay, maxDelay
}

// waitPage 让连续笔记页请求按配置间隔等待，返回是否可以继续。
func (d *Downloader) waitPage(ctx context.Context) bool {
	d.pageMu.Lock()
	defer d.pageMu.Unlock()

	if !d.lastPage.IsZero() {
		minDelay, maxDelay := d.pageDelays()
		target := minDelay
		if span := maxDelay - minDelay; span > 0 {
			target += time.Duration(rand.N(int(span)))
		}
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
		rec.AuthorHandle = note.AuthorHandle
		baseTitle, fromBody := resolveBasenameSource(note)
		rec.Title = baseTitle
		rec.CaptionText = baseTitle
		if fromBody {
			rec.CaptionText = strings.ReplaceAll(rec.CaptionText, "#", "$")
		}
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
// 不在此硬编码，避免与 TLS 指纹版本错配；其余浏览器头与 Chrome133 对齐。
func pageHeaders() http.Header {
	header := browserHeaders()
	header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8,application/signed-exchange;v=b3;q=0.7")
	header.Set("Sec-Fetch-Dest", "document")
	header.Set("Sec-Fetch-Mode", "navigate")
	header.Set("Sec-Fetch-Site", "none")
	header.Set("Sec-Fetch-User", "?1")
	header.Set("Upgrade-Insecure-Requests", "1")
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

// resolveBasenameSource 解析目录基名：title → desc（前 30 字）→ tagList → "xhs"，
// 同时报告基名是否来自正文/标签（而非标题）。
func resolveBasenameSource(note *Note) (string, bool) {
	if title := strings.TrimSpace(note.Title); title != "" {
		if cleaned := fsutil.SanitizeFilename(title, "", 0); cleaned != "" {
			return cleaned, false
		}
	}

	if desc := strings.TrimSpace(note.Desc); desc != "" {
		desc = tagMarkerPattern.ReplaceAllString(desc, "#$1")
		if runes := []rune(desc); len(runes) > 30 {
			desc = string(runes[:30])
		}
		if cleaned := fsutil.SanitizeFilename(desc, "", 0); cleaned != "" {
			return cleaned, true
		}
	}

	if len(note.tags) > 0 {
		parts := make([]string, len(note.tags))
		for index, tag := range note.tags {
			parts[index] = "#" + tag
		}
		if cleaned := fsutil.SanitizeFilename(strings.Join(parts, "_"), "", 0); cleaned != "" {
			return cleaned, true
		}
	}
	return "xhs", false
}

// riskPageReason 返回需要冷却的验证类风控原因；登录墙不计入，避免普通
// 未登录状态也进入长时间冷却。
func riskPageReason(html, finalURL string) string {
	if strings.Contains(html, "验证码") || strings.Contains(html, "访问过于频繁") {
		return "验证页面"
	}
	u, err := url.Parse(strings.ToLower(finalURL))
	if err != nil {
		return ""
	}
	hostpath := u.Host + u.Path
	if strings.Contains(hostpath, "verify") || strings.Contains(hostpath, "captcha") {
		return "验证页面"
	}
	return ""
}

// isLoginPageURL 判断落地页是否被重定向到登录页。
func isLoginPageURL(rawURL string) bool {
	u, err := url.Parse(strings.ToLower(rawURL))
	if err != nil {
		return false
	}
	return strings.Contains(u.Host+u.Path, "/login")
}

// detectRiskControl 综合文案与重定向落地页判断是否触发风控或登录墙。
//
// 重定向只看 host+path，不看 query：小红书 404 落地页的 query 带
// verifyMsg=，全串匹配会误报成验证页并掩盖真实原因。
func detectRiskControl(html, finalURL string) bool {
	if riskPageReason(html, finalURL) != "" {
		return true
	}
	u, err := url.Parse(strings.ToLower(finalURL))
	if err != nil {
		return false
	}
	return strings.Contains(u.Host+u.Path, "/login")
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
