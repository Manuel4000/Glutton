package torrent

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"errors"
	"net"
	"net/netip"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// DHT is a BEP 5 Mainline DHT node: it finds peers for info hashes without
// trackers, answers other nodes' queries, and remembers good nodes across runs.
type DHT struct {
	conn      *net.UDPConn
	id        [20]byte
	mu        sync.Mutex
	nodes     map[netip.AddrPort]*dhtNode
	pending   map[string]dhtPending
	nextTID   uint16
	secret    [2][8]byte
	rotated   time.Time
	store     map[[20]byte]map[netip.AddrPort]time.Time
	closed    chan struct{}
	Queries   atomic.Int64
	Bootstrap []string
}

type dhtNode struct {
	id    [20]byte
	addr  netip.AddrPort
	seen  time.Time
	fails int
}

type dhtPending struct {
	ch   chan map[string]any
	addr netip.AddrPort
}

var defaultBootstrap = []string{
	"router.bittorrent.com:6881", "router.utorrent.com:6881", "dht.transmissionbt.com:6881",
	"dht.libtorrent.org:25401", "dht.aelitis.com:6881",
}

const maxDHTNodes = 4000

func newDHT(port int) (*DHT, error) {
	c, err := net.ListenUDP("udp4", &net.UDPAddr{Port: port})
	if err != nil {
		return nil, err
	}
	d := &DHT{conn: c, nodes: map[netip.AddrPort]*dhtNode{}, pending: map[string]dhtPending{},
		store: map[[20]byte]map[netip.AddrPort]time.Time{}, closed: make(chan struct{}), Bootstrap: defaultBootstrap}
	rand.Read(d.id[:])
	rand.Read(d.secret[0][:])
	d.secret[1] = d.secret[0]
	d.rotated = time.Now()
	go d.readLoop()
	go d.maintain()
	return d, nil
}

func (d *DHT) Close() {
	select {
	case <-d.closed:
	default:
		close(d.closed)
		d.conn.Close()
	}
}

func (d *DHT) NodeCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.nodes)
}

func xorDist(a, b [20]byte) (o [20]byte) {
	for i := range a {
		o[i] = a[i] ^ b[i]
	}
	return
}

func (d *DHT) addNode(id string, addr netip.AddrPort) {
	if len(id) != 20 || !addr.IsValid() || addr.Port() == 0 || !addr.Addr().Is4() {
		return
	}
	var nid [20]byte
	copy(nid[:], id)
	if nid == d.id {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if n, ok := d.nodes[addr]; ok {
		n.id, n.seen, n.fails = nid, time.Now(), 0
		return
	}
	if len(d.nodes) >= maxDHTNodes {
		var worst *dhtNode
		for _, n := range d.nodes {
			if worst == nil || n.fails > worst.fails || (n.fails == worst.fails && n.seen.Before(worst.seen)) {
				worst = n
			}
		}
		if worst == nil || time.Since(worst.seen) < 10*time.Minute && worst.fails == 0 {
			return
		}
		delete(d.nodes, worst.addr)
	}
	d.nodes[addr] = &dhtNode{id: nid, addr: addr, seen: time.Now()}
}

func (d *DHT) closest(target [20]byte, k int) []*dhtNode {
	d.mu.Lock()
	list := make([]*dhtNode, 0, len(d.nodes))
	for _, n := range d.nodes {
		if n.fails < 2 {
			list = append(list, n)
		}
	}
	d.mu.Unlock()
	sort.Slice(list, func(i, j int) bool {
		a, b := xorDist(list[i].id, target), xorDist(list[j].id, target)
		return bytes.Compare(a[:], b[:]) < 0
	})
	if len(list) > k {
		list = list[:k]
	}
	return list
}

func compactNodes(ns []*dhtNode) string {
	var b []byte
	for _, n := range ns {
		b = append(b, n.id[:]...)
		b = append(b, compactAddr(n.addr)...)
	}
	return string(b)
}

func (d *DHT) token(ip netip.Addr, gen int) string {
	h := sha1.New()
	h.Write(d.secret[gen][:])
	h.Write(ip.AsSlice())
	return string(h.Sum(nil)[:8])
}

func (d *DHT) send(addr netip.AddrPort, msg map[string]any) {
	d.conn.WriteToUDPAddrPort(Encode(msg), addr)
}

func (d *DHT) readLoop() {
	buf := make([]byte, 65536)
	for {
		n, from, err := d.conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			select {
			case <-d.closed:
				return
			default:
				continue
			}
		}
		d.handlePacketSafely(buf[:n], netip.AddrPortFrom(from.Addr().Unmap(), from.Port()))
	}
}

// handlePacketSafely drops a packet that hits a bug, instead of crashing.
func (d *DHT) handlePacketSafely(b []byte, from netip.AddrPort) {
	defer survive("a DHT packet", nil, &d.mu)
	d.handlePacket(b, from)
}

// handlePacket handles one UDP packet from anyone on the internet.
func (d *DHT) handlePacket(b []byte, from netip.AddrPort) {
	v, err := Decode(b)
	if err != nil {
		return
	}
	m, ok := v.(map[string]any)
	if !ok {
		return
	}
	t := dstr(m, "t")
	switch dstr(m, "y") {
	case "r", "e":
		d.mu.Lock()
		p, ok := d.pending[t]
		if ok && p.addr == from {
			delete(d.pending, t)
		} else {
			ok = false
		}
		d.mu.Unlock()
		if !ok {
			return
		}
		r := ddict(m, "r")
		if r != nil {
			d.addNode(dstr(r, "id"), from)
		}
		p.ch <- r
	case "q":
		d.handleQuery(m, t, from)
	}
}

func (d *DHT) handleQuery(m map[string]any, t string, from netip.AddrPort) {
	a := ddict(m, "a")
	if a == nil || len(dstr(a, "id")) != 20 {
		return
	}
	reply := map[string]any{"id": string(d.id[:])}
	var target [20]byte
	switch q := dstr(m, "q"); q {
	case "ping":
	case "find_node":
		copy(target[:], dstr(a, "target"))
		reply["nodes"] = compactNodes(d.closest(target, 8))
	case "get_peers":
		copy(target[:], dstr(a, "info_hash"))
		reply["token"] = d.token(from.Addr(), 0)
		d.mu.Lock()
		var vals []any
		for p, at := range d.store[target] {
			if time.Since(at) < 30*time.Minute && len(vals) < 50 {
				vals = append(vals, string(compactAddr(p)))
			}
		}
		d.mu.Unlock()
		if len(vals) > 0 {
			reply["values"] = vals
		}
		reply["nodes"] = compactNodes(d.closest(target, 8))
	case "announce_peer":
		copy(target[:], dstr(a, "info_hash"))
		tok := dstr(a, "token")
		if tok != d.token(from.Addr(), 0) && tok != d.token(from.Addr(), 1) {
			d.send(from, map[string]any{"t": t, "y": "e", "e": []any{int64(203), "bad token"}})
			return
		}
		port, _ := dint(a, "port")
		if ip, _ := dint(a, "implied_port"); ip == 1 {
			port = int64(from.Port())
		}
		if port > 0 && port < 65536 {
			d.mu.Lock()
			if d.store[target] == nil {
				if len(d.store) > 5000 {
					d.store = map[[20]byte]map[netip.AddrPort]time.Time{}
				}
				d.store[target] = map[netip.AddrPort]time.Time{}
			}
			d.store[target][netip.AddrPortFrom(from.Addr(), uint16(port))] = time.Now()
			d.mu.Unlock()
		}
	default:
		d.send(from, map[string]any{"t": t, "y": "e", "e": []any{int64(204), "method unknown"}})
		return
	}
	d.send(from, map[string]any{"t": t, "y": "r", "r": reply})
	d.addNode(dstr(a, "id"), from)
}

var errDHTTimeout = errors.New("dht timeout")

func (d *DHT) query(ctx context.Context, addr netip.AddrPort, q string, a map[string]any) (map[string]any, error) {
	ch := make(chan map[string]any, 1)
	d.mu.Lock()
	d.nextTID++
	tid := string([]byte{byte(d.nextTID >> 8), byte(d.nextTID)})
	d.pending[tid] = dhtPending{ch: ch, addr: addr}
	d.mu.Unlock()
	a["id"] = string(d.id[:])
	d.send(addr, map[string]any{"t": tid, "y": "q", "q": q, "a": a})
	d.Queries.Add(1)
	t := time.NewTimer(2500 * time.Millisecond)
	defer t.Stop()
	select {
	case r := <-ch:
		if r == nil {
			return nil, errors.New("dht error reply")
		}
		return r, nil
	case <-t.C:
	case <-ctx.Done():
	}
	d.mu.Lock()
	delete(d.pending, tid)
	if n, ok := d.nodes[addr]; ok {
		n.fails++
		if n.fails >= 3 {
			delete(d.nodes, addr)
		}
	}
	d.mu.Unlock()
	return nil, errDHTTimeout
}

type lookupCand struct {
	id      [20]byte
	addr    netip.AddrPort
	dist    [20]byte
	queried bool
	ok      bool
	token   string
}

// lookup walks the DHT toward target (alpha=8 parallel queries — aggressive).
func (d *DHT) lookup(ctx context.Context, target [20]byte, getPeers bool, onPeers func([]netip.AddrPort)) []*lookupCand {
	const alpha, k = 8, 16
	cands := map[netip.AddrPort]*lookupCand{}
	add := func(id [20]byte, addr netip.AddrPort, known bool) {
		if _, ok := cands[addr]; ok || !addr.IsValid() {
			return
		}
		c := &lookupCand{id: id, addr: addr}
		if known {
			c.dist = xorDist(id, target)
		} else {
			for i := range c.dist {
				c.dist[i] = 0xff
			}
		}
		cands[addr] = c
	}
	for _, n := range d.closest(target, k*2) {
		add(n.id, n.addr, true)
	}
	if len(cands) < 8 {
		for _, h := range d.Bootstrap {
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", hostOnly(h))
			if err != nil {
				continue
			}
			for _, ip := range ips {
				add([20]byte{}, netip.AddrPortFrom(ip.Unmap(), portOnly(h)), false)
			}
		}
	}
	type res struct {
		c *lookupCand
		r map[string]any
	}
	results := make(chan res, alpha)
	inflight, total := 0, 0
	for {
		sorted := make([]*lookupCand, 0, len(cands))
		for _, c := range cands {
			sorted = append(sorted, c)
		}
		sort.Slice(sorted, func(i, j int) bool { return bytes.Compare(sorted[i].dist[:], sorted[j].dist[:]) < 0 })
		// Only nodes among the closest that answered or are untried matter.
		window := 0
		for _, c := range sorted {
			if inflight >= alpha || total >= 500 {
				break
			}
			if c.queried && !c.ok {
				continue
			}
			window++
			if window > k {
				break
			}
			if !c.queried {
				c.queried = true
				inflight++
				total++
				go func(c *lookupCand) {
					a := map[string]any{}
					q := "find_node"
					if getPeers {
						q = "get_peers"
						a["info_hash"] = string(target[:])
					} else {
						a["target"] = string(target[:])
					}
					r, _ := d.query(ctx, c.addr, q, a)
					results <- res{c, r}
				}(c)
			}
		}
		if inflight == 0 {
			break
		}
		select {
		case <-ctx.Done():
			// drain in background
			go func(n int) {
				for i := 0; i < n; i++ {
					<-results
				}
			}(inflight)
			inflight = 0
		case r := <-results:
			inflight--
			if r.r == nil {
				continue
			}
			r.c.ok = true
			if id := dstr(r.r, "id"); len(id) == 20 {
				copy(r.c.id[:], id)
				r.c.dist = xorDist(r.c.id, target)
			}
			r.c.token = dstr(r.r, "token")
			nodes := []byte(dstr(r.r, "nodes"))
			for i := 0; i+26 <= len(nodes); i += 26 {
				var id [20]byte
				copy(id[:], nodes[i:i+20])
				ap := parseCompact(nodes[i+20:i+26], 6)
				if len(ap) == 1 {
					add(id, ap[0], true)
				}
			}
			if getPeers && onPeers != nil {
				var peers []netip.AddrPort
				for _, v := range dlist(r.r, "values") {
					if s, ok := v.(string); ok {
						peers = append(peers, parseCompact([]byte(s), 6)...)
					}
				}
				if len(peers) > 0 {
					onPeers(peers)
				}
			}
		}
		if ctx.Err() != nil {
			break
		}
	}
	var out []*lookupCand
	for _, c := range cands {
		if c.ok {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return bytes.Compare(out[i].dist[:], out[j].dist[:]) < 0 })
	if len(out) > k {
		out = out[:k]
	}
	return out
}

// GetPeers finds peers for ih and announces us (port>0) to the closest nodes.
func (d *DHT) GetPeers(ctx context.Context, ih [20]byte, port int, onPeers func([]netip.AddrPort)) int {
	closest := d.lookup(ctx, ih, true, onPeers)
	if port > 0 {
		for i, c := range closest {
			if i >= 8 || c.token == "" {
				continue
			}
			go d.query(context.Background(), c.addr, "announce_peer", map[string]any{
				"info_hash": string(ih[:]), "port": int64(port), "token": c.token, "implied_port": int64(1)})
		}
	}
	return len(closest)
}

// Ping adds a node learned elsewhere (e.g. a peer's PORT message).
func (d *DHT) Ping(addr netip.AddrPort) {
	go d.query(context.Background(), addr, "ping", map[string]any{})
}

func (d *DHT) bootstrap(ctx context.Context) {
	d.lookup(ctx, d.id, false, nil)
}

func (d *DHT) maintain() {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-d.closed:
			return
		case <-t.C:
		}
		d.mu.Lock()
		if time.Since(d.rotated) > 5*time.Minute {
			d.secret[1] = d.secret[0]
			rand.Read(d.secret[0][:])
			d.rotated = time.Now()
		}
		for a, n := range d.nodes {
			if time.Since(n.seen) > 45*time.Minute && len(d.nodes) > 500 {
				delete(d.nodes, a)
			}
		}
		count := len(d.nodes)
		d.mu.Unlock()
		if count < 300 {
			var target [20]byte
			rand.Read(target[:])
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			d.lookup(ctx, target, false, nil)
			cancel()
		}
	}
}

// Export returns good nodes in compact form for the next start.
func (d *DHT) Export() []byte {
	d.mu.Lock()
	defer d.mu.Unlock()
	var b []byte
	n := 0
	for _, nd := range d.nodes {
		if nd.fails == 0 && n < 500 {
			b = append(b, nd.id[:]...)
			b = append(b, compactAddr(nd.addr)...)
			n++
		}
	}
	return b
}

func (d *DHT) Import(b []byte) {
	for i := 0; i+26 <= len(b); i += 26 {
		if ap := parseCompact(b[i+20:i+26], 6); len(ap) == 1 {
			d.addNode(string(b[i:i+20]), ap[0])
		}
	}
}

func hostOnly(hp string) string {
	h, _, err := net.SplitHostPort(hp)
	if err != nil {
		return hp
	}
	return h
}

func portOnly(hp string) uint16 {
	_, p, err := net.SplitHostPort(hp)
	if err != nil {
		return 6881
	}
	var n int
	for _, c := range p {
		n = n*10 + int(c-'0')
	}
	return uint16(n)
}
