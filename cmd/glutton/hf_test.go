package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// glutton hf <url> <patterns>: the matching files, in the repository's
// folders, checked; a second run skips what's already there.
func TestHFCommand(t *testing.T) {
	files := map[string]string{"config.json": `{"a":1}`, "model.safetensors": strings.Repeat("w", 3<<20), "onnx/model.onnx": "onnx", "README.md": "# hi"}
	var mu sync.Mutex
	var got []string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/models/me/tiny/tree/main") {
			var page []map[string]any
			for p, b := range files {
				e := map[string]any{"type": "file", "path": p, "size": len(b)}
				if strings.HasSuffix(p, ".safetensors") {
					sum := sha256.Sum256([]byte(b))
					e["lfs"] = map[string]any{"oid": hex.EncodeToString(sum[:]), "size": len(b)}
				}
				page = append(page, e)
			}
			json.NewEncoder(w).Encode(page)
			return
		}
		p := strings.TrimPrefix(r.URL.Path, "/me/tiny/resolve/main/")
		if b, ok := files[p]; ok {
			mu.Lock()
			got = append(got, p)
			mu.Unlock()
			http.ServeContent(w, r, p, time.Unix(0, 0), strings.NewReader(b))
			return
		}
		http.NotFound(w, r)
	}))
	defer s.Close()
	t.Setenv("HF_ENDPOINT", s.URL)
	t.Setenv("GLUTTON_HOME", t.TempDir())
	dir := t.TempDir()
	stdout := os.Stdout
	os.Stdout, _ = os.Open(os.DevNull)
	code := runHF([]string{s.URL + "/me/tiny", "*.safetensors", "config.json", "-d", dir, "-q"})
	os.Stdout = stdout
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	for _, p := range []string{"config.json", "model.safetensors"} {
		b, err := os.ReadFile(filepath.Join(dir, "tiny", p))
		if err != nil || string(b) != files[p] {
			t.Fatalf("%s: %v", p, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "tiny", "onnx")); err == nil {
		t.Fatal("downloaded files that didn't match")
	}
	mu.Lock()
	n := len(got)
	mu.Unlock()
	os.Stdout, _ = os.Open(os.DevNull)
	runHF([]string{s.URL + "/me/tiny", "*.safetensors", "-d", dir, "-q"})
	os.Stdout = stdout
	mu.Lock()
	defer mu.Unlock()
	if len(got) != n {
		t.Fatal("a file already there was downloaded again")
	}
	if runHF([]string{s.URL + "/me/tiny", "-o", "x"}) != 2 {
		t.Fatal("-o with many files should be refused")
	}
}
