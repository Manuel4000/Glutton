package engine

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestTLSSessionsAreShared(t *testing.T) {
	data := make([]byte, 24<<20)
	var full, resumed atomic.Int64
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"v1"`)
		lw := &limitedWriter{w, NewLimiter(1 << 20), r, false, 0}
		http.ServeContent(lw, r, "f.bin", time.Unix(0, 0), bytes.NewReader(data))
	}))
	s.TLS = &tls.Config{VerifyConnection: func(cs tls.ConnectionState) error {
		if cs.DidResume {
			resumed.Add(1)
		} else {
			full.Add(1)
		}
		return nil
	}}
	s.StartTLS()
	defer s.Close()

	m := NewManager("", false)
	st := m.Settings()
	st.Hunt = false
	m.UpdateSettings(st)
	pool := x509.NewCertPool()
	pool.AddCert(s.Certificate())
	m.client.Transport.(*http.Transport).TLSClientConfig.RootCAs = pool

	dir := t.TempDir()
	d, err := m.Add(Options{URLs: []string{s.URL + "/f.bin"}, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1500 && d.View(false).Status != StatusDone && d.View(false).Status != StatusError; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	v := d.View(true)
	if v.Status != StatusDone {
		t.Fatalf("status %s: %s", v.Status, v.Error)
	}
	checkFile(t, filepath.Join(dir, v.Filename), data)
	t.Logf("server saw %d full and %d resumed handshakes; Glutton counted %d and %d", full.Load(), resumed.Load(), v.TLSFull, v.TLSResumed)
	if resumed.Load() == 0 || v.TLSResumed != resumed.Load() || v.TLSFull != full.Load() {
		t.Fatal("connections didn't share a TLS session, or the counts are off")
	}
}
