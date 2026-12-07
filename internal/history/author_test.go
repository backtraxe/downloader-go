package history

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestAuthorCursorRoundTrip(t *testing.T) {
	store := Open(t.TempDir())
	key := AuthorKey("douyin", "sec-1")
	if key != "douyin:sec-1" {
		t.Fatalf("AuthorKey=%q", key)
	}
	rec := AuthorRecord{
		Key:      key,
		Site:     "douyin",
		AuthorID: "sec-1",
		Cursor:   "123",
		HasMore:  true,
	}
	if err := store.SaveAuthor(rec); err != nil {
		t.Fatal(err)
	}
	got, found, err := Open(store.dataDir).GetAuthor(key)
	if err != nil || !found {
		t.Fatalf("found=%v err=%v", found, err)
	}
	if got.Cursor != "123" || !got.HasMore || got.UpdatedAt.IsZero() {
		t.Fatalf("record=%+v", got)
	}
	if err := store.DeleteAuthor(key); err != nil {
		t.Fatal(err)
	}
	if _, found, err := store.GetAuthor(key); err != nil || found {
		t.Fatalf("deleted cursor found=%v err=%v", found, err)
	}
}

func TestListWorksAndDelete(t *testing.T) {
	store := Open(t.TempDir())
	for _, key := range []string{"douyin:b", "douyin:a", "xiaohongshu:c"} {
		if err := store.Update(key, func(rec *WorkRecord) {
			rec.Title = key
			rec.LastStatus = "downloaded"
		}); err != nil {
			t.Fatal(err)
		}
	}
	records, err := store.ListWorks(2)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 2 {
		t.Fatalf("records=%d", len(records))
	}
	if records[0].Key == records[1].Key {
		t.Fatalf("duplicate records: %+v", records)
	}
	if err := store.DeleteWork(records[0].Key); err != nil {
		t.Fatal(err)
	}
	if _, found, err := store.Get(records[0].Key); err != nil || found {
		t.Fatalf("deleted work found=%v err=%v", found, err)
	}
}

func TestSaveAuthorDoesNotTouchWorks(t *testing.T) {
	dir := t.TempDir()
	store := Open(dir)
	if err := store.Update("douyin:w", func(rec *WorkRecord) { rec.Title = "作品" }); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveAuthor(AuthorRecord{
		Key: AuthorKey("douyin", "a"), Site: "douyin", AuthorID: "a",
		Cursor: "1", HasMore: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "history.db")); err != nil {
		t.Fatal(err)
	}
	if _, found, err := store.Get("douyin:w"); err != nil || !found {
		t.Fatalf("work record lost: found=%v err=%v", found, err)
	}
}

func TestExistingWork(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "001.jpg")
	if err := os.WriteFile(path, []byte("image"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := Open(dir)
	if err := store.Update("xiaohongshu:note", func(rec *WorkRecord) {
		rec.Complete = true
		rec.Files["image:001"] = FileRecord{Role: "image:001", Path: "001.jpg", Size: 5}
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.ExistingWork("xiaohongshu:note"); err != nil || !ok {
		t.Fatalf("complete work should hit: ok=%v err=%v", ok, err)
	}
	if err := store.Update("xiaohongshu:note", func(rec *WorkRecord) {
		rec.Complete = false
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.ExistingWork("xiaohongshu:note"); err != nil || ok {
		t.Fatalf("incomplete work should not hit: ok=%v err=%v", ok, err)
	}
	if err := store.Update("xiaohongshu:note", func(rec *WorkRecord) {
		rec.Complete = true
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.ExistingWork("xiaohongshu:note"); err != nil || ok {
		t.Fatalf("missing file should not hit: ok=%v err=%v", ok, err)
	}
}

func TestJSONFallbackOnENOSYS(t *testing.T) {
	dir := t.TempDir()
	store := Open(dir)
	calls := 0
	if err := store.withFallback(func(j *jsonBackend) error {
		calls++
		if j == nil {
			return syscall.ENOSYS
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if calls != 2 || !store.useJSON {
		t.Fatalf("calls=%d useJSON=%v", calls, store.useJSON)
	}
	if _, err := os.Stat(filepath.Join(dir, "history.json")); err != nil {
		t.Fatalf("fallback marker: %v", err)
	}
	if !Open(dir).useJSON {
		t.Fatal("reopened store should use JSON fallback")
	}
}

func TestJSONStoreCRUD(t *testing.T) {
	store := Open(t.TempDir())
	store.useJSON = true
	if err := store.Update("xiaohongshu:note", func(rec *WorkRecord) {
		rec.Site = "xiaohongshu"
		rec.WorkID = "note"
		rec.Complete = true
	}); err != nil {
		t.Fatal(err)
	}
	rec, found, err := store.Get("xiaohongshu:note")
	if err != nil || !found || !rec.Complete {
		t.Fatalf("rec=%+v found=%v err=%v", rec, found, err)
	}
	if err := store.SaveAuthor(AuthorRecord{
		Key: AuthorKey("douyin", "sec"), Site: "douyin", AuthorID: "sec", Cursor: "9", HasMore: true,
	}); err != nil {
		t.Fatal(err)
	}
	author, found, err := store.GetAuthor(AuthorKey("douyin", "sec"))
	if err != nil || !found || author.Cursor != "9" {
		t.Fatalf("author=%+v found=%v err=%v", author, found, err)
	}
	works, err := store.ListWorks(10)
	if err != nil || len(works) != 1 {
		t.Fatalf("works=%v err=%v", works, err)
	}
	if found, err := store.DeleteWorkFound("xiaohongshu:note"); err != nil || !found {
		t.Fatalf("delete work found=%v err=%v", found, err)
	}
	if found, err := store.DeleteAuthorFound(AuthorKey("douyin", "sec")); err != nil || !found {
		t.Fatalf("delete author found=%v err=%v", found, err)
	}
}
