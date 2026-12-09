package engine

import (
	"bytes"
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// limitServer serves data at perConn bytes/s per connection, refusing with 429
// when more than maxConn requests are open at once (0 = no limit) or when they
// arrive faster than one per every (with bursts of burst; 0 = no limit).
// refuseFirst refuses that many requests before serving any.
func limitServer(data []byte, perConn int64, maxConn, burst int, every time.Duration, refuseFirst int) (*httptest.Server, *atomic.Int64) {
	var active, refused atomic.Int64
	var mu sync.Mutex
	tokens, filled := float64(burst), time.Now()
	var first atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := active.Add(1)
		defer active.Add(-1)
		no := func() { refused.Add(1); http.Error(w, "slow down", http.StatusTooManyRequests) }
		if first.Add(1) <= int64(refuseFirst) {
			no()
			return
		}
		if maxConn > 0 && n > int64(maxConn) {
			no()
			return
		}
		if burst > 0 {
			mu.Lock()
			now := time.Now()
			tokens = min(float64(burst), tokens+now.Sub(filled).Seconds()/every.Seconds())
			filled = now
			ok := tokens >= 1
			if ok {
				tokens--
			}
			mu.Unlock()
			if !ok {
				no()
				return
			}
		}
		http.ServeContent(&limitedWriter{w, NewLimiter(perConn), r, false, 0}, r, "f.bin", time.Unix(0, 0), bytes.NewReader(data))
	}))
	return srv, &refused
}

func checkSame(t *testing.T, d *Download, data []byte) {
	t.Helper()
	v := d.View(true)
	if v.Status != StatusDone {
		t.Fatalf("status %s: %s", v.Status, v.Error)
	}
	got, err := os.ReadFile(filepath.Join(d.dir, d.filename))
	if err != nil || sha256.Sum256(got) != sha256.Sum256(data) {
		t.Fatalf("file differs: %v", err)
	}
}

// A server that limits connections at once: Glutton cuts down to it quickly.
func TestConnectionLimitFound(t *testing.T) {
	data := randData(64 << 20)
	srv, refused := limitServer(data, 2<<20, 6, 0, 0, 0)
	defer srv.Close()
	start := time.Now()
	d := runDownload(t, Options{URLs: []string{srv.URL + "/f.bin"}, Dir: t.TempDir()})
	checkSame(t, d, data)
	el := time.Since(start)
	t.Logf("%.1fs (6 connections at 2 MB/s would take 5.3s), refused %d, peak %d streaming", el.Seconds(), refused.Load(), d.peakServing)
	if !said(d, "capping at") {
		t.Error("never capped")
	}
	if d.peakServing > 6 || d.peakServing < 5 {
		t.Errorf("peak streaming %d, want 5–6", d.peakServing)
	}
	if el > 9*time.Second {
		t.Errorf("took %s", el)
	}
}

// A server that allows so many requests per window, however many are open:
// connections finishing their pieces get refused new ones, one after another.
// That used to talk Glutton down to a single connection ("capping at 1").
func TestRequestLimitKeepsConnections(t *testing.T) {
	data := randData(48 << 20)
	srv, refused := limitServer(data, 1<<20, 0, 12, 2*time.Second/12, 0)
	defer srv.Close()
	d := runDownload(t, Options{URLs: []string{srv.URL + "/f.bin"}, Dir: t.TempDir()})
	checkSame(t, d, data)
	for _, e := range d.View(true).Events {
		if e.K == "throttle" {
			t.Log(e.M)
		}
	}
	for _, low := range []string{"capping at 1 ", "capping at 2 ", "capping at 3 "} {
		if said(d, strings.TrimSpace(low)+"\n") || saidExact(d, strings.TrimSpace(low)) {
			t.Errorf("talked itself down: %q", low)
		}
	}
	if d.peakServing < 8 {
		t.Errorf("only %d connections streamed at once; the server allows any number", d.peakServing)
	}
	t.Logf("refused %d, peak %d streaming", refused.Load(), d.peakServing)
}

func saidExact(d *Download, suffix string) bool {
	for _, e := range d.View(true).Events {
		if strings.HasSuffix(e.M, suffix) {
			return true
		}
	}
	return false
}

// Refused on the very first request (right after another download from the
// same server, say): wait and ask again rather than fail.
func TestFirstRequestRefused(t *testing.T) {
	data := randData(4 << 20)
	srv, _ := limitServer(data, 0, 0, 0, 0, 2)
	defer srv.Close()
	d := runDownload(t, Options{URLs: []string{srv.URL + "/f.bin"}, Dir: t.TempDir()})
	checkSame(t, d, data)
	if !said(d, "asking again") {
		t.Error("no word about waiting")
	}
}

// A server that caps the total and refuses bursts of requests (like a file
// host's free tier): the diagnosis still says the total is capped.
func TestDiagnoseTotalCapWhileThrottled(t *testing.T) {
	data := randData(40 << 20)
	total := NewLimiter(3 << 20)
	var mu sync.Mutex
	tokens, filled := 4.0, time.Now()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		now := time.Now()
		tokens = min(4, tokens+now.Sub(filled).Seconds()/0.4)
		filled = now
		ok := tokens >= 1
		if ok {
			tokens--
		}
		mu.Unlock()
		if !ok {
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		http.ServeContent(&limitedWriter{w, total, r, false, 0}, r, "f.bin", time.Unix(0, 0), bytes.NewReader(data))
	}))
	defer srv.Close()
	d := runDownload(t, Options{URLs: []string{srv.URL + "/f.bin"}, Dir: t.TempDir()})
	checkSame(t, d, data)
	for _, e := range d.View(true).Events {
		if e.K == "diag" || e.K == "throttle" {
			t.Log(e.M)
		}
	}
	if !said(d, "total is capped") {
		t.Error("no diagnosis while the server was refusing requests")
		d.mu.Lock()
		for _, s := range d.diag.samples {
			t.Logf("sample %s n=%d total=%s med=%s", s.at.Format("05.0"), s.n, HumanBytes(s.total), HumanBytes(s.med))
		}
		d.mu.Unlock()
	}
}

// A stall on the network right as connections are added must not be blamed on
// the connection count ("more connections stopped helping, -100%").
func TestStallNotBlamedOnConnections(t *testing.T) {
	data := randData(48 << 20)
	start := time.Now()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lw := &stallWriter{w: w, start: start}
		http.ServeContent(&limitedWriter{lw, NewLimiter(1 << 20), r, false, 0}, r, "f.bin", time.Unix(0, 0), bytes.NewReader(data))
	}))
	defer srv.Close()
	d := runDownload(t, Options{URLs: []string{srv.URL + "/f.bin"}, Dir: t.TempDir()})
	checkSame(t, d, data)
	for _, e := range d.View(true).Events {
		if e.K == "ramp" {
			t.Log(e.M)
		}
	}
	if said(d, "stopped helping (-9") || said(d, "stopped helping (-10") {
		t.Error("blamed the stall on the connection count")
	}
	if !said(d, "a stall on the network") {
		t.Error("didn't recognise the stall")
	}
}

// stallWriter stops all writing between 1.6 s and 3.2 s after start, on every connection.
type stallWriter struct {
	w     http.ResponseWriter
	start time.Time
}

func (s *stallWriter) Header() http.Header { return s.w.Header() }
func (s *stallWriter) WriteHeader(c int)   { s.w.WriteHeader(c) }
func (s *stallWriter) Write(p []byte) (int, error) {
	if el := time.Since(s.start); el > 1600*time.Millisecond && el < 3200*time.Millisecond {
		time.Sleep(3200*time.Millisecond - el)
	}
	return s.w.Write(p)
}
