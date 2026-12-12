package engine

// Helper programs Glutton can use but does not bundle:
//
//   yt-dlp  reads video pages such as YouTube and says where the actual streams are
//   deno    the JavaScript runtime yt-dlp needs to read YouTube (since late 2025)
//   ffmpeg  joins a video stream and an audio stream into one file, without re-encoding
//
// Each is used from the system if installed, or fetched once into Glutton's own folder
// from the project's official GitHub releases and checked against the published checksums.

import (
	"archive/zip"
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

// ToolStatus is what the interface shows about one helper.
type ToolStatus struct {
	Name     string  `json:"name"`
	Purpose  string  `json:"purpose"`
	Path     string  `json:"path,omitempty"`
	From     string  `json:"from,omitempty"` // system | glutton
	Fetching bool    `json:"fetching,omitempty"`
	Progress float64 `json:"progress,omitempty"` // 0–1 while fetching
	Size     int64   `json:"size,omitempty"`     // download size while fetching
	Error    string  `json:"error,omitempty"`
	CanFetch bool    `json:"canFetch"`
	Hint     string  `json:"hint,omitempty"`     // how to install it when Glutton can't
	ApproxMB int     `json:"approxMB,omitempty"` // download size, roughly, for this computer
}

var toolNames = []string{"yt-dlp", "deno", "ffmpeg"}

var toolPurpose = map[string]string{
	"yt-dlp": "Reads YouTube pages and finds the video and audio streams",
	"deno":   "The JavaScript runtime yt-dlp needs for YouTube",
	"ffmpeg": "Joins video and audio into one file (needed above 360p on YouTube)",
}

// toolBase is where each helper's releases live. Tests point these at a local server.
var toolBase = map[string]string{
	"yt-dlp": "https://github.com/yt-dlp/yt-dlp/releases/latest/download/",
	"deno":   "https://github.com/denoland/deno/releases/latest/download/",
	"ffmpeg": "https://github.com/yt-dlp/FFmpeg-Builds/releases/download/latest/",
	"riedl":  "https://ffmpeg.martin-riedl.de", // static ffmpeg builds for macOS and Linux
}

// approxMB is roughly how much each component downloads, for telling people before they wait.
func approxMB(name, goos string) int {
	switch name {
	case "yt-dlp":
		if goos == "windows" {
			return 18
		}
		return 35
	case "deno":
		return 45
	case "ffmpeg":
		if goos == "windows" {
			return 160
		}
		return 40
	}
	return 0
}

type toolAsset struct {
	file  string // release file name
	sums  string // checksum file in the same release ("" = none published)
	inner string // for zips: the path suffix of the program inside
	riedl string // macOS/Linux ffmpeg: platform on ffmpeg.martin-riedl.de, newest release looked up
}

func exe(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

// toolAssetFor picks the release file for this computer.
func toolAssetFor(name, goos, goarch string) (toolAsset, bool) {
	switch name {
	case "yt-dlp":
		switch {
		case goos == "windows":
			return toolAsset{file: "yt-dlp.exe", sums: "SHA2-256SUMS"}, true // x64; runs emulated on ARM
		case goos == "darwin":
			return toolAsset{file: "yt-dlp_macos", sums: "SHA2-256SUMS"}, true // universal
		case goos == "linux" && goarch == "amd64":
			return toolAsset{file: "yt-dlp_linux", sums: "SHA2-256SUMS"}, true
		case goos == "linux" && goarch == "arm64":
			return toolAsset{file: "yt-dlp_linux_aarch64", sums: "SHA2-256SUMS"}, true
		}
	case "deno":
		triple := ""
		switch {
		case goos == "windows":
			triple = "x86_64-pc-windows-msvc"
		case goos == "darwin" && goarch == "arm64":
			triple = "aarch64-apple-darwin"
		case goos == "darwin":
			triple = "x86_64-apple-darwin"
		case goos == "linux" && goarch == "amd64":
			triple = "x86_64-unknown-linux-gnu"
		case goos == "linux" && goarch == "arm64":
			triple = "aarch64-unknown-linux-gnu"
		}
		if triple != "" {
			f := "deno-" + triple + ".zip"
			inner := "deno"
			if goos == "windows" {
				inner = "deno.exe"
			}
			return toolAsset{file: f, sums: f + ".sha256sum", inner: inner}, true
		}
	case "ffmpeg":
		switch {
		case goos == "windows":
			f := "ffmpeg-master-latest-win64-gpl.zip"
			if goarch == "arm64" {
				f = "ffmpeg-master-latest-winarm64-gpl.zip"
			}
			return toolAsset{file: f, sums: "checksums.sha256", inner: "/bin/ffmpeg.exe"}, true
		case (goos == "darwin" || goos == "linux") && (goarch == "amd64" || goarch == "arm64"):
			plat := map[string]string{"darwin": "macos", "linux": "linux"}[goos] + "/" + goarch
			return toolAsset{file: "ffmpeg.zip", inner: "ffmpeg", riedl: plat}, true
		}
	}
	return toolAsset{}, false
}

// toolHint is the do-it-yourself route, shown only if Glutton's own install fails.
func toolHint(name string) string {
	switch name {
	case "ffmpeg":
		switch runtime.GOOS {
		case "darwin":
			return "Or install it with Homebrew: brew install ffmpeg"
		case "linux":
			return "Or install it with your package manager, for example: sudo apt install ffmpeg"
		}
	case "deno":
		return "Or install it from deno.com, or install Node.js 22 or newer"
	case "yt-dlp":
		return "Or install it from github.com/yt-dlp/yt-dlp"
	}
	return ""
}

// toolEnv is the environment helpers run in: Glutton's tools folder comes first on the PATH, so
// yt-dlp finds Glutton's Deno without being told where it is (a path like C:\… confuses
// --js-runtimes deno:PATH on Windows, because of the colon).
func (m *Manager) toolEnv() []string {
	env := os.Environ()
	if m.dataDir == "" && m.componentsDir == "" {
		return env
	}
	dir := m.toolsDir()
	for i, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		if strings.EqualFold(k, "PATH") {
			env[i] = k + "=" + dir + string(os.PathListSeparator) + v
			return env
		}
	}
	return append(env, "PATH="+dir)
}

type toolState struct {
	mu       sync.Mutex
	fetching map[string]*ToolStatus
	cache    map[string]string
	cachedAt time.Time
	updated  time.Time // last yt-dlp self-update attempt
	info     map[string]infoCacheEntry
	node     bool
	nodeAt   time.Time

	updates   []ToolUpdate // the last update check
	updatesAt time.Time
}

func (m *Manager) toolsDir() string {
	if m.componentsDir != "" {
		return m.componentsDir
	}
	return filepath.Join(m.dataDir, "components")
}

func (m *Manager) logsDir() string {
	if m.logDir != "" {
		return m.logDir
	}
	return m.dataDir
}

// SetFolders says where downloaded components and logs go (by default, inside the data folder).
func (m *Manager) SetFolders(components, logs string) {
	m.componentsDir, m.logDir = components, logs
	m.forgetToolCache()
}

// GLUTTON_COMPONENTS_MIRROR points component downloads at a mirror with the same layout
// (<mirror>/yt-dlp/, /deno/, /ffmpeg/, /riedl/…), for offline networks and testing.
func init() {
	if m := strings.TrimRight(os.Getenv("GLUTTON_COMPONENTS_MIRROR"), "/"); m != "" {
		toolBase["yt-dlp"], toolBase["deno"], toolBase["ffmpeg"], toolBase["riedl"] = m+"/yt-dlp/", m+"/deno/", m+"/ffmpeg/", m+"/riedl"
	}
}

// toolPath finds a helper: Glutton's own copy first (it can keep it up to date), then the system's.
func (m *Manager) toolPath(name string) string {
	p, _ := m.toolLocate(name)
	return p
}

func (m *Manager) toolLocate(name string) (string, string) {
	m.tools.mu.Lock()
	if m.tools.cache == nil || time.Since(m.tools.cachedAt) >= 5*time.Second {
		m.tools.cache, m.tools.cachedAt = map[string]string{}, time.Now()
	}
	p, ok := m.tools.cache[name]
	m.tools.mu.Unlock()
	if ok {
		return splitFrom(p)
	}
	path, from := "", ""
	if p := filepath.Join(m.toolsDir(), exe(name)); (m.dataDir != "" || m.componentsDir != "") && fileExists(p) {
		path, from = p, "glutton"
	} else if p, err := exec.LookPath(name); err == nil {
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		path, from = p, "system"
	}
	m.tools.mu.Lock()
	if m.tools.cache != nil { // nil: forgotten meanwhile (an install finished), so this may be stale
		m.tools.cache[name] = from + "|" + path
	}
	m.tools.mu.Unlock()
	return path, from
}

func splitFrom(s string) (string, string) {
	from, path, _ := strings.Cut(s, "|")
	return path, from
}

func fileExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}

func (m *Manager) forgetToolCache() {
	m.tools.mu.Lock()
	m.tools.cache = nil
	m.tools.mu.Unlock()
}

// Tools reports every helper: where it is, or how to get it.
func (m *Manager) Tools() []ToolStatus {
	var out []ToolStatus
	for _, n := range toolNames {
		m.tools.mu.Lock()
		f := m.tools.fetching[n]
		var cp *ToolStatus
		if f != nil {
			c := *f
			cp = &c
		}
		m.tools.mu.Unlock()
		if cp != nil && cp.Fetching {
			out = append(out, *cp)
			continue
		}
		path, from := m.toolLocate(n)
		_, can := toolAssetFor(n, runtime.GOOS, runtime.GOARCH)
		st := ToolStatus{Name: n, Purpose: toolPurpose[n], Path: path, From: from, CanFetch: can, Hint: toolHint(n), ApproxMB: approxMB(n, runtime.GOOS)}
		if n == "deno" && path == "" && m.hasNode() {
			if node, ok := m.nodeRuntime(); ok {
				st.Path, st.From = node, "system (Node.js)"
			}
		}
		if cp != nil {
			st.Error = cp.Error
		}
		out = append(out, st)
	}
	return out
}

// nodeRuntime finds Node.js 22+, which yt-dlp can use instead of Deno.
func (m *Manager) nodeRuntime() (string, bool) {
	p, err := exec.LookPath("node")
	if err != nil {
		return "", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := noWindow(exec.CommandContext(ctx, p, "--version")).Output()
	if err != nil {
		return "", false
	}
	var major int
	fmt.Sscanf(strings.TrimPrefix(strings.TrimSpace(string(out)), "v"), "%d", &major)
	return p, major >= 22
}

// MissingTools lists the helpers needed for video pages that aren't available.
func (m *Manager) MissingTools() []string {
	var miss []string
	for _, t := range m.Tools() {
		if t.Path == "" {
			miss = append(miss, t.Name)
		}
	}
	return miss
}

// FetchTools downloads the named helpers (all missing ones when names is empty) in the background.
func (m *Manager) FetchTools(names []string) error {
	if len(names) == 0 {
		names = m.MissingTools()
	}
	var todo []string
	for _, n := range names {
		if _, ok := toolAssetFor(n, runtime.GOOS, runtime.GOARCH); !ok {
			continue
		}
		m.tools.mu.Lock()
		if m.tools.fetching == nil {
			m.tools.fetching = map[string]*ToolStatus{}
		}
		if f := m.tools.fetching[n]; f != nil && f.Fetching {
			m.tools.mu.Unlock()
			continue
		}
		m.tools.fetching[n] = &ToolStatus{Name: n, Purpose: toolPurpose[n], Fetching: true, CanFetch: true}
		m.tools.mu.Unlock()
		todo = append(todo, n)
	}
	if len(todo) == 0 {
		return errors.New("nothing Glutton can fetch for this computer")
	}
	for _, n := range todo {
		go func(n string) {
			err := m.fetchTool(n)
			m.tools.mu.Lock()
			st := m.tools.fetching[n]
			st.Fetching = false
			if err != nil {
				st.Error = err.Error()
			} else {
				st.Error = ""
			}
			m.tools.mu.Unlock()
			m.forgetToolCache()
			m.markDirty()
		}(n)
	}
	return nil
}

type progressWriter struct {
	n    int64
	size int64
	on   func(float64)
}

func (p *progressWriter) Write(b []byte) (int, error) {
	p.n += int64(len(b))
	if p.size > 0 {
		p.on(float64(p.n) / float64(p.size))
	}
	return len(b), nil
}

// release is the newest download of a component and its published checksum.
type release struct {
	asset   toolAsset
	fileURL string
	sha256  string // "" when the project publishes none
}

// latestRelease finds the newest download for this computer and reads its
// published checksum (without downloading the file itself).
func (m *Manager) latestRelease(ctx context.Context, name string) (release, error) {
	a, ok := toolAssetFor(name, runtime.GOOS, runtime.GOARCH)
	if !ok {
		return release{}, errors.New("no ready-made download for this computer")
	}
	base := toolBase[name]
	fileURL, sumsURL := base+a.file, ""
	if a.sums != "" {
		sumsURL = base + a.sums
	}
	if a.riedl != "" {
		// The build server lists releases newest first; take the newest one's ZIP and SHA256.
		root := toolBase["riedl"]
		page, err := httpGetSmall(ctx, m.client, root+"/info/history/"+a.riedl+"/release", 4<<20)
		if err != nil {
			return release{}, fmt.Errorf("couldn't find the latest ffmpeg build: %w", err)
		}
		mm := regexp.MustCompile(`/info/detail/` + regexp.QuoteMeta(a.riedl) + `/([A-Za-z0-9._-]+)`).FindSubmatch(page)
		if mm == nil {
			return release{}, errors.New("couldn't find the latest ffmpeg build on its download page")
		}
		fileURL = root + "/download/" + a.riedl + "/" + string(mm[1]) + "/ffmpeg.zip"
		sumsURL = fileURL + ".sha256"
	}
	r := release{asset: a, fileURL: fileURL}
	if sumsURL != "" {
		b, err := httpGetSmall(ctx, m.client, sumsURL, 1<<20)
		if err == nil {
			if r.sha256 = findSum(string(b), a.file); r.sha256 == "" {
				return release{}, fmt.Errorf("%s isn't listed in the release's checksum file", a.file)
			}
		} else if !errors.Is(err, errNotFound) {
			return release{}, fmt.Errorf("couldn't read the checksum file: %w", err)
		}
	}
	return r, nil
}

func (m *Manager) fetchTool(name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	rel, err := m.latestRelease(ctx, name)
	if err != nil {
		return err
	}
	a, fileURL, want := rel.asset, rel.fileURL, rel.sha256
	dir := m.toolsDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, name+"-*.download")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fileURL, nil)
	req.Header.Set("User-Agent", "Glutton")
	resp, err := m.client.Do(req)
	if err != nil {
		return fmt.Errorf("couldn't download %s: %s", a.file, cleanNetErr(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("couldn't download %s: %s", a.file, friendlyStatus(resp.StatusCode))
	}
	h := sha256.New()
	pw := &progressWriter{size: resp.ContentLength, on: func(f float64) {
		m.tools.mu.Lock()
		if st := m.tools.fetching[name]; st != nil {
			st.Progress, st.Size = f, resp.ContentLength
		}
		m.tools.mu.Unlock()
	}}
	if _, err := io.Copy(io.MultiWriter(tmp, h, pw), resp.Body); err != nil {
		return fmt.Errorf("download of %s broke off: %s", a.file, cleanNetErr(err))
	}
	if want != "" && hex.EncodeToString(h.Sum(nil)) != want {
		return fmt.Errorf("%s doesn't match its published checksum — not installed", a.file)
	}
	dest := filepath.Join(dir, exe(name))
	staged := dest + ".new"
	if a.inner != "" {
		if err := unzipOne(tmp.Name(), a.inner, staged); err != nil {
			return err
		}
	} else {
		tmp.Close()
		if err := copyFile(tmp.Name(), staged); err != nil {
			return err
		}
	}
	if err := os.Chmod(staged, 0o755); err != nil {
		return err
	}
	os.Remove(dest)
	if err := os.Rename(staged, dest); err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	m.recordInstall(name, installRecord{Asset: fileURL, SHA256: got, Version: m.releaseTag(ctx, name), At: time.Now().UTC()})
	return nil
}

var errNotFound = errors.New("not found")

func httpGetSmall(ctx context.Context, c *http.Client, u string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Glutton")
	resp, err := c.Do(req)
	if err != nil {
		return nil, errors.New(cleanNetErr(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, errNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New(friendlyStatus(resp.StatusCode))
	}
	return io.ReadAll(io.LimitReader(resp.Body, limit))
}

// findSum reads a "<hex>  <file>" checksum list (or a bare hash) and returns file's hash.
func findSum(text, file string) string {
	isHex := func(h string) bool {
		if len(h) != 64 {
			return false
		}
		for _, c := range h {
			if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
				return false
			}
		}
		return true
	}
	sc := bufio.NewScanner(strings.NewReader(text))
	var only []string
	psHash, psPath := "", "" // PowerShell's Get-FileHash | Format-List (Deno's Windows files)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		only = f
		if k, v, ok := strings.Cut(line, ":"); ok {
			switch strings.ToLower(strings.TrimSpace(k)) {
			case "hash":
				if h := strings.TrimSpace(v); isHex(h) {
					psHash = strings.ToLower(h)
				}
				continue
			case "path":
				psPath = strings.TrimSpace(v)
				continue
			case "algorithm":
				continue
			}
		}
		if len(f) >= 2 && strings.TrimPrefix(f[len(f)-1], "*") == file && isHex(f[0]) {
			return strings.ToLower(f[0])
		}
	}
	if psHash != "" {
		// The path is wherever the build machine kept the file: match its name.
		base := psPath[strings.LastIndexAny(psPath, `/\`)+1:]
		if psPath == "" || base == file {
			return psHash
		}
		return ""
	}
	if len(only) == 1 && isHex(only[0]) { // a file that holds just the hash
		return strings.ToLower(only[0])
	}
	return ""
}

// unzipOne extracts the one entry whose path ends with suffix.
func unzipOne(zipPath, suffix, dest string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return errors.New("the downloaded archive couldn't be opened")
	}
	defer zr.Close()
	for _, f := range zr.File {
		n := "/" + strings.TrimPrefix(f.Name, "/")
		if strings.HasSuffix(n, "/"+strings.TrimPrefix(suffix, "/")) {
			r, err := f.Open()
			if err != nil {
				return err
			}
			defer r.Close()
			out, err := os.Create(dest)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, r); err != nil {
				out.Close()
				return err
			}
			return out.Close()
		}
	}
	return fmt.Errorf("%s wasn't in the downloaded archive", strings.TrimPrefix(suffix, "/"))
}

// EnsureTools installs any of the named components that are missing and Glutton can fetch,
// waiting until they're done. on reports overall progress (0–1).
func (m *Manager) EnsureTools(ctx context.Context, names []string, on func(float64)) error {
	var need []string
	for _, n := range names {
		_, can := toolAssetFor(n, runtime.GOOS, runtime.GOARCH)
		if m.toolPath(n) == "" && can {
			need = append(need, n)
		}
	}
	if len(need) == 0 {
		return nil
	}
	m.FetchTools(need) // already fetching is fine: we wait for it below
	for {
		busy, prog := false, 0.0
		for _, t := range m.Tools() {
			for _, n := range need {
				if t.Name != n {
					continue
				}
				if t.Fetching {
					busy = true
					prog += t.Progress
				} else {
					prog++
				}
			}
		}
		if on != nil {
			on(prog / float64(len(need)))
		}
		if !busy {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
	var failed []string
	for _, t := range m.Tools() {
		for _, n := range need {
			if t.Name == n && t.Path == "" {
				failed = append(failed, fmt.Sprintf("%s (%s)", n, firstNonEmpty(t.Error, "not installed")))
			}
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("couldn't install %s", strings.Join(failed, ", "))
	}
	return nil
}

// ToolCheck is the result of running one component.
type ToolCheck struct {
	Name    string `json:"name"`
	Path    string `json:"path,omitempty"`
	From    string `json:"from,omitempty"`
	OK      bool   `json:"ok"`
	Version string `json:"version,omitempty"`
	Output  string `json:"output,omitempty"`
}

// CheckTools runs each component once ("--version") so problems show up before a download.
func (m *Manager) CheckTools(ctx context.Context) ([]ToolCheck, string) {
	var out []ToolCheck
	for _, n := range toolNames {
		path, from := m.toolLocate(n)
		c := ToolCheck{Name: n, Path: path, From: from}
		if path == "" && n == "deno" {
			if node, ok := m.nodeRuntime(); ok {
				path, c.Path, c.From = node, node, "system (Node.js)"
			}
		}
		if path == "" {
			c.Output = "not installed"
			out = append(out, c)
			continue
		}
		flag := "--version"
		if n == "ffmpeg" {
			flag = "-version"
		}
		cctx, cancel := context.WithTimeout(ctx, 45*time.Second)
		cmd := noWindow(exec.CommandContext(cctx, path, flag))
		cmd.Env = m.toolEnv()
		b, err := cmd.CombinedOutput()
		cancel()
		text := strings.TrimSpace(string(b))
		first, _, _ := strings.Cut(text, "\n")
		c.Version = strings.TrimSpace(first)
		c.OK = err == nil && c.Version != ""
		if !c.OK {
			c.Output = tail(text, 600)
			if err != nil {
				c.Output = strings.TrimSpace(c.Output + " (" + err.Error() + ")")
			}
		}
		out = append(out, c)
	}
	last, _ := os.ReadFile(filepath.Join(m.logsDir(), "yt-dlp-last-error.txt"))
	return out, string(last)
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}

// hasNode reports a usable Node.js (cached, since it runs node --version).
func (m *Manager) hasNode() bool {
	m.tools.mu.Lock()
	if m.tools.nodeAt.After(time.Now().Add(-time.Minute)) {
		ok := m.tools.node
		m.tools.mu.Unlock()
		return ok
	}
	m.tools.mu.Unlock()
	_, ok := m.nodeRuntime()
	m.tools.mu.Lock()
	m.tools.node, m.tools.nodeAt = ok, time.Now()
	m.tools.mu.Unlock()
	return ok
}
