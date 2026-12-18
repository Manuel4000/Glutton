package engine

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Manuel4000/Glutton/internal/torrent"
)

// Settings are user-tunable and persisted.
type Settings struct {
	DownloadDir string `json:"downloadDir"`
	MaxActive   int    `json:"maxActive"`   // downloads running at once
	MaxConns    int    `json:"maxConns"`    // connection ceiling per download
	InitConns   int    `json:"initConns"`   // starting connections (0 = auto/learned)
	GlobalLimit int64  `json:"globalLimit"` // bytes/s, 0 = unlimited
	UserAgent   string `json:"userAgent"`
	Learn       bool   `json:"learn"` // remember the best connection count per host

	Greed       string  `json:"greed"`       // polite | fast | greedy
	UploadLimit int64   `json:"uploadLimit"` // BitTorrent upload cap, bytes/s
	SeedRatio   float64 `json:"seedRatio"`   // keep seeding until this ratio (0 = stop when done)
	Encryption  string  `json:"encryption"`  // prefer | require | off
	UPnP        bool    `json:"upnp"`
	Hunt        bool    `json:"hunt"`        // look for mirrors, checksums and faster server addresses
	AutoExtract bool    `json:"autoExtract"` // unpack archives when done
	Dedup       bool    `json:"dedup"`       // reuse identical files already downloaded

	VideoQuality string `json:"videoQuality"` // YouTube: auto | best | 1080 | 720 | 480 | 360 | audio | mp3

	Networks []string `json:"networks,omitempty"` // use these networks together (two or more); empty: the system's choice
	Proxy    string   `json:"proxy,omitempty"`    // "" the system's, "direct", or http://, https://, socks5://host:port

	HFToken string `json:"hfToken,omitempty"` // Hugging Face access token, for gated and private repositories
}

func DefaultSettings() Settings {
	home, _ := os.UserHomeDir()
	return Settings{
		DownloadDir: filepath.Join(home, "Downloads"),
		MaxActive:   4,
		MaxConns:    0, // 0 = from the greed profile
		InitConns:   0,
		UserAgent:   "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36 Glutton/1.0",
		Learn:       true,
		Greed:       "greedy",
		Encryption:  "prefer",
		UPnP:        true,
		Hunt:        true,
		Dedup:       true,

		VideoQuality: "auto",
	}
}

type HostProfile struct {
	Conns int       `json:"conns"`
	At    time.Time `json:"at"`
}

// Manager owns all downloads, the shared HTTP client and global limits.
type Manager struct {
	dataDir   string
	client    *http.Client
	limiter   *Limiter
	upLimiter *Limiter
	spread    *ipSpreader
	btMu      sync.Mutex
	bt        *torrent.Client
	btErr     error

	setMu    sync.RWMutex
	settings Settings

	profMu   sync.Mutex
	profiles map[string]HostProfile

	mu        sync.Mutex
	downloads map[string]*Download
	order     []string

	hashMu   sync.Mutex
	hashes   map[string]string
	dirty    atomic.Bool
	flushing sync.WaitGroup // paused downloads still flushing (durable.go)
	history  []float64
	histMu   sync.Mutex
	onDone   func(*Download)
	closed   chan struct{}
	ephemera bool // no data dir: persist nothing
	keepList bool // persist the download list (app mode)

	share         shareState // shortest-remaining-first across downloads (background goroutine only)
	tools         toolState  // yt-dlp, Deno, ffmpeg
	componentsDir string
	logDir        string
}

// NewClient builds a transport tuned for many parallel ranged transfers.
// HTTP/2 is deliberately disabled: it multiplexes every request over ONE TCP
// connection, which defeats the point of parallel connections.
func NewClient(sp *ipSpreader) *http.Client {
	dialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	if sp == nil {
		sp = &ipSpreader{}
	}
	tr := &http.Transport{
		Proxy: sp.proxyFor,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := sp.dial(ctx, dialer, network, addr)
			if err == nil {
				raw := c
				if cc, ok := c.(*countingConn); ok {
					raw = cc.Conn // spread connections are wrapped for per-address stats
				}
				if tc, ok := raw.(*net.TCPConn); ok {
					_ = tc.SetReadBuffer(4 << 20) // bigger receive window for high-BDP links
					_ = tc.SetNoDelay(true)
				}
			}
			return c, err
		},
		ForceAttemptHTTP2: false,
		// One session cache for every connection: after the first full TLS
		// handshake to a server, the next 127 resume it and skip the
		// certificate exchange and its verification.
		TLSClientConfig:       &tls.Config{ClientSessionCache: tls.NewLRUClientSessionCache(4096)},
		TLSNextProto:          map[string]func(string, *tls.Conn) http.RoundTripper{},
		MaxIdleConns:          512,
		MaxIdleConnsPerHost:   128,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		ExpectContinueTimeout: time.Second,
		DisableCompression:    true,
		ReadBufferSize:        256 << 10,
		WriteBufferSize:       32 << 10,
	}
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 15 {
				return errors.New("too many redirects")
			}
			// Keep the user's headers (cookies, referer) across same-site redirects.
			if len(via) > 0 && sameSite(req.URL, via[0].URL) {
				for k, v := range via[0].Header {
					if _, ok := req.Header[k]; !ok {
						req.Header[k] = v
					}
				}
			}
			return nil
		},
	}
}

func sameSite(a, b *url.URL) bool {
	ha, hb := a.Hostname(), b.Hostname()
	return ha == hb || strings.HasSuffix(ha, "."+hb) || strings.HasSuffix(hb, "."+ha)
}

// NewManager loads settings/state from dataDir ("" = in-memory only).
func NewManager(dataDir string, keepList bool) *Manager {
	sp := &ipSpreader{}
	m := &Manager{
		dataDir:   dataDir,
		spread:    sp,
		client:    NewClient(sp),
		settings:  DefaultSettings(),
		profiles:  map[string]HostProfile{},
		downloads: map[string]*Download{},
		closed:    make(chan struct{}),
		ephemera:  dataDir == "",
		keepList:  keepList,
	}
	if !m.ephemera {
		os.MkdirAll(dataDir, 0o755)
		readJSON(filepath.Join(dataDir, "settings.json"), &m.settings)
		readJSON(filepath.Join(dataDir, "hosts.json"), &m.profiles)
		if keepList {
			m.load()
		}
	}
	if m.settings.MaxActive <= 0 {
		m.settings.MaxActive = 3
	}
	if m.settings.Greed == "" {
		m.settings.Greed = "greedy"
	}
	m.limiter = NewLimiter(m.settings.GlobalLimit)
	m.upLimiter = NewLimiter(m.settings.UploadLimit)
	m.spread.on.Store(m.greed().SpreadIPs)
	m.spread.setPaths(m.settings.Networks)
	m.spread.setProxy(m.settings.Proxy)
	go m.background()
	return m
}

func (m *Manager) Settings() Settings {
	m.setMu.RLock()
	defer m.setMu.RUnlock()
	return m.settings
}

func (m *Manager) UpdateSettings(s Settings) {
	if s.MaxActive <= 0 {
		s.MaxActive = 1
	}
	s.MaxConns = max(0, min(s.MaxConns, 256))
	s.InitConns = max(0, s.InitConns)
	if s.MaxConns > 0 {
		s.InitConns = min(s.InitConns, s.MaxConns)
	}
	if _, ok := greedProfiles[s.Greed]; !ok {
		s.Greed = "greedy"
	}
	m.setMu.Lock()
	m.settings = s
	m.setMu.Unlock()
	m.limiter.SetRate(s.GlobalLimit)
	m.upLimiter.SetRate(s.UploadLimit)
	m.spread.on.Store(GreedProfile(s.Greed).SpreadIPs)
	m.spread.setPaths(s.Networks)
	m.spread.setProxy(s.Proxy)
	if !m.ephemera {
		writeJSONKeep(filepath.Join(m.dataDir, "settings.json"), s)
	}
	m.schedule()
}

func (m *Manager) SetOnDone(f func(*Download)) { m.onDone = f }

func (m *Manager) greed() Greed { return GreedProfile(m.Settings().Greed) }

// btClient starts the shared BitTorrent client on first use.
func (m *Manager) btClient() (*torrent.Client, error) {
	m.btMu.Lock()
	defer m.btMu.Unlock()
	if m.bt != nil || m.btErr != nil {
		return m.bt, m.btErr
	}
	s := m.Settings()
	dir := ""
	if !m.ephemera {
		dir = m.dataDir
	}
	m.bt, m.btErr = torrent.NewClient(torrent.ClientConfig{DataDir: dir, HTTP: m.client, UPnP: s.UPnP, Encryption: s.Encryption})
	return m.bt, m.btErr
}

// BTStatus reports the shared BitTorrent client's state (nil if not started).
func (m *Manager) BTStatus() map[string]any {
	m.btMu.Lock()
	c := m.bt
	m.btMu.Unlock()
	if c == nil {
		return nil
	}
	port, ip, upnp, nodes := c.Status()
	return map[string]any{"port": port, "extIP": ip, "upnp": upnp, "dhtNodes": nodes, "lsd": c.LSDStatus()}
}

func (m *Manager) profile(host string) (HostProfile, bool) {
	if !m.Settings().Learn {
		return HostProfile{}, false
	}
	m.profMu.Lock()
	defer m.profMu.Unlock()
	p, ok := m.profiles[host]
	if ok && time.Since(p.At) > 30*24*time.Hour {
		return p, false
	}
	return p, ok && p.Conns > 0
}

func (m *Manager) learn(host string, conns int) {
	if host == "" || !m.Settings().Learn {
		return
	}
	m.profMu.Lock()
	prev, ok := m.profiles[host]
	if ok && time.Since(prev.At) < 30*24*time.Hour {
		conns = int(math.Round(float64(prev.Conns)*0.4 + float64(conns)*0.6))
	}
	m.profiles[host] = HostProfile{Conns: max(1, conns), At: time.Now()}
	m.saveProfilesLocked()
	m.profMu.Unlock()
}

// saveProfilesLocked writes what's been learned to disk (a copy, so the
// caller can let go of the lock while it's written).
func (m *Manager) saveProfilesLocked() {
	if m.ephemera {
		return
	}
	cp := make(map[string]HostProfile, len(m.profiles))
	for k, v := range m.profiles {
		cp[k] = v
	}
	writeJSON(filepath.Join(m.dataDir, "hosts.json"), cp)
}

func (m *Manager) ForgetHosts() {
	m.profMu.Lock()
	defer m.profMu.Unlock()
	m.profiles = map[string]HostProfile{}
	m.saveProfilesLocked()
}

// LearnedSite is one server's remembered connection count, for Settings.
type LearnedSite struct {
	Host  string    `json:"host"`
	Conns int       `json:"conns"`
	At    time.Time `json:"at"`
}

// LearnedSites lists what's been learned and is still used (newest first);
// notes older than 30 days are ignored, so they aren't listed.
func (m *Manager) LearnedSites() []LearnedSite {
	m.profMu.Lock()
	defer m.profMu.Unlock()
	out := []LearnedSite{}
	for h, p := range m.profiles {
		if p.Conns > 0 && time.Since(p.At) <= 30*24*time.Hour {
			out = append(out, LearnedSite{h, p.Conns, p.At})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	return out
}

// ForgetHost drops what was learned about one server.
func (m *Manager) ForgetHost(host string) {
	m.profMu.Lock()
	defer m.profMu.Unlock()
	if _, ok := m.profiles[host]; ok {
		delete(m.profiles, host)
		m.saveProfilesLocked()
	}
}

func (m *Manager) markDirty() { m.dirty.Store(true) }

func (m *Manager) notifyDone(d *Download) {
	if m.onDone != nil {
		m.onDone(d)
	}
}

// pathTakenBy reports paths claimed by other downloads (so two downloads
// of "setup.exe" don't collide).
func (m *Manager) pathTakenBy(self *Download) func(string) bool {
	return func(p string) bool {
		m.mu.Lock()
		list := make([]*Download, 0, len(m.downloads))
		for _, d := range m.downloads {
			if d != self {
				list = append(list, d)
			}
		}
		m.mu.Unlock()
		for _, d := range list {
			d.mu.Lock()
			fp := ""
			if d.filename != "" {
				fp = d.finalPath()
			}
			d.mu.Unlock()
			if fp != "" && strings.EqualFold(fp, p) {
				return true
			}
		}
		return false
	}
}

// ---------- public API ----------

// Add queues a new download. A pasted curl command in URLs[0] is expanded.
func (m *Manager) Add(o Options) (*Download, error) {
	var urls []string
	for _, u := range o.URLs {
		if u = strings.TrimSpace(u); u != "" {
			urls = append(urls, hfDownloadURL(u)) // a Hugging Face file's page: the file
		}
	}
	if len(urls) == 0 && o.Torrent == "" && o.Metalink == "" {
		return nil, errors.New("no URL given")
	}
	// Metalink: one download per file, with all its mirrors, hashes and piece hashes.
	if o.Metalink != "" || (len(urls) > 0 && IsMetalinkURL(urls[0])) {
		files, err := m.loadMetalink(o.Metalink, urls)
		if err != nil {
			return nil, err
		}
		o.Metalink = ""
		var first *Download
		for _, f := range files {
			fo := o
			fo.URLs, fo.Filename, fo.Pieces, fo.Checksum = f.URLs, f.Name, f.Pieces, f.Checksum
			fo.SumSource = "the Metalink file"
			if o.Checksum != "" && len(files) == 1 {
				fo.Checksum = o.Checksum
			}
			if len(fo.URLs) == 0 && f.Torrent != "" {
				fo.URLs = []string{f.Torrent}
			}
			d, err := m.Add(fo)
			if err != nil {
				if first == nil && len(files) == 1 {
					return nil, err
				}
				continue
			}
			d.event("mirror", "From Metalink: %d source%s, %s%s", len(f.URLs), plural(len(f.URLs)),
				map[bool]string{true: "whole-file checksum", false: "no checksum"}[f.Checksum != ""],
				map[bool]string{true: fmt.Sprintf(", %d piece hashes for self-repair", lenPieces(f.Pieces)), false: ""}[f.Pieces != nil])
			if first == nil {
				first = d
			}
		}
		if first == nil {
			return nil, errors.New("nothing in the metalink could be added")
		}
		return first, nil
	}
	var warn string
	if len(urls) > 0 && LooksLikeCurl(urls[0]) {
		cr, err := ParseCurl(urls[0])
		if err != nil {
			return nil, err
		}
		urls[0] = cr.URL
		if o.Headers == nil {
			o.Headers = map[string]string{}
		}
		for k, v := range cr.Headers {
			if _, set := o.Headers[k]; !set {
				o.Headers[k] = v
			}
		}
		warn = cr.Warning
	}
	kind := "http"
	var meta *torrent.Meta
	switch {
	case o.Torrent != "":
		raw, err := base64.StdEncoding.DecodeString(o.Torrent)
		if err != nil {
			return nil, errors.New("the .torrent file could not be read")
		}
		if meta, err = torrent.ParseTorrentFile(raw); err != nil {
			return nil, err
		}
		kind = "torrent"
		urls = []string{meta.Magnet()}
	case len(urls) > 0 && strings.HasPrefix(strings.ToLower(urls[0]), "magnet:"):
		var err error
		if meta, err = torrent.ParseMagnet(urls[0]); err != nil {
			return nil, err
		}
		kind = "torrent"
		urls = urls[:1]
	case len(urls) > 0 && isTorrentURL(urls[0]):
		kind = "torrent"
		urls = urls[:1]
	case len(o.ZipEntries) > 0:
		kind = "zip"
		urls = urls[:1]
	case len(urls) > 0 && (IsVideoPage(urls[0]) || o.Quality != "" && strings.HasPrefix(urls[0], "http")):
		if IsPlaylistPage(urls[0]) {
			return nil, errors.New("that's a YouTube playlist — choose Pick videos to choose which ones to download")
		}
		kind = "video"
		urls = urls[:1]
		o.Video = &VideoSpec{Page: urls[0]}
		if o.Quality == "" || o.Quality == "default" { // "default": a video page we were told about, at the usual quality
			o.Quality = m.Settings().VideoQuality
		}
		if o.Quality == "" {
			o.Quality = "auto"
		}
	}
	if kind == "http" {
		for _, u := range urls {
			pu, err := url.Parse(u)
			if err != nil || (pu.Scheme != "http" && pu.Scheme != "https") || pu.Host == "" {
				return nil, fmt.Errorf("not a valid http(s) or magnet link: %q", u)
			}
		}
	}
	o.URLs = urls
	s := m.Settings()
	if o.Dir == "" {
		o.Dir = s.DownloadDir
	}
	if strings.HasPrefix(o.Dir, "~") {
		home, _ := os.UserHomeDir()
		o.Dir = filepath.Join(home, o.Dir[1:])
	}
	d := &Download{
		ID:      newID(),
		mgr:     m,
		opts:    o,
		status:  StatusQueued,
		dir:     o.Dir,
		size:    -1,
		workers: map[int]*worker{},
		addedAt: time.Now(),
		warn:    warn,
		kind:    kind,
	}
	if meta != nil {
		d.bt.meta = meta
		d.filename = meta.Name()
		if meta.Info != nil {
			d.size = meta.Info.Total
		}
		if dup := m.findTorrent(meta.InfoHash, d); dup != nil {
			return nil, fmt.Errorf("this torrent is already in your list (%s)", meta.Name())
		}
	}
	m.mu.Lock()
	m.downloads[d.ID] = d
	m.order = append(m.order, d.ID)
	m.mu.Unlock()
	m.markDirty()
	m.schedule()
	return d, nil
}

// SetTorrentFiles chooses which files of a torrent to download (nil = all).
func (m *Manager) SetTorrentFiles(id string, files []int) error {
	d := m.Get(id)
	if d == nil {
		return errors.New("not found")
	}
	d.mu.Lock()
	if d.kind != "torrent" {
		d.mu.Unlock()
		return errors.New("not a torrent")
	}
	d.opts.Files = files
	sess, st := d.bt.sess, d.status
	d.mu.Unlock()
	if sess != nil {
		sess.SetFiles(files)
	} else if st == StatusDone {
		d.mu.Lock()
		d.status = StatusQueued // fetch the newly selected files
		d.mu.Unlock()
		m.schedule()
	}
	m.markDirty()
	return nil
}

func lenPieces(p *PieceHashes) int {
	if p == nil {
		return 0
	}
	return len(p.Hashes)
}

func (m *Manager) loadMetalink(b64 string, urls []string) ([]MetalinkFile, error) {
	var raw []byte
	base, _ := url.Parse("http://localhost/")
	if b64 != "" {
		var err error
		if raw, err = base64.StdEncoding.DecodeString(b64); err != nil {
			return nil, errors.New("the metalink file could not be read")
		}
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, urls[0], nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/metalink4+xml, application/metalink+xml;q=0.9")
		resp, err := m.client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("could not fetch the metalink: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return nil, fmt.Errorf("could not fetch the metalink: %s", resp.Status)
		}
		raw, _ = io.ReadAll(io.LimitReader(resp.Body, 20<<20))
		base = resp.Request.URL
	}
	return ParseMetalink(raw, base)
}

func isTorrentURL(u string) bool {
	pu, err := url.Parse(u)
	return err == nil && (pu.Scheme == "http" || pu.Scheme == "https") && strings.HasSuffix(strings.ToLower(pu.Path), ".torrent")
}

func (m *Manager) findTorrent(ih [20]byte, self *Download) *Download {
	for _, d := range m.list() {
		if d == self {
			continue
		}
		d.mu.Lock()
		same := d.bt.meta != nil && d.bt.meta.InfoHash == ih
		d.mu.Unlock()
		if same {
			return d
		}
	}
	return nil
}

func (m *Manager) Get(id string) *Download {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.downloads[id]
}

func (m *Manager) Pause(id string) error {
	d := m.Get(id)
	if d == nil {
		return errors.New("not found")
	}
	d.mu.Lock()
	st := d.status
	d.mu.Unlock()
	if st == StatusDone || st == StatusError {
		return nil
	}
	d.stop(StatusPaused)
	m.markDirty()
	m.schedule()
	return nil
}

func (m *Manager) Resume(id string) error {
	d := m.Get(id)
	if d == nil {
		return errors.New("not found")
	}
	d.mu.Lock()
	switch d.status {
	case StatusPaused, StatusError:
		d.status = StatusQueued
		d.errMsg = ""
	}
	d.mu.Unlock()
	m.markDirty()
	m.schedule()
	return nil
}

// Restart throws away progress and starts again (e.g. file changed on server).
func (m *Manager) Restart(id string) error {
	d := m.Get(id)
	if d == nil {
		return errors.New("not found")
	}
	d.stop(StatusPaused)
	d.mu.Lock()
	switch d.kind {
	case "torrent":
		d.bt.have = nil
	case "video":
		d.removeStreamFilesLocked()
		d.vid.kids = nil
		if d.opts.Video != nil {
			d.opts.Video = &VideoSpec{Page: d.opts.Video.Page}
		}
		d.filename, d.size = "", -1
	default:
		os.Remove(d.partPath())
	}
	d.segs, d.probed, d.mirrors, d.resolved = nil, false, nil, ""
	d.done.Store(0)
	d.forgetProgressLocked()
	d.status, d.errMsg, d.verify = StatusQueued, "", ""
	d.mu.Unlock()
	m.markDirty()
	m.schedule()
	return nil
}

func (m *Manager) Remove(id string, deleteFiles bool) error {
	d := m.Get(id)
	if d == nil {
		return errors.New("not found")
	}
	d.stop(StatusPaused)
	m.mu.Lock()
	delete(m.downloads, id)
	for i, x := range m.order {
		if x == id {
			m.order = append(m.order[:i], m.order[i+1:]...)
			break
		}
	}
	m.mu.Unlock()
	d.mu.Lock()
	if d.filename != "" {
		if d.kind == "torrent" {
			if deleteFiles && d.dir != "" && sanitizeFilename(d.filename) == d.filename {
				os.RemoveAll(d.finalPath())
			}
		} else if d.kind == "video" {
			d.removeStreamFilesLocked()
			os.Remove(d.finalPath() + ".joining")
			if deleteFiles && d.status == StatusDone {
				os.Remove(d.finalPath())
			}
		} else {
			os.Remove(d.partPath())
			if deleteFiles && d.status == StatusDone {
				os.Remove(d.finalPath())
			}
		}
	}
	d.mu.Unlock()
	m.markDirty()
	m.schedule()
	return nil
}

func (m *Manager) ClearFinished() {
	m.mu.Lock()
	var keep []string
	for _, id := range m.order {
		d := m.downloads[id]
		d.mu.Lock()
		done := d.status == StatusDone
		d.mu.Unlock()
		if done {
			delete(m.downloads, id)
		} else {
			keep = append(keep, id)
		}
	}
	m.order = keep
	m.mu.Unlock()
	m.markDirty()
}

// Move reorders a queued download (dir = -1 up, +1 down).
func (m *Manager) Move(id string, dir int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, x := range m.order {
		if x == id {
			j := i + dir
			if j >= 0 && j < len(m.order) {
				m.order[i], m.order[j] = m.order[j], m.order[i]
			}
			break
		}
	}
	m.markDirty()
}

func (m *Manager) PauseAll() {
	// Queued ones first, so stopping a running one doesn't start them; then
	// stop the running ones side by side (each flushes its file).
	var running []*Download
	for _, d := range m.list() {
		d.mu.Lock()
		switch d.status {
		case StatusQueued:
			d.status = StatusPaused
		case StatusRunning, StatusProbing:
			running = append(running, d)
		}
		d.mu.Unlock()
	}
	var wg sync.WaitGroup
	for _, d := range running {
		wg.Add(1)
		go func() { defer wg.Done(); d.stop(StatusPaused) }()
	}
	wg.Wait()
	m.markDirty()
	m.schedule()
}

func (m *Manager) ResumeAll() {
	for _, d := range m.list() {
		d.mu.Lock()
		if d.status == StatusPaused {
			d.status = StatusQueued
		}
		d.mu.Unlock()
	}
	m.markDirty()
	m.schedule()
}

func (m *Manager) list() []*Download {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*Download, 0, len(m.order))
	for _, id := range m.order {
		out = append(out, m.downloads[id])
	}
	return out
}

func (m *Manager) onRunEnded() {
	m.markDirty()
	go m.schedule()
}

// schedule starts queued downloads up to MaxActive.
func (m *Manager) schedule() {
	maxA := m.Settings().MaxActive
	active := 0
	var queued []*Download
	for _, d := range m.list() {
		d.mu.Lock()
		switch d.status {
		case StatusRunning, StatusProbing, StatusVerifying:
			active++
		case StatusQueued:
			if d.cancel == nil {
				queued = append(queued, d)
			} else {
				active++
			}
		}
		d.mu.Unlock()
	}
	for _, d := range queued {
		if active >= maxA {
			break
		}
		d.start()
		active++
	}
}

// Shutdown stops everything; running downloads resume on next start.
func (m *Manager) Shutdown() {
	var wg sync.WaitGroup
	for _, d := range m.list() {
		d.mu.Lock()
		running := d.cancel != nil
		d.mu.Unlock()
		if running {
			wg.Add(1)
			go func(d *Download) { defer wg.Done(); d.stop(StatusQueued) }(d)
		}
	}
	wg.Wait()
	m.Settle(15 * time.Second) // paused downloads' flushes: then their saved progress is exact
	close(m.closed)
	m.save()
	m.btMu.Lock()
	if m.bt != nil {
		m.bt.Close()
	}
	m.btMu.Unlock()
}

func (m *Manager) background() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-m.closed:
			return
		case now := <-t.C:
			m.spread.tick()
			m.shareTick(now)
			total := 0.0
			for _, d := range m.list() {
				d.mu.Lock()
				if d.status == StatusRunning {
					total += d.speed
				}
				d.mu.Unlock()
			}
			m.histMu.Lock()
			m.history = append(m.history, total)
			if len(m.history) > 120 {
				m.history = m.history[len(m.history)-120:]
			}
			m.histMu.Unlock()
			if m.dirty.Swap(false) {
				m.save()
			}
		}
	}
}

// ---------- persistence ----------

type record struct {
	ID         string     `json:"id"`
	Opts       Options    `json:"opts"`
	Status     Status     `json:"status"`
	Err        string     `json:"err,omitempty"`
	Size       int64      `json:"size"`
	RangeOK    bool       `json:"rangeOK"`
	Probed     bool       `json:"probed"`
	Filename   string     `json:"filename"`
	Dir        string     `json:"dir"`
	ETag       string     `json:"etag,omitempty"`
	LastMod    string     `json:"lastMod,omitempty"`
	Segs       [][2]int64 `json:"segs,omitempty"`
	Done       int64      `json:"done"`
	Added      time.Time  `json:"added"`
	Finished   time.Time  `json:"finished,omitempty"`
	ActiveSecs float64    `json:"activeSecs"`
	Verify     string     `json:"verify,omitempty"`
	PeakConns  int        `json:"peakConns"`
	Kind       string     `json:"kind,omitempty"`
	FoundSum   string     `json:"foundSum,omitempty"`
	SumSrc     string     `json:"sumSrc,omitempty"`
	BtInfo     []byte     `json:"btInfo,omitempty"`
	BtHave     []byte     `json:"btHave,omitempty"`
}

func (d *Download) record() record {
	d.mu.Lock()
	defer d.mu.Unlock()
	r := record{ID: d.ID, Opts: d.opts, Status: d.status, Err: d.errMsg, Size: d.size,
		RangeOK: d.rangeOK, Probed: d.probed, Filename: d.filename, Dir: d.dir,
		ETag: d.etag, LastMod: d.lastMod, Done: d.done.Load(), Added: d.addedAt,
		Finished: d.finishedAt, ActiveSecs: d.activeSecs, Verify: d.verify, PeakConns: d.peakConns, Kind: d.kind,
		FoundSum: d.foundSum, SumSrc: d.sumSrc}
	if d.kind == "torrent" {
		r.BtHave = d.bt.have
		if d.bt.meta != nil && d.bt.meta.Info != nil && d.opts.Torrent == "" {
			r.BtInfo = d.bt.meta.Info.Raw
		}
	}
	if d.kind == "video" && d.opts.Video != nil {
		v := *d.opts.Video
		if len(d.vid.kids) > 0 {
			v.Streams = d.streamStatesLocked()
		}
		r.Opts.Video = &v
	}
	if r.Status == StatusRunning || r.Status == StatusProbing || r.Status == StatusVerifying || r.Status == StatusSeeding {
		r.Status = StatusQueued
	}
	r.Segs, r.Done = d.savedLocked()
	return r
}

func (m *Manager) fromRecord(r record) *Download {
	d := &Download{ID: r.ID, mgr: m, opts: r.Opts, status: r.Status, errMsg: r.Err,
		size: r.Size, rangeOK: r.RangeOK, probed: r.Probed, filename: r.Filename, dir: r.Dir,
		etag: r.ETag, lastMod: r.LastMod, addedAt: r.Added, finishedAt: r.Finished,
		activeSecs: r.ActiveSecs, verify: r.Verify, peakConns: r.PeakConns, workers: map[int]*worker{}, kind: r.Kind,
		foundSum: r.FoundSum, sumSrc: r.SumSrc}
	if d.kind == "" {
		d.kind = "http"
	}
	d.done.Store(r.Done)
	if d.kind == "torrent" {
		d.bt.have = r.BtHave
		d.restoreTorrentMeta(r.BtInfo)
	}
	if d.kind == "video" {
		d.restoreKidsLocked()
	}
	for _, s := range r.Segs {
		d.segs = append(d.segs, &segment{start: s[0], pos: s[0], end: s[1]})
	}
	sort.Slice(d.segs, func(i, j int) bool { return d.segs[i].start < d.segs[j].start })
	if len(r.Segs) > 0 {
		d.dur, d.durSet = durable{segs: r.Segs, done: r.Done}, true
	}
	return d
}

// ExportState writes a resumable snapshot of one download to path (CLI resume).
func (m *Manager) ExportState(d *Download, path string) {
	writeJSON(path, d.record())
}

// ImportState re-adds a download saved with ExportState, queued to resume.
// Non-zero fields of override replace the saved options.
func (m *Manager) ImportState(path string, override Options) (*Download, bool) {
	var r record
	if !readJSON(path, &r) || r.ID == "" {
		return nil, false
	}
	if override.MaxConns > 0 {
		r.Opts.MaxConns = override.MaxConns
	}
	if override.InitConns > 0 {
		r.Opts.InitConns = override.InitConns
	}
	if override.RateLimit > 0 {
		r.Opts.RateLimit = override.RateLimit
	}
	if override.Checksum != "" {
		r.Opts.Checksum = override.Checksum
	}
	for k, v := range override.Headers {
		if r.Opts.Headers == nil {
			r.Opts.Headers = map[string]string{}
		}
		r.Opts.Headers[k] = v
	}
	if r.Status != StatusDone {
		r.Status, r.Err = StatusQueued, ""
	}
	d := m.fromRecord(r)
	m.mu.Lock()
	m.downloads[d.ID] = d
	m.order = append(m.order, d.ID)
	m.mu.Unlock()
	m.schedule()
	return d, true
}

func (m *Manager) save() {
	if m.ephemera || !m.keepList {
		return
	}
	var recs []record
	for _, d := range m.list() {
		recs = append(recs, d.record())
	}
	writeJSONKeep(filepath.Join(m.dataDir, "downloads.json"), recs)
}

func (m *Manager) load() {
	var recs []record
	if !readJSON(filepath.Join(m.dataDir, "downloads.json"), &recs) {
		return
	}
	for _, r := range recs {
		d := m.fromRecord(r)
		m.downloads[d.ID] = d
		m.order = append(m.order, d.ID)
	}
	go m.schedule()
}

// readJSON loads a saved file into v (on top of what v already holds, so
// defaults stay for anything the file doesn't mention). A file that can't be
// read (a disk fault, a slip while editing it by hand, or a newer Glutton's
// format) is kept aside as .damaged rather than overwritten by the next save,
// and the copy from the save before (.bak) is used if there is one. If the
// file is missing but a whole .tmp is there, Glutton stopped between writing
// the new version and putting it in place: that version is used.
func readJSON(path string, v any) bool {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		if t, err := os.ReadFile(path + ".tmp"); err == nil && decodes(t, v) {
			os.Rename(path+".tmp", path)
			return json.Unmarshal(t, v) == nil
		}
		return false
	}
	if err != nil {
		return false
	}
	if decodes(b, v) {
		return json.Unmarshal(b, v) == nil
	}
	os.Rename(path, path+".damaged")
	if bk, err := os.ReadFile(path + ".bak"); err == nil && decodes(bk, v) {
		fmt.Fprintf(os.Stderr, "glutton: couldn't read %s; kept it as %s.damaged and used the copy from the save before\n", path, filepath.Base(path))
		return json.Unmarshal(bk, v) == nil
	}
	fmt.Fprintf(os.Stderr, "glutton: couldn't read %s; kept it as %s.damaged and started without it\n", path, filepath.Base(path))
	return false
}

// decodes says whether b reads cleanly as v's type, without touching v.
func decodes(b []byte, v any) bool {
	t := reflect.TypeOf(v)
	if t == nil || t.Kind() != reflect.Pointer {
		return false
	}
	return json.Unmarshal(b, reflect.New(t.Elem()).Interface()) == nil
}

// writeJSON saves v so that a crash or power cut leaves the old version or
// the new one, never half of each or an empty file: the new version is
// written beside the old, flushed to disk, then swapped in.
func writeJSON(path string, v any) {
	saveJSON(path, v, false)
}

// writeJSONKeep is writeJSON that also keeps the version before as .bak, for
// the files that would hurt to lose (the download list, the settings).
func writeJSONKeep(path string, v any) {
	saveJSON(path, v, true)
}

func saveJSON(path string, v any, keep bool) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return
	}
	if err := writeFileSynced(path+".tmp", b, 0o600); err != nil {
		return
	}
	if keep {
		os.Rename(path, path+".bak")
	}
	os.Rename(path+".tmp", path)
}

// writeFileSynced writes a file and waits until the disk has it.
func writeFileSynced(path string, b []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(path)
	}
	return err
}

// ---------- views ----------

type SegView struct {
	P int64 `json:"p"` // next byte
	E int64 `json:"e"` // end (exclusive)
	W int   `json:"w"` // worker id, -1 = idle
}

type ConnView struct {
	RTT   float64 `json:"rtt,omitempty"` // ms, from the kernel (Linux)
	OOO   uint32  `json:"ooo,omitempty"` // packets that arrived out of order
	ID    int     `json:"id"`
	Host  string  `json:"host"`
	Speed float64 `json:"speed"`
	Pos   int64   `json:"pos"`
	End   int64   `json:"end"`
	Age   float64 `json:"age"`
	State string  `json:"state"`
}

type MirrorView struct {
	URL    string  `json:"url"`
	Host   string  `json:"host"`
	Active int     `json:"active"`
	Bytes  int64   `json:"bytes"`
	Speed  float64 `json:"speed"`
	State  string  `json:"state"`
}

type View struct {
	ID         string       `json:"id"`
	URL        string       `json:"url"`
	Filename   string       `json:"filename"`
	Dir        string       `json:"dir"`
	Path       string       `json:"path"`
	Status     Status       `json:"status"`
	Error      string       `json:"error,omitempty"`
	Warning    string       `json:"warning,omitempty"`
	Size       int64        `json:"size"`
	Done       int64        `json:"done"`
	Speed      float64      `json:"speed"`
	AvgSpeed   float64      `json:"avgSpeed"`
	ETA        float64      `json:"eta"`
	Conns      int          `json:"conns"`
	Target     int          `json:"target"`
	MaxConns   int          `json:"maxConns"`
	Phase      string       `json:"phase"`
	Learned    bool         `json:"learned"`
	RangeOK    bool         `json:"rangeOK"`
	Sequential bool         `json:"sequential"`
	Static     bool         `json:"static"`
	Playable   int64        `json:"playable"`
	Segs       []SegView    `json:"segs"`
	ConnList   []ConnView   `json:"connList"`
	Mirrors    []MirrorView `json:"mirrors"`
	History    []float64    `json:"history"`
	Checksum   string       `json:"checksum,omitempty"`
	Verify     string       `json:"verify,omitempty"`
	Added      time.Time    `json:"added"`
	Finished   time.Time    `json:"finished,omitempty"`
	Elapsed    float64      `json:"elapsed"`
	PeakConns  int          `json:"peakConns"`
	Steals     int          `json:"steals"`
	Evictions  int          `json:"evictions"`
	Races      int          `json:"races"`
	Limit      string       `json:"limit,omitempty"`      // the server's speed limit, as diagnosed
	TLSFull    int64        `json:"tlsFull,omitempty"`    // full TLS handshakes
	TLSResumed int64        `json:"tlsResumed,omitempty"` // handshakes that resumed a session
	RateLimit  int64        `json:"rateLimit"`
	Kind       string       `json:"kind"`
	UpSpeed    float64      `json:"upSpeed"`
	Uploaded   int64        `json:"uploaded"`
	Events     []Event      `json:"events,omitempty"`
	Map        string       `json:"map,omitempty"` // chunk map: done level per cell (0-10, 11 verifying, 12 failed)
	Act        string       `json:"act,omitempty"` // activity per cell
	Greed      string       `json:"greed"`
	Torrent    *TorrentView `json:"torrent,omitempty"`
	Edges      []EdgeView   `json:"edges,omitempty"`
	Networks   []PathView   `json:"networks,omitempty"`
	Media      bool         `json:"media"`
	Archive    bool         `json:"archive"`
	Extracted  string       `json:"extracted,omitempty"`
	SumSource  string       `json:"sumSource,omitempty"`
	Video      *VideoView   `json:"video,omitempty"`
	Streams    []StreamView `json:"streams,omitempty"`
}

func (d *Download) View(detail bool) View {
	d.mu.Lock()
	defer d.mu.Unlock()
	v := View{ID: d.ID, URL: d.opts.URLs[0], Filename: d.filename, Dir: d.dir, Status: d.status,
		Error: d.errMsg, Warning: d.warn, Size: d.size, Done: d.done.Load(), Conns: 0, Target: d.target,
		MaxConns: d.maxConns, Phase: d.phase, Learned: d.learned, RangeOK: d.rangeOK,
		Sequential: d.opts.Sequential, Static: d.opts.Static, Checksum: d.opts.Checksum, Verify: d.verify,
		Added: d.addedAt, Finished: d.finishedAt, Elapsed: d.activeSecs, PeakConns: d.peakConns,
		Steals: d.steals, Evictions: d.evictions, Races: d.races, TLSFull: d.tlsFull.Load(), TLSResumed: d.tlsResumed.Load(), Limit: d.diag.text(), RateLimit: d.opts.RateLimit, Kind: d.kind, Greed: d.g.Name}
	if v.Greed == "" {
		v.Greed = d.mgr.Settings().Greed
	}
	if detail {
		n := min(len(d.events), 80)
		v.Events = append([]Event(nil), d.events[len(d.events)-n:]...)
	}
	v.Media, v.Archive, v.Extracted = IsMedia(v.Filename), IsArchive(v.Filename) && d.kind == "http", d.extracted
	if v.Checksum == "" && d.foundSum != "" {
		v.Checksum, v.SumSource = d.foundSum, d.sumSrc
	}
	if d.kind == "torrent" && d.bt.meta != nil && d.bt.meta.Info != nil {
		for _, f := range d.bt.meta.Info.Files {
			if IsMedia(f.Path[len(f.Path)-1]) {
				v.Media = true
				break
			}
		}
	}
	if d.kind == "video" {
		d.videoViewLocked(&v, detail)
		return v
	}
	if d.kind == "torrent" {
		v.Torrent = d.torrentViewLocked(detail)
		v.UpSpeed, v.Uploaded = v.Torrent.Up, v.Torrent.Uploaded
		v.Conns = v.Torrent.Peers
		if d.status == StatusRunning || d.status == StatusSeeding {
			v.Speed = d.speed
			if d.speed > 1 && d.size > 0 {
				v.ETA = float64(d.size-v.Done) / d.speed
			}
		}
		if d.activeSecs > 0 {
			v.AvgSpeed = float64(v.Done) / d.activeSecs
		}
		if d.size > 0 {
			v.Playable = 0
		}
		if detail {
			v.History = append([]float64(nil), d.history...)
			v.Map, v.Act = v.Torrent.Map, v.Torrent.Act
		} else {
			v.Map = d.bt.mini
		}
		return v
	}
	if d.filename != "" {
		v.Path = d.finalPath()
	}
	if v.Filename == "" {
		v.Filename = filenameFrom(nil, d.opts.URLs[0])
	}
	if d.status == StatusRunning {
		v.Speed = d.speed
		if d.speed > 1 && d.size > 0 {
			v.ETA = float64(d.size-v.Done) / d.speed
		}
	}
	if d.activeSecs > 0 {
		v.AvgSpeed = float64(v.Done) / d.activeSecs
	}
	now := time.Now()
	playable := d.size
	if d.status == StatusDone {
		playable = d.size
	}
	for _, s := range d.segs {
		p, e := s.bounds()
		if p >= e {
			continue
		}
		if playable < 0 || p < playable {
			playable = p
		}
		wid := -1
		if s.w != nil {
			wid = s.w.id
		}
		v.Segs = append(v.Segs, SegView{P: p, E: e, W: wid})
	}
	v.Playable = max(playable, 0)
	if d.status != StatusDone && d.size < 0 {
		v.Playable = v.Done
	}
	v.Conns += int(d.segActive.Load()) // a stream fetched in pieces: each piece in flight is a request on its own
	v.PeakConns = max(v.PeakConns, int(d.segPeak.Load()))
	for _, w := range d.workers {
		if w.seg == nil {
			continue
		}
		state := "active"
		if w.backoff {
			state = "retrying"
		} else if w.cancel == nil {
			state = "connecting"
		}
		if w.cancel != nil {
			v.Conns++
		}
		if detail {
			p, e := w.seg.bounds()
			host := ""
			if w.mirror != nil {
				host = w.mirror.host
			}
			v.ConnList = append(v.ConnList, ConnView{ID: w.id, Host: host, Speed: w.speed, Pos: p, End: e,
				Age: now.Sub(w.connAt).Seconds(), State: state, RTT: float64(w.rttUs) / 1000, OOO: w.ooo})
		}
	}
	sort.Slice(v.ConnList, func(i, j int) bool { return v.ConnList[i].Pos < v.ConnList[j].Pos })
	for _, m := range d.mirrors {
		st := "ok"
		switch {
		case m.bad:
			st = "dropped: " + m.badReason
		case now.Before(m.deadUntil):
			st = "cooling down"
		}
		v.Mirrors = append(v.Mirrors, MirrorView{URL: m.orig, Host: m.host, Active: m.active,
			Bytes: m.bytes.Load(), Speed: m.connSpeed * float64(m.active), State: st})
	}
	if detail {
		v.History = append([]float64(nil), d.history...)
		if d.kind == "http" {
			v.Map, v.Act = d.httpCellsLocked()
			host := hostOf(d.opts.URLs[0])
			if d.resolved != "" {
				host = hostOf(d.resolved)
			}
			v.Edges = d.mgr.spread.Edges(host)
			v.Networks = d.mgr.spread.Paths()
		}
	}
	return v
}

// httpCellsLocked renders the HTTP piece map as chunk-map cells.
func (d *Download) httpCellsLocked() (string, string) {
	if d.size <= 0 {
		return "", ""
	}
	cells, act := d.httpCellsN(int(min(max(d.size/(256<<10), 64), 1024)))
	return base64.StdEncoding.EncodeToString(cells), base64.StdEncoding.EncodeToString(act)
}

// httpCellsN renders the piece map into nc cells (caller holds d.mu).
func (d *Download) httpCellsN(nc int) ([]byte, []byte) {
	if d.hlsCells != nil && d.status != StatusDone {
		return d.hlsCells(nc)
	}
	if d.size <= 0 {
		return make([]byte, nc), make([]byte, nc)
	}
	cell := float64(d.size) / float64(nc)
	pending := make([]float64, nc)
	act := make([]byte, nc)
	if d.status != StatusDone {
		for _, s := range d.segs {
			p, e := s.bounds()
			if p >= e {
				continue
			}
			active := s.w != nil && s.w.cancel != nil && d.status == StatusRunning
			for c := int(float64(p) / cell); c < nc && float64(c)*cell < float64(e); c++ {
				lo := max(float64(p), float64(c)*cell)
				hi := min(float64(e), float64(c+1)*cell)
				if hi > lo {
					pending[c] += (hi - lo) / cell
				}
				if active && act[c] == 0 {
					act[c] = 1
				}
			}
			if active {
				if c := int(float64(p) / cell); c < nc {
					act[c] = 4
				}
			}
		}
	}
	cells := make([]byte, nc)
	for i := range cells {
		cells[i] = byte(math.Round((1 - min(pending[i], 1)) * 10))
	}
	return cells, act
}

type Stats struct {
	Up      float64      `json:"up"`
	Seeding int          `json:"seeding"`
	Greed   string       `json:"greed"`
	BT      any          `json:"bt,omitempty"`
	Speed   float64      `json:"speed"`
	Active  int          `json:"active"`
	Queued  int          `json:"queued"`
	History []float64    `json:"history"`
	Limit   int64        `json:"limit"`
	Tools   []ToolStatus `json:"tools"`
}

func (m *Manager) Views(detail bool) ([]View, Stats) {
	var out []View
	var st Stats
	for _, d := range m.list() {
		v := d.View(detail)
		out = append(out, v)
		st.Speed += v.Speed
		st.Up += v.UpSpeed
		switch v.Status {
		case StatusRunning, StatusProbing, StatusVerifying:
			st.Active++
		case StatusSeeding:
			st.Seeding++
		case StatusQueued:
			st.Queued++
		}
	}
	m.histMu.Lock()
	st.History = append([]float64(nil), m.history...)
	m.histMu.Unlock()
	st.Limit = m.limiter.Rate()
	st.Greed = m.Settings().Greed
	st.Tools = m.Tools()
	if b := m.BTStatus(); b != nil {
		st.BT = b
	}
	return out, st
}
