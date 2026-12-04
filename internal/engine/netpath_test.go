package engine

import (
	"bytes"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Two "networks" on the loopback device: each source address gets its own
// shared speed limit, like two separate internet connections.
func TestEatFromTwoNetworks(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs Linux, where all of 127.0.0.0/8 is local")
	}
	lo, err := net.InterfaceByName("lo")
	if err != nil {
		t.Skip("no loopback interface")
	}
	orig := listInterfaces
	listInterfaces = func() []*netPath {
		return []*netPath{
			{name: "lo", label: "Wi-Fi", index: lo.Index, v4: netip.MustParseAddr("127.0.0.2")},
			{name: "lo", label: "Phone", index: lo.Index, v4: netip.MustParseAddr("127.0.0.3")},
		}
	}
	defer func() { listInterfaces = orig }()

	data := make([]byte, 15<<20)
	for i := range data {
		data[i] = byte(rand.IntN(256))
	}
	lines := map[string]*Limiter{"127.0.0.2": NewLimiter(3 << 20), "127.0.0.3": NewLimiter(2 << 20)}
	var mu sync.Mutex
	served := map[string]*atomic.Int64{}
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		src, _, _ := net.SplitHostPort(r.RemoteAddr)
		line := lines[src]
		if line == nil {
			line = NewLimiter(1 << 20) // the system's own choice: shouldn't happen
		}
		mu.Lock()
		if served[src] == nil {
			served[src] = &atomic.Int64{}
		}
		n := served[src]
		mu.Unlock()
		w.Header().Set("ETag", `"v1"`)
		http.ServeContent(&countingWriter{&limitedWriter{w, line, r, false, 0}, n}, r, "f.bin", time.Unix(0, 0), bytes.NewReader(data))
	})}
	go srv.Serve(ln)
	defer srv.Close()
	_, port, _ := net.SplitHostPort(ln.Addr().String())

	m := NewManager("", false)
	s := m.Settings()
	s.Hunt, s.Networks = false, []string{"lo", "lo"}
	m.UpdateSettings(s)
	dir := t.TempDir()
	t0 := time.Now()
	d, err := m.Add(Options{URLs: []string{"http://127.0.0.1:" + port + "/f.bin"}, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	for time.Since(t0) < 30*time.Second {
		if st := d.View(false).Status; st == StatusDone || st == StatusError {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	took := time.Since(t0)
	v := d.View(true)
	if v.Status != StatusDone {
		t.Fatalf("status %s: %s", v.Status, v.Error)
	}
	checkFile(t, filepath.Join(dir, v.Filename), data)
	a, b := served["127.0.0.2"], served["127.0.0.3"]
	if a == nil || b == nil || served["127.0.0.1"] != nil {
		t.Fatalf("expected bytes over both networks and nothing else: %v", served)
	}
	t.Logf("15 MB in %s: %.1f MB over Wi-Fi (3 MB/s), %.1f MB over Phone (2 MB/s)", took.Round(100*time.Millisecond), float64(a.Load())/(1<<20), float64(b.Load())/(1<<20))
	// One network alone needs 5 s at best; together, 3 s.
	if took > 4200*time.Millisecond {
		t.Fatalf("took %s: the networks' speeds didn't add up", took)
	}
	if !said(d, "Eating from 2 networks") {
		t.Fatal("no event saying both networks are in use")
	}
}

type countingWriter struct {
	*limitedWriter
	n *atomic.Int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.limitedWriter.Write(p)
	c.n.Add(int64(n))
	return n, err
}
