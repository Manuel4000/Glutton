package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Is there a newer version of a component?
//
// When Glutton installs a component it notes the checksum of what it
// downloaded. Checking for an update then means reading the checksum the
// project publishes for its newest release and comparing: exact, and the
// same for all three (ffmpeg's daily builds have no version numbers to
// compare). For copies installed before Glutton kept notes, yt-dlp's file is
// hashed directly, and Deno's version is compared with its latest release.

type installRecord struct {
	Asset   string    `json:"asset"`
	SHA256  string    `json:"sha256"`
	Version string    `json:"version,omitempty"`
	At      time.Time `json:"at"`
}

// ToolUpdate says whether a component is current.
type ToolUpdate struct {
	Name      string `json:"name"`
	Installed string `json:"installed,omitempty"` // version of the copy in use
	Latest    string `json:"latest,omitempty"`    // newest release's version, when it has one
	Status    string `json:"status"`              // current | update | unknown | system | missing | error
	Note      string `json:"note,omitempty"`
}

var recordsMu sync.Mutex

func (m *Manager) recordsPath() string { return filepath.Join(m.toolsDir(), "installed.json") }

func (m *Manager) records() map[string]installRecord {
	recordsMu.Lock()
	defer recordsMu.Unlock()
	return m.recordsLocked()
}

func (m *Manager) recordsLocked() map[string]installRecord {
	out := map[string]installRecord{}
	if b, err := os.ReadFile(m.recordsPath()); err == nil {
		json.Unmarshal(b, &out)
	}
	return out
}

// recordInstall notes what was installed. Read and write happen under one
// lock: two components finishing together must not undo each other's note.
func (m *Manager) recordInstall(name string, r installRecord) {
	recordsMu.Lock()
	defer recordsMu.Unlock()
	recs := m.recordsLocked()
	recs[name] = r
	if b, err := json.MarshalIndent(recs, "", "  "); err == nil {
		tmp := m.recordsPath() + ".new" // whole or not at all, even if Glutton stops mid-write
		if os.WriteFile(tmp, b, 0o644) == nil {
			os.Rename(tmp, m.recordsPath())
		}
	}
	m.tools.mu.Lock()
	m.tools.updatesAt = time.Time{} // re-check next time anyone asks
	m.tools.mu.Unlock()
}

// releaseTag is the newest release's tag. GitHub's ".../releases/latest/download/FILE"
// redirects to ".../releases/download/TAG/FILE", so the tag can be read without
// downloading anything or using the API. "" when unknown, or for a mirror.
func (m *Manager) releaseTag(ctx context.Context, name string) string {
	base := toolBase[name]
	a, ok := toolAssetFor(name, runtime.GOOS, runtime.GOARCH)
	if !ok || !strings.HasPrefix(base, "https://github.com/") || !strings.HasSuffix(base, "/releases/latest/download/") {
		return ""
	}
	file := a.file
	if a.sums != "" {
		file = a.sums // small, in case a server ignores HEAD
	}
	c := *m.client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, base+file, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("User-Agent", "Glutton")
	resp, err := c.Do(req)
	if err != nil {
		return ""
	}
	resp.Body.Close()
	return tagFromLocation(resp.Header.Get("Location"))
}

// tagFromLocation reads TAG from ".../releases/download/TAG/FILE".
func tagFromLocation(loc string) string {
	_, rest, ok := strings.Cut(loc, "/releases/download/")
	if !ok {
		return ""
	}
	tag, _, _ := strings.Cut(rest, "/")
	if tag == "" || tag == "latest" {
		return ""
	}
	if t, err := url.PathUnescape(tag); err == nil {
		tag = t
	}
	return strings.TrimPrefix(tag, "v")
}

var versionRe = regexp.MustCompile(`\d+(\.\d+)+`)

// toolVersion asks a component for its version, briefly.
func (m *Manager) toolVersion(ctx context.Context, name, p string) string {
	flag := "--version"
	if name == "ffmpeg" {
		flag = "-version"
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := noWindow(exec.CommandContext(cctx, p, flag))
	cmd.Env = m.toolEnv()
	b, _ := cmd.Output()
	first, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
	first = strings.TrimSpace(first)
	switch name {
	case "deno": // "deno 2.5.6 (stable, release, …)"
		if v := versionRe.FindString(first); v != "" {
			return v
		}
	case "ffmpeg": // "ffmpeg version N-121983-g… Copyright …" or "ffmpeg version 8.0 …"
		first = strings.TrimPrefix(first, "ffmpeg version ")
		first, _, _ = strings.Cut(first, " ")
	}
	return first
}

func fileSHA256(p string) string {
	f, err := os.Open(p)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ToolUpdates reports, for each component, whether a newer version is out.
// Answers are kept for six hours unless force is set.
func (m *Manager) ToolUpdates(ctx context.Context, force bool) ([]ToolUpdate, time.Time) {
	m.tools.mu.Lock()
	if !force && m.tools.updates != nil && time.Since(m.tools.updatesAt) < 6*time.Hour {
		out, at := append([]ToolUpdate(nil), m.tools.updates...), m.tools.updatesAt
		m.tools.mu.Unlock()
		return out, at
	}
	m.tools.mu.Unlock()
	m.forgetToolCache()
	recs := m.records()
	out := make([]ToolUpdate, len(toolNames))
	var wg sync.WaitGroup
	for i, name := range toolNames {
		wg.Add(1)
		go func(i int, name string) {
			defer wg.Done()
			out[i] = m.toolUpdate(ctx, name, recs[name])
		}(i, name)
	}
	wg.Wait()
	failed := ctx.Err() != nil
	for _, u := range out {
		failed = failed || u.Status == "error"
	}
	if !failed { // a failed check (offline, say) is retried next time, not kept
		m.tools.mu.Lock()
		m.tools.updates, m.tools.updatesAt = out, time.Now()
		m.tools.mu.Unlock()
	}
	return out, time.Now()
}

func (m *Manager) toolUpdate(ctx context.Context, name string, rec installRecord) ToolUpdate {
	u := ToolUpdate{Name: name}
	p, from := m.toolLocate(name)
	if p == "" {
		if node, ok := m.nodeRuntime(); name == "deno" && ok {
			u.Status, u.Installed = "system", "Node.js "+strings.TrimPrefix(m.toolVersion(ctx, "node", node), "v")
			u.Note = "yt-dlp is using Node.js on this computer instead of Deno"
			return u
		}
		u.Status = "missing"
		return u
	}
	u.Installed = m.toolVersion(ctx, name, p)
	u.Latest = m.releaseTag(ctx, name)
	if from != "glutton" {
		u.Status, u.Note = "system", "This computer’s own copy; Glutton doesn’t update it"
		return u
	}
	rel, err := m.latestRelease(ctx, name)
	if err != nil {
		u.Status, u.Note = "error", "Couldn't check: "+err.Error()
		return u
	}
	same := func(a, b string) bool { return a != "" && strings.EqualFold(a, b) }
	switch {
	case name == "yt-dlp" && rel.sha256 != "": // installed as is (and it updates itself): its own hash says it all
		u.Status = map[bool]string{true: "current", false: "update"}[same(fileSHA256(p), rel.sha256)]
	case rec.SHA256 != "" && rel.sha256 != "":
		u.Status = map[bool]string{true: "current", false: "update"}[same(rec.SHA256, rel.sha256)]
	case u.Latest != "" && u.Installed != "":
		u.Status = map[bool]string{true: "current", false: "update"}[same(u.Latest, u.Installed)]
	default:
		u.Status, u.Note = "unknown", "Installed before Glutton kept track of versions; updating once fixes that"
	}
	if u.Status == "update" && same(u.Latest, u.Installed) {
		u.Latest = "" // same version number, different build
	}
	if u.Status == "update" && u.Latest == "" {
		u.Note = "A newer build is out"
	}
	return u
}
