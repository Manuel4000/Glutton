package engine

import (
	"encoding/binary"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseProxy(t *testing.T) {
	for in, ok := range map[string]bool{"": true, "direct": true, "http://proxy:8080": true, "proxy.lan:3128": true,
		"socks5://127.0.0.1:1080": true, "socks5h://u:p@h:1080": true, "ftp://x:21": false, "http://noport": false, "://": false} {
		if _, err := ParseProxy(in); (err == nil) != ok {
			t.Errorf("ParseProxy(%q) error %v", in, err)
		}
	}
}

// The file lives on "files.invalid", a name only the proxy can resolve: the
// download succeeds only if every request really goes through the proxy.
func proxiedDownload(t *testing.T, proxy string, origin *httptest.Server, data []byte) {
	t.Helper()
	_, port, _ := net.SplitHostPort(origin.Listener.Addr().String())
	m := NewManager("", false)
	s := m.Settings()
	s.Hunt, s.Proxy = false, proxy
	m.UpdateSettings(s)
	dir := t.TempDir()
	d, err := m.Add(Options{URLs: []string{"http://files.invalid:" + port + "/f.bin"}, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 600; i++ {
		if st := d.View(false).Status; st == StatusDone || st == StatusError {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	v := d.View(false)
	if v.Status != StatusDone {
		t.Fatalf("status %s: %s", v.Status, v.Error)
	}
	checkFile(t, filepath.Join(dir, v.Filename), data)
}

func randomFile(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(rand.IntN(256))
	}
	return b
}

func TestHTTPProxy(t *testing.T) {
	data := randomFile(8 << 20)
	origin := slowServer(t, data, false)
	defer origin.Close()
	var through atomic.Int64
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		through.Add(1)
		u := *r.URL // absolute form: http://files.invalid:port/f.bin
		_, port, _ := net.SplitHostPort(u.Host)
		u.Host = "127.0.0.1:" + port
		out, _ := http.NewRequest(r.Method, u.String(), nil)
		out.Header = r.Header.Clone()
		resp, err := http.DefaultTransport.RoundTrip(out)
		if err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		defer resp.Body.Close()
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		w.WriteHeader(resp.StatusCode)
		io.Copy(w, resp.Body)
	}))
	defer proxy.Close()
	proxiedDownload(t, proxy.URL, origin, data)
	if through.Load() < 2 {
		t.Fatalf("only %d requests went through the proxy", through.Load())
	}
	t.Logf("%d requests through the HTTP proxy", through.Load())
}

// socks5Server is just enough SOCKS5 (no auth, CONNECT) for the test.
func socks5Server(t *testing.T, connects *atomic.Int64) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 262)
				if _, err := io.ReadFull(c, buf[:2]); err != nil {
					return
				}
				io.ReadFull(c, buf[:buf[1]])
				c.Write([]byte{5, 0}) // no authentication
				if _, err := io.ReadFull(c, buf[:4]); err != nil || buf[1] != 1 {
					return
				}
				var host string
				switch buf[3] {
				case 1:
					io.ReadFull(c, buf[:4])
					host = net.IP(buf[:4]).String()
				case 3:
					io.ReadFull(c, buf[:1])
					n := int(buf[0])
					io.ReadFull(c, buf[:n])
					host = string(buf[:n])
				default:
					return
				}
				io.ReadFull(c, buf[:2])
				port := binary.BigEndian.Uint16(buf[:2])
				if host == "files.invalid" {
					host = "127.0.0.1"
				}
				up, err := net.Dial("tcp", net.JoinHostPort(host, strconv.Itoa(int(port))))
				if err != nil {
					c.Write([]byte{5, 4, 0, 1, 0, 0, 0, 0, 0, 0})
					return
				}
				defer up.Close()
				connects.Add(1)
				c.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
				go io.Copy(up, c)
				io.Copy(c, up)
			}(c)
		}
	}()
	return ln.Addr().String()
}

func TestSOCKS5Proxy(t *testing.T) {
	data := randomFile(8 << 20)
	origin := slowServer(t, data, false)
	defer origin.Close()
	var connects atomic.Int64
	addr := socks5Server(t, &connects)
	proxiedDownload(t, (&url.URL{Scheme: "socks5h", Host: addr}).String(), origin, data)
	if connects.Load() < 2 {
		t.Fatalf("only %d connections went through the SOCKS5 proxy", connects.Load())
	}
	t.Logf("%d connections through the SOCKS5 proxy", connects.Load())
}
