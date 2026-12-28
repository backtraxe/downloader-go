package telegram

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/backtraxe/downloader-go/internal/config"
	"github.com/backtraxe/downloader-go/internal/history"
	"github.com/backtraxe/downloader-go/internal/result"
)

func TestResendFromHistoryUploadsWithoutDownload(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "download", "xiaohongshu", "作者", "标题_note1", "001.jpg")
	if err := mkdirAllAndWriteJPEG(t, file); err != nil {
		t.Fatal(err)
	}
	store := history.Open(dir)
	fileRecord, err := store.NewFileRecord("image:001", file)
	if err != nil {
		t.Fatal(err)
	}
	workKey := history.WorkKey("xiaohongshu", "", "6b2471020000000006024753")
	if err := store.Update(workKey, func(rec *history.WorkRecord) {
		rec.Site = "xiaohongshu"
		rec.WorkID = "6b2471020000000006024753"
		rec.Author = "作者"
		rec.AuthorHandle = "277410541"
		rec.Title = "标题#保留"
		rec.CaptionText = "真开心啊！$圣诞节"
		rec.Files["image:001"] = fileRecord
		rec.Complete = true
	}); err != nil {
		t.Fatal(err)
	}

	recorder := &fakeTelegram{}
	dispatchCalls := 0
	bot := newFakeBot(t, recorder, config.Telegram{AllowedUsers: []int64{1}}, func(context.Context, string, bool) result.Result {
		dispatchCalls++
		return result.Result{Status: result.Skipped}
	})
	bot.DataDir = dir
	link := "https://www.xiaohongshu.com/explore/6b2471020000000006024753?xsec_token=tok"
	if err := bot.HandleMessage(context.Background(), message("10", "private", 1, "/resend "+link)); err != nil {
		t.Fatal(err)
	}
	if dispatchCalls != 0 {
		t.Fatalf("resend must not download, dispatch calls=%d", dispatchCalls)
	}
	if len(recorder.singles) != 1 || recorder.singles[0] != "#作者 #id_277410541 #xiaohongshu\n真开心啊！$圣诞节" {
		t.Fatalf("singles=%v replies=%v", recorder.singles, recorder.replies())
	}
	if names := recorder.uploadedNames(); len(names) != 1 || names[0] != "001.jpg" {
		t.Fatalf("uploads=%v", names)
	}
}

func TestResendLocalPath(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "pic.jpg")
	if err := mkdirAllAndWriteJPEG(t, file); err != nil {
		t.Fatal(err)
	}
	recorder := &fakeTelegram{}
	bot := newFakeBot(t, recorder, config.Telegram{AllowedUsers: []int64{1}}, func(context.Context, string, bool) result.Result {
		t.Fatal("dispatch must not be called")
		return result.Result{}
	})
	if err := bot.HandleMessage(context.Background(), message("10", "private", 1, "/resend "+file)); err != nil {
		t.Fatal(err)
	}
	if len(recorder.singles) != 1 || recorder.singles[0] != "pic" {
		t.Fatalf("singles=%v replies=%v", recorder.singles, recorder.replies())
	}
}

func TestResendMissingHistory(t *testing.T) {
	recorder := &fakeTelegram{}
	bot := newFakeBot(t, recorder, config.Telegram{AllowedUsers: []int64{1}}, func(context.Context, string, bool) result.Result {
		t.Fatal("dispatch must not be called")
		return result.Result{}
	})
	bot.DataDir = t.TempDir()
	link := "https://www.xiaohongshu.com/explore/6b2471020000000006024753?xsec_token=tok"
	if err := bot.HandleMessage(context.Background(), message("10", "private", 1, "/resend "+link)); err != nil {
		t.Fatal(err)
	}
	replies := recorder.replies()
	if len(replies) != 1 || !strings.Contains(replies[0], "没有找到该链接的本地下载记录") {
		t.Fatalf("replies=%v", replies)
	}
}

func TestWorkIDFromURL(t *testing.T) {
	cases := []struct {
		url, site, id string
	}{
		{"https://www.xiaohongshu.com/explore/6b2471020000000006024753?xsec_token=t", "xiaohongshu", "6b2471020000000006024753"},
		{"https://www.xiaohongshu.com/discovery/item/6b2471020000000006024753", "xiaohongshu", "6b2471020000000006024753"},
		{"https://www.douyin.com/note/7666381907030529443", "douyin", "7666381907030529443"},
		{"https://www.douyin.com/video/7666381907030529443", "douyin", "7666381907030529443"},
		{"https://www.bilibili.com/video/BV1xx411c7mD?p=1", "bilibili", "BV1xx411c7mD"},
		{"https://www.bilibili.com/video/?bvid=BV1xx411c7mD", "bilibili", "BV1xx411c7mD"},
		{"https://youtu.be/dQw4w9WgXcQ", "youtube", "dQw4w9WgXcQ"},
		{"https://www.youtube.com/watch?v=dQw4w9WgXcQ", "youtube", "dQw4w9WgXcQ"},
		{"https://www.youtube.com/shorts/dQw4w9WgXcQ", "youtube", "dQw4w9WgXcQ"},
		{"https://www.youtube.com/post/Ugkxjj8B62jrFenL-KjJfgtIGxbNHhzZVuXN?is=x", "youtube", "Ugkxjj8B62jrFenL-KjJfgtIGxbNHhzZVuXN"},
	}
	for _, tc := range cases {
		site, id := workIDFromURL(tc.url)
		if site != tc.site || id != tc.id {
			t.Errorf("workIDFromURL(%q)=(%q,%q) want (%q,%q)", tc.url, site, id, tc.site, tc.id)
		}
	}
}

func mkdirAllAndWriteJPEG(t *testing.T, path string) error {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	writeTestJPEG(t, path, 10, 10)
	return nil
}

func TestResendBilibiliConvertsCaptionHashes(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "download", "bilibili", "UP主", "标题#保留_BV1xx411c7mD", "001.jpg")
	if err := mkdirAllAndWriteJPEG(t, file); err != nil {
		t.Fatal(err)
	}
	store := history.Open(dir)
	fileRecord, err := store.NewFileRecord("image:001", file)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Update(history.WorkKey("bilibili", "", "BV1xx411c7mD"), func(rec *history.WorkRecord) {
		rec.Site = "bilibili"
		rec.WorkID = "BV1xx411c7mD"
		rec.Author = "UP主"
		rec.AuthorHandle = "123456"
		rec.Title = "标题#保留"
		rec.CaptionText = "标题#保留"
		rec.Files["image:001"] = fileRecord
		rec.Complete = true
	}); err != nil {
		t.Fatal(err)
	}
	recorder := &fakeTelegram{}
	bot := newFakeBot(t, recorder, config.Telegram{AllowedUsers: []int64{1}}, func(context.Context, string, bool) result.Result {
		t.Fatal("resend must not dispatch")
		return result.Result{}
	})
	bot.DataDir = dir
	if err := bot.HandleMessage(context.Background(), message("10", "private", 1, "/resend https://www.bilibili.com/video/BV1xx411c7mD")); err != nil {
		t.Fatal(err)
	}
	if len(recorder.singles) != 1 || recorder.singles[0] != "#UP主 #id_123456 #bilibili\n标题$保留" {
		t.Fatalf("singles=%v replies=%v", recorder.singles, recorder.replies())
	}
}

func TestResendConvertsCaptionHashesForAnySite(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "download", "youtube", "频道", "标题#保留_videoid123.mp4")
	if err := mkdirAllAndWriteJPEG(t, file); err != nil {
		t.Fatal(err)
	}
	store := history.Open(dir)
	fileRecord, err := store.NewFileRecord("video:001", file)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Update(history.WorkKey("youtube", "", "videoid123"), func(rec *history.WorkRecord) {
		rec.Site = "youtube"
		rec.WorkID = "videoid123"
		rec.Author = "频道"
		rec.AuthorHandle = "UC1"
		rec.Title = "标题#保留"
		rec.CaptionText = "标题#保留"
		rec.Files["video:001"] = fileRecord
		rec.Complete = true
	}); err != nil {
		t.Fatal(err)
	}
	recorder := &fakeTelegram{}
	bot := newFakeBot(t, recorder, config.Telegram{AllowedUsers: []int64{1}}, func(context.Context, string, bool) result.Result {
		t.Fatal("resend must not dispatch")
		return result.Result{}
	})
	bot.DataDir = dir
	if err := bot.HandleMessage(context.Background(), message("10", "private", 1, "/resend https://www.youtube.com/watch?v=videoid123")); err != nil {
		t.Fatal(err)
	}
	if len(recorder.singles) != 1 || recorder.singles[0] != "#频道 #UC1 #youtube\n标题$保留" {
		t.Fatalf("singles=%v replies=%v", recorder.singles, recorder.replies())
	}
}
