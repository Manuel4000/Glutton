package engine

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Manuel4000/Glutton/internal/disk"
)

type Status string

const (
	StatusQueued    Status = "queued"
	StatusProbing   Status = "probing"
	StatusRunning   Status = "downloading"
	StatusPaused    Status = "paused"
	StatusVerifying Status = "verifying"
	StatusDone      Status = "completed"
	StatusSeeding   Status = "seeding"
	StatusError     Status = "error"
)

const (
	partSuffix  = ".part"
	unknownEnd  = int64(math.MaxInt64)
	alignTo     = 64 << 10
	readBufSize = 512 << 10
	flushAt     = 256 << 10
	tick        = 250 * time.Millisecond
)

// Options describe one download. URLs[0] is the primary source, the rest are mirrors.
type Options struct {
	URLs       []string          `json:"urls"`
	Headers    map[string]string `json:"headers,omitempty"`
	Dir        string            `json:"dir,omitempty"`
	Filename   string            `json:"filename,omitempty"`
	MaxConns   int               `json:"maxConns,omitempty"`
	InitConns  int               `json:"initConns,omitempty"`
	Sequential bool              `json:"sequential,omitempty"`
	Checksum   string            `json:"checksum,omitempty"` // "sha256:<hex>", md5, sha1, sha512
	RateLimit  int64             `json:"rateLimit,omitempty"`
	Static     bool              `json:"static,omitempty"`   // classic fixed N-way split (for comparison)
	Torrent    string            `json:"torrent,omitempty"`  // base64 .torrent file
	Metalink   string            `json:"metalink,omitempty"` // base64 .meta4/.metalink file
	SumSource  string            `json:"sumSource,omitempty"`
	Pieces     *PieceHashes      `json:"pieces,omitempty"` // per-piece hashes (Metalink) for self-repair
	ZipEntries []string          `json:"zipEntries,omitempty"`
	Files      []int             `json:"files,omitempty"`     // torrent: which files to download (nil = all)
	Quality    string            `json:"quality,omitempty"`   // video pages: auto | best | 1080 | 720 | 480 | 360 | audio | mp3 | fmt:<id>[+<id>]
	Video      *VideoSpec        `json:"video,omitempty"`     // video pages: what was chosen, and progress of each stream
	ChunkSize  int64             `json:"chunkSize,omitempty"` // ask for at most this many bytes per request (YouTube throttles bigger ones)
	NoHunt     bool              `json:"noHunt,omitempty"`    // skip mirror, checksum and edge hunting (signed one-off URLs)
}

type segment struct {
	mu    sync.Mutex
	start int64
	pos   int64 // the frontier: every byte before it is on disk
	end   int64
	w     *worker // guarded by Download.mu

	// Tail race: a second connection fetching the same bytes. Both write only
	// past the frontier, so whichever is ahead does the writing.
	racer      *worker // guarded by Download.mu
	raceOrig   int     // guarded by Download.mu
	raceETA    float64 // guarded by Download.mu
	raceLogged bool    // guarded by Download.mu
	race       bool    // guarded by mu
	winner     int     // guarded by mu: id of the connection that finished the piece
}

func (s *segment) bounds() (int64, int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pos, s.end
}

type worker struct {
	id         int
	seg        *segment
	mirror     *mirror
	cancel     context.CancelFunc
	connAt     time.Time
	connBytes  atomic.Int64
	lastBytes  int64
	speed      float64
	lastByteAt atomic.Int64
	evicted    atomic.Bool
	backoff    bool
	serving    bool                     // the server accepted the current request and is sending data
	conn       atomic.Pointer[net.Conn] // the socket serving the current request
	rttUs      uint32                   // the kernel's round-trip estimate (Linux), µs
	ooo        uint32                   // packets that arrived out of order on this socket
	hasOOO     bool
}

type mirror struct {
	orig      string
	resolved  string
	host      string
	active    int
	fails     int
	deadUntil time.Time
	bad       bool
	badReason string
	bytes     atomic.Int64
	connSpeed float64
}

func (m *mirror) url() string {
	if m.resolved != "" {
		return m.resolved
	}
	return m.orig
}

type fetchErr struct {
	status     int
	msg        string
	fatal      bool
	throttle   bool
	retryAfter time.Duration
	page       bool   // a web page came instead of the file (page.go)
	title      string // what that page called itself
}

func (e *fetchErr) Error() string { return e.msg }

// Download is one transfer, driven by its own controller goroutine.
type Download struct {
	ID  string
	mgr *Manager

	mu       sync.Mutex
	opts     Options
	status   Status
	errMsg   string
	warn     string
	size     int64
	rangeOK  bool
	probed   bool
	filename string
	dir      string
	etag     string
	lastMod  string
	resolved string
	segs     []*segment
	workers  map[int]*worker
	nextWID  int
	mirrors  []*mirror
	file     *os.File
	eof      bool

	// What a power cut can't take back (see durable.go).
	dur     durable
	durSet  bool
	durGen  uint64
	snapSeq uint64
	syncing atomic.Bool

	ctx     context.Context
	cancel  context.CancelFunc
	runDone chan struct{}
	wg      sync.WaitGroup
	fatalCh chan error
	wake    chan struct{} // a connection finished: check now whether the file is complete
	limiter *Limiter

	done atomic.Int64
	recv atomic.Int64

	tlsFull, tlsResumed atomic.Int64 // TLS handshakes, and how many resumed a session

	// stats
	speed      float64
	lastRecv   int64
	secRecv    int64
	secAt      time.Time
	history    []float64
	peakConns  int
	addedAt    time.Time
	startedAt  time.Time
	finishedAt time.Time
	activeSecs float64
	verify     string
	ttfb       float64 // EWMA seconds
	failStreak int
	lastErr    string
	lastDone   int64
	evictions  int
	steals     int
	races      int     // tail races won by the second connection
	typConn    float64 // typical per-connection speed, remembered for the tail
	shareCap   int     // connections allowed while lending bandwidth to a download closer to done (0 = no cap)
	preShare   int     // connection target before lending

	// adaptive concurrency
	target      int
	maxConns    int
	phase       string // slowstart | probe | hold | fixed
	winStart    time.Time
	winRecv     int64
	prevWin     float64
	lastAdded   int
	holdUntil   time.Time
	throttledAt time.Time
	stallSkips  int     // speed windows skipped in a row because everything stalled
	winDead     float64 // seconds in this window with nothing arriving at all
	tickRecv    int64
	tickAt      time.Time
	thr         throttleState  // after a "too many" (see throttle.go)
	segFlush    sync.WaitGroup // HLS/DASH: the last run's flush of its pieces (segdurable.go)
	segActive   atomic.Int32   // HLS/DASH pieces in flight
	bugged      atomic.Bool    // a connection hit a bug (see guard.go)
	segPeak     atomic.Int32
	serving     int       // connections receiving data right now
	linkShut    bool      // the link takes no new connections (linkexpiry.go)
	linkExp     time.Time // when a signed link says it stops working
	carried     int       // pieces finished by a neighbour's connection after the link shut
	pageOK      bool      // the download is a web page, asked for as one (page.go)
	connCap     int       // the server let only this many connections stream (it sent a page to more)
	peakServing int
	bestSpeed   float64
	bestTarget  int
	learned     bool
	lastEvict   time.Time

	g        Greed
	events   []Event
	newConns int // connections opened since the last "opened" event

	// BitTorrent
	kind string
	bt   btState

	// source hunting
	first       *http.Response // probe response reused as the first connection
	firstCancel context.CancelFunc
	foundSum    string
	sumSrc      string
	huntDone    chan struct{}
	repairs     int
	piecesOK    bool
	focus       atomic.Int64 // streaming: byte offset the player wants next (-1 none)
	dedupPath   string       // an identical file already on disk
	extracted   string

	vid videoState // video pages: the streams being downloaded
	ph  *prehash   // hashes of the finished start of the file, kept up to date

	diag limitDiag // what kind of speed limit the server has

	tcpInfoAt time.Time // last time each socket's tcp_info was read

	hlsCells func(nc int) ([]byte, []byte) // HLS streams: the map, one square per segment
}

// tryDedup finishes instantly when an identical file (same SHA-256) is already on disk.
func (d *Download) tryDedup(src string) bool {
	d.mu.Lock()
	if d.file != nil {
		d.file.Close()
		d.file = nil
	}
	part, final := d.partPath(), d.finalPath()
	d.mu.Unlock()
	os.Remove(part)
	if _, err := os.Stat(final); err == nil {
		final = uniquePath(final, nil)
	}
	if err := copyFile(src, final); err != nil {
		return false
	}
	d.mu.Lock()
	d.filename = filepath.Base(final)
	d.done.Store(d.size)
	d.status, d.verify, d.finishedAt, d.speed = StatusDone, "ok", time.Now(), 0
	d.segs = nil
	d.eventLocked("done", "You already have an identical file (%s) — reused it instead of downloading %s", src, HumanBytes(float64(d.size)))
	d.mu.Unlock()
	d.mgr.markDirty()
	d.mgr.notifyDone(d)
	return true
}

func (d *Download) eventLocked(kind, format string, args ...any) {
	d.events = append(d.events, Event{T: time.Now().UnixMilli(), K: kind, M: fmt.Sprintf(format, args...)})
	if len(d.events) > 300 {
		d.events = d.events[len(d.events)-200:]
	}
}

func (d *Download) event(kind, format string, args ...any) {
	d.mu.Lock()
	d.eventLocked(kind, format, args...)
	d.mu.Unlock()
}

func (d *Download) finalPath() string { return filepath.Join(d.dir, d.filename) }
func (d *Download) partPath() string  { return d.finalPath() + partSuffix }

// ---------- lifecycle ----------

func (d *Download) start() {
	d.mu.Lock()
	if d.cancel != nil {
		d.mu.Unlock()
		return
	}
	d.ctx, d.cancel = context.WithCancel(context.Background())
	d.runDone = make(chan struct{})
	d.fatalCh = make(chan error, 1)
	d.wake = make(chan struct{}, 1)
	d.errMsg = ""
	d.failStreak = 0
	if d.probed {
		d.status = StatusRunning
	} else {
		d.status = StatusProbing
	}
	d.mu.Unlock()
	go d.run()
}

// stop halts the transfer and leaves it in status st (paused/queued).
func (d *Download) stop(st Status) {
	d.mu.Lock()
	cancel, ch := d.cancel, d.runDone
	d.mu.Unlock()
	if cancel != nil {
		cancel()
		<-ch
	}
	d.mu.Lock()
	if d.status != StatusDone && d.status != StatusError {
		d.status = st
	}
	d.mu.Unlock()
}

func (d *Download) run() {
	defer func() {
		d.mu.Lock()
		d.cancel = nil
		if d.first != nil {
			d.first.Body.Close()
			d.firstCancel()
			d.first = nil
		}
		d.mu.Unlock()
		close(d.runDone)
		d.mgr.onRunEnded()
	}()
	if d.isTorrent() {
		d.runTorrent()
		return
	}
	d.mu.Lock()
	kind := d.kind
	d.mu.Unlock()
	switch kind {
	case "zip":
		d.runZip()
		return
	case "video":
		d.runVideo()
		return
	}
	if err := d.prepare(); err != nil {
		if d.ctx.Err() == nil {
			d.event("error", "%s", err.Error())
			d.setError(err.Error())
		}
		return
	}
	d.mu.Lock()
	sum := d.opts.Checksum
	if sum == "" {
		sum = d.foundSum
	}
	size := d.size
	d.mu.Unlock()
	if p := d.mgr.findByHash(sum, size); p != "" && d.tryDedup(p) {
		return
	}
	ph := d.startPrehash()
	d.mu.Lock()
	d.ph = ph
	d.mu.Unlock()
	if d.loop() {
		d.finalize()
	} else if ph != nil {
		// Paused or failed: the next run hashes from the start anyway, so
		// stop now rather than catch up. Not waiting for it: on Windows its
		// last read can sit behind the pause's flush, which locks the file
		// (measured: pausing took 2.4 s instead of a fraction of one), and its
		// handle doesn't stop the file being deleted (disk.OpenRead).
		ph.halt.Store(true)
	}
}

func (d *Download) setError(msg string) {
	d.mu.Lock()
	d.status = StatusError
	d.errMsg = msg
	d.mu.Unlock()
	d.mgr.markDirty()
}

// prepare probes the server (once), opens the file and lays out segments.
func (d *Download) prepare() error {
	d.mu.Lock()
	probed := d.probed
	d.mu.Unlock()
	if !probed {
		for attempt := 0; ; attempt++ {
			err := d.probe()
			var fe *fetchErr
			if err == nil {
				break
			}
			if !errors.As(err, &fe) || !fe.throttle || !d.probeThrottled(d.ctx, fe, attempt) {
				if fe != nil {
					return errors.New(fe.msg)
				}
				return err
			}
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.mirrors) == 0 {
		for i, u := range d.opts.URLs {
			m := &mirror{orig: u, host: hostOf(u)}
			if i == 0 {
				m.resolved = d.resolved
			}
			d.mirrors = append(d.mirrors, m)
		}
	}
	if err := os.MkdirAll(d.dir, 0o755); err != nil {
		return fmt.Errorf("cannot create folder: %w", err)
	}
	// Resume only if the part file on disk matches what we recorded.
	fi, statErr := os.Stat(d.partPath())
	partOK := statErr == nil && d.rangeOK && (d.size <= 0 || fi.Size() == d.size)
	if !partOK {
		d.segs = nil
		d.done.Store(0)
		if statErr == nil {
			os.Remove(d.partPath())
		}
	} else if len(d.segs) == 0 && d.done.Load() > 0 && d.done.Load() < d.size {
		d.done.Store(0) // lost piece map: start over
	}
	f, err := disk.OpenRW(d.partPath())
	if err != nil {
		return fmt.Errorf("cannot open file: %w", err)
	}
	disk.Sparse(f) // a part file from an older Glutton too (see disk.Allocate)
	if d.size > 0 {
		if fi, _ := f.Stat(); fi.Size() != d.size {
			if free, ok := freeSpace(d.dir); ok && free < d.size-fi.Size() {
				f.Close()
				return fmt.Errorf("not enough space: this file needs %s and its folder's drive has %s free. Free up some space and try again",
					HumanBytes(float64(d.size)), HumanBytes(float64(free)))
			}
			if err := disk.Allocate(f, d.size); err != nil {
				f.Close()
				if disk.IsFull(err) {
					return errDiskFull
				}
				return fmt.Errorf("cannot allocate %s on disk: %w", HumanBytes(float64(d.size)), err)
			}
		}
	}
	d.file = f
	d.g = d.mgr.greed()
	maxC := d.opts.MaxConns
	if maxC <= 0 {
		maxC = d.mgr.Settings().MaxConns
	}
	if maxC <= 0 {
		maxC = d.g.MaxConns
	}
	if !d.rangeOK {
		maxC = 1
	}
	d.maxConns = maxC

	if len(d.segs) == 0 && d.done.Load() == 0 {
		switch {
		case d.size == 0:
		case !d.rangeOK:
			end := d.size
			if end < 0 {
				end = unknownEnd
			}
			d.segs = []*segment{{start: 0, pos: 0, end: end}}
		case d.opts.Static:
			n := int64(maxC)
			part := d.size / n
			if part < d.g.MinSteal {
				n = max(1, d.size/d.g.MinSteal)
				part = d.size / n
			}
			for i := int64(0); i < n; i++ {
				s, e := i*part, (i+1)*part
				if i == n-1 {
					e = d.size
				}
				d.segs = append(d.segs, &segment{start: s, pos: s, end: e})
			}
		case d.opts.Sequential:
			chunk := int64(4 << 20)
			for s := int64(0); s < d.size; s += chunk {
				d.segs = append(d.segs, &segment{start: s, pos: s, end: min(s+chunk, d.size)})
			}
		default:
			// Dynamic segmentation: one piece; new connections split the slowest piece.
			d.segs = []*segment{{start: 0, pos: 0, end: d.size}}
		}
		d.forgetProgressLocked()
		d.settleLocked(d.snapshotLocked()) // nothing fetched yet: nothing to lose
	}

	// Concurrency plan.
	init := d.opts.InitConns
	if init <= 0 {
		init = d.mgr.Settings().InitConns
	}
	if init <= 0 {
		init = d.g.InitConns
	}
	d.phase = "slowstart"
	if d.opts.InitConns <= 0 {
		if p, ok := d.mgr.profile(hostOf(d.opts.URLs[0])); ok {
			init = p.Conns
			d.phase = "probe"
			d.learned = true
		}
	}
	if init <= 0 {
		init = 8
	}
	resumed := d.done.Load() > 0
	if d.opts.Static {
		init = len(d.segs)
		d.phase = "fixed"
	}
	if d.size >= 0 && d.size < 2*d.g.MinSteal {
		init = 1
	}
	d.target = max(1, min(init, d.maxConns))
	switch {
	case !d.rangeOK:
		d.eventLocked("info", "Server can't split this file — using one connection")
	case d.opts.Static:
		d.eventLocked("info", "Classic mode: %d fixed pieces, no re-splitting", d.target)
	case d.learned:
		d.eventLocked("learn", "Starting at %d connections — what worked best on %s last time", d.target, hostOf(d.opts.URLs[0]))
	default:
		d.eventLocked("ramp", "Starting with %d connections (%s mode, up to %d)", d.target, d.g.Name, d.maxConns)
	}
	d.linkShut = false
	d.noteExpiryLocked(time.Now())
	if resumed && d.size > 0 {
		d.eventLocked("info", "Resuming: %s of %s already on disk", HumanBytes(float64(d.done.Load())), HumanBytes(float64(d.size)))
	}
	d.status = StatusRunning
	d.startedAt = time.Now()
	d.winStart = time.Now()
	d.winRecv = d.recv.Load()
	d.prevWin = 0
	d.secAt = time.Now()
	d.secRecv = d.recv.Load()
	d.lastRecv = d.recv.Load()
	d.limiter = NewLimiter(d.opts.RateLimit)
	return nil
}

func (d *Download) probe() error {
	d.mu.Lock()
	u, chunk := d.opts.URLs[0], d.opts.ChunkSize
	d.mu.Unlock()
	set := d.mgr.Settings()
	if d.opts.NoHunt {
		set.Hunt = false
	}
	if ps := d.mgr.spread.Paths(); len(ps) > 1 {
		var names []string
		for _, p := range ps {
			names = append(names, p.Label)
		}
		d.event("net", "Eating from %d networks at once (%s) — each new connection goes to whichever is delivering more", len(ps), strings.Join(names, " + "))
	}
	if set.Hunt && d.mgr.greed().SpreadIPs && !d.mgr.spread.proxied() { // through a proxy, the proxy picks the route
		go func() {
			ctx, cancel := context.WithTimeout(d.ctx, 6*time.Second)
			defer cancel()
			host, port := hostOf(u), "443"
			if pu, err := url.Parse(u); err == nil {
				if pu.Port() != "" {
					port = pu.Port()
				} else if pu.Scheme == "http" {
					port = "80"
				}
			}
			if r := d.mgr.spread.HuntEdges(ctx, d.mgr.client, host, port); r.Total > 1 {
				var parts []string
				for _, src := range []string{"system DNS", "Cloudflare", "Google", "other regions", "IPv6"} {
					if n := r.BySource[src]; n > 0 {
						if src == "other regions" {
							parts = append(parts, fmt.Sprintf("%d more by asking as if from %d places around the world", n, len(elsewhere)))
						} else {
							parts = append(parts, fmt.Sprintf("%s %d", src, n))
						}
					}
				}
				if r.Answering > 0 {
					d.event("spread", "Edge hunt: %s has %d server addresses (%s); %d answered, in %d–%d ms — new connections go to whichever is fastest",
						host, r.Total, strings.Join(parts, ", "), r.Answering, r.Fastest.Milliseconds(), r.Slowest.Milliseconds())
				} else {
					d.event("spread", "Edge hunt: %s has %d server addresses (%s) — new connections go to whichever is fastest", host, r.Total, strings.Join(parts, ", "))
				}
			}
		}()
	}
	ctx, cancel := context.WithCancel(d.ctx)
	req, err := http.NewRequestWithContext(d.trace(ctx, nil), http.MethodGet, u, nil)
	if err != nil {
		cancel()
		return fmt.Errorf("invalid URL: %w", err)
	}
	d.applyHeaders(req)
	// Open-ended range: the probe doubles as the first connection (saves a round trip).
	if chunk > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", chunk-1))
	} else {
		req.Header.Set("Range", "bytes=0-")
	}
	req.Header.Set("Want-Repr-Digest", "sha-512=3, sha-256=10")
	req.Header.Set("Want-Digest", "SHA-256;q=1, SHA-512;q=0.5, MD5;q=0.1")
	timer := time.AfterFunc(45*time.Second, cancel)
	t0 := time.Now()
	resp, err := d.mgr.client.Do(req)
	timer.Stop()
	if err != nil {
		cancel()
		return fmt.Errorf("could not reach server: %s", cleanNetErr(err))
	}
	keep := false
	defer func() {
		if !keep {
			resp.Body.Close()
			cancel()
		}
	}()

	size, rangeOK := int64(-1), false
	switch {
	case resp.StatusCode == http.StatusPartialContent:
		if st, _, total, ok := parseContentRange(resp.Header.Get("Content-Range")); ok && total >= 0 && st == 0 {
			size, rangeOK = total, true
			keep = true
		}
	case resp.StatusCode == http.StatusOK:
		size = resp.ContentLength
		keep = true
	case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		if _, _, total, ok := parseContentRange(resp.Header.Get("Content-Range")); ok && total == 0 {
			size = 0
		}
		if size != 0 {
			return errors.New(friendlyStatus(resp.StatusCode))
		}
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable:
		return &fetchErr{status: resp.StatusCode, msg: friendlyStatus(resp.StatusCode), throttle: true, retryAfter: parseRetryAfter(resp.Header)}
	default:
		return errors.New(friendlyStatus(resp.StatusCode))
	}

	final := resp.Request.URL.String()
	if keep && isPage(resp) {
		d.mu.Lock()
		browser, named := d.fromBrowser(), wantsFile(d.opts.Filename)
		d.mu.Unlock()
		if browser || named || wantsFile(u) || wantsFile(final) {
			keep = false
			return errors.New(pageErr(pageTitle(resp.Body), browser))
		}
		d.mu.Lock()
		d.pageOK = true // a page is what was asked for
		d.mu.Unlock()
	}
	d.mu.Lock()
	needName, dir, want := d.filename == "", d.dir, d.opts.Filename
	d.mu.Unlock()
	var fn string
	if needName {
		if want == "" {
			want = filenameFrom(resp, final, u)
		}
		fn = filepath.Base(uniquePath(filepath.Join(dir, sanitizeFilename(want)), d.mgr.pathTakenBy(d)))
	}
	sum, src := digestFromHeaders(resp.Header, resp.StatusCode == 200)
	links := parseLinks(resp.Header, resp.Request.URL)

	d.mu.Lock()
	defer d.mu.Unlock()
	d.size, d.rangeOK = size, rangeOK
	d.etag = resp.Header.Get("ETag")
	d.lastMod = resp.Header.Get("Last-Modified")
	if final != u {
		d.resolved = final
	}
	if needName {
		d.filename = fn
	}
	d.probed = true
	if keep {
		d.first, d.firstCancel = resp, cancel
	}
	d.ttfb = time.Since(t0).Seconds()
	if !rangeOK {
		d.warn = "server does not support resuming or splitting — using a single connection"
	}
	if final != u {
		d.eventLocked("info", "Redirected to %s", hostOf(final))
	}
	if rangeOK {
		d.eventLocked("info", "Server supports byte ranges: %s, resumable — first bytes already flowing (%.0f ms)", HumanBytes(float64(size)), d.ttfb*1000)
	} else if size >= 0 {
		d.eventLocked("info", "Server sends %s in one stream (no ranges)", HumanBytes(float64(size)))
	} else {
		d.eventLocked("info", "Server didn't say how big the file is — streaming until it ends")
	}
	if d.opts.Checksum == "" && sum != "" {
		d.foundSum, d.sumSrc = sum, src
		d.eventLocked("hash", "Found a %s checksum in %s — the file will be verified automatically", strings.ToUpper(strings.SplitN(sum, ":", 2)[0]), src)
	}
	if len(links.mirrors) > 0 && rangeOK && !d.opts.NoHunt {
		have := map[string]bool{}
		for _, x := range d.opts.URLs {
			have[x] = true
		}
		added := 0
		for _, m := range links.mirrors {
			if !have[m] && len(d.opts.URLs) < 12 {
				d.opts.URLs = append(d.opts.URLs, m)
				have[m] = true
				added++
			}
		}
		if added > 0 {
			d.eventLocked("mirror", "Server advertised %d mirror%s (Metalink/HTTP) — downloading from all of them at once", added, plural(added))
		}
	}
	if links.torrent != "" {
		d.eventLocked("info", "This file is also published as a torrent: %s", links.torrent)
	}
	d.huntDone = make(chan struct{})
	if d.opts.Checksum == "" && d.foundSum == "" && set.Hunt && size > 1<<20 {
		go func(url, name, ua string, done chan struct{}) {
			defer close(done)
			ctx, cancel := context.WithTimeout(d.ctx, 12*time.Second)
			defer cancel()
			sum, src := d.mgr.hfFileSum(ctx, d.opts.URLs[0]), "Hugging Face" // the Hub says, for its big files
			if sum == "" {
				sum, src = huntChecksum(ctx, d.mgr.client, url, name, ua)
			}
			if sum != "" {
				d.mu.Lock()
				d.foundSum, d.sumSrc = sum, src
				d.eventLocked("hash", "Found this file's %s in %s — it will be verified when done", strings.ToUpper(strings.SplitN(sum, ":", 2)[0]), src)
				size := d.size
				d.mu.Unlock()
				if p := d.mgr.findByHash(sum, size); p != "" {
					d.mu.Lock()
					d.dedupPath = p
					d.mu.Unlock()
				}
				d.mgr.markDirty()
			}
		}(final, d.filename, set.UserAgent, d.huntDone)
	} else {
		close(d.huntDone)
	}
	d.mgr.markDirty()
	return nil
}

// trace watches a request's connection: which socket serves it (for the
// kernel's view of it) and whether its TLS handshake resumed a session.
func (d *Download) trace(ctx context.Context, w *worker) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(i httptrace.GotConnInfo) {
			if w != nil {
				w.conn.Store(&i.Conn)
			}
		},
		TLSHandshakeDone: func(cs tls.ConnectionState, err error) {
			if err != nil {
				return
			}
			if cs.DidResume {
				d.tlsResumed.Add(1)
			} else {
				d.tlsFull.Add(1)
			}
		},
	})
}

func (d *Download) applyHeaders(req *http.Request) {
	ua := d.mgr.Settings().UserAgent
	if ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	for k, v := range d.opts.Headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Accept-Encoding", "identity")
	d.mgr.hfAuth(req) // gated and private Hugging Face files (never sent to the storage it redirects to)
}

// loop is the controller. Returns true when the file is complete.
func (d *Download) loop() bool {
	t := time.NewTicker(tick)
	defer t.Stop()
	lastSave := time.Now()
	last := time.Now()
	d.control(last, tick.Seconds()) // open the first connections immediately
	for {
		select {
		case <-d.ctx.Done():
			d.wg.Wait()
			d.closeFile()
			d.mgr.markDirty()
			return false
		case err := <-d.fatalCh:
			d.cancel()
			d.wg.Wait()
			d.closeFile()
			d.setError(err.Error())
			return false
		case <-d.wake:
			if d.complete() && !d.needsRepair() {
				d.cancel()
				d.wg.Wait()
				return true
			}
		case now := <-t.C:
			d.mu.Lock()
			dup := d.dedupPath
			d.dedupPath = ""
			d.mu.Unlock()
			if dup != "" {
				d.cancel()
				d.wg.Wait()
				if d.tryDedup(dup) {
					return false
				}
			}
			dt := now.Sub(last).Seconds()
			last = now
			d.control(now, dt)
			if d.complete() {
				if d.needsRepair() {
					continue
				}
				d.cancel()
				d.wg.Wait()
				return true
			}
			// Not more often: on Windows a flush holds up the writes to the
			// file while it runs, so frequent ones make a fast download only
			// as fast as the disk (measured: 0.5 s became 2.4 s for 512 MB).
			if now.Sub(lastSave) > 2*time.Second && d.checkpoint() {
				lastSave = now
			}
		}
	}
}

func (d *Download) complete() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.size == 0 {
		return true
	}
	if d.eof {
		return true
	}
	if d.size < 0 {
		return false
	}
	for _, s := range d.segs {
		if p, e := s.bounds(); p < e {
			return false
		}
	}
	return true
}

// needsRepair checks per-piece hashes (from a Metalink) and re-queues only the
// corrupted pieces instead of failing the whole download.
func (d *Download) needsRepair() bool {
	d.mu.Lock()
	ph, f, size, ok := d.opts.Pieces, d.file, d.size, d.piecesOK
	d.mu.Unlock()
	if ph == nil || ok || f == nil || size <= 0 {
		return false
	}
	bad := badPieces(f, size, ph)
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(bad) == 0 {
		d.piecesOK = true
		d.eventLocked("hash", "All %d pieces match their %s hashes", len(ph.Hashes), strings.ToUpper(ph.Type))
		return false
	}
	d.ph.invalidate()
	d.repairs++
	if d.repairs > 4 {
		d.piecesOK = true // give up repairing; the whole-file check will report it
		return false
	}
	var n int64
	for _, r := range bad {
		d.segs = append(d.segs, &segment{start: r[0], pos: r[0], end: r[1]})
		d.dur.segs = append(d.dur.segs, r)
		n += r[1] - r[0]
	}
	sort.Slice(d.segs, func(i, j int) bool { return d.segs[i].start < d.segs[j].start })
	d.done.Add(-n)
	d.eventLocked("hash", "Self-repair: %d corrupted piece%s (%s) found — re-downloading just those, not the whole file", len(bad), plural(len(bad)), HumanBytes(float64(n)))
	return true
}

// control runs every tick: measures, evicts slow/stalled connections,
// adapts the connection count, and spawns workers.
func (d *Download) control(now time.Time, dt float64) {
	d.mu.Lock()
	defer d.mu.Unlock()

	recv := d.recv.Load()
	inst := float64(recv-d.lastRecv) / dt
	d.lastRecv = recv
	d.speed = ewma(d.speed, inst, 0.2)
	if now.Sub(d.secAt) >= time.Second {
		v := float64(recv-d.secRecv) / now.Sub(d.secAt).Seconds()
		d.history = append(d.history, v)
		if len(d.history) > 90 {
			d.history = d.history[len(d.history)-90:]
		}
		d.secRecv, d.secAt = recv, now
	}
	d.activeSecs += dt
	if done := d.done.Load(); done != d.lastDone {
		d.lastDone = done
		d.failStreak = 0
	}

	// Per-connection speeds and mirror speeds.
	mirrorSum := map[*mirror]float64{}
	mirrorN := map[*mirror]int{}
	active := 0
	for _, w := range d.workers {
		b := w.connBytes.Load()
		w.speed = ewma(w.speed, float64(b-w.lastBytes)/dt, 0.3)
		w.lastBytes = b
		if w.seg != nil && w.cancel != nil {
			active++
			mirrorSum[w.mirror] += w.speed
			mirrorN[w.mirror]++
		}
	}
	for m, s := range mirrorSum {
		m.connSpeed = ewma(m.connSpeed, s/float64(mirrorN[m]), 0.3)
	}
	if active > d.peakConns {
		d.peakConns = active
	}
	if med := d.medianConnSpeedLocked(); med > 0 && active >= 3 {
		d.typConn = ewma(d.typConn, med, 0.2)
	}

	// The kernel's view of each socket, once a second.
	if now.Sub(d.tcpInfoAt) >= time.Second {
		d.tcpInfoAt = now
		for _, w := range d.workers {
			if c := w.conn.Load(); c != nil && w.cancel != nil {
				if st, ok := connTCPInfo(*c); ok {
					w.rttUs, w.ooo, w.hasOOO = st.RTTus, st.OutOfOrder, st.HasOOO
				}
			}
		}
	}

	if !d.linkShut && !d.linkExp.IsZero() && now.After(d.linkExp) {
		d.shutLinkLocked("its signature expired at " + d.linkExp.Local().Format("15:04:05"))
	}
	if d.linkShut && len(d.workers) == 0 && d.size > 0 && d.done.Load() < d.size {
		d.sendFatal(d.linkGoneErrLocked())
	}

	// Stalled connections: reconnect (unless the link takes no new ones:
	// then a quiet connection may still wake up, and nothing can replace it).
	for _, w := range d.workers {
		if !d.linkShut && w.cancel != nil && !w.backoff && now.Sub(w.connAt) > d.g.Stall &&
			now.Sub(time.Unix(0, w.lastByteAt.Load())) > d.g.Stall {
			w.evicted.Store(true)
			w.cancel()
			d.eventLocked("evict", "Connection #%d went silent for %.0fs — reconnecting", w.id, d.g.Stall.Seconds())
		}
	}

	if !d.opts.Static && d.rangeOK && !d.linkShut {
		d.evictSlowLocked(now)
		d.adaptLocked(now, active)
		d.shedLocked(now, active)
	}

	d.settleRacesLocked()

	// Prune finished, unowned pieces.
	kept := d.segs[:0]
	for _, s := range d.segs {
		if p, e := s.bounds(); p < e || s.w != nil || s.racer != nil {
			kept = append(kept, s)
		}
	}
	for i := len(kept); i < len(d.segs); i++ {
		d.segs[i] = nil
	}
	d.segs = kept

	// Spawn workers up to target, each with work already assigned.
	for len(d.workers) < d.target && !d.linkShut {
		w := &worker{id: d.nextWID}
		seg := d.assignLocked(w)
		if seg == nil {
			break
		}
		d.nextWID++
		d.workers[w.id] = w
		d.wg.Add(1)
		d.newConns++
		go d.runWorker(w, seg)
	}
	if _, needs := d.focusSegLocked(); needs && d.rangeOK && !d.linkShut && len(d.workers) < d.maxConns+2 {
		w := &worker{id: d.nextWID}
		if seg := d.assignLocked(w); seg != nil {
			d.nextWID++
			d.workers[w.id] = w
			d.wg.Add(1)
			go d.runWorker(w, seg)
		}
	}
	if d.newConns > 0 && (d.newConns >= 4 || len(d.workers) <= 4) {
		d.eventLocked("split", "Opened %d connection%s, each taking a slice of the slowest remaining piece", d.newConns, plural(d.newConns))
		d.newConns = 0
	}
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

func ewma(prev, cur, a float64) float64 {
	if prev == 0 {
		return cur
	}
	return prev*(1-a) + cur*a
}

// adaptLocked probes for the best connection count, like TCP slow start + AIMD:
// double while throughput grows >15%, then add 2 at a time while it grows >5%,
// roll back additions that don't pay off, and hold (re-probing periodically).
func (d *Download) adaptLocked(now time.Time, active int) {
	// Evaluation window scales with latency: long enough for new TCP streams
	// to leave slow start, short enough to ramp quickly on low-latency links.
	window := math.Min(math.Max(10*d.ttfb, 1.2), 6)
	// Dead time: ticks in which nothing at all arrived, on any connection.
	// (Bytes are counted at least every 100 ms while they flow.)
	if r := d.recv.Load(); active > 0 && r == d.tickRecv && !d.tickAt.IsZero() {
		d.winDead += now.Sub(d.tickAt).Seconds()
	} else {
		d.tickRecv = r
	}
	d.tickAt = now
	el := now.Sub(d.winStart).Seconds()
	if d.shareCap > 0 { // lending bandwidth: the slowdown is deliberate, don't learn from it
		d.winStart, d.winRecv, d.prevWin = now, d.recv.Load(), 0
		return
	}
	if el < window {
		return
	}
	cur := float64(d.recv.Load()-d.winRecv) / el
	prev := d.prevWin
	dead := d.winDead
	d.winStart, d.winRecv, d.prevWin, d.winDead = now, d.recv.Load(), cur, 0
	if prev > 0 && (cur < prev*0.2 || dead > el/4) && d.stallSkips < 2 && active > 0 {
		// Almost nothing arrived on any connection: a stall on the network
		// (Wi-Fi, a hiccup on the route), not something the number of
		// connections did. Judging this window would blame the last change
		// ("more connections stopped helping, -100%"); compare the next one
		// with the speed before the stall instead. At most twice in a row, so
		// a server that really slows to a crawl is still judged.
		d.stallSkips++
		d.prevWin = prev
		if d.stallSkips == 1 {
			d.eventLocked("ramp", "Nothing arrived on any connection for %.1fs — a stall on the network, not the connection count, so measuring again before changing anything", max(dead, el*(1-cur/prev)))
		}
		return
	}
	d.stallSkips = 0
	if cur > d.bestSpeed*1.02 {
		d.bestSpeed, d.bestTarget = cur, d.target
	}
	// Only grow when every slot actually has work (otherwise we are in the tail).
	saturated := active >= d.target
	if !d.throttledAt.IsZero() && now.Sub(d.throttledAt) < 30*time.Second {
		// Don't add connections the server just refused — but still work out
		// what limits the speed, counting only connections actually streaming
		// (the others are waiting to be refused).
		if dead < el/20 {
			d.diagnoseLocked(now, d.serving, cur)
		}
		return
	}
	gain := 0.0
	if prev > 0 {
		gain = cur/prev - 1
	}
	g := d.g
	ceiling := d.maxConns
	if d.shareCap > 0 {
		ceiling = min(ceiling, d.shareCap)
	}
	grow := func(n int) bool {
		n = min(n, ceiling-d.target)
		if n > 0 && saturated {
			d.target += n
			d.lastAdded = n
			return true
		}
		d.lastAdded = 0
		return false
	}
	mb := cur / (1 << 20)
	switch d.phase {
	case "slowstart":
		if prev == 0 || gain > g.SlowGain {
			before := d.target
			if grow(d.target) {
				if prev == 0 {
					d.eventLocked("ramp", "%.1f MB/s with %d connections — doubling to %d", mb, before, d.target)
				} else {
					d.eventLocked("ramp", "Speed +%.0f%% (%.1f MB/s) — doubling to %d connections", gain*100, mb, d.target)
				}
			}
		} else {
			d.phase = "probe"
			if gain < g.ProbeGain && d.lastAdded > 0 {
				d.target = max(1, d.target-d.lastAdded/2)
				d.lastAdded = 0
				d.phase, d.holdUntil = "hold", now.Add(15*time.Second)
				d.eventLocked("ramp", "More connections stopped helping (%+.0f%%) — settling at %d", gain*100, d.target)
			} else if grow(max(2, d.target/8)) {
				d.eventLocked("ramp", "Speed +%.0f%% — fine-tuning upward to %d connections", gain*100, d.target)
			}
		}
	case "probe":
		switch {
		case prev == 0 || gain > g.ProbeGain:
			if grow(max(2, d.target/8)) {
				d.eventLocked("ramp", "Speed +%.0f%% (%.1f MB/s) — trying %d connections", gain*100, mb, d.target)
			}
		case gain < g.Rollback && d.lastAdded > 0:
			d.target = max(1, d.target-d.lastAdded)
			d.lastAdded = 0
			d.phase, d.holdUntil = "hold", now.Add(20*time.Second)
			d.eventLocked("ramp", "Speed fell %.0f%% — rolling back to %d connections", -gain*100, d.target)
		default:
			d.lastAdded = 0
			d.phase, d.holdUntil = "hold", now.Add(20*time.Second)
			d.eventLocked("ramp", "Holding at %d connections (%.1f MB/s) — will re-test in 20s", d.target, mb)
		}
	case "hold":
		if now.After(d.holdUntil) {
			d.phase = "probe"
			if grow(2) {
				d.eventLocked("ramp", "Re-testing: trying %d connections", d.target)
			}
		}
	}
	if dead < el/20 {
		// Name the limit only from windows where data kept flowing: a short
		// hiccup (Windows holds writes while it flushes the file to disk)
		// dents a window by a tenth or two, enough to mislead the comparison.
		d.diagnoseLocked(now, active, cur)
	}
}

// evictSlowLocked restarts a connection running far below its peers: a fresh
// connection often lands on a better route / CDN node or a faster mirror.
func (d *Download) evictSlowLocked(now time.Time) {
	if now.Sub(d.lastEvict) < 3*time.Second {
		return
	}
	var speeds []float64
	var cands []*worker
	for _, w := range d.workers {
		if w.seg != nil && w.cancel != nil && !w.backoff && now.Sub(w.connAt) > 4*time.Second {
			speeds = append(speeds, w.speed)
			cands = append(cands, w)
		}
	}
	if len(speeds) < 3 {
		return
	}
	sort.Float64s(speeds)
	med := speeds[len(speeds)/2]
	var worst *worker
	// Under a cap on the total (diag.go), the connections share one fixed
	// speed: replacing a slow one can't raise it, only costs a new request
	// (and with a link that limits requests, or expires, loses the stream).
	// Only connections that have all but stopped are replaced then.
	shared := d.diag.kind == "total"
	for _, w := range cands {
		if shared && w.speed > 16<<10 {
			continue
		}
		if w.speed < d.g.EvictRatio*med && (worst == nil || w.speed < worst.speed) {
			p, e := w.seg.bounds()
			if float64(e-p)/math.Max(w.speed, 1) > 4 {
				worst = w
			}
		}
	}
	if worst != nil {
		worst.evicted.Store(true)
		worst.cancel()
		d.lastEvict = now
		d.evictions++
		d.eventLocked("evict", "Replaced slow connection #%d (%s/s vs %s/s median) — a fresh one may get a better route", worst.id, HumanBytes(worst.speed), HumanBytes(med))
		return
	}
	// The kernel's round-trip times catch a connection that went the long way
	// round before its speed alone would condemn it.
	var rtts []float64
	for _, w := range cands {
		if w.rttUs > 0 {
			rtts = append(rtts, float64(w.rttUs))
		}
	}
	if len(rtts) < 3 {
		return
	}
	sort.Float64s(rtts)
	medRTT := rtts[len(rtts)/2]
	for _, w := range cands {
		r := float64(w.rttUs)
		if w.speed < 0.6*med && r > 3*medRTT && r-medRTT > 20000 {
			p, e := w.seg.bounds()
			if float64(e-p)/math.Max(w.speed, 1) > 4 && (worst == nil || w.rttUs > worst.rttUs) {
				worst = w
			}
		}
	}
	if worst != nil {
		worst.evicted.Store(true)
		worst.cancel()
		d.lastEvict = now
		d.evictions++
		d.eventLocked("evict", "Replaced connection #%d: its packets take %.0f ms to come back, the others %.0f ms — a long way round", worst.id, float64(worst.rttUs)/1000, medRTT/1000)
	}
}

// shedLocked closes surplus connections when the target drops (a rollback, or
// lending bandwidth to another download): without it, connections would only
// go away as their pieces finished, which with work stealing can be never.
// Their pieces go back in the pool for the connections that stay.
func (d *Download) shedLocked(now time.Time, active int) {
	excess := active - d.target
	if d.shareCap == 0 {
		excess -= 2 // leave room for streaming's extra focus connection
	}
	if excess <= 0 {
		return
	}
	lending := d.shareCap > 0 // all at once; a rollback goes gradually
	var cands []*worker
	for _, w := range d.workers {
		if w.seg != nil && w.cancel != nil && !w.backoff && !w.evicted.Load() && (lending || now.Sub(w.connAt) > 2*time.Second) {
			cands = append(cands, w)
		}
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].speed < cands[j].speed })
	n := max(1, excess/2)
	if lending {
		n = excess
	}
	for _, w := range cands[:min(len(cands), n)] {
		w.evicted.Store(true) // the worker sees it's surplus and exits
		w.cancel()
	}
}

// ---------- scheduling ----------

// assignLocked gives w a piece of the file: an unowned piece if any, otherwise it
// steals the tail of the piece that will take longest to finish.
func (d *Download) assignLocked(w *worker) *segment {
	// Streaming: a player is waiting on the focus byte — serve it first.
	if fs, needs := d.focusSegLocked(); needs && d.rangeOK {
		f := d.focus.Load()
		if fs.w == nil {
			fs.mu.Lock()
			if fs.pos < f && f-fs.pos > 256<<10 {
				// leave the bytes before the focus for later, start right at it
				ns := &segment{start: f, pos: f, end: fs.end}
				fs.end = f
				fs.mu.Unlock()
				d.insertSegLocked(ns)
				ns.w, w.seg = w, ns
				return ns
			}
			fs.mu.Unlock()
			fs.w, w.seg = w, fs
			return fs
		}
		fs.mu.Lock()
		if f > fs.pos && fs.end-f > 64<<10 {
			ns := &segment{start: f, pos: f, end: fs.end, w: w}
			fs.end = f
			fs.mu.Unlock()
			d.insertSegLocked(ns)
			w.seg = ns
			d.steals++
			return ns
		}
		fs.mu.Unlock()
	}
	for _, s := range d.segs { // sorted by start → in-order preference
		if s.w != nil {
			continue
		}
		if p, e := s.bounds(); p < e {
			s.w, w.seg = w, s
			return s
		}
	}
	if d.opts.Static || !d.rangeOK || d.size <= 0 {
		return nil
	}
	victim, split := d.pickVictimLocked()
	if victim == nil {
		return d.raceLocked(w)
	}
	victim.mu.Lock()
	if split <= victim.pos || split >= victim.end-d.g.MinSteal/2 {
		victim.mu.Unlock()
		return nil
	}
	ns := &segment{start: split, pos: split, end: victim.end, w: w}
	oldEnd := victim.end
	victim.end = split
	vpos := victim.pos
	victim.mu.Unlock()
	if v := victim.w; v != nil && v.speed > 0 && time.Since(v.connAt) > 2*time.Second {
		eta := float64(oldEnd-vpos) / v.speed
		d.eventLocked("split", "#%d was %.0fs from done — new connection takes %s of its piece", v.id, eta, HumanBytes(float64(oldEnd-split)))
	}
	d.insertSegLocked(ns)
	w.seg = ns
	d.steals++
	return ns
}

func (d *Download) insertSegLocked(ns *segment) {
	i := sort.Search(len(d.segs), func(i int) bool { return d.segs[i].start > ns.start })
	d.segs = append(d.segs, nil)
	copy(d.segs[i+1:], d.segs[i:])
	d.segs[i] = ns
}

func (d *Download) avgConnSpeedLocked() float64 {
	sum, n := 0.0, 0
	for _, w := range d.workers {
		if w.seg != nil && w.speed > 0 {
			sum += w.speed
			n++
		}
	}
	if n == 0 {
		return 0
	}
	return sum / float64(n)
}

// pickVictimLocked chooses the piece with the largest time-to-finish and the split
// point at which victim and newcomer are expected to finish together.
func (d *Download) pickVictimLocked() (*segment, int64) {
	avg := d.avgConnSpeedLocked()
	setup := math.Max(d.ttfb, 0.15)
	var best *segment
	var bestETA float64
	var bestPos, bestRem int64
	var bestV float64
	now := time.Now()
	for _, s := range d.segs {
		if s.w == nil || s.racer != nil {
			continue
		}
		p, e := s.bounds()
		rem := e - p
		if rem < 2*d.g.MinSteal {
			continue
		}
		v := s.w.speed
		if now.Sub(s.w.connAt) < 700*time.Millisecond || s.w.cancel == nil {
			v = 0 // not measured yet
		}
		var eta float64
		switch {
		case v > 0:
			eta = float64(rem) / v
		case avg > 0:
			eta = float64(rem) / avg
		default:
			eta = float64(rem) // unknown speeds: prefer the largest piece
		}
		if best == nil || eta > bestETA {
			best, bestETA, bestPos, bestRem, bestV = s, eta, p, rem, v
		}
	}
	if best == nil {
		return nil, 0
	}
	// A new connection costs ~2 round-trips of setup; skip if not worth it.
	if avg > 0 && bestETA < 2*setup+0.5 {
		return nil, 0
	}
	frac := 0.5
	ns := avg
	if bestV > 0 && ns > 0 {
		// victim keeps x bytes: x/v = (rem-x)/ns + setup
		x := bestV * (float64(bestRem)/ns + setup) / (1 + bestV/ns)
		frac = math.Min(0.9, math.Max(0.1, x/float64(bestRem)))
	}
	split := bestPos + int64(frac*float64(bestRem))
	split = (split + alignTo - 1) / alignTo * alignTo
	if split-bestPos < d.g.MinSteal/2 || bestPos+bestRem-split < d.g.MinSteal {
		return nil, 0
	}
	return best, split
}

// release detaches w from the piece, whichever role it had.
func (s *segment) release(w *worker) {
	if s.w == w {
		s.w = nil
	}
	if s.racer == w {
		s.racer = nil
	}
}

func (d *Download) medianConnSpeedLocked() float64 {
	var v []float64
	for _, w := range d.workers {
		if w.seg != nil && w.cancel != nil && w.speed > 0 && time.Since(w.connAt) > 700*time.Millisecond {
			v = append(v, w.speed)
		}
	}
	if len(v) == 0 {
		return 0
	}
	sort.Float64s(v)
	return v[len(v)/2]
}

// raceLocked is the HTTP endgame. When nothing is left worth splitting, a
// spare connection re-fetches the bytes of the piece that will finish last,
// and whichever connection reaches the end first wins. The loser's bytes are
// thrown away: a few megabytes of the server's bandwidth to stop one slow
// route from holding the whole file hostage.
func (d *Download) raceLocked(w *worker) *segment {
	if d.g.RaceMax <= 0 || d.opts.Static || !d.rangeOK || d.size <= 0 {
		return nil
	}
	// What a fresh connection can expect. Not the median of who is left: in
	// the tail that may be the straggler itself.
	med := d.typConn
	if med <= 0 && d.activeSecs > 0 && d.peakConns > 0 { // too quick to measure: average so far
		med = float64(d.recv.Load()) / d.activeSecs / float64(d.peakConns)
	}
	if med <= 0 {
		return nil
	}
	setup := math.Max(d.ttfb, 0.15)
	now := time.Now()
	var best *segment
	var bestETA float64
	var bestRem int64
	for _, s := range d.segs {
		o := s.w
		if o == nil || s.racer != nil || o.cancel == nil || o.backoff || now.Sub(o.connAt) < time.Second {
			continue
		}
		p, e := s.bounds()
		rem := e - p
		if rem <= 0 || rem > d.g.RaceMax {
			continue
		}
		eta := math.Inf(1) // silent for a while: stalled, whatever its average says
		if silent := now.Sub(time.Unix(0, o.lastByteAt.Load())).Seconds(); o.speed > 1 && silent < math.Max(1, 5*setup) {
			eta = float64(rem) / o.speed
		}
		// Only worth it if a fresh connection at a typical speed clearly wins.
		if eta < 1.5*(setup+float64(rem)/med)+0.5 {
			continue
		}
		if best == nil || eta > bestETA {
			best, bestETA, bestRem = s, eta, rem
		}
	}
	if best == nil {
		return nil
	}
	best.racer, best.raceOrig, best.raceETA, best.raceLogged = w, best.w.id, bestETA, false
	best.mu.Lock()
	best.race, best.winner = true, -1
	best.mu.Unlock()
	w.seg = best
	if math.IsInf(bestETA, 1) {
		d.eventLocked("race", "Racing the tail: #%d has stalled with %s left — #%d is fetching the same bytes, first to finish wins", best.raceOrig, HumanBytes(float64(bestRem)), w.id)
	} else {
		d.eventLocked("race", "Racing the tail: #%d needs ~%.0fs for its last %s — #%d is fetching the same bytes, first to finish wins", best.raceOrig, bestETA, HumanBytes(float64(bestRem)), w.id)
	}
	return best
}

// settleRacesLocked ends finished races: the losing connection is cut, and
// the result goes in the log.
func (d *Download) settleRacesLocked() {
	for _, s := range d.segs {
		if s.racer == nil && (s.raceLogged || s.raceETA == 0) {
			continue
		}
		s.mu.Lock()
		done, raced, win := s.pos >= s.end, s.race, s.winner
		s.mu.Unlock()
		if !done || !raced {
			continue
		}
		for _, x := range []*worker{s.w, s.racer} {
			if x != nil && x.cancel != nil {
				x.evicted.Store(true)
				x.cancel()
			}
		}
		if s.raceLogged {
			continue
		}
		s.raceLogged = true
		switch {
		case win >= 0 && win != s.raceOrig:
			d.races++
			if math.IsInf(s.raceETA, 1) {
				d.eventLocked("race", "Tail race won by #%d — #%d had stalled", win, s.raceOrig)
			} else {
				d.eventLocked("race", "Tail race won by #%d — #%d was still ~%.0fs from done", win, s.raceOrig, s.raceETA)
			}
		case win == s.raceOrig:
			d.eventLocked("race", "Tail race: #%d got there first after all", win)
		}
	}
}

// pickMirrorLocked prefers the source with the best expected per-connection speed
// given how many connections already use it.
func (d *Download) pickMirrorLocked(now time.Time) *mirror {
	var best *mirror
	bestScore := -1.0
	avg := 0.0
	for _, m := range d.mirrors {
		avg = math.Max(avg, m.connSpeed)
	}
	for _, m := range d.mirrors {
		if m.bad || now.Before(m.deadUntil) {
			continue
		}
		sp := m.connSpeed
		if sp == 0 {
			sp = math.Max(avg, 1) * 1.1 // untried mirrors get a chance
		}
		score := sp / float64(m.active+1)
		if score > bestScore {
			best, bestScore = m, score
		}
	}
	if best == nil { // everything cooling down: take the one that recovers first
		for _, m := range d.mirrors {
			if !m.bad && (best == nil || m.deadUntil.Before(best.deadUntil)) {
				best = m
			}
		}
	}
	return best
}

// ---------- workers ----------

// testPanicWorker makes connections of the downloads it picks panic (tests only).
var testPanicWorker atomic.Pointer[func(*Download) bool]

func (d *Download) runWorker(w *worker, seg *segment) {
	defer d.wg.Done()
	defer d.guard("a connection")
	failures := 0
	for {
		if f := testPanicWorker.Load(); f != nil && (*f)(d) {
			panic("test: a bug in a connection")
		}
		if d.ctx.Err() != nil {
			d.dropWorker(w, seg)
			return
		}
		if seg == nil {
			d.mu.Lock()
			if len(d.workers) > d.target || d.linkShut { // shut: a new request would be refused
				delete(d.workers, w.id)
				d.mu.Unlock()
				d.dropWorker(w, nil)
				return
			}
			seg = d.assignLocked(w)
			if seg == nil {
				delete(d.workers, w.id)
				d.mu.Unlock()
				return
			}
			d.mu.Unlock()
		}
		d.mu.Lock()
		m := d.pickMirrorLocked(time.Now())
		if m == nil {
			d.mu.Unlock()
			d.dropWorker(w, seg)
			d.sendFatal(errors.New("all download sources failed: " + d.lastErrSafe()))
			return
		}
		cctx, cancel := context.WithCancel(d.ctx)
		w.mirror, w.cancel, w.connAt = m, cancel, time.Now()
		w.connBytes.Store(0)
		w.lastBytes, w.speed, w.backoff = 0, 0, false
		w.lastByteAt.Store(time.Now().UnixNano())
		m.active++
		src := m.url()
		d.mu.Unlock()

		err := d.fetch(cctx, w, seg, m, src)
		cancel()

		d.mu.Lock()
		m.active--
		d.notServingLocked(w)
		w.cancel = nil
		seg.release(w)
		if w.seg != nil && w.seg != seg { // it carried on into a neighbour's piece
			w.seg.release(w)
		}
		w.seg = nil
		seg = nil
		evicted := w.evicted.Swap(false)
		var fe *fetchErr
		if err == nil {
			m.fails = 0
			failures = 0
			d.mu.Unlock()
			continue
		}
		if d.ctx.Err() != nil {
			d.mu.Unlock()
			continue
		}
		if evicted {
			d.mu.Unlock()
			continue // slow or stalled: reconnect immediately
		}
		if !errors.As(err, &fe) {
			fe = &fetchErr{msg: cleanNetErr(err)}
		}
		d.lastErr = fe.msg
		if fe.fatal {
			d.mu.Unlock()
			d.dropWorker(w, nil)
			d.sendFatal(fe)
			return
		}
		failures++
		if fe.throttle {
			// Not a broken server: it wants fewer or slower requests. This
			// connection waits (below) and asks again, unless the cap now
			// says it's one too many.
			if ferr := d.throttledLocked(fe, time.Now()); ferr != nil {
				d.mu.Unlock()
				d.dropWorker(w, nil)
				d.sendFatal(ferr)
				return
			}
		} else {
			d.failStreak++
			m.fails++
		}
		if fe.throttle {
		} else if m.fails >= 3 {
			m.deadUntil = time.Now().Add(min(time.Duration(5<<min(m.fails-3, 4))*time.Second, 60*time.Second))
			if len(d.mirrors) > 1 {
				d.eventLocked("mirror", "Source %s keeps failing (%s) — resting it for %s", m.host, fe.msg, time.Until(m.deadUntil).Round(time.Second))
			}
		}
		if fe.status == 401 || fe.status == 403 || fe.status == 410 || fe.page {
			m.resolved = "" // signed redirect may have expired: re-resolve
			if d.serving > 0 && len(d.mirrors) == 1 {
				// Refused while others still stream: the link expired, or
				// it allows only so many at once. Keep what's open.
				if fe.page {
					d.connCap = d.serving
					d.shutLinkLocked(fmt.Sprintf("it sent a web page to one more: it lets %d stream at a time, as file hosts' free downloads usually do", d.serving))
				} else {
					d.shutLinkLocked(fmt.Sprintf("the server refused a new one with %d while %d kept streaming", fe.status, d.serving))
				}
			}
			if d.linkShut {
				d.mu.Unlock()
				d.dropWorker(w, nil)
				return
			}
			if d.serving == 0 && failures >= 3 && (d.done.Load() > 0 || fe.page) {
				d.mu.Unlock()
				d.dropWorker(w, nil)
				d.mu.Lock()
				err := d.linkGoneErrLocked()
				if fe.page {
					err = errors.New(pageErr(fe.title, d.fromBrowser()))
				}
				d.mu.Unlock()
				d.sendFatal(err)
				return
			}
		}
		if !fe.throttle && (failures == 1 || failures%5 == 0) { // refusals are summed up in "throttle" events
			d.eventLocked("error", "Connection #%d: %s — retrying", w.id, fe.msg)
		}
		streak := d.failStreak
		w.backoff = true
		d.mu.Unlock()

		if streak > 40 {
			d.dropWorker(w, nil)
			d.sendFatal(fmt.Errorf("too many failures: %s", fe.msg))
			return
		}
		wait := time.Duration(math.Min(float64(400*time.Millisecond)*math.Pow(2, float64(failures-1)), float64(20*time.Second)))
		wait += time.Duration(rand.Int64N(int64(300 * time.Millisecond)))
		if fe.retryAfter > wait {
			wait = min(fe.retryAfter, 2*time.Minute)
		}
		select {
		case <-d.ctx.Done():
		case <-time.After(wait):
		}
		// Too many workers after a throttle? exit instead of retrying.
		d.mu.Lock()
		w.backoff = false
		d.mu.Unlock()
	}
}

func (d *Download) lastErrSafe() string {
	if d.lastErr == "" {
		return "unknown error"
	}
	return d.lastErr
}

func (d *Download) dropWorker(w *worker, seg *segment) {
	d.mu.Lock()
	if seg != nil {
		seg.release(w)
	}
	w.seg = nil
	delete(d.workers, w.id)
	wake := d.wake
	d.mu.Unlock()
	select { // the last connection to leave usually means the file is done: don't wait for the tick
	case wake <- struct{}{}:
	default:
	}
}

func (d *Download) sendFatal(err error) {
	select {
	case d.fatalCh <- err:
	default:
	}
}

var bufPool = sync.Pool{New: func() any { b := make([]byte, readBufSize); return &b }}

// fetch downloads [pos,end) of seg from m, writing straight to its file offset.
// end may shrink while running (another connection stole the tail).
func (d *Download) fetch(ctx context.Context, w *worker, s *segment, m *mirror, src string) error {
	pos, end := s.bounds()
	if pos >= end {
		return nil
	}
	d.mu.Lock()
	rangeOK, size, etag, lastMod := d.rangeOK, d.size, d.etag, d.lastMod
	first, firstCancel := d.first, d.firstCancel
	if first != nil && pos == 0 && m == d.mirrors[0] {
		d.first = nil
	} else {
		first = nil
	}
	d.mu.Unlock()
	if first != nil {
		defer firstCancel()
		defer first.Body.Close()
		stop := context.AfterFunc(ctx, func() { first.Body.Close() })
		defer stop()
		d.mu.Lock()
		d.servingLocked(w, time.Now())
		d.mu.Unlock()
		return d.readBody(ctx, w, s, m, first, pos, respTo(first, end))
	}
	req, err := http.NewRequestWithContext(d.trace(ctx, w), http.MethodGet, src, nil)
	if err != nil {
		return &fetchErr{msg: err.Error(), fatal: true}
	}
	d.applyHeaders(req)
	if c := d.opts.ChunkSize; rangeOK && c > 0 && end != unknownEnd && end-pos > c {
		end = pos + c // the rest of the segment comes in the next request
	}
	if rangeOK {
		if end == unknownEnd {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", pos))
		} else {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", pos, end-1))
		}
		if etag != "" && !strings.HasPrefix(etag, "W/") {
			req.Header.Set("If-Range", etag)
		} else if lastMod != "" {
			req.Header.Set("If-Range", lastMod)
		}
	}
	t0 := time.Now()
	resp, err := d.mgr.client.Do(req)
	if err != nil {
		return &fetchErr{msg: cleanNetErr(err)}
	}
	defer resp.Body.Close()
	ttfb := time.Since(t0).Seconds()
	d.mu.Lock()
	d.ttfb = ewma(d.ttfb, ttfb, 0.2)
	d.mu.Unlock()

	primary := m == d.mirrors[0]
	d.mu.Lock()
	pageOK := d.pageOK
	d.mu.Unlock()
	if !pageOK && isPage(resp) {
		// An error page ("one download at a time", "limit reached"), not
		// the file: refused, however it's dressed.
		title := pageTitle(resp.Body)
		msg := "the server sent a web page instead of the file"
		if title != "" {
			msg += ` ("` + title + `")`
		}
		return &fetchErr{status: resp.StatusCode, msg: msg, page: true, title: title}
	}
	switch resp.StatusCode {
	case http.StatusPartialContent:
		st, _, total, ok := parseContentRange(resp.Header.Get("Content-Range"))
		if !ok || st != pos {
			return &fetchErr{msg: "server sent the wrong byte range"}
		}
		if size > 0 && total > 0 && total != size {
			d.mu.Lock()
			if !m.bad {
				d.eventLocked("mirror", "Dropped %s: it serves a different file (size mismatch)", m.host)
			}
			m.bad, m.badReason = true, "different file size"
			d.mu.Unlock()
			return &fetchErr{msg: "mirror has a different file (size mismatch)"}
		}
	case http.StatusOK:
		if rangeOK && pos != 0 {
			if primary && req.Header.Get("If-Range") != "" {
				return &fetchErr{msg: "the file changed on the server since this download started — restart it from scratch", fatal: true}
			}
			d.mu.Lock()
			m.bad, m.badReason = true, "no range support"
			d.mu.Unlock()
			return &fetchErr{msg: "mirror ignored the byte range"}
		}
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		return &fetchErr{status: resp.StatusCode, msg: friendlyStatus(resp.StatusCode), throttle: true, retryAfter: parseRetryAfter(resp.Header)}
	default:
		return &fetchErr{status: resp.StatusCode, msg: friendlyStatus(resp.StatusCode)}
	}
	d.mu.Lock()
	d.servingLocked(w, time.Now())
	d.mu.Unlock()
	return d.readBody(ctx, w, s, m, resp, pos, respEnd(resp, end))
}

// respEnd is where a response's bytes stop: the end of its Content-Range, or end.
func respEnd(resp *http.Response, end int64) int64 {
	if resp.StatusCode == http.StatusPartialContent {
		if _, e, _, ok := parseContentRange(resp.Header.Get("Content-Range")); ok && e >= 0 && e+1 < end {
			return e + 1
		}
	}
	return end
}

// respTo is where a response really stops (the first one usually covers the
// whole file, however small its piece has become since): past its own piece
// it can still carry on into an orphaned one (linkexpiry.go).
func respTo(resp *http.Response, fallback int64) int64 {
	if resp.StatusCode == http.StatusPartialContent {
		if _, e, _, ok := parseContentRange(resp.Header.Get("Content-Range")); ok && e >= 0 {
			return e + 1
		}
	}
	return fallback
}

// readBody streams a response into segment s, stopping wherever s now ends.
// at is the file offset of the response's first byte; end is where this
// response stops, which can be before the segment's end. When two connections
// race for the same piece, each only writes the bytes past the frontier.
func (d *Download) readBody(ctx context.Context, w *worker, s *segment, m *mirror, resp *http.Response, at, end int64) error {
	bp := bufPool.Get().(*[]byte)
	defer bufPool.Put(bp)
	buf := *bp
	fill := 0
	lastFlush := time.Now()

	flush := func() (bool, error) {
		got := int64(fill)
		var wrote int64
		stop := false
		for {
			s.mu.Lock()
			p, e := s.pos, s.end
			var off int64 // bytes at the front of buf that are already on disk
			if at < p {
				off = min(p-at, got)
			}
			k := got - off
			hit := false
			if p >= e {
				k, hit = 0, true
			} else if p+k >= e {
				k, hit = e-p, true
			}
			if k > 0 {
				if _, werr := d.file.WriteAt(buf[off:off+k], p); werr != nil {
					s.mu.Unlock()
					if disk.IsFull(werr) {
						return true, &fetchErr{msg: errDiskFull.Error(), fatal: true}
					}
					return true, &fetchErr{msg: "disk write failed: " + werr.Error(), fatal: true}
				}
				s.pos = p + k
				wrote += k
				if hit && s.race {
					s.winner = w.id
				}
			}
			s.mu.Unlock()
			if !hit {
				break
			}
			// This piece is done. If the link takes no new connections, carry
			// on into the next piece when nobody else has it: this response
			// is already bringing its bytes (linkexpiry.go).
			d.mu.Lock()
			nx := d.carryOnLocked(w, s, e, end)
			d.mu.Unlock()
			if nx == nil {
				stop = true
				break
			}
			s = nx
		}
		at += got
		fill = 0
		lastFlush = time.Now()
		w.connBytes.Add(got) // the connection's real speed, even for bytes it lost a race for
		if wrote > 0 {
			d.done.Add(wrote)
			d.recv.Add(wrote)
			m.bytes.Add(wrote)
		}
		if err := d.limiter.Wait(ctx, got); err != nil {
			return true, err
		}
		if err := d.mgr.limiter.Wait(ctx, got); err != nil {
			return true, err
		}
		return stop, nil
	}

	for {
		n, rerr := resp.Body.Read(buf[fill:])
		if n > 0 {
			fill += n
			w.lastByteAt.Store(time.Now().UnixNano())
		}
		if fill > 0 && (fill >= flushAt || rerr != nil || time.Since(lastFlush) > 100*time.Millisecond) {
			stop, ferr := flush()
			if ferr != nil {
				return ferr
			}
			if stop {
				return nil
			}
		}
		if rerr != nil {
			if rerr == io.EOF {
				if end == unknownEnd {
					p, _ := s.bounds()
					d.mu.Lock()
					s.mu.Lock()
					s.end = p
					s.mu.Unlock()
					d.size = p
					d.eof = true
					d.mu.Unlock()
					return nil
				}
				if p, e := s.bounds(); p >= e || at >= end {
					return nil
				}
				return &fetchErr{msg: "connection closed early"}
			}
			return &fetchErr{msg: cleanNetErr(rerr)}
		}
	}
}

func cleanNetErr(err error) string {
	s := err.Error()
	if i := strings.LastIndex(s, ": "); i > 0 && strings.Contains(s, "Get \"") {
		s = s[i+2:]
	}
	return s
}

// ---------- completion ----------

func (d *Download) finalize() {
	d.mu.Lock()
	f := d.file
	d.file = nil
	part, final := d.partPath(), d.finalPath()
	sum := d.opts.Checksum
	hunt := d.huntDone
	d.mu.Unlock()
	if sum == "" && hunt != nil {
		select {
		case <-hunt:
		case <-time.After(10 * time.Second):
		}
	}
	d.mu.Lock()
	sumSrc := "the checksum you gave"
	if d.opts.SumSource != "" {
		sumSrc = d.opts.SumSource
	}
	if sum == "" && d.foundSum != "" {
		sum, sumSrc = d.foundSum, d.sumSrc
	}
	d.mu.Unlock()
	d.mu.Lock()
	ph, size := d.ph, d.size
	d.ph = nil
	d.mu.Unlock()
	t0 := time.Now()
	var pre map[string]string
	var handAt int64
	var handHs map[string]hash.Hash
	if sum != "" {
		pre = ph.result(size) // already computed while downloading, bar the last few bytes
	} else {
		// Nothing to check: the hash is only for "you already have this
		// file", so finish now and let the hash catch up afterwards. (On a
		// fast line it can trail the download by seconds.)
		handAt, handHs = ph.stop()
	}
	preTook := time.Since(t0)
	if f != nil {
		f.Close()
	}
	if _, err := os.Stat(final); err == nil {
		final = uniquePath(final, nil)
	}
	if err := os.Rename(part, final); err != nil {
		d.setError("could not move finished file into place: " + err.Error())
		return
	}
	d.mu.Lock()
	d.filename = filepath.Base(final)
	d.mu.Unlock()
	if sum != "" {
		d.mu.Lock()
		d.status = StatusVerifying
		d.verify = "checking"
		d.mu.Unlock()
		var ok bool
		var err error
		early := false
		if algo, want := sumAlgo(sum); pre[algo] != "" {
			ok, early = pre[algo] == want, true
		} else {
			ok, err = verifyFile(final, sum)
		}
		d.mu.Lock()
		switch {
		case err != nil:
			d.verify = "error: " + err.Error()
		case ok:
			d.verify = "ok"
		default:
			d.verify = "mismatch"
		}
		d.mu.Unlock()
		if err == nil && !ok {
			d.event("hash", "Checksum mismatch against %s", sumSrc)
			d.setError("checksum mismatch against " + sumSrc + " — the file is corrupt or not the expected file")
			return
		}
		if err == nil && early {
			d.event("hash", "Checksum verified against %s — hashed while downloading, so it took %s instead of re-reading %s", sumSrc, preTook.Round(time.Millisecond), HumanBytes(float64(size)))
		} else if err == nil {
			d.event("hash", "Checksum verified against %s", sumSrc)
		}
	}
	d.mu.Lock()
	d.status = StatusDone
	d.finishedAt = time.Now()
	if d.size < 0 {
		d.size = d.done.Load()
	}
	host, bestT, size := hostOf(d.opts.URLs[0]), d.bestTarget, d.size
	if !d.thr.since.IsZero() && d.peakServing > 0 {
		bestT = min(bestT, d.peakServing) // refused: remember what it let stream, not what was asked for
	}
	if d.connCap > 0 {
		bestT = min(bestT, d.connCap) // it sent a page to more: start with what it allows next time
	}
	static := d.opts.Static
	d.mu.Unlock()
	d.mu.Lock()
	el := d.activeSecs
	d.eventLocked("done", "Finished: %s in %.1fs (%s/s average), peak %d connections, %d splits, %d replaced", HumanBytes(float64(d.size)), el, HumanBytes(float64(d.size)/max(el, 0.1)), d.peakConns, d.steals, d.evictions)
	d.mu.Unlock()
	if !static && bestT > 0 && size > 32<<20 {
		d.mgr.learn(host, bestT)
		d.event("learn", "Remembered: %d connections works best for %s", bestT, host)
	}
	if s := pre["sha256"]; s != "" {
		sum = "sha256:" + s // saves re-reading the file for the duplicate index
	}
	if h := handHs["sha256"]; h != nil && sum == "" {
		go d.mgr.finishHash(final, handAt, h) // carries on where the hashing during the download stopped
	} else {
		go d.mgr.rememberHash(final, sum)
	}
	if d.mgr.Settings().AutoExtract && IsArchive(filepath.Base(final)) {
		d.mgr.Extract(d.ID)
	}
	d.mgr.markDirty()
	d.mgr.notifyDone(d)
}

func verifyFile(path, spec string) (bool, error) {
	algo, want, ok := strings.Cut(strings.TrimSpace(spec), ":")
	if !ok {
		want, algo = algo, ""
	}
	want = strings.ToLower(strings.TrimSpace(want))
	if algo == "" {
		switch len(want) {
		case 32:
			algo = "md5"
		case 40:
			algo = "sha1"
		case 128:
			algo = "sha512"
		default:
			algo = "sha256"
		}
	}
	var h hash.Hash
	switch strings.ToLower(algo) {
	case "md5":
		h = md5.New()
	case "sha1":
		h = sha1.New()
	case "sha256":
		h = sha256.New()
	case "sha512":
		h = sha512.New()
	default:
		return false, fmt.Errorf("unknown checksum type %q", algo)
	}
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	if _, err := io.Copy(h, f); err != nil {
		return false, err
	}
	return hex.EncodeToString(h.Sum(nil)) == want, nil
}
