package coolapk

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"github.com/PuerkitoBio/goquery"

	"github.com/backtraxe/downloader-go/internal/backend/generic"
	"github.com/backtraxe/downloader-go/internal/httpclient"
	"github.com/backtraxe/downloader-go/internal/urlutil"
)

// resolveLivePhoto returns one video candidate for each live-photo cover on the page.
//
// The public HTML page exposes only the static cover image, so this resolver
// queries the coolapk App API with every livepic marked cover and collects the
// final video URL after the API redirects to the signed media file.
func (d *Downloader) resolveLivePhoto(ctx context.Context, doc *goquery.Document, rawURL string) []generic.Candidate {
	if doc == nil {
		return nil
	}

	token, device := newToken()
	headers := appHeaders(token, device)

	var candidates []generic.Candidate
	seen := make(map[string]struct{})
	doc.Find("img.message-image").Each(func(_ int, img *goquery.Selection) {
		src, ok := img.Attr("src")
		if !ok || src == "" {
			return
		}
		cover := urlutil.NormalizeURL(src, rawURL)
		if !strings.Contains(cover, "livepic") {
			return
		}
		cover = cleanCoverURL(cover)

		apiURL := d.apiBase + "/v6/livePhoto/showVideo?picUrl=" + url.QueryEscape(cover)
		resp, err := d.client.Get(ctx, httpclient.Request{
			URL:    apiURL,
			Header: headers,
		})
		if err != nil {
			return
		}
		if resp.StatusCode < http.StatusOK || resp.StatusCode > http.StatusIMUsed {
			resp.Close()
			return
		}
		if ct := resp.Header.Get("Content-Type"); ct != "" && !strings.HasPrefix(ct, "video/") && !strings.HasPrefix(ct, "application/octet-stream") {
			resp.Close()
			return
		}
		// 只有跟着 302 落到签名媒体直链才算解析成功；showVideo 地址本身
		// 不能当候选——下载阶段不带 App 头，直连它会被拒绝并计为失败。
		videoURL := ""
		if resp.URL != nil && resp.URL.String() != apiURL {
			videoURL = resp.URL.String()
		}
		resp.Close()
		if videoURL == "" {
			return
		}
		if _, exists := seen[videoURL]; exists {
			return
		}
		seen[videoURL] = struct{}{}
		candidates = append(candidates, generic.Candidate{URL: videoURL, Kind: ".mp4"})
	})
	return candidates
}

// cleanCoverURL strips the page-only compression marker (`.m.jpg`, `.s.jpg`,
// `.thumbnail.jpg`) from a live-photo cover URL and returns the original App
// cover URL expected by showVideo. 剥离后已带扩展名的路径不再二次拼接，
// 否则 `.s.jpg` 这类形态会得到 `.jpg.jpg` 的无效 picUrl。
func cleanCoverURL(cover string) string {
	u, err := url.Parse(cover)
	if err != nil {
		return cover
	}
	for _, suffix := range []string{".m.jpg", ".s.jpg", ".thumbnail.jpg"} {
		if strings.HasSuffix(u.Path, suffix) {
			u.Path = strings.TrimSuffix(u.Path, suffix)
			break
		}
	}
	if !strings.Contains(u.Path, ".") {
		u.Path += ".jpg"
	}
	return u.String()
}
