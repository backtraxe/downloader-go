package douyin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/backtraxe/downloader-go/internal/cookies"
	"github.com/backtraxe/downloader-go/internal/douyinsign"
	"github.com/backtraxe/downloader-go/internal/history"
	"github.com/backtraxe/downloader-go/internal/httpclient"
	"github.com/backtraxe/downloader-go/internal/progress"
	"github.com/backtraxe/downloader-go/internal/result"
)

const (
	defaultUserWorkLimit = 50
	defaultUserPageDelay = 1500 * time.Millisecond
	defaultUserWorkDelay = 500 * time.Millisecond
)

var (
	userAPIBase     = "https://www.douyin.com"
	userPagePath    = "/aweme/v1/web/aweme/post/"
	userInfoAPIBase = "https://www.iesdouyin.com"
	userInfoAPIPath = "/web/api/v2/user/info/"
)

// IsUserProfileURL 判断是否为抖音用户主页。
func IsUserProfileURL(rawURL string) bool {
	return UserProfileID(rawURL) != ""
}

// UserProfileID 提取抖音主页 URL 中的 sec_uid。
//
// 兼容 App 分享短链展开后的 iesdouyin.com/share/user/<sec_uid> 形式；
// 若分享地址只有 sec_uid 查询参数，也从参数中取。
func UserProfileID(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	path := strings.Trim(u.Path, "/")
	lowerPath := strings.ToLower(path)
	isDouyin := host == "douyin.com" || strings.HasSuffix(host, ".douyin.com")
	isIesDouyin := host == "iesdouyin.com" || strings.HasSuffix(host, ".iesdouyin.com")

	id := ""
	switch {
	case isDouyin && strings.HasPrefix(lowerPath, "user/"):
		id = path[len("user/"):]
	case (isDouyin || isIesDouyin) && (lowerPath == "share/user" || strings.HasPrefix(lowerPath, "share/user/")):
		id = strings.TrimPrefix(path[len("share/user"):], "/")
		if id == "" {
			id = u.Query().Get("sec_uid")
		}
	}
	if id == "" {
		return ""
	}
	if index := strings.IndexByte(id, '/'); index >= 0 {
		id = id[:index]
	}
	return id
}

func (d *Downloader) userLimit() int {
	if d.UserLimit > 0 {
		return d.UserLimit
	}
	return defaultUserWorkLimit
}

func (d *Downloader) userPageDelay() time.Duration {
	if d.UserPageDelay > 0 {
		return d.UserPageDelay
	}
	return defaultUserPageDelay
}

func (d *Downloader) userWorkDelay() time.Duration {
	if d.UserWorkDelay > 0 {
		return d.UserWorkDelay
	}
	return defaultUserWorkDelay
}

type userAweme struct {
	aweme  *Aweme
	detail map[string]any
}

// DownloadUser 下载指定用户主页的新作品。
//
// 按平台接口顺序（通常新到旧）分页，并把页游标写入 history.json。命中历史的
// 作品不计入 userLimit；同一页内剩余作品会继续处理，避免只保存下一页游标
// 时漏掉本页尚未处理的作品。默认每次最多处理 50 个未跳过作品。
func (d *Downloader) DownloadUser(ctx context.Context, rawURL, cookie string, force bool) result.Result {
	if ctx == nil {
		ctx = context.Background()
	}
	if d == nil || d.HTTP == nil {
		return failed("下载客户端未配置")
	}
	secUID := UserProfileID(rawURL)
	if secUID == "" {
		return failed("无法从用户主页 URL 提取用户 ID")
	}
	jar, _, err := cookies.ParseMap(cookie)
	if err != nil {
		return failed("解析 Cookie 失败")
	}
	if douyinsign.PickUIFID(jar) == "" {
		return failed("缺少 UIFID（或 UIFID_TEMP），无法生成抖音签名，" + cookieRefreshHint)
	}
	authorKey := history.AuthorKey("douyin", secUID)
	cursor := int64(0)
	profileHandle := ""
	if d.History != nil {
		if rec, ok, err := d.History.GetAuthor(authorKey); err == nil && ok {
			if rec.HasMore {
				if saved, parseErr := strconv.ParseInt(rec.Cursor, 10, 64); parseErr == nil {
					cursor = saved
				}
			}
			if rec.AuthorHandleVersion >= history.AuthorHandleCacheVersion {
				profileHandle = rec.AuthorHandle
			}
		}
	}
	if profileHandle == "" {
		profileHandle = d.fetchUserInfoHandle(ctx, secUID, cookie)
	}
	progress.Report(ctx, "开始批量下载抖音用户作品："+rawURL)

	var posts []result.Post
	var counts result.Counts
	processed := 0

	for page := 0; ; page++ {
		if page > 0 && !d.waitUser(ctx, d.userPageDelay()) {
			break
		}
		items, next, hasMore, err := d.fetchUserPostPage(ctx, secUID, cookie, cursor, 18)
		if err != nil {
			if len(posts) == 0 {
				return failed("获取用户作品列表失败: " + err.Error())
			}
			counts.Failed++
			break
		}
		if len(items) == 0 {
			d.saveUserCursor(authorKey, secUID, profileHandle, 0, false)
			break
		}

		if profileHandle == "" {
			for _, item := range items {
				if item.aweme != nil && item.aweme.AuthorSecUID != "" {
					profileHandle = d.fetchUserInfoHandle(ctx, item.aweme.AuthorSecUID, cookie)
					if profileHandle != "" {
						break
					}
				}
			}
		}
		for index := range items {
			if items[index].aweme == nil {
				continue
			}
			if items[index].aweme.AuthorHandle == "" {
				items[index].aweme.AuthorHandle = profileHandle
			}
			if profileHandle == "" && items[index].aweme.AuthorHandle != "" {
				profileHandle = items[index].aweme.AuthorHandle
			}
		}
		limitReached := false
		pageCompleted := true
		for index, item := range items {
			res := d.downloadUserAweme(ctx, item, rawURL, force)
			posts = append(posts, res.Posts...)
			addUserCounts(&counts, res.Status)
			if res.Status != result.Skipped {
				processed++
			}
			if processed >= d.userLimit() {
				limitReached = true
				if index < len(items)-1 {
					// 上限打断本页时回退到当前页游标，下次重取本页，
					// 由历史跳过已处理作品后继续剩余内容。
					pageCompleted = false
				}
				break
			}
			if res.Status != result.Skipped && index < len(items)-1 && !d.waitUser(ctx, d.userWorkDelay()) {
				pageCompleted = false
				break
			}
		}
		progress.Report(ctx, fmt.Sprintf("抖音用户主页：已处理 %d 个作品，跳过 %d 个", processed, counts.Skipped))

		cursorToSave := next
		hasMoreToSave := hasMore
		if !pageCompleted {
			cursorToSave = cursor
			hasMoreToSave = true
		}
		d.saveUserCursor(authorKey, secUID, profileHandle, cursorToSave, hasMoreToSave)
		if !pageCompleted || limitReached || !hasMore || next == cursor {
			break
		}
		cursor = next
	}

	res := result.FromCounts(counts)
	res.Posts = posts
	if len(posts) == 0 && res.Status == result.NoMedia {
		res.Message = "用户主页未返回作品"
	}
	return res
}

// fetchUserInfoHandle 从用户信息接口读取抖音号；失败时返回空串，不影响作品下载。
func (d *Downloader) fetchUserInfoHandle(ctx context.Context, secUID, cookie string) string {
	query := url.Values{}
	query.Set("sec_uid", secUID)
	header := http.Header{}
	header.Set("Accept", "application/json, text/plain, */*")
	header.Set("Referer", "https://www.douyin.com/")
	resp, err := d.HTTP.Get(ctx, httpclient.Request{
		URL:    strings.TrimRight(userInfoAPIBase, "/") + userInfoAPIPath + "?" + query.Encode(),
		Header: header,
		Cookie: cookie,
	})
	if err != nil {
		return ""
	}
	defer resp.Close()
	if resp.StatusCode >= http.StatusBadRequest {
		return ""
	}
	body, err := resp.ReadAll(maxPageBytes)
	if err != nil {
		return ""
	}
	return parseUserInfoHandle(body)
}

// parseUserInfoHandle 解析用户信息接口响应中的抖音号。
func parseUserInfoHandle(body []byte) string {
	var top map[string]any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&top); err != nil {
		return ""
	}
	for _, key := range []string{"user_info", "userInfo"} {
		if info, ok := top[key].(map[string]any); ok {
			if handle := authorHandleFrom(info); handle != "" {
				return handle
			}
		}
	}
	return ""
}

func authorHandleVersion(handle string) int {
	if handle == "" {
		return 0
	}
	return history.AuthorHandleCacheVersion
}

func (d *Downloader) saveUserCursor(authorKey, secUID, authorHandle string, cursor int64, hasMore bool) {
	if d.History == nil || authorKey == "" {
		return
	}
	_ = d.History.SaveAuthor(history.AuthorRecord{
		Key:                 authorKey,
		Site:                "douyin",
		AuthorID:            secUID,
		AuthorHandle:        authorHandle,
		AuthorHandleVersion: authorHandleVersion(authorHandle),
		Cursor:              strconv.FormatInt(cursor, 10),
		HasMore:             hasMore,
	})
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

func (d *Downloader) downloadUserAweme(ctx context.Context, item userAweme, referer string, force bool) result.Result {
	if item.aweme == nil {
		return failed("用户作品数据为空")
	}
	if item.aweme.ID == "" {
		item.aweme.ID = firstString(item.detail, "aweme_id", "awemeId")
	}
	if item.aweme.ID == "" {
		return failed("用户作品缺少作品 ID")
	}
	if len(item.aweme.Images) == 0 {
		if video, ok := item.detail["video"].(map[string]any); ok {
			playURLs := videoPlayURLs(video)
			if len(playURLs) == 0 && item.aweme.VideoURL != "" && !strings.Contains(item.aweme.VideoURL, playWatermarkMark) {
				playURLs = []string{item.aweme.VideoURL}
			}
			if len(playURLs) > 0 {
				return d.downloadVideoAweme(ctx, item.aweme, item.aweme.ID, playURLs, force)
			}
		}
	}
	return d.downloadAwemeNote(ctx, item.aweme, item.aweme.ID, referer, force)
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

// fetchUserPostPage 拉取一页用户作品。签名复用详情接口的 a_bogus +
// x-secsdk-web-signature 组合，分页参数为 sec_user_id/max_cursor/count。
func (d *Downloader) fetchUserPostPage(ctx context.Context, secUID, cookie string, cursor int64, count int) ([]userAweme, int64, bool, error) {
	jar, _, err := cookies.ParseMap(cookie)
	if err != nil {
		return nil, 0, false, err
	}
	uifid := douyinsign.PickUIFID(jar)
	if uifid == "" {
		return nil, 0, false, fmt.Errorf("缺少 UIFID")
	}
	now := d.now()
	signer := d.signer()
	params := make([][2]string, 0, len(apiBaseParams)+13)
	params = append(params, apiBaseParams...)
	params = append(params,
		[2]string{"sec_user_id", secUID},
		[2]string{"max_cursor", strconv.FormatInt(cursor, 10)},
		[2]string{"count", strconv.Itoa(count)},
		[2]string{"locate_query", "false"},
		[2]string{"show_live_replay_strategy", "1"},
		[2]string{"need_time_list", "1"},
		[2]string{"time_list_query", "0"},
		[2]string{"whale_cut_token", ""},
		[2]string{"cut_version", "1"},
		[2]string{"publish_video_strategy_type", "2"},
		[2]string{"msToken", msToken(jar, signer.RNG)},
	)
	query := encodeQuery(params)
	bogus, err := signer.GetValue(query, douyinsign.SignOptions{NowMS: now.UnixMilli()})
	if err != nil {
		return nil, 0, false, err
	}
	pairs := append([][2]string{}, params...)
	pairs = append(pairs, [2]string{"a_bogus", bogus})
	if fp := jar["s_v_web_id"]; fp != "" {
		pairs = append(pairs, [2]string{"verifyFp", fp}, [2]string{"fp", fp})
	}
	signedQuery, _, signedHeaders := douyinsign.Sign(pairs, uifid, now.Unix())

	header := http.Header{}
	header.Set("User-Agent", douyinUserAgent)
	header.Set("Accept", "application/json, text/plain, */*")
	header.Set("Referer", "https://www.douyin.com/")
	for name, value := range signedHeaders {
		header.Set(name, value)
	}

	var lastErr error
	for attempt := 0; attempt < pageAttempts; attempt++ {
		resp, err := d.HTTP.Get(ctx, httpclient.Request{
			URL:    userAPIBase + userPagePath + "?" + signedQuery,
			Header: header,
			Cookie: cookie,
		})
		if err != nil {
			lastErr = err
			if d.canRetry(attempt, pageAttempts, ctx) && httpclient.IsTransient(err) {
				d.sleep(backoffFor(pageBackoff, attempt))
				continue
			}
			return nil, 0, false, err
		}
		body, readErr := resp.ReadAll(maxPageBytes)
		status := resp.StatusCode
		_ = resp.Close()
		if readErr != nil {
			return nil, 0, false, readErr
		}
		if status >= 400 {
			lastErr = fmt.Errorf("用户作品接口 HTTP %d", status)
			if d.canRetry(attempt, pageAttempts, ctx) && httpclient.IsTransientStatus(status) {
				d.sleep(backoffFor(pageBackoff, attempt))
				continue
			}
			return nil, 0, false, lastErr
		}

		var top map[string]any
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.UseNumber()
		if err := dec.Decode(&top); err != nil {
			return nil, 0, false, err
		}
		if code := valueString(top["status_code"]); code != "" && code != "0" {
			return nil, 0, false, fmt.Errorf("用户作品接口 status_code=%s", code)
		}
		var items []userAweme
		if list, ok := top["aweme_list"].([]any); ok {
			for _, raw := range list {
				detail, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				items = append(items, userAweme{aweme: awemeFromDetail(detail), detail: detail})
			}
		}
		next := int64(0)
		if cursorText := valueString(top["max_cursor"]); cursorText != "" {
			next, _ = strconv.ParseInt(cursorText, 10, 64)
		}
		hasMore := false
		switch value := top["has_more"].(type) {
		case bool:
			hasMore = value
		case json.Number:
			hasMore = value.String() == "1"
		case string:
			hasMore = value == "1" || value == "true"
		}
		return items, next, hasMore, nil
	}
	return nil, 0, false, lastErr
}
