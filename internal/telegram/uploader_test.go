package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/backtraxe/downloader-go/internal/result"
	"github.com/backtraxe/downloader-go/internal/tgapi"
)

type albumItem struct {
	Type    string `json:"type"`
	Caption string `json:"caption"`
}

type uploadRecorder struct {
	mu        sync.Mutex
	albums    [][]albumItem
	documents []string // captions, in order
	singles   []string // sendPhoto/sendVideo captions, in order
	paths     []string // request paths, in order
}

func (r *uploadRecorder) handler(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case strings.HasSuffix(req.URL.Path, "/sendMediaGroup"):
		if err := req.ParseMultipartForm(32 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var items []albumItem
		if err := json.Unmarshal([]byte(req.FormValue("media")), &items); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.mu.Lock()
		r.albums = append(r.albums, items)
		r.paths = append(r.paths, req.URL.Path)
		r.mu.Unlock()
		result := make([]map[string]any, len(items))
		for i := range result {
			result[i] = map[string]any{"message_id": i + 1}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": result})
	case strings.HasSuffix(req.URL.Path, "/sendDocument"):
		if err := req.ParseMultipartForm(32 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.mu.Lock()
		r.documents = append(r.documents, req.FormValue("caption"))
		r.paths = append(r.paths, req.URL.Path)
		r.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"message_id": 99}})
	case strings.HasSuffix(req.URL.Path, "/sendPhoto"), strings.HasSuffix(req.URL.Path, "/sendVideo"):
		if err := req.ParseMultipartForm(32 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.mu.Lock()
		r.singles = append(r.singles, req.FormValue("caption"))
		r.paths = append(r.paths, req.URL.Path)
		r.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"message_id": 99}})
	default:
		http.Error(w, "unexpected method "+req.URL.Path, http.StatusNotFound)
	}
}

func TestSendGroupsAlbumsAndSkipsOversizedVideo(t *testing.T) {
	dir := t.TempDir()
	var files []string
	for i := 0; i < 12; i++ {
		p := filepath.Join(dir, fmt.Sprintf("p%02d.jpg", i))
		writeTestJPEG(t, p, 10, 10)
		files = append(files, p)
	}
	big := filepath.Join(dir, "big.mp4")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxUploadBytes + 1); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	files = append(files, big)
	for _, name := range []string{"a.pdf", "b.pdf"} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("pdf"), 0o600); err != nil {
			t.Fatal(err)
		}
		files = append(files, p)
	}

	rec := &uploadRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()

	u := &Uploader{
		API:     &tgapi.Client{Token: "test", BaseURL: srv.URL, HTTP: srv.Client()},
		WorkDir: t.TempDir(),
		Run: func(context.Context, string, ...string) ([]byte, []byte, error) {
			return nil, nil, errors.New("no ffmpeg in test")
		},
	}
	post := result.Post{Site: "douyin", Author: "甲", Title: "标题", Files: files}
	sent, skipped, err := u.Send(context.Background(), "123", post)
	if err != nil {
		t.Fatal(err)
	}
	if sent != 14 {
		t.Fatalf("sent=%d want 14", sent)
	}
	if len(skipped) != 1 || skipped[0] != big {
		t.Fatalf("skipped=%v want [%s]", skipped, big)
	}

	if len(rec.albums) != 2 {
		t.Fatalf("albums=%d want 2 (%v)", len(rec.albums), rec.albums)
	}
	if len(rec.albums[0]) != 10 || len(rec.albums[1]) != 2 {
		t.Fatalf("sizes=%d,%d", len(rec.albums[0]), len(rec.albums[1]))
	}
	wantCaption := "#甲 #douyin\n标题"
	for gi, album := range rec.albums {
		if album[0].Caption != wantCaption {
			t.Fatalf("album %d first caption=%q", gi, album[0].Caption)
		}
		if album[0].Type != "photo" {
			t.Fatalf("album %d type=%q", gi, album[0].Type)
		}
		for i := 1; i < len(album); i++ {
			if album[i].Caption != "" {
				t.Fatalf("album %d item %d caption=%q", gi, i, album[i].Caption)
			}
		}
	}
	if len(rec.documents) != 2 {
		t.Fatalf("documents=%v", rec.documents)
	}
	for _, caption := range rec.documents {
		if caption != wantCaption {
			t.Fatalf("document caption=%q", caption)
		}
	}
}

func TestSendWithOptionsCaptionPosition(t *testing.T) {
	const wantCaption = "#甲 #douyin\n标题"
	tests := []struct {
		name         string
		fileCount    int
		captionIndex int
		wantSizes    []int
		wantCaptions []int
	}{
		{name: "second", fileCount: 2, captionIndex: 2, wantSizes: []int{2}, wantCaptions: []int{1}},
		{name: "zero clamps to first", fileCount: 2, captionIndex: 0, wantSizes: []int{2}, wantCaptions: []int{0}},
		{name: "negative clamps to first", fileCount: 2, captionIndex: -3, wantSizes: []int{2}, wantCaptions: []int{0}},
		{name: "too large clamps to last", fileCount: 2, captionIndex: 99, wantSizes: []int{2}, wantCaptions: []int{1}},
		{name: "index reused across groups", fileCount: 12, captionIndex: 5, wantSizes: []int{10, 2}, wantCaptions: []int{4, 1}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			files := make([]string, 0, tt.fileCount)
			for i := 0; i < tt.fileCount; i++ {
				path := filepath.Join(dir, fmt.Sprintf("p%02d.jpg", i))
				writeTestJPEG(t, path, 10, 10)
				files = append(files, path)
			}

			rec := &uploadRecorder{}
			srv := httptest.NewServer(http.HandlerFunc(rec.handler))
			defer srv.Close()
			u := &Uploader{API: &tgapi.Client{Token: "test", BaseURL: srv.URL, HTTP: srv.Client()}}
			sent, skipped, err := u.SendWithOptions(context.Background(), "123", result.Post{
				Site: "douyin", Author: "甲", Title: "标题", Files: files,
			}, SendOptions{CaptionIndex: tt.captionIndex})
			if err != nil || sent != tt.fileCount || len(skipped) != 0 {
				t.Fatalf("sent=%d skipped=%v err=%v", sent, skipped, err)
			}
			if len(rec.albums) != len(tt.wantSizes) {
				t.Fatalf("albums=%d want %d", len(rec.albums), len(tt.wantSizes))
			}
			for groupIndex, album := range rec.albums {
				if len(album) != tt.wantSizes[groupIndex] {
					t.Fatalf("album %d size=%d want %d", groupIndex, len(album), tt.wantSizes[groupIndex])
				}
				for itemIndex, item := range album {
					want := ""
					if itemIndex == tt.wantCaptions[groupIndex] {
						want = wantCaption
					}
					if item.Caption != want {
						t.Errorf("album %d item %d caption=%q want %q", groupIndex, itemIndex, item.Caption, want)
					}
				}
			}
		})
	}
}

func TestSendSinglePhotoUsesSendPhoto(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "one.jpg")
	writeTestJPEG(t, src, 10, 10)

	rec := &uploadRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()

	u := &Uploader{
		API:     &tgapi.Client{Token: "test", BaseURL: srv.URL, HTTP: srv.Client()},
		WorkDir: t.TempDir(),
	}
	sent, skipped, err := u.Send(context.Background(), "123", result.Post{
		Site: "douyin", Author: "甲", Title: "标题", Files: []string{src},
	})
	if err != nil || sent != 1 || len(skipped) != 0 {
		t.Fatalf("sent=%d skipped=%v err=%v", sent, skipped, err)
	}
	if len(rec.paths) != 1 || rec.paths[0] != "/bottest/sendPhoto" {
		t.Fatalf("paths=%v want [/bottest/sendPhoto]", rec.paths)
	}
	if len(rec.singles) != 1 || rec.singles[0] != "#甲 #douyin\n标题" {
		t.Fatalf("singles=%v", rec.singles)
	}
}

func TestSendWithOptionsUsesCaptionTextAndAuthorHandle(t *testing.T) {
	src := filepath.Join(t.TempDir(), "one.jpg")
	writeTestJPEG(t, src, 10, 10)

	rec := &uploadRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()

	u := &Uploader{API: &tgapi.Client{Token: "test", BaseURL: srv.URL, HTTP: srv.Client()}}
	sent, skipped, err := u.Send(context.Background(), "123", result.Post{
		Site: "douyin", Author: "作者", AuthorHandle: "photo_x",
		Title: "真开心啊！#圣诞节", CaptionText: "真开心啊！$圣诞节",
		Files: []string{src},
	})
	if err != nil || sent != 1 || len(skipped) != 0 {
		t.Fatalf("sent=%d skipped=%v err=%v", sent, skipped, err)
	}
	want := "#作者 #photo_x #douyin\n真开心啊！$圣诞节"
	if len(rec.singles) != 1 || rec.singles[0] != want {
		t.Fatalf("singles=%v want %q", rec.singles, want)
	}
}

// TestSendAlbumFallsBackToSinglesAndDocument 验证相册因 IMAGE_PROCESS_FAILED
// 整组失败时逐项重发，并把仍然失败的照片降级为 document。
func TestSendAlbumFallsBackToSinglesAndDocument(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.jpg")
	b := filepath.Join(dir, "b.jpg")
	writeTestJPEG(t, a, 10, 10)
	writeTestJPEG(t, b, 10, 10)

	var mu sync.Mutex
	var paths []string
	photoCalls := 0
	fail := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":          false,
			"error_code":  400,
			"description": `Bad Request: failed to send message #2 with the error message "IMAGE_PROCESS_FAILED"`,
		})
	}
	ok := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"message_id": 7}})
	}
	handler := func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		paths = append(paths, req.URL.Path)
		mu.Unlock()
		switch {
		case strings.HasSuffix(req.URL.Path, "/sendMediaGroup"):
			fail(w)
		case strings.HasSuffix(req.URL.Path, "/sendPhoto"):
			mu.Lock()
			photoCalls++
			n := photoCalls
			mu.Unlock()
			if n == 2 {
				fail(w)
				return
			}
			ok(w)
		case strings.HasSuffix(req.URL.Path, "/sendDocument"):
			ok(w)
		default:
			http.Error(w, "unexpected", http.StatusNotFound)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(handler))
	defer srv.Close()

	u := &Uploader{API: &tgapi.Client{Token: "test", BaseURL: srv.URL, HTTP: srv.Client()}}
	sent, skipped, err := u.Send(context.Background(), "123", result.Post{
		Site: "xiaohongshu", Author: "甲", Title: "标题", Files: []string{a, b},
	})
	if err != nil || sent != 2 || len(skipped) != 0 {
		t.Fatalf("sent=%d skipped=%v err=%v", sent, skipped, err)
	}
	want := []string{
		"/bottest/sendMediaGroup",
		"/bottest/sendPhoto",
		"/bottest/sendPhoto",
		"/bottest/sendDocument",
	}
	if strings.Join(paths, ",") != strings.Join(want, ",") {
		t.Fatalf("paths=%v want %v", paths, want)
	}
}

func TestSendWithOptionsAlbumFallsBackToSinglesAndDocument(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.jpg")
	b := filepath.Join(dir, "b.jpg")
	writeTestJPEG(t, a, 10, 10)
	writeTestJPEG(t, b, 10, 10)

	rec := &uploadRecorder{}
	photoCalls := 0
	fail := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok":          false,
			"error_code":  400,
			"description": `Bad Request: failed to send message #2 with the error message "IMAGE_PROCESS_FAILED"`,
		})
	}
	handler := func(w http.ResponseWriter, req *http.Request) {
		switch {
		case strings.HasSuffix(req.URL.Path, "/sendMediaGroup"):
			fail(w)
		case strings.HasSuffix(req.URL.Path, "/sendPhoto"):
			photoCalls++
			if photoCalls == 2 {
				fail(w)
				return
			}
			rec.handler(w, req)
		case strings.HasSuffix(req.URL.Path, "/sendDocument"):
			rec.handler(w, req)
		default:
			http.Error(w, "unexpected", http.StatusNotFound)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(handler))
	defer srv.Close()

	u := &Uploader{API: &tgapi.Client{Token: "test", BaseURL: srv.URL, HTTP: srv.Client()}}
	sent, skipped, err := u.SendWithOptions(context.Background(), "123", result.Post{
		Site: "xiaohongshu", Author: "甲", Title: "标题", Files: []string{a, b},
	}, SendOptions{CaptionIndex: 2})
	if err != nil || sent != 2 || len(skipped) != 0 {
		t.Fatalf("sent=%d skipped=%v err=%v", sent, skipped, err)
	}
	if photoCalls != 2 {
		t.Fatalf("photo calls=%d want 2", photoCalls)
	}
	wantCaption := "#甲 #xiaohongshu\n标题"
	if len(rec.singles) != 1 || rec.singles[0] != "" {
		t.Errorf("single captions=%v want one empty caption", rec.singles)
	}
	if len(rec.documents) != 1 || rec.documents[0] != wantCaption {
		t.Errorf("document captions=%v want [%q]", rec.documents, wantCaption)
	}
}

func TestSendKeepsGeneratedPhotosWhenRequested(t *testing.T) {
	for _, keep := range []bool{false, true} {
		t.Run(fmt.Sprintf("keep=%v", keep), func(t *testing.T) {
			dir := t.TempDir()
			src := filepath.Join(dir, "a.heic")
			if err := os.WriteFile(src, heicMagic(), 0o600); err != nil {
				t.Fatal(err)
			}
			var calls [][]string
			rec := &uploadRecorder{}
			srv := httptest.NewServer(http.HandlerFunc(rec.handler))
			t.Cleanup(srv.Close)
			u := &Uploader{
				API:           &tgapi.Client{Token: "test", BaseURL: srv.URL, HTTP: srv.Client()},
				WorkDir:       filepath.Join(dir, "work"),
				KeepGenerated: keep,
				Run: func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
					calls = append(calls, append([]string(nil), args...))
					out := args[len(args)-1]
					writeTestJPEG(t, out, 100, 100)
					return nil, nil, nil
				},
			}
			if _, _, err := u.Send(context.Background(), "1", result.Post{Files: []string{src}}); err != nil {
				t.Fatal(err)
			}
			if len(calls) != 1 {
				t.Fatalf("calls=%v", calls)
			}
			prepared := calls[0][len(calls[0])-1]
			if _, err := os.Stat(prepared); (err == nil) != keep {
				t.Fatalf("keep=%v retained file stat error=%v", keep, err)
			}
		})
	}
}

func TestSendSkipsOversizedDocument(t *testing.T) {
	dir := t.TempDir()
	big := filepath.Join(dir, "big.bin")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxUploadBytes + 1); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	rec := &uploadRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()

	u := &Uploader{API: &tgapi.Client{Token: "test", BaseURL: srv.URL, HTTP: srv.Client()}}
	sent, skipped, err := u.Send(context.Background(), "123", result.Post{Files: []string{big}})
	if err != nil {
		t.Fatal(err)
	}
	if sent != 0 {
		t.Fatalf("sent=%d", sent)
	}
	if len(skipped) != 1 || skipped[0] != big {
		t.Fatalf("skipped=%v want [%s]", skipped, big)
	}
	if len(rec.paths) != 0 {
		t.Fatalf("unexpected API requests: %v", rec.paths)
	}
}
func TestSendWithOptionsReportsPartialSentOnFallbackError(t *testing.T) {
	dir := t.TempDir()
	files := []string{
		filepath.Join(dir, "a.jpg"),
		filepath.Join(dir, "b.jpg"),
		filepath.Join(dir, "c.jpg"),
	}
	for _, path := range files {
		writeTestJPEG(t, path, 10, 10)
	}

	photoCalls := 0
	handler := func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(req.URL.Path, "/sendMediaGroup"):
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": false, "error_code": 400,
				"description": `Bad Request: IMAGE_PROCESS_FAILED`,
			})
		case strings.HasSuffix(req.URL.Path, "/sendPhoto"):
			photoCalls++
			if photoCalls == 2 {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "description": "boom"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"message_id": 1}})
		default:
			http.Error(w, "unexpected", http.StatusNotFound)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(handler))
	defer srv.Close()

	u := &Uploader{API: &tgapi.Client{Token: "test", BaseURL: srv.URL, HTTP: srv.Client()}}
	sent, skipped, err := u.SendWithOptions(context.Background(), "123", result.Post{Files: files}, SendOptions{})
	if err == nil {
		t.Fatal("want upload error")
	}
	if sent != 1 || len(skipped) != 0 {
		t.Fatalf("sent=%d skipped=%v err=%v, want sent=1 skipped=0", sent, skipped, err)
	}
}
func TestSendSplitsLargeVideo(t *testing.T) {
	dir := t.TempDir()
	big := filepath.Join(dir, "big.mp4")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(60 << 20); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	rec := &uploadRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(rec.handler))
	defer srv.Close()

	var calls [][]string
	u := &Uploader{
		API:     &tgapi.Client{Token: "test", BaseURL: srv.URL, HTTP: srv.Client()},
		WorkDir: t.TempDir(),
		Run:     splitRunner(t, &calls, []int64{1 << 20, 1 << 20}),
	}
	sent, skipped, err := u.Send(context.Background(), "123", result.Post{
		Site: "douyin", Author: "甲", Title: "大视频", Files: []string{big},
	})
	if err != nil {
		t.Fatal(err)
	}
	if sent != 2 || len(skipped) != 0 {
		t.Fatalf("sent=%d skipped=%v", sent, skipped)
	}
	if len(rec.albums) != 0 {
		t.Fatalf("split segments must be sent individually, albums=%v", rec.albums)
	}
	if len(rec.singles) != 2 {
		t.Fatalf("singles=%v want 2", rec.singles)
	}
	for i, caption := range rec.singles {
		want := fmt.Sprintf("分段 %d/2", i+1)
		if !strings.Contains(caption, want) || !strings.Contains(caption, "大视频") {
			t.Fatalf("segment %d caption=%q want %q", i, caption, want)
		}
	}
}

func TestSendSplitVideoSegmentsRespectUploadLimit(t *testing.T) {
	dir := t.TempDir()
	big := filepath.Join(dir, "big.mp4")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(60 << 20); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	const limit = 50 << 20
	requests := 0
	var captions []string
	var captionsMu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		if req.ContentLength > limit {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": false, "error_code": 413, "description": "Request Entity Too Large",
			})
			return
		}
		_ = req.ParseMultipartForm(1 << 20)
		captionsMu.Lock()
		captions = append(captions, req.FormValue("caption"))
		captionsMu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok": true, "result": map[string]any{"message_id": 1},
		})
	}))
	defer srv.Close()

	var calls [][]string
	base := splitRunner(t, &calls, []int64{45 << 20, 15 << 20})
	run := func(ctx context.Context, name string, args ...string) ([]byte, []byte, error) {
		if name == "ffprobe" {
			target := args[len(args)-1]
			switch {
			case strings.HasSuffix(target, "_000.mp4"):
				return []byte("60\n"), nil, nil
			case strings.HasSuffix(target, "_001.mp4"):
				return []byte("30\n"), nil, nil
			default:
				return []byte("90\n"), nil, nil
			}
		}
		return base(ctx, name, args...)
	}
	u := &Uploader{
		API:     &tgapi.Client{Token: "test", BaseURL: srv.URL, HTTP: srv.Client()},
		WorkDir: t.TempDir(),
		Run:     run,
	}
	sent, skipped, err := u.Send(context.Background(), "123", result.Post{
		Site: "douyin", Author: "甲", Title: "大视频", Files: []string{big},
	})
	if err != nil {
		t.Fatalf("Send() error = %v", err)
	}
	if sent != 2 || len(skipped) != 0 {
		t.Fatalf("sent=%d skipped=%v", sent, skipped)
	}
	if requests != 2 {
		t.Fatalf("requests=%d want 2", requests)
	}
	captionsMu.Lock()
	defer captionsMu.Unlock()
	if len(captions) != 2 {
		t.Fatalf("captions=%v", captions)
	}
	want := []string{
		"分段 1/2 00:00:00-00:01:00",
		"分段 2/2 00:01:00-00:01:30",
	}
	for i, caption := range captions {
		if !strings.Contains(caption, want[i]) || !strings.Contains(caption, "大视频") {
			t.Fatalf("segment %d caption=%q want %q", i, caption, want[i])
		}
	}
}

func TestFormatTimestamp(t *testing.T) {
	cases := map[time.Duration]string{
		0:                  "00:00:00",
		59 * time.Second:   "00:00:59",
		60 * time.Second:   "00:01:00",
		3599 * time.Second: "00:59:59",
		3600 * time.Second: "01:00:00",
		3661 * time.Second: "01:01:01",
		-time.Second:       "00:00:00",
	}
	for duration, want := range cases {
		if got := formatTimestamp(duration); got != want {
			t.Fatalf("formatTimestamp(%v)=%q want %q", duration, got, want)
		}
	}
}
