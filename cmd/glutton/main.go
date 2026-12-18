// Glutton — a fast, adaptive download manager.
package main

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	neturl "net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Manuel4000/Glutton/internal/engine"
	"github.com/Manuel4000/Glutton/internal/server"
)

// version is set at release time with -ldflags "-X main.version=…".
var version = "2.10.0"

const usage = `Glutton %s — fast, adaptive downloads

  glutton                         open the Glutton app (its own window; closing it quits)
  glutton open [link]             same, and put a link in the box
  glutton <url> [options]         download in this terminal (http, magnet, .torrent, video pages)
  glutton add <url|curl> [...]    send links to the running app
  glutton peek <zip-url> [file...]  list a remote zip, or pull just some files out of it
  glutton grab <page-url>         list every downloadable file on a web page
  glutton hf <url> [pattern...]   list a Hugging Face model, dataset or space, or download the
                                  files that match ('*.safetensors' config.json onnx/)
  glutton serve [--listen addr] [--open]   run in the background without a window (headless OK)
  glutton token                   print the API token (for the browser extension)

Download options:
  -o, --output NAME        file name
  -d, --dir DIR            folder (default: ~/Downloads)
  -c, --connections N      max parallel connections (default: from mode)
      --init N             starting connections (default: learned per host, else 4)
  -m, --mirror URL         another source for the same file (repeatable)
      --checksum ALGO:HEX  verify when done (sha256:…, sha1:…, md5:…)
      --seq                sequential mode (play media while it downloads)
  -f, --quality Q          video pages: auto (default), best, 1080, 720, 480, 360, audio, mp3
                           (also makes Glutton look for a video on a page it doesn't know)
  -l, --limit RATE         speed limit, e.g. 5M or 800K
      --proxy URL          http://host:port, socks5://host:port, or "direct" (this run only)
  -H, --header "K: V"      extra request header (repeatable)
      --curl "CMD"         paste a browser "Copy as cURL" command
      --static             classic fixed N-way split (for comparison)
      --json               print a JSON summary when done
  -q, --quiet              no progress bar
`

func main() {
	args := os.Args[1:]
	fixPath()
	if len(args) == 0 {
		runApp("127.0.0.1:7171", modeWindow, nil)
		return
	}
	attachConsole()
	switch args[0] {
	case "-h", "--help", "help":
		fmt.Printf(usage, version)
	case "-v", "--version", "version":
		fmt.Println("glutton", version)
	case "open":
		runApp("127.0.0.1:7171", modeWindow, args[1:])
	case "serve", "app":
		listen, mode := "127.0.0.1:7171", modeServer
		for i := 1; i < len(args); i++ {
			switch args[i] {
			case "--listen", "-l":
				if i+1 < len(args) {
					i++
					listen = args[i]
				}
			case "--open":
				mode = modeServerOpen
			}
		}
		runApp(listen, mode, nil)
	case "token":
		fmt.Println(server.LoadToken(dataDir()))
	case "add":
		if err := addRemote(args[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "glutton:", err)
			os.Exit(1)
		}
	case "get":
		os.Exit(runGet(args[1:]))
	case "peek":
		os.Exit(runPeek(args[1:]))
	case "grab":
		os.Exit(runGrab(args[1:]))
	case "hf":
		os.Exit(runHF(args[1:]))
	default:
		os.Exit(runGet(args))
	}
}

// fixPath: apps opened from the Mac Finder get a bare PATH, which hides Homebrew's ffmpeg and yt-dlp.
func fixPath() {
	if runtime.GOOS != "darwin" {
		return
	}
	path := os.Getenv("PATH")
	for _, d := range []string{"/opt/homebrew/bin", "/usr/local/bin"} {
		if !strings.Contains(":"+path+":", ":"+d+":") {
			path += ":" + d
		}
	}
	os.Setenv("PATH", path)
}

// ---------- app mode ----------

const (
	modeWindow     = iota // its own window; quits when the window closes
	modeServer            // background server, no window
	modeServerOpen        // background server that also opens a window
)

// logf writes to the terminal when there is one, and to glutton.log in the data folder.
var logOut io.Writer = os.Stdout

func logf(format string, a ...any) {
	fmt.Fprintf(logOut, time.Now().Format("2006-01-02 15:04:05 ")+format+"\n", a...)
}

func openLog() {
	dir := dirs().Logs
	os.MkdirAll(dir, 0o755)
	p := filepath.Join(dir, "glutton.log")
	if fi, err := os.Stat(p); err == nil && fi.Size() > 2<<20 {
		os.Rename(p, p+".old")
	}
	if f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
		if _, err := os.Stdout.Stat(); err == nil {
			logOut = io.MultiWriter(os.Stdout, f)
		} else {
			logOut = f
		}
	}
}

func runApp(listen string, mode int, links []string) {
	openLog()
	base := "http://" + displayAddr(listen)
	page := base + "/"
	if len(links) > 0 {
		page += "?magnet=" + neturl.QueryEscape(strings.Join(links, "\n"))
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		if isGlutton(listen) { // already running: just show it
			logf("Glutton is already running at %s", base)
			if mode != modeServer {
				if _, err := openAppWindow(page, dirs().Window); err != nil {
					openBrowser(page)
				}
			}
			return
		}
		logf("glutton: cannot listen on %s: %v", listen, err)
		fmt.Fprintln(os.Stderr, "glutton: cannot listen on", listen+":", err)
		os.Exit(1)
	}
	d := dirs()
	mgr := engine.NewManager(d.Data, true)
	mgr.SetFolders(d.Components, d.Logs)
	srv := server.New(mgr, d.Data, listen)
	srv.About = server.About{Version: version, Folders: []server.Folder{
		{Name: "Settings and download list", Path: d.Data}, {Name: "Video components", Path: d.Components},
		{Name: "Window cache", Path: d.Window}, {Name: "Logs", Path: d.Logs}}}
	go func() {
		if err := http.Serve(ln, srv); err != nil {
			logf("glutton: %v", err)
		}
	}()
	quit := make(chan string, 2)
	switch mode {
	case modeWindow:
		logf("Glutton %s started at %s", version, base)
		installDesktopEntry()
		win, err := openAppWindow(page, dirs().Window)
		if err != nil {
			logf("No app window (%v) — opening a browser tab instead", err)
			openBrowser(page)
		}
		go windowLife(win, quit, srv.Pages)
	case modeServerOpen:
		fmt.Printf("Glutton %s running at %s  (Ctrl+C to quit)\n", version, base)
		if _, err := openAppWindow(page, dirs().Window); err != nil {
			openBrowser(page)
		}
	default:
		fmt.Printf("Glutton %s running at %s  (Ctrl+C to quit)\n", version, base)
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() { <-sig; quit <- "asked to stop" }()
	why := <-quit
	logf("Quitting (%s) — saving progress", why)
	mgr.Shutdown()
	logf("Saved. Bye.")
}

func displayAddr(listen string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return listen
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

func isGlutton(listen string) bool {
	c := &http.Client{Timeout: 2 * time.Second}
	resp, err := c.Get("http://" + displayAddr(listen) + "/api/ping")
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.Header.Get("X-Glutton") != ""
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	_ = cmd.Start()
}

func addRemote(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: glutton add <url> [url…]")
	}
	listen := "127.0.0.1:7171"
	if !isGlutton(listen) {
		return fmt.Errorf("the Glutton app is not running (start it with: glutton)")
	}
	tok := server.LoadToken(dataDir())
	for _, u := range args {
		body, _ := json.Marshal(map[string]any{"urls": []string{u}})
		req, _ := http.NewRequest("POST", "http://"+listen+"/api/downloads", bytes.NewReader(body))
		req.Header.Set("X-Glutton-Token", tok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode >= 300 {
			return fmt.Errorf("app rejected %s (%s)", u, resp.Status)
		}
		fmt.Println("added", u)
	}
	return nil
}

// ---------- terminal download ----------

func runGet(args []string) int {
	var o engine.Options
	var urls []string
	jsonOut, quiet := false, false
	proxy, useProxy := "", false
	need := func(i *int) string {
		if *i+1 >= len(args) {
			fmt.Fprintf(os.Stderr, "glutton: %s needs a value\n", args[*i])
			os.Exit(2)
		}
		*i++
		return args[*i]
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if k, v, ok := strings.Cut(a, "="); ok && strings.HasPrefix(a, "--") {
			args = append(args[:i+1], append([]string{v}, args[i+1:]...)...)
			args[i] = k
			a = k
		}
		switch a {
		case "-o", "--output":
			o.Filename = need(&i)
		case "-d", "--dir":
			o.Dir = need(&i)
		case "-c", "--connections":
			o.MaxConns, _ = strconv.Atoi(need(&i))
		case "--init":
			o.InitConns, _ = strconv.Atoi(need(&i))
		case "-m", "--mirror":
			urls = append(urls, need(&i))
		case "--checksum", "--sha256":
			v := need(&i)
			if a == "--sha256" {
				v = "sha256:" + v
			}
			o.Checksum = v
		case "--seq", "--sequential":
			o.Sequential = true
		case "-f", "--quality":
			o.Quality = need(&i)
		case "--proxy":
			proxy, useProxy = need(&i), true
		case "-l", "--limit":
			r, err := engine.ParseRate(need(&i))
			if err != nil {
				fmt.Fprintln(os.Stderr, "glutton:", err)
				return 2
			}
			o.RateLimit = r
		case "-H", "--header":
			k, v, ok := strings.Cut(need(&i), ":")
			if ok {
				if o.Headers == nil {
					o.Headers = map[string]string{}
				}
				o.Headers[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
		case "--curl":
			urls = append([]string{need(&i)}, urls...)
		case "--static":
			o.Static = true
		case "--json":
			jsonOut = true
		case "-q", "--quiet":
			quiet = true
		default:
			if strings.HasPrefix(a, "-") {
				fmt.Fprintf(os.Stderr, "glutton: unknown option %s\n\n", a)
				fmt.Fprintf(os.Stderr, usage, version)
				return 2
			}
			if strings.HasSuffix(strings.ToLower(a), ".torrent") {
				if b, err := os.ReadFile(a); err == nil {
					o.Torrent = base64.StdEncoding.EncodeToString(b)
					continue
				}
			}
			urls = append([]string{a}, urls...)
		}
	}
	if len(urls) == 0 && o.Torrent == "" {
		fmt.Fprintf(os.Stderr, usage, version)
		return 2
	}
	if ref, ok := engine.ParseHF(urls[0]); ok && !ref.File && len(urls) == 1 {
		// A repository's page, not a file: say how to take its files.
		fmt.Fprintf(os.Stderr, "That's the Hugging Face %s %s. To download its files:\n  glutton hf %s '*'            everything\n  glutton hf %s '*.safetensors' config.json\n\n", ref.Kind, ref.Repo, urls[0], urls[0])
		return runHF([]string{urls[0]})
	}
	// Primary URL first: positional/curl arguments were prepended in order.
	o.URLs = urls

	mgr := engine.NewManager(dataDir(), false)
	mgr.SetFolders(dirs().Components, dirs().Logs)
	if useProxy {
		if err := mgr.UseProxy(proxy); err != nil {
			fmt.Fprintln(os.Stderr, "glutton:", err)
			return 2
		}
	}
	key := sha1.Sum([]byte(strings.Join(o.URLs, "\n") + "|" + o.Filename + "|" + o.Dir))
	resumeDir := filepath.Join(dataDir(), "resume")
	os.MkdirAll(resumeDir, 0o755)
	statePath := filepath.Join(resumeDir, hex.EncodeToString(key[:8])+".json")

	var d *engine.Download
	if !o.Static {
		if rd, ok := mgr.ImportState(statePath, o); ok {
			d = rd
			if !quiet {
				fmt.Fprintln(os.Stderr, "Resuming previous download…")
			}
		}
	}
	if d == nil {
		var err error
		d, err = mgr.Add(o)
		if err != nil {
			fmt.Fprintln(os.Stderr, "glutton:", err)
			return 1
		}
	}

	doneCh := make(chan struct{})
	mgr.SetOnDone(func(*engine.Download) {})
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP) // HUP: the terminal closed

	t := time.NewTicker(200 * time.Millisecond)
	saved := time.Now()
	defer t.Stop()
	start := time.Now()
	go func() {
		for {
			v := d.View(false)
			if v.Status == engine.StatusDone || v.Status == engine.StatusError {
				close(doneCh)
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()
	tty := !quiet && isTTY()
	for {
		select {
		case <-sig:
			mgr.Pause(d.ID)
			mgr.Settle(10 * time.Second) // the flush that makes the saved progress exact
			mgr.ExportState(d, statePath)
			fmt.Println("\nPaused. Run the same command again to resume.")
			return 130
		case <-doneCh:
			v := d.View(true)
			if tty {
				fmt.Print("\r\x1b[2K")
			}
			if v.Status == engine.StatusError {
				fmt.Fprintln(os.Stderr, "✗", v.Error)
				if startOver.MatchString(v.Error) {
					os.Remove(statePath) // the file itself is wrong: a rerun starts over
				} else {
					mgr.Settle(10 * time.Second)
					mgr.ExportState(d, statePath)
					fmt.Fprintln(os.Stderr, "  Run the same command again to pick up where it stopped.")
				}
				return 1
			}
			os.Remove(statePath)
			el := time.Since(start).Seconds()
			if jsonOut {
				out, _ := json.Marshal(map[string]any{"file": v.Path, "bytes": v.Size, "seconds": el,
					"mbps": float64(v.Size) / el / 1e6 * 8, "MBps": float64(v.Size) / el / (1 << 20),
					"peakConns": v.PeakConns, "steals": v.Steals, "evictions": v.Evictions, "verify": v.Verify, "history": mbList(v.History)})
				fmt.Println(string(out))
			} else if !quiet {
				extra := ""
				if v.Verify == "ok" {
					extra = ", checksum verified"
				}
				if v.Kind == "torrent" {
					fmt.Printf("✓ %s\n  %s in %s — %s/s average, up to %d peers, %s uploaded\n",
						v.Path, engine.HumanBytes(float64(v.Size)), fmtDur(el), engine.HumanBytes(float64(v.Size)/el),
						v.PeakConns, engine.HumanBytes(float64(v.Uploaded)))
				} else {
					fmt.Printf("✓ %s\n  %s in %s — %s/s average, peak %d connections, %d splits, %d reconnects%s\n",
						v.Path, engine.HumanBytes(float64(v.Size)), fmtDur(el), engine.HumanBytes(float64(v.Size)/el),
						v.PeakConns, v.Steals, v.Evictions, extra)
				}
			}
			return 0
		case <-t.C:
			if tty {
				fmt.Print("\r\x1b[2K" + progressLine(d.View(d.View(false).Kind == "torrent")))
			}
			if !o.Static && time.Since(saved) > 2*time.Second {
				saved = time.Now()
				mgr.ExportState(d, statePath) // a killed process or a crash resumes from here
			}
		}
	}
}

// startOver: errors after which resuming makes no sense (as the app's "Start over").
var startOver = regexp.MustCompile(`changed on the server|checksum|no longer offered`)

func isTTY() bool {
	fi, err := os.Stdout.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

func fmtDur(s float64) string {
	d := time.Duration(s * float64(time.Second))
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", s)
	}
	return d.Round(time.Second).String()
}

func progressLine(v engine.View) string {
	name := v.Filename
	if len([]rune(name)) > 28 {
		r := []rune(name)
		name = string(r[:12]) + "…" + string(r[len(r)-15:])
	}
	if v.Status == engine.StatusProbing || v.Status == engine.StatusQueued {
		return fmt.Sprintf("%-28s  connecting…", name)
	}
	const width = 30
	bar := make([]rune, width)
	if v.Map != "" {
		cells, _ := base64.StdEncoding.DecodeString(v.Map)
		for i := range bar {
			lo, hi := i*len(cells)/width, max((i+1)*len(cells)/width, i*len(cells)/width+1)
			sum := 0
			for _, c := range cells[lo:min(hi, len(cells))] {
				sum += int(min(c, 10))
			}
			f := float64(sum) / float64(10*(hi-lo))
			bar[i] = map[bool]rune{true: '█', false: '░'}[f > 0.95]
			if f > 0.25 && f <= 0.95 {
				bar[i] = '▒'
			}
		}
	} else if v.Size > 0 {
		// Piece map: each cell shows how much of its byte range is done.
		pending := make([]float64, width)
		cell := float64(v.Size) / width
		for _, s := range v.Segs {
			for c := int(float64(s.P) / cell); c < width && float64(c)*cell < float64(s.E); c++ {
				lo := max(float64(s.P), float64(c)*cell)
				hi := min(float64(s.E), float64(c+1)*cell)
				if hi > lo {
					pending[c] += (hi - lo) / cell
				}
			}
		}
		for i := range bar {
			switch f := 1 - pending[i]; {
			case f > 0.95:
				bar[i] = '█'
			case f > 0.6:
				bar[i] = '▓'
			case f > 0.25:
				bar[i] = '▒'
			default:
				bar[i] = '░'
			}
		}
	} else {
		for i := range bar {
			bar[i] = '░'
		}
	}
	pct := "  ?  "
	if v.Size > 0 {
		pct = fmt.Sprintf("%5.1f%%", float64(v.Done)*100/float64(v.Size))
	}
	eta := ""
	if v.ETA > 0 {
		eta = " ETA " + fmtDur(v.ETA)
	}
	unit := "conn"
	if v.Kind == "torrent" {
		unit = "peers"
		if v.Torrent != nil && v.Size <= 0 {
			return fmt.Sprintf("%-28s  %s — %d peers, %d known", name, v.Torrent.Phase, v.Torrent.Peers, v.Torrent.Known)
		}
	}
	return fmt.Sprintf("%-28s %s %s %9s/s  %2d %s%s", name, string(bar), pct,
		engine.HumanBytes(v.Speed), v.Conns, unit, eta)
}

func mbList(h []float64) []float64 {
	out := make([]float64, len(h))
	for i, x := range h {
		out[i] = float64(int(x/(1<<20)*10)) / 10
	}
	return out
}

func runPeek(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: glutton peek <zip-url> [file-inside ...]")
		return 2
	}
	mgr := engine.NewManager(dataDir(), false)
	mgr.SetFolders(dirs().Components, dirs().Logs)
	if len(args) == 1 {
		l, err := mgr.ListZip(context.Background(), args[0], nil)
		if err != nil {
			fmt.Fprintln(os.Stderr, "glutton:", err)
			return 1
		}
		for _, e := range l.Entries {
			if !e.Dir {
				fmt.Printf("%10s  %s\n", engine.HumanBytes(float64(e.Size)), e.Name)
			}
		}
		fmt.Printf("\n%d files in a %s archive, read with %d requests (%s)\n", len(l.Entries), engine.HumanBytes(float64(l.Size)), l.Requests, engine.HumanBytes(float64(l.Fetched)))
		return 0
	}
	d, err := mgr.Add(engine.Options{URLs: args[:1], ZipEntries: args[1:], Dir: "."})
	if err != nil {
		fmt.Fprintln(os.Stderr, "glutton:", err)
		return 1
	}
	for {
		v := d.View(true)
		if v.Status == engine.StatusDone || v.Status == engine.StatusError {
			for _, e := range v.Events {
				fmt.Println(" ", e.M)
			}
			if v.Status == engine.StatusError {
				fmt.Fprintln(os.Stderr, "✗", v.Error)
				return 1
			}
			return 0
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func runGrab(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: glutton grab <page-url>")
		return 2
	}
	links, title, err := engine.NewManager(dataDir(), false).Grab(context.Background(), args[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "glutton:", err)
		return 1
	}
	fmt.Printf("%s — %d files\n", title, len(links))
	for _, l := range links {
		size := ""
		if l.Size > 0 {
			size = engine.HumanBytes(float64(l.Size))
		}
		fmt.Printf("%-12s %9s  %s\n", l.Category, size, l.URL)
	}
	return 0
}

// runHF lists a Hugging Face repository, or downloads the files matching the
// patterns, one after another, into a folder named after the repository.
func runHF(args []string) int {
	valued := map[string]bool{"-d": true, "--dir": true, "-c": true, "--connections": true, "--init": true,
		"-l": true, "--limit": true, "-H": true, "--header": true, "--proxy": true}
	var link, dir string
	var patterns, pass []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		name, _, hasEq := strings.Cut(a, "=")
		switch {
		case a == "-o" || a == "--output" || a == "-m" || a == "--mirror" || a == "--checksum" || a == "--sha256" || a == "--curl" ||
			name == "--output" || name == "--mirror" || name == "--checksum" || name == "--sha256" || name == "--curl":
			fmt.Fprintf(os.Stderr, "glutton: %s is for one file; with hf, each file keeps its name and is checked against the Hub's SHA-256\n", name)
			return 2
		case strings.HasPrefix(a, "-"):
			if (name == "-d" || name == "--dir") && hasEq {
				dir = a[len(name)+1:]
				continue
			}
			if (a == "-d" || a == "--dir") && i+1 < len(args) {
				dir = args[i+1]
				i++
				continue
			}
			pass = append(pass, a)
			if valued[a] && !hasEq && i+1 < len(args) {
				pass = append(pass, args[i+1])
				i++
			}
		case link == "":
			link = a
		default:
			patterns = append(patterns, a)
		}
	}
	if link == "" {
		fmt.Fprintln(os.Stderr, "usage: glutton hf <url> [pattern...]   e.g. glutton hf https://huggingface.co/Qwen/Qwen3-8B '*.safetensors' config.json")
		return 2
	}
	mgr := engine.NewManager(dataDir(), false)
	ref, files, err := mgr.HFList(context.Background(), link)
	if err != nil {
		fmt.Fprintln(os.Stderr, "glutton:", err)
		return 1
	}
	if len(patterns) == 0 {
		var total int64
		for _, f := range files {
			total += f.Size
			mark := " "
			if f.SHA256 != "" {
				mark = "✓" // checked against the Hub's SHA-256
			}
			fmt.Printf("%10s %s %s\n", engine.HumanBytes(float64(f.Size)), mark, f.Path)
		}
		fmt.Printf("%s: %d files, %s (✓ = checked when downloaded)\n", ref.Repo, len(files), engine.HumanBytes(float64(total)))
		return 0
	}
	var picked []engine.HFFile
	for _, f := range files {
		for _, p := range patterns {
			if engine.HFMatch(p, f.Path) {
				picked = append(picked, f)
				break
			}
		}
	}
	if len(picked) == 0 {
		fmt.Fprintf(os.Stderr, "glutton: no file in %s matches %s (run glutton hf %s to see them all)\n", ref.Repo, strings.Join(patterns, " "), link)
		return 1
	}
	if dir == "" {
		dir = mgr.Settings().DownloadDir
	}
	var total int64
	for _, f := range picked {
		total += f.Size
	}
	fmt.Fprintf(os.Stderr, "%s: %d file%s, %s\n", ref.Repo, len(picked), map[bool]string{true: "s"}[len(picked) != 1], engine.HumanBytes(float64(total)))
	for i, f := range picked {
		fdir, name, ok := engine.HFPlace(dir, ref, f.Path)
		if !ok {
			continue
		}
		if fi, err := os.Stat(filepath.Join(fdir, name)); err == nil && fi.Size() == f.Size {
			fmt.Fprintf(os.Stderr, "[%d/%d] %s: already here\n", i+1, len(picked), f.Path)
			continue
		}
		fmt.Fprintf(os.Stderr, "[%d/%d] %s\n", i+1, len(picked), f.Path)
		get := append([]string{ref.ResolveURL(f.Path), "-d", fdir, "-o", name}, pass...)
		if f.SHA256 != "" {
			get = append(get, "--sha256", f.SHA256)
		}
		if code := runGet(get); code != 0 {
			return code // stopped (Ctrl+C) or failed: running the same command again picks up from here
		}
	}
	return 0
}
