package coolapk

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/backtraxe/downloader-go/internal/httpclient"
	"github.com/backtraxe/downloader-go/internal/result"
)

// pngBytes 生成短边 >=300px 的 PNG，避免被通用后端判成装饰图。
func pngBytes(t *testing.T, size int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, size, size))
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestDownloadFeedWithoutNumericID 验证无数字 ID 的酷安串号：原图照常
// 下载，实况图通过 App API 解析出 mp4 候选，全程不 panic。
func TestDownloadFeedWithoutNumericIDDownloadsStillsAndVideo(t *testing.T) {
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()

	var showVideoCalls atomic.Int32
	mux.HandleFunc("/feed", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(w, `<html><head><title>酷安实况</title></head><body><img class="message-image" src="%s/cover-livepic@2370x3499.jpg.m.jpg"></body></html>`, srv.URL)
	})
	mux.HandleFunc("/cover-livepic@2370x3499.jpg.m.jpg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(pngBytes(t, 400))
	})
	mux.HandleFunc("/v6/livePhoto/showVideo", func(w http.ResponseWriter, r *http.Request) {
		showVideoCalls.Add(1)
		if want := srv.URL + "/cover-livepic@2370x3499.jpg"; r.URL.Query().Get("picUrl") != want {
			t.Errorf("picUrl = %q, want %q", r.URL.Query().Get("picUrl"), want)
		}
		http.Redirect(w, r, "/video.mp4", http.StatusFound)
	})
	mux.HandleFunc("/video.mp4", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write([]byte("mp4"))
	})

	d := newDownloader(t.TempDir(), httpclient.New(httpclient.Options{Profile: httpclient.Chrome120}), srv.URL)
	res := d.Download(context.Background(), srv.URL+"/feed", false)

	if res.Status != result.Downloaded {
		t.Fatalf("status = %s (%s), want downloaded", res.Status, res.Message)
	}
	if len(res.Posts) != 1 || len(res.Posts[0].Files) != 2 {
		t.Fatalf("want 1 post with 2 files, got %+v", res)
	}
	if ext := filepath.Ext(res.Posts[0].Files[0]); ext != ".jpg" {
		t.Errorf("file[0] = %s, want .jpg", res.Posts[0].Files[0])
	}
	if ext := filepath.Ext(res.Posts[0].Files[1]); ext != ".mp4" {
		t.Errorf("file[1] = %s, want .mp4", res.Posts[0].Files[1])
	}
	if got := showVideoCalls.Load(); got != 1 {
		t.Errorf("showVideo calls = %d, want 1", got)
	}
}

// TestDownloadFeedWithoutLivePhoto 非实况串号：只下载原图，不触碰 App API。
func TestDownloadFeedWithoutLivePhoto(t *testing.T) {
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()

	var showVideoCalls atomic.Int32
	mux.HandleFunc("/feed", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(w, `<html><head><title>酷安图文</title></head><body><img class="message-image" src="%s/plain.jpg"></body></html>`, srv.URL)
	})
	mux.HandleFunc("/plain.jpg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(pngBytes(t, 400))
	})
	mux.HandleFunc("/v6/livePhoto/showVideo", func(w http.ResponseWriter, r *http.Request) {
		showVideoCalls.Add(1)
		http.Error(w, "unexpected", http.StatusInternalServerError)
	})

	d := newDownloader(t.TempDir(), httpclient.New(httpclient.Options{Profile: httpclient.Chrome120}), srv.URL)
	res := d.Download(context.Background(), srv.URL+"/feed", false)

	if res.Status != result.Downloaded {
		t.Fatalf("status = %s (%s), want downloaded", res.Status, res.Message)
	}
	if len(res.Posts) != 1 || len(res.Posts[0].Files) != 1 {
		t.Fatalf("want 1 post with 1 file, got %+v", res)
	}
	if got := showVideoCalls.Load(); got != 0 {
		t.Errorf("showVideo calls = %d, want 0", got)
	}
}
