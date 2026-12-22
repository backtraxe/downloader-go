package ytdlp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/backtraxe/downloader-go/internal/history"
	"github.com/backtraxe/downloader-go/internal/result"
)

func TestBilibiliUserProfileURL(t *testing.T) {
	cases := map[string]string{
		"https://space.bilibili.com/3985676":                    "3985676",
		"https://space.bilibili.com/3985676/video":              "3985676",
		"https://space.bilibili.com/3985676/upload/video?tid=1": "3985676",
		"https://m.bilibili.com/space/3985676":                  "3985676",
		"https://www.bilibili.com/video/BV1xx411c7mD":           "",
		"https://youtu.be/abc":                                  "",
	}
	for raw, want := range cases {
		if got := BilibiliUserID(raw); got != want {
			t.Errorf("BilibiliUserID(%q)=%q want %q", raw, got, want)
		}
	}
}

func TestDownloadUserBilibiliPaginatesAndResumes(t *testing.T) {
	dir := t.TempDir()
	all := []string{"BV1xx411c7mD", "BV1yy411c7mD", "BV1zz411c7mD"}
	downloads := map[string]int{}
	var listCalls []string

	run := func(_ context.Context, args ...string) ([]byte, []byte, error) {
		if contains(args, "--flat-playlist") {
			spec := args[indexOf(args, "-I")+1]
			listCalls = append(listCalls, spec)
			parts := strings.Split(spec, ":")
			start, _ := strconv.Atoi(parts[0])
			end, _ := strconv.Atoi(parts[1])
			entries := make([]map[string]any, 0, 2)
			for index := start; index <= end && index <= len(all); index++ {
				entries = append(entries, map[string]any{"id": all[index-1]})
			}
			return []byte(mustJSON(map[string]any{"entries": entries})), nil, nil
		}
		last := args[len(args)-1]
		workID := last
		if index := strings.LastIndex(last, "/video/"); index >= 0 {
			workID = last[index+len("/video/"):]
			if q := strings.IndexByte(workID, '?'); q >= 0 {
				workID = workID[:q]
			}
		}
		if contains(args, "-J") {
			return []byte(fmt.Sprintf(`{"id":%q,"title":"视频%s","uploader":"UP主","uploader_id":"123456","ext":"mp4"}`, workID, workID)), nil, nil
		}
		downloads[workID]++
		path := filepath.Join(dir, "download", "bilibili", "UP主", "视频_"+workID+".mp4")
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, nil, err
		}
		if err := os.WriteFile(path, []byte("video"), 0o600); err != nil {
			return nil, nil, err
		}
		return []byte(path + "\n"), nil, nil
	}
	d := &Downloader{
		DataDir:       dir,
		Bin:           "yt-dlp",
		Run:           run,
		History:       history.Open(dir),
		UserLimit:     1,
		UserPageSize:  2,
		UserPageDelay: time.Nanosecond,
		UserWorkDelay: time.Nanosecond,
	}
	url := "https://space.bilibili.com/123456"
	ctx := context.Background()

	first := d.DownloadUser(ctx, url, false)
	if first.Status != result.Downloaded || len(first.Posts) != 1 || first.Posts[0].WorkID != all[0] {
		t.Fatalf("first=%+v", first)
	}
	if downloads[all[0]] != 1 {
		t.Fatalf("first downloads=%v", downloads)
	}
	rec, found, err := d.History.GetAuthor(history.AuthorKey("bilibili", "123456"))
	if err != nil || !found || !rec.HasMore || rec.Cursor != "0" {
		t.Fatalf("author cursor=%+v found=%v err=%v", rec, found, err)
	}

	second := d.DownloadUser(ctx, url, false)
	if second.Status != result.Downloaded || len(second.Posts) != 2 {
		t.Fatalf("second=%+v", second)
	}
	if second.Posts[0].WorkID != all[0] || second.Posts[0].Status != result.Skipped ||
		second.Posts[1].WorkID != all[1] || second.Posts[1].Status != result.Downloaded {
		t.Fatalf("second posts=%+v", second.Posts)
	}
	rec, found, err = d.History.GetAuthor(history.AuthorKey("bilibili", "123456"))
	if err != nil || !found || !rec.HasMore || rec.Cursor != "2" {
		t.Fatalf("second cursor=%+v found=%v err=%v", rec, found, err)
	}

	third := d.DownloadUser(ctx, url, false)
	if third.Status != result.Downloaded || len(third.Posts) != 1 || third.Posts[0].WorkID != all[2] {
		t.Fatalf("third=%+v", third)
	}
	rec, found, err = d.History.GetAuthor(history.AuthorKey("bilibili", "123456"))
	if err != nil || !found || rec.HasMore || rec.Cursor != "" {
		t.Fatalf("final cursor=%+v found=%v err=%v", rec, found, err)
	}

	before := map[string]int{}
	for k, v := range downloads {
		before[k] = v
	}
	fourth := d.DownloadUser(ctx, url, false)
	if fourth.Status != result.Skipped || len(fourth.Posts) != 3 {
		t.Fatalf("fourth=%+v", fourth)
	}
	for _, post := range fourth.Posts {
		if post.Status != result.Skipped || len(post.Files) != 0 {
			t.Fatalf("history skip post=%+v", post)
		}
	}
	for k, v := range downloads {
		if v != before[k] {
			t.Fatalf("history hit downloaded %s again: %d -> %d", k, before[k], v)
		}
	}
	if len(listCalls) < 4 {
		t.Fatalf("list calls=%v", listCalls)
	}
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}
