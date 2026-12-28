package generic

import (
	"encoding/json"
	"net/url"
	"strings"

	"github.com/PuerkitoBio/goquery"
)

// YouTubePostID 从 YouTube 社区帖子 URL 中提取帖子 ID。
//
// 支持 youtube.com / www.youtube.com / m.youtube.com 的 /post/<id> 路径；
// 非帖子 URL 返回空串。
func YouTubePostID(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if host != "youtube.com" && !strings.HasSuffix(host, ".youtube.com") {
		return ""
	}
	path := strings.Trim(u.Path, "/")
	if !strings.HasPrefix(path, "post/") {
		return ""
	}
	id := strings.TrimPrefix(path, "post/")
	if id == "" || strings.Contains(id, "/") {
		return ""
	}
	return id
}

// IsYouTubePostURL 判断是否为 YouTube 社区帖子链接。
func IsYouTubePostURL(rawURL string) bool {
	return YouTubePostID(rawURL) != ""
}

type youtubePost struct {
	PostID      string
	Author      string
	AuthorID    string
	Title       string
	CaptionText string
	Images      []Candidate
}

// parseYouTubePost 从页面的 ytInitialData 中解析社区帖子的作者、正文与图片。
func parseYouTubePost(doc *goquery.Document, rawURL string) (youtubePost, bool) {
	if doc == nil {
		return youtubePost{}, false
	}
	data, ok := extractYtInitialData(doc)
	if !ok {
		return youtubePost{}, false
	}
	post := findMapWithKey(data, "backstagePostRenderer")
	if post == nil {
		return youtubePost{}, false
	}
	postID := strings.TrimSpace(stringValue(post["postId"]))
	if postID == "" {
		postID = YouTubePostID(rawURL)
	}
	if postID == "" {
		return youtubePost{}, false
	}
	author := textFromRuns(post["authorText"])
	if author == "" {
		if accessibility, ok := post["authorText"].(map[string]any); ok {
			author = textFromRuns(accessibility["accessibility"])
		}
	}
	authorID := findBrowseID(post["authorEndpoint"])
	content := textFromRuns(post["contentText"])
	title := content
	if title == "" {
		title = ExtractTitle(doc)
	}
	return youtubePost{
		PostID:      postID,
		Author:      strings.TrimSpace(author),
		AuthorID:    authorID,
		Title:       title,
		CaptionText: content,
		Images:      youtubePostImages(post),
	}, true
}

// extractYtInitialData 从内联 script 中解码 ytInitialData JSON。
func extractYtInitialData(doc *goquery.Document) (map[string]any, bool) {
	var result map[string]any
	doc.Find("script").EachWithBreak(func(_ int, script *goquery.Selection) bool {
		text := script.Text()
		search := 0
		for {
			rel := strings.Index(text[search:], "ytInitialData")
			if rel < 0 {
				return true
			}
			start := search + rel
			eq := strings.Index(text[start:], "=")
			if eq < 0 || eq > 120 {
				search = start + len("ytInitialData")
				continue
			}
			pos := start + eq + 1
			for pos < len(text) && (text[pos] == ' ' || text[pos] == '\n' || text[pos] == '\r' || text[pos] == '\t') {
				pos++
			}
			if pos >= len(text) || text[pos] != '{' {
				search = start + len("ytInitialData")
				continue
			}
			decoder := json.NewDecoder(strings.NewReader(text[pos:]))
			var data map[string]any
			if err := decoder.Decode(&data); err == nil {
				result = data
				return false
			}
			search = start + len("ytInitialData")
		}
	})
	return result, result != nil
}

// findMapWithKey 深度优先查找嵌套 JSON 中第一个包含指定 key 的对象。
func findMapWithKey(value any, key string) map[string]any {
	switch v := value.(type) {
	case map[string]any:
		if found, ok := v[key].(map[string]any); ok {
			return found
		}
		for _, child := range v {
			if found := findMapWithKey(child, key); found != nil {
				return found
			}
		}
	case []any:
		for _, child := range v {
			if found := findMapWithKey(child, key); found != nil {
				return found
			}
		}
	}
	return nil
}

func stringValue(value any) string {
	s, _ := value.(string)
	return s
}

func textFromRuns(value any) string {
	switch v := value.(type) {
	case string:
		return strings.TrimSpace(v)
	case map[string]any:
		if simple := strings.TrimSpace(stringValue(v["simpleText"])); simple != "" {
			return simple
		}
		if label := strings.TrimSpace(stringValue(v["label"])); label != "" {
			return label
		}
		if runs, ok := v["runs"].([]any); ok {
			var b strings.Builder
			for _, item := range runs {
				if m, ok := item.(map[string]any); ok {
					b.WriteString(stringValue(m["text"]))
				}
			}
			return strings.TrimSpace(b.String())
		}
		// accessibility.accessibilityData.label 等回退字段。
		for _, key := range []string{"accessibility", "accessibilityData"} {
			if text := textFromRuns(v[key]); text != "" {
				return text
			}
		}
	}
	return ""
}

func findBrowseID(value any) string {
	switch v := value.(type) {
	case map[string]any:
		if id := strings.TrimSpace(stringValue(v["browseId"])); strings.HasPrefix(id, "UC") {
			return id
		}
		for _, child := range v {
			if id := findBrowseID(child); id != "" {
				return id
			}
		}
	case []any:
		for _, child := range v {
			if id := findBrowseID(child); id != "" {
				return id
			}
		}
	}
	return ""
}

func youtubePostImages(post map[string]any) []Candidate {
	attachment, _ := post["backstageAttachment"].(map[string]any)
	if attachment == nil {
		return nil
	}
	renderers := make([]map[string]any, 0, 2)
	if multi, ok := attachment["postMultiImageRenderer"].(map[string]any); ok {
		if images, ok := multi["images"].([]any); ok {
			for _, item := range images {
				if wrapper, ok := item.(map[string]any); ok {
					if renderer, ok := wrapper["backstageImageRenderer"].(map[string]any); ok {
						renderers = append(renderers, renderer)
					}
				}
			}
		}
	}
	if single, ok := attachment["backstageImageRenderer"].(map[string]any); ok {
		renderers = append(renderers, single)
	}
	seen := make(map[string]struct{}, len(renderers))
	candidates := make([]Candidate, 0, len(renderers))
	for _, renderer := range renderers {
		image, _ := renderer["image"].(map[string]any)
		if image == nil {
			continue
		}
		thumbnails, _ := image["thumbnails"].([]any)
		bestURL := ""
		bestArea := -1.0
		for _, item := range thumbnails {
			thumb, ok := item.(map[string]any)
			if !ok {
				continue
			}
			link := strings.TrimSpace(stringValue(thumb["url"]))
			if link == "" {
				continue
			}
			width, _ := thumb["width"].(float64)
			height, _ := thumb["height"].(float64)
			area := width * height
			if area >= bestArea {
				bestArea = area
				bestURL = link
			}
		}
		if bestURL == "" {
			continue
		}
		if _, exists := seen[bestURL]; exists {
			continue
		}
		seen[bestURL] = struct{}{}
		candidates = append(candidates, Candidate{URL: bestURL, Kind: ".jpg"})
	}
	return candidates
}
