package engine

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

// Greed decides how hard Glutton pushes. "greedy" takes everything a server or
// swarm will give: more connections, faster ramp-up, harsher replacement of slow
// connections, smaller splits, connections spread over every server IP,
// hundreds of peers and aggressive endgame racing.
type Greed struct {
	Name         string        `json:"name"`
	MaxConns     int           `json:"maxConns"`
	InitConns    int           `json:"initConns"`
	SlowGain     float64       `json:"-"` // keep doubling while throughput grows more than this
	ProbeGain    float64       `json:"-"` // keep adding while it grows more than this
	Rollback     float64       `json:"-"` // undo additions when throughput falls more than this
	EvictRatio   float64       `json:"-"` // replace connections slower than this × median
	Stall        time.Duration `json:"-"`
	MinSteal     int64         `json:"-"`
	SpreadIPs    bool          `json:"spreadIPs"`
	MaxPeers     int           `json:"maxPeers"`
	HalfOpen     int           `json:"-"`
	Slots        int           `json:"-"`
	Pipeline     int           `json:"-"`
	DupBlocks    int           `json:"-"`
	WebseedConns int           `json:"-"`
	RaceMax      int64         `json:"-"` // HTTP endgame: re-fetch a straggling piece up to this size on a spare connection (0 = never)
}

var greedProfiles = map[string]Greed{
	"polite": {Name: "polite", MaxConns: 8, InitConns: 4, SlowGain: 0.25, ProbeGain: 0.08, Rollback: -0.03, EvictRatio: 0.15,
		Stall: 30 * time.Second, MinSteal: 512 << 10, MaxPeers: 80, HalfOpen: 15, Slots: 4, Pipeline: 8, DupBlocks: 2, WebseedConns: 2},
	"fast": {Name: "fast", MaxConns: 32, InitConns: 8, SlowGain: 0.15, ProbeGain: 0.05, Rollback: -0.05, EvictRatio: 0.25,
		Stall: 20 * time.Second, MinSteal: 128 << 10, MaxPeers: 200, HalfOpen: 40, Slots: 6, Pipeline: 16, DupBlocks: 2, WebseedConns: 4, RaceMax: 4 << 20},
	"greedy": {Name: "greedy", MaxConns: 128, InitConns: 16, SlowGain: 0.06, ProbeGain: 0.02, Rollback: -0.10, EvictRatio: 0.4,
		Stall: 10 * time.Second, MinSteal: 64 << 10, SpreadIPs: true, MaxPeers: 500, HalfOpen: 100, Slots: 8, Pipeline: 48, DupBlocks: 4, WebseedConns: 8, RaceMax: 16 << 20},
}

func GreedProfile(name string) Greed {
	if g, ok := greedProfiles[name]; ok {
		return g
	}
	return greedProfiles["greedy"]
}

// ipSpreader rotates new connections across every IP a host resolves to, so
// per-IP limits and single overloaded front-ends stop being a bottleneck.
type ipSpreader struct {
	on    atomic.Bool
	mu    sync.Mutex
	cache map[string]*spreadEntry
	stats map[string]map[netip.Addr]*ipStat
	paths atomic.Pointer[[]*netPath]   // networks to use together (nil: just the system's choice)
	proxy atomic.Pointer[proxySetting] // nil: the system's proxy settings
}

type spreadEntry struct {
	ips []netip.Addr
	rtt map[netip.Addr]time.Duration // handshake times from the edge hunt
	at  time.Time
	n   uint32
}

func (sp *ipSpreader) lookup(ctx context.Context, host string) []netip.Addr {
	sp.mu.Lock()
	e := sp.cache[host]
	sp.mu.Unlock()
	if e != nil && time.Since(e.at) < 5*time.Minute {
		return e.ips
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil
	}
	for i := range ips {
		ips[i] = ips[i].Unmap()
	}
	sp.mu.Lock()
	if sp.cache == nil {
		sp.cache = map[string]*spreadEntry{}
	}
	sp.cache[host] = &spreadEntry{ips: ips, at: time.Now()}
	sp.mu.Unlock()
	return ips
}

// Count reports how many addresses host has (for the event log).
func (sp *ipSpreader) Count(ctx context.Context, host string) int {
	return len(sp.lookup(ctx, host))
}

// dial picks the server address with the best per-connection speed (when
// spreading is on) and counts bytes per address so slow edges get fewer
// connections. With several networks switched on, it also picks the network.
func (sp *ipSpreader) dial(ctx context.Context, d *net.Dialer, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return d.DialContext(ctx, network, addr)
	}
	wrap := func(c net.Conn, ip netip.Addr, p *netPath) net.Conn {
		st := sp.stat(host, ip)
		st.active.Add(1)
		if p != nil {
			p.st.active.Add(1)
		}
		return &countingConn{Conn: c, st: st, path: p}
	}
	multi := sp.paths.Load() != nil
	literal, lerr := netip.ParseAddr(host)
	if !multi && (lerr == nil || !sp.on.Load()) {
		c, err := d.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		if lerr == nil {
			return wrap(c, literal.Unmap(), nil), nil
		}
		if ap, err := netip.ParseAddrPort(c.RemoteAddr().String()); err == nil {
			return wrap(c, ap.Addr().Unmap(), nil), nil
		}
		return c, nil
	}
	var ips []netip.Addr
	if lerr == nil {
		ips = []netip.Addr{literal.Unmap()}
	} else {
		ips = sp.lookup(ctx, host)
	}
	if len(ips) == 0 {
		return d.DialContext(ctx, network, addr)
	}
	tried := map[netip.Addr]bool{}
	var lastErr error
	for len(tried) < len(ips) {
		var ip netip.Addr
		if sp.on.Load() || len(ips) == 1 {
			ip = sp.pickIP(host, ips, tried)
		} else {
			for _, x := range ips { // not spreading: the resolver's order
				if !tried[x] {
					ip = x
					break
				}
			}
		}
		if !ip.IsValid() {
			break
		}
		tried[ip] = true
		if !multi {
			c, err := d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return wrap(c, ip, nil), nil
			}
			lastErr = err
			continue
		}
		// Several networks: try the best one for this address, then the others.
		skip := map[*netPath]bool{}
		for {
			p := sp.pickPath(ip, skip)
			if p == nil {
				break
			}
			skip[p] = true
			c, err := dialPath(ctx, d, p, ip, port)
			if err == nil {
				return wrap(c, ip, p), nil
			}
			lastErr = err
			if ctx.Err() != nil {
				return nil, err
			}
			p.mu.Lock()
			p.failedAt = time.Now()
			p.mu.Unlock()
		}
	}
	if multi { // every network refused: let the system choose
		if c, err := d.DialContext(ctx, network, addr); err == nil {
			return c, nil
		}
	}
	if lastErr == nil {
		lastErr = errors.New("no address reachable")
	}
	return nil, lastErr
}

// Event is one line in a download's "what Glutton is doing" feed.
type Event struct {
	T int64  `json:"t"` // unix ms
	K string `json:"k"` // kind
	M string `json:"m"`
}

// multiWaiter applies several limiters in turn.
type multiWaiter []*Limiter

func (m multiWaiter) Wait(ctx context.Context, n int64) error {
	for _, l := range m {
		if err := l.Wait(ctx, n); err != nil {
			return err
		}
	}
	return nil
}
