package engine

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// lineServer serves files through one shared limiter, like a home connection:
// every connection to it competes for the same bytes per second.
func lineServer(line *Limiter, perConn int64, files map[string][]byte) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, ok := files[strings.TrimPrefix(r.URL.Path, "/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		lw := &limitedWriter{w, NewLimiter(perConn), r, false, 0}
		http.ServeContent(&sharedWriter{lw, line, r}, r, "f.bin", time.Unix(0, 0), bytes.NewReader(data))
	}))
}

type sharedWriter struct {
	*limitedWriter
	line *Limiter
	r    *http.Request
}

func (sw *sharedWriter) Write(p []byte) (int, error) {
	sw.line.Wait(sw.r.Context(), int64(len(p)))
	return sw.limitedWriter.Write(p)
}

func runPair(t *testing.T, a, b string) (*Download, *Download, time.Duration, time.Duration) {
	t.Helper()
	w, tr := shareWarmup, shareTrial
	shareWarmup, shareTrial = time.Second, 3*time.Second
	t.Cleanup(func() { shareWarmup, shareTrial = w, tr })
	m := NewManager("", false)
	m.UpdateSettings(func() Settings { s := m.Settings(); s.Hunt = false; return s }())
	dir := t.TempDir()
	t0 := time.Now()
	da, err := m.Add(Options{URLs: []string{a}, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	db, err := m.Add(Options{URLs: []string{b}, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	var ta, tb time.Duration
	for time.Since(t0) < 60*time.Second && (ta == 0 || tb == 0) {
		if ta == 0 && da.View(false).Status == StatusDone {
			ta = time.Since(t0)
		}
		if tb == 0 && db.View(false).Status == StatusDone {
			tb = time.Since(t0)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if ta == 0 || tb == 0 {
		t.Fatal("timeout")
	}
	return da, db, ta, tb
}

func said(d *Download, s string) bool {
	for _, e := range d.View(true).Events {
		if strings.Contains(e.M, s) {
			return true
		}
	}
	return false
}

func TestShortestFirstOnSharedLine(t *testing.T) {
	big, small := make([]byte, 48<<20), make([]byte, 32<<20)
	s := lineServer(NewLimiter(8<<20), 1<<20, map[string][]byte{"big": big, "small": small})
	defer s.Close()
	da, db, ta, tb := runPair(t, s.URL+"/big", s.URL+"/small")
	if !said(db, "Shortest first") || !said(da, "Lending bandwidth") {
		for _, x := range []*Download{db, da} {
			for _, e := range x.View(true).Events {
				if e.K == "share" || e.K == "ramp" || e.K == "done" {
					t.Log(x.View(false).Filename, time.UnixMilli(e.T).Format("05.000"), e.K, e.M)
				}
			}
		}
		t.Fatal("the shorter download wasn't given the line")
	}
	// Sharing equally, 32 MB at ~4 MB/s lands at ~8 s; first in line, ~6 s.
	t.Logf("small done at %s, big at %s", tb.Round(100*time.Millisecond), ta.Round(100*time.Millisecond))
	if tb > ta || tb > 7*time.Second {
		t.Fatalf("small finished at %s (big at %s): no faster than sharing", tb, ta)
	}
}

func TestShortestFirstBacksOffWithSeparateLines(t *testing.T) {
	big, small := make([]byte, 40<<20), make([]byte, 28<<20)
	a := lineServer(NewLimiter(4<<20), 1<<20, map[string][]byte{"big": big})
	b := lineServer(NewLimiter(4<<20), 1<<20, map[string][]byte{"small": small})
	defer a.Close()
	defer b.Close()
	da, db, _, _ := runPair(t, a.URL+"/big", b.URL+"/small")
	if !said(db, "no gain") || !said(da, "Back to full appetite") {
		for _, e := range db.View(true).Events {
			t.Log("small:", e.K, e.M)
		}
		t.Fatal("expected a failed trial and everything back to full speed")
	}
}
