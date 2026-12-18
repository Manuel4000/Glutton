// Package server exposes the engine over a small local HTTP API and serves the UI.
package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Manuel4000/Glutton/internal/engine"
)

//go:embed ui/index.html
var indexHTML string

//go:embed ui/mascot.jpg ui/icon.png ui/favicon.png
var assets embed.FS

// Icon is Glutton's 192-pixel app icon.
func Icon() []byte { b, _ := assets.ReadFile("ui/icon.png"); return b }

// About is what Settings › About Glutton shows.
type About struct {
	Version string   `json:"version"`
	Folders []Folder `json:"folders"`
}

// Folder is one place Glutton keeps files.
type Folder struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// LoadToken returns the persistent API token, creating it on first use.
func LoadToken(dataDir string) string {
	p := filepath.Join(dataDir, "token")
	if b, err := os.ReadFile(p); err == nil && len(strings.TrimSpace(string(b))) >= 16 {
		return strings.TrimSpace(string(b))
	}
	b := make([]byte, 16)
	rand.Read(b)
	t := hex.EncodeToString(b)
	os.MkdirAll(dataDir, 0o755)
	os.WriteFile(p, []byte(t), 0o600)
	return t
}

type Server struct {
	mgr      *engine.Manager
	token    string
	loopback bool
	port     string
	mux      *http.ServeMux
	pages    atomic.Int32 // Glutton pages open right now (for quitting when the window closes)
	About    About
}

// Pages reports how many Glutton pages are open.
func (s *Server) Pages() int { return int(s.pages.Load()) }

func New(mgr *engine.Manager, dataDir, listen string) *Server {
	host, port, _ := net.SplitHostPort(listen)
	ip := net.ParseIP(host)
	s := &Server{mgr: mgr, token: LoadToken(dataDir), port: port,
		loopback: host == "localhost" || (ip != nil && ip.IsLoopback())}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.index)
	mux.HandleFunc("GET /assets/{name}", func(w http.ResponseWriter, r *http.Request) {
		b, err := assets.ReadFile("ui/" + r.PathValue("name"))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if strings.HasSuffix(r.PathValue("name"), ".jpg") {
			w.Header().Set("Content-Type", "image/jpeg")
		} else {
			w.Header().Set("Content-Type", "image/png")
		}
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.Write(b)
	})
	mux.HandleFunc("GET /api/ping", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("glutton")) })
	mux.HandleFunc("GET /api/downloads", s.auth(s.list))
	mux.HandleFunc("POST /api/downloads", s.auth(s.add))
	mux.HandleFunc("GET /api/downloads/{id}", s.auth(s.get))
	mux.HandleFunc("GET /api/downloads/{id}/report", s.auth(func(w http.ResponseWriter, r *http.Request) {
		d := s.mgr.Get(r.PathValue("id"))
		if d == nil {
			writeJSON(w, 404, map[string]string{"error": "not found"})
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write([]byte(d.Report(s.About.Version)))
	}))
	mux.HandleFunc("DELETE /api/downloads/{id}", s.auth(s.remove))
	mux.HandleFunc("POST /api/downloads/{id}/link", s.auth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			URL string `json:"url"`
		}
		json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req)
		if err := s.mgr.Relink(r.PathValue("id"), req.URL); err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("POST /api/downloads/{id}/{action}", s.auth(s.action))
	mux.HandleFunc("POST /api/all/{action}", s.auth(s.allAction))
	mux.HandleFunc("GET /api/settings", s.auth(s.getSettings))
	mux.HandleFunc("PUT /api/settings", s.auth(s.putSettings))
	mux.HandleFunc("POST /api/parse", s.auth(s.parse))
	mux.HandleFunc("GET /api/events", s.auth(s.events))
	mux.HandleFunc("POST /api/downloads/{id}/files", s.auth(s.setFiles))
	mux.HandleFunc("GET /api/zip", s.auth(s.zipList))
	mux.HandleFunc("POST /api/grab", s.auth(s.grab))
	mux.HandleFunc("GET /api/hf", s.auth(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()
		ref, files, err := s.mgr.HFList(ctx, r.URL.Query().Get("url"))
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ref": ref, "files": files, "capped": len(files) >= engine.HFMaxFiles})
	}))
	mux.HandleFunc("GET /api/video", s.auth(s.videoInfo))
	mux.HandleFunc("GET /api/tools", s.auth(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, s.mgr.Tools()) }))
	mux.HandleFunc("POST /api/tools/fetch", s.auth(s.fetchTools))
	mux.HandleFunc("GET /api/about", s.auth(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, s.About) }))
	mux.HandleFunc("GET /api/networks", s.auth(func(w http.ResponseWriter, r *http.Request) {
		nets := engine.Networks(s.mgr.Settings().Networks)
		hasDefault := false
		for _, n := range nets {
			hasDefault = hasDefault || n.Default
		}
		// No listed network carries the default route: it goes through a VPN or tunnel.
		writeJSON(w, 200, map[string]any{"networks": nets, "vpn": len(nets) > 0 && !hasDefault})
	}))
	mux.HandleFunc("POST /api/networks/test", s.auth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Name string `json:"name"`
		}
		json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&req)
		took, err := engine.TestNetwork(r.Context(), req.Name)
		if err != nil {
			writeJSON(w, 200, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]int64{"ms": took.Milliseconds()})
	}))
	mux.HandleFunc("POST /api/folders/open", s.auth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Name string `json:"name"`
		}
		json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&req)
		dir := "" // only Glutton's own folders, never a path from the page
		for _, f := range s.About.Folders {
			if f.Name == req.Name {
				dir = f.Path
			}
		}
		if dir == "" {
			writeJSON(w, 404, map[string]string{"error": "unknown folder"})
			return
		}
		os.MkdirAll(dir, 0o755)
		if err := openPath(dir, false); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("GET /api/tools/check", s.auth(func(w http.ResponseWriter, r *http.Request) {
		checks, last := s.mgr.CheckTools(r.Context())
		writeJSON(w, 200, map[string]any{"checks": checks, "lastError": last, "os": runtime.GOOS + "/" + runtime.GOARCH})
	}))
	mux.HandleFunc("GET /api/tools/updates", s.auth(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
		defer cancel()
		tools, at := s.mgr.ToolUpdates(ctx, r.URL.Query().Get("force") == "1")
		writeJSON(w, 200, map[string]any{"tools": tools, "checkedAt": at})
	}))
	mux.HandleFunc("GET /api/learned", s.auth(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, s.mgr.LearnedSites())
	}))
	mux.HandleFunc("POST /api/learned/forget", s.auth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Host string `json:"host"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil || req.Host == "" {
			writeJSON(w, 400, map[string]string{"error": "which site?"})
			return
		}
		s.mgr.ForgetHost(req.Host)
		writeJSON(w, 200, s.mgr.LearnedSites())
	}))
	mux.HandleFunc("GET /api/thumb", s.auth(s.thumb))
	mux.HandleFunc("GET /stream/{id}", s.auth(s.stream))
	mux.HandleFunc("GET /play/{id}", s.auth(s.play))
	s.mux = mux
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Glutton", "1")
	// DNS-rebinding guard: when bound to loopback, only accept loopback Host names.
	if s.loopback {
		h, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			h = r.Host
		}
		if ip := net.ParseIP(strings.Trim(h, "[]")); !(h == "localhost" || (ip != nil && ip.IsLoopback())) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
	}
	// CORS only for browser extensions (they still need the token).
	if o := r.Header.Get("Origin"); strings.HasPrefix(o, "chrome-extension://") || strings.HasPrefix(o, "moz-extension://") {
		w.Header().Set("Access-Control-Allow-Origin", o)
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-Glutton-Token")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) auth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		t := r.Header.Get("X-Glutton-Token")
		if t == "" {
			t = r.URL.Query().Get("token")
		}
		if subtle.ConstantTimeCompare([]byte(t), []byte(s.token)) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing or wrong token"})
			return
		}
		h(w, r)
	}
}

func (s *Server) index(w http.ResponseWriter, r *http.Request) {
	// The token is embedded only for local, same-machine requests; a remote
	// browser must enter it. Cross-origin pages cannot read this response.
	tok := ""
	if ip, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		if p := net.ParseIP(ip); p != nil && p.IsLoopback() {
			tok = s.token
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; img-src 'self' data:; frame-ancestors 'none'")
	w.Write([]byte(strings.Replace(indexHTML, "__GLUTTON_TOKEN__", tok, 1)))
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	views, st := s.mgr.Views(false)
	writeJSON(w, 200, map[string]any{"downloads": views, "stats": st})
}

func (s *Server) get(w http.ResponseWriter, r *http.Request) {
	d := s.mgr.Get(r.PathValue("id"))
	if d == nil {
		writeJSON(w, 404, map[string]string{"error": "not found"})
		return
	}
	writeJSON(w, 200, d.View(true))
}

type addReq struct {
	engine.Options
	Text  string         `json:"text"`  // free text: links (one per line) or a curl command
	Limit string         `json:"limit"` // "5M"
	HF    *engine.HFPick `json:"hf"`    // files picked from a Hugging Face repository
}

func (s *Server) add(w http.ResponseWriter, r *http.Request) {
	var req addReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]string{"error": "bad request"})
		return
	}
	if req.Limit != "" {
		rate, err := engine.ParseRate(req.Limit)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		req.RateLimit = rate
	}
	if req.HF != nil {
		ds, errs := s.mgr.AddHF(req.Options, *req.HF)
		ids, msgs := []string{}, []string{}
		for _, d := range ds {
			ids = append(ids, d.ID)
		}
		for _, e := range errs {
			msgs = append(msgs, e.Error())
		}
		code := 200
		if len(ids) == 0 {
			code = 400
		}
		writeJSON(w, code, map[string]any{"ids": ids, "errors": msgs})
		return
	}
	// Build jobs: a curl command is one job; plain text is one job per link.
	var jobs [][]string
	switch {
	case strings.TrimSpace(req.Text) != "" && engine.LooksLikeCurl(req.Text):
		jobs = append(jobs, append([]string{req.Text}, req.URLs...))
	case strings.TrimSpace(req.Text) != "":
		for _, l := range ExtractLinks(req.Text) {
			jobs = append(jobs, append([]string{l}, req.URLs...))
		}
		if len(jobs) == 1 {
			// a single link: extra URLs are mirrors
		} else if len(req.URLs) > 0 {
			for i := range jobs {
				jobs[i] = jobs[i][:1]
			}
		}
	case req.Torrent != "":
		jobs = append(jobs, nil)
	default:
		jobs = append(jobs, req.URLs)
	}
	if len(jobs) == 0 {
		writeJSON(w, 400, map[string]string{"error": "no links found"})
		return
	}
	var ids []string
	var errs []string
	for _, urls := range jobs {
		o := req.Options
		o.URLs = urls
		if len(jobs) > 1 {
			o.Filename = ""
		}
		d, err := s.mgr.Add(o)
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		ids = append(ids, d.ID)
	}
	code := 200
	if len(ids) == 0 {
		code = 400
	}
	writeJSON(w, code, map[string]any{"ids": ids, "errors": errs})
}

// ExtractLinks pulls http(s) links out of arbitrary pasted text.
func ExtractLinks(text string) []string {
	var out []string
	seen := map[string]bool{}
	for _, f := range strings.FieldsFunc(text, func(r rune) bool {
		return r == ' ' || r == '\n' || r == '\r' || r == '\t' || r == '"' || r == '\'' || r == '<' || r == '>' || r == ','
	}) {
		i := strings.Index(f, "http://")
		for _, pre := range []string{"https://", "magnet:?"} {
			if j := strings.Index(f, pre); j >= 0 && (i < 0 || j < i) {
				i = j
			}
		}
		if i < 0 {
			continue
		}
		l := strings.TrimRight(f[i:], ").;")
		if strings.Count(l, "[") < strings.Count(l, "]") {
			l = strings.TrimRight(l, "]")
		}
		for _, x := range engine.ExpandPattern(l) {
			if !seen[x] {
				seen[x] = true
				out = append(out, x)
			}
		}
	}
	return out
}

func (s *Server) parse(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Text string `json:"text"`
	}
	json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&req)
	if engine.LooksLikeCurl(req.Text) {
		cr, err := engine.ParseCurl(req.Text)
		if err != nil {
			writeJSON(w, 200, map[string]any{"kind": "curl", "error": err.Error()})
			return
		}
		names := []string{}
		for k := range cr.Headers {
			names = append(names, k)
		}
		writeJSON(w, 200, map[string]any{"kind": "curl", "links": []string{cr.URL}, "headers": names, "warning": cr.Warning})
		return
	}
	links := ExtractLinks(req.Text)
	out := map[string]any{"kind": "links", "links": links}
	if len(links) == 1 {
		if ref, ok := engine.ParseHF(links[0]); ok {
			out["hf"] = ref
		}
		if site := engine.VideoSite(links[0]); site != "" {
			kind := "video"
			if engine.IsPlaylistPage(links[0]) {
				kind = "playlist"
			} else if site == "YouTube" && strings.Contains(links[0], "list=") {
				kind = "video+list"
			}
			out["video"] = map[string]string{"site": site, "kind": kind}
		}
	}
	videos := 0
	for _, l := range links {
		if engine.VideoSite(l) != "" {
			videos++
		}
	}
	out["videos"] = videos
	writeJSON(w, 200, out)
}

func (s *Server) remove(w http.ResponseWriter, r *http.Request) {
	err := s.mgr.Remove(r.PathValue("id"), r.URL.Query().Get("deleteFile") == "1")
	if err != nil {
		writeJSON(w, 404, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) action(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var err error
	switch r.PathValue("action") {
	case "pause":
		err = s.mgr.Pause(id)
	case "resume", "retry":
		err = s.mgr.Resume(id)
	case "restart":
		err = s.mgr.Restart(id)
	case "extract":
		err = s.mgr.Extract(id)
	case "up":
		s.mgr.Move(id, -1)
	case "down":
		s.mgr.Move(id, 1)
	case "open", "reveal":
		d := s.mgr.Get(id)
		if d == nil {
			err = fmt.Errorf("not found")
			break
		}
		v := d.View(false)
		target := v.Path
		if r.PathValue("action") == "open" && v.Status == engine.StatusDone {
			err = openPath(target, false)
		} else {
			if v.Status != engine.StatusDone {
				target = v.Path + ".part"
				if _, e := os.Stat(target); e != nil {
					target = v.Dir
				}
			}
			err = openPath(target, true)
		}
	default:
		err = fmt.Errorf("unknown action")
	}
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) allAction(w http.ResponseWriter, r *http.Request) {
	switch r.PathValue("action") {
	case "pause":
		s.mgr.PauseAll()
	case "resume":
		s.mgr.ResumeAll()
	case "clear":
		s.mgr.ClearFinished()
	case "forget-hosts":
		s.mgr.ForgetHosts()
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func openPath(p string, reveal bool) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		if reveal {
			cmd = exec.Command("explorer", "/select,", p)
		} else {
			cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", p)
		}
	case "darwin":
		if reveal {
			cmd = exec.Command("open", "-R", p)
		} else {
			cmd = exec.Command("open", p)
		}
	default:
		if reveal {
			if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
				p = filepath.Dir(p)
			}
		}
		cmd = exec.Command("xdg-open", p)
	}
	return cmd.Start()
}

func (s *Server) getSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.mgr.Settings())
}

func (s *Server) putSettings(w http.ResponseWriter, r *http.Request) {
	st := s.mgr.Settings()
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&st); err != nil {
		writeJSON(w, 400, map[string]string{"error": "bad settings"})
		return
	}
	if _, err := engine.ParseProxy(st.Proxy); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	s.mgr.UpdateSettings(st)
	writeJSON(w, 200, s.mgr.Settings())
}

// events streams the full state twice a second (Server-Sent Events).
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", 500)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	s.pages.Add(1)
	defer s.pages.Add(-1)
	focus := r.URL.Query().Get("focus")
	// delta=1: send the order of the list and only the downloads that changed
	// since the last message on this connection, not the whole list each time
	// (a long list of finished downloads would otherwise be resent twice a
	// second while nothing happens).
	delta := r.URL.Query().Get("delta") == "1"
	sent := map[string]string{}
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	for {
		views, st := s.mgr.Views(false)
		var detail *engine.View
		if focus != "" {
			if d := s.mgr.Get(focus); d != nil {
				v := d.View(true)
				detail = &v
			}
		}
		var msg any = map[string]any{"downloads": views, "stats": st, "detail": detail}
		if delta {
			order := make([]string, len(views))
			changed := []json.RawMessage{}
			seen := make(map[string]bool, len(views))
			for i, v := range views {
				order[i], seen[v.ID] = v.ID, true
				vb, _ := json.Marshal(v)
				if sent[v.ID] != string(vb) {
					sent[v.ID] = string(vb)
					changed = append(changed, vb)
				}
			}
			for id := range sent {
				if !seen[id] {
					delete(sent, id)
				}
			}
			msg = map[string]any{"order": order, "changed": changed, "stats": st, "detail": detail}
		}
		b, _ := json.Marshal(msg)
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
			return
		}
		fl.Flush()
		select {
		case <-r.Context().Done():
			return
		case <-t.C:
		}
	}
}

func (s *Server) setFiles(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Files []int `json:"files"`
		All   bool  `json:"all"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]string{"error": "bad request"})
		return
	}
	files := req.Files
	if req.All {
		files = nil
	} else if files == nil {
		files = []int{}
	}
	if err := s.mgr.SetTorrentFiles(r.PathValue("id"), files); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (s *Server) zipList(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	l, err := s.mgr.ListZip(ctx, r.URL.Query().Get("url"), nil)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, l)
}

func (s *Server) grab(w http.ResponseWriter, r *http.Request) {
	var req struct {
		URL string `json:"url"`
	}
	json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req)
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	links, title, err := s.mgr.Grab(ctx, strings.TrimSpace(req.URL))
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"title": title, "links": links})
}

// videoInfo describes a video page for the quality picker, or lists a playlist.
// Any web page will do: yt-dlp reads many sites, and finds videos on others.
func (s *Server) videoInfo(w http.ResponseWriter, r *http.Request) {
	u := strings.TrimSpace(r.URL.Query().Get("url"))
	if pu, err := url.Parse(u); err != nil || (pu.Scheme != "http" && pu.Scheme != "https") || pu.Host == "" {
		writeJSON(w, 400, map[string]string{"error": "that isn't a web address"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	playlist := r.URL.Query().Get("playlist") == "1" || engine.IsPlaylistPage(u)
	info, err := s.mgr.VideoPageInfo(ctx, u, playlist)
	if err != nil {
		code := 400
		if errors.Is(err, engine.ErrNeedsHelpers) {
			code = 424
		}
		writeJSON(w, code, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, info)
}

func (s *Server) fetchTools(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Names []string `json:"names"`
	}
	json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req)
	if err := s.mgr.FetchTools(req.Names); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// thumb relays a video thumbnail (the page may only load images from here): from
// YouTube's image hosts, or exactly an address yt-dlp reported.
func (s *Server) thumb(w http.ResponseWriter, r *http.Request) {
	u, err := url.Parse(r.URL.Query().Get("u"))
	if err != nil || u.Scheme != "https" {
		http.Error(w, "bad image address", 400)
		return
	}
	h := strings.ToLower(u.Hostname())
	if !(h == "i.ytimg.com" || strings.HasSuffix(h, ".ytimg.com") || strings.HasSuffix(h, ".ggpht.com") || strings.HasSuffix(h, ".googleusercontent.com") || engine.ThumbAllowed(r.URL.Query().Get("u"))) {
		http.Error(w, "not a video thumbnail", 400)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	resp, err := s.mgr.HTTPClient().Do(req)
	if err != nil {
		http.Error(w, "couldn't fetch the image", 502)
		return
	}
	defer resp.Body.Close()
	ct := resp.Header.Get("Content-Type")
	if resp.StatusCode != 200 || !strings.HasPrefix(ct, "image/") {
		http.Error(w, "couldn't fetch the image", 502)
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "private, max-age=86400")
	io.Copy(w, io.LimitReader(resp.Body, 4<<20))
}

// stream serves a download while it is still downloading (seeking reprioritises it).
func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	file := -1
	if f := r.URL.Query().Get("file"); f != "" {
		file, _ = strconv.Atoi(f)
	}
	st, err := s.mgr.Stream(r.PathValue("id"), file)
	if err != nil {
		http.Error(w, err.Error(), 404)
		return
	}
	rs, closeFn, err := st.Reader(r.Context())
	if err != nil {
		http.Error(w, err.Error(), 503)
		return
	}
	defer closeFn()
	w.Header().Set("Content-Type", st.Type)
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, st.Name, st.ModTime, sizedSeeker{rs, st.Size})
}

// sizedSeeker reports the final size to http.ServeContent even before it's all downloaded.
type sizedSeeker struct {
	io.ReadSeeker
	size int64
}

func (s sizedSeeker) Seek(off int64, whence int) (int64, error) {
	if whence == io.SeekEnd {
		return s.ReadSeeker.Seek(s.size+off, io.SeekStart)
	}
	return s.ReadSeeker.Seek(off, whence)
}

func (s *Server) play(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	file := -1
	if f := r.URL.Query().Get("file"); f != "" {
		file, _ = strconv.Atoi(f)
	}
	st, err := s.mgr.Stream(id, file)
	if err != nil {
		http.Error(w, err.Error(), 404)
		return
	}
	src := "/stream/" + id + "?" + r.URL.RawQuery
	tag := "video"
	if strings.HasPrefix(st.Type, "audio/") {
		tag = "audio"
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; media-src 'self'; style-src 'unsafe-inline'")
	fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>%s — Glutton</title>
<style>html,body{margin:0;height:100%%;background:#0b0f15;color:#e7ecf2;font:14px system-ui,sans-serif}main{height:100%%;display:grid;grid-template-rows:1fr auto}
%s{width:100%%;height:100%%;max-height:calc(100vh - 44px);background:#000;outline:none}footer{padding:12px 16px;display:flex;justify-content:space-between;gap:12px;color:#9aa6b5}footer b{color:#e7ecf2;font-weight:600}</style>
<main><%s src="%s" controls autoplay></%s><footer><span><b>%s</b> — playing while it downloads. Seeking ahead makes Glutton fetch that part first.</span><span>Doesn't play? Copy the address of this tab's stream into VLC.</span></footer></main>`,
		html.EscapeString(st.Name), tag, tag, html.EscapeString(src), tag, html.EscapeString(st.Name))
}
