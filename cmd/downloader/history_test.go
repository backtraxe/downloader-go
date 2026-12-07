package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/backtraxe/downloader-go/internal/history"
)

func TestHistoryCommandListShowForget(t *testing.T) {
	dir := t.TempDir()
	store := history.Open(dir)
	for _, key := range []string{"douyin:work-1", "douyin:work-2"} {
		if err := store.Update(key, func(rec *history.WorkRecord) {
			rec.Site = "douyin"
			rec.WorkID = strings.TrimPrefix(key, "douyin:")
			rec.Title = "标题"
			rec.Author = "作者"
			rec.LastStatus = "downloaded"
		}); err != nil {
			t.Fatal(err)
		}
	}
	authorKey := history.AuthorKey("douyin", "sec-1")
	if err := store.SaveAuthor(history.AuthorRecord{
		Key: authorKey, Site: "douyin", AuthorID: "sec-1", Cursor: "9", HasMore: true,
	}); err != nil {
		t.Fatal(err)
	}

	var out, errOut bytes.Buffer
	if code := runHistoryCommand([]string{"list", "--limit", "1"}, dir, &out, &errOut); code != 0 {
		t.Fatalf("list code=%d stderr=%s", code, errOut.String())
	}
	if lines := strings.Count(strings.TrimSpace(out.String()), "\n") + 1; lines != 1 {
		t.Fatalf("list should honor limit: %q", out.String())
	}

	out.Reset()
	if code := runHistoryCommand([]string{"show", "douyin:work-1"}, dir, &out, &errOut); code != 0 {
		t.Fatalf("show code=%d stderr=%s", code, errOut.String())
	}
	if !strings.Contains(out.String(), `"work_id": "work-1"`) {
		t.Fatalf("show output=%q", out.String())
	}

	if code := runHistoryCommand([]string{"forget", "douyin:work-1"}, dir, &out, &errOut); code != 0 {
		t.Fatalf("forget code=%d stderr=%s", code, errOut.String())
	}
	if _, found, err := store.Get("douyin:work-1"); err != nil || found {
		t.Fatalf("work still present found=%v err=%v", found, err)
	}

	if code := runHistoryCommand([]string{"forget-author", "douyin", "sec-1"}, dir, &out, &errOut); code != 0 {
		t.Fatalf("forget-author code=%d stderr=%s", code, errOut.String())
	}
	if _, found, err := store.GetAuthor(authorKey); err != nil || found {
		t.Fatalf("cursor still present found=%v err=%v", found, err)
	}
}

func TestHistoryCommandUsage(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := runHistoryCommand(nil, t.TempDir(), &out, &errOut); code != 2 {
		t.Fatalf("code=%d", code)
	}
	if !strings.Contains(errOut.String(), "history list") {
		t.Fatalf("stderr=%q", errOut.String())
	}
	errOut.Reset()
	if code := runHistoryCommand([]string{"list", "--limit", "1", "extra"}, t.TempDir(), &out, &errOut); code != 2 {
		t.Fatalf("extra args code=%d", code)
	}
}

func TestHistoryForgetMissingAndSiteAlias(t *testing.T) {
	dir := t.TempDir()
	var out, errOut bytes.Buffer
	if code := runHistoryCommand([]string{"forget", "douyin:missing"}, dir, &out, &errOut); code != 1 {
		t.Fatalf("missing forget code=%d", code)
	}
	if !strings.Contains(errOut.String(), "未找到") {
		t.Fatalf("stderr=%q", errOut.String())
	}

	store := history.Open(dir)
	key := history.AuthorKey("xiaohongshu", "author1")
	if err := store.SaveAuthor(history.AuthorRecord{
		Key: key, Site: "xiaohongshu", AuthorID: "author1", Cursor: "3", HasMore: true,
	}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	if code := runHistoryCommand([]string{"forget-author", "xhs", "author1"}, dir, &out, &errOut); code != 0 {
		t.Fatalf("alias code=%d stderr=%s", code, errOut.String())
	}
	if _, found, err := store.GetAuthor(key); err != nil || found {
		t.Fatalf("cursor still present found=%v err=%v", found, err)
	}
	if code := runHistoryCommand([]string{"forget-author", "unknown", "author1"}, dir, &out, &errOut); code != 2 {
		t.Fatalf("unknown site code=%d", code)
	}
}
