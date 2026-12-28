// Package generic 实现通用网页媒体抓取后端：请求任意网页，按 DOM 顺序
// 提取图片/视频直链，按序号落盘并过滤站点装饰资源。
//
// 口径沿用 Python 版 core/1024_downloader.py：标题取 <title> 并去掉站点
// 后缀，标题中的“正文 来自 作者 - 站点”尾巴用于提取作者；媒体文件命名为
// 001、002……，下载阶段按 URL/Content-Type 校正扩展名；落盘后短边 <300px
// 或体积 <20KB 的图片判为装饰图删除，并写隐藏的 .<序号>.skip 标记避免
// 重跑时重复下载。所有请求都走调用方注入的 httpclient.Client。
package generic

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/PuerkitoBio/goquery"

	"github.com/backtraxe/downloader-go/internal/fsutil"
	"github.com/backtraxe/downloader-go/internal/history"
	"github.com/backtraxe/downloader-go/internal/httpclient"
	"github.com/backtraxe/downloader-go/internal/media"
	"github.com/backtraxe/downloader-go/internal/result"
	"github.com/backtraxe/downloader-go/internal/sites"
)

const (
	// totalConcurrency 是单页媒体的总并发下载上限。
	totalConcurrency = 5
	// hostConcurrency 是同一图床的并发上限。CDN 会间歇拒绝突发 TLS 握手，
	// 按 host 排队后跨 host 仍可并行。
	hostConcurrency = 2

	// 与 Python 版保持一致的装饰图阈值：尺寸可解析时短边 <300px，
	// 解析失败时体积 <20KB。
	minImageDimension = 300
	minImageBytes     = 20 * 1024

	// maxPageBytes 限制单个页面响应体，避免异常站点把内存打满。
	maxPageBytes = 16 << 20
)

// CandidateResolver returns extra media candidates for one downloaded page.
type CandidateResolver func(ctx context.Context, doc *goquery.Document, rawURL string) []Candidate

// Downloader is the generic web media backend.
type Downloader struct {
	HTTP    *httpclient.Client
	DataDir string
	// History enables work-ID history for special pages such as YouTube posts.
	History *history.Store
	// Resolve lets callers inject extra candidates after the DOM pass.
	Resolve CandidateResolver
}

// Download 请求网页、解析媒体候选并并发下载，返回统一的 result.Result。
//
// force=true 时绕过“已存在/已判定为装饰图”的幂等判断，由
// httpclient.DownloadFile 原子覆盖旧产物。
func (d *Downloader) Download(ctx context.Context, rawURL string, force bool) result.Result {
	if ctx == nil {
		ctx = context.Background()
	}
	if d == nil || d.HTTP == nil {
		return result.Result{Status: result.Failed, Message: "下载客户端未配置"}
	}

	site := sites.Detect(rawURL)
	resp, err := d.HTTP.Get(ctx, httpclient.Request{URL: rawURL})
	if err != nil {
		return result.Result{Status: result.Failed, Message: "获取页面失败: " + err.Error()}
	}
	defer resp.Close()
	if err := resp.RaiseForStatus(); err != nil {
		return result.Result{Status: result.Failed, Message: "获取页面失败: " + err.Error()}
	}
	body, err := resp.ReadAll(maxPageBytes)
	if err != nil {
		return result.Result{Status: result.Failed, Message: "读取页面失败: " + err.Error()}
	}
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
	if err != nil {
		return result.Result{Status: result.Failed, Message: "解析页面失败: " + err.Error()}
	}

	// 作者需要原始标题里的“- 站点”尾巴，因此单独取一次；ExtractTitle
	// 返回的已清理标题用于目录名，避免作者信息在路径里重复一层。
	rawTitle := strings.TrimSpace(doc.Find("title").First().Text())
	title := ExtractTitle(doc)
	author := extractEmbeddedAuthor(doc)
	if author == "" {
		author = extractDOMAuthor(doc)
	}
	if author == "" {
		author = ExtractAuthor(rawTitle, site)
	}

	var postMeta *youtubePost
	if IsYouTubePostURL(rawURL) {
		if parsed, ok := parseYouTubePost(doc, rawURL); ok {
			postMeta = &parsed
		}
	}
	captionText := ""
	authorHandle := ""
	workID := ""
	if postMeta != nil {
		if postMeta.Author != "" {
			author = postMeta.Author
		}
		if postMeta.Title != "" {
			title = postMeta.Title
		}
		captionText = strings.TrimSpace(postMeta.CaptionText)
		if captionText == "" {
			captionText = title
		}
		captionText = strings.ReplaceAll(captionText, "#", "$")
		authorHandle = postMeta.AuthorID
		workID = postMeta.PostID
	}

	if postMeta != nil && postMeta.PostID != "" && d.History != nil && !force {
		if rec, ok, err := d.History.ExistingWork(history.WorkKey(site, "", postMeta.PostID)); err == nil && ok {
			cachedTitle := rec.Title
			if cachedTitle == "" {
				cachedTitle = title
			}
			cachedCaption := rec.CaptionText
			if cachedCaption == "" {
				cachedCaption = captionText
			}
			cachedAuthor := rec.Author
			if cachedAuthor == "" {
				cachedAuthor = author
			}
			cachedHandle := rec.AuthorHandle
			if cachedHandle == "" {
				cachedHandle = authorHandle
			}
			return result.Result{
				Status:  result.Skipped,
				Message: "已下载过: " + cachedTitle,
				Posts: []result.Post{{
					Site:         site,
					WorkID:       postMeta.PostID,
					AuthorID:     rec.AuthorID,
					Author:       cachedAuthor,
					AuthorHandle: cachedHandle,
					Title:        cachedTitle,
					CaptionText:  strings.ReplaceAll(cachedCaption, "#", "$"),
					Status:       result.Skipped,
				}},
			}
		}
	}

	dirTitle := title
	suffixID := fsutil.ExtractURLNumericID(rawURL)
	if postMeta != nil && postMeta.PostID != "" {
		suffixID = postMeta.PostID
	} else if id := YouTubePostID(rawURL); id != "" {
		suffixID = id
	}
	if suffixID != "" {
		dirTitle = title + "_" + suffixID
	}
	// 全站统一布局：<dataDir>/download/<site>[/<author>]/<title>。
	root := filepath.Join(d.DataDir, "download")
	dir := fsutil.BuildDownloadDir(root, site, dirTitle, author)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return result.Result{Status: result.Failed, Message: "创建目录失败: " + err.Error()}
	}

	// 装饰资源在编号前剔除：序号必须连续，不能先按 DOM 顺序编号再过滤。
	var candidates []Candidate
	if postMeta != nil && len(postMeta.Images) > 0 {
		candidates = postMeta.Images
	} else {
		candidates = d.collectCandidates(ctx, doc, rawURL, site)
	}
	kept := make([]Candidate, 0, len(candidates))
	filtered := 0
	for _, candidate := range candidates {
		if media.IsDecorativeName(candidateName(candidate.URL)) {
			filtered++
			continue
		}
		kept = append(kept, candidate)
	}
	candidates = kept
	if len(candidates) == 0 {
		return result.FromCounts(result.Counts{Filtered: filtered})
	}

	counts, files := d.downloadAll(ctx, candidates, rawURL, dir, force)
	counts.Filtered += filtered
	res := result.FromCounts(counts)
	res.Posts = []result.Post{{
		Site:         site,
		WorkID:       workID,
		Author:       author,
		AuthorHandle: authorHandle,
		Title:        title,
		CaptionText:  captionText,
		Status:       res.Status,
		Files:        files,
	}}
	if postMeta != nil && postMeta.PostID != "" {
		d.recordPostHistory(site, *postMeta, author, authorHandle, title, captionText, res, files)
	}
	return res
}

// recordPostHistory 为 YouTube 社区帖子记录作品历史，支持重复链接跳过与
// /resend 重新上传。仅在本次真正写入文件时标记 Complete。
func (d *Downloader) recordPostHistory(
	site string,
	post youtubePost,
	author, authorHandle, title, captionText string,
	res result.Result,
	files []string,
) {
	if d.History == nil || post.PostID == "" {
		return
	}
	workKey := history.WorkKey(site, "", post.PostID)
	if workKey == "" {
		return
	}
	now := time.Now().UTC()
	err := d.History.Update(workKey, func(rec *history.WorkRecord) {
		rec.Site = site
		rec.WorkID = post.PostID
		rec.AuthorID = post.AuthorID
		rec.Author = author
		rec.AuthorHandle = authorHandle
		rec.Title = title
		rec.CaptionText = captionText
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
		if res.Status == result.Failed {
			rec.LastError = res.Message
		}
		rec.Attempts++
		rec.LastAttemptAt = now
		if res.Status == result.Downloaded || res.Status == result.Partial {
			rec.LastSuccessAt = now
		}
		rec.Complete = res.Status == result.Downloaded
	})
	if err != nil {
		// 历史写入失败不影响本次下载结果。
		_ = err
	}
}

// collectCandidates 组合候选三段管线：DOM 提取 → 外部候选注入 → 酷安
// 压缩图升级。集中成函数是为了让组合可被单测钉住：升级调用点一旦被删，
// 仅有的 URL 映射测试仍会全绿，酷安用户会静默拿到压缩图。
func (d *Downloader) collectCandidates(ctx context.Context, doc *goquery.Document, rawURL, site string) []Candidate {
	candidates := ExtractCandidates(doc, rawURL)
	if d.Resolve != nil {
		candidates = append(candidates, d.Resolve(ctx, doc, rawURL)...)
	}
	return UpgradeCoolapkCandidates(candidates, site)
}

// outcome 是单个候选的下载结论。
type outcome int

const (
	outcomeDownloaded outcome = iota
	outcomeSkipped
	outcomeFiltered
	outcomeFailed
)

// downloadJob 是一个待下载候选及其调度信息。
type downloadJob struct {
	index     int
	candidate Candidate
	host      string
}

// downloadAll 用固定 worker pool 下载全部候选。

// 总并发 5，同一 host 最多 2 路；worker 只领取 host 名额未满的候选，
// 不会因为某个 host 排队而阻塞其他 host。结果按候选原始顺序汇总。
func (d *Downloader) downloadAll(
	ctx context.Context,
	candidates []Candidate,
	pageURL, dir string,
	force bool,
) (result.Counts, []string) {
	var counts result.Counts
	files := make([]string, len(candidates))
	kept := make([]bool, len(candidates))
	if len(candidates) == 0 {
		return counts, nil
	}

	// 不覆盖 User-Agent：httpclient.Client 会补上与 TLS 指纹同版本的
	// profile UA，后端口径覆盖会造成 UA/指纹错配。
	header := http.Header{}
	header.Set("Referer", pageURL)

	hostJobs := make(map[string][]downloadJob)
	for index, candidate := range candidates {
		host := ""
		if u, err := url.Parse(candidate.URL); err == nil {
			host = u.Host
		}
		hostJobs[host] = append(hostJobs[host], downloadJob{
			index: index, candidate: candidate, host: host,
		})
	}
	remaining := len(candidates)
	readyHosts := make([]string, 0, len(hostJobs))
	hostReady := make(map[string]bool, len(hostJobs))
	for host := range hostJobs {
		readyHosts = append(readyHosts, host)
		hostReady[host] = true
	}

	workerCount := totalConcurrency
	if len(candidates) < workerCount {
		workerCount = len(candidates)
	}

	var (
		mu           sync.Mutex
		cond         = sync.NewCond(&mu)
		inFlightHost = make(map[string]int)
		wg           sync.WaitGroup
	)

	worker := func() {
		defer wg.Done()
		for {
			mu.Lock()
			for len(readyHosts) == 0 {
				if remaining == 0 {
					mu.Unlock()
					return
				}
				cond.Wait()
			}

			host := readyHosts[0]
			job := hostJobs[host][0]
			hostJobs[host] = hostJobs[host][1:]
			inFlightHost[host]++
			remaining--
			if len(hostJobs[host]) == 0 || inFlightHost[host] >= hostConcurrency {
				readyHosts = readyHosts[1:]
				hostReady[host] = false
			}
			mu.Unlock()

			got, saved := d.downloadOne(ctx, job.candidate, job.index+1, dir, force, header)

			mu.Lock()
			inFlightHost[host]--
			switch got {
			case outcomeDownloaded:
				counts.Downloaded++
				files[job.index] = saved
				kept[job.index] = true
			case outcomeSkipped:
				counts.Skipped++
			case outcomeFiltered:
				counts.Filtered++
			case outcomeFailed:
				counts.Failed++
			}
			if len(hostJobs[host]) > 0 && inFlightHost[host] < hostConcurrency && !hostReady[host] {
				readyHosts = append(readyHosts, host)
				hostReady[host] = true
			}
			cond.Broadcast()
			mu.Unlock()
		}
	}

	wg.Add(workerCount)
	for i := 0; i < workerCount; i++ {
		go worker()
	}
	wg.Wait()

	paths := make([]string, 0, len(files))
	for index, ok := range kept {
		if ok {
			paths = append(paths, files[index])
		}
	}
	return counts, paths
}

// downloadOne 处理单个候选：幂等判断、下载与落盘后装饰图判定。
func (d *Downloader) downloadOne(
	ctx context.Context,
	candidate Candidate,
	number int,
	dir string,
	force bool,
	header http.Header,
) (outcome, string) {
	// 占位扩展名必须跟随候选的媒体种类：实况视频等 mp4 候选要用视频
	// 序号落盘——001.jpg 与 001.mp4 是两种产物，ExistingByStem 只认同类。
	// 固定 .jpg 占位会让视频永远算“未下载”，重跑时以 <stem>_1.mp4 堆积。
	ext := candidate.Kind
	if len(ext) < 2 || ext[0] != '.' {
		ext = ".jpg"
	}
	target := filepath.Join(dir, fmt.Sprintf("%03d%s", number, ext))
	marker := filepath.Join(dir, fmt.Sprintf(".%03d.skip", number))

	if !force {
		// 同一序号已有同类扩展名产物（001.jpg / 001.png）即视为已下载。
		if _, exists := fsutil.ExistingByStem(target); exists {
			return outcomeSkipped, ""
		}
		// 上一次判定为装饰图的标记：只有标记里的 URL 与当前候选一致才
		// 跳过；序号被新图复用时旧结论失效，删除标记后重新下载。
		if data, err := os.ReadFile(marker); err == nil {
			if strings.TrimSpace(string(data)) == candidate.URL {
				return outcomeSkipped, ""
			}
			_ = os.Remove(marker)
		}
	}

	saved, err := d.HTTP.DownloadFile(ctx, candidate.URL, target, httpclient.DownloadOptions{
		Header: header,
		Force:  force,
		Filter: func(contentType string) error {
			if media.IsHTMLContent(contentType) {
				return fmt.Errorf("响应为 HTML 页面（非媒体直链或被风控拦截）")
			}
			return nil
		},
	})
	if err != nil {
		return outcomeFailed, ""
	}

	// 视频不过滤：短视频也可能很小，尺寸判定只适用于图片。
	if isVideoExtension(filepath.Ext(saved)) {
		clearSkipMarker(marker)
		return outcomeDownloaded, saved
	}
	if media.IsDecorativeFile(saved, minImageDimension, minImageBytes) {
		if err := os.Remove(saved); err != nil {
			return outcomeFailed, ""
		}
		// 标记写入失败不影响本次结论；下次运行会重新下载并再判定。
		_ = os.WriteFile(marker, []byte(candidate.URL), 0o600)
		return outcomeFiltered, ""
	}
	// 序号被新图复用且新图通过判定时，旧的装饰图标记必须失效。
	clearSkipMarker(marker)
	return outcomeDownloaded, saved
}

// clearSkipMarker 删除跳过标记；标记不存在时静默忽略。
func clearSkipMarker(marker string) {
	_ = os.Remove(marker)
}
