package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseHF(t *testing.T) {
	for _, c := range []struct {
		in   string
		want HFRef
		ok   bool
	}{
		{"https://huggingface.co/meta-llama/Llama-3.2-1B", HFRef{Host: "huggingface.co", Kind: "model", Repo: "meta-llama/Llama-3.2-1B", Rev: "main"}, true},
		{"https://huggingface.co/datasets/HuggingFaceFW/fineweb/tree/main/data/CC-MAIN-2024-10", HFRef{Host: "huggingface.co", Kind: "dataset", Repo: "HuggingFaceFW/fineweb", Rev: "main", Path: "data/CC-MAIN-2024-10"}, true},
		{"https://huggingface.co/spaces/owner/demo/blob/main/app.py", HFRef{Host: "huggingface.co", Kind: "space", Repo: "owner/demo", Rev: "main", Path: "app.py", File: true}, true},
		{"https://hf.co/Qwen/Qwen3-8B-GGUF/resolve/main/Qwen3-8B-Q4_K_M.gguf?download=true", HFRef{Host: "hf.co", Kind: "model", Repo: "Qwen/Qwen3-8B-GGUF", Rev: "main", Path: "Qwen3-8B-Q4_K_M.gguf", File: true}, true},
		{"https://huggingface.co/owner/model/tree/refs%2Fpr%2F3", HFRef{Host: "huggingface.co", Kind: "model", Repo: "owner/model", Rev: "refs/pr/3"}, true},
		{"https://hf-mirror.com/gpt2/blob/main/config.json", HFRef{Host: "hf-mirror.com", Kind: "model", Repo: "gpt2", Rev: "main", Path: "config.json", File: true}, true},
		{"https://huggingface.co/owner/model/", HFRef{Host: "huggingface.co", Kind: "model", Repo: "owner/model", Rev: "main"}, true},
		{"https://huggingface.co/docs/hub/index", HFRef{}, false},
		{"https://huggingface.co/pricing", HFRef{}, false},
		{"https://huggingface.co/models", HFRef{}, false},
		{"https://huggingface.co/spaces", HFRef{}, false},
		{"https://huggingface.co/gpt2", HFRef{}, false},
		{"https://huggingface.co/owner/model/discussions/4", HFRef{}, false},
		{"https://huggingface.co/owner/model/blob/main", HFRef{}, false},
		{"https://example.com/owner/model", HFRef{}, false},
		{"ftp://huggingface.co/owner/model", HFRef{}, false},
	} {
		got, ok := ParseHF(c.in)
		if ok != c.ok || got != c.want {
			t.Errorf("ParseHF(%q) = %+v %v, want %+v %v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestHFDownloadURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://huggingface.co/owner/m/blob/main/sub%20dir/w.safetensors":       "https://huggingface.co/owner/m/resolve/main/sub%20dir/w.safetensors",
		"https://huggingface.co/datasets/o/d/blob/v1.0/train.parquet?download=1": "https://huggingface.co/datasets/o/d/resolve/v1.0/train.parquet?download=1",
		"https://huggingface.co/owner/m/resolve/main/w.bin":                      "https://huggingface.co/owner/m/resolve/main/w.bin",
		"https://huggingface.co/owner/m":                                         "https://huggingface.co/owner/m",
		"https://example.com/owner/m/blob/main/x":                                "https://example.com/owner/m/blob/main/x",
	} {
		if got := hfDownloadURL(in); got != want {
			t.Errorf("hfDownloadURL(%q) = %q, want %q", in, got, want)
		}
	}
}

// fakeHub serves a repository's tree (two pages) and its files.
func fakeHub(t *testing.T, files map[string][]byte, needToken string) *httptest.Server {
	t.Helper()
	var paths []string
	for p := range files {
		paths = append(paths, p)
	}
	entry := func(p string) map[string]any {
		sum := sha256.Sum256(files[p])
		e := map[string]any{"type": "file", "path": p, "size": len(files[p]), "oid": "abc"}
		if strings.HasSuffix(p, ".bin") {
			e["lfs"] = map[string]any{"oid": hex.EncodeToString(sum[:]), "size": len(files[p]), "pointerSize": 134}
			e["size"] = 134
		}
		return e
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if needToken != "" && r.Header.Get("Authorization") != "Bearer "+needToken {
			w.WriteHeader(401)
			return
		}
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/models/owner/model/tree/main"):
			var page []map[string]any
			if r.URL.Query().Get("cursor") == "" {
				page = append(page, map[string]any{"type": "directory", "path": "sub"})
				for _, p := range paths[:len(paths)/2] {
					page = append(page, entry(p))
				}
				w.Header().Set("Link", `<`+r.URL.Path+`?recursive=true&cursor=2>; rel="next"`)
			} else {
				for _, p := range paths[len(paths)/2:] {
					page = append(page, entry(p))
				}
			}
			json.NewEncoder(w).Encode(page)
		case strings.HasPrefix(r.URL.Path, "/owner/model/resolve/main/"):
			p := strings.TrimPrefix(r.URL.Path, "/owner/model/resolve/main/")
			b, ok := files[p]
			if !ok {
				http.NotFound(w, r)
				return
			}
			http.ServeContent(w, r, p, time.Unix(0, 0), strings.NewReader(string(b)))
		default:
			http.NotFound(w, r)
		}
	}))
	hfTestBase = s.URL
	t.Cleanup(func() { hfTestBase = ""; s.Close() })
	return s
}

func TestHFListAndDownload(t *testing.T) {
	files := map[string][]byte{
		"config.json":                  []byte(`{"model_type":"llama"}`),
		"model-00001-of-00002.bin":     randData(3 << 20),
		"sub/model-00002-of-00002.bin": randData(2 << 20),
		"../escape.bin":                randData(1 << 10),
	}
	s := fakeHub(t, files, "")
	m := NewManager("", false)
	ref, list, err := m.HFList(t.Context(), s.URL+"/owner/model")
	if err != nil {
		t.Fatal(err)
	}
	if ref.Repo != "owner/model" || len(list) != len(files) {
		t.Fatalf("listed %d of %d files: %+v", len(list), len(files), list)
	}
	var pick HFPick
	pick.URL = s.URL + "/owner/model"
	for _, f := range list {
		if strings.HasSuffix(f.Path, ".bin") && (f.SHA256 == "" || f.Size != int64(len(files[f.Path]))) {
			t.Fatalf("%s: big file without its SHA-256 or real size: %+v", f.Path, f)
		}
		pick.Paths = append(pick.Paths, f.Path)
		pick.Sums = append(pick.Sums, f.SHA256)
	}
	dir := t.TempDir()
	ds, errs := m.AddHF(Options{Dir: dir}, pick)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	for _, d := range ds {
		if v := waitDone(t, d); v.Status != StatusDone {
			t.Fatalf("%s: %s %s", v.Filename, v.Status, v.Error)
		}
	}
	for p, b := range files {
		want := filepath.Join(dir, "model", filepath.FromSlash(strings.TrimPrefix(p, "../")))
		if got, err := os.ReadFile(want); err != nil || string(got) != string(b) {
			t.Fatalf("%s not at %s: %v", p, want, err)
		}
	}
	verified := 0
	for _, d := range ds {
		if d.View(false).Verify == "ok" {
			verified++
		}
	}
	if verified != 3 {
		t.Fatalf("%d files checked against Hugging Face's SHA-256, want the 3 big ones", verified)
	}
}

func TestHFGatedNeedsToken(t *testing.T) {
	s := fakeHub(t, map[string][]byte{"a.txt": []byte("x"), "b.txt": []byte("y")}, "hf_secret")
	m := NewManager("", false)
	t.Setenv("HF_TOKEN", "")
	t.Setenv("HF_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())
	_, _, err := m.HFList(t.Context(), s.URL+"/owner/model")
	if err == nil || !strings.Contains(err.Error(), "gated or private") {
		t.Fatalf("no token: %v", err)
	}
	// The token goes to the Hub, and only there.
	t.Setenv("HF_TOKEN", "hf_secret")
	for u, want := range map[string]bool{"https://huggingface.co/api/models/o/m/tree/main": true, "https://cas-bridge.xethub.hf.co/x": false, "https://hf-mirror.com/api/models/o/m/tree/main": false, "http://huggingface.co/o/m": false, "https://example.com/": false} {
		req, _ := http.NewRequest("GET", u, nil)
		m.hfAuth(req)
		if got := req.Header.Get("Authorization") != ""; got != want {
			t.Errorf("token sent to %s: %v", u, got)
		}
	}
}

func TestHFTokenFromCLILogin(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HF_TOKEN", "")
	t.Setenv("HUGGING_FACE_HUB_TOKEN", "")
	t.Setenv("HF_TOKEN_PATH", "")
	t.Setenv("HF_HOME", filepath.Join(home, "hf"))
	os.MkdirAll(filepath.Join(home, "hf"), 0o700)
	os.WriteFile(filepath.Join(home, "hf", "token"), []byte("hf_fromcli\n"), 0o600)
	if got := NewManager("", false).hfToken(); got != "hf_fromcli" {
		t.Fatalf("token %q", got)
	}
}

func TestHFSafeParts(t *testing.T) {
	for in, want := range map[string]string{
		"a/b/c.bin":        "a/b/c.bin",
		"../../etc/passwd": "etc/passwd",
		`..\..\win.ini`:    "win.ini",
		"/abs/x":           "abs/x",
		"CON/aux.txt":      "_CON/_aux.txt",
	} {
		if got := strings.Join(hfSafeParts(in), "/"); got != want {
			t.Errorf("hfSafeParts(%q) = %q, want %q", in, got, want)
		}
	}
}

// A file's page pasted on its own: the file comes down, checked against the
// Hub's SHA-256.
func TestHFFileLinkIsChecked(t *testing.T) {
	files := map[string][]byte{"a.json": []byte("{}"), "b.json": []byte("[]"), "weights.bin": randData(3 << 20), "z.txt": []byte("z")}
	s := fakeHub(t, files, "")
	m := NewManager("", false)
	dir := t.TempDir()
	d, err := m.Add(Options{URLs: []string{s.URL + "/owner/model/blob/main/weights.bin"}, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	v := waitDone(t, d)
	if v.Status != StatusDone || v.Verify != "ok" || !hasEvent(v, "Hugging Face") {
		t.Fatalf("%s verify %q: %s", v.Status, v.Verify, v.Error)
	}
	checkFile(t, filepath.Join(dir, "weights.bin"), files["weights.bin"])
}
