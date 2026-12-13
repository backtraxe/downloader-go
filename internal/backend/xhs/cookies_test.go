package xhs

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/backtraxe/downloader-go/internal/cookies"
)

func TestCookieForHostUsesDomainEntries(t *testing.T) {
	dir := t.TempDir()
	_, err := cookies.WriteEntries(dir, xhsSite, []cookies.Entry{
		{Name: "acw_tc", Value: "domain", Domain: ".xiaohongshu.com"},
		{Name: "acw_tc", Value: "www", Domain: "www.xiaohongshu.com"},
		{Name: "web_session", Value: "sidecar", Domain: ".xiaohongshu.com"},
	})
	if err != nil {
		t.Fatal(err)
	}
	d := &Downloader{DataDir: dir}
	got := d.cookieForHost("www.xiaohongshu.com", "a1=fallback; web_session=fallback")
	pairs, _, err := cookies.ParseMap(got)
	if err != nil {
		t.Fatal(err)
	}
	if pairs["acw_tc"] != "www" || pairs["web_session"] != "sidecar" || pairs["a1"] != "fallback" {
		t.Fatalf("cookie=%q", got)
	}
}

func TestCookieForHostWithoutSidecarReturnsFallback(t *testing.T) {
	d := &Downloader{DataDir: t.TempDir()}
	const fallback = "a1=abc; web_session=sess"
	if got := d.cookieForHost("www.xiaohongshu.com", fallback); got != fallback {
		t.Fatalf("got=%q want %q", got, fallback)
	}
}

func TestFetchPageUsesHostCookie(t *testing.T) {
	var gotCookie atomic.Value
	srv := newTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCookie.Store(r.Header.Get("Cookie"))
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	oldHosts := directNoteHosts
	directNoteHosts = []string{"127.0.0.1"}
	t.Cleanup(func() { directNoteHosts = oldHosts })

	dir := t.TempDir()
	_, err := cookies.WriteEntries(dir, xhsSite, []cookies.Entry{
		{Name: "acw_tc", Value: "domain", Domain: ".xiaohongshu.com"},
		{Name: "acw_tc", Value: "host", Domain: "127.0.0.1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	d := newTestDownloader(t)
	d.DataDir = dir
	_ = d.Download(context.Background(), srv.URL+"/explore/note1?xsec_token=tok", "a1=fallback", false)

	header, _ := gotCookie.Load().(string)
	pairs, _, err := cookies.ParseMap(header)
	if err != nil {
		t.Fatal(err)
	}
	if pairs["acw_tc"] != "host" || pairs["a1"] != "fallback" {
		t.Fatalf("cookie=%q", header)
	}
}
