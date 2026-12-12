package engine

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"testing"
	"time"
)

// BenchmarkLoopback: how fast Glutton goes when nothing but itself is in the
// way (an unlimited server on this machine, files written to RAM if
// GLUTTON_BENCH_DIR points there). go test -run '^$' -bench Loopback -benchtime 3x
func BenchmarkLoopback(b *testing.B) {
	const size = 512 << 20
	data := bytes.Repeat([]byte("0123456789abcdef"), size/16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "big.bin", time.Unix(0, 0), bytes.NewReader(data))
	}))
	defer srv.Close()
	dir := os.Getenv("GLUTTON_BENCH_DIR")
	b.SetBytes(size)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out := dir
		if out == "" {
			out = b.TempDir()
		} else {
			out, _ = os.MkdirTemp(dir, "bench")
		}
		m := NewManager(b.TempDir(), false)
		d, err := m.Add(Options{URLs: []string{srv.URL + "/big.bin"}, Dir: out, NoHunt: true})
		if err != nil {
			b.Fatal(err)
		}
		var allIn time.Time // when the last byte arrived
		dumped := false
		for {
			v := d.View(false)
			if allIn.IsZero() && v.Size > 0 && v.Done >= v.Size {
				allIn = time.Now()
			}
			if os.Getenv("GLUTTON_BENCH_TRACE") != "" && !allIn.IsZero() && !dumped && time.Since(allIn) > time.Second {
				dumped = true // slow to finish: show where everything is
				buf := make([]byte, 1<<20)
				b.Logf("status %s, %v after the last byte:\n%s", v.Status, time.Since(allIn), buf[:runtime.Stack(buf, true)])
			}
			if st := v.Status; st == StatusDone || st == StatusError {
				if !allIn.IsZero() {
					b.ReportMetric(float64(time.Since(allIn).Milliseconds()), "ms-after-last-byte")
				}
				if st == StatusError {
					b.Fatal(d.View(false).Error)
				}
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if i == b.N-1 {
			v := d.View(true)
			b.ReportMetric(float64(v.PeakConns), "peak-conns")
			if os.Getenv("GLUTTON_BENCH_TRACE") != "" {
				for _, e := range v.Events {
					b.Logf("%d %s %s", e.T, e.K, e.M)
				}
			}
		}
		os.RemoveAll(out)
	}
}

// BenchmarkPause: how long pausing takes in the middle of a fast download
// (it flushes what's been written, so the saved progress is exact).
func BenchmarkPause(b *testing.B) {
	const size = 1 << 30
	data := bytes.Repeat([]byte("0123456789abcdef"), size/16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "big.bin", time.Unix(0, 0), bytes.NewReader(data))
	}))
	defer srv.Close()
	for i := 0; i < b.N; i++ {
		m := NewManager(b.TempDir(), false)
		d, err := m.Add(Options{URLs: []string{srv.URL + "/big.bin"}, Dir: b.TempDir(), NoHunt: true})
		if err != nil {
			b.Fatal(err)
		}
		for d.done.Load() < size/3 {
			time.Sleep(time.Millisecond)
		}
		t0 := time.Now()
		m.Pause(d.ID)
		b.ReportMetric(float64(time.Since(t0).Milliseconds()), "ms-to-pause")
		b.ReportMetric(float64(d.done.Load()>>20), "MB-in")
	}
}

// BenchmarkGigabit: 1 GB from a server sending about 100 MB/s in all (a
// gigabit line): long enough that Glutton flushes along the way.
func BenchmarkGigabit(b *testing.B) {
	const size = 1 << 30
	data := bytes.Repeat([]byte("0123456789abcdef"), size/16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(&limitedWriter{w, gigabit, r, false, 0}, r, "big.bin", time.Unix(0, 0), bytes.NewReader(data))
	}))
	defer srv.Close()
	b.SetBytes(size)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m := NewManager(b.TempDir(), false)
		d, err := m.Add(Options{URLs: []string{srv.URL + "/big.bin"}, Dir: b.TempDir(), NoHunt: true})
		if err != nil {
			b.Fatal(err)
		}
		for {
			if st := d.View(false).Status; st == StatusDone || st == StatusError {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

var gigabit = NewLimiter(100 << 20)
