package torrent

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ClientConfig is shared by all torrents.
type ClientConfig struct {
	DataDir    string
	Port       int // 0 = pick and remember
	HTTP       *http.Client
	UPnP       bool
	NoDHT      bool
	Bootstrap  []string // DHT bootstrap override (tests)
	NoTrackers bool     // don't add public trackers (tests)
	Encryption string   // "prefer" (default), "require", "off"
	NoLSD      bool     // disable local peer discovery
}

// Client owns the listening port, the DHT node and every torrent session.
type Client struct {
	cfg       ClientConfig
	PeerID    [20]byte
	Port      int
	ln        net.Listener
	DHT       *DHT
	mu        sync.Mutex
	sessions  map[[20]byte]*Session
	req2      map[[20]byte][20]byte
	public    []string
	ExtIP     string
	UPnPInfo  string
	LSDInfo   string
	lsdCookie string
	lsdKick   chan struct{}
	closed    chan struct{}
}

const clientVersion = "Glutton 2.0"

func NewClient(cfg ClientConfig) (*Client, error) {
	c := &Client{cfg: cfg, sessions: map[[20]byte]*Session{}, req2: map[[20]byte][20]byte{},
		public: PublicTrackers, closed: make(chan struct{}), UPnPInfo: "off"}
	copy(c.PeerID[:], "-GL2000-")
	const alnum = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	rb := make([]byte, 12)
	rand.Read(rb)
	for i, b := range rb {
		c.PeerID[8+i] = alnum[int(b)%len(alnum)]
	}
	if c.cfg.HTTP == nil {
		c.cfg.HTTP = http.DefaultClient
	}
	if c.cfg.Encryption == "" {
		c.cfg.Encryption = "prefer"
	}
	port := cfg.Port
	if port == 0 && cfg.DataDir != "" {
		if b, err := os.ReadFile(filepath.Join(cfg.DataDir, "bt-port")); err == nil {
			fmt.Sscan(string(b), &port)
		}
	}
	var err error
	for _, p := range portsToTry(port) {
		if c.ln, err = net.Listen("tcp", fmt.Sprintf(":%d", p)); err != nil {
			continue
		}
		got := c.ln.Addr().(*net.TCPAddr).Port
		if c.cfg.NoDHT {
			port = got
			break
		}
		if c.DHT, err = newDHT(got); err == nil {
			port = got
			break
		}
		c.ln.Close()
	}
	if err != nil {
		return nil, fmt.Errorf("cannot open a BitTorrent port: %w", err)
	}
	c.Port = port
	if cfg.DataDir != "" {
		os.MkdirAll(cfg.DataDir, 0o755)
		os.WriteFile(filepath.Join(cfg.DataDir, "bt-port"), []byte(fmt.Sprint(port)), 0o644)
	}
	go c.acceptLoop()
	c.lsdKick = make(chan struct{}, 1)
	if !cfg.NoLSD {
		go c.startLSD()
	}
	if c.DHT != nil {
		if len(cfg.Bootstrap) > 0 {
			c.DHT.Bootstrap = cfg.Bootstrap
		}
		if cfg.DataDir != "" {
			if b, err := os.ReadFile(filepath.Join(cfg.DataDir, "dht-nodes")); err == nil {
				c.DHT.Import(b)
			}
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			c.DHT.bootstrap(ctx)
			cancel()
			c.saveDHT()
		}()
	}
	if cfg.UPnP {
		c.UPnPInfo = "searching"
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			ip, err := upnpMap(ctx, port)
			c.mu.Lock()
			if err != nil {
				c.UPnPInfo = "unavailable: " + err.Error()
			} else {
				c.UPnPInfo = "port forwarded"
				c.ExtIP = ip
			}
			c.mu.Unlock()
		}()
	}
	if !cfg.NoTrackers {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if list := fetchTrackerList(ctx, c.cfg.HTTP); len(list) > 5 {
				c.mu.Lock()
				c.public = list
				c.mu.Unlock()
			}
		}()
	}
	go func() {
		t := time.NewTicker(10 * time.Minute)
		defer t.Stop()
		for {
			select {
			case <-c.closed:
				return
			case <-t.C:
				c.saveDHT()
			}
		}
	}()
	return c, nil
}

func (c *Client) saveDHT() {
	if c.DHT != nil && c.cfg.DataDir != "" {
		if b := c.DHT.Export(); len(b) > 0 {
			os.WriteFile(filepath.Join(c.cfg.DataDir, "dht-nodes"), b, 0o644)
		}
	}
}

func (c *Client) Close() {
	select {
	case <-c.closed:
		return
	default:
	}
	close(c.closed)
	c.ln.Close()
	c.saveDHT()
	if c.DHT != nil {
		c.DHT.Close()
	}
}

func (c *Client) publicTrackers() []string {
	if c.cfg.NoTrackers {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.public...)
}

func (c *Client) Status() (port int, extIP, upnp string, nodes int) {
	c.mu.Lock()
	extIP, upnp = c.ExtIP, c.UPnPInfo
	c.mu.Unlock()
	if c.DHT != nil {
		nodes = c.DHT.NodeCount()
	}
	return c.Port, extIP, upnp, nodes
}

func (c *Client) register(s *Session) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.sessions[s.meta.InfoHash]; ok {
		return errors.New("this torrent is already downloading")
	}
	c.sessions[s.meta.InfoHash] = s
	select {
	case c.lsdKick <- struct{}{}:
	default:
	}
	var k [20]byte
	copy(k[:], sha([]byte("req2"), s.meta.InfoHash[:]))
	c.req2[k] = s.meta.InfoHash
	return nil
}

func (c *Client) unregister(s *Session) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sessions[s.meta.InfoHash] == s {
		delete(c.sessions, s.meta.InfoHash)
		var k [20]byte
		copy(k[:], sha([]byte("req2"), s.meta.InfoHash[:]))
		delete(c.req2, k)
	}
}

func (c *Client) acceptLoop() {
	for {
		conn, err := c.ln.Accept()
		if err != nil {
			select {
			case <-c.closed:
				return
			default:
				time.Sleep(50 * time.Millisecond)
				continue
			}
		}
		go c.handleIncoming(conn)
	}
}

const pstr = "BitTorrent protocol"

func (c *Client) handshake(ih [20]byte) []byte {
	b := make([]byte, 0, 68)
	b = append(b, 19)
	b = append(b, pstr...)
	reserved := [8]byte{}
	reserved[5] |= 0x10 // extension protocol (BEP 10)
	reserved[7] |= 0x04 // fast extension (BEP 6)
	if c.DHT != nil {
		reserved[7] |= 0x01 // DHT
	}
	b = append(b, reserved[:]...)
	b = append(b, ih[:]...)
	return append(b, c.PeerID[:]...)
}

type hsInfo struct {
	reserved [8]byte
	ih       [20]byte
	id       [20]byte
}

func parseHandshake(b []byte) (hsInfo, error) {
	var h hsInfo
	if len(b) < 68 || b[0] != 19 || string(b[1:20]) != pstr {
		return h, errors.New("not a BitTorrent handshake")
	}
	copy(h.reserved[:], b[20:28])
	copy(h.ih[:], b[28:48])
	copy(h.id[:], b[48:68])
	return h, nil
}

func (c *Client) handleIncoming(conn net.Conn) {
	conn.SetDeadline(time.Now().Add(20 * time.Second))
	br := bufio.NewReaderSize(conn, 64<<10)
	first, err := br.Peek(1)
	if err != nil {
		conn.Close()
		return
	}
	var rw net.Conn = &cryptoConn{Conn: conn, r: br}
	var ia []byte
	encrypted := false
	if first[0] != 19 {
		if c.cfg.Encryption == "off" {
			conn.Close()
			return
		}
		rw, _, ia, err = mseAccept(conn, br, func(x []byte) ([20]byte, bool) {
			var k [20]byte
			copy(k[:], x)
			c.mu.Lock()
			defer c.mu.Unlock()
			ih, ok := c.req2[k]
			return ih, ok
		}, c.cfg.Encryption != "require")
		if err != nil {
			conn.Close()
			return
		}
		encrypted = true
	} else if c.cfg.Encryption == "require" {
		conn.Close()
		return
	}
	var hs []byte
	if len(ia) >= 68 {
		hs = ia[:68]
		if len(ia) > 68 {
			rw = &prefixConn{Conn: rw, r: io.MultiReader(bytes.NewReader(ia[68:]), rw)}
		}
	} else {
		hs = make([]byte, 68)
		if len(ia) > 0 {
			copy(hs, ia)
		}
		if _, err := io.ReadFull(rw, hs[len(ia):]); err != nil {
			conn.Close()
			return
		}
	}
	h, err := parseHandshake(hs)
	if err != nil || h.id == c.PeerID {
		conn.Close()
		return
	}
	c.mu.Lock()
	s := c.sessions[h.ih]
	c.mu.Unlock()
	if s == nil {
		conn.Close()
		return
	}
	if _, err := rw.Write(c.handshake(h.ih)); err != nil {
		conn.Close()
		return
	}
	conn.SetDeadline(time.Time{})
	s.attach(rw, h, "incoming", true, encrypted)
}

// dial connects to a peer, preferring an encrypted handshake.
func (c *Client) dial(ctx context.Context, addr string, ih [20]byte, tryEncrypted bool) (net.Conn, hsInfo, bool, error) {
	var d net.Dialer
	dctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	conn, err := d.DialContext(dctx, "tcp", addr)
	if err != nil {
		return nil, hsInfo{}, false, err
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		tc.SetReadBuffer(1 << 20)
	}
	hs := c.handshake(ih)
	var rw net.Conn
	enc := false
	if tryEncrypted {
		rw, err = mseInitiate(conn, ih, hs)
		if err != nil {
			conn.Close()
			return nil, hsInfo{}, false, errEncryptionFailed
		}
		enc = true
	} else {
		if _, err := conn.Write(hs); err != nil {
			conn.Close()
			return nil, hsInfo{}, false, err
		}
		rw = conn
	}
	conn.SetDeadline(time.Now().Add(15 * time.Second))
	resp := make([]byte, 68)
	if _, err := io.ReadFull(rw, resp); err != nil {
		conn.Close()
		return nil, hsInfo{}, enc, err
	}
	conn.SetDeadline(time.Time{})
	h, err := parseHandshake(resp)
	if err != nil {
		conn.Close()
		return nil, h, enc, err
	}
	if h.ih != ih {
		conn.Close()
		return nil, h, enc, errors.New("peer answered for a different torrent")
	}
	if h.id == c.PeerID {
		conn.Close()
		return nil, h, enc, errors.New("connected to ourselves")
	}
	return rw, h, enc, nil
}

var errEncryptionFailed = errors.New("encrypted handshake failed")

// FetchTorrentFile downloads a .torrent over HTTP.
func FetchTorrentFile(ctx context.Context, hc *http.Client, u string) (*Meta, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 50<<20))
	if err != nil {
		return nil, err
	}
	return ParseTorrentFile(b)
}

func infoHashOf(raw []byte) [20]byte { return sha1.Sum(raw) }

// portsToTry: the port asked for or remembered and a few after it (it may
// just be busy), then random ones, then any port the system picks.
//
// The random ones stay below 49152, where Windows hands out ports on its
// own: Hyper-V, WSL and Docker reserve blocks of about a hundred ports
// there, often different ones after each restart, and binding to one fails
// with "access permissions", as does every neighbour in its block.
func portsToTry(port int) []int {
	var out []int
	if port > 0 {
		for i := 0; i < 5 && port+i < 65536; i++ {
			out = append(out, port+i)
		}
	}
	for i := 0; i < 15; i++ {
		var r [2]byte
		rand.Read(r[:])
		out = append(out, 20000+(int(r[0])<<8|int(r[1]))%29000)
	}
	return append(out, 0)
}
