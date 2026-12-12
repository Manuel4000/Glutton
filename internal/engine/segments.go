package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Manuel4000/Glutton/internal/disk"
)

// Segmented streams: HLS playlists and DASH fragment lists.
//
// Both send a video as hundreds of small pieces. Glutton fetches many at once
// and tunes how many the way it tunes connections for a single file: it
// doubles while the speed keeps climbing, holds when it stops, and when a
// server says "too many" (429/503) it drops below that number and waits as
// long as it's told. Stragglers at the end are raced on a second connection,
// and the losing copy is cut. Finished pieces stay on disk, labelled with a
// fingerprint of the playlist, so a resume never stitches two versions.

// segLimits: where fetching starts, and the most pieces in flight, per appetite.
func segLimits(g Greed) (start, most int) {
	switch g.Name {
	case "polite":
		return 2, 4
	case "fast":
		return 4, 16
	}
	return 8, 64
}

// segFingerprint identifies a playlist by its pieces' names and ranges, not
// their full addresses: signed query strings change on every run, names don't.
func segFingerprint(segs []hlsSeg, init *hlsSeg) string {
	h := sha256.New()
	line := func(s hlsSeg) {
		name := s.url
		if u, err := url.Parse(s.url); err == nil {
			name = path.Base(u.Path)
		}
		fmt.Fprintf(h, "%s|%d|%d\n", name, s.off, s.length)
	}
	if init != nil {
		line(*init)
	}
	for _, s := range segs {
		line(s)
	}
	return fmt.Sprintf("%d pieces, %s", len(segs), hex.EncodeToString(h.Sum(nil))[:24])
}

// runDASH fetches a DASH stream from the fragment list yt-dlp reported.
func (c *Download) runDASH(frags []hlsSeg) error {
	if len(frags) == 0 {
		return errors.New("the stream lists no fragments")
	}
	return c.fetchSegments(frags, nil, "DASH stream")
}

// segTmp names pieces being written, unique even if two copies of one piece
// finish within the same clock tick.
var segTmp atomic.Uint64

// fetchSegments downloads every piece into c.partPath(), in order.
func (c *Download) fetchSegments(segs []hlsSeg, init *hlsSeg, what string) error {
	c.mu.Lock()
	ctx := c.ctx
	c.limiter = NewLimiter(c.opts.RateLimit)
	c.g = c.mgr.greed()
	c.status = StatusRunning
	c.startedAt, c.secAt = time.Now(), time.Now()
	part := c.partPath()
	g := c.g
	c.mu.Unlock()

	dir := part + ".segs"
	segPath := func(i int) string { return filepath.Join(dir, fmt.Sprintf("%06d.seg", i)) }
	initPath := filepath.Join(dir, "init.seg")
	idPath := filepath.Join(dir, "playlist.id")
	fp := segFingerprint(segs, init)
	if b, err := os.ReadFile(idPath); err == nil && string(b) != fp {
		os.RemoveAll(dir) // the site sent a different playlist: the kept pieces don't belong to it
		c.event("info", "The stream's playlist changed since last time — starting it over rather than mixing two versions")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(idPath, []byte(fp), 0o644); err != nil {
		return err
	}

	// Keys, fetched once each.
	var keyMu sync.Mutex
	keys := map[string][]byte{}
	keyFor := func(ctx context.Context, k *hlsKey) ([]byte, error) {
		keyMu.Lock()
		defer keyMu.Unlock()
		if b, ok := keys[k.uri]; ok {
			return b, nil
		}
		b, err := c.hlsGet(ctx, k.uri, -1, 0, 1<<10, nil)
		if err != nil {
			return nil, fmt.Errorf("couldn't get the stream's key: %w", err)
		}
		if len(b) != 16 {
			return nil, errors.New("the stream's key isn't 16 bytes")
		}
		keys[k.uri] = b
		return b, nil
	}
	fetch := func(ctx context.Context, s hlsSeg, count func(int)) ([]byte, error) {
		b, err := c.hlsGet(ctx, s.url, s.off, s.length, 512<<20, count)
		if err != nil {
			return nil, err
		}
		if s.key != nil {
			kb, err := keyFor(ctx, s.key)
			if err != nil {
				return nil, err
			}
			return decryptAES128(b, kb, s.key.iv, s.seq)
		}
		return b, nil
	}
	if init != nil {
		if _, err := os.Stat(initPath); err != nil {
			b, err := fetch(ctx, *init, nil)
			if err != nil {
				return fmt.Errorf("couldn't get the stream's header: %w", err)
			}
			if err := os.WriteFile(initPath, b, 0o644); err != nil {
				return err
			}
		}
	}

	// What's already on disk from an earlier run: the pieces the map lists
	// (see segdurable.go), once that run's last flush is done.
	total := len(segs)
	c.segFlush.Wait()
	sd, legacy := loadSegDurable(dir, total, segPath)
	have := make([]bool, total)
	var doneSegs, doneBytes atomic.Int64
	for i := range segs {
		fi, err := os.Stat(segPath(i))
		if err != nil || fi.Size() == 0 { // empty: cut off by a crash
			continue
		}
		if !legacy && !sd.has(i) {
			os.Remove(segPath(i)) // it may never have reached the disk: fetch it again
			continue
		}
		have[i] = true
		doneSegs.Add(1)
		doneBytes.Add(fi.Size())
		if legacy {
			sd.named(i) // from an older Glutton: flush it and list it
		}
	}
	flushStop, flushDone := make(chan struct{}), make(chan struct{})
	c.segFlush.Add(1)
	c.mgr.flushing.Add(1)
	go func() {
		defer close(flushDone)
		defer c.mgr.flushing.Done()
		defer c.segFlush.Done()
		sd.run(flushStop)
	}()
	stopFlushing := sync.OnceFunc(func() { close(flushStop) })
	defer stopFlushing() // paused or failed: one last round, in the background
	c.done.Store(doneBytes.Load())
	estimate := func() {
		if n := doneSegs.Load(); n > 0 {
			est := doneBytes.Load() / n * int64(total)
			c.mu.Lock()
			c.size = max(est, c.done.Load())
			c.mu.Unlock()
		}
	}
	estimate()
	if n := doneSegs.Load(); n > 0 && n < int64(total) {
		c.event("info", "Resuming: %d of %d pieces already on disk", n, total)
	}
	start, most := segLimits(g)
	c.event("info", "%s: %d pieces — starting with %d at a time, up to %d", strings.ToUpper(what[:1])+what[1:], total, start, most)

	// The pool. limit is how many pieces may be in flight; workers above it
	// leave. Everything below is guarded by mu.
	type flight struct {
		started time.Time
		racers  int
		cancels []context.CancelFunc // every request for this piece, cut when one wins
	}
	var (
		mu         sync.Mutex
		next       int
		requeue    []int // pieces handed back after a "too many requests"
		inFlight   = map[int]*flight{}
		segTimes   []float64
		firstErr   error
		limit      = start
		running    int
		pauseUntil time.Time
		raced      atomic.Int64
		throttled  atomic.Int64
	)
	claim := func() (int, bool) { // caller holds mu
		for len(requeue) > 0 {
			i := requeue[len(requeue)-1]
			requeue = requeue[:len(requeue)-1]
			if !have[i] {
				inFlight[i] = &flight{started: time.Now()}
				return i, false
			}
		}
		for next < total && have[next] {
			next++
		}
		if next < total {
			i := next
			next++
			inFlight[i] = &flight{started: time.Now()}
			return i, false
		}
		// Nothing new: race the slowest straggler, if it's clearly slow.
		med := 0.0
		if len(segTimes) > 0 {
			s := append([]float64(nil), segTimes...)
			sort.Float64s(s)
			med = s[len(s)/2]
		}
		worst, worstAge := -1, 0.0
		for i, f := range inFlight {
			age := time.Since(f.started).Seconds()
			if f.racers == 0 && age > max(3*med, 2) && age > worstAge {
				worst, worstAge = i, age
			}
		}
		if worst >= 0 {
			inFlight[worst].racers++
			return worst, true
		}
		return -1, false
	}
	// finish keeps the first copy of a piece; won says whether this was it.
	// The piece is flushed to disk in the background (segdurable.go).
	finish := func(i int, b []byte, took float64) (bool, error) {
		mu.Lock()
		taken := have[i]
		mu.Unlock()
		if taken {
			return false, nil
		}
		tmp := segPath(i) + ".tmp" + strconv.FormatUint(segTmp.Add(1), 36)
		if err := os.WriteFile(tmp, b, 0o644); err != nil {
			os.Remove(tmp)
			if disk.IsFull(err) {
				return false, errDiskFull
			}
			return false, err
		}
		mu.Lock()
		defer mu.Unlock()
		if have[i] {
			os.Remove(tmp) // the other copy won while this one was being written
			return false, nil
		}
		if err := os.Rename(tmp, segPath(i)); err != nil {
			os.Remove(tmp)
			return false, err
		}
		have[i] = true
		sd.named(i)
		if f := inFlight[i]; f != nil {
			for _, cancel := range f.cancels { // the other copy is wasted now: stop it
				cancel()
			}
		}
		delete(inFlight, i)
		segTimes = append(segTimes, took)
		doneSegs.Add(1)
		doneBytes.Add(int64(len(b)))
		return true, nil
	}

	c.mu.Lock()
	c.hlsCells = func(nc int) ([]byte, []byte) {
		cells, act := make([]byte, nc), make([]byte, nc)
		mu.Lock()
		defer mu.Unlock()
		for k := 0; k < nc; k++ {
			lo, hi := k*total/nc, (k+1)*total/nc
			if hi <= lo {
				hi = lo + 1
			}
			got, n := 0, 0
			for i := lo; i < hi && i < total; i++ {
				n++
				if have[i] {
					got++
				}
				if _, ok := inFlight[i]; ok {
					act[k] = 4
				}
			}
			if n > 0 {
				cells[k] = byte(got * 10 / n)
			}
		}
		return cells, act
	}
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.hlsCells = nil
		c.mu.Unlock()
	}()

	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	active := &c.segActive // pieces being requested (the view counts them as connections)
	defer active.Store(0)
	var serving atomic.Int32  // of those, how many the server is actually sending
	fail := func(err error) { // caller holds mu
		if firstErr == nil {
			firstErr = err
			cancel()
		}
	}
	// throttle: the server said "too many". Stay below what was in flight,
	// and wait as long as it asked (at least a couple of seconds).
	// (Events are logged after letting go of mu: the map takes c.mu, then mu.)
	throttle := func(fe *fetchErr) {
		mu.Lock()
		if time.Now().Before(pauseUntil) {
			mu.Unlock()
			return // already handled for this burst
		}
		wait := min(max(fe.retryAfter, 2*time.Second), 2*time.Minute)
		pauseUntil = time.Now().Add(wait)
		was := limit
		limit = max(1, min(limit, int(serving.Load()))) // what the server is willing to serve right now
		now := limit
		throttled.Add(1)
		mu.Unlock()
		c.event("throttle", "Server said %d (too many requests) — waiting %s, then %d pieces at a time instead of %d", fe.status, wait.Round(time.Second), now, was)
	}
	var worker func()
	spawn := func() { // caller holds mu
		for running < limit && (next < total || len(requeue) > 0) {
			running++
			wg.Add(1)
			go worker()
		}
	}
	worker = func() {
		defer wg.Done()
		for wctx.Err() == nil {
			mu.Lock()
			if running > limit { // the pool shrank: this worker leaves
				running--
				mu.Unlock()
				return
			}
			if wait := time.Until(pauseUntil); wait > 0 {
				mu.Unlock()
				select {
				case <-wctx.Done():
				case <-time.After(wait):
				}
				continue
			}
			i, race := claim()
			if i < 0 {
				busy := len(inFlight) > 0
				if !busy {
					running--
					mu.Unlock()
					return
				}
				mu.Unlock()
				select { // others still working: maybe race one later
				case <-wctx.Done():
				case <-time.After(300 * time.Millisecond):
				}
				continue
			}
			fctx, fcancel := context.WithCancel(wctx)
			inFlight[i].cancels = append(inFlight[i].cancels, fcancel)
			mu.Unlock()

			for n, p := active.Add(1), c.segPeak.Load(); n > p && !c.segPeak.CompareAndSwap(p, n); p = c.segPeak.Load() {
			} // workers start pieces side by side: a plain store could lose a higher peak
			var counted int64
			flowing := false
			count := func(n int) {
				if !flowing {
					flowing = true
					serving.Add(1)
				}
				counted += int64(n)
				c.recv.Add(int64(n))
				if !race {
					c.done.Add(int64(n))
				}
				_ = c.limiter.Wait(fctx, int64(n))
				_ = c.mgr.limiter.Wait(fctx, int64(n))
			}
			var b []byte
			var err error
			handBack := false
			t0 := time.Now()
			for attempt := 0; attempt < 6 && fctx.Err() == nil; attempt++ {
				b, err = fetch(fctx, segs[i], count)
				if flowing {
					flowing = false
					serving.Add(-1)
				}
				if err == nil {
					break
				}
				if !race {
					c.done.Add(-counted) // the bytes of a failed try don't count
				}
				counted = 0
				var fe *fetchErr
				if errors.As(err, &fe) && fe.throttle {
					throttle(fe) // not the piece's fault: hand it back, to be fetched within the new limit
					handBack = true
					break
				}
				select {
				case <-fctx.Done():
				case <-time.After(time.Duration(300<<attempt) * time.Millisecond):
				}
			}
			fcancel()
			active.Add(-1)
			if handBack {
				mu.Lock()
				if f := inFlight[i]; race && f != nil {
					f.racers--
				} else if !race && !have[i] {
					delete(inFlight, i)
					requeue = append(requeue, i)
				}
				mu.Unlock()
				continue
			}
			if err != nil {
				mu.Lock()
				if f := inFlight[i]; race && f != nil {
					f.racers--
				} else if !race && !have[i] { // fine if its racer already won
					fail(fmt.Errorf("piece %d of %d: %w", i+1, total, err))
				}
				mu.Unlock()
				continue
			}
			won, err := finish(i, b, time.Since(t0).Seconds())
			if err != nil {
				mu.Lock()
				fail(err)
				mu.Unlock()
			}
			switch {
			case !race && won:
				c.done.Add(int64(len(b)) - counted) // count the decrypted size, not bytes on the wire
			case !race:
				c.done.Add(-counted) // the racer's copy won and is already counted
			case won:
				raced.Add(1)
				c.done.Add(int64(len(b)))
			}
			estimate()
		}
	}
	mu.Lock()
	spawn()
	mu.Unlock()

	// The controller: speed for the display, and how many pieces to fetch at
	// once. Like TCP slow start on throughput: double while it pays, then hold.
	stop := make(chan struct{})
	ctrlDone := make(chan struct{})
	go func() {
		defer close(ctrlDone)
		t := time.NewTicker(tick)
		defer t.Stop()
		last, lastRecv := time.Now(), c.recv.Load()
		winStart, winRecv, prevWin := time.Now(), c.recv.Load(), 0.0
		phase := "grow"
		for {
			select {
			case <-stop:
				return
			case now := <-t.C:
				r := c.recv.Load()
				c.mu.Lock()
				c.speed = ewma(c.speed, float64(r-lastRecv)/now.Sub(last).Seconds(), 0.2)
				c.peakConns = max(c.peakConns, int(active.Load()))
				c.mu.Unlock()
				last, lastRecv = now, r
				if now.Sub(winStart) < 2*time.Second {
					continue
				}
				cur := float64(r-winRecv) / now.Sub(winStart).Seconds()
				winStart, winRecv = now, r
				mu.Lock()
				if throttled.Load() > 0 || time.Now().Before(pauseUntil) {
					phase = "hold" // the server set the limit; don't argue
				}
				saturated := int(active.Load()) >= limit
				gain := 0.0
				if prevWin > 0 {
					gain = cur/prevWin - 1
				}
				msg := ""
				if phase == "grow" && saturated && limit < most && (prevWin == 0 || gain > g.SlowGain) {
					was := limit
					limit = min(limit*2, most)
					msg = fmt.Sprintf("Pieces: %s/s with %d at a time — doubling to %d", HumanBytes(cur), was, limit)
					spawn()
				} else if phase == "grow" && prevWin > 0 && gain <= g.SlowGain && saturated {
					phase = "hold"
					msg = fmt.Sprintf("Pieces: more at once stopped helping — holding at %d", limit)
				}
				mu.Unlock()
				if msg != "" {
					c.event("ramp", "%s", msg)
				}
				prevWin = cur
			}
		}
	}()
	wg.Wait()
	close(stop)
	<-ctrlDone
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if firstErr != nil {
		return firstErr
	}
	for i := range have {
		if !have[i] {
			return fmt.Errorf("piece %d of %d never arrived", i+1, total)
		}
	}
	if n := raced.Load(); n > 0 {
		c.event("race", "Raced %d straggling piece%s on a second connection", n, plural(int(n)))
	}

	// Stitch: header (if any), then every piece in order. The pieces are
	// about to be joined and deleted: no need to flush the last ones.
	sd.mu.Lock()
	sd.pending = nil
	sd.mu.Unlock()
	stopFlushing()
	<-flushDone
	out, err := os.Create(part)
	if err != nil {
		return err
	}
	var size int64
	appendFile := func(p string) error {
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		n, err := io.Copy(out, f)
		size += n
		return err
	}
	if init != nil {
		if err := appendFile(initPath); err != nil {
			out.Close()
			return err
		}
	}
	for i := range segs {
		if err := appendFile(segPath(i)); err != nil {
			out.Close()
			return fmt.Errorf("couldn't stitch piece %d: %w", i+1, err)
		}
	}
	if err := out.Close(); err != nil {
		return err
	}
	os.RemoveAll(dir)
	c.mu.Lock()
	c.size = size
	c.speed = 0
	c.mu.Unlock()
	c.done.Store(size)
	return nil
}
