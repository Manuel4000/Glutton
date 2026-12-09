package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestToolUpdates(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake components are shell scripts")
	}
	ya, ok1 := toolAssetFor("yt-dlp", runtime.GOOS, runtime.GOARCH)
	da, ok2 := toolAssetFor("deno", runtime.GOOS, runtime.GOARCH)
	if !ok1 || !ok2 {
		t.Skip("no builds for this computer")
	}
	var mu sync.Mutex
	ytVer, denoVer := "2026.01.01", "2.0.0"
	files := func() (yt, deno []byte) {
		mu.Lock()
		defer mu.Unlock()
		yt = []byte("#!/bin/sh\necho " + ytVer + "\n")
		deno = makeZip(t, map[string][]byte{da.inner: []byte("#!/bin/sh\necho 'deno " + denoVer + " (stable, release)'\n")})
		return
	}
	sum := func(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		yt, deno := files()
		switch strings.TrimPrefix(r.URL.Path, "/") {
		case "yt/" + ya.sums:
			fmt.Fprintf(w, "%s  %s\n", sum(yt), ya.file)
		case "yt/" + ya.file:
			w.Write(yt)
		case "deno/" + da.sums: // the Windows style: PowerShell's Get-FileHash | Format-List
			fmt.Fprintf(w, "\r\nAlgorithm : SHA256\r\nHash      : %s\r\nPath      : C:\\a\\deno\\target\\release\\%s\r\n\r\n", strings.ToUpper(sum(deno)), da.file)
		case "deno/" + da.file:
			w.Write(deno)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	oy, od := toolBase["yt-dlp"], toolBase["deno"]
	toolBase["yt-dlp"], toolBase["deno"] = srv.URL+"/yt/", srv.URL+"/deno/"
	defer func() { toolBase["yt-dlp"], toolBase["deno"] = oy, od }()
	t.Setenv("PATH", t.TempDir()) // no system copies, no Node.js

	m := NewManager(t.TempDir(), false)
	install := func(names ...string) {
		t.Helper()
		if err := m.FetchTools(names); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 300; i++ {
			busy := false
			for _, st := range m.Tools() {
				busy = busy || st.Fetching
			}
			if !busy {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		for _, st := range m.Tools() {
			if st.Error != "" {
				t.Fatalf("%s: %s", st.Name, st.Error)
			}
		}
	}
	status := func() map[string]ToolUpdate {
		out := map[string]ToolUpdate{}
		us, _ := m.ToolUpdates(t.Context(), true)
		for _, u := range us {
			out[u.Name] = u
		}
		return out
	}
	install("yt-dlp", "deno")
	s := status()
	if s["yt-dlp"].Status != "current" || s["deno"].Status != "current" || s["deno"].Installed != "2.0.0" || s["yt-dlp"].Installed != "2026.01.01" {
		t.Fatalf("freshly installed: %+v", s)
	}
	if s["ffmpeg"].Status != "missing" {
		t.Fatalf("ffmpeg: %+v", s["ffmpeg"])
	}

	mu.Lock()
	ytVer, denoVer = "2026.02.02", "2.1.0" // both projects publish a new release
	mu.Unlock()
	s = status()
	if s["yt-dlp"].Status != "update" || s["deno"].Status != "update" {
		t.Fatalf("after new releases: %+v", s)
	}
	install("yt-dlp", "deno")
	s = status()
	if s["yt-dlp"].Status != "current" || s["deno"].Status != "current" || s["deno"].Installed != "2.1.0" {
		t.Fatalf("after updating: %+v", s)
	}
}

func TestTagFromLocation(t *testing.T) {
	for loc, want := range map[string]string{
		"https://github.com/yt-dlp/yt-dlp/releases/download/2026.11.20/SHA2-256SUMS":                          "2026.11.20",
		"https://github.com/denoland/deno/releases/download/v2.5.6/deno-x86_64-pc-windows-msvc.zip.sha256sum": "2.5.6",
		"https://github.com/x/y/releases/download/latest/file":                                                "",
		"https://objects.githubusercontent.com/whatever":                                                      "",
		"": "",
	} {
		if got := tagFromLocation(loc); got != want {
			t.Errorf("%s: got %q, want %q", loc, got, want)
		}
	}
}

// Components installed at the same moment must each keep their note.
func TestRecordInstallConcurrent(t *testing.T) {
	m := NewManager(t.TempDir(), false)
	if err := os.MkdirAll(m.toolsDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			m.recordInstall(fmt.Sprintf("tool%d", i), installRecord{SHA256: fmt.Sprint(i)})
		}(i)
	}
	wg.Wait()
	if got := len(m.records()); got != 20 {
		t.Fatalf("%d of 20 notes kept", got)
	}
}
