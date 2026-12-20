package engine

import (
	"bytes"
	"html"
	"io"
	"mime"
	"net/http"
	"path"
	"regexp"
	"strings"
)

// A web page where the file should be.
//
// File hosts (Katfile, Rapidgator and the like) hand the file only to the
// browser that waited for it: their download links check its cookies, and on
// a free account allow one connection at a time. Asked any other way they
// answer with a web page (the waiting page, or "download limit reached"),
// often with status 200. Saved as the file, that page looks like a broken
// download; read as "the server ignores byte ranges", it looked like the file
// had changed on the server. So a page where a file was expected is named for
// what it is, with what the page itself says.

// isPage says whether a response is a web page rather than a file.
func isPage(resp *http.Response) bool {
	ct, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if ct != "text/html" && ct != "application/xhtml+xml" {
		return false
	}
	if cd := strings.ToLower(resp.Header.Get("Content-Disposition")); strings.HasPrefix(cd, "attachment") || strings.Contains(cd, "filename") {
		return false // sent as a download: an .html file someone asked for
	}
	return true
}

// pageExts: a link ending in one of these (or in nothing) may well be a page.
var pageExts = map[string]bool{"": true, ".html": true, ".htm": true, ".xhtml": true, ".php": true, ".asp": true,
	".aspx": true, ".jsp": true, ".cgi": true, ".shtml": true, ".do": true, ".cfm": true, ".pl": true}

// wantsFile says whether a link names a file that isn't a page (its path
// ends in .zip, .rar, .mkv, ...).
func wantsFile(raw string) bool {
	i := strings.IndexAny(raw, "?#")
	if i >= 0 {
		raw = raw[:i]
	}
	ext := strings.ToLower(path.Ext(raw))
	return len(ext) > 1 && len(ext) <= 6 && !pageExts[ext] && !strings.ContainsAny(ext, "/:")
}

var titleRe = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)

// pageTitle reads what a page calls itself, from its first 64 KB.
func pageTitle(r io.Reader) string {
	b, _ := io.ReadAll(io.LimitReader(r, 64<<10))
	m := titleRe.FindSubmatch(b)
	if m == nil {
		return ""
	}
	t := strings.Join(strings.Fields(html.UnescapeString(string(bytes.TrimSpace(m[1])))), " ")
	if len(t) > 120 {
		t = t[:120] + "…"
	}
	return t
}

// pageErr explains a page that came instead of the file.
func pageErr(title string, fromBrowser bool) string {
	said := ""
	if title != "" {
		said = ` (the page says "` + title + `")`
	}
	if fromBrowser {
		return "the site sent a web page instead of the file" + said + ", even with your browser's cookies. File hosts often let a link work only once, or one download at a time: start it again in the browser, and let the Glutton extension take it before the browser does"
	}
	return "the site sent a web page instead of the file" + said + ". File hosts (Katfile, Rapidgator and the like) only hand the file to the browser that waited for it: start the download in your browser with the Glutton extension installed, and it brings the download to Glutton with your browser's cookies"
}

// fromBrowser: the download came with a browser's cookies (the extension, or
// a pasted cURL command).
func (d *Download) fromBrowser() bool {
	for k := range d.opts.Headers {
		if strings.EqualFold(k, "Cookie") {
			return true
		}
	}
	return false
}
