package xhs

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/backtraxe/downloader-go/internal/history"
	"github.com/backtraxe/downloader-go/internal/result"
)

func TestDownloadUserPaginatesAndResumes(t *testing.T) {
	oldAPI, oldNote := xhsUserAPIBase, xhsUserNoteBase
	t.Cleanup(func() {
		xhsUserAPIBase, xhsUserNoteBase = oldAPI, oldNote
	})

	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/api/sns/web/v1/user_posted", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Sec-Ch-Ua"); !strings.Contains(got, `v="133"`) {
			t.Errorf("Sec-Ch-Ua=%q", got)
		}
		if r.Header.Get("Sec-Fetch-Mode") != "cors" || r.Header.Get("Sec-Fetch-Dest") != "empty" {
			t.Errorf("fetch headers missing: %v", r.Header)
		}
		if r.Header.Get("X-Rap-Param") == "" {
			t.Error("missing X-Rap-Param")
		}
		if ref := r.Header.Get("Referer"); !strings.Contains(ref, "/user/profile/author1") {
			t.Errorf("referer=%q", ref)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"code":    0,
			"data": map[string]any{
				"notes": []any{map[string]any{
					"note_id":    "note1",
					"xsec_token": "tok",
				}},
				"cursor":   "",
				"has_more": false,
			},
		})
	})
	var profileHits atomic.Int32
	mux.HandleFunc("/user/profile/author1", func(w http.ResponseWriter, r *http.Request) {
		profileHits.Add(1)
		state := map[string]any{"profile": map[string]any{"userInfo": map[string]any{
			"nickname": "作者",
			"redId":    "277410541",
		}}}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, pageHTML(t, state))
	})
	mux.HandleFunc("/explore/note1", func(w http.ResponseWriter, r *http.Request) {
		state := map[string]any{"note": map[string]any{"noteDetailMap": map[string]any{
			"note1": map[string]any{"note": map[string]any{
				"noteId": "note1",
				"title":  "测试标题",
				"user":   map[string]any{"nickname": "作者", "userId": "author1"},
				"imageList": []any{
					map[string]any{"urlDefault": srv.URL + "/img/1"},
				},
			}},
		}}}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, pageHTML(t, state))
	})
	mux.HandleFunc("/img/1", func(w http.ResponseWriter, r *http.Request) {
		writePNG(t, w)
	})
	srv = newTLSServer(t, mux)
	defer srv.Close()
	xhsUserAPIBase = srv.URL
	xhsUserNoteBase = srv.URL

	d := newTestDownloader(t)
	d.History = history.Open(d.DataDir)
	d.UserLimit = 1
	d.UserPageDelay = time.Nanosecond
	// 避免测试中的单篇下载限速等待。
	d.lastPage = time.Now().Add(-time.Hour)
	first := d.DownloadUser(context.Background(), "https://www.xiaohongshu.com/user/profile/author1", "a1=abc; web_session=x", false)
	if first.Status != result.Downloaded || len(first.Posts) != 1 {
		direct := d.Download(context.Background(), srv.URL+"/explore/note1?xsec_token=tok", "a1=abc; web_session=x", false)
		t.Fatalf("first=%+v direct=%+v", first, direct)
	}
	if len(first.Posts[0].Files) != 1 {
		t.Fatalf("first files=%v", first.Posts[0].Files)
	}
	if first.Posts[0].AuthorHandle != "277410541" {
		t.Fatalf("first author handle=%q want 277410541", first.Posts[0].AuthorHandle)
	}
	if profileHits.Load() != 1 {
		t.Fatalf("profile hits=%d want 1", profileHits.Load())
	}

	d.lastPage = time.Now().Add(-time.Hour)
	second := d.DownloadUser(context.Background(), "https://www.xiaohongshu.com/user/profile/author1", "a1=abc; web_session=x", false)
	if second.Status != result.Skipped || len(second.Posts) != 1 {
		t.Fatalf("second=%+v", second)
	}
	if len(second.Posts[0].Files) != 0 {
		t.Fatalf("second files=%v", second.Posts[0].Files)
	}
	if second.Posts[0].AuthorHandle != "277410541" {
		t.Fatalf("skipped author handle=%q want 277410541", second.Posts[0].AuthorHandle)
	}
	if profileHits.Load() != 1 {
		t.Fatalf("cached profile handle still fetched: hits=%d", profileHits.Load())
	}
}

func TestUserProfileID(t *testing.T) {
	if !IsUserProfileURL("https://www.xiaohongshu.com/user/profile/abc123?xsec_token=t") {
		t.Fatal("expected profile URL")
	}
	if got := UserProfileID("https://www.xiaohongshu.com/user/profile/abc123?xsec_token=t"); got != "abc123" {
		t.Fatalf("id=%q", got)
	}
	if !IsUserProfileURL("https://m.xiaohongshu.com/user/profile/abc123?xsec_token=t") {
		t.Fatal("expected mobile profile URL")
	}
	if got := UserProfileID("https://m.xiaohongshu.com/user/profile/abc123?xsec_token=t"); got != "abc123" {
		t.Fatalf("mobile id=%q", got)
	}
	if !IsUserProfileURL("https://m.rednote.com/user/profile/abc123") {
		t.Fatal("expected rednote mobile profile URL")
	}
	if IsUserProfileURL("https://www.xiaohongshu.com/explore/abc123") {
		t.Fatal("note URL must not be profile")
	}
}

func TestDownloadUserResumesFromCursor(t *testing.T) {
	oldAPI, oldNote := xhsUserAPIBase, xhsUserNoteBase
	t.Cleanup(func() {
		xhsUserAPIBase, xhsUserNoteBase = oldAPI, oldNote
	})

	var srv *httptest.Server
	notePage := func(noteID, title, image string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			state := map[string]any{"note": map[string]any{"noteDetailMap": map[string]any{
				noteID: map[string]any{"note": map[string]any{
					"noteId": noteID,
					"title":  title,
					"user":   map[string]any{"nickname": "作者", "userId": "author1"},
					"imageList": []any{
						map[string]any{"urlDefault": srv.URL + image},
					},
				}},
			}}}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, pageHTML(t, state))
		}
	}
	mux := http.NewServeMux()
	note1Hits := 0
	mux.HandleFunc("/api/sns/web/v1/user_posted", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("cursor") {
		case "":
			// 故意省略 success 字段，验证 code=0 的响应仍按成功处理。
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"notes": []any{
						map[string]any{"note_id": "note1", "xsec_token": "tok"},
						map[string]any{"note_id": "note2", "xsec_token": "tok"},
					},
					"cursor":   "next",
					"has_more": true,
				},
			})
		case "next":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"notes":    []any{map[string]any{"note_id": "note3", "xsec_token": "tok"}},
					"cursor":   "",
					"has_more": false,
				},
			})
		default:
			http.Error(w, "unexpected cursor", http.StatusBadRequest)
		}
	})
	mux.HandleFunc("/explore/note1", func(w http.ResponseWriter, r *http.Request) {
		note1Hits++
		notePage("note1", "第一篇", "/img/1")(w, r)
	})
	mux.HandleFunc("/explore/note2", notePage("note2", "第二篇", "/img/2"))
	mux.HandleFunc("/explore/note3", notePage("note3", "第三篇", "/img/3"))
	mux.HandleFunc("/img/1", func(w http.ResponseWriter, r *http.Request) { writePNG(t, w) })
	mux.HandleFunc("/img/2", func(w http.ResponseWriter, r *http.Request) { writePNG(t, w) })
	mux.HandleFunc("/img/3", func(w http.ResponseWriter, r *http.Request) { writePNG(t, w) })
	srv = newTLSServer(t, mux)
	defer srv.Close()
	xhsUserAPIBase = srv.URL
	xhsUserNoteBase = srv.URL

	d := newTestDownloader(t)
	d.History = history.Open(d.DataDir)
	d.UserLimit = 1
	d.UserPageDelay = time.Nanosecond
	cookie := "a1=abc; web_session=x"
	profile := "https://www.xiaohongshu.com/user/profile/author1"
	authorKey := history.AuthorKey("xiaohongshu", "author1")

	d.lastPage = time.Now().Add(-time.Hour)
	first := d.DownloadUser(context.Background(), profile, cookie, false)
	if first.Status != result.Downloaded || len(first.Posts) != 1 || first.Posts[0].WorkID != "note1" {
		t.Fatalf("first=%+v", first)
	}
	firstNoteHits := note1Hits
	cursor, found, err := d.History.GetAuthor(authorKey)
	if err != nil || !found || cursor.Cursor != "" || !cursor.HasMore {
		t.Fatalf("cursor=%+v found=%v err=%v", cursor, found, err)
	}

	d.lastPage = time.Now().Add(-time.Hour)
	second := d.DownloadUser(context.Background(), profile, cookie, false)
	if second.Status != result.Downloaded || len(second.Posts) != 2 {
		t.Fatalf("second=%+v", second)
	}
	if second.Posts[0].WorkID != "note1" || len(second.Posts[0].Files) != 0 ||
		second.Posts[1].WorkID != "note2" || len(second.Posts[1].Files) != 1 {
		t.Fatalf("second posts=%+v", second.Posts)
	}
	if note1Hits != firstNoteHits {
		t.Fatalf("history hit should skip note page: before=%d after=%d", firstNoteHits, note1Hits)
	}
	cursor, found, err = d.History.GetAuthor(authorKey)
	if err != nil || !found || cursor.Cursor != "next" || !cursor.HasMore {
		t.Fatalf("second cursor=%+v found=%v err=%v", cursor, found, err)
	}

	d.lastPage = time.Now().Add(-time.Hour)
	third := d.DownloadUser(context.Background(), profile, cookie, false)
	if third.Status != result.Downloaded || len(third.Posts) != 1 || third.Posts[0].WorkID != "note3" {
		t.Fatalf("third=%+v", third)
	}
	cursor, found, err = d.History.GetAuthor(authorKey)
	if err != nil || !found || cursor.Cursor != "" || cursor.HasMore {
		t.Fatalf("final cursor=%+v found=%v err=%v", cursor, found, err)
	}
}

func TestDownloadShortLinkToUserProfile(t *testing.T) {
	oldAPI, oldNote, oldProfileRe := xhsUserAPIBase, xhsUserNoteBase, xhsUserProfileRe
	t.Cleanup(func() {
		xhsUserAPIBase, xhsUserNoteBase, xhsUserProfileRe = oldAPI, oldNote, oldProfileRe
	})
	xhsUserProfileRe = regexp.MustCompile(`(?i)^https?://[^/]+/user/profile/([a-z0-9]+)`)

	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/short/profile", func(w http.ResponseWriter, r *http.Request) {
		target := srv.URL + "/user/profile/author1?xsec_token=tok"
		http.Redirect(w, r, srv.URL+"/login?redirectPath="+url.QueryEscape(target), http.StatusFound)
	})
	mux.HandleFunc("/api/sns/web/v1/user_posted", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"notes":    []any{map[string]any{"note_id": "note1", "xsec_token": "tok"}},
				"cursor":   "",
				"has_more": false,
			},
		})
	})
	mux.HandleFunc("/explore/note1", func(w http.ResponseWriter, r *http.Request) {
		state := map[string]any{"note": map[string]any{"noteDetailMap": map[string]any{
			"note1": map[string]any{"note": map[string]any{
				"noteId": "note1",
				"title":  "主页短链笔记",
				"user":   map[string]any{"nickname": "作者", "userId": "author1"},
				"imageList": []any{
					map[string]any{"urlDefault": srv.URL + "/img/1"},
				},
			}},
		}}}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, pageHTML(t, state))
	})
	mux.HandleFunc("/img/1", func(w http.ResponseWriter, r *http.Request) { writePNG(t, w) })
	srv = newTLSServer(t, mux)
	defer srv.Close()
	xhsUserAPIBase = srv.URL
	xhsUserNoteBase = srv.URL

	d := newTestDownloader(t)
	d.History = history.Open(d.DataDir)
	d.UserLimit = 1
	d.UserPageDelay = time.Nanosecond
	d.lastPage = time.Now().Add(-time.Hour)
	res := d.Download(context.Background(), srv.URL+"/short/profile", "a1=abc; web_session=x", false)
	if res.Status != result.Downloaded || len(res.Posts) != 1 || res.Posts[0].WorkID != "note1" {
		t.Fatalf("res=%+v", res)
	}
}

func TestDownloadUserStopsAfterRiskControl(t *testing.T) {
	oldAPI, oldNote := xhsUserAPIBase, xhsUserNoteBase
	t.Cleanup(func() {
		xhsUserAPIBase, xhsUserNoteBase = oldAPI, oldNote
	})

	var note2Hits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/api/sns/web/v1/user_posted", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"code":    0,
			"data": map[string]any{
				"notes": []any{
					map[string]any{"note_id": "note1", "xsec_token": "tok1"},
					map[string]any{"note_id": "note2", "xsec_token": "tok2"},
				},
				"cursor":   "",
				"has_more": false,
			},
		})
	})
	mux.HandleFunc("/explore/note1", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	mux.HandleFunc("/explore/note2", func(w http.ResponseWriter, r *http.Request) {
		note2Hits.Add(1)
		w.WriteHeader(http.StatusOK)
	})
	srv := newTLSServer(t, mux)
	defer srv.Close()
	xhsUserAPIBase = srv.URL
	xhsUserNoteBase = srv.URL

	d := newTestDownloader(t)
	d.UserPageDelay = time.Nanosecond
	d.lastPage = time.Now().Add(-time.Hour)
	res := d.DownloadUser(context.Background(), "https://www.xiaohongshu.com/user/profile/author1", "a1=abc; web_session=x", false)
	if res.Status != result.Failed || !strings.Contains(res.Message, "冷却中") {
		t.Fatalf("res=%+v", res)
	}
	if got := note2Hits.Load(); got != 0 {
		t.Fatalf("note2 hits=%d, should stop after risk", got)
	}
}

func TestDownloadUserProfileRiskDoesNotBlockDownloads(t *testing.T) {
	oldAPI, oldNote := xhsUserAPIBase, xhsUserNoteBase
	t.Cleanup(func() {
		xhsUserAPIBase, xhsUserNoteBase = oldAPI, oldNote
	})

	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/user/profile/author1", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	mux.HandleFunc("/api/sns/web/v1/user_posted", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"notes":    []any{map[string]any{"note_id": "note1", "xsec_token": "tok"}},
				"cursor":   "",
				"has_more": false,
			},
		})
	})
	mux.HandleFunc("/explore/note1", func(w http.ResponseWriter, r *http.Request) {
		state := map[string]any{"note": map[string]any{"noteDetailMap": map[string]any{
			"note1": map[string]any{"note": map[string]any{
				"noteId": "note1",
				"title":  "标题",
				"user":   map[string]any{"nickname": "作者", "userId": "author1", "redId": "277410541"},
				"imageList": []any{
					map[string]any{"urlDefault": srv.URL + "/img/1"},
				},
			}},
		}}}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, pageHTML(t, state))
	})
	mux.HandleFunc("/img/1", func(w http.ResponseWriter, r *http.Request) { writePNG(t, w) })
	srv = newTLSServer(t, mux)
	defer srv.Close()
	xhsUserAPIBase = srv.URL
	xhsUserNoteBase = srv.URL

	d := newTestDownloader(t)
	d.UserLimit = 1
	d.UserPageDelay = time.Nanosecond
	d.lastPage = time.Now().Add(-time.Hour)
	res := d.DownloadUser(context.Background(), "https://www.xiaohongshu.com/user/profile/author1", "a1=abc; web_session=x", false)
	if res.Status != result.Downloaded || len(res.Posts) != 1 {
		t.Fatalf("res=%+v", res)
	}
	if msg, blocked := d.riskBlocked(); blocked {
		t.Fatalf("optional profile fetch triggered risk cooldown: %s", msg)
	}
	if res.Posts[0].AuthorHandle != "277410541" {
		t.Fatalf("author handle=%q want 277410541", res.Posts[0].AuthorHandle)
	}
}

func TestDownloadUserRefreshesUncheckedCachedHandle(t *testing.T) {
	oldAPI, oldNote := xhsUserAPIBase, xhsUserNoteBase
	t.Cleanup(func() {
		xhsUserAPIBase, xhsUserNoteBase = oldAPI, oldNote
	})

	var srv *httptest.Server
	var profileHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/user/profile/author1", func(w http.ResponseWriter, r *http.Request) {
		profileHits.Add(1)
		state := map[string]any{"profile": map[string]any{"userInfo": map[string]any{
			"nickname": "作者",
			"redId":    "277410541",
		}}}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, pageHTML(t, state))
	})
	mux.HandleFunc("/api/sns/web/v1/user_posted", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"notes":    []any{map[string]any{"note_id": "note1", "xsec_token": "tok"}},
				"cursor":   "",
				"has_more": false,
			},
		})
	})
	mux.HandleFunc("/explore/note1", func(w http.ResponseWriter, r *http.Request) {
		state := map[string]any{"note": map[string]any{"noteDetailMap": map[string]any{
			"note1": map[string]any{"note": map[string]any{
				"noteId": "note1",
				"title":  "标题",
				"user":   map[string]any{"nickname": "作者", "userId": "author1"},
				"imageList": []any{
					map[string]any{"urlDefault": srv.URL + "/img/1"},
				},
			}},
		}}}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, pageHTML(t, state))
	})
	mux.HandleFunc("/img/1", func(w http.ResponseWriter, r *http.Request) { writePNG(t, w) })
	srv = newTLSServer(t, mux)
	defer srv.Close()
	xhsUserAPIBase = srv.URL
	xhsUserNoteBase = srv.URL

	d := newTestDownloader(t)
	d.History = history.Open(d.DataDir)
	d.UserLimit = 1
	d.UserPageDelay = time.Nanosecond
	d.lastPage = time.Now().Add(-time.Hour)
	key := history.AuthorKey("xiaohongshu", "author1")
	if err := d.History.SaveAuthor(history.AuthorRecord{
		Key:          key,
		Site:         "xiaohongshu",
		AuthorID:     "author1",
		AuthorHandle: "wrong-old-id",
	}); err != nil {
		t.Fatal(err)
	}

	res := d.DownloadUser(context.Background(), "https://www.xiaohongshu.com/user/profile/author1", "a1=abc; web_session=x", false)
	if res.Status != result.Downloaded || len(res.Posts) != 1 {
		t.Fatalf("res=%+v", res)
	}
	if profileHits.Load() != 1 {
		t.Fatalf("unchecked cache must trigger profile fetch, hits=%d", profileHits.Load())
	}
	if res.Posts[0].AuthorHandle != "277410541" {
		t.Fatalf("author handle=%q want 277410541", res.Posts[0].AuthorHandle)
	}
	rec, found, err := d.History.GetAuthor(key)
	if err != nil || !found || rec.AuthorHandleVersion < history.AuthorHandleCacheVersion || rec.AuthorHandle != "277410541" {
		t.Fatalf("author record=%+v found=%v err=%v", rec, found, err)
	}
}

func TestDownloadUserStopsWhenLoginRequired(t *testing.T) {
	oldAPI, oldNote := xhsUserAPIBase, xhsUserNoteBase
	t.Cleanup(func() {
		xhsUserAPIBase, xhsUserNoteBase = oldAPI, oldNote
	})

	var apiHits atomic.Int32
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/user/profile/author1", func(w http.ResponseWriter, r *http.Request) {
		state := map[string]any{"profile": map[string]any{"userInfo": map[string]any{
			"nickname": "作者",
			"redId":    "277410541",
		}}}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, pageHTML(t, state))
	})
	mux.HandleFunc("/api/sns/web/v1/user_posted", func(w http.ResponseWriter, r *http.Request) {
		apiHits.Add(1)
		http.Redirect(w, r, "/login?redirectPath=x", http.StatusFound)
	})
	mux.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, "<html>login</html>")
	})
	srv = newTLSServer(t, mux)
	defer srv.Close()
	xhsUserAPIBase = srv.URL
	xhsUserNoteBase = srv.URL

	d := newTestDownloader(t)
	d.UserLimit = 1
	d.UserPageDelay = time.Nanosecond
	res := d.DownloadUser(context.Background(), "https://www.xiaohongshu.com/user/profile/author1", "a1=abc; web_session=x", false)
	if res.Status != result.Failed || !strings.Contains(res.Message, "登录态已失效") {
		t.Fatalf("res=%+v", res)
	}
	if apiHits.Load() != 1 {
		t.Fatalf("login failure must stop further requests: hits=%d", apiHits.Load())
	}
}

func TestDownloadUserStopsOnCaptchaRedirect(t *testing.T) {
	oldAPI, oldNote := xhsUserAPIBase, xhsUserNoteBase
	t.Cleanup(func() {
		xhsUserAPIBase, xhsUserNoteBase = oldAPI, oldNote
	})

	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/user/profile/author1", func(w http.ResponseWriter, r *http.Request) {
		state := map[string]any{"profile": map[string]any{"userInfo": map[string]any{
			"nickname": "作者",
			"redId":    "277410541",
		}}}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, pageHTML(t, state))
	})
	mux.HandleFunc("/api/sns/web/v1/user_posted", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/website-login/captcha?verifyUuid=u1&verifyBiz=461", http.StatusFound)
	})
	mux.HandleFunc("/website-login/captcha", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, "<html>captcha</html>")
	})
	srv = newTLSServer(t, mux)
	defer srv.Close()
	xhsUserAPIBase = srv.URL
	xhsUserNoteBase = srv.URL

	d := newTestDownloader(t)
	res := d.DownloadUser(context.Background(), "https://www.xiaohongshu.com/user/profile/author1", "a1=abc; web_session=x", false)
	if res.Status != result.Failed || !strings.Contains(res.Message, "冷却中") ||
		!strings.Contains(res.Message, "website-login/captcha") {
		t.Fatalf("res=%+v", res)
	}
	if msg, blocked := d.riskBlocked(); !blocked || !strings.Contains(msg, "验证页面") {
		t.Fatalf("blocked=%v msg=%q", blocked, msg)
	}
}
