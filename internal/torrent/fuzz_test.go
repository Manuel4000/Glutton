package torrent

// Fuzz tests for everything a stranger can send this client: .torrent files,
// metadata from peers, magnet links, handshakes, peer messages, DHT packets,
// tracker peer lists and local discovery announcements. Each must be refused
// cleanly, never crash, and never yield an unsafe file path.
//
//	go test -run '^$' -fuzz FuzzPeerMessages -fuzztime 60s ./internal/torrent

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func FuzzBencode(f *testing.F) {
	for _, s := range []string{"d3:foo3:bare", "li1ei-2ee", "i0e", "0:", "d4:infod6:lengthi1eee", "le", "de", "i-0e", "i03e", "d1:b0:1:a0:e", strings.Repeat("l", 70) + strings.Repeat("e", 70), "9999999999999999999:x"} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		v, n, err := DecodePrefix(b)
		if err != nil {
			return
		}
		if n < 0 || n > len(b) {
			t.Fatalf("used %d of %d bytes", n, len(b))
		}
		enc := Encode(v)
		v2, err := Decode(enc)
		if err != nil {
			t.Fatalf("re-encoded form doesn't decode: %v", err)
		}
		if !bytes.Equal(Encode(v2), enc) {
			t.Fatalf("encoding isn't stable")
		}
	})
}

// checkComponent: one part of a path as it will be created on disk.
func checkComponent(t *testing.T, c string) {
	t.Helper()
	if c == "" || c == "." || c == ".." {
		t.Fatalf("unsafe path part %q", c)
	}
	if strings.ContainsAny(c, "/\\:*?\"<>|") || strings.IndexFunc(c, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
		t.Fatalf("path part %q has a separator or a character Windows refuses", c)
	}
	if !utf8.ValidString(c) {
		t.Fatalf("path part %q isn't valid UTF-8", c)
	}
	if strings.HasSuffix(c, ".") || strings.HasSuffix(c, " ") || strings.HasPrefix(c, " ") {
		t.Fatalf("path part %q: Windows drops trailing dots and spaces, so it would name something else", c)
	}
	if len(c) > 255 {
		t.Fatalf("path part of %d bytes is longer than file systems allow", len(c))
	}
	if WindowsReserved(c) {
		t.Fatalf("path part %q is a device name on Windows", c)
	}
}

func checkInfo(t *testing.T, in *Info) {
	t.Helper()
	checkComponent(t, in.Name)
	var off int64
	for _, f := range in.Files {
		if f.Length < 0 || f.Offset != off {
			t.Fatalf("file %v: length %d at offset %d, want offset %d", f.Path, f.Length, f.Offset, off)
		}
		off += f.Length
		if off < 0 {
			t.Fatalf("total size overflowed")
		}
		if len(f.Path) == 0 {
			t.Fatalf("file without a path")
		}
		for _, c := range f.Path {
			checkComponent(t, c)
		}
	}
	if off != in.Total {
		t.Fatalf("files add up to %d, total says %d", off, in.Total)
	}
	if want := (in.Total + in.PieceLength - 1) / in.PieceLength; int64(in.NumPieces()) != want && in.Total > 0 {
		t.Fatalf("%d pieces for %d bytes in pieces of %d", in.NumPieces(), in.Total, in.PieceLength)
	}
}

func fuzzTorrents(f *testing.F) [][]byte {
	dir := f.TempDir()
	p := filepath.Join(dir, "payload.bin")
	os.WriteFile(p, bytes.Repeat([]byte("glutton"), 9000), 0o644)
	one, _ := MakeTorrent(p, 16<<10, []string{"http://tracker.example/announce"}, nil)
	pieces := strings.Repeat("x", 40)
	multi := Encode(map[string]any{"announce": "udp://t.example:80", "info": map[string]any{
		"name": "album", "piece length": int64(32768), "pieces": pieces,
		"files": []any{
			map[string]any{"length": int64(30000), "path": []any{"disc 1", "01 intro.flac"}},
			map[string]any{"length": int64(20000), "path": []any{"cover.jpg"}},
		}}})
	evil := Encode(map[string]any{"info": map[string]any{
		"name": "..", "piece length": int64(16384), "pieces": strings.Repeat("y", 20),
		"files": []any{
			map[string]any{"length": int64(10), "path": []any{"..", "..", "etc", "passwd"}},
			map[string]any{"length": int64(10), "path": []any{"CON"}},
			map[string]any{"length": int64(10), "path": []any{"notes.txt. "}},
			map[string]any{"length": int64(10), "path.utf-8": []any{"C:\\Windows", "x"}},
		}}})
	return [][]byte{one, multi, evil}
}

func FuzzParseTorrentFile(f *testing.F) {
	for _, s := range fuzzTorrents(f) {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		m, err := ParseTorrentFile(b)
		if err != nil || m.Info == nil {
			return
		}
		checkInfo(t, m.Info)
	})
}

// Metadata from peers (ut_metadata) goes through ParseInfo.
func FuzzParseInfo(f *testing.F) {
	for _, s := range fuzzTorrents(f) {
		if _, raw, err := decodeWithInfo(s); err == nil && raw != nil {
			f.Add(raw)
		}
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		in, err := ParseInfo(raw)
		if err != nil {
			return
		}
		checkInfo(t, in)
	})
}

func FuzzParseMagnet(f *testing.F) {
	for _, s := range []string{
		"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=Ubuntu&tr=udp%3A%2F%2Ft.example%3A80",
		"magnet:?xt=urn:btih:AEBAGBAFAYDQQCIKBMGA2DQPCAIREEYU&dn=..%2F..%2Fetc",
		"magnet:?xt=urn:btmh:1220abcd", "magnet:", "magnet:?xt=urn:btih:&dn=CON",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		m, err := ParseMagnet(s)
		if err != nil {
			return
		}
		if m.DisplayName != "" {
			checkComponent(t, m.DisplayName) // used as the folder name until the metadata arrives
		}
	})
}

func FuzzHandshake(f *testing.F) {
	hs := append([]byte{19}, "BitTorrent protocol"...)
	hs = append(hs, make([]byte, 48)...)
	f.Add(hs)
	f.Add([]byte{0})
	f.Fuzz(func(t *testing.T, b []byte) {
		parseHandshake(b)
	})
}

func FuzzParseCompact(f *testing.F) {
	f.Add([]byte{127, 0, 0, 1, 0x1a, 0xe1}, true)
	f.Add(make([]byte, 18), false)
	f.Fuzz(func(t *testing.T, b []byte, v4 bool) {
		size := 18
		if v4 {
			size = 6
		}
		if got := parseCompact(b, size); len(got) > len(b)/size {
			t.Fatalf("%d addresses from %d bytes", len(got), len(b))
		}
	})
}

// fuzzSession is a session with real metadata (or none, for a magnet still
// fetching it) and one connected peer, whose messages the fuzzer writes.
var (
	fuzzOnce   sync.Once
	fuzzClient *Client
	fuzzRaw    []byte
	fuzzErr    error
)

// fuzzShared makes one client and one small torrent per fuzzing process.
func fuzzShared(t *testing.T) (*Client, []byte) {
	fuzzOnce.Do(func() {
		dir, err := os.MkdirTemp("", "glutton-fuzz")
		if err != nil {
			fuzzErr = err
			return
		}
		p := filepath.Join(dir, "payload.bin")
		os.WriteFile(p, bytes.Repeat([]byte{7}, 5*16384+1000), 0o644)
		if fuzzRaw, fuzzErr = MakeTorrent(p, 16384, nil, nil); fuzzErr != nil {
			return
		}
		fuzzClient, fuzzErr = NewClient(ClientConfig{NoTrackers: true, NoDHT: true})
	})
	if fuzzErr != nil {
		t.Fatal(fuzzErr)
	}
	return fuzzClient, fuzzRaw
}

func fuzzSession(t *testing.T, withInfo bool) (*Session, *peer) {
	c, raw := fuzzShared(t)
	meta, err := ParseTorrentFile(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !withInfo {
		meta = &Meta{InfoHash: meta.InfoHash, DisplayName: "fuzz"}
	}
	s, err := c.NewSession(meta, SessionConfig{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.unregister(s) })
	a, b := net.Pipe()
	t.Cleanup(func() { a.Close(); b.Close() })
	go func() { // whatever the session sends back, nobody's listening
		buf := make([]byte, 64<<10)
		for {
			if _, err := b.Read(buf); err != nil {
				return
			}
		}
	}()
	pr := testPeer(s, a)
	go func() {
		for {
			select {
			case <-pr.out:
			case <-pr.closed:
				return
			}
		}
	}()
	t.Cleanup(pr.close) // ends the goroutine above, which would otherwise keep the session alive
	return s, pr
}

// splitMessages reads the fuzzer's bytes as length-prefixed (one byte) peer messages.
func splitMessages(b []byte) [][]byte {
	var out [][]byte
	for len(b) > 0 {
		n := int(b[0])
		b = b[1:]
		if n > len(b) {
			n = len(b)
		}
		if n > 0 {
			out = append(out, b[:n])
		}
		b = b[n:]
	}
	return out
}

func peerMsg(id byte, payload ...byte) []byte {
	return append([]byte{byte(1 + len(payload)), id}, payload...)
}

func FuzzPeerMessages(f *testing.F) {
	u32 := func(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }
	req := func(i, off, ln uint32) []byte { return append(append(u32(i), u32(off)...), u32(ln)...) }
	ext := func(id byte, d map[string]any) []byte {
		return append([]byte{byte(2 + len(Encode(d))), 20, id}, Encode(d)...)
	}
	f.Add(append(peerMsg(1), peerMsg(4, u32(3)...)...), true)
	f.Add(peerMsg(4, u32(0xffffffff)...), true)
	f.Add(peerMsg(4, u32(0x7fffffff)...), false)
	f.Add(peerMsg(5, 0xff), true)
	f.Add(append(peerMsg(5, 0xff), peerMsg(14)...), false)
	f.Add(peerMsg(6, req(2, 0, 16384)...), true)
	f.Add(peerMsg(6, req(99, 1<<30, 1<<31)...), true)
	f.Add(peerMsg(7, append(req(1, 0, 0)[:8], bytes.Repeat([]byte{7}, 100)...)...), true)
	f.Add(peerMsg(8, req(1, 0, 16384)...), true)
	f.Add(peerMsg(13, req(0, 0, 16384)...), true)
	f.Add(peerMsg(16, req(4, 16384, 16384)...), true)
	f.Add(peerMsg(17, u32(1)...), true)
	f.Add(ext(0, map[string]any{"m": map[string]any{"ut_metadata": int64(3), "ut_pex": int64(4)}, "metadata_size": int64(200), "p": int64(6881)}), false)
	f.Add(append(ext(0, map[string]any{"m": map[string]any{"ut_metadata": int64(3)}, "metadata_size": int64(1 << 30)}), ext(1, map[string]any{"msg_type": int64(1), "piece": int64(0), "total_size": int64(5)})...), false)
	f.Add(ext(1, map[string]any{"msg_type": int64(1), "piece": int64(-1)}), false)
	f.Add(ext(2, map[string]any{"added": "\x0a\x00\x00\x03\x1a\xe1", "added6": "x"}), true)
	f.Fuzz(func(t *testing.T, b []byte, withInfo bool) {
		s, p := fuzzSession(t, withInfo)
		// A message that blocks is a bug too (a peer could freeze the session):
		// crash on purpose so the fuzzer keeps the input.
		stuck := time.AfterFunc(5*time.Second, func() { panic(fmt.Sprintf("handling these messages blocked for 5s: %x", b)) })
		defer stuck.Stop()
		for _, m := range splitMessages(b) {
			if err := s.handle(p, m); err != nil {
				return // a real peer would be disconnected here
			}
		}
	})
}

// fuzzDHT is a DHT node on loopback; replies go nowhere useful.
func fuzzDHT(t *testing.T) *DHT {
	d, err := newDHT(0)
	if err != nil {
		t.Skip("no UDP here:", err)
	}
	t.Cleanup(d.Close)
	return d
}

func FuzzDHTPacket(f *testing.F) {
	id := strings.Repeat("a", 20)
	for _, m := range []map[string]any{
		{"t": "aa", "y": "q", "q": "ping", "a": map[string]any{"id": id}},
		{"t": "aa", "y": "q", "q": "find_node", "a": map[string]any{"id": id, "target": id}},
		{"t": "aa", "y": "q", "q": "get_peers", "a": map[string]any{"id": id, "info_hash": id}},
		{"t": "aa", "y": "q", "q": "announce_peer", "a": map[string]any{"id": id, "info_hash": id, "port": int64(6881), "token": "x", "implied_port": int64(1)}},
		{"t": "aa", "y": "q", "q": "get_peers", "a": map[string]any{"id": "short", "info_hash": int64(5)}},
		{"t": "aa", "y": "r", "r": map[string]any{"id": id, "nodes": "short", "values": []any{"x", int64(3)}}},
		{"t": "zz", "y": "e", "e": []any{int64(201), "Generic"}},
	} {
		f.Add(Encode(m))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		d := fuzzDHT(t)
		d.handlePacket(b, netip.MustParseAddrPort("127.0.0.1:9"))
	})
}

func FuzzLSD(f *testing.F) {
	f.Add([]byte("BT-SEARCH * HTTP/1.1\r\nHost: 239.192.152.143:6771\r\nPort: 6881\r\nInfohash: 0123456789abcdef0123456789abcdef01234567\r\ncookie: x\r\n\r\n\r\n"))
	f.Add([]byte("BT-SEARCH * HTTP/1.1\r\nPort: 99999999999\r\n\r\n"))
	f.Fuzz(func(t *testing.T, b []byte) {
		c, _ := fuzzShared(t)
		c.handleLSD(b, &net.UDPAddr{IP: net.IPv4(192, 168, 1, 9), Port: 6771})
	})
}

// File sizes picked to wrap past the int64 limit to exactly one piece used to
// pass the piece-count check, leaving files with absurd sizes and offsets.
func TestTorrentSizesThatWrapAreRefused(t *testing.T) {
	huge := int64(1) << 62
	raw := Encode(map[string]any{"info": map[string]any{
		"name": "wrap", "piece length": int64(16384), "pieces": strings.Repeat("z", 20),
		"files": []any{
			map[string]any{"length": huge, "path": []any{"a"}},
			map[string]any{"length": huge, "path": []any{"b"}},
			map[string]any{"length": huge, "path": []any{"c"}},
			map[string]any{"length": huge + 16384, "path": []any{"d"}},
		}}})
	if _, err := ParseTorrentFile(raw); err == nil {
		t.Fatal("accepted a torrent whose file sizes overflow")
	}
}

func TestCleanComponentForWindows(t *testing.T) {
	for in, want := range map[string]string{
		"CON": "_CON", "nul.txt": "_nul.txt", "Com1": "_Com1", "LPT¹.log": "_LPT¹.log", "CONSOLE": "CONSOLE",
		"notes.txt. ": "notes.txt", "...": "_", "..": "_", " spaced ": "spaced", "a\x00b": "a_b",
		"bad\xffutf8": "bad_utf8", "x/y\\z": "x_y_z", "": "_",
	} {
		if got := cleanComponent(in); got != want {
			t.Errorf("cleanComponent(%q) = %q, want %q", in, got, want)
		}
	}
	long := strings.Repeat("é", 150) // 300 bytes: must be cut between characters
	if got := cleanComponent(long); !utf8.ValidString(got) || len(got) > 200 {
		t.Errorf("long name cut to %d bytes, valid UTF-8 %v", len(got), utf8.ValidString(got))
	}
}

// A tracker's interval can't overflow into a negative (or tiny) wait.
func TestTrackerIntervalBounded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(Encode(map[string]any{"interval": int64(1_000_000_000_000), "min interval": int64(-5), "peers": ""}))
	}))
	defer srv.Close()
	resp, err := announce(t.Context(), srv.Client(), srv.URL+"/announce", announceReq{Port: 6881})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Interval <= 0 || resp.Interval > 8*24*time.Hour || resp.MinInt != 0 {
		t.Fatalf("interval %s, min %s", resp.Interval, resp.MinInt)
	}
}

// testPeer attaches a peer on conn to s, as an accepted connection would.
func testPeer(s *Session, conn net.Conn) *peer {
	pr := &peer{s: s, conn: conn, addr: netip.MustParseAddrPort("10.0.0.2:6881"), source: "fuzz", out: make(chan []byte, 1<<16),
		amChoking: true, peerChoking: true, reqs: map[uint64]time.Time{}, ext: map[string]int{}, allowedFast: map[int]bool{},
		reqq: 250, connectedAt: time.Now(), lastData: time.Now(), pipeline: s.cfg.PipelineMin, closed: make(chan struct{}),
		fast: true, extProto: true}
	s.mu.Lock()
	s.peers[pr] = true
	if s.info != nil {
		pr.have = make([]byte, len(s.haveBits))
	}
	s.mu.Unlock()
	return pr
}

// A bug hit by one peer's message drops that peer; the program carries on.
func TestPeerBugDropsPeerNotProgram(t *testing.T) {
	c, raw := fuzzShared(t)
	meta, err := ParseTorrentFile(raw)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var events []string
	s, err := c.NewSession(meta, SessionConfig{Dir: t.TempDir(), OnEvent: func(k, m string) {
		mu.Lock()
		events = append(events, m)
		mu.Unlock()
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.unregister(s)
	a, b := net.Pipe()
	defer b.Close()
	pr := testPeer(s, a)
	testPanicOn.Store(3) // "not interested"
	defer testPanicOn.Store(-1)
	done := make(chan struct{})
	go func() {
		pr.readLoop()
		close(done)
	}()
	go func() { // drain what the session sends
		buf := make([]byte, 4096)
		for {
			if _, err := b.Read(buf); err != nil {
				return
			}
		}
	}()
	b.Write([]byte{0, 0, 0, 1, 3})
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the peer wasn't dropped")
	}
	mu.Lock()
	defer mu.Unlock()
	found := false
	for _, e := range events {
		found = found || strings.Contains(e, "hit a bug in Glutton")
	}
	if !found {
		t.Fatalf("no event about it: %q", events)
	}
}

// A bug while the session's lock is held must still crash: recovering would
// leave the lock held for good, freezing the session and everything asking it.
func TestPeerBugHoldingLockStillCrashes(t *testing.T) {
	if os.Getenv("GLUTTON_CRASH_CHILD") == "1" {
		c, raw := fuzzShared(t)
		meta, _ := ParseTorrentFile(raw)
		s, err := c.NewSession(meta, SessionConfig{Dir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		a, b := net.Pipe()
		pr := testPeer(s, a)
		testPanicOn.Store(3 + 256)
		go pr.readLoop()
		b.Write([]byte{0, 0, 0, 1, 3})
		time.Sleep(10 * time.Second) // the crash comes after the 2 s wait for the lock
		t.Fatal("still running")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestPeerBugHoldingLockStillCrashes$")
	cmd.Env = append(os.Environ(), "GLUTTON_CRASH_CHILD=1")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "panic: test: a bug while holding the session lock") {
		t.Fatalf("want a crash; got %v:\n%s", err, out)
	}
}

// A remembered port that can't be had (busy, or reserved by Windows for
// Hyper-V in a block with its neighbours) mustn't stop torrents: another
// port is found.
func TestPortTakenFindsAnother(t *testing.T) {
	base, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := base.Addr().(*net.TCPAddr).Port
	base.Close()
	var held []net.Listener
	for i := 0; i < 25; i++ { // a reserved block: the port and its neighbours
		if l, err := net.Listen("tcp", fmt.Sprintf(":%d", p+i)); err == nil {
			held = append(held, l)
		}
	}
	defer func() {
		for _, l := range held {
			l.Close()
		}
	}()
	c, err := NewClient(ClientConfig{Port: p, NoTrackers: true, NoDHT: true, NoLSD: true})
	if err != nil {
		t.Fatalf("no port found: %v", err)
	}
	defer c.Close()
	if c.Port >= p && c.Port < p+25 {
		t.Fatalf("got port %d, one of the busy ones", c.Port)
	}
	for _, q := range portsToTry(0) {
		if q != 0 && (q < 20000 || q >= 49000) {
			t.Fatalf("random port %d outside 20000-48999", q)
		}
	}
}
