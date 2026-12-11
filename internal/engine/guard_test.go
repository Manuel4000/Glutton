package engine

import (
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A bug in one download's connection stops that download with an error; the
// others carry on, and so does the program.
func TestBugStopsOneDownloadNotAll(t *testing.T) {
	data := randData(8 << 20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "f.bin", time.Unix(0, 0), strings.NewReader(string(data)))
	}))
	defer srv.Close()
	pick := func(d *Download) bool { return strings.Contains(d.opts.URLs[0], "/boom") }
	testPanicWorker.Store(&pick)
	defer testPanicWorker.Store(nil)

	m := NewManager(t.TempDir(), false)
	dir := t.TempDir()
	bad, err := m.Add(Options{URLs: []string{srv.URL + "/boom.bin"}, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	good, err := m.Add(Options{URLs: []string{srv.URL + "/fine.bin"}, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		b, g := bad.View(false).Status, good.View(false).Status
		if (b == StatusError || b == StatusDone) && (g == StatusError || g == StatusDone) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if v := bad.View(true); v.Status != StatusError || !strings.Contains(v.Error, "bug") {
		t.Fatalf("the download that hit the bug: %s %q", v.Status, v.Error)
	}
	if v := good.View(false); v.Status != StatusDone {
		t.Fatalf("the other download: %s %q", v.Status, v.Error)
	}
	got, err := os.ReadFile(filepath.Join(dir, good.View(false).Filename))
	if err != nil || sha256.Sum256(got) != sha256.Sum256(data) {
		t.Fatalf("the other download's file differs: %v", err)
	}
}
