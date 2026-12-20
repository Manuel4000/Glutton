package engine

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const waitPage = `<!DOCTYPE html><html><head><title>
  Katfile - Free download: please wait &amp; try again</title></head><body>...</body></html>`

// A file host's link pasted without the browser's cookies: its page comes
// back, and Glutton says so instead of saving the page as the file.
func TestPageInsteadOfFile(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write([]byte(waitPage))
	}))
	defer s.Close()
	for _, c := range []struct {
		o    Options
		want string
	}{
		{Options{URLs: []string{s.URL + "/d/abc123/movie.mkv"}}, "start the download in your browser with the Glutton extension"},
		{Options{URLs: []string{s.URL + "/d/abc123"}, Filename: "archive.rar"}, "Glutton extension"},
		{Options{URLs: []string{s.URL + "/get/abc123"}, Headers: map[string]string{"Cookie": "xfss=1"}}, "even with your browser's cookies"},
	} {
		dir := t.TempDir()
		c.o.Dir, c.o.NoHunt = dir, true
		d := runDownload(t, c.o)
		v := d.View(false)
		if v.Status != StatusError || !strings.Contains(v.Error, "web page instead of the file") || !strings.Contains(v.Error, c.want) ||
			!strings.Contains(v.Error, `"Katfile - Free download: please wait & try again"`) {
			t.Fatalf("%v: %s %q", c.o.URLs, v.Status, v.Error)
		}
		if ents, _ := os.ReadDir(dir); len(ents) != 0 {
			t.Fatalf("left %s behind", ents[0].Name())
		}
	}
}

// A page asked for as a page still downloads.
func TestPageOnPurpose(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(waitPage))
	}))
	defer s.Close()
	dir := t.TempDir()
	d := runDownload(t, Options{URLs: []string{s.URL + "/about"}, Dir: dir, NoHunt: true})
	if v := d.View(false); v.Status != StatusDone {
		t.Fatalf("%s %s", v.Status, v.Error)
	}
}

// A file host that lets one connection stream at a time and answers any
// other with its "one download at a time" page (status 200): Glutton keeps
// the one, finishes on it, and remembers the host allows one.
func TestOneConnectionHost(t *testing.T) {
	data := randData(12 << 20)
	var open atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if open.Add(1) > 1 {
			open.Add(-1)
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte(`<html><title>You can download only one file at a time</title></html>`))
			return
		}
		defer open.Add(-1)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("ETag", `"v1"`)
		http.ServeContent(&limitedWriter{w, NewLimiter(4 << 20), r, false, 0}, r, "f.bin", time.Unix(0, 0), bytes.NewReader(data))
	}))
	defer s.Close()
	dir := t.TempDir()
	m := NewManager(t.TempDir(), false)
	d, _ := m.Add(Options{URLs: []string{s.URL + "/f.bin"}, Dir: dir, NoHunt: true})
	v := waitDone(t, d)
	if v.Status != StatusDone {
		for _, e := range d.View(true).Events {
			t.Log(e.K, e.M)
		}
		t.Fatalf("%s: %s", v.Status, v.Error)
	}
	checkFile(t, filepath.Join(dir, "f.bin"), data)
	if !hasEvent(d.View(true), "lets 1 stream at a time") {
		t.Fatal("didn't notice the host allows one connection")
	}
	d.mu.Lock()
	cap := d.connCap
	d.mu.Unlock()
	if cap != 1 {
		t.Fatalf("connection cap %d, want 1", cap)
	}
}

func TestWantsFile(t *testing.T) {
	for u, want := range map[string]bool{"https://x/a.zip": true, "https://x/a.rar?t=1": true, "https://x/d/abc": false,
		"https://x/index.php?id=4": false, "https://x/a.html": false, "https://x/": false, "https://x/v.mkv#t": true} {
		if wantsFile(u) != want {
			t.Errorf("wantsFile(%s) = %v", u, !want)
		}
	}
}
