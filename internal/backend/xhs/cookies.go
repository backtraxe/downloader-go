package xhs

import (
	"net/url"
	"sort"
	"strings"

	"github.com/backtraxe/downloader-go/internal/cookies"
	"github.com/backtraxe/downloader-go/internal/sites"
)

// hostOf 提取 URL 的小写 host；解析失败时返回空串。
func hostOf(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// cookieForHost 按目标 host 选取 Cookie。
//
// 优先使用导入 JSON 时保存的带域信息 sidecar，避免 acw_tc 等 host-only
// Cookie 串域；sidecar 不存在或不可用时回退到原有请求头。回退 Cookie 按
// 名排序后作为低优先级条目合并，保证同名 Cookie 由 sidecar 覆盖、缺失项
// 仍由回退值补齐。
func (d *Downloader) cookieForHost(host, fallback string) string {
	if d == nil || d.DataDir == "" || host == "" {
		return fallback
	}
	entries, err := sites.LoadCookieEntries(d.DataDir, xhsSite)
	if err != nil || len(entries) == 0 {
		return fallback
	}
	merged := make([]cookies.Entry, 0, len(entries)+8)
	if pairs, _, err := cookies.ParseMap(fallback); err == nil {
		names := make([]string, 0, len(pairs))
		for name := range pairs {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			merged = append(merged, cookies.Entry{Name: name, Value: pairs[name]})
		}
	}
	merged = append(merged, entries...)
	if header := cookies.HeaderForHost(merged, host); header != "" {
		return header
	}
	return fallback
}
