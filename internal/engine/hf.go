package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// Hugging Face: models, datasets and spaces.
//
// A repository's page (or one of its folders) lists its files through the
// Hub's API, with each big file's SHA-256, so Glutton can offer them to pick
// and check every one when it's done. A file's page (/blob/) becomes its
// download (/resolve/). Gated and private repositories need the person's
// access token: from Settings, HF_TOKEN, or the one huggingface-cli saved
// when they logged in. It is sent only to the Hub itself, never to the
// storage servers the Hub redirects downloads to.

// HFRef is a place on the Hub.
type HFRef struct {
	Host string `json:"host"`
	Kind string `json:"kind"` // model | dataset | space
	Repo string `json:"repo"` // owner/name (or a bare name, for a few old models)
	Rev  string `json:"rev"`  // branch, tag or commit; "main" when not given
	Path string `json:"path"` // folder or file inside the repository
	File bool   `json:"file"` // Path is a file (a /blob/ or /resolve/ link)
}

// HFFile is one file in a listing.
type HFFile struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256,omitempty"` // big (LFS/Xet) files only
}

var hfHosts = map[string]bool{"huggingface.co": true, "www.huggingface.co": true, "hf.co": true, "hf-mirror.com": true}

// hfTokenHosts get the token: Hugging Face itself, never a mirror.
var hfTokenHosts = map[string]bool{"huggingface.co": true, "www.huggingface.co": true, "hf.co": true}

// Words that start a Hub page that isn't a repository.
var hfNotRepo = map[string]bool{"api": true, "docs": true, "blog": true, "pricing": true, "login": true, "join": true,
	"settings": true, "organizations": true, "collections": true, "papers": true, "learn": true, "tasks": true,
	"posts": true, "chat": true, "enterprise": true, "search": true, "new": true, "notifications": true,
	"models": true, "datasets": true, "spaces": true, "privacy": true, "terms-of-service": true,
	"inference-endpoints": true, "inference": true, "storage": true, "changelog": true, "welcome": true}

var hfRepoPart = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,95}$`)

// ParseHF reads a Hugging Face address. ok is false for anything else,
// including the Hub's own pages (docs, pricing, ...).
func ParseHF(raw string) (HFRef, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || (!hfHosts[strings.ToLower(u.Hostname())] && !hfTestHost(u)) {
		return HFRef{}, false
	}
	var segs []string
	for _, s := range strings.Split(strings.Trim(u.EscapedPath(), "/"), "/") {
		d, err := url.PathUnescape(s)
		if err != nil {
			return HFRef{}, false
		}
		segs = append(segs, d)
	}
	ref := HFRef{Host: strings.ToLower(u.Hostname()), Kind: "model", Rev: "main"}
	if len(segs) > 0 && (segs[0] == "datasets" || segs[0] == "spaces") {
		ref.Kind = strings.TrimSuffix(segs[0], "s")
		segs = segs[1:]
	}
	if len(segs) == 0 || segs[0] == "" || (ref.Kind == "model" && hfNotRepo[segs[0]]) || !hfRepoPart.MatchString(segs[0]) {
		return HFRef{}, false
	}
	// owner/name, unless the second part is already /tree, /blob or /resolve
	// (a few old models have no owner: gpt2, bert-base-uncased).
	n := 1
	if len(segs) > 1 && !isHFVerb(segs[1]) {
		if !hfRepoPart.MatchString(segs[1]) {
			return HFRef{}, false
		}
		n = 2
	} else if len(segs) == 1 && ref.Kind == "model" {
		return HFRef{}, false // one word on its own is a page more often than a model
	}
	if ref.Kind != "model" && n != 2 {
		return HFRef{}, false
	}
	ref.Repo = strings.Join(segs[:n], "/")
	rest := segs[n:]
	if len(rest) == 0 {
		return ref, true
	}
	if !isHFVerb(rest[0]) {
		return HFRef{}, false // /discussions, /commits, /settings, ...
	}
	if len(rest) < 2 || rest[1] == "" {
		return HFRef{}, false
	}
	ref.Rev = rest[1]
	ref.Path = strings.Join(rest[2:], "/")
	ref.File = rest[0] != "tree"
	if ref.File && ref.Path == "" {
		return HFRef{}, false
	}
	return ref, true
}

func hfTestHost(u *url.URL) bool {
	e := hfEndpoint()
	return e != "" && e == u.Scheme+"://"+u.Host
}

func isHFVerb(s string) bool { return s == "tree" || s == "blob" || s == "resolve" }

func (r HFRef) prefix() string {
	switch r.Kind {
	case "dataset":
		return "/datasets/"
	case "space":
		return "/spaces/"
	}
	return "/"
}

func escapeHFPath(p string) string {
	parts := strings.Split(p, "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return strings.Join(parts, "/")
}

// hfTestBase stands in for https://huggingface.co (tests only).
var hfTestBase string

// hfEndpoint is where to ask instead of the address given: HF_ENDPOINT, as
// Hugging Face's own tools read it (a mirror such as https://hf-mirror.com).
func hfEndpoint() string {
	if hfTestBase != "" {
		return hfTestBase
	}
	e := strings.TrimRight(strings.TrimSpace(os.Getenv("HF_ENDPOINT")), "/")
	if u, err := url.Parse(e); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.Path != "" {
		return ""
	}
	return e
}

func (r HFRef) base() string {
	if e := hfEndpoint(); e != "" {
		return e
	}
	return "https://" + r.Host
}

// ResolveURL is the download address of a file in the repository.
func (r HFRef) ResolveURL(file string) string {
	return r.base() + r.prefix() + r.Repo + "/resolve/" + url.PathEscape(r.Rev) + "/" + escapeHFPath(file)
}

// Name is how the repository is called in a folder name: its own name.
func (r HFRef) Name() string { return path.Base(r.Repo) }

func (r HFRef) treeURL() string {
	u := r.base() + "/api/" + r.Kind + "s/" + r.Repo + "/tree/" + url.PathEscape(r.Rev)
	if r.Path != "" && !r.File {
		u += "/" + escapeHFPath(r.Path)
	}
	return u + "?recursive=true"
}

// hfToken is the person's Hugging Face access token, if they have one.
func (m *Manager) hfToken() string {
	if t := strings.TrimSpace(m.Settings().HFToken); t != "" {
		return t
	}
	for _, k := range []string{"HF_TOKEN", "HUGGING_FACE_HUB_TOKEN"} {
		if t := strings.TrimSpace(os.Getenv(k)); t != "" {
			return t
		}
	}
	// huggingface-cli login keeps it here.
	var files []string
	if h := os.Getenv("HF_TOKEN_PATH"); h != "" {
		files = append(files, h)
	}
	if h := os.Getenv("HF_HOME"); h != "" {
		files = append(files, filepath.Join(h, "token"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		files = append(files, filepath.Join(home, ".cache", "huggingface", "token"))
	}
	for _, f := range files {
		if b, err := os.ReadFile(f); err == nil && len(b) < 512 {
			if t := strings.TrimSpace(string(b)); t != "" {
				return t
			}
		}
	}
	return ""
}

// hfAuth adds the token to a request bound for the Hub itself.
func (m *Manager) hfAuth(req *http.Request) {
	if hfTokenHosts[strings.ToLower(req.URL.Hostname())] && req.URL.Scheme == "https" && req.Header.Get("Authorization") == "" {
		if t := m.hfToken(); t != "" {
			req.Header.Set("Authorization", "Bearer "+t)
		}
	}
}

func (m *Manager) hfGet(ctx context.Context, u string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", m.Settings().UserAgent)
	req.Header.Set("Accept", "application/json")
	m.hfAuth(req)
	return m.client.Do(req)
}

func hfStatusErr(code int, ref HFRef, token bool) error {
	switch {
	case code == 401 || code == 403:
		if token {
			return fmt.Errorf("%s is gated or private, and your Hugging Face token can't open it: accept its terms on huggingface.co with that account, or use a token that can", ref.Repo)
		}
		return fmt.Errorf("%s is gated or private: accept its terms on huggingface.co, then add an access token in Settings › Browser & identity (or log in with huggingface-cli)", ref.Repo)
	case code == 404:
		if token {
			return fmt.Errorf("Hugging Face has no %s %s (or no %q in it)", ref.Kind, ref.Repo, ref.Rev)
		}
		return fmt.Errorf("Hugging Face has no %s %s; if it's private, add an access token in Settings › Browser & identity", ref.Kind, ref.Repo)
	}
	return errors.New(friendlyStatus(code))
}

// HFMaxFiles caps a listing (some datasets hold millions of files).
const HFMaxFiles = 20000

// HFList lists the files of a repository, or of one folder in it.
func (m *Manager) HFList(ctx context.Context, raw string) (HFRef, []HFFile, error) {
	ref, ok := ParseHF(raw)
	if !ok {
		return ref, nil, errors.New("that isn't a Hugging Face model, dataset or space")
	}
	var out []HFFile
	next := ref.treeURL()
	for pages := 0; next != "" && pages < 200; pages++ {
		resp, err := m.hfGet(ctx, next)
		if err != nil {
			return ref, nil, fmt.Errorf("couldn't reach Hugging Face: %s", cleanNetErr(err))
		}
		if resp.StatusCode != 200 {
			resp.Body.Close()
			return ref, nil, hfStatusErr(resp.StatusCode, ref, m.hfToken() != "")
		}
		var page []struct {
			Type string `json:"type"`
			Path string `json:"path"`
			Size int64  `json:"size"`
			LFS  *struct {
				OID  string `json:"oid"`
				Size int64  `json:"size"`
			} `json:"lfs"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(&page)
		link := resp.Header.Get("Link")
		resp.Body.Close()
		if err != nil {
			return ref, nil, errors.New("Hugging Face sent a file list Glutton couldn't read")
		}
		for _, e := range page {
			if e.Type != "file" || e.Path == "" {
				continue
			}
			f := HFFile{Path: e.Path, Size: e.Size}
			if e.LFS != nil {
				if e.LFS.Size > 0 {
					f.Size = e.LFS.Size
				}
				if isSHA256(e.LFS.OID) {
					f.SHA256 = strings.ToLower(e.LFS.OID)
				}
			}
			if ref.File && f.Path != ref.Path {
				continue
			}
			out = append(out, f)
			if len(out) >= HFMaxFiles {
				return ref, out, nil
			}
		}
		next = nextLink(link, next)
	}
	if ref.File && len(out) == 0 {
		return ref, nil, fmt.Errorf("%s has no file %s", ref.Repo, ref.Path)
	}
	return ref, out, nil
}

// isSHA256 says whether s is 64 hex digits.
func isSHA256(s string) bool { return len(s) == 64 && isHex(s) }

// nextLink reads `<url>; rel="next"` from a Link header; only a page on the
// same host is followed.
func nextLink(h, cur string) string {
	for _, part := range strings.Split(h, ",") {
		part = strings.TrimSpace(part)
		if !strings.Contains(part, `rel="next"`) {
			continue
		}
		i, j := strings.Index(part, "<"), strings.Index(part, ">")
		if i < 0 || j <= i {
			continue
		}
		nu, err := url.Parse(part[i+1 : j])
		cu, err2 := url.Parse(cur)
		if err != nil || err2 != nil {
			return ""
		}
		nu = cu.ResolveReference(nu)
		if nu.Host != cu.Host || nu.Scheme != cu.Scheme {
			return ""
		}
		return nu.String()
	}
	return ""
}

// hfFileSum finds the SHA-256 of a file linked directly, for checking it.
func (m *Manager) hfFileSum(ctx context.Context, raw string) string {
	ref, ok := ParseHF(raw)
	if !ok || !ref.File {
		return ""
	}
	dir := ref
	dir.File, dir.Path = false, path.Dir(ref.Path)
	if dir.Path == "." {
		dir.Path = ""
	}
	next := strings.Replace(dir.treeURL(), "?recursive=true", "", 1)
	for pages := 0; next != "" && pages < 50; pages++ {
		resp, err := m.hfGet(ctx, next)
		if err != nil {
			return ""
		}
		var page []struct {
			Path string `json:"path"`
			LFS  *struct {
				OID string `json:"oid"`
			} `json:"lfs"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&page)
		link := resp.Header.Get("Link")
		resp.Body.Close()
		if resp.StatusCode != 200 || err != nil {
			return ""
		}
		for _, e := range page {
			if e.Path == ref.Path {
				if e.LFS != nil && isSHA256(e.LFS.OID) {
					return "sha256:" + strings.ToLower(e.LFS.OID)
				}
				return "" // a small file: the Hub keeps only a git hash for it
			}
		}
		next = nextLink(link, next)
	}
	return ""
}

// hfDownloadURL turns a file's page into its download; anything else is
// returned as it is.
func hfDownloadURL(raw string) string {
	ref, ok := ParseHF(raw)
	if !ok || !ref.File {
		return raw
	}
	u, _ := url.Parse(raw)
	if !strings.Contains(u.EscapedPath(), "/blob/") {
		return raw
	}
	out := ref.ResolveURL(ref.Path)
	if q := u.Query(); len(q) > 0 {
		out += "?" + u.RawQuery
	}
	return out
}

// HFPick says which files of a repository to download.
type HFPick struct {
	URL   string   `json:"url"` // the repository (or folder) address
	Paths []string `json:"paths"`
	Sums  []string `json:"sums,omitempty"` // SHA-256 per path, "" when unknown
}

// AddHF adds one download per picked file, each in a folder named after the
// repository, keeping the repository's own folders.
func (m *Manager) AddHF(o Options, p HFPick) ([]*Download, []error) {
	ref, ok := ParseHF(p.URL)
	if !ok {
		return nil, []error{errors.New("that isn't a Hugging Face model, dataset or space")}
	}
	base := o.Dir
	if base == "" {
		base = m.Settings().DownloadDir
	}
	var ds []*Download
	var errs []error
	for i, fp := range p.Paths {
		dir, name, ok := HFPlace(base, ref, fp)
		if !ok {
			errs = append(errs, fmt.Errorf("%q isn't a usable file name", fp))
			continue
		}
		oo := o
		oo.URLs = []string{ref.ResolveURL(fp)}
		oo.Dir, oo.Filename = dir, name
		oo.Checksum, oo.SumSource = "", ""
		if i < len(p.Sums) && isSHA256(p.Sums[i]) {
			oo.Checksum, oo.SumSource = "sha256:"+strings.ToLower(p.Sums[i]), "Hugging Face"
		}
		d, err := m.Add(oo)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		ds = append(ds, d)
	}
	return ds, errs
}

// HFPlace is where a repository's file goes under base: in a folder named
// after the repository, in the repository's own folders.
func HFPlace(base string, ref HFRef, file string) (dir, name string, ok bool) {
	parts := hfSafeParts(file)
	if len(parts) == 0 {
		return "", "", false
	}
	root := filepath.Join(base, sanitizeFilename(ref.Name()))
	return filepath.Join(append([]string{root}, parts[:len(parts)-1]...)...), parts[len(parts)-1], true
}

// HFMatch says whether a file's path matches a pattern from the command
// line: the whole path or just the name (*.safetensors, config.json), or a
// folder (onnx/).
func HFMatch(pattern, file string) bool {
	if pattern == "*" || pattern == "**" {
		return true
	}
	if strings.HasSuffix(pattern, "/") {
		return strings.HasPrefix(file, pattern)
	}
	if ok, _ := path.Match(pattern, file); ok {
		return true
	}
	ok, _ := path.Match(pattern, path.Base(file))
	return ok
}

// hfSafeParts splits a path from the Hub into folder and file names that are
// safe to create: no way out of the download folder, nothing Windows refuses.
func hfSafeParts(p string) []string {
	var out []string
	for _, s := range strings.Split(strings.ReplaceAll(p, "\\", "/"), "/") {
		if s == "" || s == "." || s == ".." {
			continue
		}
		out = append(out, sanitizeFilename(s))
	}
	return out
}
