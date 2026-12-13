package cookies

import (
	"os"
	"strings"
	"testing"
)

func TestHeaderForHostPrefersHostOnlyCookies(t *testing.T) {
	entries := []Entry{
		{Name: "acw_tc", Value: "domain", Domain: ".xiaohongshu.com"},
		{Name: "acw_tc", Value: "www", Domain: "www.xiaohongshu.com"},
		{Name: "acw_tc", Value: "edith", Domain: "edith.xiaohongshu.com"},
		{Name: "a1", Value: "A", Domain: ".xiaohongshu.com"},
		{Name: "web_session", Value: "S", Domain: ".xiaohongshu.com"},
	}

	got := HeaderForHost(entries, "www.xiaohongshu.com")
	pairs, _, err := ParseMap(got)
	if err != nil {
		t.Fatal(err)
	}
	if pairs["acw_tc"] != "www" || pairs["a1"] != "A" || pairs["web_session"] != "S" {
		t.Fatalf("www header=%q", got)
	}
	if strings.Contains(got, "edith") {
		t.Fatalf("www must not carry edith cookie: %q", got)
	}

	got = HeaderForHost(entries, "edith.xiaohongshu.com")
	pairs, _, err = ParseMap(got)
	if err != nil {
		t.Fatal(err)
	}
	if pairs["acw_tc"] != "edith" {
		t.Fatalf("edith header=%q", got)
	}

	got = HeaderForHost(entries, "as.xiaohongshu.com")
	pairs, _, err = ParseMap(got)
	if err != nil {
		t.Fatal(err)
	}
	if pairs["acw_tc"] != "domain" {
		t.Fatalf("fallback domain cookie=%q", got)
	}
}

func TestImportXiaohongshuWritesDomainEntries(t *testing.T) {
	dir := t.TempDir()
	raw := `{"cookies":[
		{"name":"a1","value":"abc","domain":".xiaohongshu.com"},
		{"name":"acw_tc","value":"domain","domain":".xiaohongshu.com"},
		{"name":"acw_tc","value":"www","domain":"www.xiaohongshu.com"},
		{"name":"third","value":"x","domain":".evil.com"}
	]}`
	if _, err := Import(dir, "xiaohongshu", strings.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	entries, err := LoadEntries(dir, "xiaohongshu")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Fatalf("entries=%d want 3: %+v", len(entries), entries)
	}
	header := HeaderForHost(entries, "www.xiaohongshu.com")
	if !strings.Contains(header, "acw_tc=www") || strings.Contains(header, "acw_tc=domain") {
		t.Fatalf("header=%q", header)
	}
	if strings.Contains(header, "third=") {
		t.Fatalf("third-party cookie kept: %q", header)
	}
}

func TestImportXiaohongshuHeaderInputRemovesDomainEntries(t *testing.T) {
	dir := t.TempDir()
	raw := `[{"name":"a1","value":"abc","domain":".xiaohongshu.com"}]`
	if _, err := Import(dir, "xiaohongshu", strings.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(EntriesPath(dir, "xiaohongshu")); err != nil {
		t.Fatalf("sidecar missing: %v", err)
	}
	if _, err := Import(dir, "xiaohongshu", strings.NewReader("Cookie: a1=abc; webId=web; web_session=sess")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(EntriesPath(dir, "xiaohongshu")); !os.IsNotExist(err) {
		t.Fatalf("stale sidecar should be removed, err=%v", err)
	}
}
