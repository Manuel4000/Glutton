package engine

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"github.com/Manuel4000/Glutton/internal/torrent"
	"math"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

func newID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// parseContentRange parses "bytes 100-199/1000" → (100, 1000). total is -1 for "*".
func parseContentRange(v string) (start, end, total int64, ok bool) {
	v = strings.TrimSpace(v)
	if !strings.HasPrefix(v, "bytes ") {
		return 0, 0, 0, false
	}
	v = strings.TrimSpace(v[6:])
	slash := strings.IndexByte(v, '/')
	if slash < 0 {
		return 0, 0, 0, false
	}
	rng, tot := v[:slash], v[slash+1:]
	total = -1
	if tot != "*" {
		t, err := strconv.ParseInt(tot, 10, 64)
		if err != nil || t < 0 {
			return 0, 0, 0, false
		}
		total = t
	}
	if rng == "*" {
		return -1, -1, total, true
	}
	dash := strings.IndexByte(rng, '-')
	if dash < 0 {
		return 0, 0, 0, false
	}
	s, err1 := strconv.ParseInt(rng[:dash], 10, 64)
	e, err2 := strconv.ParseInt(rng[dash+1:], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, 0, 0, false
	}
	if s < 0 || e < s || (total >= 0 && e >= total) {
		// A range that runs backwards or past the end: trusting it would mean
		// reading nothing and asking again, forever.
		return 0, 0, 0, false
	}
	return s, e, total, true
}

func parseRetryAfter(h http.Header) time.Duration {
	v := h.Get("Retry-After")
	if v == "" {
		return 0
	}
	const most = 24 * time.Hour // a server asking for longer is down, not busy
	if secs, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
		if secs <= 0 {
			return 0
		}
		return min(time.Duration(min(secs, 86400))*time.Second, most)
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return min(d, most)
		}
	}
	return 0
}

// filenameFrom picks the best file name from response headers and URLs.
func filenameFrom(resp *http.Response, urls ...string) string {
	if resp != nil {
		if cd := resp.Header.Get("Content-Disposition"); cd != "" {
			if _, params, err := mime.ParseMediaType(cd); err == nil {
				if fn := params["filename"]; fn != "" {
					return sanitizeFilename(fn)
				}
			}
		}
	}
	for _, raw := range urls {
		u, err := url.Parse(raw)
		if err != nil {
			continue
		}
		base := path.Base(u.Path)
		if base != "" && base != "/" && base != "." {
			if un, err := url.PathUnescape(base); err == nil {
				base = un
			}
			name := sanitizeFilename(base)
			if name != "" && name != "download" {
				if filepath.Ext(name) == "" && resp != nil {
					name += extForType(resp.Header.Get("Content-Type"))
				}
				return name
			}
		}
	}
	name := "download"
	if resp != nil {
		name += extForType(resp.Header.Get("Content-Type"))
	}
	return name
}

func extForType(ct string) string {
	if ct == "" {
		return ""
	}
	mt, _, err := mime.ParseMediaType(ct)
	if err != nil || mt == "application/octet-stream" {
		return ""
	}
	common := map[string]string{
		"application/zip": ".zip", "application/pdf": ".pdf", "video/mp4": ".mp4",
		"audio/mpeg": ".mp3", "image/jpeg": ".jpg", "image/png": ".png",
		"application/x-tar": ".tar", "application/gzip": ".gz", "text/plain": ".txt",
		"application/json": ".json", "text/html": ".html", "application/x-msdownload": ".exe",
	}
	if e, ok := common[mt]; ok {
		return e
	}
	if exts, _ := mime.ExtensionsByType(mt); len(exts) > 0 {
		return exts[0]
	}
	return ""
}

func sanitizeFilename(s string) string {
	// path, not filepath: on Windows filepath reads "a:b.txt" as drive a:.
	s = path.Base(strings.ReplaceAll(s, "\\", "/"))
	var b strings.Builder
	for _, r := range s {
		switch {
		case r < 32 || r == 127:
			continue
		case strings.ContainsRune(`/\:*?"<>|`, r):
			b.WriteRune('_')
		default:
			b.WriteRune(r)
		}
	}
	// No leading or trailing dots or spaces: Windows drops trailing ones (so
	// the name would mean another file), and leading dots hide files.
	out := strings.Trim(strings.TrimSpace(b.String()), ". ")
	if out == "" {
		return "download"
	}
	if torrent.WindowsReserved(out) { // CON, nul.txt, COM9.log, LPT¹: devices, not files, on Windows
		out = "_" + out
	}
	if len(out) > 200 {
		ext := filepath.Ext(out)
		if len(ext) > 20 {
			ext = ""
		}
		cut := 200 - len(ext)
		for cut > 0 && !utf8.RuneStart(out[cut]) {
			cut-- // never split a character
		}
		out = strings.TrimRight(out[:cut], ". ") + ext
	}
	return out
}

// uniquePath returns p, or "name (n).ext" if p (or its .part) already exists.
func uniquePath(p string, taken func(string) bool) string {
	exists := func(x string) bool {
		if taken != nil && taken(x) {
			return true
		}
		if _, err := os.Stat(x); err == nil {
			return true
		}
		if _, err := os.Stat(x + partSuffix); err == nil {
			return true
		}
		return false
	}
	if !exists(p) {
		return p
	}
	ext := filepath.Ext(p)
	stem := strings.TrimSuffix(p, ext)
	for i := 1; i < 10000; i++ {
		c := fmt.Sprintf("%s (%d)%s", stem, i, ext)
		if !exists(c) {
			return c
		}
	}
	return p
}

// HumanBytes formats a byte count.
func HumanBytes(n float64) string {
	units := []string{"B", "KB", "MB", "GB", "TB"}
	i := 0
	for n >= 1024 && i < len(units)-1 {
		n /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%.0f %s", n, units[i])
	}
	return fmt.Sprintf("%.1f %s", n, units[i])
}

// ParseRate parses "5M", "500K", "1.5MB/s" into bytes/s.
func ParseRate(s string) (int64, error) {
	s = strings.TrimSpace(strings.ToUpper(s))
	s = strings.TrimSuffix(s, "/S")
	s = strings.TrimSuffix(s, "B")
	if s == "" || s == "0" {
		return 0, nil
	}
	mult := 1.0
	switch s[len(s)-1] {
	case 'K':
		mult = 1024
		s = s[:len(s)-1]
	case 'M':
		mult = 1024 * 1024
		s = s[:len(s)-1]
	case 'G':
		mult = 1024 * 1024 * 1024
		s = s[:len(s)-1]
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f < 0 || math.IsNaN(f) || math.IsInf(f, 0) || f*mult >= 1<<62 {
		return 0, fmt.Errorf("bad rate %q", s)
	}
	return int64(f * mult), nil
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

func friendlyStatus(code int) string {
	switch code {
	case 401, 403:
		return fmt.Sprintf("server refused access (%d) — the link may have expired or need your browser login. Re-copy the link (or use “Copy as cURL” in your browser) and retry", code)
	case 404:
		return "file not found on the server (404)"
	case 410:
		return "the link has expired (410) — get a fresh link and retry"
	case 416:
		return "server rejected the byte range (416)"
	case 429:
		return "server is rate-limiting (429)"
	}
	return fmt.Sprintf("server returned %d %s", code, http.StatusText(code))
}
