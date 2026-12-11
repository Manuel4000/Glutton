package torrent

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type announceReq struct {
	InfoHash   [20]byte
	PeerID     [20]byte
	Port       int
	Uploaded   int64
	Downloaded int64
	Left       int64
	Event      string // "", started, completed, stopped
	NumWant    int
	Key        uint32
}

type announceResp struct {
	Interval time.Duration
	MinInt   time.Duration
	Peers    []netip.AddrPort
	Seeders  int
	Leechers int
}

func announce(ctx context.Context, hc *http.Client, tracker string, r announceReq) (*announceResp, error) {
	u, err := url.Parse(tracker)
	if err != nil {
		return nil, err
	}
	switch u.Scheme {
	case "http", "https":
		return announceHTTP(ctx, hc, u, r)
	case "udp":
		return announceUDP(ctx, u.Host, r)
	}
	return nil, fmt.Errorf("unsupported tracker scheme %q", u.Scheme)
}

func announceHTTP(ctx context.Context, hc *http.Client, u *url.URL, r announceReq) (*announceResp, error) {
	q := fmt.Sprintf("info_hash=%s&peer_id=%s&port=%d&uploaded=%d&downloaded=%d&left=%d&compact=1&numwant=%d&key=%08x",
		url.QueryEscape(string(r.InfoHash[:])), url.QueryEscape(string(r.PeerID[:])), r.Port,
		r.Uploaded, r.Downloaded, r.Left, r.NumWant, r.Key)
	if r.Event != "" {
		q += "&event=" + r.Event
	}
	full := u.String()
	if strings.Contains(full, "?") {
		full += "&" + q
	} else {
		full += "?" + q
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, full, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Glutton/1.0")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("tracker HTTP %d", resp.StatusCode)
	}
	v, err := Decode(body)
	if err != nil {
		return nil, errors.New("tracker sent an invalid reply")
	}
	d, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("tracker sent an invalid reply")
	}
	if f := dstr(d, "failure reason"); f != "" {
		return nil, errors.New("tracker: " + f)
	}
	out := &announceResp{Interval: 30 * time.Minute}
	if iv, ok := dint(d, "interval"); ok && iv > 0 {
		out.Interval = time.Duration(min(iv, 7*86400)) * time.Second // a huge number would overflow
	}
	if iv, ok := dint(d, "min interval"); ok && iv > 0 {
		out.MinInt = time.Duration(min(iv, 7*86400)) * time.Second
	}
	if n, ok := dint(d, "complete"); ok {
		out.Seeders = int(n)
	}
	if n, ok := dint(d, "incomplete"); ok {
		out.Leechers = int(n)
	}
	switch p := d["peers"].(type) {
	case string:
		out.Peers = append(out.Peers, parseCompact([]byte(p), 6)...)
	case []any:
		for _, e := range p {
			pd, ok := e.(map[string]any)
			if !ok {
				continue
			}
			port, _ := dint(pd, "port")
			if ip, err := netip.ParseAddr(dstr(pd, "ip")); err == nil && port > 0 && port < 65536 {
				out.Peers = append(out.Peers, netip.AddrPortFrom(ip.Unmap(), uint16(port)))
			}
		}
	}
	if p6 := dstr(d, "peers6"); p6 != "" {
		out.Peers = append(out.Peers, parseCompact([]byte(p6), 18)...)
	}
	return out, nil
}

func parseCompact(b []byte, size int) []netip.AddrPort {
	var out []netip.AddrPort
	for i := 0; i+size <= len(b); i += size {
		var ip netip.Addr
		if size == 6 {
			ip = netip.AddrFrom4([4]byte(b[i : i+4]))
		} else {
			ip = netip.AddrFrom16([16]byte(b[i : i+16])).Unmap()
		}
		port := binary.BigEndian.Uint16(b[i+size-2:])
		if port != 0 && ip.IsValid() && !ip.IsUnspecified() {
			out = append(out, netip.AddrPortFrom(ip, port))
		}
	}
	return out
}

func compactAddr(ap netip.AddrPort) []byte {
	ip := ap.Addr().Unmap()
	b := ip.AsSlice()
	b = binary.BigEndian.AppendUint16(b, ap.Port())
	return b
}

// BEP 15 UDP tracker protocol.
func announceUDP(ctx context.Context, host string, r announceReq) (*announceResp, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "udp", host)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	v6 := false
	if ua, ok := conn.RemoteAddr().(*net.UDPAddr); ok && ua.IP.To4() == nil {
		v6 = true
	}
	exchange := func(req []byte, minLen int, action uint32) ([]byte, error) {
		tid := binary.BigEndian.Uint32(req[12:16])
		buf := make([]byte, 64<<10)
		for attempt := 0; attempt < 3; attempt++ {
			if _, err := conn.Write(req); err != nil {
				return nil, err
			}
			deadline := time.Now().Add(time.Duration(3<<attempt) * time.Second)
			if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
				deadline = dl
			}
			conn.SetReadDeadline(deadline)
			for {
				n, err := conn.Read(buf)
				if err != nil {
					if ne, ok := err.(net.Error); ok && ne.Timeout() {
						break
					}
					return nil, err
				}
				if n < 8 || binary.BigEndian.Uint32(buf[4:8]) != tid {
					continue
				}
				act := binary.BigEndian.Uint32(buf[0:4])
				if act == 3 {
					return nil, errors.New("tracker: " + string(buf[8:n]))
				}
				if act != action || n < minLen {
					continue
				}
				return append([]byte(nil), buf[:n]...), nil
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
		return nil, errors.New("UDP tracker did not answer")
	}
	tid := func() []byte { b := make([]byte, 4); rand.Read(b); return b }

	// connect
	req := make([]byte, 16)
	binary.BigEndian.PutUint64(req[0:8], 0x41727101980)
	binary.BigEndian.PutUint32(req[8:12], 0)
	copy(req[12:16], tid())
	resp, err := exchange(req, 16, 0)
	if err != nil {
		return nil, err
	}
	connID := binary.BigEndian.Uint64(resp[8:16])

	// announce
	req = make([]byte, 98)
	binary.BigEndian.PutUint64(req[0:8], connID)
	binary.BigEndian.PutUint32(req[8:12], 1)
	copy(req[12:16], tid())
	copy(req[16:36], r.InfoHash[:])
	copy(req[36:56], r.PeerID[:])
	binary.BigEndian.PutUint64(req[56:64], uint64(r.Downloaded))
	binary.BigEndian.PutUint64(req[64:72], uint64(max(r.Left, 0)))
	binary.BigEndian.PutUint64(req[72:80], uint64(r.Uploaded))
	ev := map[string]uint32{"": 0, "completed": 1, "started": 2, "stopped": 3}[r.Event]
	binary.BigEndian.PutUint32(req[80:84], ev)
	binary.BigEndian.PutUint32(req[88:92], r.Key)
	binary.BigEndian.PutUint32(req[92:96], uint32(int32(r.NumWant)))
	binary.BigEndian.PutUint16(req[96:98], uint16(r.Port))
	resp, err = exchange(req, 20, 1)
	if err != nil {
		return nil, err
	}
	out := &announceResp{
		Interval: time.Duration(binary.BigEndian.Uint32(resp[8:12])) * time.Second,
		Leechers: int(binary.BigEndian.Uint32(resp[12:16])),
		Seeders:  int(binary.BigEndian.Uint32(resp[16:20])),
	}
	size := 6
	if v6 {
		size = 18
	}
	out.Peers = parseCompact(resp[20:], size)
	if out.Interval <= 0 {
		out.Interval = 30 * time.Minute
	}
	return out, nil
}

// PublicTrackers is a fallback list of long-running public trackers; the client
// refreshes it at runtime from a maintained list when it can.
var PublicTrackers = []string{
	"udp://tracker.opentrackr.org:1337/announce",
	"udp://open.stealth.si:80/announce",
	"udp://tracker.torrent.eu.org:451/announce",
	"udp://exodus.desync.com:6969/announce",
	"udp://open.demonii.com:1337/announce",
	"udp://explodie.org:6969/announce",
	"udp://tracker.tiny-vps.com:6969/announce",
	"udp://tracker.dler.org:6969/announce",
	"udp://tracker.theoks.net:6969/announce",
	"udp://opentracker.io:6969/announce",
	"https://tracker.tamersunion.org:443/announce",
	"http://tracker.opentrackr.org:1337/announce",
}

const trackerListURL = "https://raw.githubusercontent.com/ngosang/trackerslist/master/trackers_best.txt"

func fetchTrackerList(ctx context.Context, hc *http.Client) []string {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, trackerListURL, nil)
	resp, err := hc.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "udp://") || strings.HasPrefix(l, "http://") || strings.HasPrefix(l, "https://") {
			out = append(out, l)
		}
	}
	return out
}

func itoa(n int) string { return strconv.Itoa(n) }
