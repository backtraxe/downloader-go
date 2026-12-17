package douyin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/backtraxe/downloader-go/internal/history"
	"github.com/backtraxe/downloader-go/internal/result"
)

func TestDownloadUserPaginatesAndResumes(t *testing.T) {
	oldBase, oldInfoBase := userAPIBase, userInfoAPIBase
	t.Cleanup(func() {
		userAPIBase, userInfoAPIBase = oldBase, oldInfoBase
	})

	var srv *httptest.Server
	detail := func(id, title, image string) map[string]any {
		return map[string]any{
			"awemeId":    id,
			"desc":       title,
			"authorInfo": map[string]any{"nickname": "作者", "uid": "author-1"},
			"images": []any{
				map[string]any{"urlList": []any{srv.URL + image}},
			},
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/aweme/v1/web/aweme/post/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		cursor := r.URL.Query().Get("max_cursor")
		switch cursor {
		case "", "0":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status_code": 0,
				"aweme_list":  []any{detail("work-1", "第一篇", "/img1.png")},
				"max_cursor":  1,
				"has_more":    true,
			})
		case "1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status_code": 0,
				"aweme_list":  []any{detail("work-2", "第二篇", "/img2.png")},
				"max_cursor":  2,
				"has_more":    false,
			})
		default:
			http.Error(w, "unexpected cursor "+cursor, http.StatusBadRequest)
		}
	})
	var infoHits atomic.Int32
	mux.HandleFunc("/web/api/v2/user/info/", func(w http.ResponseWriter, r *http.Request) {
		infoHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status_code":0,"user_info":{"unique_id":"","short_id":"984513433"}}`))
	})
	mux.HandleFunc("/img1.png", func(w http.ResponseWriter, r *http.Request) { writePNG(w) })
	mux.HandleFunc("/img2.png", func(w http.ResponseWriter, r *http.Request) { writePNG(w) })
	srv = httptest.NewServer(mux)
	defer srv.Close()
	userAPIBase = srv.URL
	userInfoAPIBase = srv.URL

	d := testDownloader(t)
	d.History = history.Open(d.DataDir)
	d.UserLimit = 1
	d.UserPageDelay = time.Nanosecond
	d.UserWorkDelay = time.Nanosecond
	first := d.DownloadUser(context.Background(), "https://www.douyin.com/user/sec-1", "UIFID=x; ttwid=y", false)
	if first.Status != result.Downloaded || len(first.Posts) != 1 {
		t.Fatalf("first=%+v", first)
	}
	if len(first.Posts[0].Files) != 1 {
		t.Fatalf("first files=%v", first.Posts[0].Files)
	}
	if first.Posts[0].AuthorHandle != "984513433" {
		t.Fatalf("author handle=%q want 984513433", first.Posts[0].AuthorHandle)
	}
	if infoHits.Load() != 1 {
		t.Fatalf("user info hits=%d want 1", infoHits.Load())
	}
	cursor, found, err := d.History.GetAuthor(history.AuthorKey("douyin", "sec-1"))
	if err != nil || !found || cursor.Cursor != "1" || !cursor.HasMore {
		t.Fatalf("cursor=%+v found=%v err=%v", cursor, found, err)
	}

	second := d.DownloadUser(context.Background(), "https://www.douyin.com/user/sec-1", "UIFID=x; ttwid=y", false)
	if second.Status != result.Downloaded || len(second.Posts) != 1 {
		t.Fatalf("second=%+v", second)
	}
	if len(second.Posts[0].Files) != 1 {
		t.Fatalf("second run should download only the older work: %v", second.Posts[0].Files)
	}
	if second.Posts[0].WorkID != "work-2" {
		t.Fatalf("resume should continue from saved cursor: %+v", second.Posts)
	}
	if second.Posts[0].AuthorHandle != "984513433" {
		t.Fatalf("cached author handle=%q want 984513433", second.Posts[0].AuthorHandle)
	}
	if infoHits.Load() != 1 {
		t.Fatalf("cached 抖音号 still fetched: hits=%d", infoHits.Load())
	}
}

func TestUserProfileID(t *testing.T) {
	if !IsUserProfileURL("https://www.douyin.com/user/MS4wLjA?foo=bar") {
		t.Fatal("expected user profile URL")
	}
	if got := UserProfileID("https://www.douyin.com/user/MS4wLjA?foo=bar"); got != "MS4wLjA" {
		t.Fatalf("id=%q", got)
	}
	if !IsUserProfileURL("https://www.iesdouyin.com/share/user/MS4wLjA?share_id=x") {
		t.Fatal("expected iesdouyin share profile URL")
	}
	if got := UserProfileID("https://www.iesdouyin.com/share/user/MS4wLjA?share_id=x"); got != "MS4wLjA" {
		t.Fatalf("share id=%q", got)
	}
	if got := UserProfileID("https://www.iesdouyin.com/share/user/?sec_uid=MS4wLjA"); got != "MS4wLjA" {
		t.Fatalf("share query id=%q", got)
	}
	if IsUserProfileURL("https://www.douyin.com/video/123") {
		t.Fatal("video URL must not be a profile")
	}
}

func TestDownloadUserRateLimit(t *testing.T) {
	if !(&Downloader{}).waitUser(context.Background(), 0) {
		t.Fatal("zero delay should not block")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if (&Downloader{}).waitUser(ctx, time.Hour) {
		t.Fatal("cancelled context should stop wait")
	}
}

func TestDownloadUserStopsAtLimitWithinPage(t *testing.T) {
	oldBase, oldInfoBase := userAPIBase, userInfoAPIBase
	t.Cleanup(func() {
		userAPIBase, userInfoAPIBase = oldBase, oldInfoBase
	})

	var srv *httptest.Server
	detail := func(id, title, image string) map[string]any {
		return map[string]any{
			"awemeId":    id,
			"desc":       title,
			"authorInfo": map[string]any{"nickname": "作者", "uid": "author-1", "uniqueId": "from_item"},
			"images": []any{
				map[string]any{"urlList": []any{srv.URL + image}},
			},
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/aweme/v1/web/aweme/post/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("max_cursor") != "0" {
			http.Error(w, "unexpected cursor", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status_code": 0,
			"aweme_list": []any{
				detail("work-1", "第一篇", "/img1.png"),
				detail("work-2", "第二篇", "/img2.png"),
			},
			"max_cursor": 2,
			"has_more":   false,
		})
	})
	// 主页信息接口失败时继续使用作品自带的作者信息。
	mux.HandleFunc("/web/api/v2/user/info/", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	mux.HandleFunc("/img1.png", func(w http.ResponseWriter, r *http.Request) { writePNG(w) })
	mux.HandleFunc("/img2.png", func(w http.ResponseWriter, r *http.Request) { writePNG(w) })
	srv = httptest.NewServer(mux)
	defer srv.Close()
	userAPIBase = srv.URL
	userInfoAPIBase = srv.URL

	d := testDownloader(t)
	d.History = history.Open(d.DataDir)
	d.UserLimit = 1
	d.UserPageDelay = time.Nanosecond
	d.UserWorkDelay = time.Nanosecond
	profile := "https://www.douyin.com/user/sec-1"
	cookie := "UIFID=x; ttwid=y"
	authorKey := history.AuthorKey("douyin", "sec-1")

	first := d.DownloadUser(context.Background(), profile, cookie, false)
	if first.Status != result.Downloaded || len(first.Posts) != 1 || first.Posts[0].WorkID != "work-1" {
		t.Fatalf("first=%+v", first)
	}
	if first.Posts[0].AuthorHandle != "from_item" {
		t.Fatalf("author handle=%q want from_item", first.Posts[0].AuthorHandle)
	}
	cursor, found, err := d.History.GetAuthor(authorKey)
	if err != nil || !found || cursor.Cursor != "0" || !cursor.HasMore {
		t.Fatalf("cursor=%+v found=%v err=%v", cursor, found, err)
	}

	second := d.DownloadUser(context.Background(), profile, cookie, false)
	if second.Status != result.Downloaded || len(second.Posts) != 2 {
		t.Fatalf("second=%+v", second)
	}
	if second.Posts[0].WorkID != "work-1" || len(second.Posts[0].Files) != 0 ||
		second.Posts[1].WorkID != "work-2" || len(second.Posts[1].Files) != 1 {
		t.Fatalf("second posts=%+v", second.Posts)
	}
	cursor, found, err = d.History.GetAuthor(authorKey)
	if err != nil || !found || cursor.Cursor != "2" || cursor.HasMore {
		t.Fatalf("final cursor=%+v found=%v err=%v", cursor, found, err)
	}
}
