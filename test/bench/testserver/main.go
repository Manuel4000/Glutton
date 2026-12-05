// testserver serves a file with realistic, hostile network conditions so the
// download engine can be measured offline:
//   - per-connection speed cap (what limits a single TCP stream in real life)
//   - a total line-speed cap shared by all connections
//   - a fraction of connections that land on a "bad route" and crawl
//   - round-trip latency before headers, optional connection limit (429)
//   - optional random disconnects and no-range mode
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Manuel4000/Glutton/internal/engine"
)

var (
	addr     = flag.String("addr", "127.0.0.1:8099", "listen address")
	file     = flag.String("file", "/tmp/glutton-test.bin", "file to serve")
	per      = flag.String("per", "4M", "per-connection speed cap")
	total    = flag.String("total", "64M", "total line speed cap")
	slowFrac = flag.Float64("slow", 0.15, "fraction of connections on a slow route")
	slowRate = flag.String("slowrate", "300K", "speed of slow-route connections")
	latency  = flag.Duration("latency", 40*time.Millisecond, "delay before response headers")
	maxConn  = flag.Int("maxconn", 0, "reply 429 above this many concurrent requests (0 = off)")
	noRange  = flag.Bool("norange", false, "ignore Range headers")
	drop     = flag.Float64("drop", 0, "probability per MB that a connection is cut")
	chunked  = flag.Bool("chunked", false, "with -norange: omit Content-Length (unknown size)")
	reqBurst = flag.Int("reqburst", 0, "reply 429 to new requests beyond this burst (0 = off) ...")
	reqEvery = flag.Duration("reqevery", time.Second, "... which refills one request per this long")
	retryAft = flag.Int("retryafter", 1, "Retry-After seconds sent with a 429 (0 = don't send)")
)

var active atomic.Int64

type throttled struct {
	http.ResponseWriter
	ctx    context.Context
	conn   *engine.Limiter
	global *engine.Limiter
	sent   int64
	cut    bool
}

func (t *throttled) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		n := min(len(p), 32<<10)
		if err := t.conn.Wait(t.ctx, int64(n)); err != nil {
			return written, err
		}
		if err := t.global.Wait(t.ctx, int64(n)); err != nil {
			return written, err
		}
		before := t.sent / (1 << 20)
		m, err := t.ResponseWriter.Write(p[:n])
		written += m
		t.sent += int64(m)
		if err != nil {
			return written, err
		}
		if *drop > 0 && t.sent/(1<<20) != before && rand.Float64() < *drop {
			t.cut = true
			panic(http.ErrAbortHandler) // abrupt disconnect
		}
		p = p[n:]
	}
	return written, nil
}

func main() {
	flag.Parse()
	perR, _ := engine.ParseRate(*per)
	totR, _ := engine.ParseRate(*total)
	slowR, _ := engine.ParseRate(*slowRate)
	global := engine.NewLimiter(totR)
	var reqs, slows, refused atomic.Int64
	var bucketMu sync.Mutex
	tokens, filled := float64(*reqBurst), time.Now()
	take := func() bool { // token bucket on new requests: a request-rate limit, not a connection limit
		bucketMu.Lock()
		defer bucketMu.Unlock()
		now := time.Now()
		tokens = min(float64(*reqBurst), tokens+now.Sub(filled).Seconds()/reqEvery.Seconds())
		filled = now
		if tokens < 1 {
			return false
		}
		tokens--
		return true
	}
	tooMany := func(w http.ResponseWriter, why string) {
		refused.Add(1)
		if *retryAft > 0 {
			w.Header().Set("Retry-After", fmt.Sprint(*retryAft))
		}
		http.Error(w, why, http.StatusTooManyRequests)
	}

	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		n := active.Add(1)
		defer active.Add(-1)
		reqs.Add(1)
		time.Sleep(*latency)
		if *maxConn > 0 && n > int64(*maxConn) {
			tooMany(w, "too many connections")
			return
		}
		if *reqBurst > 0 && !take() {
			tooMany(w, "too many requests")
			return
		}
		f, err := os.Open(*file)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		defer f.Close()
		fi, _ := f.Stat()
		rate := perR
		if rand.Float64() < *slowFrac {
			rate = slowR
			slows.Add(1)
		}
		tw := &throttled{ResponseWriter: w, ctx: r.Context(), conn: engine.NewLimiter(rate), global: global}
		if *noRange {
			r.Header.Del("Range")
			if !*chunked {
				w.Header().Set("Content-Length", fmt.Sprint(fi.Size()))
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			buf := make([]byte, 256<<10)
			for {
				k, err := f.Read(buf)
				if k > 0 {
					if _, werr := tw.Write(buf[:k]); werr != nil {
						return
					}
				}
				if err != nil {
					return
				}
			}
		}
		w.Header().Set("ETag", fmt.Sprintf(`"%x-%x"`, fi.Size(), fi.ModTime().Unix()))
		http.ServeContent(tw, r, fi.Name(), fi.ModTime(), f)
	})
	go func() {
		for range time.Tick(5 * time.Second) {
			if reqs.Load() > 0 {
				log.Printf("requests=%d refused=%d slow-route=%d active=%d", reqs.Load(), refused.Load(), slows.Load(), active.Load())
			}
		}
	}()
	log.Printf("serving %s on %s (per-conn %s, total %s, slow %.0f%% @ %s, latency %s)", *file, *addr, *per, *total, *slowFrac*100, *slowRate, *latency)
	log.Fatal(http.ListenAndServe(*addr, nil))
}
