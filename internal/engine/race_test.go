package engine

import (
	"bytes"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// stallingWriter freezes the first connection that reaches the file's last
// 100 KB: the classic "99% and stuck" tail.
type stallingWriter struct {
	http.ResponseWriter
	r       *http.Request
	off     int64
	size    int64
	stalled *atomic.Bool
}

func (sw *stallingWriter) Write(p []byte) (int, error) {
	if sw.off+int64(len(p)) > sw.size-100<<10 && sw.stalled.CompareAndSwap(false, true) {
		select {
		case <-sw.r.Context().Done():
			return 0, sw.r.Context().Err()
		case <-time.After(15 * time.Second):
		}
	}
	time.Sleep(20 * time.Millisecond) // ~1.6 MB/s per connection
	n, err := sw.ResponseWriter.Write(p)
	sw.off += int64(n)
	return n, err
}

func TestTailRace(t *testing.T) {
	data := make([]byte, 16<<20)
	for i := range data {
		data[i] = byte(rand.IntN(256))
	}
	var stalled atomic.Bool
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var start int64
		if v := r.Header.Get("Range"); strings.HasPrefix(v, "bytes=") {
			start, _ = strconv.ParseInt(strings.SplitN(strings.TrimPrefix(v, "bytes="), "-", 2)[0], 10, 64)
		}
		w.Header().Set("ETag", `"v1"`)
		http.ServeContent(&stallingWriter{w, r, start, int64(len(data)), &stalled}, r, "f.bin", time.Unix(0, 0), bytes.NewReader(data))
	}))
	defer s.Close()
	dir := t.TempDir()
	t0 := time.Now()
	d := runDownload(t, Options{URLs: []string{s.URL + "/f.bin"}, Dir: dir})
	took := time.Since(t0)
	v := d.View(true)
	if v.Status != StatusDone {
		t.Fatalf("status %s: %s", v.Status, v.Error)
	}
	checkFile(t, filepath.Join(dir, v.Filename), data)
	if !stalled.Load() {
		t.Fatal("the stall never happened")
	}
	if v.Races < 1 || took > 8*time.Second {
		for _, e := range v.Events {
			t.Log(time.UnixMilli(e.T).Sub(t0).Round(time.Millisecond), e.K, e.M)
		}
		t.Fatalf("tail race didn't rescue the download: %d races won, took %s", v.Races, took)
	}
	t.Logf("done in %s with %d tail race(s) won", took.Round(time.Millisecond), v.Races)
}
