package engine

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func makeZip(t *testing.T, files map[string][]byte) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range files {
		w, _ := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
		w.Write(data)
	}
	zw.Close()
	return buf.Bytes()
}

func TestZipXray(t *testing.T) {
	small := []byte(strings.Repeat("hello glutton\n", 1000))
	big := randData(40 << 20)
	z := makeZip(t, map[string][]byte{"docs/readme.txt": small, "huge/blob.bin": big, "huge/other.bin": randData(20 << 20)})
	var servedA atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cw := &countW{ResponseWriter: w}
		http.ServeContent(cw, r, "archive.zip", time.Unix(0, 0), bytes.NewReader(z))
		servedA.Add(cw.n)
	}))
	defer srv.Close()
	m := NewManager("", false)
	l, err := m.ListZip(context.Background(), srv.URL+"/archive.zip", nil)
	if err != nil || len(l.Entries) != 3 {
		t.Fatalf("list: %v %+v", err, l)
	}
	t.Logf("listing used %d requests, %d bytes of a %d byte archive", l.Requests, l.Fetched, len(z))
	dir := t.TempDir()
	d, err := m.Add(Options{URLs: []string{srv.URL + "/archive.zip"}, ZipEntries: []string{"docs/readme.txt"}, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	v := waitDone(t, d)
	if v.Status != StatusDone {
		t.Fatal(v.Error)
	}
	got, err := os.ReadFile(filepath.Join(dir, "archive", "docs", "readme.txt"))
	if err != nil || !bytes.Equal(got, small) {
		t.Fatalf("extracted wrong: %v", err)
	}
	served := servedA.Load()
	if served > 4<<20 {
		t.Fatalf("fetched %d bytes for a 14 KB entry — should be tiny", served)
	}
	t.Logf("pulled one entry by transferring %d of %d bytes", served, len(z))
	d2, _ := m.Add(Options{URLs: []string{srv.URL + "/archive.zip"}, ZipEntries: []string{"huge/blob.bin"}, Dir: dir})
	if v := waitDone(t, d2); v.Status != StatusDone {
		t.Fatal(v.Error)
	}
	checkFile(t, filepath.Join(dir, "archive", "huge", "blob.bin"), big)
}

type countW struct {
	http.ResponseWriter
	n int64
}

func (c *countW) Write(p []byte) (int, error) {
	n, err := c.ResponseWriter.Write(p)
	c.n += int64(n)
	return n, err
}

func TestStreamSeek(t *testing.T) {
	data := randData(48 << 20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(&limitedWriter{w, NewLimiter(512 << 10), r, false, 0}, r, "movie.mp4", time.Unix(0, 0), bytes.NewReader(data))
	}))
	defer srv.Close()
	set := DefaultSettings()
	set.Greed = "polite" // few slow connections: seeking must jump the queue
	m := NewManager("", false)
	m.UpdateSettings(set)
	d, _ := m.Add(Options{URLs: []string{srv.URL + "/movie.mp4"}, Dir: t.TempDir()})
	time.Sleep(500 * time.Millisecond)
	st, err := m.Stream(d.ID, -1)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	rs, closeFn, err := st.Reader(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	off := int64(37 << 20)
	rs.Seek(off, io.SeekStart)
	buf := make([]byte, 256<<10)
	start := time.Now()
	if _, err := io.ReadFull(rs, buf); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf, data[off:off+int64(len(buf))]) {
		t.Fatal("streamed bytes differ")
	}
	t.Logf("seek to 37 MB answered in %.2fs (full file would need ~%.0fs at this speed)", time.Since(start).Seconds(), 48.0*2/8)
	if time.Since(start) > 8*time.Second {
		t.Fatal("seek wasn't prioritised")
	}
	m.Pause(d.ID)
}

func TestDedupReuse(t *testing.T) {
	data := randData(6 << 20)
	sum := sha256.Sum256(data)
	srv := serveBytes(data, nil)
	defer srv.Close()
	m := NewManager("", false)
	dir := t.TempDir()
	spec := "sha256:" + hex.EncodeToString(sum[:])
	d1, _ := m.Add(Options{URLs: []string{srv.URL + "/a.iso"}, Dir: dir, Checksum: spec})
	waitDone(t, d1)
	time.Sleep(300 * time.Millisecond) // hash index is written in the background
	d2, _ := m.Add(Options{URLs: []string{srv.URL + "/b.iso"}, Dir: dir, Checksum: spec})
	v := waitDone(t, d2)
	if v.Status != StatusDone || !hasEvent(v, "already have an identical file") {
		t.Fatalf("expected reuse: %s %v", v.Status, v.Events)
	}
	checkFile(t, filepath.Join(dir, "b.iso"), data)
}

func TestGrabAndPatterns(t *testing.T) {
	page := `<html><head><title>Index of /pub</title></head><body>
<a href="disk.iso">disk.iso</a> <a href="/files/song.mp3">A song</a> <a href="about.html">About</a>
<a href="magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&amp;dn=Thing">mag</a>
<img src="pics/cat.jpg"> <a href="#top">top</a></body></html>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/pub/" {
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, page)
			return
		}
		w.Header().Set("Content-Length", "1234")
	}))
	defer srv.Close()
	links, title, err := NewManager("", false).Grab(context.Background(), srv.URL+"/pub/")
	if err != nil || title != "Index of /pub" {
		t.Fatal(err, title)
	}
	cats := map[string]int{}
	for _, l := range links {
		cats[l.Category]++
	}
	if len(links) != 4 || cats["Disk images"] != 1 || cats["Audio"] != 1 || cats["Images"] != 1 || cats["Torrents"] != 1 {
		t.Fatalf("got %+v", links)
	}
	if got := ExpandPattern("http://x/img[01-03].jpg"); len(got) != 3 || got[0] != "http://x/img01.jpg" {
		t.Fatal(got)
	}
	if got := ExpandPattern("http://x/{a,b}/[1-2].bin"); len(got) != 4 {
		t.Fatal(got)
	}
}

func TestExtractTarGz(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "pkg.tar.gz")
	f, _ := os.Create(p)
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for _, name := range []string{"a/one.txt", "../../evil.txt", "two.txt"} {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: 3, Typeflag: tar.TypeReg})
		tw.Write([]byte("hey"))
	}
	tw.Close()
	gz.Close()
	f.Close()
	dest, n, err := extractArchive(p)
	if err != nil || n != 3 {
		t.Fatal(err, n)
	}
	if _, err := os.Stat(filepath.Join(dir, "evil.txt")); err == nil {
		t.Fatal("path traversal escaped the folder")
	}
	if _, err := os.Stat(filepath.Join(dest, "a", "one.txt")); err != nil {
		t.Fatal(err)
	}
}

// Looking a helper up while an install finishes (which forgets the cache)
// used to write into a cache that was just dropped: a crash.
func TestToolLookupWhileForgetting(t *testing.T) {
	m := NewManager(t.TempDir(), false)
	var wg sync.WaitGroup
	until := time.Now().Add(300 * time.Millisecond)
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for time.Now().Before(until) {
				if g == 0 {
					m.forgetToolCache()
					runtime.Gosched()
				} else {
					m.toolPath([]string{"ffmpeg", "yt-dlp", "deno"}[g-1])
				}
			}
		}(g)
	}
	wg.Wait()
}
