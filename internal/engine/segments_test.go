package engine

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// segDownload is a bare stream download, as the video pipeline makes them.
func segDownload(t *testing.T, m *Manager, dir string) *Download {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return &Download{ID: "t", mgr: m, dir: dir, filename: "stream.ts", size: -1, opts: Options{URLs: []string{"http://example.invalid/stream"}}, workers: map[int]*worker{}, kind: "http", ctx: ctx, cancel: cancel}
}

func pieces(n, size int) [][]byte {
	out := make([][]byte, n)
	for i := range out {
		out[i] = make([]byte, size)
		for j := range out[i] {
			out[i][j] = byte(rand.IntN(256))
		}
	}
	return out
}

func pieceServer(ps [][]byte, handle func(w http.ResponseWriter, r *http.Request, i int) bool) (*httptest.Server, []hlsSeg) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var i int
		if _, err := fmt.Sscanf(filepath.Base(r.URL.Path), "p%d.bin", &i); err != nil || i >= len(ps) {
			http.NotFound(w, r)
			return
		}
		if handle != nil && !handle(w, r, i) {
			return
		}
		w.Write(ps[i])
	}))
	var segs []hlsSeg
	for i := range ps {
		segs = append(segs, hlsSeg{url: fmt.Sprintf("%s/p%d.bin?sig=%d", s.URL, i, rand.IntN(1e9)), off: -1, seq: int64(i)})
	}
	return s, segs
}

// Pieces kept from a different playlist must not end up in the file.
func TestSegmentsRestartWhenPlaylistChanged(t *testing.T) {
	ps := pieces(12, 32<<10)
	s, segs := pieceServer(ps, nil)
	defer s.Close()
	dir := t.TempDir()
	c := segDownload(t, NewManager("", false), dir)
	kept := c.partPath() + ".segs"
	os.MkdirAll(kept, 0o755)
	os.WriteFile(filepath.Join(kept, "playlist.id"), []byte("12 pieces, from another version"), 0o644)
	os.WriteFile(filepath.Join(kept, "000003.seg"), bytes.Repeat([]byte("stale"), 100), 0o644)
	if err := c.fetchSegments(segs, nil, "test stream"); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(c.partPath())
	if !bytes.Equal(got, bytes.Join(ps, nil)) {
		t.Fatal("stitched file has pieces from the old playlist")
	}
	if !said(c, "playlist changed") {
		t.Fatal("no event about starting over")
	}
	// Same playlist, new signed addresses: kept pieces are reused.
	os.MkdirAll(kept, 0o755)
	fp := segFingerprint(segs, nil)
	os.WriteFile(filepath.Join(kept, "playlist.id"), []byte(fp), 0o644)
	for i := 0; i < 6; i++ {
		os.WriteFile(filepath.Join(kept, fmt.Sprintf("%06d.seg", i)), ps[i], 0o644)
	}
	_, segs2 := pieceServer(ps, nil)
	if segFingerprint(segs2, nil) != fp {
		t.Fatal("new signatures shouldn't change the fingerprint")
	}
}

// A server that allows only 3 requests at once gets 3, after saying so.
func TestSegmentsBackOffWhenThrottled(t *testing.T) {
	ps := pieces(40, 64<<10)
	var inflight, peak, refused atomic.Int64
	s, segs := pieceServer(ps, func(w http.ResponseWriter, r *http.Request, i int) bool {
		n := inflight.Add(1)
		defer inflight.Add(-1)
		if n > 3 {
			refused.Add(1)
			w.Header().Set("Retry-After", "1")
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return false
		}
		for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
		}
		w.WriteHeader(http.StatusOK) // yes right away, then the body takes a while
		w.(http.Flusher).Flush()
		time.Sleep(30 * time.Millisecond)
		return true
	})
	defer s.Close()
	c := segDownload(t, NewManager("", false), t.TempDir())
	t0 := time.Now()
	if err := c.fetchSegments(segs, nil, "test stream"); err != nil {
		t.Fatalf("should finish despite the 429s: %v", err)
	}
	got, _ := os.ReadFile(c.partPath())
	if !bytes.Equal(got, bytes.Join(ps, nil)) {
		t.Fatal("wrong bytes")
	}
	if !said(c, "Server said 429") {
		t.Fatal("no throttle event")
	}
	for _, e := range c.View(true).Events {
		t.Log(e.M)
	}
	t.Logf("done in %s: %d requests refused, never more than %d at once", time.Since(t0).Round(100*time.Millisecond), refused.Load(), peak.Load())
}

// With room to grow, the pool doubles.
func TestSegmentsRampUp(t *testing.T) {
	ps := pieces(160, 128<<10)
	s, segs := pieceServer(ps, func(w http.ResponseWriter, r *http.Request, i int) bool {
		time.Sleep(150 * time.Millisecond) // each request is slow; more at once means more speed
		return true
	})
	defer s.Close()
	c := segDownload(t, NewManager("", false), t.TempDir())
	if err := c.fetchSegments(segs, nil, "test stream"); err != nil {
		t.Fatal(err)
	}
	if !said(c, "doubling to 16") {
		for _, e := range c.View(true).Events {
			t.Log(e.K, e.M)
		}
		t.Fatal("never grew past the starting 8")
	}
}

// A DASH page (separate video and audio, each as fragments) through the
// whole video pipeline: fetch both fragment lists, join with ffmpeg.
func TestDASHVideoEndToEnd(t *testing.T) {
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	media := t.TempDir()
	vf, af := makeMedia(t, media)
	dash := filepath.Join(media, "dash")
	os.MkdirAll(dash, 0o755)
	out, err := exec.Command(ff, "-hide_banner", "-loglevel", "error", "-y", "-i", vf, "-i", af, "-map", "0:v", "-map", "1:a",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "30", "-c:a", "copy", "-f", "dash", "-seg_duration", "1",
		"-use_template", "1", "-use_timeline", "0", filepath.Join(dash, "manifest.mpd")).CombinedOutput()
	if err != nil {
		t.Skipf("ffmpeg can't make DASH: %v %s", err, out)
	}
	srv := httptest.NewServer(http.FileServer(http.Dir(dash)))
	defer srv.Close()
	frags := func(stream int) []struct {
		URL  string `json:"url"`
		Path string `json:"path"`
	} {
		var fs []struct {
			URL  string `json:"url"`
			Path string `json:"path"`
		}
		fs = append(fs, struct {
			URL  string `json:"url"`
			Path string `json:"path"`
		}{Path: fmt.Sprintf("init-stream%d.m4s", stream)})
		for i := 1; ; i++ {
			name := fmt.Sprintf("chunk-stream%d-%05d.m4s", stream, i)
			if _, err := os.Stat(filepath.Join(dash, name)); err != nil {
				break
			}
			fs = append(fs, struct {
				URL  string `json:"url"`
				Path string `json:"path"`
			}{Path: name})
		}
		return fs
	}
	info := &ytInfo{Extractor: "Facebook", ID: "42", Title: "A DASH film", Duration: 6, Formats: []ytFormat{
		{ID: "dash-v", URL: srv.URL + "/manifest.mpd", Ext: "mp4", Protocol: "http_dash_segments", Height: 360, VCodec: "avc1.42c01e", ACodec: "none",
			FragmentBase: srv.URL + "/", Fragments: frags(0)},
		{ID: "dash-a", URL: srv.URL + "/manifest.mpd", Ext: "m4a", Protocol: "http_dash_segments", VCodec: "none", ACodec: "mp4a.40.2", ABR: 128,
			FragmentBase: srv.URL + "/", Fragments: frags(1)},
	}}
	data := t.TempDir()
	fakeYtDlp(t, data, info)
	m := NewManager(data, false)
	dir := t.TempDir()
	d, err := m.Add(Options{URLs: []string{"https://www.facebook.com/watch/?v=42"}, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 600; i++ {
		if st := d.View(false).Status; st == StatusDone || st == StatusError {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	v := d.View(true)
	if v.Status != StatusDone {
		for _, e := range v.Events {
			t.Log(e.K, e.M)
		}
		t.Fatalf("status %s: %s", v.Status, v.Error)
	}
	fp, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("no ffprobe to check the result with")
	}
	probe, _ := exec.Command(fp, "-v", "error", "-show_entries", "stream=codec_type", "-of", "csv=p=0", filepath.Join(dir, v.Filename)).CombinedOutput()
	if p := string(probe); !strings.Contains(p, "video") || !strings.Contains(p, "audio") {
		t.Fatalf("joined file lacks video or audio: %q", p)
	}
	t.Logf("%s from %d + %d fragments", v.Filename, len(info.Formats[0].Fragments), len(info.Formats[1].Fragments))
}

// A resume trusts only the pieces the map says reached the disk; any other
// piece file (it may be zeros after a power cut) is fetched again. Pieces
// from an older Glutton, with no map, are trusted and listed.
func TestSegmentsTrustOnlyFlushedPieces(t *testing.T) {
	ps := pieces(16, 32<<10)
	var asked [16]atomic.Int32
	s, segs := pieceServer(ps, func(w http.ResponseWriter, r *http.Request, i int) bool {
		asked[i].Add(1)
		return true
	})
	defer s.Close()

	setup := func(withMap bool) *Download {
		c := segDownload(t, NewManager("", false), t.TempDir())
		kept := c.partPath() + ".segs"
		os.MkdirAll(kept, 0o755)
		os.WriteFile(filepath.Join(kept, "playlist.id"), []byte(segFingerprint(segs, nil)), 0o644)
		for i := 0; i < 8; i++ { // pieces 0-7 on disk; 4-7 hold zeros, as after a power cut
			b := ps[i]
			if i >= 4 {
				b = make([]byte, len(ps[i]))
			}
			os.WriteFile(filepath.Join(kept, fmt.Sprintf("%06d.seg", i)), b, 0o644)
		}
		if withMap {
			os.WriteFile(filepath.Join(kept, segMapName), []byte{0x0F, 0x00}, 0o644) // only 0-3 were flushed
		}
		for i := range asked {
			asked[i].Store(0)
		}
		return c
	}

	c := setup(true)
	if err := c.fetchSegments(segs, nil, "test stream"); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(c.partPath())
	if !bytes.Equal(got, bytes.Join(ps, nil)) {
		t.Fatal("pieces that never reached the disk were trusted")
	}
	for i := range asked {
		if n := asked[i].Load(); (i < 4) != (n == 0) {
			t.Fatalf("piece %d fetched %d times", i, n)
		}
	}

	// No map: an older Glutton's pieces, all trusted (zeros and all), and
	// listed once flushed.
	c = setup(false)
	kept := c.partPath() + ".segs"
	sd, legacy := loadSegDurable(kept, 16, func(i int) string { return filepath.Join(kept, fmt.Sprintf("%06d.seg", i)) })
	if !legacy {
		t.Fatal("no map, but not treated as an older Glutton's pieces")
	}
	for i := 0; i < 8; i++ {
		sd.named(i)
	}
	sd.round()
	if b, _ := os.ReadFile(filepath.Join(kept, segMapName)); !bytes.Equal(b, []byte{0xFF, 0x00}) {
		t.Fatalf("map after flushing pieces 0-7: %x", b)
	}
}

// Removing a video that streams in pieces takes its pieces with it.
func TestRemoveVideoDeletesPieces(t *testing.T) {
	m := NewManager("", false)
	d := &Download{ID: "v", mgr: m, dir: t.TempDir(), kind: "video", workers: map[int]*worker{}}
	k := d.newKid("video", "hls-1080", "1080p", "clip.f1.mp4", 0)
	d.vid.kids = append(d.vid.kids, k)
	segs := k.d.partPath() + ".segs"
	os.MkdirAll(segs, 0o755)
	os.WriteFile(filepath.Join(segs, "000000.seg"), []byte("piece"), 0o644)
	d.mu.Lock()
	d.removeStreamFilesLocked()
	d.mu.Unlock()
	if _, err := os.Stat(segs); err == nil {
		t.Fatal("the stream's pieces were left on disk")
	}
}
