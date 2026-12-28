package ytdlp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/backtraxe/downloader-go/internal/history"
)

func TestDownloadProbesThenDownloads(t *testing.T) {
	dir := t.TempDir()
	var calls [][]string
	run := func(ctx context.Context, args ...string) ([]byte, []byte, error) {
		calls = append(calls, args)
		if contains(args, "-J") {
			return []byte(`{"title":"标题","uploader":"作者","ext":"mp4"}`), nil, nil
		}
		p := filepath.Join(dir, "download", "youtube", "作者", "标题.mp4")
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte("V"), 0o600)
		return []byte(p + "\n"), nil, nil
	}
	d := &Downloader{DataDir: dir, Bin: "yt-dlp", Run: run}
	res := d.Download(context.Background(), "https://youtu.be/x", false)
	if res.Status != "downloaded" || len(res.Posts) != 1 || res.Posts[0].Author != "作者" {
		t.Fatalf("%+v", res)
	}
	if len(calls) != 2 {
		t.Fatalf("calls=%v", calls)
	}
	if !contains(calls[1], "--print") {
		t.Fatalf("missing print: %v", calls[1])
	}
	if !contains(calls[1], "--concurrent-fragments") || contains(calls[1], "--concurrent-fragment-downloads") {
		t.Fatalf("invalid fragment concurrency option: %v", calls[1])
	}
}

func TestMissingBinaryFailsWithHint(t *testing.T) {
	d := &Downloader{DataDir: t.TempDir(), Bin: "yt-dlp", Run: func(context.Context, ...string) ([]byte, []byte, error) {
		return nil, nil, errors.New("exec: \"yt-dlp\": executable file not found in $PATH")
	}}
	res := d.Download(context.Background(), "https://youtu.be/x", false)
	if res.Status != "failed" || !strings.Contains(res.Message, "yt-dlp") {
		t.Fatalf("%+v", res)
	}
}

func contains(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

// newTestDownloader 返回一个按 url 决定探测 JSON、下载 stdout 的 Downloader，
// 并把每次调用参数记录到 calls。
func newTestDownloader(t *testing.T, dir, probeJSON, downloadOut string) (*Downloader, *[][]string) {
	t.Helper()
	calls := &[][]string{}
	run := func(ctx context.Context, args ...string) ([]byte, []byte, error) {
		*calls = append(*calls, args)
		if contains(args, "-J") {
			return []byte(probeJSON), nil, nil
		}
		return []byte(downloadOut), nil, nil
	}
	return &Downloader{DataDir: dir, Bin: "yt-dlp", Run: run}, calls
}

func TestNewSetsDefaults(t *testing.T) {
	d := New("/data")
	if d.Bin != "yt-dlp" || d.DataDir != "/data" || d.Run == nil {
		t.Fatalf("%+v", d)
	}
}

func TestCookiePassedOnlyWhenFileNonEmpty(t *testing.T) {
	dir := t.TempDir()
	cookiePath := filepath.Join(dir, "cookies", "douyin.txt")
	if err := os.MkdirAll(filepath.Dir(cookiePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cookiePath, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	d, calls := newTestDownloader(t, dir, `{"title":"t","uploader":"u","ext":"mp4"}`, "")
	d.Download(context.Background(), "https://v.douyin.com/x", false)
	for _, args := range *calls {
		if contains(args, "--cookies") {
			t.Fatalf("empty cookie file must be ignored: %v", args)
		}
	}

	if err := os.WriteFile(cookiePath, []byte("sessionid=secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := len(*calls)
	d.Download(context.Background(), "https://v.douyin.com/x", false)
	for _, args := range (*calls)[before:] {
		if !contains(args, "--cookies") || !contains(args, cookiePath) {
			t.Fatalf("cookie path missing: %v", args)
		}
		// Cookie 内容绝不能出现在参数里。
		for _, a := range args {
			if strings.Contains(a, "secret") {
				t.Fatalf("cookie value leaked: %v", args)
			}
		}
	}
}

func TestAuthorSegmentOmittedWhenBlank(t *testing.T) {
	dir := t.TempDir()
	d, calls := newTestDownloader(t, dir, `{"title":"t","uploader":"   ","ext":"mp4"}`, "")
	res := d.Download(context.Background(), "https://youtu.be/x", false)
	if res.Status != "failed" {
		t.Fatalf("%+v", res)
	}
	args := (*calls)[1]
	outtmpl := args[indexOf(args, "-o")+1]
	want := filepath.Join(dir, "download", "youtube", "%(title).200B_%(id)s.%(ext)s")
	if outtmpl != want {
		t.Fatalf("outtmpl=%q want %q", outtmpl, want)
	}
}

func TestAuthorIsSanitizedAndForceAddsOverwrites(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "download", "youtube", "ab", "t.mp4")
	os.MkdirAll(filepath.Dir(out), 0o755)
	os.WriteFile(out, []byte("v"), 0o600)

	d, calls := newTestDownloader(t, dir, `{"title":"t","uploader":"a/b","ext":"mp4"}`, out+"\n")
	res := d.Download(context.Background(), "https://youtu.be/x", true)
	if res.Status != "downloaded" {
		t.Fatalf("%+v", res)
	}
	args := (*calls)[1]
	outtmpl := args[indexOf(args, "-o")+1]
	want := filepath.Join(dir, "download", "youtube", "ab", "%(title).200B_%(id)s.%(ext)s")
	if outtmpl != want {
		t.Fatalf("outtmpl=%q want %q", outtmpl, want)
	}
	if !contains(args, "--force-overwrites") {
		t.Fatalf("missing force: %v", args)
	}
}

func TestDownloadParsesExistingFilesOnly(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.mp4")
	b := filepath.Join(dir, "b.mp4")
	os.WriteFile(a, []byte("a"), 0o600)
	os.WriteFile(b, []byte("b"), 0o600)
	stdout := "[youtube] extracting\n" + a + "\nnot-a-file\n\n" + b + "\n"

	d, _ := newTestDownloader(t, dir, `{"title":"t","uploader":"u","ext":"mp4"}`, stdout)
	res := d.Download(context.Background(), "https://youtu.be/x", false)
	if res.Status != "downloaded" || len(res.Posts) != 1 {
		t.Fatalf("%+v", res)
	}
	post := res.Posts[0]
	if post.Status != "downloaded" || post.Site != "youtube" || post.Title != "t" || post.Author != "u" {
		t.Fatalf("%+v", post)
	}
	if len(post.Files) != 2 || post.Files[0] != a || post.Files[1] != b {
		t.Fatalf("files=%v", post.Files)
	}
}

func TestRelativeOutputResolvedAgainstCwd(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile("rel.mp4", []byte("v"), 0o600); err != nil {
		t.Fatal(err)
	}
	d, _ := newTestDownloader(t, dir, `{"title":"t","uploader":"u","ext":"mp4"}`, "rel.mp4\n")
	res := d.Download(context.Background(), "https://youtu.be/x", false)
	if res.Status != "downloaded" || len(res.Posts[0].Files) != 1 || res.Posts[0].Files[0] != filepath.Join(dir, "rel.mp4") {
		t.Fatalf("%+v", res)
	}
}

// TestRepeatLinkSkipsPreexistingFile 验证重复链接：yt-dlp 打印的是旧文件
// 路径时返回 Skipped 且不带 Files；--force 仍然重新下载。
func TestRepeatLinkSkipsPreexistingFile(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "download", "youtube", "u", "t.mp4")
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, []byte("v"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(out, old, old); err != nil {
		t.Fatal(err)
	}

	d, _ := newTestDownloader(t, dir, `{"title":"t","uploader":"u","ext":"mp4"}`, out+"\n")
	res := d.Download(context.Background(), "https://youtu.be/x", false)
	if res.Status != "skipped" {
		t.Fatalf("status=%s message=%s", res.Status, res.Message)
	}
	if len(res.Posts) != 1 {
		t.Fatalf("posts=%+v", res.Posts)
	}
	post := res.Posts[0]
	if post.Status != "skipped" || post.Title != "t" || post.Author != "u" {
		t.Fatalf("post=%+v", post)
	}
	if len(post.Files) != 0 {
		t.Fatalf("skipped post must not carry files: %v", post.Files)
	}

	res = d.Download(context.Background(), "https://youtu.be/x", true)
	if res.Status != "downloaded" || len(res.Posts) != 1 || len(res.Posts[0].Files) != 1 {
		t.Fatalf("force should download: %+v", res)
	}
}

func TestNoFileOutputFailsWithStderr(t *testing.T) {
	d := &Downloader{DataDir: t.TempDir(), Bin: "yt-dlp", Run: func(ctx context.Context, args ...string) ([]byte, []byte, error) {
		if contains(args, "-J") {
			return []byte(`{"title":"t","uploader":"u","ext":"mp4"}`), nil, nil
		}
		return nil, []byte("ERROR: something exploded\n"), errors.New("exit status 1")
	}}
	res := d.Download(context.Background(), "https://youtu.be/x", false)
	if res.Status != "failed" || !strings.Contains(res.Message, "something exploded") {
		t.Fatalf("%+v", res)
	}
}

func TestFreshCookiesMapsToSignatureBlock(t *testing.T) {
	d := &Downloader{DataDir: t.TempDir(), Bin: "yt-dlp", Run: func(context.Context, ...string) ([]byte, []byte, error) {
		return nil, []byte("ERROR: Fresh cookies (not necessarily logged in) are needed\n"), errors.New("exit status 1")
	}}
	res := d.Download(context.Background(), "https://v.douyin.com/x", false)
	if res.Status != "failed" || !strings.Contains(res.Message, "抖音") || !strings.Contains(res.Message, "签名") {
		t.Fatalf("%+v", res)
	}
}

func TestLoginErrorMapsToCookieHint(t *testing.T) {
	d := &Downloader{DataDir: t.TempDir(), Bin: "yt-dlp", Run: func(context.Context, ...string) ([]byte, []byte, error) {
		return nil, []byte("ERROR: Sign in to confirm your age\n"), errors.New("exit status 1")
	}}
	res := d.Download(context.Background(), "https://youtu.be/x", false)
	if res.Status != "failed" || !strings.Contains(res.Message, "Cookie") {
		t.Fatalf("%+v", res)
	}
}

func TestLongStderrTruncated(t *testing.T) {
	d := &Downloader{DataDir: t.TempDir(), Bin: "yt-dlp", Run: func(context.Context, ...string) ([]byte, []byte, error) {
		return nil, []byte(strings.Repeat("x", 5000)), errors.New("exit status 1")
	}}
	res := d.Download(context.Background(), "https://youtu.be/x", false)
	if res.Status != "failed" || len([]rune(res.Message)) > 700 {
		t.Fatalf("message too long: %d", len([]rune(res.Message)))
	}
}

func TestProbeFailureMapsError(t *testing.T) {
	d := &Downloader{DataDir: t.TempDir(), Bin: "yt-dlp", Run: func(context.Context, ...string) ([]byte, []byte, error) {
		return nil, []byte("ERROR: Unsupported URL\n"), errors.New("exit status 1")
	}}
	res := d.Download(context.Background(), "https://example.com/x", false)
	if res.Status != "failed" || !strings.Contains(res.Message, "Unsupported URL") {
		t.Fatalf("%+v", res)
	}
}

// TestInstagramImagePostUsesThumbnailFallback 验证单图帖：探测阶段放行
// “no formats”，下载阶段改走 --write-thumbnail 并取回缩略图路径。
func TestInstagramImagePostUsesThumbnailFallback(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "download", "instagram", "u", "Pic_abc.jpg")
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, []byte("jpg"), 0o600); err != nil {
		t.Fatal(err)
	}

	probe := `{"title":"Pic","uploader":"u","thumbnails":[{"url":"https://cdn/1.jpg"}]}`
	d, calls := newTestDownloader(t, dir, probe, out+"\n")
	res := d.Download(context.Background(), "https://www.instagram.com/p/abc/", false)

	if res.Status != "downloaded" || len(res.Posts) != 1 || len(res.Posts[0].Files) != 1 {
		t.Fatalf("%+v", res)
	}
	if len(*calls) != 2 {
		t.Fatalf("calls=%v", *calls)
	}
	if !contains((*calls)[0], "--ignore-no-formats-error") {
		t.Fatalf("probe must ignore no-formats: %v", (*calls)[0])
	}

	args := (*calls)[1]
	for _, want := range []string{
		"--ignore-no-formats-error", "--skip-download", "--write-thumbnail",
	} {
		if !contains(args, want) {
			t.Fatalf("image download missing %s: %v", want, args)
		}
	}
	if contains(args, "--merge-output-format") {
		t.Fatalf("image download must not use video flags: %v", args)
	}
	if got := args[indexOf(args, "--print")+1]; got != "before_dl:thumbnails.-1.filepath" {
		t.Fatalf("print=%q", got)
	}
	if outtmpl := args[indexOf(args, "-o")+1]; !strings.Contains(outtmpl, "%(id)s") {
		t.Fatalf("outtmpl must include id to avoid carousel collisions: %q", outtmpl)
	}
}

// TestInstagramCarouselUsesThumbnailFallback 验证图集：顶层是 playlist，
// 每个 entry 都没有视频格式但带缩略图，应一次性下载全部原图。
func TestInstagramCarouselUsesThumbnailFallback(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "download", "instagram", "u", "Post_a.jpg")
	b := filepath.Join(dir, "download", "instagram", "u", "Post_b.jpg")
	for _, p := range []string{a, b} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("jpg"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	probe := `{"_type":"playlist","title":"Post by u","uploader":"u","entries":[` +
		`{"id":"a","thumbnails":[{"url":"https://cdn/a.jpg"}]},` +
		`{"id":"b","thumbnails":[{"url":"https://cdn/b.jpg"}]}]}`
	d, calls := newTestDownloader(t, dir, probe, a+"\n"+b+"\n")
	res := d.Download(context.Background(), "https://www.instagram.com/p/carousel/", false)

	if res.Status != "downloaded" || len(res.Posts[0].Files) != 2 {
		t.Fatalf("%+v", res)
	}
	if len(*calls) != 2 {
		t.Fatalf("carousel should not need a second probe: %v", *calls)
	}
	if !contains((*calls)[1], "--write-thumbnail") {
		t.Fatalf("missing thumbnail fallback: %v", (*calls)[1])
	}
}

// TestInstagramVideoStillUsesNormalDownload 验证普通视频不受图片分支影响。
func TestInstagramVideoStillUsesNormalDownload(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "download", "instagram", "u", "V.mp4")
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, []byte("mp4"), 0o600); err != nil {
		t.Fatal(err)
	}

	probe := `{"title":"V","uploader":"u","ext":"mp4","formats":[{"url":"https://cdn/v.mp4"}]}`
	d, calls := newTestDownloader(t, dir, probe, out+"\n")
	res := d.Download(context.Background(), "https://www.instagram.com/p/video/", false)

	if res.Status != "downloaded" || len(res.Posts[0].Files) != 1 {
		t.Fatalf("%+v", res)
	}
	args := (*calls)[1]
	if contains(args, "--write-thumbnail") || contains(args, "--skip-download") {
		t.Fatalf("video must use normal download: %v", args)
	}
	if !contains(args, "--merge-output-format") {
		t.Fatalf("missing video flags: %v", args)
	}
}

// TestInstagramFallsBackToChannelForAuthor 验证 uploader 为空时使用 channel
// （用户名）作作者，保证 Telegram caption 仍有 #作者 标签。
func TestInstagramFallsBackToChannelForAuthor(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "download", "instagram", "some_user", "Pic_abc.jpg")
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, []byte("jpg"), 0o600); err != nil {
		t.Fatal(err)
	}

	probe := `{"title":"Pic","uploader":"","uploader_id":"123","channel":"some_user",` +
		`"thumbnails":[{"url":"https://cdn/1.jpg"}]}`
	d, calls := newTestDownloader(t, dir, probe, out+"\n")
	res := d.Download(context.Background(), "https://www.instagram.com/p/abc/", false)

	if res.Status != "downloaded" || len(res.Posts) != 1 {
		t.Fatalf("%+v", res)
	}
	if res.Posts[0].Author != "some_user" {
		t.Fatalf("author=%q want some_user", res.Posts[0].Author)
	}
	outtmpl := (*calls)[1][indexOf((*calls)[1], "-o")+1]
	if !strings.Contains(outtmpl, filepath.Join("instagram", "some_user")) {
		t.Fatalf("outtmpl=%q", outtmpl)
	}
}

// TestInstagramCarouselFallsBackToEntryAuthor 验证图集顶层没有作者时，
// 从第一个带作者的 entry 取。
func TestInstagramCarouselFallsBackToEntryAuthor(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "download", "instagram", "entry_user", "Post_a.jpg")
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, []byte("jpg"), 0o600); err != nil {
		t.Fatal(err)
	}

	probe := `{"title":"Post","entries":[{"id":"a","channel":"entry_user",` +
		`"thumbnails":[{"url":"https://cdn/a.jpg"}]}]}`
	d, _ := newTestDownloader(t, dir, probe, out+"\n")
	res := d.Download(context.Background(), "https://www.instagram.com/p/carousel/", false)

	if res.Status != "downloaded" || res.Posts[0].Author != "entry_user" {
		t.Fatalf("%+v", res)
	}
}

func indexOf(args []string, want string) int {
	for i, a := range args {
		if a == want {
			return i
		}
	}
	return -1
}

func TestBilibiliPostIncludesUID(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "download", "bilibili", "UP主", "标题_BV1xx411c7mD.mp4")
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, []byte("v"), 0o600); err != nil {
		t.Fatal(err)
	}

	probe := `{"id":"BV1xx411c7mD","title":"标题","uploader":"UP主","uploader_id":"123456","ext":"mp4"}`
	d, calls := newTestDownloader(t, dir, probe, out+"\n")
	res := d.Download(context.Background(), "https://www.bilibili.com/video/BV1xx411c7mD", false)
	if res.Status != "downloaded" || len(res.Posts) != 1 {
		t.Fatalf("%+v", res)
	}
	if res.Posts[0].AuthorHandle != "123456" || res.Posts[0].WorkID != "BV1xx411c7mD" {
		t.Fatalf("post=%+v", res.Posts[0])
	}
	outtmpl := (*calls)[1][indexOf((*calls)[1], "-o")+1]
	if !strings.Contains(outtmpl, "%(id)s") {
		t.Fatalf("bilibili outtmpl must include video id: %q", outtmpl)
	}
}

func TestBilibiliHistoryDedupeAndForce(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "download", "bilibili", "UP主", "标题_BV1xx411c7mD.mp4")
	probe := `{"id":"BV1xx411c7mD","title":"标题","uploader":"UP主","uploader_id":"123456","ext":"mp4"}`
	var calls [][]string
	downloadRuns := 0
	run := func(ctx context.Context, args ...string) ([]byte, []byte, error) {
		calls = append(calls, args)
		if contains(args, "-J") {
			return []byte(probe), nil, nil
		}
		downloadRuns++
		if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
			return nil, nil, err
		}
		if err := os.WriteFile(out, []byte("v"), 0o600); err != nil {
			return nil, nil, err
		}
		return []byte(out + "\n"), nil, nil
	}
	d := &Downloader{DataDir: dir, Bin: "yt-dlp", Run: run, History: history.Open(dir)}
	url := "https://www.bilibili.com/video/BV1xx411c7mD"

	first := d.Download(context.Background(), url, false)
	if first.Status != "downloaded" || len(first.Posts) != 1 || len(first.Posts[0].Files) != 1 {
		t.Fatalf("first=%+v", first)
	}
	if downloadRuns != 1 {
		t.Fatalf("download runs=%d want 1", downloadRuns)
	}
	rec, found, err := d.History.Get(history.WorkKey("bilibili", "", "BV1xx411c7mD"))
	if err != nil || !found || !rec.Complete || len(rec.Files) != 1 {
		t.Fatalf("history=%+v found=%v err=%v", rec, found, err)
	}

	second := d.Download(context.Background(), url, false)
	if second.Status != "skipped" || len(second.Posts) != 1 || len(second.Posts[0].Files) != 0 {
		t.Fatalf("second=%+v", second)
	}
	if second.Posts[0].WorkID != "BV1xx411c7mD" || second.Posts[0].AuthorHandle != "123456" {
		t.Fatalf("second post=%+v", second.Posts[0])
	}
	if downloadRuns != 1 {
		t.Fatalf("history hit should not run yt-dlp download: runs=%d", downloadRuns)
	}

	if err := os.Remove(out); err != nil {
		t.Fatal(err)
	}
	third := d.Download(context.Background(), url, false)
	if third.Status != "skipped" || len(third.Posts) != 1 || len(third.Posts[0].Files) != 0 {
		t.Fatalf("deleted file should still skip without force: %+v", third)
	}
	if downloadRuns != 1 {
		t.Fatalf("deleted file must not redownload without force: runs=%d", downloadRuns)
	}

	fourth := d.Download(context.Background(), url, true)
	if fourth.Status != "downloaded" || downloadRuns != 2 {
		t.Fatalf("force should redownload: %+v runs=%d", fourth, downloadRuns)
	}
	if !contains(calls[len(calls)-1], "--force-overwrites") {
		t.Fatalf("force args missing --force-overwrites: %v", calls[len(calls)-1])
	}
}

func TestYouTubePostIncludesChannelID(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "download", "youtube", "u", "t_videoid123.mp4")
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, []byte("v"), 0o600); err != nil {
		t.Fatal(err)
	}

	probe := `{"id":"videoid123","title":"t","uploader":"u","uploader_id":"@handle","channel_id":"UCchannel123","ext":"mp4"}`
	d, calls := newTestDownloader(t, dir, probe, out+"\n")
	res := d.Download(context.Background(), "https://youtu.be/videoid123", false)
	if res.Status != "downloaded" || len(res.Posts) != 1 {
		t.Fatalf("%+v", res)
	}
	if res.Posts[0].AuthorHandle != "UCchannel123" || res.Posts[0].WorkID != "videoid123" {
		t.Fatalf("post=%+v", res.Posts[0])
	}
	outtmpl := (*calls)[1][indexOf((*calls)[1], "-o")+1]
	if !strings.Contains(outtmpl, "%(id)s") {
		t.Fatalf("youtube outtmpl must include video id: %q", outtmpl)
	}
}

func TestYouTubeFallsBackToUploaderHandle(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "download", "youtube", "u", "t_videoid123.mp4")
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, []byte("v"), 0o600); err != nil {
		t.Fatal(err)
	}

	probe := `{"id":"videoid123","title":"t","uploader":"u","uploader_id":"@handle","ext":"mp4"}`
	d, _ := newTestDownloader(t, dir, probe, out+"\n")
	res := d.Download(context.Background(), "https://youtu.be/videoid123", false)
	if res.Status != "downloaded" || len(res.Posts) != 1 {
		t.Fatalf("%+v", res)
	}
	if res.Posts[0].AuthorHandle != "handle" {
		t.Fatalf("author handle=%q want handle", res.Posts[0].AuthorHandle)
	}
}

func TestYouTubeHistoryDedupe(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "download", "youtube", "u", "t_videoid123.mp4")
	probe := `{"id":"videoid123","title":"t","uploader":"u","channel_id":"UCchannel123","ext":"mp4"}`
	downloadRuns := 0
	run := func(ctx context.Context, args ...string) ([]byte, []byte, error) {
		if contains(args, "-J") {
			return []byte(probe), nil, nil
		}
		downloadRuns++
		if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
			return nil, nil, err
		}
		if err := os.WriteFile(out, []byte("v"), 0o600); err != nil {
			return nil, nil, err
		}
		return []byte(out + "\n"), nil, nil
	}
	d := &Downloader{DataDir: dir, Bin: "yt-dlp", Run: run, History: history.Open(dir)}
	url := "https://youtu.be/videoid123"

	first := d.Download(context.Background(), url, false)
	if first.Status != "downloaded" || len(first.Posts) != 1 || first.Posts[0].WorkID != "videoid123" {
		t.Fatalf("first=%+v", first)
	}
	if first.Posts[0].AuthorHandle != "UCchannel123" {
		t.Fatalf("author handle=%q", first.Posts[0].AuthorHandle)
	}
	rec, found, err := d.History.Get(history.WorkKey("youtube", "", "videoid123"))
	if err != nil || !found || !rec.Complete || rec.AuthorID != "UCchannel123" {
		t.Fatalf("history=%+v found=%v err=%v", rec, found, err)
	}
	second := d.Download(context.Background(), url, false)
	if second.Status != "skipped" || downloadRuns != 1 {
		t.Fatalf("second=%+v downloadRuns=%d", second, downloadRuns)
	}
	if len(second.Posts) != 1 || second.Posts[0].AuthorHandle != "UCchannel123" || len(second.Posts[0].Files) != 0 {
		t.Fatalf("second post=%+v", second.Posts)
	}
}

func TestBilibiliCaptionConvertsHashesWhileTitleStaysRaw(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "download", "bilibili", "UP主", "标题#保留_BV1xx411c7mD.mp4")
	probe := `{"id":"BV1xx411c7mD","title":"标题#保留#话题","uploader":"UP主","uploader_id":"123456","ext":"mp4"}`
	downloadRuns := 0
	run := func(_ context.Context, args ...string) ([]byte, []byte, error) {
		if contains(args, "-J") {
			return []byte(probe), nil, nil
		}
		downloadRuns++
		if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
			return nil, nil, err
		}
		if err := os.WriteFile(out, []byte("v"), 0o600); err != nil {
			return nil, nil, err
		}
		return []byte(out + "\n"), nil, nil
	}
	store := history.Open(dir)
	d := &Downloader{DataDir: dir, Bin: "yt-dlp", Run: run, History: store}
	url := "https://www.bilibili.com/video/BV1xx411c7mD"

	first := d.Download(context.Background(), url, false)
	if first.Status != "downloaded" || len(first.Posts) != 1 {
		t.Fatalf("first=%+v", first)
	}
	if first.Posts[0].Title != "标题#保留#话题" || first.Posts[0].CaptionText != "标题$保留$话题" {
		t.Fatalf("post=%+v", first.Posts[0])
	}
	rec, found, err := store.Get(history.WorkKey("bilibili", "", "BV1xx411c7mD"))
	if err != nil || !found {
		t.Fatalf("history=%+v found=%v err=%v", rec, found, err)
	}
	if rec.Title != "标题#保留#话题" || rec.CaptionText != "标题$保留$话题" {
		t.Fatalf("history title=%q caption=%q", rec.Title, rec.CaptionText)
	}

	second := d.Download(context.Background(), url, false)
	if second.Status != "skipped" || downloadRuns != 1 {
		t.Fatalf("second=%+v runs=%d", second, downloadRuns)
	}
	if second.Posts[0].Title != "标题#保留#话题" || second.Posts[0].CaptionText != "标题$保留$话题" {
		t.Fatalf("skipped post=%+v", second.Posts[0])
	}
}
