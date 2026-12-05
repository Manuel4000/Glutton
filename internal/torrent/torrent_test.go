package torrent

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// miniTracker is a tiny HTTP tracker for tests.
func miniTracker() *httptest.Server {
	var mu sync.Mutex
	swarm := map[string]map[string]bool{}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		ih := q.Get("info_hash")
		port, _ := strconv.Atoi(q.Get("port"))
		mu.Lock()
		if swarm[ih] == nil {
			swarm[ih] = map[string]bool{}
		}
		swarm[ih][fmt.Sprintf("127.0.0.1:%d", port)] = true
		var compact []byte
		for a := range swarm[ih] {
			ap := netip.MustParseAddrPort(a)
			if int(ap.Port()) != port {
				compact = append(compact, ap.Addr().AsSlice()...)
				compact = binary.BigEndian.AppendUint16(compact, ap.Port())
			}
		}
		mu.Unlock()
		w.Write(Encode(map[string]any{"interval": int64(5), "peers": string(compact)}))
	}))
}

func testData(t *testing.T, dir string, size int) string {
	b := make([]byte, size)
	rand.Read(b)
	p := filepath.Join(dir, "payload.bin")
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func newTestClient(t *testing.T, enc string, dht bool, boot []string) *Client {
	c, err := NewClient(ClientConfig{NoTrackers: true, NoDHT: !dht, Bootstrap: boot, Encryption: enc})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

var lastSeed *Session // the most recent seed, for describing a failure

func seed(t *testing.T, ctx context.Context, c *Client, meta *Meta, dir string) {
	s, err := c.NewSession(meta, SessionConfig{Dir: dir, SeedRatio: 1e9})
	if err != nil {
		t.Fatal(err)
	}
	lastSeed = s
	go s.Run(ctx)
}

func leech(t *testing.T, ctx context.Context, c *Client, meta *Meta, dir string, events bool) *Session {
	cfg := SessionConfig{Dir: dir, MaxPeers: 50}
	if events {
		cfg.OnEvent = func(k, m string) { t.Logf("[%s] %s", k, m) }
	}
	s, err := c.NewSession(meta, cfg)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		st := s.Stats(0, true)
		seedSide := ""
		if lastSeed != nil {
			seedSide = lastSeed.peerStates()
		}
		t.Fatalf("timeout: phase=%s have=%d/%d peers=%d known=%d\n  downloader's peers:%s\n  seed's peers:%s", st.Phase, st.Have, st.Pieces, st.Peers, st.Known, s.peerStates(), seedSide)
	}
	return s
}

func sameFile(t *testing.T, a, b string) {
	x, _ := os.ReadFile(a)
	y, err := os.ReadFile(b)
	if err != nil || !bytes.Equal(x, y) {
		t.Fatalf("downloaded file differs (%v)", err)
	}
}

func TestSwarmMagnetTrackerEncryption(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	tr := miniTracker()
	defer tr.Close()
	src := t.TempDir()
	p := testData(t, src, 24<<20)
	raw, err := MakeTorrent(p, 256<<10, []string{tr.URL + "/announce"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := ParseTorrentFile(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, enc := range []string{"prefer", "require", "off"} {
		seed(t, ctx, newTestClient(t, enc, false, nil), meta, src)
	}
	time.Sleep(1500 * time.Millisecond)
	mag, err := ParseMagnet(meta.Magnet())
	if err != nil || mag.InfoHash != meta.InfoHash {
		t.Fatal("magnet roundtrip", err)
	}
	dst := t.TempDir()
	start := time.Now()
	s := leech(t, ctx, newTestClient(t, "prefer", false, nil), mag, dst, true)
	st := s.Stats(64, true)
	t.Logf("magnet download: %.2fs, peers=%d encrypted=%d wasted=%d", time.Since(start).Seconds(), st.Peers, st.Encrypted, st.Wasted)
	sameFile(t, p, filepath.Join(dst, "payload.bin"))
}

func TestSwarmDHTOnly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	boot := newTestClient(t, "prefer", true, []string{"127.0.0.1:1"})
	bootAddr := []string{fmt.Sprintf("127.0.0.1:%d", boot.Port)}
	src := t.TempDir()
	p := testData(t, src, 6<<20)
	raw, _ := MakeTorrent(p, 128<<10, nil, nil)
	meta, _ := ParseTorrentFile(raw)
	seed(t, ctx, newTestClient(t, "prefer", true, bootAddr), meta, src)
	time.Sleep(2 * time.Second)
	mag, _ := ParseMagnet(meta.Magnet())
	dst := t.TempDir()
	leech(t, ctx, newTestClient(t, "prefer", true, bootAddr), mag, dst, true)
	sameFile(t, p, filepath.Join(dst, "payload.bin"))
}

func TestWebseedOnly(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	src := t.TempDir()
	p := testData(t, src, 9<<20+12345)
	fs := httptest.NewServer(http.FileServer(http.Dir(src)))
	defer fs.Close()
	raw, _ := MakeTorrent(p, 512<<10, nil, []string{fs.URL + "/"})
	meta, _ := ParseTorrentFile(raw)
	dst := t.TempDir()
	leech(t, ctx, newTestClient(t, "prefer", false, nil), meta, dst, true)
	sameFile(t, p, filepath.Join(dst, "payload.bin"))
}

func TestBencodeInfoSpan(t *testing.T) {
	raw := []byte("d8:announce3:abc4:infod4:name1:a6:lengthi1e12:piece lengthi16384e6:pieces20:aaaaaaaaaaaaaaaaaaaaee")
	_, info, err := decodeWithInfo(raw)
	if err != nil || string(info) != "d4:name1:a6:lengthi1e12:piece lengthi16384e6:pieces20:aaaaaaaaaaaaaaaaaaaae" {
		t.Fatalf("%q %v", info, err)
	}
	if _, err := ParseMagnet("magnet:?xt=urn:btih:CJ4WC3DEPBPXDU2CB7L3CGVQJLE3GF4V&dn=x"); err != nil {
		t.Fatal("base32 magnet", err)
	}
}

func TestLSDLocalDiscovery(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	src := t.TempDir()
	p := testData(t, src, 4<<20)
	raw, _ := MakeTorrent(p, 128<<10, nil, nil) // no trackers, no DHT: LAN discovery only
	meta, _ := ParseTorrentFile(raw)
	a, _ := NewClient(ClientConfig{NoTrackers: true, NoDHT: true})
	defer a.Close()
	time.Sleep(300 * time.Millisecond)
	if st := a.LSDStatus(); st != "listening" {
		t.Skip("multicast unavailable here:", st)
	}
	seed(t, ctx, a, meta, src)
	b, _ := NewClient(ClientConfig{NoTrackers: true, NoDHT: true})
	defer b.Close()
	dst := t.TempDir()
	leech(t, ctx, b, meta, dst, true)
	sameFile(t, p, filepath.Join(dst, "payload.bin"))
}

// A peer that connects while the seed is still checking its files must hear
// about every piece the check finds, not just the ones found before it came.
func TestPeerArrivesDuringCheck(t *testing.T) {
	checkPause = 300 * time.Millisecond // 32 pieces: the seed's check takes about 10 seconds
	defer func() { checkPause = 0 }()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	src := t.TempDir()
	p := testData(t, src, 4<<20)
	raw, _ := MakeTorrent(p, 128<<10, nil, nil)
	meta, _ := ParseTorrentFile(raw)
	// The downloader is listening first, so it hears the seed's announcement,
	// which comes right before the seed starts checking its files.
	b, _ := NewClient(ClientConfig{NoTrackers: true, NoDHT: true})
	defer b.Close()
	time.Sleep(300 * time.Millisecond)
	if st := b.LSDStatus(); st != "listening" {
		t.Skip("multicast unavailable here:", st)
	}
	dst := t.TempDir()
	ls, err := b.NewSession(meta, SessionConfig{Dir: dst, MaxPeers: 50})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- ls.Run(ctx) }()
	time.Sleep(500 * time.Millisecond)
	a, _ := NewClient(ClientConfig{NoTrackers: true, NoDHT: true})
	defer a.Close()
	seed(t, ctx, a, meta, src)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		st := ls.Stats(0, true)
		t.Fatalf("stuck at %d/%d pieces: the seed never announced the pieces its check found after we connected\n  downloader's peers:%s",
			st.Have, st.Pieces, ls.peerStates())
	}
	sameFile(t, p, filepath.Join(dst, "payload.bin"))
}

func TestSelectFiles(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	src := t.TempDir()
	os.MkdirAll(filepath.Join(src, "pack", "sub"), 0o755)
	sizes := map[string]int{"a.bin": 3<<20 + 1234, "sub/b.mkv": 5<<20 + 77, "c.txt": 2 << 20}
	order := []string{"a.bin", "sub/b.mkv", "c.txt"}
	var all []byte
	var files []any
	for _, n := range order {
		b := make([]byte, sizes[n])
		rand.Read(b)
		os.WriteFile(filepath.Join(src, "pack", n), b, 0o644)
		all = append(all, b...)
		var path []any
		for _, c := range strings.Split(n, "/") {
			path = append(path, c)
		}
		files = append(files, map[string]any{"length": int64(len(b)), "path": path})
	}
	const pl = 256 << 10
	var pieces []byte
	for off := 0; off < len(all); off += pl {
		h := sha1.Sum(all[off:min(off+pl, len(all))])
		pieces = append(pieces, h[:]...)
	}
	tr := miniTracker()
	defer tr.Close()
	raw := Encode(map[string]any{"announce": tr.URL + "/announce", "info": map[string]any{"name": "pack", "piece length": int64(pl), "pieces": string(pieces), "files": files}})
	meta, err := ParseTorrentFile(raw)
	if err != nil {
		t.Fatal(err)
	}
	seed(t, ctx, newTestClient(t, "prefer", false, nil), meta, src)
	time.Sleep(time.Second)
	dst := t.TempDir()
	c := newTestClient(t, "prefer", false, nil)
	s, err := c.NewSession(meta, SessionConfig{Dir: dst, Files: []int{1}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Run(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(dst, "pack", "sub", "b.mkv"))
	want, _ := os.ReadFile(filepath.Join(src, "pack", "sub", "b.mkv"))
	if !bytes.Equal(got, want) {
		t.Fatal("selected file differs")
	}
	if fi, err := os.Stat(filepath.Join(dst, "pack", "c.txt")); err == nil && fi.Size() >= int64(sizes["c.txt"]) {
		t.Fatal("unselected file was fully created")
	}
	st := s.Stats(0, true)
	t.Logf("downloaded %s for a %s selection out of %s", human(st.Downloaded), human(st.Size), human(st.Total))
	if st.Downloaded > st.Size+2*pl+st.Wasted {
		t.Fatal("downloaded far more than the selection")
	}
}
