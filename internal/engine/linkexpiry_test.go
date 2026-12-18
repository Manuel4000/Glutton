package engine

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestLinkExpiry(t *testing.T) {
	at := time.Date(2026, 12, 18, 1, 57, 0, 0, time.UTC)
	for raw, want := range map[string]time.Time{
		"https://x.r2.cloudflarestorage.com/f.zip?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Date=20261218T015700Z&X-Amz-Expires=60&X-Amz-Signature=ab": at.Add(time.Minute),
		"https://storage.googleapis.com/b/o?X-Goog-Date=20261218T015700Z&X-Goog-Expires=900&X-Goog-Signature=cd":                                    at.Add(15 * time.Minute),
		"https://d1.cloudfront.net/v.mp4?Expires=1797559020&Signature=x&Key-Pair-Id=K":                                                              time.Unix(1797559020, 0),
		"https://a.blob.core.windows.net/c/f?se=2026-12-18T02:57:00Z&sp=r&sig=zz":                                                                   at.Add(time.Hour),
		"https://example.com/file.zip":                              {},
		"https://example.com/f?X-Amz-Date=garbage&X-Amz-Expires=60": {},
		"https://example.com/f?expires=tomorrow":                    {},
		"https://cdn.example/f?expires=1797559020000":               time.Unix(1797559020, 0),
	} {
		if got := linkExpiry(raw); !got.Equal(want) {
			t.Errorf("linkExpiry(%s) = %v, want %v", raw, got, want)
		}
	}
}

// expiringServer serves data at rate per connection; after the first `allow`
// requests it refuses new ones with 403 (sig=old), as a signed link does when
// it expires. Responses already started keep streaming. sig=new always works.
func expiringServer(data []byte, rate int64, allow int32) (*httptest.Server, *atomic.Int32) {
	var n atomic.Int32
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("sig") != "new" && n.Add(1) > allow {
			w.WriteHeader(403)
			return
		}
		http.ServeContent(&limitedWriter{w, NewLimiter(rate), r, false, 0}, r, "f.bin", time.Unix(0, 0), bytes.NewReader(data))
	})), &n
}

// The link stops taking new connections part way: Glutton keeps the ones
// open, replaces and splits nothing more, and the open ones finish the file,
// pieces orphaned by refused connections included.
func TestExpiredLinkFinishesOnOpenConnections(t *testing.T) {
	data := randData(16 << 20)
	s, _ := expiringServer(data, 1<<20, 4)
	defer s.Close()
	dir := t.TempDir()
	d := runDownload(t, Options{URLs: []string{s.URL + "/f.bin?sig=old"}, Dir: dir, InitConns: 4, MaxConns: 16, NoHunt: true})
	v := d.View(true)
	shut := -1
	for i, e := range v.Events {
		if strings.Contains(e.M, "stopped taking new connections") {
			shut = i
		}
		if shut >= 0 && i > shut && (strings.Contains(e.M, "Replaced slow") || strings.Contains(e.M, "went silent")) {
			t.Fatalf("replaced a connection after the link shut: %s", e.M)
		}
	}
	for _, e := range v.Events {
		t.Log(e.K, e.M)
	}
	if shut < 0 {
		t.Fatal("never noticed the link stopped taking new connections")
	}
	if v.Status != StatusDone {
		t.Fatalf("%s: %s", v.Status, v.Error)
	}
	checkFile(t, filepath.Join(dir, "f.bin"), data)
	d.mu.Lock()
	carried := d.carried
	d.mu.Unlock()
	t.Logf("pieces finished by a neighbour: %d", carried)
}

// Dead from the start of a resume: a clear error, then a fresh link carries on.
func TestNewLinkCarriesOn(t *testing.T) {
	data := randData(12 << 20)
	s, _ := expiringServer(data, 2<<20, 2)
	defer s.Close()
	dir := t.TempDir()
	m := NewManager("", false)
	d, _ := m.Add(Options{URLs: []string{s.URL + "/f.bin?sig=old"}, Dir: dir, InitConns: 2, MaxConns: 2, NoHunt: true, Static: true})
	waitUntil(t, 10*time.Second, func() bool { return d.done.Load() > 2<<20 })
	m.Pause(d.ID)
	m.Resume(d.ID) // every new request is refused now, and nothing is streaming
	v := waitDone(t, d)
	if v.Status != StatusError || !strings.Contains(v.Error, "link expired") {
		t.Fatalf("expected the expired-link error, got %s %q", v.Status, v.Error)
	}
	if err := m.Relink(d.ID, s.URL+"/f.bin?sig=new"); err != nil {
		t.Fatal(err)
	}
	if v := waitDone(t, d); v.Status != StatusDone {
		t.Fatalf("%s: %s", v.Status, v.Error)
	}
	checkFile(t, filepath.Join(dir, "f.bin"), data)
	if !hasEvent(d.View(true), "New link from you") {
		t.Fatal("no note of the new link")
	}
}
