package main

// Where Glutton keeps its files, following each system's conventions:
//
//	                Windows                          macOS                                    Linux
//	settings, list  %AppData%\Glutton                ~/Library/Application Support/Glutton    ~/.config/glutton
//	components      %LocalAppData%\Glutton\Components  …/Application Support/Glutton/Components  ~/.local/share/glutton/components
//	window cache    %LocalAppData%\Glutton\Window      ~/Library/Caches/Glutton/Window           ~/.cache/glutton/window
//	logs            %LocalAppData%\Glutton\Logs        ~/Library/Logs/Glutton                    ~/.local/state/glutton
//
// Settings are small and can roam with a Windows profile; components (yt-dlp, Deno, ffmpeg) and
// the window's browser cache are large and stay on this computer. GLUTTON_HOME puts everything
// in one folder instead (portable use, tests).

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

type appDirs struct {
	Data       string `json:"data"`       // settings, download list, learned sites, key
	Components string `json:"components"` // yt-dlp, Deno, ffmpeg
	Window     string `json:"window"`     // the app window's private browser profile
	Logs       string `json:"logs"`
}

var dirsCache *appDirs

func dirs() appDirs {
	if dirsCache != nil {
		return *dirsCache
	}
	d := computeDirs()
	migrateDirs(d)
	dirsCache = &d
	return d
}

func dataDir() string { return dirs().Data }

func computeDirs() appDirs {
	if h := os.Getenv("GLUTTON_HOME"); h != "" {
		return appDirs{Data: h, Components: filepath.Join(h, "components"), Window: filepath.Join(h, "window"), Logs: filepath.Join(h, "logs")}
	}
	home, _ := os.UserHomeDir()
	env := func(k, fallback string) string {
		if v := os.Getenv(k); v != "" && filepath.IsAbs(v) {
			return v
		}
		return fallback
	}
	switch runtime.GOOS {
	case "windows":
		roaming := env("APPDATA", filepath.Join(home, "AppData", "Roaming"))
		local := env("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
		l := filepath.Join(local, "Glutton")
		return appDirs{Data: filepath.Join(roaming, "Glutton"), Components: filepath.Join(l, "Components"), Window: filepath.Join(l, "Window"), Logs: filepath.Join(l, "Logs")}
	case "darwin":
		lib := filepath.Join(home, "Library")
		support := filepath.Join(lib, "Application Support", "Glutton")
		return appDirs{Data: support, Components: filepath.Join(support, "Components"),
			Window: filepath.Join(lib, "Caches", "Glutton", "Window"), Logs: filepath.Join(lib, "Logs", "Glutton")}
	default: // Linux and other Unix: the XDG base directories
		return appDirs{
			Data:       filepath.Join(env("XDG_CONFIG_HOME", filepath.Join(home, ".config")), "glutton"),
			Components: filepath.Join(env("XDG_DATA_HOME", filepath.Join(home, ".local", "share")), "glutton", "components"),
			Window:     filepath.Join(env("XDG_CACHE_HOME", filepath.Join(home, ".cache")), "glutton", "window"),
			Logs:       filepath.Join(env("XDG_STATE_HOME", filepath.Join(home, ".local", "state")), "glutton"),
		}
	}
}

// migrateDirs moves files from earlier layouts: everything in one folder (Glutton 2.0–2.3), and
// before that, Glutton's earlier name, Velox.
func migrateDirs(d appDirs) {
	if os.Getenv("GLUTTON_HOME") != "" {
		// One folder by choice; just rename the components folder from its old name.
		moveIfMissing(filepath.Join(d.Data, "tools"), d.Components)
		return
	}
	cfg, err := os.UserConfigDir()
	if err != nil {
		return
	}
	old := filepath.Join(cfg, "Glutton")
	if _, err := os.Stat(d.Data); os.IsNotExist(err) {
		if runtime.GOOS == "linux" && old != d.Data && isDir(old) {
			os.MkdirAll(filepath.Dir(d.Data), 0o755)
			os.Rename(old, d.Data) // ~/.config/Glutton → ~/.config/glutton
		} else if v := filepath.Join(cfg, "Velox"); isDir(v) && looksLikeOurs(v) {
			os.Rename(v, d.Data)
		}
	}
	moveIfMissing(filepath.Join(d.Data, "tools"), d.Components)
	moveIfMissing(filepath.Join(d.Data, "window"), d.Window)
	for _, f := range []string{"glutton.log", "glutton.log.old"} {
		moveIfMissing(filepath.Join(d.Data, f), filepath.Join(d.Logs, f))
	}
	moveIfMissing(filepath.Join(d.Components, "last-error.txt"), filepath.Join(d.Logs, "yt-dlp-last-error.txt"))
}

func moveIfMissing(from, to string) {
	if from == to {
		return
	}
	if _, err := os.Stat(from); err != nil {
		return
	}
	if _, err := os.Stat(to); err == nil {
		return
	}
	os.MkdirAll(filepath.Dir(to), 0o755)
	os.Rename(from, to) // same disk in practice; if not, the old copy simply stays
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// looksLikeOurs: another program could also be called Velox.
func looksLikeOurs(dir string) bool {
	b, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	return err == nil && strings.Contains(string(b), `"downloadDir"`) && strings.Contains(string(b), `"initConns"`)
}
