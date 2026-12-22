package xhs

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/backtraxe/downloader-go/internal/history"
	"github.com/backtraxe/downloader-go/internal/httpclient"
	"github.com/backtraxe/downloader-go/internal/result"
)

func TestHasXsecToken(t *testing.T) {
	cases := []struct {
		url  string
		want bool
	}{
		{"https://www.xiaohongshu.com/explore/1?xsec_token=abc", true},
		{"https://www.xiaohongshu.com/explore/1?xsec_token=abc&xsec_source=pc_feed", true},
		{"https://www.xiaohongshu.com/explore/1", false},
		{"https://www.xiaohongshu.com/explore/1?xsec_token=", false},
		{"https://xhslink.com/a/abc", false},
	}
	for _, tc := range cases {
		if got := HasXsecToken(tc.url); got != tc.want {
			t.Fatalf("HasXsecToken(%q)=%v want %v", tc.url, got, tc.want)
		}
	}
}

func TestNormalizeUndefined(t *testing.T) {
	in := `{"a":undefined,"b":["x",undefined],"c":"undefined"}`
	out := NormalizeUndefined(in)
	if out != `{"a":null,"b":["x",null],"c":"undefined"}` {
		t.Fatalf("%s", out)
	}

	// 值语境带空白也要替换；正文/URL 中的 undefined 保持不变。
	in = `{"a": undefined, "desc":"this_is_undefined", "url":"https://x/undefined"}`
	out = NormalizeUndefined(in)
	if strings.Contains(out, `"a": undefined`) {
		t.Fatalf("value-position undefined not replaced: %s", out)
	}
	if !strings.Contains(out, `this_is_undefined`) || !strings.Contains(out, `https://x/undefined`) {
		t.Fatalf("string content was modified: %s", out)
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(out), &decoded); err != nil {
		t.Fatalf("normalized JSON invalid: %v (%s)", err, out)
	}
}

func TestNormalizeJSLiterals(t *testing.T) {
	in := `{"when":new Date(1793201339151),"map":new Map([["a",1]]),` +
		`"set":new Set([1,2]),"url":new URL("https://x"),` +
		`"text":"a new thing","nan":NaN,"inf":Infinity,"ninf":-Infinity}`
	out := NormalizeUndefined(in)
	var decoded map[string]any
	if err := json.Unmarshal([]byte(out), &decoded); err != nil {
		t.Fatalf("normalized JSON invalid: %v (%s)", err, out)
	}
	if decoded["text"] != "a new thing" {
		t.Fatalf("string content changed: %v", decoded["text"])
	}
}

func TestParseInitialStateTrailingScript(t *testing.T) {
	html := `<script>window.__INITIAL_STATE__ = {"note":{"noteDetailMap":{"3":{"note":{` +
		`"noteId":"3","title":"t","user":{"nickname":"u"},"imageList":[]}}}}};` +
		`window.__OTHER__ = {"ignored":true}</script>`
	note, err := ParseInitialState(html)
	if err != nil {
		t.Fatalf("ParseInitialState: %v", err)
	}
	if note.ID != "3" {
		t.Fatalf("note=%+v", note)
	}
}

func TestParseInitialState(t *testing.T) {
	html := `<html><script>window.__INITIAL_STATE__ = ` +
		`{"note":{"noteDetailMap":{"1":{"note":{` +
		`"noteId":"1","title":"t","desc":"d","user":{"nickname":"u","userId":"uid-1","redId":"xhs-1","xsecToken":"user-tok"},` +
		`"imageList":[{"urlDefault":"https://x/1.jpg"},{"urlPre":"https://x/2.webp"}]` +
		`}}}}}</script></html>`

	note, err := ParseInitialState(html)
	if err != nil {
		t.Fatalf("ParseInitialState: %v", err)
	}
	if note.ID != "1" || note.Title != "t" || note.Desc != "d" || note.Author != "u" {
		t.Fatalf("unexpected note: %+v", note)
	}
	if note.AuthorID != "uid-1" {
		t.Fatalf("author id=%q", note.AuthorID)
	}
	if note.AuthorHandle != "xhs-1" {
		t.Fatalf("author handle=%q", note.AuthorHandle)
	}
	if note.AuthorToken != "user-tok" {
		t.Fatalf("author token=%q", note.AuthorToken)
	}
	if len(note.Images) != 2 {
		t.Fatalf("images=%d want 2", len(note.Images))
	}
	if note.Images[0].URL != "https://x/1.jpg" || note.Images[1].URL != "https://x/2.webp" {
		t.Fatalf("unexpected image urls: %+v", note.Images)
	}
	if note.VideoURL != "" || len(note.LivePairs) != 0 {
		t.Fatalf("unexpected video/live: %+v", note)
	}
}

func TestParseProfileRedID(t *testing.T) {
	cases := []struct {
		name string
		html string
		want string
	}{
		{
			name: "profile userInfo",
			html: `<script>window.__INITIAL_STATE__ = {"profile":{"userInfo":{"nickname":"城堡","redId":"277410541"}}}</script>`,
			want: "277410541",
		},
		{
			name: "userPageData basicInfo",
			html: `<script>window.__INITIAL_STATE__ = {"userPageData":{"basicInfo":{"red_id":277410542}}}</script>`,
			want: "277410542",
		},
		{
			name: "desktop wrapped userPageData",
			html: `<script>window.__INITIAL_STATE__ = {"user":{"userPageData":{"_rawValue":{"basicInfo":{"userId":"uid-1","redId":"banlishiwolaopo"}}}}}</script>`,
			want: "banlishiwolaopo",
		},
		{
			name: "missing",
			html: `<script>window.__INITIAL_STATE__ = {"profile":{"userInfo":{}}}</script>`,
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ParseProfileRedID(tc.html); got != tc.want {
				t.Fatalf("redId=%q want %q", got, tc.want)
			}
		})
	}
}

// TestParseInitialStateUndefined 验证解析前会先归一化 undefined。
func TestParseInitialStateUndefined(t *testing.T) {
	html := `<script>window.__INITIAL_STATE__ = {"note":{"noteDetailMap":{"7":{"note":{` +
		`"noteId":"7","title":undefined,"desc":undefined,"video":undefined,` +
		`"user":undefined,"imageList":undefined` +
		`}}}}}</script>`
	note, err := ParseInitialState(html)
	if err != nil {
		t.Fatalf("ParseInitialState: %v", err)
	}
	if note.ID != "7" || note.Title != "" || len(note.Images) != 0 {
		t.Fatalf("unexpected note: %+v", note)
	}
}

// TestParseInitialStateLiveAndVideo 验证实况图配对与 h264 最高画质选择。
func TestParseInitialStateLiveAndVideo(t *testing.T) {
	html := `<script>window.__INITIAL_STATE__ = {"note":{"noteDetailMap":{"9":{"note":{` +
		`"noteId":"9","title":"live",` +
		`"imageList":[{"urlDefault":"https://x/1.heic","livePhoto":true,"stream":{` +
		`"EF4":[{"masterUrl":"https://x/1_sd.mp4","qualityType":"SD"},` +
		`{"masterUrl":"https://x/1_hd.mp4","qualityType":"HD"}]}},` +
		`{"urlDefault":"https://x/2.jpg"}],` +
		`"video":{"media":{"stream":{"h264":[` +
		`{"masterUrl":"https://x/v_sd.mp4","qualityType":"SD","videoBitrate":100},` +
		`{"masterUrl":"https://x/v_hd.mp4","qualityType":"HD","videoBitrate":200}]}}}` +
		`}}}}}</script>`

	note, err := ParseInitialState(html)
	if err != nil {
		t.Fatalf("ParseInitialState: %v", err)
	}
	if len(note.LivePairs) != 1 {
		t.Fatalf("live pairs=%d want 1", len(note.LivePairs))
	}
	if note.LivePairs[0].ImageURL != "https://x/1.heic" ||
		note.LivePairs[0].VideoURL != "https://x/1_hd.mp4" {
		t.Fatalf("unexpected live pair: %+v", note.LivePairs[0])
	}
	if note.VideoURL != "https://x/v_hd.mp4" {
		t.Fatalf("video=%q want highest quality h264", note.VideoURL)
	}
}

func TestParseInitialStatePrefersOriginVideoKey(t *testing.T) {
	html := `<script>window.__INITIAL_STATE__ = {"note":{"noteDetailMap":{"v1":{"note":{` +
		`"noteId":"v1","imageList":[{"urlDefault":"https://x/cover.jpg"}],` +
		`"video":{"consumer":{"originVideoKey":"pre_post/abc.mp4"},` +
		`"media":{"stream":{"h264":[{"masterUrl":"https://x/low.mp4","qualityType":"HD"}]}}}` +
		`}}}}}</script>`

	note, err := ParseInitialState(html)
	if err != nil {
		t.Fatalf("ParseInitialState: %v", err)
	}
	if note.VideoURL != "https://sns-video-bd.xhscdn.com/pre_post/abc.mp4" {
		t.Fatalf("video=%q want originVideoKey URL", note.VideoURL)
	}
}

func TestParseInitialStateSelectsHighestResolutionStream(t *testing.T) {
	html := `<script>window.__INITIAL_STATE__ = {"note":{"noteDetailMap":{"v1":{"note":{` +
		`"noteId":"v1","video":{"media":{"stream":{"h264":[` +
		`{"masterUrl":"https://x/v_720.mp4","qualityType":"HD","height":720,"width":1280,"videoBitrate":500},` +
		`{"masterUrl":"https://x/v_1080.mp4","qualityType":"HD","height":1080,"width":1920,"videoBitrate":300}]}}}` +
		`}}}}}</script>`

	note, err := ParseInitialState(html)
	if err != nil {
		t.Fatalf("ParseInitialState: %v", err)
	}
	if note.VideoURL != "https://x/v_1080.mp4" {
		t.Fatalf("video=%q want 1080p stream", note.VideoURL)
	}
}

// TestParseInitialStateVideoFallbacks 覆盖新笔记只给 h265/av1，以及
// h264 档只有 backupUrls 的情况：都必须能取到视频直链。
func TestParseInitialStateVideoFallbacks(t *testing.T) {
	cases := []struct {
		name    string
		streams string
		want    string
	}{
		{
			name: "h264 无直链时回退 h265",
			streams: `"h264":[{"masterUrl":"","qualityType":"HD"}],` +
				`"h265":[{"masterUrl":"https://x/v_h265.mp4","qualityType":"HD"}]`,
			want: "https://x/v_h265.mp4",
		},
		{
			name:    "只有 av1",
			streams: `"av1":[{"masterUrl":"https://x/v_av1.mp4","qualityType":"HD"}]`,
			want:    "https://x/v_av1.mp4",
		},
		{
			name: "masterUrl 为空时用 backupUrls",
			streams: `"h264":[{"masterUrl":"","backupUrls":["https://x/v_backup.mp4"],` +
				`"qualityType":"HD"}]`,
			want: "https://x/v_backup.mp4",
		},
		{
			// 真实笔记的流键：EF4=h264 … EF7=av1，优先选 EF4。
			name: "EF4-EF7 键名",
			streams: `"EF4":[{"masterUrl":"https://x/v_ef4.mp4","qualityType":"HD"}],` +
				`"EF5":[{"masterUrl":"https://x/v_ef5.mp4","qualityType":"HD"}],` +
				`"EF6":[{"masterUrl":"https://x/v_ef6.mp4","qualityType":"HD"}],` +
				`"EF7":[{"masterUrl":"https://x/v_ef7.mp4","qualityType":"HD"}]`,
			want: "https://x/v_ef4.mp4",
		},
		{
			name: "EF4 为空时回退 EF5",
			streams: `"EF4":[],` +
				`"EF5":[{"masterUrl":"https://x/v_ef5.mp4","qualityType":"HD"}]`,
			want: "https://x/v_ef5.mp4",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			html := `<script>window.__INITIAL_STATE__ = {"note":{"noteDetailMap":{"v1":{"note":{` +
				`"noteId":"v1","imageList":[{"urlDefault":"https://x/cover.jpg"}],` +
				`"video":{"media":{"stream":{` + tc.streams + `}}}}}}}}}</script>`
			note, err := ParseInitialState(html)
			if err != nil {
				t.Fatalf("ParseInitialState: %v", err)
			}
			if note.VideoURL != tc.want {
				t.Fatalf("video=%q want %q", note.VideoURL, tc.want)
			}
		})
	}
}

func TestParseInitialStateNoNoteData(t *testing.T) {
	cases := []string{
		`<script>window.__INITIAL_STATE__ = {"note":{"noteDetailMap":{}}}</script>`,
		`<script>window.__INITIAL_STATE__ = {"note":{}}</script>`,
	}
	for _, html := range cases {
		if _, err := ParseInitialState(html); err != ErrNoNoteData {
			t.Fatalf("err=%v want ErrNoNoteData", err)
		}
	}
}

func TestHomepageLanding(t *testing.T) {
	if !IsHomepageLanding("https://www.xiaohongshu.com/", `{"note":{"noteDetailMap":{}}}`) {
		t.Fatal("homepage")
	}
	if !IsHomepageLanding("https://www.xiaohongshu.com/explore", `{}`) {
		t.Fatal("explore landing")
	}
	if IsHomepageLanding("https://www.xiaohongshu.com/explore/1", `{"note":{"noteDetailMap":{"1":{}}}}`) {
		t.Fatal("note page")
	}
	// 笔记页即使 noteDetailMap 为空，也不是首页落地（404 等情况另行提示）。
	if IsHomepageLanding("https://www.xiaohongshu.com/explore/1", `{"note":{"noteDetailMap":{}}}`) {
		t.Fatal("note path with empty map is not homepage landing")
	}
}

// newTLSServer 启动 TLS 测试服务器，并静默关闭时的握手噪声日志。
func newTLSServer(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(handler)
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	t.Cleanup(server.Close)
	return server
}

func writePNG(t *testing.T, w http.ResponseWriter) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	w.Header().Set("Content-Type", "image/png")
	if err := png.Encode(w, img); err != nil {
		t.Errorf("encode png: %v", err)
	}
}

// pageHTML 构造带 __INITIAL_STATE__ 的页面。
func pageHTML(t *testing.T, state map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("marshal state: %v", err)
	}
	return `<html><body><script>window.__INITIAL_STATE__ = ` + string(raw) + `</script></body></html>`
}

func newTestDownloader(t *testing.T) *Downloader {
	t.Helper()
	return &Downloader{
		HTTP: httpclient.New(httpclient.Options{
			Profile:            httpclient.Chrome133,
			InsecureSkipVerify: true,
		}),
		DataDir: t.TempDir(),
	}
}

// newXSHSite 构造离线小红书测试站点。
//
// 测试用 127.0.0.1 代替 xhslink.com：非 xiaohongshu.com/rednote.com 的
// host 走“短链”路径（不做事前 token 预检），/short/note 模拟 App 分享
// 短链（token 只在 302 目标里），/short/expired 模拟过期短链落地首页。
func newXSHSite(t *testing.T) *httptest.Server {
	t.Helper()
	var serverURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/short/note", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, serverURL+"/explore/note1?xsec_token=fromshort", http.StatusFound)
	})
	mux.HandleFunc("/short/expired", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, serverURL+"/", http.StatusFound)
	})
	mux.HandleFunc("/explore/note1", func(w http.ResponseWriter, r *http.Request) {
		state := map[string]any{"note": map[string]any{"noteDetailMap": map[string]any{
			"note1": map[string]any{"note": map[string]any{
				"noteId": "note1",
				"title":  "测试标题",
				"desc":   "描述",
				"user":   map[string]any{"nickname": "作者", "userId": "author1", "redId": "xhs-88"},
				"imageList": []any{
					map[string]any{"urlDefault": serverURL + "/img/1"},
					map[string]any{"urlPre": serverURL + "/img/2"},
				},
			}},
		}}}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, pageHTML(t, state))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, pageHTML(t, map[string]any{
			"note": map[string]any{"noteDetailMap": map[string]any{}},
		}))
	})
	mux.HandleFunc("/img/", func(w http.ResponseWriter, r *http.Request) {
		writePNG(t, w)
	})
	server := newTLSServer(t, mux)
	serverURL = server.URL
	return server
}

func TestDownloadWritesNumberedImages(t *testing.T) {
	server := newXSHSite(t)

	d := newTestDownloader(t)
	res := d.Download(context.Background(), server.URL+"/explore/note1?xsec_token=tok", "a1=abc", false)
	if res.Status != result.Downloaded {
		t.Fatalf("status=%s message=%s", res.Status, res.Message)
	}

	dir := filepath.Join(d.DataDir, "download", "xiaohongshu", "作者", "测试标题_note1")
	for _, name := range []string{"001.png", "002.png"} {
		path := filepath.Join(dir, name)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("missing %s: %v", path, err)
		}
		if info.Size() == 0 {
			t.Fatalf("%s is empty", path)
		}
	}

	if len(res.Posts) != 1 {
		t.Fatalf("posts=%d want 1", len(res.Posts))
	}
	post := res.Posts[0]
	if post.Site != "xiaohongshu" || post.Author != "作者" || post.Title != "测试标题" || post.AuthorID != "author1" {
		t.Fatalf("unexpected post: %+v", post)
	}
	if post.AuthorHandle != "xhs-88" || post.CaptionText != "测试标题" {
		t.Fatalf("caption metadata: %+v", post)
	}
	if len(post.Files) != 2 {
		t.Fatalf("files=%v want 2", post.Files)
	}
	for _, file := range post.Files {
		if !strings.Contains(file, filepath.Join("download", "xiaohongshu")) {
			t.Fatalf("file %q not under download/xiaohongshu", file)
		}
	}
}
func TestDownloadCaptionTextConvertsBodyHashesOnly(t *testing.T) {
	cases := []struct {
		name        string
		title       string
		desc        string
		wantTitle   string
		wantCaption string
	}{
		{
			name:        "body desc",
			desc:        "真开心啊！#圣诞节",
			wantTitle:   "真开心啊！#圣诞节",
			wantCaption: "真开心啊！$圣诞节",
		},
		{
			name:        "title keeps hash",
			title:       "标题#保留",
			desc:        "正文#转换",
			wantTitle:   "标题#保留",
			wantCaption: "标题#保留",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var serverURL string
			mux := http.NewServeMux()
			mux.HandleFunc("/explore/note1", func(w http.ResponseWriter, r *http.Request) {
				state := map[string]any{"note": map[string]any{"noteDetailMap": map[string]any{
					"note1": map[string]any{"note": map[string]any{
						"noteId": "note1",
						"title":  tc.title,
						"desc":   tc.desc,
						"user":   map[string]any{"nickname": "作者", "userId": "author1", "redId": "xhs-88"},
						"imageList": []any{
							map[string]any{"urlDefault": serverURL + "/img/1"},
						},
					}},
				}}}
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				fmt.Fprint(w, pageHTML(t, state))
			})
			mux.HandleFunc("/img/", func(w http.ResponseWriter, r *http.Request) { writePNG(t, w) })
			server := newTLSServer(t, mux)
			serverURL = server.URL

			d := newTestDownloader(t)
			res := d.Download(context.Background(), server.URL+"/explore/note1?xsec_token=tok", "a1=abc", false)
			if res.Status != result.Downloaded || len(res.Posts) != 1 {
				t.Fatalf("status=%s posts=%+v message=%s", res.Status, res.Posts, res.Message)
			}
			post := res.Posts[0]
			if post.Title != tc.wantTitle || post.CaptionText != tc.wantCaption {
				t.Fatalf("title=%q caption=%q, want %q / %q", post.Title, post.CaptionText, tc.wantTitle, tc.wantCaption)
			}
			if post.AuthorHandle != "xhs-88" {
				t.Fatalf("author handle=%q", post.AuthorHandle)
			}
		})
	}
}

func TestDownloadHistoryDedupesAcrossNames(t *testing.T) {
	server := newXSHSite(t)
	d := newTestDownloader(t)
	store := history.Open(d.DataDir)
	d.History = store

	oldDir := filepath.Join(d.DataDir, "download", "xiaohongshu", "旧作者", "旧标题_note1")
	if err := os.MkdirAll(oldDir, 0o755); err != nil {
		t.Fatal(err)
	}
	oldFile := filepath.Join(oldDir, "001.png")
	if err := os.WriteFile(oldFile, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	record, err := store.NewFileRecord("image:001", oldFile)
	if err != nil {
		t.Fatal(err)
	}
	workKey := history.WorkKey("xiaohongshu", "author1", "note1")
	record2, err := store.NewFileRecord("image:002", oldFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Update(workKey, func(rec *history.WorkRecord) {
		rec.Author = "旧作者"
		rec.Title = "旧标题"
		rec.Files["image:001"] = record
		rec.Files["image:002"] = record2
	}); err != nil {
		t.Fatal(err)
	}
	res := d.Download(context.Background(), server.URL+"/explore/note1?xsec_token=tok", "a1=abc", false)
	if res.Status != result.Skipped {
		t.Fatalf("status=%s message=%s", res.Status, res.Message)
	}
	if len(res.Posts) != 1 || res.Posts[0].WorkID != "note1" || res.Posts[0].AuthorID != "author1" {
		t.Fatalf("post=%+v", res.Posts)
	}
	if len(res.Posts[0].Files) != 0 {
		t.Fatalf("history hit must not re-upload: %v", res.Posts[0].Files)
	}
	newDir := filepath.Join(d.DataDir, "download", "xiaohongshu", "作者", "测试标题_note1")
	if _, err := os.Stat(filepath.Join(newDir, "001.png")); !os.IsNotExist(err) {
		t.Fatalf("history hit should not write a new file: %v", err)
	}
}

func TestShortLinkResolvesToNote(t *testing.T) {
	server := newXSHSite(t)

	// 短链本身不必带 token：token 在 302 目标的 query 里。
	d := newTestDownloader(t)
	res := d.Download(context.Background(), server.URL+"/short/note", "a1=abc", false)
	if res.Status != result.Downloaded {
		t.Fatalf("status=%s message=%s", res.Status, res.Message)
	}
	if len(res.Posts) != 1 || len(res.Posts[0].Files) != 2 {
		t.Fatalf("unexpected posts: %+v", res.Posts)
	}
}

// TestShortLinkAcrossHostsCarriesCookie 复现 Go 在跨域名重定向时丢弃
// 手动 Cookie 头的行为：短链必须先不带 Cookie 解析到最终地址，随后
// 笔记页请求再带上用户 Cookie。媒体直链不需要登录态，不能携带 Cookie。
func TestShortLinkAcrossHostsCarriesCookie(t *testing.T) {
	var shortCookie, noteCookie, mediaCookie string
	var serverURL string

	mux := http.NewServeMux()
	mux.HandleFunc("/short/note", func(w http.ResponseWriter, r *http.Request) {
		shortCookie = r.Header.Get("Cookie")
		// 用另一个 host 名指向同一监听端口，制造跨域名重定向。
		target := strings.Replace(serverURL, "127.0.0.1", "localhost", 1) +
			"/explore/note1?xsec_token=fromshort"
		http.Redirect(w, r, target, http.StatusFound)
	})
	mux.HandleFunc("/explore/note1", func(w http.ResponseWriter, r *http.Request) {
		noteCookie = r.Header.Get("Cookie")
		state := map[string]any{"note": map[string]any{"noteDetailMap": map[string]any{
			"note1": map[string]any{"note": map[string]any{
				"noteId": "note1",
				"title":  "跨域",
				"user":   map[string]any{"nickname": "作者"},
				"imageList": []any{
					map[string]any{"urlDefault": serverURL + "/img/1"},
				},
			}},
		}}}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, pageHTML(t, state))
	})
	mux.HandleFunc("/img/", func(w http.ResponseWriter, r *http.Request) {
		mediaCookie = r.Header.Get("Cookie")
		writePNG(t, w)
	})
	server := newTLSServer(t, mux)
	serverURL = server.URL

	d := newTestDownloader(t)
	res := d.Download(context.Background(), serverURL+"/short/note", "a1=abc", false)
	if res.Status != result.Downloaded {
		t.Fatalf("status=%s message=%s", res.Status, res.Message)
	}
	if shortCookie != "" {
		t.Fatalf("short-link request must not carry cookies, got %q", shortCookie)
	}
	if !strings.Contains(noteCookie, "a1=abc") {
		t.Fatalf("final note request missing cookie: %q", noteCookie)
	}
	if mediaCookie != "" {
		t.Fatalf("media request must not carry cookies, got %q", mediaCookie)
	}
}

func TestExpiredShortLinkMessage(t *testing.T) {
	server := newXSHSite(t)

	// 过期短链 302 到首页、noteDetailMap 为空：必须报“失效”，不能报 token。
	d := newTestDownloader(t)
	res := d.Download(context.Background(), server.URL+"/short/expired", "a1=abc", false)
	if res.Status != result.Failed {
		t.Fatalf("status=%s want failed", res.Status)
	}
	if !strings.Contains(res.Message, "失效") {
		t.Fatalf("message=%q want 失效", res.Message)
	}
	if strings.Contains(res.Message, "xsec_token") {
		t.Fatalf("message=%q must not mention xsec_token", res.Message)
	}
}

func TestDirectBareExploreNeedsToken(t *testing.T) {
	d := newTestDownloader(t)
	res := d.Download(context.Background(), "https://www.xiaohongshu.com/explore/1", "a1=abc", false)
	if res.Status != result.Failed {
		t.Fatalf("status=%s want failed", res.Status)
	}
	if !strings.Contains(res.Message, "xsec_token") {
		t.Fatalf("message=%q want xsec_token hint", res.Message)
	}
}

func TestDownloadLimitsConcurrencyToTwo(t *testing.T) {
	var active, max atomic.Int32
	release := make(chan struct{})

	var serverURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/explore/note1", func(w http.ResponseWriter, r *http.Request) {
		imageList := make([]any, 4)
		for i := range imageList {
			imageList[i] = map[string]any{"urlDefault": serverURL + "/img/" + fmt.Sprint(i+1)}
		}
		state := map[string]any{"note": map[string]any{"noteDetailMap": map[string]any{
			"note1": map[string]any{"note": map[string]any{
				"noteId": "note1", "title": "并发", "user": map[string]any{"nickname": "作者"},
				"imageList": imageList,
			}},
		}}}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, pageHTML(t, state))
	})
	mux.HandleFunc("/img/", func(w http.ResponseWriter, r *http.Request) {
		current := active.Add(1)
		for {
			observed := max.Load()
			if current <= observed || max.CompareAndSwap(observed, current) {
				break
			}
		}
		<-release
		active.Add(-1)
		writePNG(t, w)
	})
	server := newTLSServer(t, mux)
	serverURL = server.URL

	d := newTestDownloader(t)
	done := make(chan result.Result)
	go func() {
		done <- d.Download(context.Background(), serverURL+"/explore/note1?xsec_token=tok", "a1=abc", false)
	}()

	deadline := time.Now().Add(500 * time.Millisecond)
	for active.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	close(release)

	res := <-done
	if res.Status != result.Downloaded {
		t.Fatalf("status=%s message=%s", res.Status, res.Message)
	}
	if got := max.Load(); got > 2 {
		t.Fatalf("media concurrency=%d want <= 2", got)
	}
}

func TestPageRequestsHaveMinimumInterval(t *testing.T) {
	server := newXSHSite(t)
	d := newTestDownloader(t)
	pageURL := server.URL + "/explore/note1?xsec_token=tok"

	started := time.Now()
	if res := d.Download(context.Background(), pageURL, "a1=abc", false); res.Status != result.Downloaded {
		t.Fatalf("first download: %s %s", res.Status, res.Message)
	}
	if res := d.Download(context.Background(), pageURL, "a1=abc", false); res.Status != result.Skipped {
		t.Fatalf("second download: %s %s", res.Status, res.Message)
	}
	if elapsed := time.Since(started); elapsed < 2*time.Second {
		t.Fatalf("page request interval=%s want >= 2s", elapsed)
	}
}

func TestDownloadRiskStatusDoesNotRetryAndStartsCooldown(t *testing.T) {
	var hits atomic.Int32
	srv := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "120")
		w.Header().Set("verifyuuid", "uuid-1")
		w.Header().Set("verifytype", "120")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("rate limited"))
	}))
	defer srv.Close()

	oldHosts := directNoteHosts
	directNoteHosts = []string{"127.0.0.1"}
	t.Cleanup(func() { directNoteHosts = oldHosts })

	d := newTestDownloader(t)
	res := d.Download(context.Background(), srv.URL+"/explore/note1?xsec_token=tok", "a1=abc", false)
	if res.Status != result.Failed {
		t.Fatalf("first status=%s message=%s", res.Status, res.Message)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("hits=%d, 429 should not be retried", got)
	}
	res = d.Download(context.Background(), srv.URL+"/explore/note1?xsec_token=tok", "a1=abc", false)
	if res.Status != result.Failed || !strings.Contains(res.Message, "冷却中") {
		t.Fatalf("second status=%s message=%s", res.Status, res.Message)
	}
	if !strings.Contains(res.Message, "website-login/captcha") || !strings.Contains(res.Message, "verifyUuid=uuid-1") {
		t.Fatalf("verification link missing: %s", res.Message)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("cooldown should skip request, hits=%d", got)
	}
}

func TestRetryAfterParsing(t *testing.T) {
	header := http.Header{}
	if got := retryAfter(header); got != 0 {
		t.Fatalf("empty header=%v", got)
	}
	header.Set("Retry-After", "120")
	if got := retryAfter(header); got != 2*time.Minute {
		t.Fatalf("seconds=%v", got)
	}
	header.Set("Retry-After", "bad")
	if got := retryAfter(header); got != 0 {
		t.Fatalf("invalid=%v", got)
	}
}

func TestPageDelays(t *testing.T) {
	d := &Downloader{}
	minDelay, maxDelay := d.pageDelays()
	if minDelay != pageDelayMin || maxDelay != pageDelayMax {
		t.Fatalf("defaults=(%v,%v)", minDelay, maxDelay)
	}
	d.PageDelayMin = 3 * time.Second
	d.PageDelayMax = time.Second
	minDelay, maxDelay = d.pageDelays()
	if minDelay != 3*time.Second || maxDelay != 3*time.Second {
		t.Fatalf("clamped=(%v,%v)", minDelay, maxDelay)
	}
}

func TestIsRiskStatus(t *testing.T) {
	cases := map[int]bool{406: true, 429: true, 461: true, 471: true, 403: false, 500: false}
	for code, want := range cases {
		if got := isRiskStatus(code); got != want {
			t.Fatalf("isRiskStatus(%d)=%v want %v", code, got, want)
		}
	}
}

func TestDownloadNoteProfileFallbackCarriesXsecToken(t *testing.T) {
	oldBase := xhsUserNoteBase
	t.Cleanup(func() { xhsUserNoteBase = oldBase })

	var gotToken string
	var serverURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/explore/note1", func(w http.ResponseWriter, r *http.Request) {
		state := map[string]any{"note": map[string]any{"noteDetailMap": map[string]any{
			"note1": map[string]any{"note": map[string]any{
				"noteId": "note1",
				"title":  "标题",
				"user":   map[string]any{"nickname": "作者", "userId": "author1"},
				"imageList": []any{
					map[string]any{"urlDefault": serverURL + "/img/1"},
				},
			}},
		}}}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, pageHTML(t, state))
	})
	mux.HandleFunc("/user/profile/author1", func(w http.ResponseWriter, r *http.Request) {
		gotToken = r.URL.Query().Get("xsec_token")
		state := map[string]any{"profile": map[string]any{"userInfo": map[string]any{
			"nickname": "作者",
			"redId":    "277410541",
		}}}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, pageHTML(t, state))
	})
	mux.HandleFunc("/img/", func(w http.ResponseWriter, r *http.Request) { writePNG(t, w) })
	server := newTLSServer(t, mux)
	serverURL = server.URL
	xhsUserNoteBase = server.URL

	d := newTestDownloader(t)
	d.lastPage = time.Now().Add(-time.Hour)
	res := d.Download(context.Background(), server.URL+"/explore/note1?xsec_token=note-tok", "a1=abc", false)
	if res.Status != result.Downloaded || len(res.Posts) != 1 {
		t.Fatalf("status=%s posts=%+v message=%s", res.Status, res.Posts, res.Message)
	}
	if gotToken != "note-tok" {
		t.Fatalf("profile fallback token=%q want note-tok", gotToken)
	}
	if res.Posts[0].AuthorHandle != "277410541" {
		t.Fatalf("author handle=%q want 277410541", res.Posts[0].AuthorHandle)
	}
}

func TestDownloadNoteProfileFallbackPrefersAuthorToken(t *testing.T) {
	oldBase := xhsUserNoteBase
	t.Cleanup(func() { xhsUserNoteBase = oldBase })

	var gotToken string
	var serverURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/explore/note1", func(w http.ResponseWriter, r *http.Request) {
		state := map[string]any{"note": map[string]any{"noteDetailMap": map[string]any{
			"note1": map[string]any{"note": map[string]any{
				"noteId": "note1",
				"title":  "标题",
				"user": map[string]any{
					"nickname":  "作者",
					"userId":    "author1",
					"xsecToken": "author-tok",
				},
				"imageList": []any{
					map[string]any{"urlDefault": serverURL + "/img/1"},
				},
			}},
		}}}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, pageHTML(t, state))
	})
	mux.HandleFunc("/user/profile/author1", func(w http.ResponseWriter, r *http.Request) {
		gotToken = r.URL.Query().Get("xsec_token")
		state := map[string]any{"profile": map[string]any{"userInfo": map[string]any{
			"nickname": "作者",
			"redId":    "277410541",
		}}}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, pageHTML(t, state))
	})
	mux.HandleFunc("/img/", func(w http.ResponseWriter, r *http.Request) { writePNG(t, w) })
	server := newTLSServer(t, mux)
	serverURL = server.URL
	xhsUserNoteBase = server.URL

	d := newTestDownloader(t)
	d.lastPage = time.Now().Add(-time.Hour)
	res := d.Download(context.Background(), server.URL+"/explore/note1?xsec_token=note-tok", "a1=abc", false)
	if res.Status != result.Downloaded || len(res.Posts) != 1 {
		t.Fatalf("status=%s posts=%+v message=%s", res.Status, res.Posts, res.Message)
	}
	if gotToken != "author-tok" {
		t.Fatalf("profile fallback token=%q want author-tok", gotToken)
	}
	if res.Posts[0].AuthorHandle != "277410541" {
		t.Fatalf("author handle=%q want 277410541", res.Posts[0].AuthorHandle)
	}
}

func TestDownloadNoteProfileFallbackRejectsWrongRedirect(t *testing.T) {
	oldBase := xhsUserNoteBase
	t.Cleanup(func() { xhsUserNoteBase = oldBase })

	var serverURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/explore/note1", func(w http.ResponseWriter, r *http.Request) {
		state := map[string]any{"note": map[string]any{"noteDetailMap": map[string]any{
			"note1": map[string]any{"note": map[string]any{
				"noteId": "note1",
				"title":  "标题",
				"user":   map[string]any{"nickname": "作者", "userId": "author1"},
				"imageList": []any{
					map[string]any{"urlDefault": serverURL + "/img/1"},
				},
			}},
		}}}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, pageHTML(t, state))
	})
	mux.HandleFunc("/user/profile/author1", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, serverURL+"/", http.StatusFound)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		state := map[string]any{"profile": map[string]any{"userInfo": map[string]any{
			"nickname": "其他人",
			"redId":    "999999999",
		}}}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, pageHTML(t, state))
	})
	mux.HandleFunc("/img/", func(w http.ResponseWriter, r *http.Request) { writePNG(t, w) })
	server := newTLSServer(t, mux)
	serverURL = server.URL
	xhsUserNoteBase = server.URL

	d := newTestDownloader(t)
	d.lastPage = time.Now().Add(-time.Hour)
	res := d.Download(context.Background(), server.URL+"/explore/note1?xsec_token=note-tok", "a1=abc", false)
	if res.Status != result.Downloaded || len(res.Posts) != 1 {
		t.Fatalf("status=%s posts=%+v message=%s", res.Status, res.Posts, res.Message)
	}
	if got := res.Posts[0].AuthorHandle; got == "999999999" {
		t.Fatalf("wrong redirect leaked another user's redId: %q", got)
	}
	if got := res.Posts[0].AuthorHandle; got != "" {
		t.Fatalf("author handle=%q want empty instead of internal author id", got)
	}
}

func TestParseInitialStateSSRNoteData(t *testing.T) {
	html := `<script>window.__INITIAL_STATE__ = {"noteData":{"data":{"noteData":{` +
		`"noteId":"6b22eada000000002503830b","type":"video","title":"难道不是辣条音吗",` +
		`"desc":"正文","user":{"userId":"uid-1","nickName":"万有尹栗"},` +
		`"video":{"consumer":{"originVideoKey":"1040g2so328rpbp0b30e05q6mp8nodip40pdc038"},` +
		`"media":{"stream":{"h264":[{"masterUrl":"http://sns-video-v6.xhscdn.com/stream/low.mp4","streamType":259}]}}}` +
		`}}}}}</script>`

	note, err := ParseInitialState(html)
	if err != nil {
		t.Fatalf("ParseInitialState: %v", err)
	}
	if note.ID != "6b22eada000000002503830b" || note.Title != "难道不是辣条音吗" || note.Author != "万有尹栗" {
		t.Fatalf("note=%+v", note)
	}
	if note.VideoURL != "https://sns-video-bd.xhscdn.com/1040g2so328rpbp0b30e05q6mp8nodip40pdc038" {
		t.Fatalf("video=%q want origin URL", note.VideoURL)
	}
}

func TestParseInitialStatePrefersUnwatermarkedStream(t *testing.T) {
	html := `<script>window.__INITIAL_STATE__ = {"note":{"noteDetailMap":{"v1":{"note":{` +
		`"noteId":"v1","video":{"media":{"stream":{"h264":[` +
		`{"masterUrl":"https://x/watermarked.mp4","qualityType":"HD","height":1080,"width":1920,"streamType":259},` +
		`{"masterUrl":"https://x/clean.mp4","qualityType":"HD","height":1080,"width":1920,"streamType":258}]}}}` +
		`}}}}}</script>`

	note, err := ParseInitialState(html)
	if err != nil {
		t.Fatalf("ParseInitialState: %v", err)
	}
	if note.VideoURL != "https://x/clean.mp4" {
		t.Fatalf("video=%q want unwatermarked stream", note.VideoURL)
	}
}

func TestBrowserHeadersMatchChrome133(t *testing.T) {
	page := pageHeaders()
	if got := page.Get("Sec-Ch-Ua"); got != `"Not(A:Brand";v="99", "Google Chrome";v="133", "Chromium";v="133"` {
		t.Fatalf("Sec-Ch-Ua=%q", got)
	}
	if page.Get("Sec-Ch-Ua-Platform") != `"Windows"` || page.Get("Sec-Fetch-Mode") != "navigate" ||
		page.Get("Sec-Fetch-Dest") != "document" || page.Get("Upgrade-Insecure-Requests") != "1" {
		t.Fatalf("page headers incomplete: %v", page)
	}
	api := apiHeaders("https://www.xiaohongshu.com/user/profile/u1")
	if api.Get("Sec-Fetch-Mode") != "cors" || api.Get("Sec-Fetch-Dest") != "empty" ||
		api.Get("Referer") != "https://www.xiaohongshu.com/user/profile/u1" {
		t.Fatalf("api headers invalid: %v", api)
	}
}

func TestDownloadStopsOnLoginRedirect(t *testing.T) {
	oldHosts := directNoteHosts
	directNoteHosts = []string{"127.0.0.1"}
	t.Cleanup(func() { directNoteHosts = oldHosts })

	srv := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/explore/note1" {
			http.Redirect(w, r, "https://www.xiaohongshu.com/login?redirectPath=x", http.StatusFound)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	d := newTestDownloader(t)
	res := d.Download(context.Background(), srv.URL+"/explore/note1?xsec_token=tok", "a1=abc; web_session=x", false)
	if res.Status != result.Failed || !strings.Contains(res.Message, "登录态已失效") {
		t.Fatalf("res=%+v", res)
	}
	if msg, blocked := d.riskBlocked(); !blocked || !strings.Contains(msg, "登录态失效") {
		t.Fatalf("login redirect must stop further requests: blocked=%v msg=%q", blocked, msg)
	}
}

func TestDownloadDeletedFileSkipsUntilForce(t *testing.T) {
	server := newXSHSite(t)
	d := newTestDownloader(t)
	d.History = history.Open(d.DataDir)
	url := server.URL + "/explore/note1?xsec_token=tok"

	first := d.Download(context.Background(), url, "a1=abc", false)
	if first.Status != result.Downloaded || len(first.Posts) != 1 || len(first.Posts[0].Files) == 0 {
		t.Fatalf("first=%+v", first)
	}
	file := first.Posts[0].Files[0]
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}

	second := d.Download(context.Background(), url, "a1=abc", false)
	if second.Status != result.Skipped || len(second.Posts) != 1 || len(second.Posts[0].Files) != 0 {
		t.Fatalf("deleted file should still skip: %+v", second)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("deleted file must not be re-created without force: %v", err)
	}

	third := d.Download(context.Background(), url, "a1=abc", true)
	if third.Status != result.Downloaded || len(third.Posts) != 1 || len(third.Posts[0].Files) == 0 {
		t.Fatalf("force should redownload: %+v", third)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("force did not restore file: %v", err)
	}
}
