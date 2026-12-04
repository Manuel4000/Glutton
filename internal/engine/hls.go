package engine

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// HLS: a video sent as a playlist of small segments (.m3u8).
//
// Many sites (Twitch, Dailymotion, Vimeo and most "live-style" players) only
// offer their videos this way. Players fetch the segments one after another;
// Glutton fetches a dozen or more at once, decrypts AES-128 segments itself,
// races any straggler at the end, and stitches them together in order. Each
// finished segment is kept on disk, so pausing and resuming loses nothing.

type hlsKey struct {
	method string // NONE | AES-128 | SAMPLE-AES…
	uri    string
	iv     []byte // nil: derived from the segment's sequence number
}

type hlsSeg struct {
	url    string
	off    int64 // byte range start, -1 for the whole resource
	length int64
	key    *hlsKey
	seq    int64
}

type hlsPlaylist struct {
	segs   []hlsSeg
	init   *hlsSeg // EXT-X-MAP: fMP4 initialisation segment
	ended  bool    // EXT-X-ENDLIST: not a live stream
	target float64
}

func hlsAttrs(s string) map[string]string {
	out := map[string]string{}
	for len(s) > 0 {
		eq := strings.IndexByte(s, '=')
		if eq < 0 {
			break
		}
		k := strings.TrimSpace(s[:eq])
		s = s[eq+1:]
		var v string
		if strings.HasPrefix(s, `"`) {
			end := strings.IndexByte(s[1:], '"')
			if end < 0 {
				v, s = s[1:], ""
			} else {
				v, s = s[1:end+1], s[end+2:]
			}
		} else if c := strings.IndexByte(s, ','); c >= 0 {
			v, s = s[:c], s[c:]
		} else {
			v, s = s, ""
		}
		out[strings.ToUpper(k)] = v
		s = strings.TrimPrefix(strings.TrimSpace(s), ",")
	}
	return out
}

// parseByteRange reads "length[@offset]"; without an offset the range starts
// where the previous one for the same resource ended.
func parseByteRange(v string, prevEnd int64) (off, length int64, err error) {
	l, o, hasOff := strings.Cut(v, "@")
	length, err = strconv.ParseInt(strings.TrimSpace(l), 10, 64)
	if err != nil {
		return 0, 0, err
	}
	off = prevEnd
	if hasOff {
		off, err = strconv.ParseInt(strings.TrimSpace(o), 10, 64)
	}
	return off, length, err
}

// parseHLS reads a media playlist. If it's a master playlist instead, it
// returns the URL of its highest-bandwidth variant.
func parseHLS(body []byte, base *url.URL) (*hlsPlaylist, string, error) {
	sc := bufio.NewScanner(bytes.NewReader(body))
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	if !sc.Scan() || !strings.HasPrefix(strings.TrimSpace(strings.TrimPrefix(sc.Text(), "\ufeff")), "#EXTM3U") {
		return nil, "", errors.New("not an HLS playlist")
	}
	resolve := func(u string) string {
		r, err := base.Parse(strings.TrimSpace(u))
		if err != nil {
			return u
		}
		return r.String()
	}
	pl := &hlsPlaylist{}
	var key *hlsKey
	var seq int64
	var pendingRange string
	var bestVariant string
	bestBW := int64(-1)
	expectVariant := int64(-2)
	prevEnd := map[string]int64{}
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "":
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			bw, _ := strconv.ParseInt(hlsAttrs(line[len("#EXT-X-STREAM-INF:"):])["BANDWIDTH"], 10, 64)
			expectVariant = bw
		case strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"):
			seq, _ = strconv.ParseInt(strings.TrimSpace(line[len("#EXT-X-MEDIA-SEQUENCE:"):]), 10, 64)
		case strings.HasPrefix(line, "#EXT-X-TARGETDURATION:"):
			pl.target, _ = strconv.ParseFloat(strings.TrimSpace(line[len("#EXT-X-TARGETDURATION:"):]), 64)
		case strings.HasPrefix(line, "#EXT-X-KEY:"):
			a := hlsAttrs(line[len("#EXT-X-KEY:"):])
			k := &hlsKey{method: strings.ToUpper(a["METHOD"]), uri: resolve(a["URI"])}
			if iv := strings.TrimPrefix(strings.TrimPrefix(a["IV"], "0x"), "0X"); iv != "" {
				b, err := hex.DecodeString(fmt.Sprintf("%032s", iv))
				if err != nil {
					return nil, "", fmt.Errorf("bad IV in playlist: %w", err)
				}
				k.iv = b
			}
			if k.method == "NONE" {
				k = nil
			}
			key = k
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			a := hlsAttrs(line[len("#EXT-X-MAP:"):])
			in := &hlsSeg{url: resolve(a["URI"]), off: -1, key: key}
			if br := a["BYTERANGE"]; br != "" {
				o, l, err := parseByteRange(br, 0)
				if err != nil {
					return nil, "", err
				}
				in.off, in.length = o, l
			}
			if pl.init == nil {
				pl.init = in
			}
		case strings.HasPrefix(line, "#EXT-X-BYTERANGE:"):
			pendingRange = line[len("#EXT-X-BYTERANGE:"):]
		case line == "#EXT-X-ENDLIST":
			pl.ended = true
		case strings.HasPrefix(line, "#"):
		default:
			if expectVariant > -2 {
				if expectVariant > bestBW {
					bestBW, bestVariant = expectVariant, resolve(line)
				}
				expectVariant = -2
				continue
			}
			s := hlsSeg{url: resolve(line), off: -1, key: key, seq: seq}
			if pendingRange != "" {
				o, l, err := parseByteRange(pendingRange, prevEnd[s.url])
				if err != nil {
					return nil, "", err
				}
				s.off, s.length = o, l
				prevEnd[s.url] = o + l
				pendingRange = ""
			}
			pl.segs = append(pl.segs, s)
			seq++
		}
	}
	if bestVariant != "" {
		return nil, bestVariant, nil
	}
	if len(pl.segs) == 0 {
		return nil, "", errors.New("the playlist has no segments")
	}
	return pl, "", nil
}

func (c *Download) hlsGet(ctx context.Context, u string, off, length int64, limit int64, count func(int)) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	c.applyHeaders(req)
	if off >= 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, off+length-1))
	}
	resp, err := c.mgr.client.Do(req)
	if err != nil {
		return nil, errors.New(cleanNetErr(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 && resp.StatusCode != 206 {
		return nil, &fetchErr{status: resp.StatusCode, msg: friendlyStatus(resp.StatusCode)}
	}
	var buf bytes.Buffer
	chunk := make([]byte, 64<<10)
	for {
		n, err := resp.Body.Read(chunk)
		if n > 0 {
			buf.Write(chunk[:n])
			if count != nil {
				count(n)
			}
			if int64(buf.Len()) > limit {
				return nil, errors.New("segment is unreasonably large")
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, errors.New(cleanNetErr(err))
		}
	}
	b := buf.Bytes()
	if off >= 0 && resp.StatusCode == 200 && int64(len(b)) >= off+length {
		b = b[off : off+length] // server ignored the range: cut it out ourselves
	}
	return b, nil
}

// decryptAES128 undoes HLS AES-128 (CBC, PKCS#7). Without an explicit IV the
// segment's media sequence number is the IV, big-endian.
func decryptAES128(data, key []byte, iv []byte, seq int64) ([]byte, error) {
	if len(data)%aes.BlockSize != 0 || len(data) == 0 {
		return nil, errors.New("encrypted segment has a bad length")
	}
	if iv == nil {
		iv = make([]byte, 16)
		binary.BigEndian.PutUint64(iv[8:], uint64(seq))
	}
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(data))
	cipher.NewCBCDecrypter(b, iv).CryptBlocks(out, data)
	pad := int(out[len(out)-1])
	if pad < 1 || pad > aes.BlockSize || pad > len(out) {
		return nil, errors.New("couldn't decrypt a segment (wrong key?)")
	}
	return out[:len(out)-pad], nil
}

func hlsConns(g Greed) int {
	switch g.Name {
	case "polite":
		return 4
	case "fast":
		return 8
	}
	return 16
}

// runHLS downloads every segment of the playlist at c.opts.URLs[0] into
// c.partPath(). It returns nil when the file is complete.
func (c *Download) runHLS() error {
	c.mu.Lock()
	ctx, u := c.ctx, c.opts.URLs[0]
	c.limiter = NewLimiter(c.opts.RateLimit)
	c.g = c.mgr.greed()
	c.status = StatusRunning
	c.startedAt, c.secAt = time.Now(), time.Now()
	part := c.partPath()
	c.mu.Unlock()

	var pl *hlsPlaylist
	for hop := 0; ; hop++ {
		base, err := url.Parse(u)
		if err != nil {
			return err
		}
		body, err := c.hlsGet(ctx, u, -1, 0, 16<<20, nil)
		if err != nil {
			return fmt.Errorf("couldn't read the stream's playlist: %w", err)
		}
		p, variant, err := parseHLS(body, base)
		if err != nil {
			return err
		}
		if variant != "" && hop < 3 {
			u = variant // a master playlist: take its best variant
			continue
		}
		if p == nil {
			return errors.New("the playlist only lists other playlists")
		}
		pl = p
		break
	}
	if !pl.ended {
		return errors.New("this is a live stream; it can be downloaded once it has ended")
	}
	for _, s := range append(pl.segs, func() []hlsSeg {
		if pl.init != nil {
			return []hlsSeg{*pl.init}
		}
		return nil
	}()...) {
		if s.key != nil && s.key.method != "AES-128" {
			return fmt.Errorf("this stream is protected with %s (DRM), which Glutton doesn't break", s.key.method)
		}
	}

	dir := part + ".segs"
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	segPath := func(i int) string { return filepath.Join(dir, fmt.Sprintf("%06d.seg", i)) }

	// Keys, fetched once each.
	var keyMu sync.Mutex
	keys := map[string][]byte{}
	keyFor := func(k *hlsKey) ([]byte, error) {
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
			kb, err := keyFor(s.key)
			if err != nil {
				return nil, err
			}
			return decryptAES128(b, kb, s.key.iv, s.seq)
		}
		return b, nil
	}

	// Initialisation segment (fMP4).
	initPath := filepath.Join(dir, "init.seg")
	if pl.init != nil {
		if _, err := os.Stat(initPath); err != nil {
			b, err := fetch(ctx, *pl.init, nil)
			if err != nil {
				return fmt.Errorf("couldn't get the stream's header: %w", err)
			}
			if err := os.WriteFile(initPath, b, 0o644); err != nil {
				return err
			}
		}
	}

	// What's already on disk from an earlier run.
	total := len(pl.segs)
	var have []bool = make([]bool, total)
	var doneSegs atomic.Int64
	var doneBytes atomic.Int64
	for i := range pl.segs {
		if fi, err := os.Stat(segPath(i)); err == nil {
			have[i] = true
			doneSegs.Add(1)
			doneBytes.Add(fi.Size())
		}
	}
	c.done.Store(doneBytes.Load())
	estimate := func() {
		n := doneSegs.Load()
		if n == 0 {
			return
		}
		est := doneBytes.Load() / n * int64(total)
		c.mu.Lock()
		c.size = max(est, c.done.Load())
		c.mu.Unlock()
	}
	estimate()
	if doneSegs.Load() > 0 {
		c.event("info", "Resuming: %d of %d segments already on disk", doneSegs.Load(), total)
	}
	c.event("info", "HLS stream: %d segments%s — fetching %d at a time", total, map[bool]string{true: ", AES-128 encrypted (decrypting as they arrive)", false: ""}[pl.segs[0].key != nil], hlsConns(c.g))

	// Workers take segments in order; when none are left, an idle worker races
	// the segment that's been in flight longest, and the first copy wins.
	type flight struct {
		started time.Time
		racers  int
		cancels []context.CancelFunc // every request for this segment, cut when one wins
	}
	var mu sync.Mutex
	next := 0
	inFlight := map[int]*flight{}
	var segTimes []float64
	var firstErr error
	var raced atomic.Int64
	claim := func() (int, bool) {
		mu.Lock()
		defer mu.Unlock()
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
	// finish keeps the first copy of a segment; won says whether this was it.
	finish := func(i int, b []byte, took float64) (won bool, err error) {
		mu.Lock()
		defer mu.Unlock()
		if have[i] {
			return false, nil // the other copy got there first
		}
		tmp := segPath(i) + ".tmp" + strconv.FormatInt(time.Now().UnixNano(), 36)
		if err := os.WriteFile(tmp, b, 0o644); err != nil {
			return false, err
		}
		if err := os.Rename(tmp, segPath(i)); err != nil {
			return false, err
		}
		have[i] = true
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
	var active atomic.Int32
	workers := hlsConns(c.g)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for wctx.Err() == nil {
				i, race := claim()
				if i < 0 {
					mu.Lock()
					busy := len(inFlight) > 0
					mu.Unlock()
					if !busy {
						return
					}
					select { // others still working: maybe race one later
					case <-wctx.Done():
						return
					case <-time.After(300 * time.Millisecond):
					}
					continue
				}
				active.Add(1)
				fctx, fcancel := context.WithCancel(wctx)
				mu.Lock()
				if f := inFlight[i]; f != nil {
					f.cancels = append(f.cancels, fcancel)
				}
				mu.Unlock()
				var counted int64
				count := func(n int) {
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
				t0 := time.Now()
				for attempt := 0; attempt < 6 && fctx.Err() == nil; attempt++ {
					b, err = fetch(fctx, pl.segs[i], count)
					if err == nil {
						break
					}
					if !race {
						c.done.Add(-counted) // the bytes of a failed try don't count
					}
					counted = 0
					select {
					case <-fctx.Done():
					case <-time.After(time.Duration(300<<attempt) * time.Millisecond):
					}
				}
				fcancel()
				active.Add(-1)
				if err != nil {
					mu.Lock()
					if f := inFlight[i]; race && f != nil {
						f.racers--
					} else if !race && !have[i] && firstErr == nil { // fine if its racer already won
						firstErr = fmt.Errorf("segment %d of %d: %w", i+1, total, err)
						cancel()
					}
					mu.Unlock()
					continue
				}
				won, err := finish(i, b, time.Since(t0).Seconds())
				if err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
						cancel()
					}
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
		}()
	}

	// Speed for the parent's display.
	stop := make(chan struct{})
	go func() {
		t := time.NewTicker(tick)
		defer t.Stop()
		last, lastRecv := time.Now(), c.recv.Load()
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
			}
		}
	}()
	wg.Wait()
	close(stop)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if firstErr != nil {
		return firstErr
	}
	if n := raced.Load(); n > 0 {
		c.event("race", "Raced %d straggling segment%s on a second connection", n, plural(int(n)))
	}

	// Stitch: header (if any), then every segment in order.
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
	if pl.init != nil {
		if err := appendFile(initPath); err != nil {
			out.Close()
			return err
		}
	}
	for i := range pl.segs {
		if err := appendFile(segPath(i)); err != nil {
			out.Close()
			return fmt.Errorf("couldn't stitch segment %d: %w", i+1, err)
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
