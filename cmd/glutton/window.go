package main

// Glutton opens as its own window: a Chromium-family browser (Chrome, Edge, Brave, Chromium)
// in "app" mode with a private profile, so there are no tabs, no address bar and nothing shared
// with your everyday browsing. Edge ships with Windows 10 and 11, so Windows always has one.
// Without one, Glutton falls back to a tab in the default browser.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Manuel4000/Glutton/internal/server"
)

// appBrowsers lists where Chromium-family browsers live, most preferred first.
func appBrowsers() []string {
	switch runtime.GOOS {
	case "windows":
		var out []string
		for _, env := range []string{"ProgramFiles", "ProgramFiles(x86)", "LocalAppData"} {
			base := os.Getenv(env)
			if base == "" {
				continue
			}
			out = append(out,
				filepath.Join(base, `Google\Chrome\Application\chrome.exe`),
				filepath.Join(base, `Microsoft\Edge\Application\msedge.exe`),
				filepath.Join(base, `BraveSoftware\Brave-Browser\Application\brave.exe`),
				filepath.Join(base, `Chromium\Application\chrome.exe`))
		}
		return out
	case "darwin":
		var out []string
		for _, root := range []string{"/Applications", filepath.Join(os.Getenv("HOME"), "Applications")} {
			out = append(out,
				filepath.Join(root, "Google Chrome.app/Contents/MacOS/Google Chrome"),
				filepath.Join(root, "Microsoft Edge.app/Contents/MacOS/Microsoft Edge"),
				filepath.Join(root, "Brave Browser.app/Contents/MacOS/Brave Browser"),
				filepath.Join(root, "Chromium.app/Contents/MacOS/Chromium"),
				filepath.Join(root, "Vivaldi.app/Contents/MacOS/Vivaldi"))
		}
		return out
	default:
		return []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "microsoft-edge", "microsoft-edge-stable", "brave-browser", "vivaldi"}
	}
}

func findAppBrowser() string {
	if p := os.Getenv("GLUTTON_BROWSER"); p != "" {
		return p
	}
	for _, p := range appBrowsers() {
		if filepath.IsAbs(p) {
			if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
				return p
			}
		} else if lp, err := exec.LookPath(p); err == nil {
			return lp
		}
	}
	return ""
}

// openAppWindow starts the browser as Glutton's window. The returned process lives as long as
// the window (it has its own profile, so it never merges into the user's browser).
func openAppWindow(url, profile string) (*exec.Cmd, error) {
	bin := findAppBrowser()
	if bin == "" {
		return nil, fmt.Errorf("no Chromium-family browser found")
	}
	_, statErr := os.Stat(profile)
	first := os.IsNotExist(statErr)
	os.MkdirAll(profile, 0o700)
	args := []string{
		"--app=" + url,
		"--user-data-dir=" + profile,
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-background-mode",
		"--disable-sync",
		"--disable-features=Translate,MediaRouter,OptimizationHints",
		"--class=Glutton", // Linux: window class, so the desktop groups it under Glutton
	}
	if first {
		args = append(args, "--window-size=1440,900") // later launches reopen at the size you left it
	}
	if runtime.GOOS == "linux" && os.Geteuid() == 0 {
		args = append(args, "--no-sandbox") // Chromium refuses to run as root otherwise
	}
	cmd := exec.Command(bin, args...)
	cmd.Stdout, cmd.Stderr = nil, nil
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return cmd, nil
}

// installDesktopEntry adds Glutton to the Linux app menu (once, and again if the program moved).
func installDesktopEntry() {
	if runtime.GOOS != "linux" {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	exe, _ = filepath.EvalSymlinks(exe)
	if strings.Contains(exe, "go-build") || strings.HasPrefix(exe, "/usr/") || strings.HasPrefix(exe, "/opt/") {
		return // `go run`, or installed by a package that brings its own menu entry
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	data := os.Getenv("XDG_DATA_HOME")
	if data == "" {
		data = filepath.Join(home, ".local", "share")
	}
	icon := filepath.Join(data, "icons", "hicolor", "192x192", "apps", "glutton.png")
	desk := filepath.Join(data, "applications", "glutton.desktop")
	entry := fmt.Sprintf(`[Desktop Entry]
Type=Application
Name=Glutton
GenericName=Download manager
Comment=Downloads links, YouTube videos and torrents as fast as your line allows
Exec="%s" open %%U
Icon=glutton
Terminal=false
Categories=Network;FileTransfer;
MimeType=x-scheme-handler/magnet;application/x-bittorrent;
StartupWMClass=Glutton
`, exe)
	if b, err := os.ReadFile(desk); err == nil && string(b) == entry {
		return
	}
	os.MkdirAll(filepath.Dir(icon), 0o755)
	os.WriteFile(icon, server.Icon(), 0o644)
	os.MkdirAll(filepath.Dir(desk), 0o755)
	os.WriteFile(desk, []byte(entry), 0o644)
}

// windowLife decides when the app quits: when its window closes. If the browser handed the
// window to an already-running copy of itself (so its process exits at once), or there is no
// app window at all, it quits once no Glutton page has been open for 20 seconds in a row.
func windowLife(win *exec.Cmd, quit chan<- string, presence func() int) {
	if win != nil {
		started := time.Now()
		win.Wait()
		if time.Since(started) > 4*time.Second {
			quit <- "window closed"
			return
		}
	}
	seen := false
	var zeroSince time.Time
	for range time.Tick(2 * time.Second) {
		if presence() > 0 {
			seen, zeroSince = true, time.Time{}
			continue
		}
		if !seen {
			continue
		}
		if zeroSince.IsZero() {
			zeroSince = time.Now() // measured from when we first noticed, so sleep doesn't count
		} else if time.Since(zeroSince) > 20*time.Second {
			quit <- "no window open"
			return
		}
	}
}
