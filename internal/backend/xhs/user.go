package xhs

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/backtraxe/downloader-go/internal/xhssign"

	"github.com/backtraxe/downloader-go/internal/cookies"
	"github.com/backtraxe/downloader-go/internal/history"
	"github.com/backtraxe/downloader-go/internal/httpclient"
	"github.com/backtraxe/downloader-go/internal/progress"
	"github.com/backtraxe/downloader-go/internal/result"
)

const (
	xhsUserPath = "/api/sns/web/v1/user_posted"
)

var (
	xhsUserAPIBase   = "https://edith.xiaohongshu.com"
	xhsUserNoteBase  = "https://www.xiaohongshu.com"
	xhsUserProfileRe = regexp.MustCompile(`(?i)^https?://(?:[a-z0-9-]+\.)*(?:xiaohongshu|rednote)\.com(?::\d+)?/user/profile/([a-z0-9]+)`)
)

const (
	defaultXHSUserWorkLimit = 20
	defaultXHSUserPageDelay = 4 * time.Second
)

// IsUserProfileURL 判断是否为小红书/RedNote 用户主页。
func IsUserProfileURL(rawURL string) bool {
	return xhsUserProfileRe.MatchString(rawURL)
}

// UserProfileID 提取主页 URL 中的用户 ID。
func UserProfileID(rawURL string) string {
	match := xhsUserProfileRe.FindStringSubmatch(rawURL)
	if len(match) < 2 {
		return ""
	}
	return match[1]
}

func (d *Downloader) userLimit() int {
	if d.UserLimit > 0 {
		return d.UserLimit
	}
	return defaultXHSUserWorkLimit
}

func (d *Downloader) userPageDelay() time.Duration {
	if d.UserPageDelay > 0 {
		return d.UserPageDelay
	}
	return defaultXHSUserPageDelay
}

type xhsUserPostedResponse struct {
	Success bool   `json:"success"`
	Code    int    `json:"code"`
	Msg     string `json:"msg"`
	Data    struct {
		Notes []struct {
			NoteID    string `json:"note_id"`
			XsecToken string `json:"xsec_token"`
		} `json:"notes"`
		Cursor  string `json:"cursor"`
		HasMore bool   `json:"has_more"`
	} `json:"data"`
}

// DownloadUser 下载指定用户主页的新作品。
//
// 按平台接口默认顺序（通常新到旧）分页。已下载作品命中历史后只跳过、不计入
// userLimit；整页处理完后才保存下一页游标，避免漏掉同页剩余作品。续传游标
// 存在且 HasMore=true 时从上次位置继续，否则从最新作品重新扫描。
func (d *Downloader) DownloadUser(ctx context.Context, rawURL, cookie string, force bool) result.Result {
	if ctx == nil {
		ctx = context.Background()
	}
	if d == nil || d.HTTP == nil {
		return failed("下载客户端未配置")
	}
	if msg, blocked := d.riskBlocked(); blocked {
		return failed(msg)
	}
	userID := UserProfileID(rawURL)
	if userID == "" {
		return failed("无法从用户主页 URL 提取用户 ID")
	}
	profileToken := ""
	if u, err := url.Parse(rawURL); err == nil {
		profileToken = u.Query().Get("xsec_token")
	}
	authorKey := history.AuthorKey("xiaohongshu", userID)
	cursor := ""
	profileHandle := ""
	if d.History != nil {
		if rec, ok, err := d.History.GetAuthor(authorKey); err == nil && ok {
			if rec.HasMore {
				cursor = rec.Cursor
			}
			if rec.AuthorHandleVersion >= history.AuthorHandleCacheVersion {
				profileHandle = rec.AuthorHandle
			}
		}
	}
	if profileHandle == "" {
		profileHandle = d.fetchUserProfileRedID(ctx, userID, profileToken, cookie)
	}
	progress.Report(ctx, "开始批量下载小红书用户作品："+rawURL)

	var posts []result.Post
	var counts result.Counts
	processed := 0

	for page := 0; ; page++ {
		if msg, blocked := d.riskBlocked(); blocked {
			if len(posts) == 0 {
				return failed(msg)
			}
			res := result.FromCounts(counts)
			res.Posts = posts
			res.Message = msg
			return res
		}
		if page > 0 && !d.waitUserAPI(ctx) {
			break
		}
		referer := xhsProfilePageURL(xhsUserNoteBase, userID, profileToken)
		pageData, err := d.fetchUserPosted(ctx, userID, cursor, cookie, profileToken, referer)
		if err != nil {
			if errors.Is(err, errRiskControl) {
				message := "触发小红书风控，已暂停请求，请稍后重试或刷新 Cookie"
				if msg, blocked := d.riskBlocked(); blocked {
					message = msg
				}
				if len(posts) == 0 {
					return failed(message)
				}
				counts.Failed++
				res := result.FromCounts(counts)
				res.Posts = posts
				res.Message = message
				return res
			}
			if errors.Is(err, errLoginRequired) {
				message := "小红书登录态已失效（Cookie 失效或被强制下线），请重新登录后导入新 Cookie"
				if len(posts) == 0 {
					return failed(message)
				}
				counts.Failed++
				res := result.FromCounts(counts)
				res.Posts = posts
				res.Message = message
				return res
			}
			if len(posts) == 0 {
				return failed("获取用户作品列表失败: " + err.Error())
			}
			counts.Failed++
			break
		}
		if len(pageData.Data.Notes) == 0 {
			d.saveUserCursor(authorKey, userID, profileHandle, "", false)
			break
		}

		limitReached := false
		pageCompleted := true
		notes := pageData.Data.Notes
		for index, note := range notes {
			if ctx.Err() != nil {
				pageCompleted = false
				break
			}
			if note.NoteID == "" {
				counts.Failed++
				processed++
				if processed >= d.userLimit() {
					limitReached = true
					if index < len(notes)-1 {
						pageCompleted = false
					}
					break
				}
				continue
			}
			token := note.XsecToken
			if token == "" {
				token = profileToken
			}
			if d.History != nil {
				key := history.WorkKey(xhsSite, "", note.NoteID)
				if rec, ok, err := d.History.ExistingWork(key); err == nil && ok {
					workID := rec.WorkID
					if workID == "" {
						workID = note.NoteID
					}
					posts = append(posts, result.Post{
						Site:         xhsSite,
						WorkID:       workID,
						AuthorID:     rec.AuthorID,
						Author:       rec.Author,
						AuthorHandle: profileHandle,
						Title:        rec.Title,
						Status:       result.Skipped,
					})
					counts.Skipped++
					continue
				}
			}
			noteURL := fmt.Sprintf("%s/explore/%s?xsec_token=%s&xsec_source=pc_user",
				strings.TrimRight(xhsUserNoteBase, "/"), note.NoteID, url.QueryEscape(token))
			res := d.download(ctx, noteURL, cookie, force, profileHandle, false)
			posts = append(posts, res.Posts...)
			addXHSUserCounts(&counts, res.Status)
			if res.Status != result.Skipped {
				processed++
			}
			if ctx.Err() != nil {
				pageCompleted = false
			}
			if _, blocked := d.riskBlocked(); blocked {
				pageCompleted = false
			}
			if processed >= d.userLimit() {
				limitReached = true
				if index < len(notes)-1 {
					// 上限或取消打断本页时回退到当前页游标，避免漏作品。
					pageCompleted = false
				}
				break
			}
			if !pageCompleted {
				break
			}
		}
		progress.Report(ctx, fmt.Sprintf("小红书用户主页：已处理 %d 个作品，跳过 %d 个", processed, counts.Skipped))

		nextCursor := pageData.Data.Cursor
		if pageData.Data.HasMore && nextCursor == cursor {
			// 接口游标未前进时终止，避免单次任务内无限循环；同时清掉游标，
			// 让下次运行从最新作品重新扫描。
			d.saveUserCursor(authorKey, userID, profileHandle, "", false)
			break
		}
		cursorToSave := nextCursor
		hasMoreToSave := pageData.Data.HasMore
		if !pageCompleted {
			cursorToSave = cursor
			hasMoreToSave = true
		}
		d.saveUserCursor(authorKey, userID, profileHandle, cursorToSave, hasMoreToSave)
		if limitReached || !pageData.Data.HasMore || nextCursor == "" {
			break
		}
		cursor = nextCursor
	}

	res := result.FromCounts(counts)
	res.Posts = posts
	if len(posts) == 0 && res.Status == result.NoMedia {
		res.Message = "用户主页未返回作品"
	}
	if msg, blocked := d.riskBlocked(); blocked {
		res.Message = msg
	}
	return res
}

// xhsProfilePageURL 拼接用户主页地址；有 token 时携带 xsec_token。
func xhsProfilePageURL(base, userID, token string) string {
	profileURL := strings.TrimRight(base, "/") + "/user/profile/" + url.PathEscape(userID)
	if token != "" {
		profileURL += "?xsec_token=" + url.QueryEscape(token)
	}
	return profileURL
}

// fetchUserProfileRedID 从用户主页读取小红书号；失败时返回空串，不影响批量下载。
func (d *Downloader) fetchUserProfileRedID(ctx context.Context, userID, profileToken, cookie string) string {
	return d.fetchProfileRedID(ctx, xhsProfilePageURL(xhsUserNoteBase, userID, profileToken), cookie)
}

// xhsProfilePathUserID 提取 /user/profile/<id> 中的 id。
func xhsProfilePathUserID(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	path := strings.TrimRight(u.Path, "/")
	const marker = "/user/profile/"
	index := strings.LastIndex(path, marker)
	if index < 0 {
		return ""
	}
	return path[index+len(marker):]
}

// fetchProfileRedID 请求主页页并解析 redId。
//
// 这是可选的元数据查询，只请求一次且不记录风控冷却：主页返回 429/461 等
// 状态时仅放弃本次取号，不能阻断后续正常下载。若请求被重定向到登录页、
// 首页或其他用户主页，放弃解析，避免把页面上其他人的 redId 当成本作者。
func (d *Downloader) fetchProfileRedID(ctx context.Context, profileURL, cookie string) string {
	cookieHeader := d.cookieForHost(hostOf(profileURL), cookie)
	resp, err := d.HTTP.Get(ctx, httpclient.Request{
		URL:    profileURL,
		Header: pageHeaders(),
		Cookie: cookieHeader,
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
	finalURL := profileURL
	if resp.URL != nil && resp.URL.String() != "" {
		finalURL = resp.URL.String()
	}
	wantUserID := xhsProfilePathUserID(profileURL)
	if wantUserID == "" || xhsProfilePathUserID(finalURL) != wantUserID {
		return ""
	}
	html := string(body)
	if detectRiskControl(html, finalURL) {
		return ""
	}
	return parseProfileRedID(html, wantUserID)
}

func authorHandleVersion(handle string) int {
	if handle == "" {
		return 0
	}
	return history.AuthorHandleCacheVersion
}

func (d *Downloader) saveUserCursor(authorKey, userID, authorHandle, cursor string, hasMore bool) {
	if d.History == nil || authorKey == "" {
		return
	}
	_ = d.History.SaveAuthor(history.AuthorRecord{
		Key:                 authorKey,
		Site:                "xiaohongshu",
		AuthorID:            userID,
		AuthorHandle:        authorHandle,
		AuthorHandleVersion: authorHandleVersion(authorHandle),
		Cursor:              cursor,
		HasMore:             hasMore,
	})
}

func addXHSUserCounts(counts *result.Counts, status result.Status) {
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

func (d *Downloader) waitUserAPI(ctx context.Context) bool {
	delay := d.userPageDelay()
	if delay <= 0 {
		return true
	}
	if delay > time.Second {
		delay += time.Duration(rand.N(int(delay / 2)))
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

// fetchUserPosted 拉取一页用户作品。user_posted 需要 XYW 签名；签名内容
// 与请求 URL 使用同一组有序参数，避免 query 编码不一致。
func (d *Downloader) fetchUserPosted(ctx context.Context, userID, cursor, cookie, profileToken, referer string) (*xhsUserPostedResponse, error) {
	cookieHeader := d.cookieForHost("edith.xiaohongshu.com", cookie)
	jar, _, err := cookies.ParseMap(cookieHeader)
	if err != nil {
		return nil, err
	}
	a1 := jar["a1"]
	if a1 == "" {
		return nil, fmt.Errorf("缺少 a1 Cookie，无法签名用户作品接口")
	}
	params := map[string]string{
		"num":           "30",
		"cursor":        cursor,
		"user_id":       userID,
		"image_formats": "jpg,webp,avif",
	}
	if profileToken != "" {
		params["xsec_token"] = profileToken
		params["xsec_source"] = "pc_user"
	}
	signer := xhssign.NewForA1(a1)
	signed := signer.Sign(xhssign.Request{
		Method:  http.MethodGet,
		URI:     xhsUserPath,
		Params:  params,
		A1:      a1,
		Cookies: jar,
	})
	header := apiHeaders(referer)
	for name, value := range signed.Map() {
		header.Set(name, value)
	}
	if ts, parseErr := strconv.ParseInt(signed.XT, 10, 64); parseErr == nil {
		if rap, rapErr := xhs_rap_param("//edith.xiaohongshu.com"+xhsUserPath, ts); rapErr == nil {
			header.Set("X-Rap-Param", rap)
		}
	}
	content := xhssign.ContentString(http.MethodGet, xhsUserPath, params, "")
	resp, err := d.HTTP.Get(ctx, httpclient.Request{
		URL:    strings.TrimRight(xhsUserAPIBase, "/") + content,
		Header: header,
		Cookie: cookieHeader,
	})
	if err != nil {
		return nil, err
	}
	defer resp.Close()
	if isRiskStatus(resp.StatusCode) {
		verifyURL := riskVerifyURL(resp.StatusCode, resp.Header)
		if verifyURL == "" && resp.URL != nil {
			verifyURL = verifyLinkFromURL(resp.URL.String())
		}
		d.noteRisk(fmt.Sprintf("HTTP %d", resp.StatusCode), retryAfter(resp.Header), verifyURL)
		return nil, errRiskControl
	}
	if resp.StatusCode == http.StatusUnauthorized {
		d.noteRisk("登录态失效", 0, "")
		return nil, errLoginRequired
	}
	if resp.URL != nil {
		if verifyURL := verifyLinkFromURL(resp.URL.String()); verifyURL != "" {
			d.noteRisk("验证页面", 0, verifyURL)
			return nil, errRiskControl
		}
		if isLoginPageURL(resp.URL.String()) {
			d.noteRisk("登录态失效", 0, "")
			return nil, errLoginRequired
		}
	}
	if err := resp.RaiseForStatus(); err != nil {
		return nil, err
	}
	var page xhsUserPostedResponse
	if err := resp.JSON(&page); err != nil {
		return nil, err
	}
	if page.Code == -100 || page.Code == -101 || page.Code == -104 {
		d.noteRisk("登录态失效", 0, "")
		return nil, errLoginRequired
	}
	if !page.Success && page.Code != 0 {
		return nil, fmt.Errorf("用户作品接口返回 code=%d msg=%s", page.Code, page.Msg)
	}
	return &page, nil
}
