package coolapk

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/PuerkitoBio/goquery"

	"github.com/backtraxe/downloader-go/internal/httpclient"
)

func TestCleanCoverURL(t *testing.T) {
	cases := []struct{ in, want string }{
		{"https://image.coolapk.com/feed/2026/a-livepic@2370x3499.jpg.m.jpg", "https://image.coolapk.com/feed/2026/a-livepic@2370x3499.jpg"},
		{"https://image.coolapk.com/feed/2026/b-livepic@100x200.jpg.s.jpg", "https://image.coolapk.com/feed/2026/b-livepic@100x200.jpg"},
		{"https://image.coolapk.com/feed/2026/c-livepic.jpg.thumbnail.jpg", "https://image.coolapk.com/feed/2026/c-livepic.jpg"},
		// 无扩展的裸 .m.jpg 也补出规范封面。
		{"https://image.coolapk.com/feed/2026/d-livepic.m.jpg", "https://image.coolapk.com/feed/2026/d-livepic.jpg"},
		{"https://image.coolapk.com/feed/2026/e-livepic.jpg", "https://image.coolapk.com/feed/2026/e-livepic.jpg"},
	}
	for _, tc := range cases {
		if got := cleanCoverURL(tc.in); got != tc.want {
			t.Errorf("cleanCoverURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestResolveLivePhotoReturnsVideoCandidate(t *testing.T) {
	var apiCalls, videoServed int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/video.mp4":
			videoServed++
			w.Header().Set("Content-Type", "video/mp4")
			w.WriteHeader(http.StatusOK)
			if len(r.Header.Get("User-Agent")) == 0 {
				t.Errorf("missing User-Agent header")
			}
			_, _ = w.Write([]byte("mp4"))
		default:
			apiCalls++
			if want := "https://www.coolapk.com/cover-livepic@2370x3499.jpg"; r.URL.Query().Get("picUrl") != want {
				t.Errorf("picUrl = %q, want %q", r.URL.Query().Get("picUrl"), want)
			}
			http.Redirect(w, r, "/video.mp4", http.StatusFound)
		}
	}))
	defer server.Close()

	// 第二张是非实况图：showVideo 不应被它触发。
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(
		`<html><body><img class="message-image" src="/plain@100x100.jpg.m.jpg"><img class="message-image" src="/cover-livepic@2370x3499.jpg.m.jpg"></body></html>`))
	if err != nil {
		t.Fatal(err)
	}

	client := httpclient.New(httpclient.Options{Profile: httpclient.Chrome120})
	d := newDownloader(t.TempDir(), client, server.URL)
	candidates := d.resolveLivePhoto(context.Background(), doc, "https://www.coolapk.com/feed/75337396")

	if len(candidates) != 1 {
		t.Fatalf("got %d candidates, want 1: %+v", len(candidates), candidates)
	}
	if candidates[0].Kind != ".mp4" {
		t.Fatalf("got kind %q want .mp4", candidates[0].Kind)
	}
	if !strings.HasSuffix(candidates[0].URL, "/video.mp4") {
		t.Fatalf("got url %q want /video.mp4", candidates[0].URL)
	}
	if apiCalls != 1 || videoServed != 1 {
		t.Fatalf("apiCalls=%d videoServed=%d, want 1/1", apiCalls, videoServed)
	}
}

func TestResolveLivePhotoSkipsWithoutAppRedirect(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("mp4"))
	}))
	defer server.Close()

	doc, err := goquery.NewDocumentFromReader(strings.NewReader(
		`<html><body><img class="message-image" src="/cover-livepic@1x2.jpg.m.jpg"></body></html>`))
	if err != nil {
		t.Fatal(err)
	}

	client := httpclient.New(httpclient.Options{Profile: httpclient.Chrome120})
	d := newDownloader(t.TempDir(), client, server.URL)
	candidates := d.resolveLivePhoto(context.Background(), doc, "https://www.coolapk.com/feed/75337396")

	// 无 302 时 showVideo 地址本身不是可下载的媒体直链：后续下载不带
	// App 头会失败并污染整页结果，因此必须不产生候选。
	if len(candidates) != 0 {
		t.Fatalf("got %d candidates without API redirect, want 0: %+v", len(candidates), candidates)
	}
}

func TestResolveLivePhotoSkipsNonRedirectResponses(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		contentType string
	}{
		{"json error", http.StatusOK, "application/json"},
		{"not found", http.StatusNotFound, "text/html"},
		{"forbidden", http.StatusForbidden, "application/json"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte("{}"))
			}))
			defer server.Close()

			doc, err := goquery.NewDocumentFromReader(strings.NewReader(
				`<html><body><img class="message-image" src="/cover-livepic@1x2.jpg.m.jpg"></body></html>`))
			if err != nil {
				t.Fatal(err)
			}

			client := httpclient.New(httpclient.Options{Profile: httpclient.Chrome120})
			d := newDownloader(t.TempDir(), client, server.URL)
			candidates := d.resolveLivePhoto(context.Background(), doc, "https://www.coolapk.com/feed/75337396")
			if len(candidates) != 0 {
				t.Fatalf("got %d candidates for %s, want 0: %+v", len(candidates), tc.name, candidates)
			}
		})
	}
}
