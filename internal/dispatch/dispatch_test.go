package dispatch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/backtraxe/downloader-go/internal/httpclient"
	"github.com/backtraxe/downloader-go/internal/logging"
	"github.com/backtraxe/downloader-go/internal/result"
)

func writeCookie(t *testing.T, dataDir, site, content string) {
	t.Helper()
	dir := filepath.Join(dataDir, "cookies")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, site+".txt"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func okHandler(name string, calls *[]string) func(context.Context, string, bool) result.Result {
	return func(context.Context, string, bool) result.Result {
		*calls = append(*calls, name)
		return result.Result{Status: result.Downloaded}
	}
}

func TestRoutesAndCookieGate(t *testing.T) {
	calls := []string{}
	h := Handlers{
		XHS: func(context.Context, string, string, bool) result.Result {
			calls = append(calls, "xhs")
			return result.Result{Status: result.Downloaded}
		},
		YTDLP:   okHandler("ytdlp", &calls),
		Generic: okHandler("generic", &calls),
	}
	d := &Dispatcher{DataDir: t.TempDir(), Handlers: h}
	if got := d.Dispatch(context.Background(), "https://www.xiaohongshu.com/explore/1?xsec_token=x", false); got.Status != result.Failed {
		t.Fatalf("missing cookie should fail: %+v", got)
	}
	if got := d.Dispatch(context.Background(), "https://youtu.be/x", false); got.Status != result.Downloaded {
		t.Fatalf("%+v", got)
	}
	if len(calls) != 1 || calls[0] != "ytdlp" {
		t.Fatalf("%v", calls)
	}
}

func TestDispatchXHSLoadsCookieVerbatimAndPropagatesForce(t *testing.T) {
	dir := t.TempDir()
	// 小红书把笔记内容置于登录墙后：分发层原样转发完整 Cookie
	//（含 web_session 登录态），缺登录态时笔记页会落到 /login。
	writeCookie(t, dir, "xiaohongshu", "a1=abc; webId=web; web_session=sess")

	var gotURL, gotCookie string
	var gotForce, hasRequestID bool
	d := &Dispatcher{DataDir: dir, Handlers: Handlers{
		XHS: func(ctx context.Context, url, cookie string, force bool) result.Result {
			gotURL, gotCookie, gotForce = url, cookie, force
			hasRequestID = logging.RequestID(ctx) != ""
			return result.Result{Status: result.Downloaded}
		},
	}}

	const raw = "https://www.xiaohongshu.com/explore/1?xsec_token=x"
	if got := d.Dispatch(context.Background(), raw, true); got.Status != result.Downloaded {
		t.Fatalf("%+v", got)
	}
	if gotURL != raw {
		t.Fatalf("url=%q", gotURL)
	}
	if gotCookie != "a1=abc; webId=web; web_session=sess" {
		t.Fatalf("cookie=%q", gotCookie)
	}
	if !gotForce {
		t.Fatal("force not propagated")
	}
	if !hasRequestID {
		t.Fatal("dispatch must open a logging request scope")
	}
}

func TestDispatchCoolapkRoutesToCoolapkHandler(t *testing.T) {
	var gotURL string
	var gotForce bool
	d := &Dispatcher{DataDir: t.TempDir(), Handlers: Handlers{
		Coolapk: func(_ context.Context, url string, force bool) result.Result {
			gotURL, gotForce = url, force
			return result.Result{Status: result.Downloaded}
		},
	}}
	const raw = "https://www.coolapk.com/feed/75337396"
	if got := d.Dispatch(context.Background(), raw, true); got.Status != result.Downloaded {
		t.Fatalf("%+v", got)
	}
	if gotURL != raw || !gotForce {
		t.Fatalf("url=%q force=%v", gotURL, gotForce)
	}
}

func TestDispatchDouyinNoteAndVideo(t *testing.T) {
	dir := t.TempDir()
	writeCookie(t, dir, "douyin", "UIFID=u; ttwid=t")

	var noteURL, noteCookie string
	var noteForce bool
	var videoCalled bool
	d := &Dispatcher{DataDir: dir, Handlers: Handlers{
		DouyinNote: func(_ context.Context, url, cookie string, force bool) result.Result {
			noteURL, noteCookie, noteForce = url, cookie, force
			return result.Result{Status: result.Downloaded}
		},
		DouyinVideo: func(context.Context, string, string, bool) result.Result {
			videoCalled = true
			return result.Result{Status: result.Downloaded}
		},
	}}

	const note = "https://www.douyin.com/note/123"
	if got := d.Dispatch(context.Background(), note, true); got.Status != result.Downloaded {
		t.Fatalf("%+v", got)
	}
	if noteURL != note || noteCookie != "UIFID=u; ttwid=t" || !noteForce {
		t.Fatalf("note url=%q cookie=%q force=%v", noteURL, noteCookie, noteForce)
	}

	if got := d.Dispatch(context.Background(), "https://www.douyin.com/video/456", false); got.Status != result.Downloaded {
		t.Fatalf("%+v", got)
	}
	if !videoCalled {
		t.Fatal("video handler not called")
	}
}

func TestDispatchDouyinMissingCookieFails(t *testing.T) {
	d := &Dispatcher{DataDir: t.TempDir(), Handlers: Handlers{
		DouyinNote: func(context.Context, string, string, bool) result.Result {
			t.Fatal("handler should not run without cookie")
			return result.Result{}
		},
	}}
	got := d.Dispatch(context.Background(), "https://www.douyin.com/note/123", false)
	if got.Status != result.Failed {
		t.Fatalf("%+v", got)
	}
	if !strings.Contains(got.Message, filepath.Join("cookies", "douyin.txt")) {
		t.Fatalf("message should point at cookie path: %q", got.Message)
	}
}

func TestDispatchDouyinShortLinkResolvesBeforeRouting(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host == "v.douyin.com" {
			http.Redirect(w, r, "http://www.douyin.com/note/123", http.StatusFound)
			return
		}
		w.Write([]byte("ok"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	writeCookie(t, dir, "douyin", "UIFID=u; ttwid=t")

	var gotURL string
	d := &Dispatcher{
		HTTP:    httpclient.New(httpclient.Options{Profile: httpclient.Chrome120, Timeouts: httpclient.DefaultTimeouts(), Proxy: srv.URL}),
		DataDir: dir,
		Handlers: Handlers{
			DouyinNote: func(_ context.Context, url, _ string, _ bool) result.Result {
				gotURL = url
				return result.Result{Status: result.Downloaded}
			},
		},
	}

	if got := d.Dispatch(context.Background(), "http://v.douyin.com/abc", false); got.Status != result.Downloaded {
		t.Fatalf("%+v", got)
	}
	if want := "http://www.douyin.com/note/123"; gotURL != want {
		t.Fatalf("resolved url=%q want %q", gotURL, want)
	}
}

func TestDispatchDouyinNonNoteURLFallsThroughToYTDLP(t *testing.T) {
	calls := []string{}
	d := &Dispatcher{DataDir: t.TempDir(), Handlers: Handlers{
		YTDLP:   okHandler("ytdlp", &calls),
		Generic: okHandler("generic", &calls),
	}}
	if got := d.Dispatch(context.Background(), "https://www.douyin.com/discover", false); got.Status != result.Downloaded {
		t.Fatalf("%+v", got)
	}
	if len(calls) != 1 || calls[0] != "ytdlp" {
		t.Fatalf("%v", calls)
	}
}
func TestDispatchDouyinUserProfile(t *testing.T) {
	dir := t.TempDir()
	writeCookie(t, dir, "douyin", "UIFID=u; ttwid=t")
	var gotURL, gotCookie string
	d := &Dispatcher{DataDir: dir, Handlers: Handlers{
		DouyinUser: func(_ context.Context, url, cookie string, _ bool) result.Result {
			gotURL, gotCookie = url, cookie
			return result.Result{Status: result.Downloaded}
		},
	}}
	res := d.Dispatch(context.Background(), "https://www.douyin.com/user/sec-1", false)
	if res.Status != result.Downloaded {
		t.Fatalf("%+v", res)
	}
	if gotURL != "https://www.douyin.com/user/sec-1" || gotCookie != "UIFID=u; ttwid=t" {
		t.Fatalf("url=%q cookie=%q", gotURL, gotCookie)
	}
}

func TestDispatchXHSUserProfile(t *testing.T) {
	dir := t.TempDir()
	writeCookie(t, dir, "xiaohongshu", "a1=abc; web_session=x")
	var gotURL, gotCookie string
	d := &Dispatcher{DataDir: dir, Handlers: Handlers{
		XHSUser: func(_ context.Context, url, cookie string, _ bool) result.Result {
			gotURL, gotCookie = url, cookie
			return result.Result{Status: result.Downloaded}
		},
	}}
	res := d.Dispatch(context.Background(), "https://www.xiaohongshu.com/user/profile/author1", false)
	if res.Status != result.Downloaded {
		t.Fatalf("%+v", res)
	}
	if gotURL != "https://www.xiaohongshu.com/user/profile/author1" || gotCookie != "a1=abc; web_session=x" {
		t.Fatalf("url=%q cookie=%q", gotURL, gotCookie)
	}
}

func TestDispatchKnownAndUnknownSites(t *testing.T) {
	for _, raw := range []string{
		"https://www.bilibili.com/video/BV1",
		"https://www.youtube.com/watch?v=1",
		"https://www.instagram.com/p/1",
		"https://x.com/user/status/1",
	} {
		calls := []string{}
		d := &Dispatcher{DataDir: t.TempDir(), Handlers: Handlers{
			YTDLP:   okHandler("ytdlp", &calls),
			Generic: okHandler("generic", &calls),
		}}
		if got := d.Dispatch(context.Background(), raw, false); got.Status != result.Downloaded {
			t.Fatalf("%s: %+v", raw, got)
		}
		if len(calls) != 1 || calls[0] != "ytdlp" {
			t.Fatalf("%s: %v", raw, calls)
		}
	}

	calls := []string{}
	d := &Dispatcher{DataDir: t.TempDir(), Handlers: Handlers{
		YTDLP:   okHandler("ytdlp", &calls),
		Generic: okHandler("generic", &calls),
	}}
	if got := d.Dispatch(context.Background(), "https://example.com/page", false); got.Status != result.Downloaded {
		t.Fatalf("%+v", got)
	}
	if len(calls) != 1 || calls[0] != "ytdlp" {
		t.Fatalf("unknown site should try yt-dlp first: %v", calls)
	}
}

func TestDispatchUnknownSiteFallsBackToGeneric(t *testing.T) {
	for _, ytStatus := range []result.Status{result.Failed, result.NoMedia} {
		t.Run(string(ytStatus), func(t *testing.T) {
			calls := []string{}
			d := &Dispatcher{DataDir: t.TempDir(), Handlers: Handlers{
				YTDLP: func(context.Context, string, bool) result.Result {
					calls = append(calls, "ytdlp")
					return result.Result{Status: ytStatus, Message: "yt-dlp 失败"}
				},
				Generic: okHandler("generic", &calls),
			}}
			res := d.Dispatch(context.Background(), "https://vimeo.com/123", false)
			if res.Status != result.Downloaded {
				t.Fatalf("%+v", res)
			}
			if len(calls) != 2 || calls[0] != "ytdlp" || calls[1] != "generic" {
				t.Fatalf("calls=%v", calls)
			}
		})
	}
}

func TestDispatchUnknownSiteKeepsYTDLPFailureWhenGenericFails(t *testing.T) {
	d := &Dispatcher{DataDir: t.TempDir(), Handlers: Handlers{
		YTDLP: func(context.Context, string, bool) result.Result {
			return result.Result{Status: result.Failed, Message: "yt-dlp 不支持"}
		},
		Generic: func(context.Context, string, bool) result.Result {
			return result.Result{Status: result.NoMedia, Message: "未发现可下载内容"}
		},
	}}
	res := d.Dispatch(context.Background(), "https://example.com/page", false)
	if res.Status != result.Failed || res.Message != "yt-dlp 不支持" {
		t.Fatalf("%+v", res)
	}
}

func TestDispatchUnknownSiteGenericOnlyWhenYTDLPNil(t *testing.T) {
	calls := []string{}
	d := &Dispatcher{DataDir: t.TempDir(), Handlers: Handlers{
		Generic: okHandler("generic", &calls),
	}}
	res := d.Dispatch(context.Background(), "https://example.com/page", false)
	if res.Status != result.Downloaded || len(calls) != 1 || calls[0] != "generic" {
		t.Fatalf("res=%+v calls=%v", res, calls)
	}
}

func TestDispatchYTDLPRouteExpandsShortLinks(t *testing.T) {
	var target string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/short" {
			http.Redirect(w, r, target, http.StatusFound)
			return
		}
		w.Write([]byte("ok"))
	}))
	defer srv.Close()

	cases := []struct {
		name   string
		raw    string
		target string
	}{
		{"bilibili", "http://b23.tv/short", "http://www.bilibili.com/video/BV1"},
		{"bilibili bili2233", "http://bili2233.cn/short", "http://www.bilibili.com/video/BV1"},
		{"youtube", "http://youtu.be/short", "http://www.youtube.com/watch?v=1"},
		{"twitter", "http://t.co/short", "http://x.com/user/status/1"},
		{"instagram", "http://instagr.am/short", "http://www.instagram.com/p/1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target = tc.target
			var gotURL string
			d := &Dispatcher{
				HTTP:    httpclient.New(httpclient.Options{Profile: httpclient.Chrome120, Timeouts: httpclient.DefaultTimeouts(), Proxy: srv.URL}),
				DataDir: t.TempDir(),
				Handlers: Handlers{
					YTDLP: func(_ context.Context, url string, _ bool) result.Result {
						gotURL = url
						return result.Result{Status: result.Downloaded}
					},
				},
			}
			if got := d.Dispatch(context.Background(), tc.raw, false); got.Status != result.Downloaded {
				t.Fatalf("%+v", got)
			}
			if gotURL != tc.target {
				t.Fatalf("url=%q want %q", gotURL, tc.target)
			}
		})
	}
}

func TestDispatchDouyinFallthroughUsesResolvedURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host == "v.douyin.com" {
			http.Redirect(w, r, "http://www.douyin.com/discover", http.StatusFound)
			return
		}
		w.Write([]byte("ok"))
	}))
	defer srv.Close()

	var gotURL string
	d := &Dispatcher{
		HTTP:    httpclient.New(httpclient.Options{Profile: httpclient.Chrome120, Timeouts: httpclient.DefaultTimeouts(), Proxy: srv.URL}),
		DataDir: t.TempDir(),
		Handlers: Handlers{
			YTDLP: func(_ context.Context, url string, _ bool) result.Result {
				gotURL = url
				return result.Result{Status: result.Downloaded}
			},
		},
	}
	if got := d.Dispatch(context.Background(), "http://v.douyin.com/short", false); got.Status != result.Downloaded {
		t.Fatalf("%+v", got)
	}
	if want := "http://www.douyin.com/discover"; gotURL != want {
		t.Fatalf("url=%q want %q", gotURL, want)
	}
}

func TestDispatchNilHandlersFailBeforeCookieCheck(t *testing.T) {
	// 未接入的后端即使没有 Cookie 文件，也应报告“尚未接入”而不是缺 Cookie。
	dir := t.TempDir()

	cases := []struct {
		name string
		url  string
		want string
	}{
		{"xhs", "https://www.xiaohongshu.com/explore/1", "小红书后端尚未接入"},
		{"douyin-note", "https://www.douyin.com/note/123", "抖音图文后端尚未接入"},
		{"douyin-video", "https://www.douyin.com/video/456", "抖音视频后端尚未接入"},
		{"ytdlp", "https://youtu.be/x", "yt-dlp后端尚未接入"},
		{"coolapk", "https://www.coolapk.com/feed/75337396", "酷安后端尚未接入"},
		{"generic", "https://example.com/page", "通用网页后端尚未接入"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := &Dispatcher{DataDir: dir}
			got := d.Dispatch(context.Background(), tc.url, false)
			if got.Status != result.Failed || !strings.Contains(got.Message, tc.want) {
				t.Fatalf("%+v, want message containing %q", got, tc.want)
			}
		})
	}
}

func TestDispatchDouyinShareUserProfile(t *testing.T) {
	dir := t.TempDir()
	writeCookie(t, dir, "douyin", "UIFID=u; ttwid=t")
	const raw = "https://www.iesdouyin.com/share/user/sec-1?share_id=x"
	var gotURL string
	d := &Dispatcher{DataDir: dir, Handlers: Handlers{
		DouyinUser: func(_ context.Context, url, _ string, _ bool) result.Result {
			gotURL = url
			return result.Result{Status: result.Downloaded}
		},
	}}
	res := d.Dispatch(context.Background(), raw, false)
	if res.Status != result.Downloaded {
		t.Fatalf("%+v", res)
	}
	if gotURL != raw {
		t.Fatalf("url=%q", gotURL)
	}
}

func TestDispatchBilibiliUserProfile(t *testing.T) {
	var gotURL string
	var gotForce bool
	d := &Dispatcher{DataDir: t.TempDir(), Handlers: Handlers{
		BilibiliUser: func(_ context.Context, url string, force bool) result.Result {
			gotURL, gotForce = url, force
			return result.Result{Status: result.Downloaded}
		},
		YTDLP: func(context.Context, string, bool) result.Result {
			t.Fatal("bilibili user profile must not fall through to ytdlp")
			return result.Result{}
		},
	}}
	raw := "https://space.bilibili.com/3985676/video"
	res := d.Dispatch(context.Background(), raw, true)
	if res.Status != result.Downloaded || gotURL != raw || !gotForce {
		t.Fatalf("res=%+v url=%q force=%v", res, gotURL, gotForce)
	}
}

func TestDispatchBilibiliShortLinkToUserProfile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host == "b23.tv" {
			http.Redirect(w, r, "http://space.bilibili.com/1481675?share=1", http.StatusFound)
			return
		}
		w.Write([]byte("ok"))
	}))
	defer srv.Close()

	var gotURL string
	d := &Dispatcher{
		HTTP:    httpclient.New(httpclient.Options{Profile: httpclient.Chrome120, Timeouts: httpclient.DefaultTimeouts(), Proxy: srv.URL}),
		DataDir: t.TempDir(),
		Handlers: Handlers{
			BilibiliUser: func(_ context.Context, url string, _ bool) result.Result {
				gotURL = url
				return result.Result{Status: result.Downloaded}
			},
			YTDLP: func(context.Context, string, bool) result.Result {
				t.Fatal("bilibili short profile must route to BilibiliUser")
				return result.Result{}
			},
		},
	}
	if got := d.Dispatch(context.Background(), "http://b23.tv/SQ2KDD5", false); got.Status != result.Downloaded {
		t.Fatalf("%+v", got)
	}
	if want := "http://space.bilibili.com/1481675?share=1"; gotURL != want {
		t.Fatalf("url=%q want %q", gotURL, want)
	}
}

func TestDispatchYouTubePostRoutesToGeneric(t *testing.T) {
	var gotURL string
	var gotForce bool
	d := &Dispatcher{DataDir: t.TempDir(), Handlers: Handlers{
		Generic: func(_ context.Context, url string, force bool) result.Result {
			gotURL, gotForce = url, force
			return result.Result{Status: result.Downloaded}
		},
		YTDLP: func(context.Context, string, bool) result.Result {
			t.Fatal("YouTube post must not route to yt-dlp")
			return result.Result{}
		},
	}}
	raw := "https://www.youtube.com/post/Ugkxjj8B62jrFenL-KjJfgtIGxbNHhzZVuXN?is=token"
	res := d.Dispatch(context.Background(), raw, true)
	if res.Status != result.Downloaded || gotURL != raw || !gotForce {
		t.Fatalf("res=%+v url=%q force=%v", res, gotURL, gotForce)
	}
}
