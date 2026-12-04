package engine

import (
	"context"
	"net"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Eating from every network at once.
//
// A laptop on Wi-Fi with a phone plugged in, or a desktop with Ethernet and
// Wi-Fi, has two independent routes to the internet, and normally uses one.
// With more than one network switched on in Settings, every new connection
// is pinned to a network of its own (IP_BOUND_IF on macOS, IP_UNICAST_IF on
// Windows, SO_BINDTODEVICE on Linux) and goes to whichever network is
// delivering the most per connection. Work stealing does the rest: a slow
// 4G link just ends up with smaller pieces. The speeds add up.

// NetInfo describes one network the computer is connected to.
type NetInfo struct {
	Name    string `json:"name"`    // the system's name for it (en0, Wi-Fi, wlan0)
	Label   string `json:"label"`   // what people call it
	Addr    string `json:"addr"`    // its address on that network
	Default bool   `json:"default"` // the one the system uses on its own
	Enabled bool   `json:"enabled"`
}

type pathStat struct {
	active atomic.Int32
	bytes  atomic.Int64
	prev   int64   // tick only
	rate   float64 // per connection, bytes/s; guarded by netPath.mu
}

type netPath struct {
	name     string
	label    string
	index    int
	v4, v6   netip.Addr
	st       pathStat
	mu       sync.Mutex
	failedAt time.Time
}

func (p *netPath) local(remote netip.Addr) (netip.Addr, bool) {
	if remote.Is6() && !remote.Is4In6() {
		return p.v6, p.v6.IsValid()
	}
	return p.v4, p.v4.IsValid()
}

// PathView is one network's share of the work, for "Under the hood".
type PathView struct {
	Name   string  `json:"name"`
	Label  string  `json:"label"`
	Active int     `json:"active"`
	Speed  float64 `json:"speed"` // per connection
	Bytes  int64   `json:"bytes"`
}

// virtual interfaces that don't lead anywhere new (or that a user wouldn't
// mean): containers, VMs, bridges, Apple's peer-to-peer links, and tunnels.
// VPNs are excluded on purpose: pinning connections to a physical network
// would route them around the VPN.
var notANetwork = []string{"docker", "veth", "br-", "virbr", "vmnet", "vboxnet", "utun", "tun", "tap", "wg", "tailscale",
	"zt", "awdl", "llw", "anpi", "ap1", "gif", "stf", "bridge", "vethernet", "virtualbox", "vmware", "hyper-v", "loopback",
	"teredo", "isatap", "bluetooth", "npcap", "ipsec"}

func usableInterface(ifc net.Interface) bool {
	if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
		return false
	}
	n := strings.ToLower(ifc.Name)
	for _, p := range notANetwork {
		if strings.HasPrefix(n, p) {
			return false
		}
	}
	return true
}

func interfaceAddrs(ifc net.Interface) (v4, v6 netip.Addr) {
	addrs, _ := ifc.Addrs()
	for _, a := range addrs {
		pfx, err := netip.ParsePrefix(a.String())
		if err != nil {
			continue
		}
		ip := pfx.Addr().Unmap()
		if !ip.IsGlobalUnicast() && !ip.IsPrivate() {
			continue // link-local and the like can't reach the internet
		}
		if ip.Is4() && !v4.IsValid() {
			v4 = ip
		} else if ip.Is6() && !ip.IsPrivate() && !v6.IsValid() {
			v6 = ip
		}
	}
	return
}

// defaultAddr is the source address the system picks for the internet.
// Connecting a UDP socket sends nothing; it only consults the routing table.
func defaultAddr() netip.Addr {
	c, err := net.Dial("udp4", "8.8.8.8:53")
	if err != nil {
		return netip.Addr{}
	}
	defer c.Close()
	ap, err := netip.ParseAddrPort(c.LocalAddr().String())
	if err != nil {
		return netip.Addr{}
	}
	return ap.Addr().Unmap()
}

// listInterfaces is swappable so tests can bring their own networks.
var listInterfaces = func() []*netPath {
	ifcs, _ := net.Interfaces()
	labels := interfaceLabels()
	var out []*netPath
	for _, ifc := range ifcs {
		if !usableInterface(ifc) {
			continue
		}
		v4, v6 := interfaceAddrs(ifc)
		if !v4.IsValid() && !v6.IsValid() {
			continue
		}
		label := labels[ifc.Name]
		if label == "" {
			label = guessLabel(ifc.Name)
		}
		out = append(out, &netPath{name: ifc.Name, label: label, index: ifc.Index, v4: v4, v6: v6})
	}
	return out
}

func guessLabel(name string) string {
	n := strings.ToLower(name)
	switch {
	case strings.HasPrefix(n, "wl"), strings.Contains(n, "wi-fi"), strings.Contains(n, "wifi"), strings.Contains(n, "wireless"):
		return "Wi-Fi"
	case strings.HasPrefix(n, "ww"), strings.Contains(n, "cellular"), strings.Contains(n, "mobile"):
		return "Mobile data"
	case strings.HasPrefix(n, "usb"), strings.HasPrefix(n, "rndis"), strings.HasPrefix(n, "enx"), strings.Contains(n, "iphone"), strings.Contains(n, "android"):
		return "Phone or USB network"
	case strings.HasPrefix(n, "eth"), strings.HasPrefix(n, "enp"), strings.HasPrefix(n, "eno"), strings.HasPrefix(n, "ens"), strings.Contains(n, "ethernet"):
		return "Ethernet"
	}
	return name
}

// Networks lists the computer's networks, marking the ones Glutton may use.
func Networks(enabled []string) []NetInfo {
	on := map[string]bool{}
	for _, n := range enabled {
		on[n] = true
	}
	def := defaultAddr()
	var out []NetInfo
	for _, p := range listInterfaces() {
		addr := p.v4
		if !addr.IsValid() {
			addr = p.v6
		}
		out = append(out, NetInfo{Name: p.name, Label: p.label, Addr: addr.String(), Default: def.IsValid() && (p.v4 == def || p.v6 == def), Enabled: on[p.name]})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Default && !out[j].Default })
	return out
}

// TestNetwork opens a connection over one network to see whether it reaches
// the internet, and how quickly.
func TestNetwork(ctx context.Context, name string) (time.Duration, error) {
	for _, p := range listInterfaces() {
		if p.name != name {
			continue
		}
		target := netip.MustParseAddr("1.1.1.1")
		if !p.v4.IsValid() {
			target = netip.MustParseAddr("2606:4700:4700::1111")
		}
		la, _ := p.local(target)
		d := &net.Dialer{Timeout: 4 * time.Second, LocalAddr: &net.TCPAddr{IP: la.AsSlice()}, Control: bindControl(p.name, p.index, target.Is6())}
		t0 := time.Now()
		c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(target.String(), "443"))
		if err != nil {
			return 0, err
		}
		c.Close()
		return time.Since(t0), nil
	}
	return 0, net.UnknownNetworkError(name)
}

// setPaths switches multi-network on for these interfaces (fewer than two: off).
func (sp *ipSpreader) setPaths(names []string) {
	if len(names) < 2 {
		sp.paths.Store(nil)
		return
	}
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	if cur := sp.paths.Load(); cur != nil && len(*cur) == len(want) { // unchanged: keep the statistics
		same := true
		for _, p := range *cur {
			same = same && want[p.name]
		}
		if same {
			return
		}
	}
	var ps []*netPath
	for _, p := range listInterfaces() {
		if want[p.name] {
			ps = append(ps, p)
		}
	}
	if len(ps) < 2 {
		sp.paths.Store(nil)
		return
	}
	sp.paths.Store(&ps)
}

// pickPath chooses the network for a new connection to remote: the best
// expected per-connection speed given how many connections it already
// carries. Networks that just failed sit out for a while.
func (sp *ipSpreader) pickPath(remote netip.Addr, skip map[*netPath]bool) *netPath {
	pp := sp.paths.Load()
	if pp == nil {
		return nil
	}
	maxRate := 1.0
	for _, p := range *pp {
		p.mu.Lock()
		maxRate = max(maxRate, p.st.rate)
		p.mu.Unlock()
	}
	var best *netPath
	bestScore := -1.0
	for _, p := range *pp {
		if skip[p] {
			continue
		}
		if _, ok := p.local(remote); !ok {
			continue
		}
		p.mu.Lock()
		resting := time.Since(p.failedAt) < 20*time.Second
		rate := p.st.rate
		p.mu.Unlock()
		if resting {
			continue
		}
		if rate <= 0 {
			rate = maxRate * 1.15 // untried networks get a fair chance
		}
		if score := rate / float64(p.st.active.Load()+1); score > bestScore {
			best, bestScore = p, score
		}
	}
	return best
}

// dialPath dials ip:port over the chosen network.
func dialPath(ctx context.Context, d *net.Dialer, p *netPath, ip netip.Addr, port string) (net.Conn, error) {
	la, _ := p.local(ip)
	dd := *d
	dd.LocalAddr = &net.TCPAddr{IP: la.AsSlice()}
	dd.Control = bindControl(p.name, p.index, ip.Is6() && !ip.Is4In6())
	return dd.DialContext(ctx, "tcp", net.JoinHostPort(ip.String(), port))
}

func (sp *ipSpreader) tickPaths() {
	pp := sp.paths.Load()
	if pp == nil {
		return
	}
	for _, p := range *pp {
		b := p.st.bytes.Load()
		d := float64(b - p.st.prev)
		p.st.prev = b
		if a := p.st.active.Load(); a > 0 {
			p.mu.Lock()
			p.st.rate = ewma(p.st.rate, d/float64(a), 0.3)
			p.mu.Unlock()
		}
	}
}

// Paths reports each network's share, or nil when only one is in use.
func (sp *ipSpreader) Paths() []PathView {
	pp := sp.paths.Load()
	if pp == nil {
		return nil
	}
	var out []PathView
	for _, p := range *pp {
		p.mu.Lock()
		rate := p.st.rate
		p.mu.Unlock()
		out = append(out, PathView{Name: p.name, Label: p.label, Active: int(p.st.active.Load()), Speed: rate, Bytes: p.st.bytes.Load()})
	}
	return out
}
