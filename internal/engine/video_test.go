package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func TestIsVideoPage(t *testing.T) {
	yes := []string{
		"https://www.youtube.com/watch?v=dQw4w9WgXcQ",
		"https://youtube.com/watch?v=dQw4w9WgXcQ&list=PL123&index=2",
		"https://youtu.be/dQw4w9WgXcQ?t=42",
		"https://m.youtube.com/watch?v=dQw4w9WgXcQ",
		"https://music.youtube.com/watch?v=dQw4w9WgXcQ",
		"https://www.youtube.com/shorts/abcdefghijk",
		"https://www.youtube.com/live/abcdefghijk",
		"https://www.youtube.com/playlist?list=PL123",
	}
	no := []string{
		"https://www.youtube.com/", "https://www.youtube.com/@somechannel", "https://youtu.be/",
		"https://example.com/watch?v=dQw4w9WgXcQ", "magnet:?xt=urn:btih:abc", "https://notyoutube.com/watch?v=x",
	}
	for _, u := range yes {
		if !IsVideoPage(u) {
			t.Errorf("should be a video page: %s", u)
		}
	}
	for _, u := range no {
		if IsVideoPage(u) {
			t.Errorf("should not be a video page: %s", u)
		}
	}
	if !IsPlaylistPage("https://www.youtube.com/playlist?list=PL123") || IsPlaylistPage("https://youtube.com/watch?v=dQw4w9WgXcQ&list=PL1") {
		t.Error("playlist detection")
	}
}

// fixture: the shape of yt-dlp -J output for a typical YouTube video.
func ytFixture(base string) *ytInfo {
	f := func(id, ext, v, a string, h, fps, tbr, abr float64, size float64, extra ...string) ytFormat {
		x := ytFormat{ID: id, Ext: ext, VCodec: v, ACodec: a, Height: h, FPS: fps, TBR: tbr, ABR: abr, Size: size,
			URL: base + "/" + id, Protocol: "https", Headers: map[string]string{"User-Agent": "yt-dlp-test"}}
		x.Downloader.Chunk = 10 << 20
		for _, e := range extra {
			k, v, _ := strings.Cut(e, "=")
			switch k {
			case "note":
				x.Note = v
			case "range":
				x.Range = v
			case "proto":
				x.Protocol = v
			}
		}
		return x
	}
	return &ytInfo{Type: "video", ID: "abcdefghijk", Title: "Test: video / one", Uploader: "Glutton", Duration: 212,
		Formats: []ytFormat{
			f("sb0", "mhtml", "none", "none", 90, 0, 0, 0, 0, "note=storyboard"),
			f("139", "m4a", "none", "mp4a.40.5", 0, 0, 48, 48, 1.3e6),
			f("140", "m4a", "none", "mp4a.40.2", 0, 0, 129, 129, 3.4e6, "note=medium, original (default)"),
			f("140-drc", "m4a", "none", "mp4a.40.2", 0, 0, 129, 129, 3.4e6, "note=medium, DRC"),
			f("251", "webm", "none", "opus", 0, 0, 135, 135, 3.5e6),
			f("18", "mp4", "avc1.42001E", "mp4a.40.2", 360, 30, 600, 96, 15e6),
			f("134", "mp4", "avc1.4d401e", "none", 360, 30, 300, 0, 8e6),
			f("136", "mp4", "avc1.4d401f", "none", 720, 30, 1200, 0, 30e6),
			f("247", "webm", "vp9", "none", 720, 30, 900, 0, 24e6),
			f("137", "mp4", "avc1.640028", "none", 1080, 30, 4000, 0, 100e6),
			f("248", "webm", "vp9", "none", 1080, 30, 2600, 0, 70e6),
			f("399", "mp4", "av01.0.08M.08", "none", 1080, 30, 2000, 0, 52e6),
			f("313", "webm", "vp9", "none", 2160, 30, 18000, 0, 470e6),
			f("337", "webm", "vp09.02.51.10", "none", 2160, 30, 24000, 0, 600e6, "range=HDR10"),
			f("hls-1080", "mp4", "avc1", "mp4a", 1080, 30, 4500, 0, 0, "proto=m3u8_native"),
		}}
}

func TestPickFormats(t *testing.T) {
	info := ytFixture("https://x.googlevideo.com")
	cases := []struct {
		q, want, container string
		ffmpeg             bool
	}{
		{"auto", "137+140", "mp4", true},
		{"best", "313+251", "webm", true},
		{"720", "136+140", "mp4", true},
		{"1080", "137+140", "mp4", true},
		{"auto", "18", "mp4", false},
		{"audio", "+140", "m4a", false},
		{"mp3", "+140", "mp3", true},
		{"fmt:248+251", "248+251", "webm", true},
		{"fmt:399+140", "399+140", "mp4", true},
		{"fmt:248+140", "248+140", "mkv", true},
		{"fmt:251", "+251", "webm", false},
	}
	for _, c := range cases {
		v, a, ct, mp3, err := pickFormats(info, c.q, c.ffmpeg)
		if err != nil {
			t.Errorf("%s: %v", c.q, err)
			continue
		}
		got := ""
		if v != nil {
			got = v.ID
		}
		if a != nil {
			got += "+" + a.ID
		}
		if got != c.want || ct != c.container || mp3 != (c.q == "mp3") {
			t.Errorf("%s (ffmpeg %v): got %s %s, want %s %s", c.q, c.ffmpeg, got, ct, c.want, c.container)
		}
	}
	if _, _, _, _, err := pickFormats(info, "mp3", false); err == nil {
		t.Error("mp3 without ffmpeg should explain it needs ffmpeg")
	}
	if _, _, _, _, err := pickFormats(info, "fmt:137+140", false); err == nil {
		t.Error("joining without ffmpeg should fail with a reason")
	}
	ch := videoChoices(info, true)
	if len(ch) == 0 || ch[0].Label != "2160p" || !strings.Contains(ch[0].Detail, "WEBM") {
		t.Fatalf("choices: %+v", ch)
	}
	for _, c := range ch {
		if c.Label == "1080p" && c.Key != "fmt:137+140" {
			t.Errorf("1080p should be H.264 + AAC for compatibility, got %s", c.Key)
		}
		if c.Label == "360p" && c.Key != "fmt:134+140" {
			t.Errorf("360p with ffmpeg should join the better stream, got %s", c.Key)
		}
	}
	noFF := videoChoices(info, false)
	for _, c := range noFF {
		if c.Label == "360p" && (c.Key != "fmt:18" || c.NeedsFFmpeg) {
			t.Errorf("360p without ffmpeg should be the single file with sound: %+v", c)
		}
		if c.Label == "1080p" && !c.NeedsFFmpeg {
			t.Error("1080p without ffmpeg should be marked as needing it")
		}
	}
	t.Logf("%d choices, first %s %s", len(ch), ch[0].Label, ch[0].Detail)
}

func TestTitleFilename(t *testing.T) {
	for in, want := range map[string]string{
		"AC/DC: Live at River Plate": "AC-DC - Live at River Plate",
		"What?  Really*  <yes>":      "What Really yes",
		`He said "hi" | part 2`:      "He said 'hi' - part 2",
		"CON":                        "_CON",
		"日本語のタイトル":                   "日本語のタイトル",
	} {
		if got := titleFilename(in); got != want {
			t.Errorf("%q → %q, want %q", in, got, want)
		}
	}
	if n := titleFilename(strings.Repeat("é", 300)); len(n) > 200 || !utf8.ValidString(n) {
		t.Errorf("long titles must fit file systems without splitting a character: %d bytes, valid %v", len(n), utf8.ValidString(n))
	}
	if n := sanitizeFilename(strings.Repeat("日", 100) + ".mp4"); !utf8.ValidString(n) || !strings.HasSuffix(n, ".mp4") {
		t.Errorf("cut name must stay valid and keep its extension: %q", n)
	}
}

func TestYtErrors(t *testing.T) {
	for in, want := range map[string]string{
		"ERROR: [youtube] abcdefghijk: Sign in to confirm your age. This video may be inappropriate": "signed-in adults",
		"ERROR: [youtube] abcdefghijk: Private video. Sign in if you've been granted access":         "private",
		"ERROR: [youtube] abcdefghijk: Video unavailable":                                            "unavailable",
		"ERROR: [youtube] abcdefghijk: Sign in to confirm you’re not a bot":                          "bot",
		"ERROR: something new": "yt-dlp: something new",
	} {
		if got := ytError(in, fmt.Errorf("exit 1")).Error(); !strings.Contains(got, want) {
			t.Errorf("%q → %q, want it to mention %q", in, got, want)
		}
	}
}

// TestChunkedRequests: with ChunkSize set, no request asks for more than that, and the file is intact.
func TestChunkedRequests(t *testing.T) {
	data := randData(3<<20 + 12345)
	var mu sync.Mutex
	maxLen, reqs := int64(0), 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rg := r.Header.Get("Range"); rg != "" {
			var a, b int64
			if n, _ := fmt.Sscanf(rg, "bytes=%d-%d", &a, &b); n == 2 {
				mu.Lock()
				maxLen = max(maxLen, b-a+1)
				reqs++
				mu.Unlock()
			} else {
				mu.Lock()
				maxLen = 1 << 62 // open-ended: not allowed when chunked
				mu.Unlock()
			}
		}
		http.ServeContent(w, r, "v.bin", time.Unix(0, 0), strings.NewReader(string(data)))
	}))
	defer srv.Close()
	m := NewManager("", false)
	dir := t.TempDir()
	d, err := m.Add(Options{URLs: []string{srv.URL + "/v.bin"}, Dir: dir, ChunkSize: 256 << 10, NoHunt: true})
	if err != nil {
		t.Fatal(err)
	}
	if v := waitDone(t, d); v.Status != StatusDone {
		t.Fatal(v.Error)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "v.bin"))
	if sha256.Sum256(got) != sha256.Sum256(data) {
		t.Fatal("file differs")
	}
	if maxLen > 256<<10 {
		t.Fatalf("a request asked for %d bytes, more than the 256 KB chunk size", maxLen)
	}
	t.Logf("%d bounded requests, largest %d bytes", reqs, maxLen)
}

// makeMedia renders a short H.264 video-only file and an AAC audio-only file with ffmpeg.
func makeMedia(t *testing.T, dir string) (string, string) {
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	v, a := filepath.Join(dir, "video.mp4"), filepath.Join(dir, "audio.m4a")
	run := func(args ...string) {
		if out, err := exec.Command(ff, append([]string{"-hide_banner", "-loglevel", "error", "-y"}, args...)...).CombinedOutput(); err != nil {
			t.Skipf("ffmpeg can't make test media: %v %s", err, out)
		}
	}
	run("-f", "lavfi", "-i", "testsrc=size=640x360:rate=30", "-t", "6", "-c:v", "libx264", "-preset", "ultrafast", "-b:v", "1500k", "-an", v)
	run("-f", "lavfi", "-i", "sine=frequency=440:duration=6", "-c:a", "aac", "-b:a", "128k", "-vn", a)
	return v, a
}

// fakeYtDlp installs a stand-in yt-dlp in Glutton's tools folder that prints info as JSON.
func fakeYtDlp(t *testing.T, dataDir string, info *ytInfo) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in yt-dlp is a shell script")
	}
	b, _ := json.Marshal(info)
	jf := filepath.Join(dataDir, "info.json")
	os.WriteFile(jf, b, 0o644)
	os.MkdirAll(filepath.Join(dataDir, "components"), 0o755)
	script := "#!/bin/sh\ncat '" + jf + "'\n"
	if err := os.WriteFile(filepath.Join(dataDir, "components", "yt-dlp"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dataDir, "components", "deno"), []byte("#!/bin/sh\necho deno 2.6.0\n"), 0o755)
}

// noInternet points every component download at a server that isn't there.
func noInternet(t *testing.T) {
	old := map[string]string{}
	for k, v := range toolBase {
		old[k] = v
		toolBase[k] = "http://127.0.0.1:1/"
	}
	t.Cleanup(func() {
		for k, v := range old {
			toolBase[k] = v
		}
	})
}

func TestYouTubeEndToEnd(t *testing.T) {
	media := t.TempDir()
	vf, af := makeMedia(t, media)
	vb, _ := os.ReadFile(vf)
	ab, _ := os.ReadFile(af)
	var mu sync.Mutex
	served := map[string]int64{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != "yt-dlp-test" {
			http.Error(w, "headers from yt-dlp weren't used", 403)
			return
		}
		b := map[string][]byte{"/137": vb, "/140": ab}[r.URL.Path]
		if b == nil {
			http.NotFound(w, r)
			return
		}
		cw := &countW{ResponseWriter: w}
		http.ServeContent(cw, r, "", time.Unix(0, 0), strings.NewReader(string(b)))
		mu.Lock()
		served[r.URL.Path] += cw.n
		mu.Unlock()
	}))
	defer srv.Close()
	info := ytFixture(srv.URL)
	for i := range info.Formats {
		info.Formats[i].Downloader.Chunk = 128 << 10
		switch info.Formats[i].ID {
		case "137":
			info.Formats[i].Size = float64(len(vb))
		case "140":
			info.Formats[i].Size = float64(len(ab))
		}
	}
	data := t.TempDir()
	fakeYtDlp(t, data, info)
	m := NewManager(data, false)
	if p, from := m.toolLocate("yt-dlp"); p == "" || from != "glutton" {
		t.Fatalf("stand-in yt-dlp not found: %q %q", p, from)
	}
	vi, err := m.VideoPageInfo(t.Context(), "https://www.youtube.com/watch?v=abcdefghijk", false)
	if err != nil || vi.Default != "fmt:137+140" || !vi.FFmpeg {
		t.Fatalf("info: %v %+v", err, vi)
	}
	dir := t.TempDir()
	d, err := m.Add(Options{URLs: []string{"https://youtu.be/abcdefghijk"}, Dir: dir, RateLimit: 400 << 10})
	if err != nil {
		t.Fatal(err)
	}
	// Pause part-way: progress for each stream must be kept and saved.
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		v := d.View(true)
		if v.Status == StatusRunning && v.Done > int64(len(vb))/4 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := m.Pause(d.ID); err != nil {
		t.Fatal(err)
	}
	m.Settle(10 * time.Second) // the pause's flush, after which the saved progress is exact
	rec := d.record()
	if rec.Opts.Video == nil || len(rec.Opts.Video.Streams) != 2 || rec.Opts.Video.Streams[0].Done == 0 {
		t.Fatalf("stream progress not saved: %+v", rec.Opts.Video)
	}
	v := d.View(true)
	if len(v.Streams) != 2 || v.Video == nil || v.Video.Title != "Test: video / one" || v.Map == "" {
		t.Fatalf("view: streams %+v video %+v", v.Streams, v.Video)
	}
	// Restore from the saved record in a fresh manager, as after an app restart, and finish.
	rec.Status = StatusQueued
	rec.Opts.RateLimit = 0
	m2 := NewManager(data, false)
	d2 := m2.fromRecord(rec)
	if len(d2.vid.kids) != 2 {
		t.Fatalf("streams not restored: %d", len(d2.vid.kids))
	}
	m2.mu.Lock()
	m2.downloads[d2.ID] = d2
	m2.order = append(m2.order, d2.ID)
	m2.mu.Unlock()
	m2.schedule()
	v = waitDone(t, d2)
	if v.Status != StatusDone {
		t.Fatalf("%s — events: %v", v.Error, v.Events)
	}
	if v.Filename != "Test - video - one.mp4" {
		t.Fatalf("filename %q", v.Filename)
	}
	out := filepath.Join(dir, v.Filename)
	probe, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=codec_type,codec_name", "-of", "csv=p=0", out).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	if !strings.Contains(string(probe), "h264,video") || !strings.Contains(string(probe), "aac,audio") {
		t.Fatalf("joined file should have H.264 video and AAC audio, has:\n%s", probe)
	}
	left, _ := filepath.Glob(filepath.Join(dir, "*.f1*"))
	if len(left) > 0 {
		t.Fatalf("stream files left behind: %v", left)
	}
	mu.Lock()
	t.Logf("served video %d of %d bytes, audio %d of %d (resumed, not restarted) → %s", served["/137"], len(vb), served["/140"], len(ab), v.Filename)
	if served["/137"] > int64(len(vb))*3/2 {
		t.Errorf("video was downloaded again instead of resumed")
	}
	mu.Unlock()
}

func TestAudioOnlyAndMP3(t *testing.T) {
	media := t.TempDir()
	_, af := makeMedia(t, media)
	ab, _ := os.ReadFile(af)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "", time.Unix(0, 0), strings.NewReader(string(ab)))
	}))
	defer srv.Close()
	info := ytFixture(srv.URL)
	data := t.TempDir()
	fakeYtDlp(t, data, info)
	m := NewManager(data, false)
	dir := t.TempDir()
	for _, q := range []string{"audio", "mp3"} {
		d, err := m.Add(Options{URLs: []string{"https://www.youtube.com/watch?v=abcdefghijk"}, Dir: dir, Quality: q})
		if err != nil {
			t.Fatal(err)
		}
		v := waitDone(t, d)
		if v.Status != StatusDone {
			t.Fatalf("%s: %s", q, v.Error)
		}
		want := map[string]string{"audio": ".m4a", "mp3": ".mp3"}[q]
		if !strings.HasSuffix(v.Filename, want) {
			t.Fatalf("%s: got %s", q, v.Filename)
		}
		probe, _ := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=codec_name", "-of", "csv=p=0", filepath.Join(dir, v.Filename)).Output()
		t.Logf("%s → %s (%s)", q, v.Filename, strings.TrimSpace(string(probe)))
		if q == "mp3" && !strings.Contains(string(probe), "mp3") {
			t.Fatal("not converted to MP3")
		}
	}
}

func TestPlaylistListing(t *testing.T) {
	pl := &ytInfo{Type: "playlist", Title: "Mix", Uploader: "Someone", Entries: []ytInfo{
		{ID: "aaaaaaaaaaa", Title: "One", Duration: 61},
		{ID: "bbbbbbbbbbb", Title: "Two", URL: "https://www.youtube.com/watch?v=bbbbbbbbbbb"},
		{ID: "not-an-id", Title: "Broken"},
	}}
	data := t.TempDir()
	fakeYtDlp(t, data, pl)
	m := NewManager(data, false)
	vi, err := m.VideoPageInfo(t.Context(), "https://www.youtube.com/playlist?list=PL1", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(vi.Playlist) != 2 || vi.Playlist[0].URL != "https://www.youtube.com/watch?v=aaaaaaaaaaa" || vi.Playlist[1].Title != "Two" {
		t.Fatalf("playlist: %+v", vi.Playlist)
	}
}

func TestNeedsHelpersMessage(t *testing.T) {
	noInternet(t)
	m := NewManager(t.TempDir(), false)
	t.Setenv("PATH", t.TempDir())
	m.forgetToolCache()
	d, err := m.Add(Options{URLs: []string{"https://www.youtube.com/watch?v=abcdefghijk"}, Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	v := waitDone(t, d)
	if v.Status != StatusError || !strings.Contains(v.Error, "yt-dlp") {
		t.Fatalf("want a clear error about the missing helper, got %q", v.Error)
	}
	if _, err := m.Add(Options{URLs: []string{"https://www.youtube.com/playlist?list=PL1"}}); err == nil {
		t.Fatal("a bare playlist link should ask the user to pick videos")
	}
}

func TestFetchTools(t *testing.T) {
	a, ok := toolAssetFor("yt-dlp", runtime.GOOS, runtime.GOARCH)
	if !ok {
		t.Skip("no yt-dlp build for this computer")
	}
	body := []byte("#!/bin/sh\necho fake yt-dlp\n")
	sum := sha256.Sum256(body)
	good := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.URL.Path, "/") {
		case a.sums:
			h := hex.EncodeToString(sum[:])
			if !good {
				h = strings.Repeat("0", 64)
			}
			fmt.Fprintf(w, "%s  yt-dlp.tar.gz\n%s  %s\n", strings.Repeat("a", 64), h, a.file)
		case a.file:
			w.Write(body)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	old := toolBase["yt-dlp"]
	toolBase["yt-dlp"] = srv.URL + "/"
	defer func() { toolBase["yt-dlp"] = old }()

	wait := func(m *Manager) ToolStatus {
		for i := 0; i < 200; i++ {
			for _, st := range m.Tools() {
				if st.Name == "yt-dlp" && !st.Fetching {
					return st
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("fetch never finished")
		return ToolStatus{}
	}
	t.Setenv("PATH", t.TempDir())
	m := NewManager(t.TempDir(), false)
	if err := m.FetchTools([]string{"yt-dlp"}); err != nil {
		t.Fatal(err)
	}
	st := wait(m)
	if st.Error != "" || st.From != "glutton" {
		t.Fatalf("fetch: %+v", st)
	}
	fi, err := os.Stat(st.Path)
	if err != nil || (runtime.GOOS != "windows" && fi.Mode()&0o100 == 0) { // Windows has no execute bit
		t.Fatalf("installed helper should be executable: %v %v", err, fi)
	}

	good = false
	m2 := NewManager(t.TempDir(), false)
	m2.FetchTools([]string{"yt-dlp"})
	st = wait(m2)
	if st.Path != "" || !strings.Contains(st.Error, "checksum") {
		t.Fatalf("a file that doesn't match its checksum must not be installed: %+v", st)
	}
}

func TestUnzipOne(t *testing.T) {
	dir := t.TempDir()
	z := makeZip(t, map[string][]byte{"ffmpeg-master/bin/ffmpeg.exe": []byte("MZ fake"), "ffmpeg-master/doc/readme.txt": []byte("x")})
	zp := filepath.Join(dir, "f.zip")
	os.WriteFile(zp, z, 0o644)
	out := filepath.Join(dir, "ffmpeg.exe")
	if err := unzipOne(zp, "/bin/ffmpeg.exe", out); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(out); string(b) != "MZ fake" {
		t.Fatal("wrong entry")
	}
	if findSum("abc123  other\n"+strings.Repeat("b", 64)+" *deno.zip\n", "deno.zip") != strings.Repeat("b", 64) {
		t.Fatal("findSum")
	}
	if findSum(strings.Repeat("c", 64)+"\n", "x") != strings.Repeat("c", 64) {
		t.Fatal("findSum bare hash")
	}
}

func zipOf(t *testing.T, name string, data []byte) []byte {
	return makeZip(t, map[string][]byte{name: data})
}

func shaHex(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// fakeReleases serves yt-dlp, Deno and ffmpeg the way their real download sites do.
func fakeReleases(t *testing.T, ytdlp, deno, ffmpeg []byte) {
	if runtime.GOOS == "windows" {
		t.Skip("stand-in programs are shell scripts")
	}
	ya, _ := toolAssetFor("yt-dlp", runtime.GOOS, runtime.GOARCH)
	da, _ := toolAssetFor("deno", runtime.GOOS, runtime.GOARCH)
	fa, ok := toolAssetFor("ffmpeg", runtime.GOOS, runtime.GOARCH)
	if !ok || fa.riedl == "" {
		t.Skip("ffmpeg comes from elsewhere on this system")
	}
	dz := zipOf(t, da.inner, deno)
	fz := zipOf(t, "ffmpeg", ffmpeg)
	build := "1795204341_9.1"
	mux := http.NewServeMux()
	mux.HandleFunc("/yt/"+ya.file, func(w http.ResponseWriter, r *http.Request) { w.Write(ytdlp) })
	mux.HandleFunc("/yt/"+ya.sums, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s  %s\n", shaHex(ytdlp), ya.file)
	})
	mux.HandleFunc("/deno/"+da.file, func(w http.ResponseWriter, r *http.Request) { w.Write(dz) })
	mux.HandleFunc("/deno/"+da.sums, func(w http.ResponseWriter, r *http.Request) { fmt.Fprintf(w, "%s  %s\n", shaHex(dz), da.file) })
	mux.HandleFunc("/riedl/info/history/"+fa.riedl+"/release", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `<table><tr><td><a href="/info/detail/%[1]s/%[2]s">9.1</a></td></tr><tr><td><a href="/info/detail/%[1]s/1789931697_9.0.2">9.0.2</a></td></tr></table>`, fa.riedl, build)
	})
	mux.HandleFunc("/riedl/download/"+fa.riedl+"/"+build+"/ffmpeg.zip", func(w http.ResponseWriter, r *http.Request) { w.Write(fz) })
	mux.HandleFunc("/riedl/download/"+fa.riedl+"/"+build+"/ffmpeg.zip.sha256", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, shaHex(fz)) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	old := map[string]string{}
	for k, v := range toolBase {
		old[k] = v
	}
	toolBase["yt-dlp"], toolBase["deno"], toolBase["riedl"] = srv.URL+"/yt/", srv.URL+"/deno/", srv.URL+"/riedl"
	t.Cleanup(func() {
		for k, v := range old {
			toolBase[k] = v
		}
	})
}

// TestInstallsComponentsOnFirstYouTubeDownload: a computer with none of the components gets
// all three installed by the first YouTube download, which then finishes normally.
func TestInstallsComponentsOnFirstYouTubeDownload(t *testing.T) {
	media := t.TempDir()
	vf, af := makeMedia(t, media)
	vb, _ := os.ReadFile(vf)
	ab, _ := os.ReadFile(af)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := map[string][]byte{"/137": vb, "/140": ab}[r.URL.Path]
		if b == nil {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, "", time.Unix(0, 0), strings.NewReader(string(b)))
	}))
	defer srv.Close()
	info := ytFixture(srv.URL)
	for i := range info.Formats {
		switch info.Formats[i].ID {
		case "137":
			info.Formats[i].Size = float64(len(vb))
		case "140":
			info.Formats[i].Size = float64(len(ab))
		}
	}
	data := t.TempDir()
	jb, _ := json.Marshal(info)
	jf := filepath.Join(data, "info.json")
	os.WriteFile(jf, jb, 0o644)
	realFF, _ := exec.LookPath("ffmpeg")
	// The stand-in yt-dlp checks it can see Deno on its PATH, as the real one does.
	ytdlp := []byte("#!/bin/sh\ncommand -v deno >/dev/null || { echo 'WARNING: no JS runtime' >&2; }\ncat '" + jf + "'\n")
	fakeReleases(t, ytdlp, []byte("#!/bin/sh\necho deno 2.6.0\n"), []byte("#!/bin/sh\nexec '"+realFF+"' \"$@\"\n"))
	bare := t.TempDir() // a "system" with nothing installed but the basics the scripts use
	for _, tool := range []string{"cat"} {
		if p, err := exec.LookPath(tool); err == nil {
			os.Symlink(p, filepath.Join(bare, tool))
		}
	}
	t.Setenv("PATH", bare)
	m := NewManager(data, false)
	m.forgetToolCache()
	if p := m.toolPath("yt-dlp"); p != "" {
		t.Skipf("yt-dlp is installed on this computer (%s)", p)
	}
	dir := t.TempDir()
	d, err := m.Add(Options{URLs: []string{"https://www.youtube.com/watch?v=abcdefghijk"}, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	v := waitDone(t, d)
	if v.Status != StatusDone {
		t.Fatalf("%s — %v", v.Error, v.Events)
	}
	for _, n := range toolNames {
		if p, from := m.toolLocate(n); p == "" || from != "glutton" {
			t.Errorf("%s not installed into Glutton's folder: %q %q", n, p, from)
		}
	}
	installed := false
	for _, e := range v.Events {
		if strings.Contains(e.M, "Installing what video downloads need") {
			installed = true
		}
	}
	if !installed || !strings.HasSuffix(v.Filename, ".mp4") {
		t.Fatalf("events %v, file %s", v.Events, v.Filename)
	}
	checks, _ := m.CheckTools(t.Context())
	for _, c := range checks {
		if !c.OK {
			t.Errorf("check %s: %+v", c.Name, c)
		}
	}
	t.Logf("installed %v, then downloaded %s", toolNames, v.Filename)
}

func TestToolEnvPutsToolsFirst(t *testing.T) {
	m := NewManager(t.TempDir(), false)
	t.Setenv("PATH", "/usr/bin")
	for _, kv := range m.toolEnv() {
		if strings.HasPrefix(kv, "PATH=") {
			if !strings.HasPrefix(kv, "PATH="+m.toolsDir()+string(os.PathListSeparator)) {
				t.Fatalf("tools folder should come first: %s", kv)
			}
			return
		}
	}
	t.Fatal("no PATH")
}

func TestYtErrorKeepsWhatItSaid(t *testing.T) {
	e := ytError("WARNING: something\n[PYI-1234:ERROR] Failed to extract entry: python313.dll\n", fmt.Errorf("exit status 1"))
	if !strings.Contains(e.Error(), "Failed to extract entry") {
		t.Fatalf("the real reason should be kept: %v", e)
	}
	e = ytError("", fmt.Errorf("exit status 1"))
	if !strings.Contains(e.Error(), "Check components") {
		t.Fatalf("an empty failure should point to the check: %v", e)
	}
}

func TestVideoSites(t *testing.T) {
	cases := map[string]string{
		"https://vimeo.com/76979871":                         "Vimeo",
		"https://player.vimeo.com/video/76979871":            "Vimeo",
		"https://www.twitch.tv/videos/123456":                "Twitch",
		"https://x.com/someone/status/1234567890":            "X",
		"https://soundcloud.com/artist/track":                "SoundCloud",
		"https://artist.bandcamp.com/track/song":             "Bandcamp",
		"https://www.reddit.com/r/videos/comments/abc/title": "Reddit",
		"https://cdn.example.com/live/stream/index.m3u8":     "HLS stream",
		"https://www.youtube.com/watch?v=dQw4w9WgXcQ":        "YouTube",
		// Not pages: front pages, and plain files on video sites go to the download engine.
		"https://vimeo.com/":                       "",
		"https://v.redd.it/abc123/DASH_720.mp4":    "",
		"https://example.com/watch/video":          "",
		"https://evilvimeo.com/123":                "",
		"https://vimeo.com.example.net/123":        "",
		"https://archive.org/download/x/movie.mkv": "",
		"ftp://vimeo.com/123":                      "",
	}
	for u, want := range cases {
		if got := VideoSite(u); got != want {
			t.Errorf("VideoSite(%s) = %q, want %q", u, got, want)
		}
	}
}

func TestPicksAudioOnSoundOnlySites(t *testing.T) {
	info := &ytInfo{Extractor: "Soundcloud", Formats: []ytFormat{
		{ID: "http_mp3", URL: "https://x/a.mp3", Ext: "mp3", Protocol: "https", VCodec: "none", ACodec: "mp3", ABR: 128},
		{ID: "hls_opus", URL: "https://x/a.m3u8", Ext: "opus", Protocol: "m3u8_native", VCodec: "none", ACodec: "opus", ABR: 64},
	}}
	v, a, container, _, err := pickFormats(info, "auto", true)
	if err != nil || v != nil || a == nil || a.ID != "http_mp3" || container != "mp3" {
		t.Fatalf("got %v %v %q %v", v, a, container, err)
	}
}
