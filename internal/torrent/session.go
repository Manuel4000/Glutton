package torrent

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const blockSize = 16 << 10

// Waiter is a rate limiter (bytes).
type Waiter interface {
	Wait(ctx context.Context, n int64) error
}

// SessionConfig tunes how hard a torrent pushes.
type SessionConfig struct {
	Dir          string
	MaxPeers     int     // connected peers
	HalfOpen     int     // simultaneous connection attempts
	Slots        int     // upload slots (tit-for-tat)
	PipelineMin  int     // minimum outstanding requests per peer
	DupBlocks    int     // endgame: how many peers may fetch the same block
	WebseedConns int     // parallel HTTP fetches per web seed
	Sequential   bool    // in-order (streaming)
	SeedRatio    float64 // keep uploading after finishing until ratio (0 = stop)
	Down, Up     Waiter
	Have         []byte // resume bitfield
	Files        []int  // which files to download (nil = all)
	OnEvent      func(kind, msg string)
}

type piece struct {
	avail     int32
	have      bool
	verifying bool
	ap        *activePiece
	rnd       uint32
	failedAt  time.Time
}

type activePiece struct {
	idx          int
	blocks       []blockState
	got          int
	free         int // blocks with state 0
	hint         int // first possibly-free block
	writing      int
	queued       bool
	webseed      bool
	contributors map[netip.Addr]bool
}

type blockState struct {
	state uint8 // 0 missing, 1 requested, 2 received
	reqs  []*peer
}

type peerAddr struct {
	source    string
	tries     int
	nextTry   time.Time
	connected bool
	dialing   bool
	plainOnly bool
	strikes   int
}

type trackerState struct {
	URL      string    `json:"url"`
	Status   string    `json:"status"`
	Peers    int       `json:"peers"`
	Seeders  int       `json:"seeders"`
	Leechers int       `json:"leechers"`
	Next     time.Time `json:"next"`
	busy     bool
	fails    int
	ok       bool
	interval time.Duration
}

type webseed struct {
	url      string
	fails    int
	disabled bool
	active   int
	bytes    atomic.Int64
	rate     float64
	prev     int64
	pseudo   *peer
}

// Session downloads one torrent.
type Session struct {
	c    *Client
	cfg  SessionConfig
	meta *Meta

	mu        sync.Mutex
	info      *Info
	pieces    []piece
	haveBits  []byte
	haveCount int
	doneBytes int64
	unclaimed int
	need      int    // wanted pieces not yet verified
	want      []bool // per piece: overlaps a selected file (nil = everything)
	active    []*activePiece
	peers     map[*peer]bool
	known     map[netip.AddrPort]*peerAddr
	halfOpen  int
	banned    map[netip.Addr]bool
	st        *storage
	needCheck bool
	checked   int

	metaSize int
	metaBuf  []byte
	metaGot  []bool

	trackers  []*trackerState
	webseeds  []*webseed
	sources   map[string]int
	phase     string
	completed bool
	finished  chan struct{}
	fatal     chan error

	downTotal, upTotal, wasted atomic.Int64
	downRate, upRate           float64
	prevDown, prevUp           int64
	hashFails, bans            int
	dhtNext                    time.Time
	dhtBusy                    bool
	dhtFound                   int
	optimistic                 *peer
	optAt                      time.Time
	started                    time.Time
	hashCh                     chan int
	ctx                        context.Context
	evRate                     map[string]time.Time
	errMsg                     string
	focus                      int // streaming: piece the player needs next (-1 none)
}

func (s *Session) wanted(i int) bool { return s.want == nil || s.want[i] }

// computeWantLocked derives wanted pieces from the selected files.
func (s *Session) computeWantLocked() {
	n := len(s.pieces)
	if s.cfg.Files == nil || s.info == nil {
		s.want = nil
	} else {
		sel := map[int]bool{}
		for _, f := range s.cfg.Files {
			sel[f] = true
		}
		s.want = make([]bool, n)
		pl := s.info.PieceLength
		for fi, f := range s.info.Files {
			if !sel[fi] || f.Length == 0 || isPad(f) {
				continue
			}
			for p := int(f.Offset / pl); p <= int((f.Offset+f.Length-1)/pl) && p < n; p++ {
				s.want[p] = true
			}
		}
	}
	s.unclaimed, s.need = 0, 0
	for i := range s.pieces {
		pc := &s.pieces[i]
		if s.wanted(i) && !pc.have {
			s.need++
			if pc.ap == nil {
				s.unclaimed++
			}
		}
	}
}

// SetFiles changes which files are downloaded (nil = all).
func (s *Session) SetFiles(files []int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg.Files = files
	if s.info == nil {
		return
	}
	s.computeWantLocked()
	for p := range s.peers {
		s.updateInterestLocked(p)
	}
	s.event("files", "File selection changed — %s still needed", human(s.neededBytesLocked()))
}

func (s *Session) neededBytesLocked() int64 {
	var n int64
	for i := range s.pieces {
		if s.wanted(i) && !s.pieces[i].have {
			n += s.info.PieceLen(i)
		}
	}
	return n
}

func (s *Session) doneLocked() bool { return s.info != nil && s.need == 0 }

// SetFocus asks the picker to fetch the bytes at off (torrent offset) first.
func (s *Session) SetFocus(off int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.info == nil || off < 0 || off >= s.info.Total {
		return
	}
	p := int(off / s.info.PieceLength)
	if p != s.focus {
		s.focus = p
		s.eventEvery("focus", 3*time.Second, "focus", "Player wants byte %s (piece %d) — fetching that region first", human(off), p)
		for q := range s.peers {
			s.fillLocked(q)
		}
	}
}

// Contiguous returns how many bytes from off are downloaded and verified.
func (s *Session) Contiguous(off int64) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.info == nil || off >= s.info.Total {
		return 0
	}
	pl := s.info.PieceLength
	i := int(off / pl)
	end := off
	for ; i < len(s.pieces) && s.pieces[i].have; i++ {
		end = int64(i+1) * pl
	}
	return min(end, s.info.Total) - off
}

// NewSession prepares a torrent. Call Run to download it.
func (c *Client) NewSession(meta *Meta, cfg SessionConfig) (*Session, error) {
	if cfg.MaxPeers <= 0 {
		cfg.MaxPeers = 200
	}
	if cfg.HalfOpen <= 0 {
		cfg.HalfOpen = 40
	}
	if cfg.Slots <= 0 {
		cfg.Slots = 6
	}
	if cfg.PipelineMin <= 0 {
		cfg.PipelineMin = 16
	}
	if cfg.DupBlocks <= 0 {
		cfg.DupBlocks = 2
	}
	if cfg.WebseedConns <= 0 {
		cfg.WebseedConns = 4
	}
	s := &Session{c: c, cfg: cfg, meta: meta, peers: map[*peer]bool{}, known: map[netip.AddrPort]*peerAddr{},
		banned: map[netip.Addr]bool{}, sources: map[string]int{}, phase: "starting", finished: make(chan struct{}),
		fatal: make(chan error, 1), hashCh: make(chan int, 4096), evRate: map[string]time.Time{}, focus: -1}
	seen := map[string]bool{}
	addTracker := func(u string) {
		if u = strings.TrimSpace(u); u != "" && !seen[u] && len(s.trackers) < 60 {
			seen[u] = true
			s.trackers = append(s.trackers, &trackerState{URL: u, Status: "waiting"})
		}
	}
	for _, t := range meta.Trackers {
		addTracker(t)
	}
	private := meta.Info != nil && meta.Info.Private
	if !private {
		for _, t := range c.publicTrackers() {
			addTracker(t)
		}
	}
	for _, w := range meta.WebSeeds {
		if strings.HasPrefix(w, "http://") || strings.HasPrefix(w, "https://") {
			ws := &webseed{url: w}
			ws.pseudo = &peer{s: s, client: "Web seed", source: "webseed", reqs: map[uint64]time.Time{}, web: ws}
			if u, err := url.Parse(w); err == nil {
				ws.pseudo.label = u.Host
			}
			s.webseeds = append(s.webseeds, ws)
		}
	}
	if err := c.register(s); err != nil {
		return nil, err
	}
	if meta.Info != nil {
		s.mu.Lock()
		err := s.setInfoLocked(meta.Info)
		s.mu.Unlock()
		if err != nil {
			c.unregister(s)
			return nil, err
		}
	}
	return s, nil
}

func (s *Session) event(kind, format string, args ...any) {
	if s.cfg.OnEvent != nil {
		s.cfg.OnEvent(kind, fmt.Sprintf(format, args...))
	}
}

// eventEvery rate-limits a class of events.
func (s *Session) eventEvery(key string, every time.Duration, kind, format string, args ...any) {
	if t, ok := s.evRate[key]; ok && time.Since(t) < every {
		return
	}
	s.evRate[key] = time.Now()
	s.event(kind, format, args...)
}

// setInfoLocked installs metadata: pieces, storage, resume state.
func (s *Session) setInfoLocked(in *Info) error {
	st, existing, err := openStorage(s.cfg.Dir, in, s.cfg.Files)
	if err != nil {
		return fmt.Errorf("cannot create files: %w", err)
	}
	s.info, s.st = in, st
	n := in.NumPieces()
	s.pieces = make([]piece, n)
	for i := range s.pieces {
		s.pieces[i].rnd = rand.Uint32()
	}
	s.haveBits = make([]byte, (n+7)/8)
	s.computeWantLocked()
	if len(s.cfg.Have) == len(s.haveBits) && existing {
		for i := 0; i < n; i++ {
			if s.cfg.Have[i/8]&(0x80>>(i%8)) != 0 {
				s.markHaveLocked(i)
			}
		}
	} else if existing {
		s.needCheck = true
	}
	if in.Private {
		var keep []*trackerState
		known := map[string]bool{}
		for _, t := range s.meta.Trackers {
			known[t] = true
		}
		for _, t := range s.trackers {
			if known[t.URL] {
				keep = append(keep, t)
			}
		}
		s.trackers = keep
	}
	for p := range s.peers {
		s.applyPendingLocked(p)
	}
	return nil
}

func (s *Session) markHaveLocked(i int) {
	pc := &s.pieces[i]
	if pc.have {
		return
	}
	if s.wanted(i) {
		s.need--
		if pc.ap == nil {
			s.unclaimed--
		}
	}
	pc.have = true
	s.haveBits[i/8] |= 0x80 >> (i % 8)
	s.haveCount++
	s.doneBytes += s.info.PieceLen(i)
}

func (s *Session) Info() *Info {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.info
}

// HaveBits returns the resume bitfield.
// Flush waits until every piece written so far is on disk. Take HaveBits
// first, then Flush, and the bits are safe to save.
func (s *Session) Flush() error {
	s.mu.Lock()
	st := s.st
	s.mu.Unlock()
	if st == nil {
		return nil
	}
	return st.Flush()
}

func (s *Session) HaveBits() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.haveBits...)
}

// Run downloads until complete (and seeding policy is met) or ctx ends.
func (s *Session) Run(ctx context.Context) error {
	s.ctx = ctx
	s.started = time.Now()
	defer s.c.unregister(s)
	for i := 0; i < max(2, runtime.NumCPU()); i++ {
		go s.hashWorker(ctx)
	}
	if s.meta.Source != "" && s.Info() == nil {
		go s.fetchSource(ctx)
	}
	s.mu.Lock()
	for _, p := range s.meta.Peers {
		if ap, err := netip.ParseAddrPort(p); err == nil {
			s.addPeersLocked([]netip.AddrPort{ap}, "magnet")
		}
	}
	if s.info == nil {
		s.phase = "finding peers"
		s.event("meta", "Looking for peers that can send the torrent's metadata")
	}
	s.mu.Unlock()
	for _, ws := range s.webseeds {
		for i := 0; i < s.cfg.WebseedConns; i++ {
			go s.webseedWorker(ctx, ws)
		}
	}
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	defer s.shutdown()
	tick := 0
	s.tick(0) // announce and connect right away
	for {
		s.mu.Lock()
		check := s.needCheck
		s.mu.Unlock()
		if check {
			s.checkExisting(ctx)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-s.fatal:
			return err
		case <-s.finished:
			return nil
		case <-t.C:
		}
		tick++
		s.tick(tick)
	}
}

func (s *Session) fail(err error) {
	select {
	case s.fatal <- err:
	default:
	}
}

func (s *Session) fetchSource(ctx context.Context) {
	c, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	m, err := FetchTorrentFile(c, s.c.cfg.HTTP, s.meta.Source)
	if err != nil || m.InfoHash != s.meta.InfoHash {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.info == nil {
		if err := s.setInfoLocked(m.Info); err == nil {
			s.event("meta", "Got the torrent file directly from its source link")
		}
	}
}

// checkPause slows the startup check down, for tests that need a peer to
// arrive in the middle of it.
var checkPause time.Duration

func (s *Session) checkExisting(ctx context.Context) {
	s.mu.Lock()
	s.needCheck = false
	s.phase = "checking"
	n := len(s.pieces)
	s.mu.Unlock()
	s.event("check", "Found existing files — checking which pieces are already done")
	good := 0
	var fresh []int // verified since the last announcement
	for i := 0; i < n; i++ {
		if ctx.Err() != nil {
			return
		}
		ok := s.st.Verify(i)
		if checkPause > 0 {
			time.Sleep(checkPause)
		}
		s.mu.Lock()
		if ok && !s.pieces[i].have {
			s.markHaveLocked(i)
			fresh = append(fresh, i)
			good++
		}
		// Peers that connected mid-check were sent the bitfield as it was then:
		// tell them about the rest, in batches, so their queues don't overflow.
		if len(fresh) >= 512 || (i == n-1 && len(fresh) > 0) {
			s.announceHavesLocked(fresh)
			fresh = fresh[:0]
		}
		s.checked = i + 1
		s.mu.Unlock()
	}
	s.event("check", "Reused %d of %d pieces already on disk", good, n)
	s.mu.Lock()
	for p := range s.peers {
		s.updateInterestLocked(p)
	}
	s.mu.Unlock()
}

func (s *Session) shutdown() {
	s.mu.Lock()
	peers := make([]*peer, 0, len(s.peers))
	for p := range s.peers {
		peers = append(peers, p)
	}
	trackers := append([]*trackerState(nil), s.trackers...)
	req := s.announceReqLocked("stopped")
	s.mu.Unlock()
	for _, p := range peers {
		p.close()
	}
	for _, t := range trackers {
		if t.ok {
			go func(u string) {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				announce(ctx, s.c.cfg.HTTP, u, req)
			}(t.URL)
		}
	}
	if s.st != nil {
		s.st.Close()
	}
}

// ---------- periodic work ----------

func (s *Session) tick(n int) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if n%2 == 0 { // every second
		d, u := s.downTotal.Load(), s.upTotal.Load()
		s.downRate = ewmaf(s.downRate, float64(d-s.prevDown), 0.35)
		s.upRate = ewmaf(s.upRate, float64(u-s.prevUp), 0.35)
		s.prevDown, s.prevUp = d, u
		for p := range s.peers {
			pd, pu := p.down.Load(), p.up.Load()
			p.downRate = ewmaf(p.downRate, float64(pd-p.prevDown), 0.4)
			p.upRate = ewmaf(p.upRate, float64(pu-p.prevUp), 0.4)
			p.prevDown, p.prevUp = pd, pu
			// Keep ~2 s of data in flight per peer (bandwidth-delay product), greedy floor.
			p.pipeline = min(max(s.cfg.PipelineMin, int(p.downRate*2/blockSize)+s.cfg.PipelineMin/2), max(p.reqq, 16), 1500)
		}
		for _, ws := range s.webseeds {
			b := ws.bytes.Load()
			ws.rate = ewmaf(ws.rate, float64(b-ws.prev), 0.4)
			ws.prev = b
		}
	}
	if s.info != nil && s.phase != "checking" {
		switch {
		case s.doneLocked():
			if s.cfg.SeedRatio > 0 {
				s.phase = "seeding"
			} else {
				s.phase = "done"
			}
		case s.unclaimed == 0:
			s.phase = "endgame"
		default:
			s.phase = "downloading"
		}
	}
	// Request timeouts and snubbed peers: hand their blocks to others.
	for p := range s.peers {
		stale := 0
		for k, at := range p.reqs {
			if now.Sub(at) > 25*time.Second {
				s.releaseLocked(p, k)
				stale++
			}
		}
		if !p.peerChoking && len(p.reqs) > 0 && now.Sub(p.lastData) > 15*time.Second && now.Sub(p.unchokedAt) > 15*time.Second {
			if !p.snubbed {
				p.snubbed = true
				for k := range p.reqs {
					s.releaseLocked(p, k)
				}
			}
		}
		if stale > 0 || len(p.reqs) < p.pipeline {
			s.fillLocked(p)
		}
	}
	if s.info == nil {
		for p := range s.peers {
			s.requestMetadataLocked(p)
		}
	}
	s.connectLocked(now)
	if n%10 == 0 && s.info != nil {
		for p := range s.peers {
			s.updateInterestLocked(p)
		}
	}
	if n%20 == 0 || n == 2 {
		s.chokeLocked(now)
	}
	if n%40 == 0 {
		s.churnLocked(now)
	}
	if n%120 == 0 {
		s.sendPexLocked()
	}
	s.trackersLocked(now)
	s.dhtLocked(now)
	if n%24 == 12 && (s.phase == "downloading" || s.phase == "endgame") {
		s.narrateLocked()
	}
	if s.doneLocked() && !s.completed {
		s.completed = true
		el := time.Since(s.started).Seconds()
		what := fmt.Sprintf("All %d pieces verified", len(s.pieces))
		if s.want != nil {
			what = "Every piece of the selected files verified"
		}
		s.event("done", "%s — %s downloaded in %.0fs (%.1f MB/s average)", what, human(s.downTotal.Load()), el, float64(s.downTotal.Load())/math.Max(el, 1)/(1<<20))
		req := s.announceReqLocked("completed")
		for _, t := range s.trackers {
			if t.ok {
				go announce(context.Background(), s.c.cfg.HTTP, t.URL, req)
			}
		}
		if s.cfg.SeedRatio <= 0 {
			close(s.finished)
			return
		}
		s.event("seed", "Seeding until upload ratio %.1f", s.cfg.SeedRatio)
		for p := range s.peers {
			if p.isSeed(s) {
				p.close()
			}
		}
	}
	if s.completed && s.cfg.SeedRatio > 0 && float64(s.upTotal.Load()) >= s.cfg.SeedRatio*float64(s.info.Total) {
		select {
		case <-s.finished:
		default:
			s.event("seed", "Reached upload ratio %.1f — stopping", s.cfg.SeedRatio)
			close(s.finished)
		}
	}
}

func ewmaf(prev, cur, a float64) float64 {
	if prev == 0 {
		return cur
	}
	return prev*(1-a) + cur*a
}

func human(n int64) string {
	f := float64(n)
	u := []string{"B", "KB", "MB", "GB", "TB"}
	i := 0
	for f >= 1024 && i < len(u)-1 {
		f /= 1024
		i++
	}
	return fmt.Sprintf("%.1f %s", f, u[i])
}

// ---------- discovery ----------

func (s *Session) addPeersLocked(list []netip.AddrPort, source string) int {
	added := 0
	for _, a := range list {
		a = netip.AddrPortFrom(a.Addr().Unmap(), a.Port())
		if !a.IsValid() || a.Port() == 0 || s.banned[a.Addr()] {
			continue
		}
		if a.Port() == uint16(s.c.Port) && (a.Addr().IsLoopback() || a.Addr().String() == s.c.ExtIP) {
			continue
		}
		if _, ok := s.known[a]; ok {
			continue
		}
		if len(s.known) > 8000 {
			break
		}
		s.known[a] = &peerAddr{source: source}
		s.sources[source]++
		added++
	}
	return added
}

func (s *Session) announceReqLocked(event string) announceReq {
	left := int64(1 << 30)
	if s.info != nil {
		left = s.info.Total - s.doneBytes
	}
	return announceReq{InfoHash: s.meta.InfoHash, PeerID: s.c.PeerID, Port: s.c.Port,
		Uploaded: s.upTotal.Load(), Downloaded: s.downTotal.Load(), Left: left, Event: event, NumWant: 200,
		Key: binary.BigEndian.Uint32(s.c.PeerID[16:])}
}

func (s *Session) trackersLocked(now time.Time) {
	if s.completed && s.cfg.SeedRatio <= 0 {
		return
	}
	starving := len(s.peers) < s.cfg.MaxPeers/3
	for _, t := range s.trackers {
		if t.busy || now.Before(t.Next) {
			continue
		}
		t.busy = true
		t.Status = "announcing"
		ev := ""
		if !t.ok && t.fails == 0 {
			ev = "started"
		}
		req := s.announceReqLocked(ev)
		go func(t *trackerState) {
			ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
			resp, err := announce(ctx, s.c.cfg.HTTP, t.URL, req)
			cancel()
			s.mu.Lock()
			defer s.mu.Unlock()
			t.busy = false
			if err != nil {
				t.fails++
				t.Status = shortErr(err)
				t.Next = time.Now().Add(min(time.Duration(30<<min(t.fails, 6))*time.Second, 30*time.Minute))
				return
			}
			first := !t.ok
			t.ok, t.fails = true, 0
			t.Peers, t.Seeders, t.Leechers = len(resp.Peers), resp.Seeders, resp.Leechers
			t.Status = "working"
			added := s.addPeersLocked(resp.Peers, "tracker")
			iv := resp.Interval
			if starving && resp.MinInt > 0 {
				iv = resp.MinInt // greedy: re-ask as often as the tracker allows
			} else if starving {
				iv = min(iv, 5*time.Minute)
			}
			// Greedy, not abusive: never more often than every 30 s, whatever a
			// tracker says (or garbles), and never less often than every 2 hours.
			iv = min(max(iv, 30*time.Second), 2*time.Hour)
			t.interval = iv
			t.Next = time.Now().Add(iv)
			if first || added > 10 {
				host := t.URL
				if u, err := url.Parse(t.URL); err == nil {
					host = u.Host
				}
				s.event("tracker", "Tracker %s: %d peers (%d seeds, %d downloading), %d new", host, len(resp.Peers), resp.Seeders, resp.Leechers, added)
			}
		}(t)
	}
}

func shortErr(err error) string {
	m := err.Error()
	if i := strings.LastIndex(m, ": "); i > 0 && len(m)-i < 60 {
		m = m[i+2:]
	}
	if len(m) > 60 {
		m = m[:60]
	}
	if strings.Count(m, ")") > strings.Count(m, "(") {
		m = strings.TrimRight(m, ")")
	}
	return m
}

func (s *Session) dhtLocked(now time.Time) {
	if s.c.DHT == nil || s.dhtBusy || now.Before(s.dhtNext) || (s.info != nil && s.info.Private) {
		return
	}
	if s.completed && s.cfg.SeedRatio <= 0 {
		return
	}
	s.dhtBusy = true
	go func() {
		ctx, cancel := context.WithTimeout(s.ctx, 45*time.Second)
		defer cancel()
		found := 0
		nodes := s.c.DHT.GetPeers(ctx, s.meta.InfoHash, s.c.Port, func(ps []netip.AddrPort) {
			s.mu.Lock()
			found += s.addPeersLocked(ps, "dht")
			s.mu.Unlock()
		})
		s.mu.Lock()
		defer s.mu.Unlock()
		s.dhtBusy = false
		s.dhtFound += found
		wait := 10 * time.Minute
		if len(s.peers) < s.cfg.MaxPeers/2 {
			wait = 90 * time.Second
		}
		s.dhtNext = time.Now().Add(wait)
		if found > 0 || s.dhtFound == 0 {
			s.event("dht", "DHT search reached %d nodes, %d new peers", nodes, found)
		}
	}()
}

func (s *Session) sendPexLocked() {
	if s.info != nil && s.info.Private {
		return
	}
	var addrs []netip.AddrPort
	for p := range s.peers {
		if a, ok := p.listenAddr(); ok {
			addrs = append(addrs, a)
		}
	}
	for p := range s.peers {
		id, ok := p.ext["ut_pex"]
		if !ok || id == 0 {
			continue
		}
		var added []byte
		n := 0
		for _, a := range addrs {
			if a.Addr() == p.addr.Addr() || !a.Addr().Is4() || n >= 50 {
				continue
			}
			added = append(added, compactAddr(a)...)
			n++
		}
		if n == 0 {
			continue
		}
		body := Encode(map[string]any{"added": string(added), "added.f": string(make([]byte, n))})
		p.send(extMsg(byte(id), body))
	}
}

// ---------- connections ----------

func (s *Session) connectLocked(now time.Time) {
	if s.completed && s.cfg.SeedRatio <= 0 {
		return
	}
	for s.halfOpen < s.cfg.HalfOpen && len(s.peers)+s.halfOpen < s.cfg.MaxPeers {
		var best netip.AddrPort
		var bp *peerAddr
		for a, pa := range s.known {
			if pa.connected || pa.dialing || now.Before(pa.nextTry) || s.banned[a.Addr()] {
				continue
			}
			if bp == nil || pa.tries < bp.tries || (pa.tries == bp.tries && pa.source == "pex" && bp.source != "pex") {
				best, bp = a, pa
				if pa.tries == 0 {
					break
				}
			}
		}
		if bp == nil {
			return
		}
		bp.dialing = true
		s.halfOpen++
		go s.dialPeer(best, bp.plainOnly)
	}
}

func (s *Session) dialPeer(a netip.AddrPort, plainOnly bool) {
	enc := s.c.cfg.Encryption
	tryEnc := enc != "off" && !(plainOnly && enc != "require")
	conn, h, encrypted, err := s.c.dial(s.ctx, a.String(), s.meta.InfoHash, tryEnc)
	if err == errEncryptionFailed && enc == "prefer" {
		conn, h, encrypted, err = s.c.dial(s.ctx, a.String(), s.meta.InfoHash, false)
		if err == nil {
			s.mu.Lock()
			if pa := s.known[a]; pa != nil {
				pa.plainOnly = true
			}
			s.mu.Unlock()
		}
	}
	s.mu.Lock()
	s.halfOpen--
	pa := s.known[a]
	if pa != nil {
		pa.dialing = false
	}
	if err != nil {
		if pa != nil {
			pa.tries++
			pa.nextTry = time.Now().Add(min(time.Duration(20<<min(pa.tries, 5))*time.Second, 15*time.Minute))
			if pa.tries > 6 {
				delete(s.known, a)
			}
		}
		s.mu.Unlock()
		return
	}
	src := "tracker"
	if pa != nil {
		src = pa.source
	}
	s.mu.Unlock()
	s.attachAddr(conn, h, src, false, encrypted, a)
}

func (s *Session) attach(conn net.Conn, h hsInfo, source string, incoming, encrypted bool) {
	ap, _ := netip.ParseAddrPort(conn.RemoteAddr().String())
	s.attachAddr(conn, h, source, incoming, encrypted, netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()))
}

func (s *Session) attachAddr(conn net.Conn, h hsInfo, source string, incoming, encrypted bool, a netip.AddrPort) {
	s.mu.Lock()
	if s.banned[a.Addr()] || len(s.peers) >= s.cfg.MaxPeers+20 || (s.completed && s.cfg.SeedRatio <= 0) {
		s.mu.Unlock()
		conn.Close()
		return
	}
	for p := range s.peers {
		if p.id == h.id || (!incoming && p.addr == a) {
			s.mu.Unlock()
			conn.Close()
			return
		}
	}
	p := &peer{s: s, conn: conn, addr: a, id: h.id, reserved: h.reserved, incoming: incoming, encrypted: encrypted,
		source: source, out: make(chan []byte, 2048), amChoking: true, peerChoking: true,
		reqs: map[uint64]time.Time{}, ext: map[string]int{}, allowedFast: map[int]bool{}, reqq: 250,
		connectedAt: time.Now(), lastData: time.Now(), pipeline: s.cfg.PipelineMin, closed: make(chan struct{})}
	p.fast = h.reserved[7]&0x04 != 0
	p.extProto = h.reserved[5]&0x10 != 0
	p.client = clientName(h.id)
	if pa := s.known[a]; pa != nil {
		pa.connected, pa.tries = true, 0
	}
	if incoming {
		s.sources["incoming"]++
	}
	s.peers[p] = true
	if s.info != nil {
		p.have = make([]byte, len(s.haveBits))
	}
	// Opening messages.
	if p.extProto {
		p.send(extMsg(0, s.extHandshakeLocked(p)))
	}
	if s.info != nil {
		switch {
		case p.fast && s.haveCount == len(s.pieces):
			p.send(msg(14))
		case p.fast && s.haveCount == 0:
			p.send(msg(15))
		case s.haveCount > 0:
			p.send(msg(5, s.haveBits...))
		}
	} else if p.fast {
		p.send(msg(15))
	}
	if h.reserved[7]&0x01 != 0 && s.c.DHT != nil {
		p.send(msg(9, byte(s.c.Port>>8), byte(s.c.Port)))
	}
	n := len(s.peers)
	s.mu.Unlock()
	if n%25 == 0 {
		s.event("peer", "%d peers connected", n)
	}
	go p.writeLoop()
	go p.readLoop()
}

func (s *Session) extHandshakeLocked(p *peer) []byte {
	m := map[string]any{
		"m":    map[string]any{"ut_metadata": int64(1), "ut_pex": int64(2)},
		"v":    clientVersion,
		"reqq": int64(2000),
		"p":    int64(s.c.Port),
	}
	if s.info != nil {
		m["metadata_size"] = int64(len(s.info.Raw))
	}
	if p.addr.Addr().Is4() {
		m["yourip"] = string(p.addr.Addr().AsSlice())
	}
	return Encode(m)
}

func (s *Session) dropPeer(p *peer, why string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.peers[p] {
		return
	}
	delete(s.peers, p)
	for k := range p.reqs {
		s.releaseLocked(p, k)
	}
	if s.info != nil && p.have != nil {
		for i := range s.pieces {
			if p.has(i) {
				s.pieces[i].avail--
			}
		}
	}
	if pa := s.known[p.addr]; pa != nil {
		pa.connected = false
		pa.nextTry = time.Now().Add(time.Minute)
	}
	if s.optimistic == p {
		s.optimistic = nil
	}
}

// narrateLocked writes a short swarm summary into the event feed.
func (s *Session) narrateLocked() {
	var best *peer
	sending := 0
	for p := range s.peers {
		if !p.peerChoking {
			sending++
		}
		if best == nil || p.downRate > best.downRate {
			best = p
		}
	}
	msg := fmt.Sprintf("%d peers connected, %d sending to us", len(s.peers), sending)
	if best != nil && best.downRate > 1024 {
		msg += fmt.Sprintf("; fastest %s (%s) at %s/s", best.addr.Addr(), best.client, human(int64(best.downRate)))
	}
	var ws float64
	for _, w := range s.webseeds {
		ws += w.rate
	}
	if ws > 1024 {
		msg += fmt.Sprintf("; web seed %s/s", human(int64(ws)))
	}
	if a := len(s.active); a > 0 {
		msg += fmt.Sprintf("; %d pieces in flight", a)
	}
	s.event("peer", "%s", msg)
	if s.unclaimed > 0 {
		rare, zero := 0, 0
		for i := range s.pieces {
			pc := &s.pieces[i]
			if !pc.have && pc.ap == nil {
				if pc.avail == 0 {
					zero++
				} else if pc.avail == 1 {
					rare++
				}
			}
		}
		if zero > 0 && len(s.webseeds) > 0 {
			s.eventEvery("rare", 30*time.Second, "webseed", "%d pieces aren't held by any connected peer — the web seed is filling those first", zero)
		} else if rare > 0 {
			s.eventEvery("rare", 30*time.Second, "split", "Rarest first: %d pieces exist on only one peer, grabbing those before they vanish", rare)
		}
	}
}

// chokeLocked: reciprocate. Upload slots go to the peers that give us the most
// (tit-for-tat), plus one rotating optimistic slot to discover better partners.
func (s *Session) chokeLocked(now time.Time) {
	var cands []*peer
	for p := range s.peers {
		if p.peerInterested {
			cands = append(cands, p)
		}
	}
	seeding := s.completed
	sort.Slice(cands, func(i, j int) bool {
		if seeding {
			return cands[i].upRate > cands[j].upRate
		}
		return cands[i].downRate > cands[j].downRate
	})
	unchoke := map[*peer]bool{}
	for i, p := range cands {
		if i >= s.cfg.Slots {
			break
		}
		unchoke[p] = true
	}
	if s.optimistic == nil || !s.peers[s.optimistic] || now.Sub(s.optAt) > 30*time.Second {
		var pool []*peer
		for _, p := range cands {
			if !unchoke[p] {
				pool = append(pool, p)
			}
		}
		if len(pool) > 0 {
			s.optimistic = pool[rand.IntN(len(pool))]
			s.optAt = now
		}
	}
	if s.optimistic != nil {
		unchoke[s.optimistic] = true
	}
	if len(unchoke) > 0 && !seeding {
		s.eventEvery("choke", 2*time.Minute, "peer", "Tit-for-tat: uploading only to the %d peers that send us the most, plus 1 rotating newcomer", min(len(cands), s.cfg.Slots))
	}
	for p := range s.peers {
		if unchoke[p] && p.amChoking {
			p.amChoking = false
			p.send(msg(1))
		} else if !unchoke[p] && !p.amChoking {
			p.amChoking = true
			p.send(msg(0))
		}
	}
}

// churnLocked drops peers that are useless to us, to make room for better ones.
func (s *Session) churnLocked(now time.Time) {
	if len(s.peers) < s.cfg.MaxPeers*9/10 {
		return
	}
	waiting := 0
	for _, pa := range s.known {
		if !pa.connected && !pa.dialing && !now.Before(pa.nextTry) {
			waiting++
		}
	}
	if waiting == 0 {
		return
	}
	var bad []*peer
	for p := range s.peers {
		idle := now.Sub(p.lastData) > 60*time.Second && now.Sub(p.connectedAt) > 60*time.Second
		if (!p.amInterested && !p.peerInterested && now.Sub(p.connectedAt) > 30*time.Second) || (idle && p.peerChoking) {
			bad = append(bad, p)
		}
	}
	limit := min(len(bad), max(2, s.cfg.MaxPeers/20), waiting)
	for _, p := range bad[:limit] {
		p.close()
	}
	if limit > 0 {
		s.eventEvery("churn", 30*time.Second, "peer", "Dropped %d useless peers to make room for new ones", limit)
	}
}

// ---------- peer protocol ----------

type peer struct {
	s         *Session
	conn      net.Conn
	addr      netip.AddrPort
	id        [20]byte
	reserved  [8]byte
	client    string
	source    string
	label     string
	incoming  bool
	encrypted bool
	fast      bool
	extProto  bool
	out       chan []byte
	closed    chan struct{}
	closeOnce sync.Once
	web       *webseed
	down, up  atomic.Int64
	prevDown  int64
	prevUp    int64
	downRate  float64
	upRate    float64
	upQueued  atomic.Int32

	// guarded by s.mu
	amChoking, amInterested, peerChoking, peerInterested bool
	have                                                 []byte
	haveN                                                int
	rawBits                                              []byte
	pendingHave                                          []int
	haveAll, haveNone                                    bool
	ext                                                  map[string]int
	metaSize                                             int
	listenPort                                           int
	reqq                                                 int
	reqs                                                 map[uint64]time.Time
	allowedFast                                          map[int]bool
	pipeline                                             int
	connectedAt, lastData, unchokedAt                    time.Time
	snubbed                                              bool
	metaAsked                                            bool
}

func (p *peer) has(i int) bool {
	return p.have != nil && p.have[i/8]&(0x80>>(i%8)) != 0
}

func (p *peer) isSeed(s *Session) bool { return s.info != nil && p.haveN == len(s.pieces) }

func (p *peer) listenAddr() (netip.AddrPort, bool) {
	if !p.incoming {
		return p.addr, true
	}
	if p.listenPort > 0 && p.listenPort < 65536 {
		return netip.AddrPortFrom(p.addr.Addr(), uint16(p.listenPort)), true
	}
	return netip.AddrPort{}, false
}

func msg(id byte, payload ...byte) []byte {
	b := make([]byte, 5+len(payload))
	binary.BigEndian.PutUint32(b, uint32(1+len(payload)))
	b[4] = id
	copy(b[5:], payload)
	return b
}

func msg3(id byte, a, b, c uint32) []byte {
	m := make([]byte, 17)
	binary.BigEndian.PutUint32(m, 13)
	m[4] = id
	binary.BigEndian.PutUint32(m[5:], a)
	binary.BigEndian.PutUint32(m[9:], b)
	binary.BigEndian.PutUint32(m[13:], c)
	return m
}

func extMsg(id byte, body []byte) []byte {
	return msg(20, append([]byte{id}, body...)...)
}

func (p *peer) send(m []byte) {
	if p.web != nil {
		return
	}
	select {
	case p.out <- m:
	case <-p.closed:
	default:
		go p.close() // peer can't keep up with our messages
	}
}

func (p *peer) close() {
	if p.web != nil {
		return
	}
	p.closeOnce.Do(func() {
		close(p.closed)
		p.conn.Close()
		go p.s.dropPeer(p, "")
	})
}

func (p *peer) writeLoop() {
	buf := make([]byte, 0, 128<<10)
	keep := time.NewTicker(90 * time.Second)
	defer keep.Stop()
	for {
		var m []byte
		select {
		case <-p.closed:
			return
		case <-keep.C:
			m = []byte{0, 0, 0, 0}
		case m = <-p.out:
		}
		buf = buf[:0]
		for {
			if len(m) > 4 && m[4] == 7 && p.s.cfg.Up != nil {
				if err := p.s.cfg.Up.Wait(p.s.ctx, int64(len(m))); err != nil {
					p.close()
					return
				}
			}
			buf = append(buf, m...)
			if len(buf) > 96<<10 {
				break
			}
			select {
			case m = <-p.out:
				continue
			default:
			}
			break
		}
		p.conn.SetWriteDeadline(time.Now().Add(60 * time.Second))
		if _, err := p.conn.Write(buf); err != nil {
			p.close()
			return
		}
	}
}

func (p *peer) readLoop() {
	defer p.close()
	defer survive("a peer's message", func(r any) {
		p.s.event("error", "Dropped peer %s: what it sent hit a bug in Glutton (%v). Please report it.", p.addr, r)
	}, &p.s.mu)
	var lb [4]byte
	for {
		p.conn.SetReadDeadline(time.Now().Add(3 * time.Minute))
		if _, err := io.ReadFull(p.conn, lb[:]); err != nil {
			return
		}
		n := binary.BigEndian.Uint32(lb[:])
		if n == 0 {
			continue
		}
		if n > 4<<20 {
			return
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(p.conn, b); err != nil {
			return
		}
		if err := p.s.handle(p, b); err != nil {
			return
		}
	}
}

func blockKey(piece, block int) uint64 { return uint64(piece)<<32 | uint64(block) }

// testPanicOn makes handle panic on a message of that id (tests only; -1 = never).
var testPanicOn atomic.Int32

func init() { testPanicOn.Store(-1) }

func (s *Session) handle(p *peer, m []byte) error {
	id, pl := m[0], m[1:]
	if t := testPanicOn.Load(); int32(id) == t {
		panic("test: a bug while handling a message")
	} else if int32(id)+256 == t {
		s.mu.Lock() // a bug mid-change, with the lock held
		panic("test: a bug while holding the session lock")
	}
	switch id {
	case 7:
		return s.onPiece(p, pl)
	case 6:
		return s.onRequest(p, pl)
	case 20:
		return s.onExtended(p, pl)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch id {
	case 0: // choke
		p.peerChoking = true
		for k := range p.reqs {
			if !p.fast || !p.allowedFast[int(k>>32)] {
				s.releaseLocked(p, k)
			}
		}
	case 1: // unchoke
		p.peerChoking = false
		p.unchokedAt = time.Now()
		p.snubbed = false
		s.fillLocked(p)
	case 2:
		p.peerInterested = true
		unchoked := 0
		for q := range s.peers {
			if !q.amChoking {
				unchoked++
			}
		}
		if p.amChoking && unchoked < s.cfg.Slots+1 {
			p.amChoking = false
			p.send(msg(1))
		}
	case 3:
		p.peerInterested = false
	case 4:
		if len(pl) < 4 {
			return errors.New("bad have")
		}
		i := int(binary.BigEndian.Uint32(pl))
		if s.info == nil {
			if len(p.pendingHave) < 100000 {
				p.pendingHave = append(p.pendingHave, i)
			}
			return nil
		}
		s.peerHasLocked(p, i)
		if i < len(s.pieces) && !s.pieces[i].have && s.wanted(i) && !p.amInterested {
			p.amInterested = true
			p.send(msg(2))
		}
		if !p.peerChoking {
			s.fillLocked(p)
		}
	case 5:
		if s.info == nil {
			p.rawBits = append([]byte(nil), pl...)
			return nil
		}
		if len(pl) != len(s.haveBits) {
			return errors.New("bad bitfield length")
		}
		for i := range s.pieces {
			if pl[i/8]&(0x80>>(i%8)) != 0 {
				s.peerHasLocked(p, i)
			}
		}
		s.updateInterestLocked(p)
	case 9:
		if len(pl) >= 2 && s.c.DHT != nil {
			port := binary.BigEndian.Uint16(pl)
			if port > 0 && p.addr.Addr().Is4() {
				s.c.DHT.Ping(netip.AddrPortFrom(p.addr.Addr(), port))
			}
		}
	case 14: // have all
		if s.info == nil {
			p.haveAll = true
			return nil
		}
		for i := range s.pieces {
			s.peerHasLocked(p, i)
		}
		s.updateInterestLocked(p)
	case 15:
		p.haveNone = true
	case 16: // reject
		if len(pl) >= 12 {
			k := blockKey(int(binary.BigEndian.Uint32(pl)), int(binary.BigEndian.Uint32(pl[4:]))/blockSize)
			if _, ok := p.reqs[k]; ok {
				s.releaseLocked(p, k)
			}
		}
	case 17: // allowed fast
		if len(pl) >= 4 {
			p.allowedFast[int(binary.BigEndian.Uint32(pl))] = true
		}
	}
	return nil
}

func (s *Session) peerHasLocked(p *peer, i int) {
	if i < 0 || i >= len(s.pieces) || p.has(i) {
		return
	}
	if p.have == nil {
		p.have = make([]byte, len(s.haveBits))
	}
	p.have[i/8] |= 0x80 >> (i % 8)
	p.haveN++
	s.pieces[i].avail++
}

func (s *Session) applyPendingLocked(p *peer) {
	if s.info == nil {
		return
	}
	if p.have == nil {
		p.have = make([]byte, len(s.haveBits))
	}
	if p.haveAll {
		for i := range s.pieces {
			s.peerHasLocked(p, i)
		}
	}
	if len(p.rawBits) == len(s.haveBits) {
		for i := range s.pieces {
			if p.rawBits[i/8]&(0x80>>(i%8)) != 0 {
				s.peerHasLocked(p, i)
			}
		}
	}
	for _, i := range p.pendingHave {
		s.peerHasLocked(p, i)
	}
	p.rawBits, p.pendingHave = nil, nil
	s.updateInterestLocked(p)
	if p.extProto {
		p.send(extMsg(0, s.extHandshakeLocked(p)))
	}
}

func (s *Session) updateInterestLocked(p *peer) {
	if s.info == nil || p.web != nil {
		return
	}
	want := false
	if !s.doneLocked() {
		for i := range s.pieces {
			if !s.pieces[i].have && s.wanted(i) && p.has(i) {
				want = true
				break
			}
		}
	}
	if want && !p.amInterested {
		p.amInterested = true
		p.send(msg(2))
	} else if !want && p.amInterested {
		p.amInterested = false
		p.send(msg(3))
	}
	if want && !p.peerChoking {
		s.fillLocked(p)
	}
}

// ---------- piece picking ----------

func (s *Session) fillLocked(p *peer) {
	if s.info == nil || p.web != nil || s.phase == "checking" || s.doneLocked() {
		return
	}
	if p.peerChoking && len(p.allowedFast) == 0 {
		return
	}
	target := p.pipeline
	if p.snubbed {
		target = 1
	}
	for len(p.reqs) < target {
		pi, bi, ok := s.pickBlockLocked(p)
		if !ok {
			return
		}
		ap := s.pieces[pi].ap
		blk := &ap.blocks[bi]
		if blk.state == 0 {
			blk.state = 1
			ap.free--
		}
		blk.reqs = append(blk.reqs, p)
		k := blockKey(pi, bi)
		p.reqs[k] = time.Now()
		ln := min(int64(blockSize), s.info.PieceLen(pi)-int64(bi)*blockSize)
		p.send(msg3(6, uint32(pi), uint32(bi*blockSize), uint32(ln)))
	}
}

func (s *Session) canRequest(p *peer, i int) bool {
	if !p.has(i) {
		return false
	}
	return !p.peerChoking || p.allowedFast[i]
}

func (s *Session) pickBlockLocked(p *peer) (int, int, bool) {
	// 1. Finish pieces already in flight (fewer partial pieces, faster verification).
	for _, ap := range s.active {
		if ap.webseed || ap.free == 0 || !s.canRequest(p, ap.idx) {
			continue
		}
		for b := ap.hint; b < len(ap.blocks); b++ {
			if ap.blocks[b].state == 0 {
				ap.hint = b + 1
				return ap.idx, b, true
			}
		}
	}
	// 2a. Streaming focus: the pieces right where the player is reading.
	if s.focus >= 0 && s.unclaimed > 0 {
		window := max(4, int((16<<20)/s.info.PieceLength))
		for i := s.focus; i < len(s.pieces) && i < s.focus+window; i++ {
			pc := &s.pieces[i]
			if !pc.have && pc.ap == nil && !pc.verifying && s.canRequest(p, i) && s.wanted(i) {
				ap := s.activateLocked(i, false)
				ap.hint = 1
				return i, 0, true
			}
		}
	}
	// 2. Start a new piece: rarest first (or in order when streaming).
	if s.unclaimed > 0 {
		best := -1
		var bestAvail int32
		var bestRnd uint32
		for i := range s.pieces {
			pc := &s.pieces[i]
			if pc.have || pc.ap != nil || pc.verifying || !s.canRequest(p, i) || !s.wanted(i) {
				continue
			}
			if s.cfg.Sequential {
				best = i
				break
			}
			if best < 0 || pc.avail < bestAvail || (pc.avail == bestAvail && pc.rnd < bestRnd) {
				best, bestAvail, bestRnd = i, pc.avail, pc.rnd
			}
		}
		if best >= 0 {
			ap := s.activateLocked(best, false)
			ap.hint = 1
			return best, 0, true
		}
	}
	// 3. Endgame: nothing unclaimed — race the remaining blocks on several peers.
	if s.unclaimed == 0 {
		var bi, bpi = -1, -1
		var oldest time.Time
		for _, ap := range s.active {
			if !s.canRequest(p, ap.idx) {
				continue
			}
			for b := range ap.blocks {
				blk := &ap.blocks[b]
				if blk.state != 1 || len(blk.reqs) >= s.cfg.DupBlocks || containsPeer(blk.reqs, p) {
					continue
				}
				var at time.Time // web-seed blocks have no peer requests: race them first
				if len(blk.reqs) > 0 {
					at = blk.reqs[0].reqs[blockKey(ap.idx, b)]
				}
				if bpi < 0 || at.Before(oldest) {
					bpi, bi, oldest = ap.idx, b, at
				}
			}
		}
		if bpi >= 0 {
			s.eventEvery("endgame", 20*time.Second, "endgame", "Endgame: racing the last blocks on several peers at once")
			return bpi, bi, true
		}
	}
	return 0, 0, false
}

func containsPeer(l []*peer, p *peer) bool {
	for _, x := range l {
		if x == p {
			return true
		}
	}
	return false
}

func (s *Session) activateLocked(i int, web bool) *activePiece {
	n := int((s.info.PieceLen(i) + blockSize - 1) / blockSize)
	ap := &activePiece{idx: i, blocks: make([]blockState, n), free: n, webseed: web, contributors: map[netip.Addr]bool{}}
	s.pieces[i].ap = ap
	s.unclaimed--
	s.active = append(s.active, ap)
	return ap
}

func (s *Session) deactivateLocked(ap *activePiece) {
	s.pieces[ap.idx].ap = nil
	for i, x := range s.active {
		if x == ap {
			s.active = append(s.active[:i], s.active[i+1:]...)
			break
		}
	}
}

func (s *Session) releaseLocked(p *peer, k uint64) {
	delete(p.reqs, k)
	pi, bi := int(k>>32), int(k&0xffffffff)
	if s.info == nil || pi >= len(s.pieces) {
		return
	}
	ap := s.pieces[pi].ap
	if ap == nil || bi >= len(ap.blocks) {
		return
	}
	blk := &ap.blocks[bi]
	for i, x := range blk.reqs {
		if x == p {
			blk.reqs = append(blk.reqs[:i], blk.reqs[i+1:]...)
			break
		}
	}
	if blk.state == 1 && len(blk.reqs) == 0 {
		blk.state = 0
		ap.free++
		if bi < ap.hint {
			ap.hint = bi
		}
	}
}

func (s *Session) onPiece(p *peer, pl []byte) error {
	if len(pl) < 8 {
		return errors.New("bad piece message")
	}
	pi := int(binary.BigEndian.Uint32(pl))
	begin := int(binary.BigEndian.Uint32(pl[4:]))
	data := pl[8:]
	p.down.Add(int64(len(data)))
	s.downTotal.Add(int64(len(data)))
	s.mu.Lock()
	p.lastData = time.Now()
	p.snubbed = false
	if s.info == nil || pi >= len(s.pieces) || begin%blockSize != 0 {
		s.mu.Unlock()
		return nil
	}
	bi := begin / blockSize
	k := blockKey(pi, bi)
	delete(p.reqs, k)
	pc := &s.pieces[pi]
	ap := pc.ap
	if pc.have || ap == nil || bi >= len(ap.blocks) || ap.blocks[bi].state == 2 ||
		int64(len(data)) != min(int64(blockSize), s.info.PieceLen(pi)-int64(begin)) {
		s.wasted.Add(int64(len(data)))
		if ap != nil && bi < len(ap.blocks) {
			s.releaseLocked(p, k)
		}
		s.fillLocked(p)
		s.mu.Unlock()
		return nil
	}
	blk := &ap.blocks[bi]
	if blk.state == 0 {
		ap.free--
	}
	blk.state = 2
	for _, o := range blk.reqs {
		if o != p {
			delete(o.reqs, k)
			o.send(msg3(8, uint32(pi), uint32(begin), uint32(len(data))))
		}
	}
	blk.reqs = nil
	ap.got++
	ap.writing++
	ap.contributors[p.addr.Addr()] = true
	s.fillLocked(p)
	st := s.st
	off := int64(pi)*s.info.PieceLength + int64(begin)
	s.mu.Unlock()

	if err := st.WriteAt(data, off); err != nil {
		s.fail(fmt.Errorf("disk write failed: %w", err))
		return err
	}
	if s.cfg.Down != nil {
		s.cfg.Down.Wait(s.ctx, int64(len(data)))
	}
	s.mu.Lock()
	ap.writing--
	s.maybeQueueHashLocked(ap)
	s.mu.Unlock()
	return nil
}

func (s *Session) maybeQueueHashLocked(ap *activePiece) {
	if ap.got == len(ap.blocks) && ap.writing == 0 && !ap.queued {
		ap.queued = true
		s.pieces[ap.idx].verifying = true
		select {
		case s.hashCh <- ap.idx:
		default:
			go func() { s.hashCh <- ap.idx }()
		}
	}
}

func (s *Session) hashWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case i := <-s.hashCh:
			ok := s.st.Verify(i)
			s.mu.Lock()
			s.onVerifiedLocked(i, ok)
			s.mu.Unlock()
		}
	}
}

// announceHaveLocked tells every connected peer we now have piece i.
func (s *Session) announceHaveLocked(i int) { s.announceHavesLocked([]int{i}) }

// announceHavesLocked sends a Have for each piece, as one queued write per peer.
func (s *Session) announceHavesLocked(pieces []int) {
	if len(pieces) == 0 || len(s.peers) == 0 {
		return
	}
	var b []byte
	for _, i := range pieces {
		b = append(b, msg(4, byte(i>>24), byte(i>>16), byte(i>>8), byte(i))...)
	}
	for p := range s.peers {
		p.send(b)
	}
}

func (s *Session) onVerifiedLocked(i int, ok bool) {
	pc := &s.pieces[i]
	pc.verifying = false
	ap := pc.ap
	if ap == nil {
		return
	}
	if ok {
		s.deactivateLocked(ap)
		s.unclaimed++ // markHave decrements for unclaimed pieces only when not active
		s.markHaveLocked(i)
		s.announceHaveLocked(i)
		return
	}
	s.hashFails++
	pc.failedAt = time.Now()
	var culprits []string
	for ip := range ap.contributors {
		culprits = append(culprits, ip.String())
		ban := len(ap.contributors) == 1
		for a, pa := range s.known {
			if a.Addr() == ip {
				pa.strikes++
				if pa.strikes >= 3 {
					ban = true
				}
			}
		}
		if ban && !s.banned[ip] {
			s.banned[ip] = true
			s.bans++
			for p := range s.peers {
				if p.addr.Addr() == ip {
					p.close()
				}
			}
		}
	}
	s.event("hash", "Piece %d failed its hash check (data from %s) — downloading it again", i, strings.Join(culprits, ", "))
	if ap.webseed {
		s.deactivateLocked(ap)
		s.unclaimed++
		return
	}
	for b := range ap.blocks {
		ap.blocks[b] = blockState{}
	}
	ap.got, ap.free, ap.hint, ap.queued = 0, len(ap.blocks), 0, false
	ap.contributors = map[netip.Addr]bool{}
}

// ---------- uploading ----------

func (s *Session) onRequest(p *peer, pl []byte) error {
	if len(pl) < 12 {
		return errors.New("bad request")
	}
	pi := int(binary.BigEndian.Uint32(pl))
	begin := int64(binary.BigEndian.Uint32(pl[4:]))
	ln := int(binary.BigEndian.Uint32(pl[8:]))
	s.mu.Lock()
	ok := s.info != nil && pi < len(s.pieces) && s.pieces[pi].have && ln > 0 && ln <= 128<<10 &&
		begin+int64(ln) <= s.info.PieceLen(pi) && (!p.amChoking) && p.upQueued.Load() < 512
	st := s.st
	var off int64
	if ok {
		off = int64(pi)*s.info.PieceLength + begin
	} else if p.fast {
		p.send(msg3(16, uint32(pi), uint32(begin), uint32(ln)))
	}
	s.mu.Unlock()
	if !ok {
		return nil
	}
	buf := make([]byte, 13+ln)
	binary.BigEndian.PutUint32(buf, uint32(9+ln))
	buf[4] = 7
	binary.BigEndian.PutUint32(buf[5:], uint32(pi))
	binary.BigEndian.PutUint32(buf[9:], uint32(begin))
	if err := st.ReadAt(buf[13:], off); err != nil {
		return nil
	}
	p.up.Add(int64(ln))
	s.upTotal.Add(int64(ln))
	p.send(buf)
	return nil
}

// ---------- extensions: metadata + PEX ----------

func (s *Session) onExtended(p *peer, pl []byte) error {
	if len(pl) < 1 {
		return nil
	}
	eid, body := pl[0], pl[1:]
	s.mu.Lock()
	defer s.mu.Unlock()
	switch eid {
	case 0:
		v, err := Decode(body)
		if err != nil {
			return nil
		}
		d, _ := v.(map[string]any)
		if d == nil {
			return nil
		}
		for k, id := range ddict(d, "m") {
			if n, ok := id.(int64); ok {
				p.ext[k] = int(n)
			}
		}
		if n, ok := dint(d, "metadata_size"); ok {
			p.metaSize = int(n)
		}
		if n, ok := dint(d, "reqq"); ok && n > 0 {
			p.reqq = int(min(n, 2000))
		}
		if n, ok := dint(d, "p"); ok {
			p.listenPort = int(n)
			if p.incoming {
				if a, ok := p.listenAddr(); ok {
					s.addPeersLocked([]netip.AddrPort{a}, "incoming")
					if pa := s.known[a]; pa != nil {
						pa.connected = true
					}
				}
			}
		}
		if v := dstr(d, "v"); v != "" && len(v) < 60 {
			p.client = v
		}
		if s.info == nil {
			s.requestMetadataLocked(p)
		}
	case 1: // ut_metadata
		v, n, err := DecodePrefix(body)
		if err != nil {
			return nil
		}
		d, _ := v.(map[string]any)
		mt, _ := dint(d, "msg_type")
		pc, _ := dint(d, "piece")
		switch mt {
		case 0:
			id, ok := p.ext["ut_metadata"]
			if !ok {
				return nil
			}
			if s.info == nil || pc < 0 || int(pc)*blockSize >= len(s.info.Raw) {
				p.send(extMsg(byte(id), Encode(map[string]any{"msg_type": int64(2), "piece": pc})))
				return nil
			}
			raw := s.info.Raw
			chunk := raw[int(pc)*blockSize : min(len(raw), int(pc+1)*blockSize)]
			hdr := Encode(map[string]any{"msg_type": int64(1), "piece": pc, "total_size": int64(len(raw))})
			p.send(extMsg(byte(id), append(hdr, chunk...)))
		case 1:
			s.onMetaDataLocked(p, int(pc), body[n:])
		}
	case 2: // ut_pex
		if s.info != nil && s.info.Private {
			return nil
		}
		v, err := Decode(body)
		if err != nil {
			return nil
		}
		d, _ := v.(map[string]any)
		var list []netip.AddrPort
		list = append(list, parseCompact([]byte(dstr(d, "added")), 6)...)
		list = append(list, parseCompact([]byte(dstr(d, "added6")), 18)...)
		if n := s.addPeersLocked(list, "pex"); n > 0 {
			s.eventEvery("pex", 15*time.Second, "pex", "Peer exchange: %s shared %d new peers", p.addr.Addr(), n)
		}
	}
	return nil
}

func (s *Session) requestMetadataLocked(p *peer) {
	id, ok := p.ext["ut_metadata"]
	if !ok || id == 0 || p.metaSize <= 0 || p.metaSize > 64<<20 || p.metaAsked {
		return
	}
	if s.metaBuf == nil {
		s.metaSize = p.metaSize
		s.metaBuf = make([]byte, p.metaSize)
		s.metaGot = make([]bool, (p.metaSize+blockSize-1)/blockSize)
		s.phase = "fetching metadata"
	}
	if p.metaSize != s.metaSize {
		return
	}
	p.metaAsked = true
	for i, got := range s.metaGot {
		if !got {
			p.send(extMsg(byte(id), Encode(map[string]any{"msg_type": int64(0), "piece": int64(i)})))
		}
	}
}

func (s *Session) onMetaDataLocked(p *peer, pc int, data []byte) {
	if s.info != nil || s.metaBuf == nil || pc < 0 || pc >= len(s.metaGot) {
		return
	}
	off := pc * blockSize
	if off+len(data) > len(s.metaBuf) || (pc < len(s.metaGot)-1 && len(data) != blockSize) {
		return
	}
	copy(s.metaBuf[off:], data)
	s.metaGot[pc] = true
	for _, g := range s.metaGot {
		if !g {
			return
		}
	}
	if infoHashOf(s.metaBuf) != s.meta.InfoHash {
		s.event("meta", "Metadata from peers didn't match the info hash — asking again")
		s.metaBuf, s.metaGot = nil, nil
		for q := range s.peers {
			q.metaAsked = false
		}
		return
	}
	in, err := ParseInfo(s.metaBuf)
	if err != nil {
		s.fail(err)
		return
	}
	if err := s.setInfoLocked(in); err != nil {
		s.fail(err)
		return
	}
	s.metaBuf, s.metaGot = nil, nil
	s.event("meta", "Got metadata in %.1fs: %s, %s in %d pieces of %s", time.Since(s.started).Seconds(), in.Name, human(in.Total), in.NumPieces(), human(in.PieceLength))
}

// ---------- web seeds (BEP 19) ----------

func (s *Session) webseedWorker(ctx context.Context, ws *webseed) {
	for ctx.Err() == nil {
		s.mu.Lock()
		if ws.disabled || s.info == nil || s.phase == "checking" {
			s.mu.Unlock()
			if ws.disabled {
				return
			}
			sleepCtx(ctx, time.Second)
			continue
		}
		if s.doneLocked() {
			s.mu.Unlock()
			return
		}
		run := s.pickWebseedRunLocked()
		if len(run) == 0 {
			s.mu.Unlock()
			sleepCtx(ctx, 2*time.Second)
			continue
		}
		var aps []*activePiece
		for _, i := range run {
			ap := s.activateLocked(i, true)
			for b := range ap.blocks {
				ap.blocks[b].state = 1
			}
			ap.free = 0
			aps = append(aps, ap)
		}
		ws.active++
		if ws.bytes.Load() == 0 && ws.active == 1 {
			s.eventEvery("ws-"+ws.url, time.Hour, "webseed", "Web seed %s joined: fetching %d-piece runs over HTTP, working from the end of the file", ws.pseudo.label, len(run))
		}
		info := s.info
		s.mu.Unlock()

		start := int64(run[0]) * info.PieceLength
		var total int64
		for _, i := range run {
			total += info.PieceLen(i)
		}
		buf := make([]byte, total)
		err := s.fetchWebRange(ctx, ws, info, start, buf)

		s.mu.Lock()
		ws.active--
		if err != nil {
			for _, ap := range aps {
				if s.pieces[ap.idx].ap == ap && ap.got == 0 {
					s.deactivateLocked(ap)
					s.unclaimed++
				} else if s.pieces[ap.idx].ap == ap {
					ap.webseed = false // peers already delivered part of it: let them finish
					for b := range ap.blocks {
						if ap.blocks[b].state == 1 && len(ap.blocks[b].reqs) == 0 {
							ap.blocks[b].state = 0
							ap.free++
						}
					}
					ap.hint = 0
				}
			}
			ws.fails++
			if ws.fails >= 8 {
				ws.disabled = true
				s.event("webseed", "Web seed %s disabled after repeated errors: %s", ws.pseudo.label, shortErr(err))
			}
			s.mu.Unlock()
			sleepCtx(ctx, time.Duration(min(ws.fails, 6))*2*time.Second)
			continue
		}
		ws.fails = 0
		for _, ap := range aps {
			if s.pieces[ap.idx].ap != ap || s.pieces[ap.idx].have {
				continue // peers won the race for this piece
			}
			for b := range ap.blocks {
				if ap.blocks[b].state != 2 {
					for _, o := range ap.blocks[b].reqs {
						delete(o.reqs, blockKey(ap.idx, b))
						bl := min(int64(blockSize), info.PieceLen(ap.idx)-int64(b)*blockSize)
						o.send(msg3(8, uint32(ap.idx), uint32(b*blockSize), uint32(bl)))
					}
					ap.blocks[b].reqs = nil
				}
				ap.blocks[b].state = 2
			}
			ap.got = len(ap.blocks)
			ap.free = 0
			ap.writing++
		}
		st := s.st
		s.mu.Unlock()
		werr := st.WriteAt(buf, start)
		s.mu.Lock()
		for _, ap := range aps {
			if s.pieces[ap.idx].ap == ap {
				ap.writing--
				s.maybeQueueHashLocked(ap)
			}
		}
		s.mu.Unlock()
		if werr != nil {
			s.fail(werr)
			return
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// pickWebseedRunLocked picks consecutive unclaimed pieces the swarm has least of,
// starting from the end so web seeds and peers rarely collide.
func (s *Session) pickWebseedRunLocked() []int {
	best := -1
	var bestAvail int32
	if s.focus >= 0 {
		for i := s.focus; i < len(s.pieces); i++ {
			if pc := &s.pieces[i]; !pc.have && pc.ap == nil && !pc.verifying && s.wanted(i) {
				best = i
				break
			}
		}
	}
	for i := len(s.pieces) - 1; i >= 0 && best < 0; i-- {
		pc := &s.pieces[i]
		if pc.have || pc.ap != nil || pc.verifying || !s.wanted(i) {
			continue
		}
		if s.cfg.Sequential {
			best = i
			for j := 0; j < len(s.pieces); j++ {
				if q := &s.pieces[j]; !q.have && q.ap == nil && !q.verifying {
					best = j
					break
				}
			}
			break
		}
		if best < 0 || pc.avail < bestAvail {
			best, bestAvail = i, pc.avail
			if pc.avail == 0 {
				break
			}
		}
	}
	if best < 0 {
		return nil
	}
	run := []int{best}
	size := s.info.PieceLen(best)
	for j := best + 1; j < len(s.pieces) && size < 4<<20; j++ {
		pc := &s.pieces[j]
		if pc.have || pc.ap != nil || pc.verifying || !s.wanted(j) {
			break
		}
		run = append(run, j)
		size += s.info.PieceLen(j)
	}
	return run
}

func (s *Session) webURL(base string, info *Info, fi int) string {
	if !info.MultiFile {
		if strings.HasSuffix(base, "/") {
			return base + url.PathEscape(info.Name)
		}
		return base
	}
	if !strings.HasSuffix(base, "/") {
		base += "/"
	}
	parts := []string{url.PathEscape(info.Name)}
	for _, c := range info.Files[fi].Path {
		parts = append(parts, url.PathEscape(c))
	}
	return base + strings.Join(parts, "/")
}

func (s *Session) fetchWebRange(ctx context.Context, ws *webseed, info *Info, off int64, buf []byte) error {
	st := &storage{info: info}
	return st.span(off, len(buf), func(fi int, fo int64, lo, hi int) error {
		if isPad(info.Files[fi]) {
			return nil
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.webURL(ws.url, info, fi), nil)
		if err != nil {
			return err
		}
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", fo, fo+int64(hi-lo)-1))
		req.Header.Set("Accept-Encoding", "identity")
		resp, err := s.c.cfg.HTTP.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != 206 && !(resp.StatusCode == 200 && fo == 0) {
			return fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		dst := buf[lo:hi]
		got := 0
		for got < len(dst) {
			n, err := resp.Body.Read(dst[got:])
			got += n
			ws.bytes.Add(int64(n))
			s.downTotal.Add(int64(n))
			if n > 0 && s.cfg.Down != nil {
				s.cfg.Down.Wait(ctx, int64(n))
			}
			if err != nil {
				if err == io.EOF && got == len(dst) {
					break
				}
				if err == io.EOF {
					return io.ErrUnexpectedEOF
				}
				return err
			}
		}
		return nil
	})
}

// ---------- stats ----------

// FileStat is one file of a multi-file torrent.
type FileStat struct {
	Index    int    `json:"index"`
	Path     string `json:"path"`
	Length   int64  `json:"length"`
	Done     int64  `json:"done"`
	Selected bool   `json:"selected"`
}

// FileRange returns a file's offset and length in torrent byte space.
func (s *Session) FileRange(fi int) (off, length int64, path string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.info == nil || fi < 0 || fi >= len(s.info.Files) {
		return 0, 0, "", false
	}
	f := s.info.Files[fi]
	return f.Offset, f.Length, s.st.path(fi), true
}

// PeerStat describes one connection for the UI.
type PeerStat struct {
	Addr      string  `json:"addr"`
	Client    string  `json:"client"`
	Source    string  `json:"source"`
	Down      float64 `json:"down"`
	Up        float64 `json:"up"`
	Progress  float64 `json:"progress"`
	Flags     string  `json:"flags"`
	Reqs      int     `json:"reqs"`
	Encrypted bool    `json:"enc"`
	Incoming  bool    `json:"in"`
}

type Stats struct {
	Name       string         `json:"name"`
	InfoHash   string         `json:"infoHash"`
	Phase      string         `json:"phase"`
	Size       int64          `json:"size"`
	Done       int64          `json:"done"`
	Down       float64        `json:"down"`
	Up         float64        `json:"up"`
	Downloaded int64          `json:"downloaded"`
	Uploaded   int64          `json:"uploaded"`
	Wasted     int64          `json:"wasted"`
	Pieces     int            `json:"pieces"`
	PieceLen   int64          `json:"pieceLen"`
	Have       int            `json:"have"`
	Active     int            `json:"active"`
	Peers      int            `json:"peers"`
	Seeds      int            `json:"seeds"`
	UnchokedUs int            `json:"unchokedUs"`
	Uploading  int            `json:"uploading"`
	HalfOpen   int            `json:"halfOpen"`
	Known      int            `json:"known"`
	Sources    map[string]int `json:"sources"`
	Connected  map[string]int `json:"connected"`
	DHTNodes   int            `json:"dhtNodes"`
	DHTFound   int            `json:"dhtFound"`
	Trackers   []trackerState `json:"trackers"`
	TrackersOK int            `json:"trackersOK"`
	PeerList   []PeerStat     `json:"peerList"`
	Webseeds   []PeerStat     `json:"webseeds"`
	HashFails  int            `json:"hashFails"`
	Bans       int            `json:"bans"`
	MetaPct    float64        `json:"metaPct"`
	Checked    int            `json:"checked"`
	Files      []File         `json:"-"`
	FileList   []FileStat     `json:"files,omitempty"`
	Total      int64          `json:"total"`
	Root       string         `json:"root"`
	Port       int            `json:"port"`
	ExtIP      string         `json:"extIP"`
	UPnP       string         `json:"upnp"`
	Private    bool           `json:"private"`
	Cells      []byte         `json:"-"`
	Act        []byte         `json:"-"`
	Avail      []byte         `json:"-"`
	Encrypted  int            `json:"encrypted"`
}

// Stats snapshots the session; cells ≤ maxCells summarise the piece map.
func (s *Session) Stats(maxCells int, detail bool) Stats {
	port, extIP, upnp, nodes := s.c.Status()
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Stats{Name: s.meta.Name(), InfoHash: s.meta.HexHash(), Phase: s.phase, Down: s.downRate, Up: s.upRate,
		Downloaded: s.downTotal.Load(), Uploaded: s.upTotal.Load(), Wasted: s.wasted.Load(), Peers: len(s.peers),
		HalfOpen: s.halfOpen, Known: len(s.known), DHTNodes: nodes, DHTFound: s.dhtFound, HashFails: s.hashFails,
		Bans: s.bans, Port: port, ExtIP: extIP, UPnP: upnp, Sources: map[string]int{}, Connected: map[string]int{},
		Checked: s.checked}
	for k, v := range s.sources {
		st.Sources[k] = v
	}
	if s.info != nil {
		st.Size, st.Done, st.Pieces, st.PieceLen, st.Have = s.info.Total, s.doneBytes, len(s.pieces), s.info.PieceLength, s.haveCount
		st.Active, st.Private, st.Root = len(s.active), s.info.Private, s.st.Root()
		st.Total = s.info.Total
		if s.want != nil {
			var size, done int64
			for i := range s.pieces {
				if s.want[i] {
					size += s.info.PieceLen(i)
					if s.pieces[i].have {
						done += s.info.PieceLen(i)
					}
				}
			}
			st.Size, st.Done = size, done
		}
		if detail && s.info.MultiFile {
			sel := map[int]bool{}
			for _, f := range s.cfg.Files {
				sel[f] = true
			}
			pl := s.info.PieceLength
			for fi, f := range s.info.Files {
				if isPad(f) {
					continue
				}
				fs := FileStat{Index: fi, Path: strings.Join(f.Path, "/"), Length: f.Length, Selected: s.cfg.Files == nil || sel[fi]}
				if f.Length > 0 {
					for p := int(f.Offset / pl); p <= int((f.Offset+f.Length-1)/pl) && p < len(s.pieces); p++ {
						if s.pieces[p].have {
							lo, hi := max(int64(p)*pl, f.Offset), min(int64(p+1)*pl, f.Offset+f.Length)
							fs.Done += hi - lo
						}
					}
				}
				st.FileList = append(st.FileList, fs)
			}
		}
	} else if s.metaGot != nil {
		got := 0
		for _, g := range s.metaGot {
			if g {
				got++
			}
		}
		st.MetaPct = float64(got) / float64(len(s.metaGot))
	}
	for _, t := range s.trackers {
		if t.ok {
			st.TrackersOK++
		}
		if detail {
			st.Trackers = append(st.Trackers, *t)
		}
	}
	var list []*peer
	for p := range s.peers {
		st.Connected[p.source]++
		if p.isSeed(s) {
			st.Seeds++
		}
		if !p.peerChoking {
			st.UnchokedUs++
		}
		if !p.amChoking {
			st.Uploading++
		}
		if p.encrypted {
			st.Encrypted++
		}
		list = append(list, p)
	}
	if detail {
		sort.Slice(list, func(i, j int) bool {
			if list[i].downRate != list[j].downRate {
				return list[i].downRate > list[j].downRate
			}
			return list[i].upRate > list[j].upRate
		})
		for i, p := range list {
			if i >= 80 {
				break
			}
			st.PeerList = append(st.PeerList, s.peerStatLocked(p))
		}
		for _, ws := range s.webseeds {
			ps := PeerStat{Addr: ws.pseudo.label, Client: "Web seed (HTTP)", Source: "webseed", Down: ws.rate, Reqs: ws.active}
			if ws.disabled {
				ps.Flags = "disabled"
			}
			st.Webseeds = append(st.Webseeds, ps)
		}
	}
	if s.info != nil && maxCells > 0 {
		st.Cells, st.Act, st.Avail = s.cellsLocked(maxCells)
	}
	return st
}

func (s *Session) peerStatLocked(p *peer) PeerStat {
	ps := PeerStat{Addr: p.addr.String(), Client: p.client, Source: p.source, Down: p.downRate, Up: p.upRate,
		Reqs: len(p.reqs), Encrypted: p.encrypted, Incoming: p.incoming}
	if len(s.pieces) > 0 {
		ps.Progress = float64(p.haveN) / float64(len(s.pieces))
	}
	var f []string
	if !p.peerChoking {
		f = append(f, "sending to us")
	} else if p.amInterested {
		f = append(f, "choking us")
	}
	if !p.amChoking {
		f = append(f, "we upload")
	}
	if p.snubbed {
		f = append(f, "snubbed")
	}
	if p.encrypted {
		f = append(f, "encrypted")
	}
	ps.Flags = strings.Join(f, ", ")
	return ps
}

// cellsLocked: per cell, done level 0..10 (11 verifying, 12 failed), activity
// (0 idle, 1 peers, 2 endgame race, 3 web seed) and rarity (min availability).
func (s *Session) cellsLocked(maxCells int) (cells, act, avail []byte) {
	n := len(s.pieces)
	nc := min(n, maxCells)
	if nc == 0 {
		return nil, nil, nil
	}
	cells, act, avail = make([]byte, nc), make([]byte, nc), make([]byte, nc)
	now := time.Now()
	for c := 0; c < nc; c++ {
		lo, hi := c*n/nc, (c+1)*n/nc
		if hi <= lo {
			hi = lo + 1
		}
		var done float64
		minAv := int32(255)
		for i := lo; i < hi; i++ {
			pc := &s.pieces[i]
			switch {
			case pc.have:
				done++
			case pc.ap != nil:
				done += float64(pc.ap.got) / float64(len(pc.ap.blocks))
				a := byte(1)
				if pc.ap.webseed {
					a = 3
				} else if s.unclaimed == 0 {
					a = 2
				}
				if a > act[c] {
					act[c] = a
				}
			}
			if !pc.have && pc.avail < minAv {
				minAv = pc.avail
			}
		}
		lvl := byte(math.Round(done / float64(hi-lo) * 10))
		if hi-lo == 1 {
			pc := &s.pieces[lo]
			if pc.verifying {
				lvl = 11
			} else if !pc.have && now.Sub(pc.failedAt) < 5*time.Second {
				lvl = 12
			}
		}
		cells[c] = lvl
		avail[c] = byte(min(minAv, 255))
	}
	return
}

// AddPeer lets callers inject a known peer (e.g. "ip:port" from the user).
func (s *Session) AddPeer(addr string) error {
	ap, err := netip.ParseAddrPort(addr)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.addPeersLocked([]netip.AddrPort{ap}, "manual")
	return nil
}

var clientCodes = map[string]string{
	"qB": "qBittorrent", "TR": "Transmission", "UT": "µTorrent", "UM": "µTorrent Mac", "LT": "libtorrent",
	"lt": "rTorrent", "DE": "Deluge", "BI": "BiglyBT", "AZ": "Vuze", "BC": "BitComet", "FD": "Free Download Manager",
	"KT": "KTorrent", "WW": "WebTorrent", "VX": "Velox", "GL": "Glutton", "BT": "BitTorrent", "XL": "Xunlei", "SD": "Thunder",
	"TX": "Tixati", "PI": "PicoTorrent", "FW": "FrostWire", "AG": "Ares", "BW": "BitWombat", "MG": "MediaGet",
	"XF": "Xfplay", "LW": "LimeWire", "TL": "Tribler", "GT": "go torrent", "RZ": "RezTorrent", "HL": "Halite",
	"BN": "Baidu Netdisk", "MO": "MonoTorrent", "AR": "Arctic", "ML": "MLDonkey", "PD": "Pando", "Gp": "Gopeed",
}

func clientName(id [20]byte) string {
	if id[0] == '-' && id[7] == '-' {
		code := string(id[1:3])
		name, ok := clientCodes[code]
		if !ok {
			name = code
		}
		v := strings.TrimRight(string(id[3:7]), "0")
		if v != "" {
			return name + " " + strings.Join(strings.Split(v, ""), ".")
		}
		return name
	}
	if id[0] == 'M' && id[2] == '-' {
		return "Mainline"
	}
	if strings.HasPrefix(string(id[:]), "TIX") {
		return "Tixati"
	}
	return "Unknown"
}

var _ = os.Getpid
