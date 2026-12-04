package engine

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseCurlChrome(t *testing.T) {
	cmd := `curl 'https://example.com/files/a.zip?x=1' \
  -H 'accept: */*' \
  -H 'accept-encoding: gzip, deflate, br' \
  -b 'sid=abc; theme=dark' \
  -H $'referer: https://example.com/page\'s' \
  --compressed`
	r, err := ParseCurl(cmd)
	if err != nil {
		t.Fatal(err)
	}
	if r.URL != "https://example.com/files/a.zip?x=1" {
		t.Fatalf("url %q", r.URL)
	}
	if r.Headers["Cookie"] != "sid=abc; theme=dark" {
		t.Fatalf("cookie %q", r.Headers["Cookie"])
	}
	if _, ok := r.Headers["accept-encoding"]; ok {
		t.Fatal("accept-encoding must be dropped")
	}
	if r.Headers["referer"] != "https://example.com/page's" {
		t.Fatalf("referer %q", r.Headers["referer"])
	}
}

func TestParseCurlWindowsCmd(t *testing.T) {
	cmd := `curl ^"https://example.com/b.iso^" ^
  -H ^"cookie: a=1^" ^
  --compressed`
	r, err := ParseCurl(cmd)
	if err != nil {
		t.Fatal(err)
	}
	if r.URL != "https://example.com/b.iso" || r.Headers["cookie"] != "a=1" {
		t.Fatalf("got %+v", r)
	}
}

func TestContentRange(t *testing.T) {
	s, e, total, ok := parseContentRange("bytes 100-199/1000")
	if !ok || s != 100 || e != 199 || total != 1000 {
		t.Fatal(s, e, total, ok)
	}
	if _, _, total, ok := parseContentRange("bytes */0"); !ok || total != 0 {
		t.Fatal("empty file range")
	}
}

func TestSanitize(t *testing.T) {
	cases := map[string]string{"../../etc/passwd": "passwd", "a:b?.txt": "a_b_.txt", "CON.txt": "_CON.txt", "  ": "download"}
	for in, want := range cases {
		if got := sanitizeFilename(in); got != want {
			t.Errorf("%q → %q, want %q", in, got, want)
		}
	}
}

// slowServer serves data with Range support; every 4th connection is slow.
func slowServer(t *testing.T, data []byte, flaky bool) *httptest.Server {
	var cnt atomic.Int64
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := cnt.Add(1)
		lim := NewLimiter(8 << 20)
		if n%4 == 0 {
			lim = NewLimiter(256 << 10)
		}
		cut := flaky && rand.IntN(3) == 0
		w.Header().Set("ETag", `"v1"`)
		http.ServeContent(&limitedWriter{w, lim, r, cut, 0}, r, "f.bin", time.Unix(0, 0), bytes.NewReader(data))
	}))
}

type limitedWriter struct {
	http.ResponseWriter
	l    *Limiter
	r    *http.Request
	cut  bool
	sent int
}

func (lw *limitedWriter) Write(p []byte) (int, error) {
	lw.l.Wait(lw.r.Context(), int64(len(p)))
	if lw.cut && lw.sent > 300<<10 {
		panic(http.ErrAbortHandler)
	}
	n, err := lw.ResponseWriter.Write(p)
	lw.sent += n
	return n, err
}

func runDownload(t *testing.T, o Options) *Download {
	t.Helper()
	m := NewManager("", false)
	d, err := m.Add(o)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		v := d.View(false)
		if v.Status == StatusDone || v.Status == StatusError {
			return d
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("timeout")
	return nil
}

func checkFile(t *testing.T, path string, data []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatal("downloaded bytes differ from source")
	}
}

func TestDownloadAdaptiveWithMirrorsAndChecksum(t *testing.T) {
	data := make([]byte, 24<<20)
	for i := range data {
		data[i] = byte(rand.IntN(256))
	}
	sum := sha256.Sum256(data)
	a, b := slowServer(t, data, false), slowServer(t, data, true)
	defer a.Close()
	defer b.Close()
	dir := t.TempDir()
	d := runDownload(t, Options{URLs: []string{a.URL + "/f.bin", b.URL + "/f.bin", "http://127.0.0.1:1/dead"},
		Dir: dir, Checksum: "sha256:" + hex.EncodeToString(sum[:])})
	v := d.View(false)
	if v.Status != StatusDone || v.Verify != "ok" {
		t.Fatalf("status %s err %q verify %q", v.Status, v.Error, v.Verify)
	}
	checkFile(t, filepath.Join(dir, "f.bin"), data)
	if v.PeakConns < 2 {
		t.Fatalf("expected parallel connections, got %d", v.PeakConns)
	}
}

func TestDownloadNoRanges(t *testing.T) {
	data := bytes.Repeat([]byte("glutton"), 300000)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(data) // no Content-Length, no ranges
	}))
	defer s.Close()
	dir := t.TempDir()
	d := runDownload(t, Options{URLs: []string{s.URL + "/plain.txt"}, Dir: dir})
	if v := d.View(false); v.Status != StatusDone {
		t.Fatalf("%s: %s", v.Status, v.Error)
	}
	checkFile(t, filepath.Join(dir, "plain.txt"), data)
}

func TestFileChangedMidDownload(t *testing.T) {
	data := make([]byte, 8<<20)
	var tag atomic.Value
	tag.Store(`"v1"`)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		etag := tag.Load().(string)
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-Range") != "" && r.Header.Get("If-Range") != etag {
			w.Write(data) // server ignores range: full 200
			return
		}
		http.ServeContent(&limitedWriter{w, NewLimiter(128 << 10), r, false, 0}, r, "", time.Time{}, bytes.NewReader(data))
	}))
	defer s.Close()
	m := NewManager("", false)
	d, _ := m.Add(Options{URLs: []string{s.URL + "/x.bin"}, Dir: t.TempDir()})
	time.Sleep(time.Second)
	tag.Store(`"v2"`)
	m.Pause(d.ID)
	m.Resume(d.ID)
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		v := d.View(false)
		if v.Status == StatusError {
			if !strings.Contains(v.Error, "changed") {
				t.Fatalf("unexpected error %q", v.Error)
			}
			return
		}
		if v.Status == StatusDone {
			t.Fatal("should have detected the changed file")
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("timeout")
}
