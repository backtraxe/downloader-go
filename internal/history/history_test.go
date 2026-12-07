package history

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWorkKey(t *testing.T) {
	if got := WorkKey("xhs", "author", "note"); got != "xhs:note" {
		t.Fatalf("WorkKey=%q", got)
	}
	if got := WorkKey("douyin", "", "aweme"); got != "douyin:aweme" {
		t.Fatalf("fallback WorkKey=%q", got)
	}
	if got := WorkKey("xhs", "author", ""); got != "" {
		t.Fatalf("empty work id should not produce key: %q", got)
	}
}

func TestStoreRecordAndExistingFile(t *testing.T) {
	dir := t.TempDir()
	mediaDir := filepath.Join(dir, "download", "xhs", "author")
	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mediaPath := filepath.Join(mediaDir, "001.jpg")
	if err := os.WriteFile(mediaPath, []byte("image"), 0o600); err != nil {
		t.Fatal(err)
	}

	store := Open(dir)
	if err := store.Update("xhs:author:note", func(rec *WorkRecord) {
		rec.Site = "xhs"
		rec.WorkID = "note"
		rec.AuthorID = "author"
		rec.Author = "旧昵称"
		rec.Title = "旧标题"
		record, err := store.NewFileRecord("image:001", mediaPath)
		if err != nil {
			t.Fatal(err)
		}
		rec.Files["image:001"] = record
	}); err != nil {
		t.Fatal(err)
	}

	reopened := Open(dir)
	rec, found, err := reopened.Get("xhs:author:note")
	if err != nil || !found {
		t.Fatalf("found=%v err=%v", found, err)
	}
	if rec.AuthorID != "author" || rec.WorkID != "note" {
		t.Fatalf("record=%+v", rec)
	}
	path, ok, err := reopened.ExistingFile("xhs:author:note", "image:001")
	if err != nil || !ok || path != mediaPath {
		t.Fatalf("path=%q ok=%v err=%v", path, ok, err)
	}

	if err := os.Remove(mediaPath); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := reopened.ExistingFile("xhs:author:note", "image:001"); err != nil || ok {
		t.Fatalf("removed file should not be reused: ok=%v err=%v", ok, err)
	}
}

func TestExistingFileIgnoresSizeChange(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "001.jpg")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := Open(dir)
	if err := store.Update("douyin:a:w", func(rec *WorkRecord) {
		rec.Files["image:001"] = FileRecord{
			Role: "image:001",
			Path: "001.jpg",
			Size: 3,
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("changed-size"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, ok, err := store.ExistingFile("douyin:a:w", "image:001")
	if err != nil || !ok || got != path {
		t.Fatalf("history hit should skip regardless of size: path=%q ok=%v err=%v", got, ok, err)
	}
}
