package xhs

import "net/http"

const (
	xhsChromeMajor  = "133"
	xhsSecChUaValue = `"Not(A:Brand";v="99", "Google Chrome";v="` + xhsChromeMajor + `", "Chromium";v="` + xhsChromeMajor + `"`
)

// browserHeaders 返回与 Chrome133 TLS/UA 指纹一致的通用浏览器请求头。
func browserHeaders() http.Header {
	header := http.Header{}
	header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
	header.Set("Sec-Ch-Ua", xhsSecChUaValue)
	header.Set("Sec-Ch-Ua-Mobile", "?0")
	header.Set("Sec-Ch-Ua-Platform", `"Windows"`)
	return header
}

// apiHeaders 返回小红书 JSON 接口请求头；referer 使用当前主页地址。
func apiHeaders(referer string) http.Header {
	header := browserHeaders()
	header.Set("Accept", "application/json, text/plain, */*")
	header.Set("Sec-Fetch-Dest", "empty")
	header.Set("Sec-Fetch-Mode", "cors")
	header.Set("Sec-Fetch-Site", "same-site")
	header.Set("Origin", "https://www.xiaohongshu.com")
	if referer == "" {
		referer = "https://www.xiaohongshu.com/"
	}
	header.Set("Referer", referer)
	header.Set("Priority", "u=1, i")
	return header
}
