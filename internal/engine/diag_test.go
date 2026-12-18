package engine

import (
	"os"
	"testing"
)

// noFlush keeps a test about the network from measuring the disk: on a slow
// CI disk, Windows holds writes while a file is flushed, which dents the
// speed samples these tests compare.
func noFlush(t *testing.T) {
	h := func(*Download, *os.File) error { return nil }
	testSync.Store(&h)
	t.Cleanup(func() { testSync.Store(nil) })
}

func diagEvents(d *Download) []string {
	var out []string
	for _, e := range d.View(true).Events {
		if e.K == "diag" {
			out = append(out, e.M)
		}
	}
	return out
}

func TestDiagnosePerConnectionCap(t *testing.T) {
	noFlush(t)
	data := make([]byte, 64<<20)
	s := lineServer(NewLimiter(0), 512<<10, map[string][]byte{"f": data}) // 512 KB/s per connection, no total limit
	defer s.Close()
	d := runDownload(t, Options{URLs: []string{s.URL + "/f"}, Dir: t.TempDir()})
	ev := diagEvents(d)
	for _, m := range ev {
		t.Log(m)
	}
	if len(ev) == 0 || !said(d, "per-connection cap") || d.View(true).Limit == "" {
		t.Fatal("didn't diagnose a per-connection cap")
	}
}

func TestDiagnoseTotalCap(t *testing.T) {
	noFlush(t)
	data := make([]byte, 48<<20)
	s := lineServer(NewLimiter(6<<20), 4<<20, map[string][]byte{"f": data}) // 6 MB/s in total, whatever the connections
	defer s.Close()
	d := runDownload(t, Options{URLs: []string{s.URL + "/f"}, Dir: t.TempDir()})
	for _, m := range diagEvents(d) {
		t.Log(m)
	}
	if !said(d, "the total is capped") {
		for _, e := range d.View(true).Events {
			t.Log(e.K, e.M)
		}
		t.Fatal("didn't diagnose a cap on the total")
	}
}
