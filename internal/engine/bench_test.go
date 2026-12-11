package engine

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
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
		for {
			v := d.View(false)
			if allIn.IsZero() && v.Size > 0 && v.Done >= v.Size {
				allIn = time.Now()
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
		}
		os.RemoveAll(out)
	}
}
