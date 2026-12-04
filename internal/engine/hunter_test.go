package engine

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func randData(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(rand.IntN(256))
	}
	return b
}

func serveBytes(data []byte, extra func(w http.ResponseWriter, r *http.Request) bool) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if extra != nil && extra(w, r) {
			return
		}
		lim := NewLimiter(6 << 20)
		http.ServeContent(&limitedWriter{w, lim, r, false, 0}, r, "f.bin", time.Unix(0, 0), bytes.NewReader(data))
	}))
}

func waitDone(t *testing.T, d *Download) View {
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		v := d.View(true)
		if v.Status == StatusDone || v.Status == StatusError {
			return v
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("timeout")
	return View{}
}

func hasEvent(v View, sub string) bool {
	for _, e := range v.Events {
		if strings.Contains(e.M, sub) {
			return true
		}
	}
	return false
}

func TestDigestHeaderAndLinkMirrors(t *testing.T) {
	data := randData(12 << 20)
	sum := sha256.Sum256(data)
	b := serveBytes(data, nil)
	defer b.Close()
	a := serveBytes(data, func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Digest", "SHA-256="+base64.StdEncoding.EncodeToString(sum[:]))
		w.Header().Add("Link", "<"+b.URL+"/f.bin>; rel=duplicate; pri=1")
		return false
	})
	defer a.Close()
	dir := t.TempDir()
	d, _ := NewManager("", false).Add(Options{URLs: []string{a.URL + "/f.bin"}, Dir: dir})
	v := waitDone(t, d)
	if v.Status != StatusDone || v.Verify != "ok" {
		t.Fatalf("status=%s verify=%q err=%q", v.Status, v.Verify, v.Error)
	}
	if len(v.Mirrors) != 2 || !hasEvent(v, "Metalink/HTTP") || !hasEvent(v, "Digest header") {
		t.Fatalf("mirrors=%d events=%v", len(v.Mirrors), v.Events)
	}
	checkFile(t, filepath.Join(dir, "f.bin"), data)
}

func TestChecksumFileDiscovery(t *testing.T) {
	data := randData(3 << 20)
	sum := sha256.Sum256(data)
	srv := serveBytes(data, func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/SHA256SUMS") {
			fmt.Fprintf(w, "%s  other.iso\n%s *app-1.2.iso\n", strings.Repeat("ab", 32), hex.EncodeToString(sum[:]))
			return true
		}
		if !strings.HasSuffix(r.URL.Path, "/app-1.2.iso") {
			http.NotFound(w, r)
			return true
		}
		return false
	})
	defer srv.Close()
	d, _ := NewManager("", false).Add(Options{URLs: []string{srv.URL + "/releases/app-1.2.iso"}, Dir: t.TempDir()})
	v := waitDone(t, d)
	if v.Verify != "ok" || !hasEvent(v, "SHA256SUMS") {
		t.Fatalf("verify=%q events=%v", v.Verify, v.Events)
	}
}

func TestMetalinkSelfRepair(t *testing.T) {
	data := randData(8 << 20)
	const plen = 256 << 10
	var hashes []string
	for off := 0; off < len(data); off += plen {
		h := sha1.Sum(data[off:min(off+plen, len(data))])
		hashes = append(hashes, hex.EncodeToString(h[:]))
	}
	full := sha256.Sum256(data)
	bad := append([]byte(nil), data...)
	for i := 3 << 20; i < 3<<20+4096; i++ {
		bad[i] ^= 0xff // this mirror corrupts one region
	}
	good := serveBytes(data, nil)
	evil := serveBytes(bad, nil)
	defer good.Close()
	defer evil.Close()
	var pieces strings.Builder
	for _, h := range hashes {
		pieces.WriteString("<hash>" + h + "</hash>")
	}
	ml := fmt.Sprintf(`<?xml version="1.0"?><metalink xmlns="urn:ietf:params:xml:ns:metalink"><file name="disk.img"><size>%d</size>
<hash type="sha-256">%s</hash><pieces length="%d" type="sha-1">%s</pieces>
<url priority="1">%s/disk.img</url><url priority="2">%s/disk.img</url></file></metalink>`,
		len(data), hex.EncodeToString(full[:]), plen, pieces.String(), evil.URL, good.URL)
	dir := t.TempDir()
	d, err := NewManager("", false).Add(Options{Metalink: base64.StdEncoding.EncodeToString([]byte(ml)), Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	v := waitDone(t, d)
	t.Logf("repair events: %v", v.Events)
	if v.Status != StatusDone || v.Verify != "ok" {
		t.Fatalf("status=%s verify=%q err=%q", v.Status, v.Verify, v.Error)
	}
	checkFile(t, filepath.Join(dir, "disk.img"), data)
}

func TestMatchSumFile(t *testing.T) {
	h := strings.Repeat("0a", 32)
	if matchSumFile("SHA256 (x.iso) = "+h, "", []string{"x.iso"}) != "sha256:"+h {
		t.Fatal("bsd style")
	}
	if matchSumFile(h+"\n", "sha256", []string{"x.iso"}) != "sha256:"+h {
		t.Fatal("bare")
	}
}
