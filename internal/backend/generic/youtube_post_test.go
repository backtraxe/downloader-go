package generic

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/PuerkitoBio/goquery"

	"github.com/backtraxe/downloader-go/internal/history"
	"github.com/backtraxe/downloader-go/internal/httpclient"
	"github.com/backtraxe/downloader-go/internal/result"
)

func TestYouTubePostID(t *testing.T) {
	cases := map[string]string{
		"https://youtube.com/post/Ugkxjj8B62jrFenL-KjJfgtIGxbNHhzZVuXN?is=x": "Ugkxjj8B62jrFenL-KjJfgtIGxbNHhzZVuXN",
		"https://www.youtube.com/post/abc_123":                               "abc_123",
		"https://m.youtube.com/post/abc-123/":                                "abc-123",
		"https://youtu.be/abc":                                               "",
		"https://www.youtube.com/watch?v=abc":                                "",
		"https://www.youtube.com/post/":                                      "",
		"https://www.youtube.com/post/abc/extra":                             "",
	}
	for raw, want := range cases {
		if got := YouTubePostID(raw); got != want {
			t.Errorf("YouTubePostID(%q)=%q want %q", raw, got, want)
		}
	}
}

func TestDownloadYouTubePostImagesAndHistory(t *testing.T) {
	img := pngBytes(t, 400, 400)
	var pageRequests, smallRequests, largeRequests, secondRequests atomic.Int64
	var mux *http.ServeMux
	mux = http.NewServeMux()
	postJSON := map[string]any{
		"contents": map[string]any{
			"backstagePostRenderer": map[string]any{
				"postId":     "UgkxTestPost123",
				"authorText": map[string]any{"runs": []any{map[string]any{"text": "Alas"}}},
				"authorEndpoint": map[string]any{
					"browseEndpoint": map[string]any{"browseId": "UC123channel"},
				},
				"contentText": map[string]any{"runs": []any{
					map[string]any{"text": "帖子正文#标签"},
				}},
				"backstageAttachment": map[string]any{
					"postMultiImageRenderer": map[string]any{
						"images": []any{
							map[string]any{"backstageImageRenderer": map[string]any{
								"image": map[string]any{"thumbnails": []any{
									map[string]any{"url": "http://www.youtube.com/media/small1.png", "width": 100, "height": 100},
									map[string]any{"url": "http://www.youtube.com/media/large1.png", "width": 800, "height": 800},
								}},
							}},
							map[string]any{"backstageImageRenderer": map[string]any{
								"image": map[string]any{"thumbnails": []any{
									map[string]any{"url": "http://www.youtube.com/media/large2.png", "width": 600, "height": 600},
								}},
							}},
						},
					},
				},
			},
		},
	}
	payload, err := json.Marshal(postJSON)
	if err != nil {
		t.Fatal(err)
	}
	mux.HandleFunc("/post/UgkxTestPost123", func(w http.ResponseWriter, r *http.Request) {
		pageRequests.Add(1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<html><head><title>Alas发布的帖子 - YouTube</title></head><body><script>var ytInitialData = %s;</script></body></html>`, payload)
	})
	mux.HandleFunc("/media/small1.png", func(w http.ResponseWriter, r *http.Request) {
		smallRequests.Add(1)
		w.Header().Set("Content-Type", "image/png")
		w.Write(img)
	})
	mux.HandleFunc("/media/large1.png", func(w http.ResponseWriter, r *http.Request) {
		largeRequests.Add(1)
		w.Header().Set("Content-Type", "image/png")
		w.Write(img)
	})
	mux.HandleFunc("/media/large2.png", func(w http.ResponseWriter, r *http.Request) {
		secondRequests.Add(1)
		w.Header().Set("Content-Type", "image/png")
		w.Write(img)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	rawURL := "http://www.youtube.com/post/UgkxTestPost123?is=token"
	dataDir := t.TempDir()
	store := history.Open(dataDir)
	d := &Downloader{
		HTTP:    httpclient.New(httpclient.Options{Profile: httpclient.Chrome120, Proxy: srv.URL}),
		DataDir: dataDir,
		History: store,
	}
	res := d.Download(context.Background(), rawURL, false)
	if res.Status != result.Downloaded || len(res.Posts) != 1 {
		t.Fatalf("res=%+v", res)
	}
	post := res.Posts[0]
	if post.Site != "youtube" || post.Author != "Alas" || post.AuthorHandle != "UC123channel" ||
		post.WorkID != "UgkxTestPost123" {
		t.Fatalf("post=%+v", post)
	}
	if post.Title != "帖子正文#标签" || post.CaptionText != "帖子正文$标签" {
		t.Fatalf("title=%q caption=%q", post.Title, post.CaptionText)
	}
	if len(post.Files) != 2 || filepath.Base(post.Files[0]) != "001.png" || filepath.Base(post.Files[1]) != "002.png" {
		t.Fatalf("files=%v", post.Files)
	}
	wantDir := filepath.Join("download", "youtube", "Alas", "帖子正文#标签_UgkxTestPost123")
	rel, err := filepath.Rel(dataDir, filepath.Dir(post.Files[0]))
	if err != nil {
		t.Fatal(err)
	}
	if rel != wantDir {
		t.Fatalf("dir=%q want %q", rel, wantDir)
	}
	if smallRequests.Load() != 0 || largeRequests.Load() != 1 || secondRequests.Load() != 1 {
		t.Fatalf("requests small=%d large=%d second=%d", smallRequests.Load(), largeRequests.Load(), secondRequests.Load())
	}
	rec, found, err := store.Get(history.WorkKey("youtube", "", "UgkxTestPost123"))
	if err != nil || !found || !rec.Complete || len(rec.Files) != 2 {
		t.Fatalf("history=%+v found=%v err=%v", rec, found, err)
	}
	if rec.Title != "帖子正文#标签" || rec.CaptionText != "帖子正文$标签" {
		t.Fatalf("history title=%q caption=%q", rec.Title, rec.CaptionText)
	}

	// 删除本地文件后仍按历史跳过，不重新请求图片。
	if err := os.Remove(post.Files[0]); err != nil {
		t.Fatal(err)
	}
	beforeSmall, beforeLarge, beforeSecond := smallRequests.Load(), largeRequests.Load(), secondRequests.Load()
	second := d.Download(context.Background(), rawURL, false)
	if second.Status != result.Skipped || len(second.Posts) != 1 || len(second.Posts[0].Files) != 0 {
		t.Fatalf("second=%+v", second)
	}
	if second.Posts[0].Author != "Alas" || second.Posts[0].AuthorHandle != "UC123channel" ||
		second.Posts[0].CaptionText != "帖子正文$标签" {
		t.Fatalf("second post=%+v", second.Posts[0])
	}
	if smallRequests.Load() != beforeSmall || largeRequests.Load() != beforeLarge || secondRequests.Load() != beforeSecond {
		t.Fatalf("history skip requested images again")
	}
	if pageRequests.Load() < 2 {
		t.Fatalf("page requests=%d", pageRequests.Load())
	}
}

func TestParseYouTubePostSingleImageAndSimpleText(t *testing.T) {
	data := map[string]any{
		"backstagePostRenderer": map[string]any{
			"postId": "UgkxSingle",
			"authorText": map[string]any{
				"simpleText": "作者",
			},
			"authorEndpoint": map[string]any{
				"browseEndpoint": map[string]any{"browseId": "UC-single"},
			},
			"backstageAttachment": map[string]any{
				"backstageImageRenderer": map[string]any{
					"image": map[string]any{"thumbnails": []any{
						map[string]any{"url": "https://yt3.ggpht.com/a=s100", "width": 100.0, "height": 100.0},
						map[string]any{"url": "https://yt3.ggpht.com/a=s800", "width": 800.0, "height": 800.0},
					}},
				},
			},
		},
	}
	payload, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(
		`<html><head><title>作者发布的帖子 - YouTube</title></head><body><script>var ytInitialData = ` + string(payload) + `;</script></body></html>`))
	if err != nil {
		t.Fatal(err)
	}
	post, ok := parseYouTubePost(doc, "https://www.youtube.com/post/UgkxSingle")
	if !ok {
		t.Fatal("post not parsed")
	}
	if post.PostID != "UgkxSingle" || post.Author != "作者" || post.AuthorID != "UC-single" || post.Title != "作者发布的帖子" {
		t.Fatalf("post=%+v", post)
	}
	if len(post.Images) != 1 || post.Images[0].URL != "https://yt3.ggpht.com/a=s800" {
		t.Fatalf("images=%+v", post.Images)
	}
}
