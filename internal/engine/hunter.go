package engine

import (
	"bufio"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ---------- integrity headers (RFC 9530 Repr-Digest, RFC 3230 Digest, cloud vendors) ----------

var digestAlgos = map[string]string{"sha-512": "sha512", "sha-256": "sha256", "sha512": "sha512", "sha256": "sha256",
	"sha": "sha1", "sha-1": "sha1", "sha1": "sha1", "md5": "md5"}

// digestFromHeaders returns "algo:hex" for the whole file if the server published one.
func digestFromHeaders(h http.Header, fullBody bool) (string, string) {
	best := func(cands map[string]string) string {
		for _, a := range []string{"sha512", "sha256", "sha1", "md5"} {
			if v, ok := cands[a]; ok {
				return a + ":" + v
			}
		}
		return ""
	}
	// RFC 9530: Repr-Digest: sha-256=:base64:, sha-512=:base64:
	if v := h.Get("Repr-Digest"); v != "" {
		c := map[string]string{}
		for _, part := range strings.Split(v, ",") {
			k, val, ok := strings.Cut(strings.TrimSpace(part), "=")
			if !ok {
				continue
			}
			val = strings.Trim(strings.TrimSpace(val), ":")
			if a, ok := digestAlgos[strings.ToLower(k)]; ok {
				if b, err := base64.StdEncoding.DecodeString(val); err == nil {
					c[a] = hex.EncodeToString(b)
				}
			}
		}
		if s := best(c); s != "" {
			return s, "the server's Repr-Digest header"
		}
	}
	// RFC 3230: Digest: SHA-256=base64 (used by Metalink/HTTP servers)
	if v := h.Get("Digest"); v != "" {
		c := map[string]string{}
		for _, part := range strings.Split(v, ",") {
			k, val, ok := strings.Cut(strings.TrimSpace(part), "=")
			if !ok {
				continue
			}
			if a, ok := digestAlgos[strings.ToLower(k)]; ok {
				if b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(val)); err == nil {
					c[a] = hex.EncodeToString(b)
				}
			}
		}
		if s := best(c); s != "" {
			return s, "the server's Digest header"
		}
	}
	// Google Cloud Storage: x-goog-hash: crc32c=..., md5=...
	for _, v := range h.Values("X-Goog-Hash") {
		for _, part := range strings.Split(v, ",") {
			k, val, ok := strings.Cut(strings.TrimSpace(part), "=")
			if ok && strings.EqualFold(k, "md5") {
				if b, err := base64.StdEncoding.DecodeString(val); err == nil && len(b) == 16 {
					return "md5:" + hex.EncodeToString(b), "Google Cloud Storage's hash header"
				}
			}
		}
	}
	if fullBody {
		if v := h.Get("Content-MD5"); v != "" {
			if b, err := base64.StdEncoding.DecodeString(v); err == nil && len(b) == 16 {
				return "md5:" + hex.EncodeToString(b), "the server's Content-MD5 header"
			}
		}
	}
	return "", ""
}

// ---------- Metalink/HTTP (RFC 6249) Link headers ----------

type linkInfo struct {
	mirrors  []string
	torrent  string
	metalink string
}

func parseLinks(h http.Header, base *url.URL) linkInfo {
	type pri struct {
		u string
		p int
	}
	var mir []pri
	var li linkInfo
	for _, v := range h.Values("Link") {
		for _, l := range splitLinks(v) {
			l = strings.TrimSpace(l)
			if !strings.HasPrefix(l, "<") {
				continue
			}
			end := strings.Index(l, ">")
			if end < 0 {
				continue
			}
			raw := l[1:end]
			params := strings.ToLower(l[end+1:])
			u, err := base.Parse(raw)
			if err != nil {
				continue
			}
			switch {
			case strings.Contains(params, "rel=duplicate") || strings.Contains(params, `rel="duplicate"`):
				if u.Scheme == "http" || u.Scheme == "https" {
					p := 999999
					if i := strings.Index(params, "pri="); i >= 0 {
						fmt.Sscan(strings.Trim(params[i+4:], `" ;`), &p)
					}
					mir = append(mir, pri{u.String(), p})
				}
			case strings.Contains(params, "application/x-bittorrent"):
				li.torrent = u.String()
			case strings.Contains(params, "application/metalink4+xml"):
				li.metalink = u.String()
			}
		}
	}
	sort.SliceStable(mir, func(i, j int) bool { return mir[i].p < mir[j].p })
	for _, m := range mir {
		li.mirrors = append(li.mirrors, m.u)
	}
	return li
}

func splitLinks(v string) []string {
	var out []string
	depth, start := 0, 0
	inQ := false
	for i, c := range v {
		switch {
		case c == '"':
			inQ = !inQ
		case c == '<' && !inQ:
			depth++
		case c == '>' && !inQ:
			depth--
		case c == ',' && depth == 0 && !inQ:
			out = append(out, v[start:i])
			start = i + 1
		}
	}
	return append(out, v[start:])
}

// ---------- checksum files published next to downloads ----------

// huntChecksum looks for SHA256SUMS-style files beside the download and returns
// "algo:hex" for our file name.
func huntChecksum(ctx context.Context, hc *http.Client, rawURL, name, ua string) (string, string) {
	u, err := url.Parse(rawURL)
	if err != nil || name == "" {
		return "", ""
	}
	dir := *u
	dir.RawQuery = ""
	dir.Path = path.Dir(u.Path) + "/"
	base := path.Base(u.Path)
	type cand struct{ url, algo string }
	var cands []cand
	for _, ext := range []struct{ e, a string }{{".sha256", "sha256"}, {".sha256sum", "sha256"}, {".sha512", "sha512"}, {".sha1", "sha1"}, {".md5", "md5"}} {
		c := *u
		c.Path = u.Path + ext.e
		cands = append(cands, cand{c.String(), ext.a})
	}
	for _, f := range []struct{ f, a string }{{"SHA256SUMS", "sha256"}, {"sha256sums.txt", "sha256"}, {"SHA512SUMS", "sha512"}, {"CHECKSUMS", ""}, {"MD5SUMS", "md5"}} {
		cands = append(cands, cand{dir.String() + f.f, f.a})
	}
	type res struct{ sum, src string }
	out := make(chan res, len(cands))
	var wg sync.WaitGroup
	for _, c := range cands {
		wg.Add(1)
		go func(c cand) {
			defer wg.Done()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
			if err != nil {
				return
			}
			if ua != "" {
				req.Header.Set("User-Agent", ua)
			}
			resp, err := hc.Do(req)
			if err != nil {
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != 200 || resp.ContentLength > 2<<20 {
				return
			}
			ct := resp.Header.Get("Content-Type")
			if strings.Contains(ct, "html") {
				return
			}
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
			if s := matchSumFile(string(b), c.algo, []string{name, base}); s != "" {
				out <- res{s, path.Base(c.url)}
			}
		}(c)
	}
	go func() { wg.Wait(); close(out) }()
	for r := range out {
		return r.sum, "the published " + r.src + " file"
	}
	return "", ""
}

var hexLen = map[int]string{32: "md5", 40: "sha1", 64: "sha256", 128: "sha512"}

func isHex(s string) bool {
	if s == "" {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// matchSumFile understands "hash  name", "hash *name", BSD "SHA256 (name) = hash" and bare "hash".
func matchSumFile(text, algo string, names []string) string {
	lines := strings.Split(strings.ReplaceAll(text, "\r", ""), "\n")
	pick := func(h string) string {
		h = strings.ToLower(h)
		a := hexLen[len(h)]
		if a == "" || !isHex(h) || (algo != "" && a != algo) {
			return ""
		}
		return a + ":" + h
	}
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") || strings.HasPrefix(l, "-----") {
			continue
		}
		if i := strings.Index(l, ") = "); i > 0 && strings.Contains(l, " (") {
			fn := l[strings.Index(l, " (")+2 : i]
			for _, n := range names {
				if fn == n {
					if s := pick(strings.TrimSpace(l[i+4:])); s != "" {
						return s
					}
				}
			}
			continue
		}
		f := strings.Fields(l)
		if len(f) >= 2 {
			fn := strings.TrimPrefix(f[len(f)-1], "*")
			fn = strings.TrimPrefix(fn, "./")
			for _, n := range names {
				if fn == n || path.Base(fn) == n {
					if s := pick(f[0]); s != "" {
						return s
					}
				}
			}
		}
	}
	if len(lines) <= 2 { // bare hash file
		f := strings.Fields(text)
		if len(f) >= 1 {
			return pick(f[0])
		}
	}
	return ""
}

// ---------- Metalink XML (RFC 5854 v4 and v3) ----------

type PieceHashes struct {
	Type   string   `json:"type"`
	Length int64    `json:"length"`
	Hashes []string `json:"hashes"`
}

type MetalinkFile struct {
	Name     string
	Size     int64
	Checksum string
	URLs     []string
	Pieces   *PieceHashes
	Torrent  string
}

func ParseMetalink(b []byte, base *url.URL) ([]MetalinkFile, error) {
	type hashX struct {
		Type  string `xml:"type,attr"`
		Piece string `xml:"piece,attr"`
		Value string `xml:",chardata"`
	}
	type piecesX struct {
		Length int64   `xml:"length,attr"`
		Type   string  `xml:"type,attr"`
		Hashes []hashX `xml:"hash"`
	}
	type urlX struct {
		Priority   int    `xml:"priority,attr"`
		Preference int    `xml:"preference,attr"`
		Type       string `xml:"type,attr"`
		Value      string `xml:",chardata"`
	}
	type metaurlX struct {
		Mediatype string `xml:"mediatype,attr"`
		Value     string `xml:",chardata"`
	}
	type fileX struct {
		Name     string     `xml:"name,attr"`
		Size     int64      `xml:"size"`
		Hashes   []hashX    `xml:"hash"`
		Pieces   []piecesX  `xml:"pieces"`
		URLs     []urlX     `xml:"url"`
		MetaURLs []metaurlX `xml:"metaurl"`
		// v3
		VHashes  []hashX   `xml:"verification>hash"`
		VPieces  []piecesX `xml:"verification>pieces"`
		Resource []urlX    `xml:"resources>url"`
	}
	type doc struct {
		Files  []fileX `xml:"file"`
		Files3 []fileX `xml:"files>file"`
	}
	var d doc
	if err := xml.Unmarshal(b, &d); err != nil {
		return nil, fmt.Errorf("not a valid metalink file: %w", err)
	}
	algo := func(t string) string { return digestAlgos[strings.ToLower(strings.ReplaceAll(t, "sha", "sha-"))+""] }
	normAlgo := func(t string) string {
		t = strings.ToLower(t)
		if a, ok := digestAlgos[t]; ok {
			return a
		}
		return algo(t)
	}
	var out []MetalinkFile
	for _, f := range append(d.Files, d.Files3...) {
		mf := MetalinkFile{Name: path.Base(strings.ReplaceAll(f.Name, "\\", "/")), Size: f.Size}
		hashes := append(f.Hashes, f.VHashes...)
		for _, pref := range []string{"sha512", "sha256", "sha1", "md5"} {
			for _, h := range hashes {
				if normAlgo(h.Type) == pref && mf.Checksum == "" && isHex(strings.TrimSpace(h.Value)) {
					mf.Checksum = pref + ":" + strings.ToLower(strings.TrimSpace(h.Value))
				}
			}
		}
		for _, p := range append(f.Pieces, f.VPieces...) {
			a := normAlgo(p.Type)
			if a == "" || p.Length <= 0 || len(p.Hashes) == 0 {
				continue
			}
			ph := &PieceHashes{Type: a, Length: p.Length}
			for _, h := range p.Hashes {
				ph.Hashes = append(ph.Hashes, strings.ToLower(strings.TrimSpace(h.Value)))
			}
			mf.Pieces = ph
			break
		}
		urls := append(f.URLs, f.Resource...)
		sort.SliceStable(urls, func(i, j int) bool {
			pi, pj := urls[i].Priority, urls[j].Priority
			if pi == 0 {
				pi = 1000 - urls[i].Preference
			}
			if pj == 0 {
				pj = 1000 - urls[j].Preference
			}
			return pi < pj
		})
		for _, u := range urls {
			pu, err := base.Parse(strings.TrimSpace(u.Value))
			if err != nil {
				continue
			}
			if pu.Scheme == "http" || pu.Scheme == "https" {
				mf.URLs = append(mf.URLs, pu.String())
			} else if strings.HasSuffix(pu.Path, ".torrent") || u.Type == "bittorrent" {
				mf.Torrent = pu.String()
			}
		}
		for _, m := range f.MetaURLs {
			if m.Mediatype == "torrent" {
				if pu, err := base.Parse(strings.TrimSpace(m.Value)); err == nil {
					mf.Torrent = pu.String()
				}
			}
		}
		if mf.Name == "" || mf.Name == "." || len(mf.URLs) == 0 && mf.Torrent == "" {
			continue
		}
		out = append(out, mf)
	}
	if len(out) == 0 {
		return nil, errors.New("the metalink lists no downloadable files")
	}
	return out, nil
}

func IsMetalinkURL(u string) bool {
	p := strings.ToLower(u)
	if i := strings.IndexAny(p, "?#"); i >= 0 {
		p = p[:i]
	}
	return strings.HasSuffix(p, ".meta4") || strings.HasSuffix(p, ".metalink")
}

// ---------- piece hashes: verify + repair ----------

func newHash(algo string) hash.Hash {
	switch algo {
	case "md5":
		return md5.New()
	case "sha1":
		return sha1.New()
	case "sha512":
		return sha512.New()
	}
	return sha256.New()
}

// badPieces returns the byte ranges whose piece hash doesn't match.
func badPieces(ra io.ReaderAt, size int64, ph *PieceHashes) [][2]int64 {
	var bad [][2]int64
	buf := make([]byte, ph.Length)
	for i, want := range ph.Hashes {
		off := int64(i) * ph.Length
		if off >= size {
			break
		}
		n := min(ph.Length, size-off)
		if _, err := ra.ReadAt(buf[:n], off); err != nil && err != io.EOF {
			bad = append(bad, [2]int64{off, off + n})
			continue
		}
		h := newHash(ph.Type)
		h.Write(buf[:n])
		if hex.EncodeToString(h.Sum(nil)) != want {
			bad = append(bad, [2]int64{off, off + n})
		}
	}
	return bad
}

// ---------- CDN edge hunting over DNS-over-HTTPS ----------

type dohAnswer struct {
	Answer []struct {
		Type int    `json:"type"`
		Data string `json:"data"`
	} `json:"Answer"`
}

// dohLookup asks a DNS-over-HTTPS resolver for host's A (qtype 1) or AAAA
// (qtype 28) records. With ecs set, the resolver is asked to answer as it
// would for someone in that subnet (EDNS Client Subnet, RFC 7871).
func dohLookup(ctx context.Context, hc *http.Client, endpoint, host string, qtype int, ecs string) []netip.Addr {
	q := endpoint + "?name=" + url.QueryEscape(host) + "&type=" + strconv.Itoa(qtype)
	if ecs != "" {
		q += "&edns_client_subnet=" + url.QueryEscape(ecs)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, q, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Accept", "application/dns-json")
	resp, err := hc.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	var a dohAnswer
	if json.NewDecoder(io.LimitReader(resp.Body, 256<<10)).Decode(&a) != nil {
		return nil
	}
	var out []netip.Addr
	for _, r := range a.Answer {
		if r.Type == qtype {
			if ip, err := netip.ParseAddr(r.Data); err == nil {
				out = append(out, ip)
			}
		}
	}
	return out
}

// elsewhere are address blocks of cloud regions on five continents (AWS:
// N. Virginia, Oregon, Frankfurt, London, Tokyo, Singapore, Sydney, São Paulo,
// Mumbai). Geo-DNS CDNs answer each with the edges they'd give someone there.
var elsewhere = []string{"3.80.0.0/24", "34.208.0.0/24", "3.120.0.0/24", "3.8.0.0/24", "13.112.0.0/24",
	"13.228.0.0/24", "13.236.0.0/24", "18.228.0.0/24", "13.232.0.0/24"}

var (
	dohCloudflare = "https://cloudflare-dns.com/dns-query"
	dohGoogle     = "https://dns.google/resolve" // honours edns_client_subnet; Cloudflare deliberately doesn't
)

// HuntResult is what the edge hunt found.
type HuntResult struct {
	Total     int
	BySource  map[string]int
	Answering int           // addresses that accepted a connection
	Fastest   time.Duration // best connect time
	Slowest   time.Duration
}

// hasIPv6 reports whether this computer has a route to the IPv6 internet.
// Connecting a UDP socket sends nothing; it only asks the OS for a route.
func hasIPv6() bool {
	c, err := net.Dial("udp6", "[2001:4860:4860::8888]:53")
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// HuntEdges collects every address host's CDN will admit to. It asks the
// system resolver, Cloudflare and Google; asks Google again as if from cloud
// regions around the world; adds IPv6 addresses when there's an IPv6 route;
// then times a TCP handshake to each one, drops the ones that don't answer,
// and remembers the times so new connections favour close, quick edges.
func (sp *ipSpreader) HuntEdges(ctx context.Context, hc *http.Client, host, port string) HuntResult {
	bySource := map[string]int{}
	if _, err := netip.ParseAddr(host); err == nil || host == "localhost" {
		return HuntResult{Total: 1, BySource: bySource}
	}
	seen := map[netip.Addr]bool{}
	var all []netip.Addr
	add := func(src string, ips []netip.Addr) {
		for _, ip := range ips {
			ip = ip.Unmap()
			if !seen[ip] {
				seen[ip] = true
				all = append(all, ip)
				bySource[src]++
			}
		}
	}
	v6 := hasIPv6()
	sys, _ := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if !v6 {
		sys = slicesFilter(sys, func(ip netip.Addr) bool { return ip.Unmap().Is4() })
	}
	add("system DNS", sys)
	type query struct {
		src, ep string
		qtype   int
		ecs     string
	}
	cf, gg := dohCloudflare, dohGoogle
	qs := []query{{"Cloudflare", cf, 1, ""}, {"Google", gg, 1, ""}}
	if v6 {
		qs = append(qs, query{"IPv6", cf, 28, ""}, query{"IPv6", gg, 28, ""})
	}
	for _, sub := range elsewhere {
		qs = append(qs, query{"other regions", gg, 1, sub})
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, q := range qs {
		wg.Add(1)
		go func(q query) {
			defer wg.Done()
			c, cancel := context.WithTimeout(ctx, 4*time.Second)
			defer cancel()
			ips := dohLookup(c, hc, q.ep, host, q.qtype, q.ecs)
			mu.Lock()
			add(q.src, ips)
			mu.Unlock()
		}(q)
	}
	wg.Wait()
	if len(all) == 0 {
		return HuntResult{BySource: bySource}
	}
	res := HuntResult{Total: len(all), BySource: bySource}
	if len(all) > 96 {
		all = all[:96]
	}
	// Time a handshake to each address, a few dozen at a time.
	rtt := map[netip.Addr]time.Duration{}
	sem := make(chan struct{}, 24)
	d := net.Dialer{Timeout: 1500 * time.Millisecond}
	for _, ip := range all {
		wg.Add(1)
		go func(ip netip.Addr) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			t0 := time.Now()
			c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ip.String(), port))
			if err != nil {
				return
			}
			took := time.Since(t0)
			c.Close()
			mu.Lock()
			rtt[ip] = took
			mu.Unlock()
		}(ip)
	}
	wg.Wait()
	if len(rtt) > 0 { // keep the ones that answered, quickest first
		alive := all[:0]
		for _, ip := range all {
			if _, ok := rtt[ip]; ok {
				alive = append(alive, ip)
			}
		}
		all = alive
		sort.SliceStable(all, func(i, j int) bool { return rtt[all[i]] < rtt[all[j]] })
		res.Answering, res.Fastest, res.Slowest = len(all), rtt[all[0]], rtt[all[len(all)-1]]
	}
	sp.mu.Lock()
	if sp.cache == nil {
		sp.cache = map[string]*spreadEntry{}
	}
	sp.cache[host] = &spreadEntry{ips: all, rtt: rtt, at: time.Now().Add(25 * time.Minute)} // keep for 30 min
	sp.mu.Unlock()
	return res
}

func slicesFilter[T any](s []T, keep func(T) bool) []T {
	var out []T
	for _, x := range s {
		if keep(x) {
			out = append(out, x)
		}
	}
	return out
}

// ---------- per-address speed tracking ----------

type ipStat struct {
	active atomic.Int32
	bytes  atomic.Int64
	prev   int64
	rate   float64 // per connection, bytes/s
}

type EdgeView struct {
	IP     string  `json:"ip"`
	Active int     `json:"active"`
	Speed  float64 `json:"speed"` // per connection
	Bytes  int64   `json:"bytes"`
}

type countingConn struct {
	net.Conn
	st     *ipStat
	path   *netPath // the network it runs over, when several are in use
	closed atomic.Bool
}

func (c *countingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.st.bytes.Add(int64(n))
	if c.path != nil {
		c.path.st.bytes.Add(int64(n))
	}
	return n, err
}

func (c *countingConn) Close() error {
	if !c.closed.Swap(true) {
		c.st.active.Add(-1)
		if c.path != nil {
			c.path.st.active.Add(-1)
		}
	}
	return c.Conn.Close()
}

func (sp *ipSpreader) stat(host string, ip netip.Addr) *ipStat {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	if sp.stats == nil {
		sp.stats = map[string]map[netip.Addr]*ipStat{}
	}
	m := sp.stats[host]
	if m == nil {
		m = map[netip.Addr]*ipStat{}
		sp.stats[host] = m
	}
	s := m[ip]
	if s == nil {
		s = &ipStat{}
		m[ip] = s
	}
	return s
}

// tick updates per-connection speeds (called every second).
func (sp *ipSpreader) tick() {
	sp.tickPaths()
	sp.mu.Lock()
	defer sp.mu.Unlock()
	for _, m := range sp.stats {
		for _, s := range m {
			b := s.bytes.Load()
			d := float64(b - s.prev)
			s.prev = b
			if a := s.active.Load(); a > 0 {
				s.rate = ewma(s.rate, d/float64(a), 0.3)
			}
		}
	}
}

// Edges reports per-address stats for host (most active first).
func (sp *ipSpreader) Edges(host string) []EdgeView {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	var out []EdgeView
	for ip, s := range sp.stats[host] {
		out = append(out, EdgeView{IP: ip.String(), Active: int(s.active.Load()), Speed: s.rate, Bytes: s.bytes.Load()})
	}
	if e := sp.cache[host]; e != nil {
		for _, ip := range e.ips {
			if _, ok := sp.stats[host][ip]; !ok {
				out = append(out, EdgeView{IP: ip.String()})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Active != out[j].Active {
			return out[i].Active > out[j].Active
		}
		return out[i].Bytes > out[j].Bytes
	})
	return out
}

// pickIP prefers the address with the best expected per-connection speed given
// how many connections already use it; untried addresses get a fair chance.
func (sp *ipSpreader) pickIP(host string, ips []netip.Addr, skip map[netip.Addr]bool) netip.Addr {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	m := sp.stats[host]
	best, bestScore := netip.Addr{}, -1.0
	maxRate := 1.0
	for _, s := range m {
		maxRate = max(maxRate, s.rate)
	}
	e := sp.cache[host]
	start := 0
	var best0 time.Duration
	if e != nil {
		start = int(e.n)
		e.n++
		for _, d := range e.rtt {
			if best0 == 0 || d < best0 {
				best0 = d
			}
		}
	}
	for k := range ips {
		ip := ips[(start+k)%len(ips)]
		if skip[ip] {
			continue
		}
		rate, active := maxRate*1.15, 0.0
		if e != nil && best0 > 0 {
			// Untried: expect speed in proportion to how quickly it answered
			// (a TCP window's worth per round trip), never below a quarter.
			if r, ok := e.rtt[ip]; ok && r > 0 {
				rate *= math.Max(0.25, math.Min(1, float64(best0+2*time.Millisecond)/float64(r)))
			}
		}
		if s := m[ip]; s != nil {
			active = float64(s.active.Load())
			if s.rate > 0 {
				rate = s.rate
			}
		}
		if score := rate / (active + 1); score > bestScore {
			best, bestScore = ip, score
		}
	}
	return best
}

func itoa64(n int64) string { return strconv.FormatInt(n, 10) }

var _ = bufio.NewReader
