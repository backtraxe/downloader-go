package generic

import (
	"net/url"
	"strings"
)

// UpgradeCoolapkCandidates 将酷安页面里的压缩图 URL 升级为原图 URL。
//
// 酷安 feed 页面中的图片 src 常为 `.jpg.m.jpg`；去掉 `m.jpg` 尾缀后
// 才是同一路径下的原图。
func UpgradeCoolapkCandidates(candidates []Candidate, site string) []Candidate {
	if site != "coolapk.com" {
		return candidates
	}

	out := make([]Candidate, 0, len(candidates))
	seen := make(map[string]struct{}, len(candidates))
	for _, candidate := range candidates {
		link := upgradeCoolapkImageURL(candidate.URL)
		if _, exists := seen[link]; exists {
			continue
		}
		candidate.URL = link
		seen[link] = struct{}{}
		out = append(out, candidate)
	}
	return out
}

// upgradeCoolapkImageURL 去掉酷安图片 CDN 上的 `.m.jpg` 压缩尾缀。
func upgradeCoolapkImageURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	host := strings.ToLower(u.Hostname())
	if host != "image.coolapk.com" && !strings.HasSuffix(host, ".coolapk.com") {
		return raw
	}
	if !strings.HasSuffix(u.Path, ".m.jpg") {
		return raw
	}
	u.Path = strings.TrimSuffix(u.Path, ".m.jpg")
	return u.String()
}
