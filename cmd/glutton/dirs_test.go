package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestDirsFollowTheSystem(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("checks the Linux (XDG) layout")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, k := range []string{"GLUTTON_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME"} {
		t.Setenv(k, "")
	}
	d := computeDirs()
	want := appDirs{
		Data:       filepath.Join(home, ".config", "glutton"),
		Components: filepath.Join(home, ".local", "share", "glutton", "components"),
		Window:     filepath.Join(home, ".cache", "glutton", "window"),
		Logs:       filepath.Join(home, ".local", "state", "glutton"),
	}
	if d != want {
		t.Fatalf("got %+v\nwant %+v", d, want)
	}
}

// TestMigratesOldLayout: Glutton 2.3 kept everything in ~/.config/Glutton.
func TestMigratesOldLayout(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("checks the Linux migration")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, k := range []string{"GLUTTON_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME"} {
		t.Setenv(k, "")
	}
	old := filepath.Join(home, ".config", "Glutton")
	for p, body := range map[string]string{
		"settings.json": `{"downloadDir":"x","initConns":0}`, "downloads.json": "[]", "token": "abcdefabcdefabcdef",
		"tools/yt-dlp": "#!/bin/sh", "tools/last-error.txt": "boom", "window/Default/Preferences": "{}", "glutton.log": "log",
	} {
		os.MkdirAll(filepath.Dir(filepath.Join(old, p)), 0o755)
		os.WriteFile(filepath.Join(old, p), []byte(body), 0o644)
	}
	d := computeDirs()
	migrateDirs(d)
	for _, p := range []string{
		filepath.Join(d.Data, "settings.json"), filepath.Join(d.Data, "downloads.json"), filepath.Join(d.Data, "token"),
		filepath.Join(d.Components, "yt-dlp"), filepath.Join(d.Window, "Default", "Preferences"),
		filepath.Join(d.Logs, "glutton.log"), filepath.Join(d.Logs, "yt-dlp-last-error.txt"),
	} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("missing after migration: %s", p)
		}
	}
	for _, p := range []string{old, filepath.Join(d.Data, "tools"), filepath.Join(d.Data, "window")} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("left behind: %s", p)
		}
	}
	migrateDirs(d) // running again changes nothing
}
