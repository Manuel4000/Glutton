package engine

import (
	"archive/tar"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Manuel4000/Glutton/internal/disk"
)

// ---------- Link hunter: every file on a page or directory listing ----------

type GrabLink struct {
	URL      string `json:"url"`
	Name     string `json:"name"`
	Ext      string `json:"ext"`
	Category string `json:"category"`
	Size     int64  `json:"size"`
	Text     string `json:"text,omitempty"`
}

var categories = map[string]string{}

func init() {
	for cat, exts := range map[string]string{
		"Video":       ".mp4 .mkv .webm .mov .avi .m4v .wmv .flv .ts .mpg .mpeg",
		"Audio":       ".mp3 .flac .wav .m4a .ogg .opus .aac .wma",
		"Archives":    ".zip .7z .rar .tar .gz .tgz .bz2 .xz .zst .tbz2 .txz",
		"Disk images": ".iso .img .dmg .vhd .vhdx .qcow2 .vmdk",
		"Programs":    ".exe .msi .msix .appimage .deb .rpm .apk .pkg .jar",
		"Documents":   ".pdf .epub .doc .docx .xls .xlsx .ppt .pptx .odt .txt .csv .md .mobi",
		"Images":      ".jpg .jpeg .png .gif .webp .svg .tif .tiff .bmp .heic .avif .raw",
		"Torrents":    ".torrent .meta4 .metalink",
		"Data":        ".json .xml .sql .db .sqlite .parquet .bin .dat",
	} {
		for _, e := range strings.Fields(exts) {
			categories[e] = cat
		}
	}
}

var attrRe = regexp.MustCompile(`(?is)(?:href|src|data-src|data-url|data-href|content)\s*=\s*["']([^"']+)["']`)
var anchorRe = regexp.MustCompile(`(?is)<a\b[^>]*href\s*=\s*["']([^"']+)["'][^>]*>(.{0,200}?)</a>`)
var tagRe = regexp.MustCompile(`<[^>]+>`)

// Grab lists the downloadable files linked from a web page.
func (m *Manager) Grab(ctx context.Context, pageURL string) ([]GrabLink, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, pageURL, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", m.Settings().UserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml;q=0.9,*/*;q=0.5")
	resp, err := m.client.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("could not open the page: %s", cleanNetErr(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, "", errors.New(friendlyStatus(resp.StatusCode))
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" && !strings.Contains(ct, "html") && !strings.Contains(ct, "xml") {
		return nil, "", errors.New("that link is a file, not a web page — just download it")
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	base := resp.Request.URL
	if m := regexp.MustCompile(`(?is)<base\s+href\s*=\s*["']([^"']+)["']`).FindSubmatch(body); m != nil {
		if b, err := base.Parse(string(m[1])); err == nil {
			base = b
		}
	}
	title := ""
	if t := regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`).FindSubmatch(body); t != nil {
		title = strings.TrimSpace(tagRe.ReplaceAllString(string(t[1]), ""))
	}
	texts := map[string]string{}
	for _, a := range anchorRe.FindAllSubmatch(body, -1) {
		t := strings.TrimSpace(tagRe.ReplaceAllString(string(a[2]), ""))
		if len(t) > 80 {
			t = t[:80]
		}
		texts[string(a[1])] = t
	}
	seen := map[string]bool{}
	var out []GrabLink
	dirListing := strings.Contains(strings.ToLower(title), "index of")
	for _, mt := range attrRe.FindAllSubmatch(body, -1) {
		raw := strings.TrimSpace(htmlUnescape(string(mt[1])))
		if raw == "" || strings.HasPrefix(raw, "#") || strings.HasPrefix(strings.ToLower(raw), "javascript:") || strings.HasPrefix(raw, "mailto:") || strings.HasPrefix(raw, "data:") {
			continue
		}
		if strings.HasPrefix(raw, "magnet:") {
			if !seen[raw] {
				seen[raw] = true
				name := "magnet link"
				if u, err := url.Parse(raw); err == nil && u.Query().Get("dn") != "" {
					name = u.Query().Get("dn")
				}
				out = append(out, GrabLink{URL: raw, Name: name, Category: "Torrents", Ext: "magnet"})
			}
			continue
		}
		u, err := base.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			continue
		}
		u.Fragment = ""
		s := u.String()
		if seen[s] {
			continue
		}
		seen[s] = true
		name := path.Base(u.Path)
		if un, err := url.PathUnescape(name); err == nil {
			name = un
		}
		ext := strings.ToLower(path.Ext(name))
		cat := categories[ext]
		if cat == "" {
			continue // pages, scripts, styles
		}
		out = append(out, GrabLink{URL: s, Name: name, Ext: ext, Category: cat, Text: texts[string(mt[1])]})
	}
	if dirListing && title == "" {
		title = base.Path
	}
	// Sizes for the first links (parallel HEADs), so people can see what they pick.
	var wg sync.WaitGroup
	sem := make(chan struct{}, 12)
	for i := range out {
		if i >= 80 || out[i].Ext == "magnet" {
			continue
		}
		wg.Add(1)
		go func(l *GrabLink) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			c, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			req, _ := http.NewRequestWithContext(c, http.MethodHead, l.URL, nil)
			req.Header.Set("User-Agent", m.Settings().UserAgent)
			if resp, err := m.client.Do(req); err == nil {
				resp.Body.Close()
				if resp.StatusCode == 200 {
					l.Size = resp.ContentLength
				}
			}
		}(&out[i])
	}
	wg.Wait()
	sort.SliceStable(out, func(i, j int) bool { return out[i].Category < out[j].Category })
	return out, title, nil
}

func htmlUnescape(s string) string {
	return strings.NewReplacer("&amp;", "&", "&#38;", "&", "&quot;", `"`, "&#x2F;", "/", "&#47;", "/").Replace(s)
}

// ExpandPattern expands curl-style globs: file[001-120].jpg, img[a-f].png, {a,b,c}.zip
var patternRe = regexp.MustCompile(`\[(\d+)-(\d+)\]|\[([a-zA-Z])-([a-zA-Z])\]`)

const maxExpand = 5000 // links one pattern can make

// ExpandPattern turns "img[001-120].jpg" and "{a,b}" into the links they
// stand for, at most 5000.
func ExpandPattern(s string) []string {
	var out []string
	expandInto(s, &out)
	return out
}

func expandInto(s string, out *[]string) {
	if len(*out) >= maxExpand {
		return
	}
	if i := strings.Index(s, "{"); i >= 0 {
		if j := strings.Index(s[i:], "}"); j > 0 {
			for _, alt := range strings.Split(s[i+1:i+j], ",") {
				if len(*out) >= maxExpand {
					return
				}
				expandInto(s[:i]+alt+s[i+j+1:], out)
			}
			return
		}
	}
	loc := patternRe.FindStringSubmatchIndex(s)
	if loc == nil {
		*out = append(*out, s)
		return
	}
	m := patternRe.FindStringSubmatch(s)
	pre, post := s[:loc[0]], s[loc[1]:]
	if m[1] != "" {
		a, err := strconv.Atoi(m[1])
		if err != nil {
			*out = append(*out, s) // a number too big to count from: leave the link as written
			return
		}
		b, err := strconv.Atoi(m[2])
		if err != nil || b-a > maxExpand {
			b = a + maxExpand // there's a cap anyway
		}
		width := 0
		if len(m[1]) > 1 && m[1][0] == '0' {
			width = min(len(m[1]), 20) // zero-padded, like 001
		}
		for n := a; n <= b && len(*out) < maxExpand; n++ {
			expandInto(pre+fmt.Sprintf("%0*d", width, n)+post, out)
		}
		return
	}
	for c := m[3][0]; c <= m[4][0] && len(*out) < maxExpand; c++ {
		expandInto(pre+string(c)+post, out)
		if c == 255 {
			break
		}
	}
}

// ---------- duplicate detection: "you already have this file" ----------

func (m *Manager) hashIndexPath() string { return filepath.Join(m.dataDir, "hashes.json") }

func (m *Manager) loadHashes() {
	m.hashMu.Lock()
	defer m.hashMu.Unlock()
	if m.hashes == nil {
		m.hashes = map[string]string{}
		if !m.ephemera {
			readJSON(m.hashIndexPath(), &m.hashes)
		}
	}
}

// rememberHash records a finished file's SHA-256 (computing it if needed).
func (m *Manager) rememberHash(path, sum string) {
	if !m.Settings().Dedup {
		return
	}
	if !strings.HasPrefix(sum, "sha256:") {
		f, err := disk.OpenRead(path)
		if err != nil {
			return
		}
		h := sha256.New()
		io.Copy(h, f)
		f.Close()
		sum = "sha256:" + hex.EncodeToString(h.Sum(nil))
	}
	m.loadHashes()
	m.hashMu.Lock()
	m.hashes[sum] = path
	cp := make(map[string]string, len(m.hashes))
	for k, v := range m.hashes {
		cp[k] = v
	}
	m.hashMu.Unlock()
	if !m.ephemera {
		writeJSON(m.hashIndexPath(), cp)
	}
}

// findByHash returns an existing local file with this checksum and size.
func (m *Manager) findByHash(sum string, size int64) string {
	if !m.Settings().Dedup || !strings.HasPrefix(sum, "sha256:") {
		return ""
	}
	m.loadHashes()
	m.hashMu.Lock()
	p := m.hashes[sum]
	m.hashMu.Unlock()
	if p == "" {
		return ""
	}
	if fi, err := os.Stat(p); err != nil || (size > 0 && fi.Size() != size) {
		return ""
	}
	return p
}

func copyFile(src, dst string) error {
	if err := os.Link(src, dst); err == nil {
		return nil // same disk: instant, no extra space
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// ---------- extract finished archives ----------

func IsArchive(name string) bool {
	n := strings.ToLower(name)
	for _, s := range []string{".zip", ".tar", ".tar.gz", ".tgz", ".tar.bz2", ".tbz2", ".gz"} {
		if strings.HasSuffix(n, s) {
			return true
		}
	}
	return false
}

// Extract unpacks a finished archive next to it, into a folder named after it.
func (m *Manager) Extract(id string) error {
	d := m.Get(id)
	if d == nil {
		return errors.New("not found")
	}
	d.mu.Lock()
	p, name, st := d.finalPath(), d.filename, d.status
	d.mu.Unlock()
	if st != StatusDone {
		return errors.New("the download isn't finished")
	}
	if !IsArchive(name) {
		return errors.New("Glutton can unpack .zip, .tar, .tar.gz, .tgz, .tar.bz2 and .gz files")
	}
	go func() {
		start := time.Now()
		dest, n, err := extractArchive(p)
		if err != nil {
			d.event("error", "Couldn't extract: %v", err)
			return
		}
		d.event("done", "Extracted %d file%s into %s in %.1fs", n, plural(n), filepath.Base(dest), time.Since(start).Seconds())
		d.mu.Lock()
		d.extracted = dest
		d.mu.Unlock()
		m.markDirty()
	}()
	return nil
}

func extractArchive(p string) (string, int, error) {
	lower := strings.ToLower(p)
	stem := p
	for _, s := range []string{".tar.gz", ".tar.bz2", ".tgz", ".tbz2", ".zip", ".tar", ".gz"} {
		if strings.HasSuffix(lower, s) {
			stem = p[:len(p)-len(s)]
			break
		}
	}
	dest := uniquePath(stem, nil)
	switch {
	case strings.HasSuffix(lower, ".zip"):
		zr, err := zipOpen(p)
		if err != nil {
			return "", 0, err
		}
		defer zr.Close()
		n := 0
		for _, f := range zr.File {
			if strings.HasSuffix(f.Name, "/") {
				continue
			}
			if !zipSupported(f) {
				continue
			}
			dst := safeJoin(dest, f.Name)
			os.MkdirAll(filepath.Dir(dst), 0o755)
			if err := extractZipFile(f, dst); err != nil {
				return dest, n, err
			}
			n++
		}
		return dest, n, nil
	case strings.HasSuffix(lower, ".gz") && !strings.HasSuffix(lower, ".tar.gz"):
		f, err := os.Open(p)
		if err != nil {
			return "", 0, err
		}
		defer f.Close()
		zr, err := gzip.NewReader(f)
		if err != nil {
			return "", 0, err
		}
		out := uniquePath(stem, nil)
		o, err := os.Create(out)
		if err != nil {
			return "", 0, err
		}
		defer o.Close()
		_, err = io.Copy(o, zr)
		return out, 1, err
	}
	f, err := os.Open(p)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	var r io.Reader = f
	switch {
	case strings.HasSuffix(lower, ".tar.gz") || strings.HasSuffix(lower, ".tgz"):
		zr, err := gzip.NewReader(f)
		if err != nil {
			return "", 0, err
		}
		r = zr
	case strings.HasSuffix(lower, ".tar.bz2") || strings.HasSuffix(lower, ".tbz2"):
		r = bzip2.NewReader(f)
	}
	tr := tar.NewReader(r)
	n := 0
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return dest, n, nil
		}
		if err != nil {
			return dest, n, err
		}
		if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeRegA {
			continue // directories are created as needed; links are skipped for safety
		}
		dst := safeJoin(dest, h.Name)
		os.MkdirAll(filepath.Dir(dst), 0o755)
		o, err := os.Create(dst)
		if err != nil {
			return dest, n, err
		}
		if _, err := io.Copy(o, tr); err != nil {
			o.Close()
			return dest, n, err
		}
		o.Close()
		n++
	}
}
