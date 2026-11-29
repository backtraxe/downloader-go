package coolapk

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/backtraxe/downloader-go/internal/fsutil"
	"github.com/backtraxe/downloader-go/internal/httpclient"
	"github.com/backtraxe/downloader-go/internal/result"
)

// TestDownloadRerunSkipsExistingLivePhotoFiles 重发同一条酷安链接：实况视频
// 已存在时必须整体视为"已存在"，不能用 <stem>_1.mp4 重复落盘再走一遍上传。
func TestDownloadRerunSkipsExistingLivePhotoFiles(t *testing.T) {
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()

	mux.HandleFunc("/feed/75337396", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(w, `<html><head><title>酷安实况</title></head><body><img class="message-image" src="%s/cover-livepic@2370x3499.jpg.m.jpg"></body></html>`, srv.URL)
	})
	mux.HandleFunc("/cover-livepic@2370x3499.jpg.m.jpg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(pngBytes(t, 400))
	})
	mux.HandleFunc("/v6/livePhoto/showVideo", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/video.mp4", http.StatusFound)
	})
	mux.HandleFunc("/video.mp4", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write([]byte("mp4"))
	})

	d := newDownloader(t.TempDir(), httpclient.New(httpclient.Options{Profile: httpclient.Chrome120}), srv.URL)
	ctx := context.Background()

	first := d.Download(ctx, srv.URL+"/feed/75337396", false)
	if first.Status != result.Downloaded || len(first.Posts) != 1 || len(first.Posts[0].Files) != 2 {
		t.Fatalf("first run: %+v", first)
	}

	second := d.Download(ctx, srv.URL+"/feed/75337396", false)
	if second.Status != result.Skipped {
		t.Fatalf("rerun status = %s (%s), want skipped", second.Status, second.Message)
	}

	root := filepath.Dir(first.Posts[0].Files[0])
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && !fsutil.IsPartialDownload(e.Name()) {
			names = append(names, e.Name())
		}
	}
	if len(names) != 2 {
		t.Fatalf("rerun must not write new files: %v", names)
	}
}

// TestDownloadLivePhotoResolutionFailureKeepsStills 实况封面在但 App API
// 解析失败：只下载原图，结果仍是完整成功，不能出现失败项。
func TestDownloadLivePhotoResolutionFailureKeepsStills(t *testing.T) {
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
		http.NotFound(w, r)
	})

	d := newDownloader(t.TempDir(), httpclient.New(httpclient.Options{Profile: httpclient.Chrome120}), srv.URL)
	res := d.Download(context.Background(), srv.URL+"/feed", false)

	if res.Status != result.Downloaded || len(res.Posts) != 1 || len(res.Posts[0].Files) != 1 {
		t.Fatalf("want downloaded with 1 still only, got %+v", res)
	}
	if got := showVideoCalls.Load(); got != 1 {
		t.Errorf("showVideo calls = %d, want 1", got)
	}
}
