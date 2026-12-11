package engine

// Fuzz tests for what servers, pages and pasted text can send the download
// engine: names in headers and archives, byte ranges, Retry-After, HLS
// playlists, Metalinks, Link and Digest headers, checksum files, cURL
// commands, link patterns, proxy and speed settings.
//
//	go test -run '^$' -fuzz FuzzSanitizeFilename -fuzztime 60s ./internal/engine

import (
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Manuel4000/Glutton/internal/torrent"
)

// checkName: a file name as it will be created on disk, on any system.
func checkName(t *testing.T, name string) {
	t.Helper()
	if name == "" || name == "." || name == ".." {
		t.Fatalf("unsafe name %q", name)
	}
	if strings.ContainsAny(name, "/\\:*?\"<>|") || strings.IndexFunc(name, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
		t.Fatalf("name %q has a separator or a character Windows refuses", name)
	}
	if !utf8.ValidString(name) {
		t.Fatalf("name %q isn't valid UTF-8", name)
	}
	if strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") || strings.HasPrefix(name, " ") {
		t.Fatalf("name %q: Windows drops trailing dots and spaces", name)
	}
	if len(name) > 255 {
		t.Fatalf("name of %d bytes is longer than file systems allow", len(name))
	}
	if torrent.WindowsReserved(name) {
		t.Fatalf("name %q is a device on Windows", name)
	}
}

func FuzzSanitizeFilename(f *testing.F) {
	for _, s := range []string{"report.pdf", "../../etc/passwd", "CON", "con.tar.gz", "COM9.txt", "LPT¹", "a .", "x\x00y", "C:\\Windows\\system32", "...", ". .", strings.Repeat("é", 150) + ".mkv", "name.", " lead", "\xff\xfe", "AUX .txt"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		out := sanitizeFilename(s)
		checkName(t, out)
		if again := sanitizeFilename(out); again != out {
			// Removing a download with its files only goes ahead when the name is unchanged by this.
			t.Fatalf("not stable: %q -> %q -> %q", s, out, again)
		}
	})
}

func FuzzFilenameFrom(f *testing.F) {
	f.Add(`attachment; filename="report.pdf"`, "https://example.com/dl?id=5", "application/pdf")
	f.Add(`attachment; filename="../../.bashrc"`, "https://example.com/", "text/plain")
	f.Add(`attachment; filename*=UTF-8''%E2%82%AC%20rates.txt`, "https://example.com/a/b/c", "")
	f.Add("", "https://example.com/files/CON", "image/png")
	f.Add("", "https://example.com/%2e%2e%2f%2e%2e%2fx", "")
	f.Add("inline", "::::", "application/x-what")
	f.Fuzz(func(t *testing.T, cd, raw, ct string) {
		resp := &http.Response{Header: http.Header{}}
		if cd != "" {
			resp.Header.Set("Content-Disposition", cd)
		}
		if ct != "" {
			resp.Header.Set("Content-Type", ct)
		}
		checkName(t, filenameFrom(resp, raw))
		checkName(t, filenameFrom(nil, raw))
	})
}

// Entries of an archive are written under the destination folder, never outside it.
func FuzzSafeJoin(f *testing.F) {
	for _, s := range []string{"a/b/c.txt", "../../evil", "/etc/passwd", "C:\\x\\y", "..\\..\\x", "./.", "", "dir/", "CON/aux.txt", "a/./../b"} {
		f.Add(s)
	}
	dir := filepath.Join(string(filepath.Separator), "home", "me", "Downloads", "pack")
	f.Fuzz(func(t *testing.T, name string) {
		got := safeJoin(dir, name)
		rel, err := filepath.Rel(dir, got)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			t.Fatalf("%q lands outside the folder: %q", name, got)
		}
		if rel == "." {
			return // nothing usable in the name
		}
		for _, part := range strings.Split(rel, string(filepath.Separator)) {
			checkName(t, part)
		}
	})
}

func FuzzContentRange(f *testing.F) {
	for _, s := range []string{"bytes 0-99/1000", "bytes */1000", "bytes 0-99/*", "bytes 100-95/1000", "bytes 10-20/5", "bytes -5-3/10", "bytes 0-9223372036854775807/9223372036854775807", "bytes 1-2", "Bytes 0-1/2"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, v string) {
		st, end, total, ok := parseContentRange(v)
		if !ok {
			return
		}
		if total < -1 {
			t.Fatalf("%q: total %d", v, total)
		}
		if st == -1 && end == -1 {
			return // "bytes */total"
		}
		if st < 0 || end < st || (total >= 0 && end >= total) {
			t.Fatalf("%q accepted as %d-%d of %d", v, st, end, total)
		}
	})
}

func FuzzRetryAfter(f *testing.F) {
	for _, s := range []string{"120", "-100", "99999999999", "Wed, 21 Oct 2099 07:28:00 GMT", "Wed, 21 Oct 2015 07:28:00 GMT", " 5 ", "1e3"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, v string) {
		h := http.Header{}
		h.Set("Retry-After", v)
		if d := parseRetryAfter(h); d < 0 || d > 24*time.Hour {
			t.Fatalf("Retry-After %q -> %s", v, d)
		}
	})
}

func FuzzParseRate(f *testing.F) {
	for _, s := range []string{"5M", "500K", "1.5MB/s", "0", "-5M", "NaN", "Inf", "1e30G", "K", "/s", "  2g  "} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if n, err := ParseRate(s); err == nil && n < 0 {
			t.Fatalf("rate %q -> %d", s, n)
		}
	})
}

func FuzzParseProxy(f *testing.F) {
	for _, s := range []string{"http://127.0.0.1:8080", "socks5://user:pw@host:1080", "direct", "host:3128", "ftp://x:1", "http://[::1", "://"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if u, err := ParseProxy(s); err == nil && u != nil && u.Host == "" {
			t.Fatalf("proxy %q accepted without a host", s)
		}
	})
}

var hexSum = regexp.MustCompile(`^[0-9a-f]{64}$`)

func FuzzFindSum(f *testing.F) {
	f.Add("e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855  yt-dlp\n", "yt-dlp")
	f.Add("\r\nAlgorithm : SHA256\r\nHash      : E3B0C44298FC1C149AFBF4C8996FB92427AE41E4649B934CA495991B7852B855\r\nPath      : C:\\a\\deno.zip\r\n", "deno.zip")
	f.Add("e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855\n", "x")
	f.Add("Hash : \nPath :", "")
	f.Fuzz(func(t *testing.T, text, file string) {
		if got := findSum(text, file); got != "" && !hexSum.MatchString(got) {
			t.Fatalf("findSum returned %q", got)
		}
	})
}

func FuzzParseHLS(f *testing.F) {
	f.Add("#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:7\n#EXT-X-KEY:METHOD=AES-128,URI=\"k.bin\",IV=0x0102\n#EXTINF:4,\na.ts\n#EXT-X-BYTERANGE:100@0\n#EXTINF:4,\nb.ts\n#EXT-X-ENDLIST\n")
	f.Add("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1280000,RESOLUTION=1280x720\nhi/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1\nlo.m3u8\n")
	f.Add("#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4\",BYTERANGE=\"720@0\"\n#EXT-X-BYTERANGE:99999999999999999999@-5\n#EXTINF:x,\n\n")
	f.Add("#EXT-X-KEY:METHOD=AES-128,URI=\"\",IV=0xZZ\n#EXT-X-BYTERANGE:5\nseg\n")
	f.Add("#EXTM3U\n#EXT-X-BYTERANGE:0\n0") // a zero-length range once got through, giving "Range: bytes=0--1"
	base, _ := url.Parse("https://cdn.example.com/v/master.m3u8")
	f.Fuzz(func(t *testing.T, body string) {
		pl, _, err := parseHLS([]byte(body), base)
		if err != nil || pl == nil {
			return
		}
		for _, s := range pl.segs {
			if s.off < -1 || s.length < 0 || (s.off >= 0 && s.length == 0) {
				t.Fatalf("segment %q: range %d+%d", s.url, s.off, s.length)
			}
		}
	})
}

func FuzzParseMetalink(f *testing.F) {
	f.Add([]byte(`<?xml version="1.0"?><metalink xmlns="urn:ietf:params:xml:ns:metalink"><file name="ubuntu.iso"><size>100</size><hash type="sha-256">e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855</hash><pieces length="50" type="sha-1"><hash>a</hash><hash>b</hash></pieces><url priority="1">https://a.example/u.iso</url><metaurl mediatype="torrent">https://a.example/u.torrent</metaurl></file></metalink>`))
	f.Add([]byte(`<metalink version="3.0"><files><file name="../../x"><resources><url type="http">http://h/x</url></resources></file></files></metalink>`))
	f.Add([]byte(`<metalink><file name="a"><size>-5</size><pieces length="0"><hash>x</hash></pieces><url>::</url></file></metalink>`))
	base, _ := url.Parse("https://mirror.example.com/releases/")
	f.Fuzz(func(t *testing.T, b []byte) {
		files, err := ParseMetalink(b, base)
		if err != nil {
			return
		}
		for _, mf := range files {
			if strings.ContainsAny(mf.Name, "/\\") || mf.Name == ".." {
				t.Fatalf("metalink file name %q", mf.Name)
			}
		}
	})
}

func FuzzHeaders(f *testing.F) {
	f.Add(`<https://m1.example/f.iso>; rel=duplicate; pri=1, <https://x/f.torrent>; rel=describedby; type="application/x-bittorrent"`, "sha-256=:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=:", "SHA-256=47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU=")
	f.Add(`<>; rel=, <::>; pri=x; rel="duplicate`, "sha-512=::, md5=:", "MD5=Zm9v")
	base, _ := url.Parse("https://dl.example.com/f.iso")
	f.Fuzz(func(t *testing.T, link, repr, digest string) {
		h := http.Header{}
		h.Set("Link", link)
		h.Set("Repr-Digest", repr)
		h.Set("Digest", digest)
		parseLinks(h, base)
		digestFromHeaders(h, true)
		digestFromHeaders(h, false)
	})
}

func FuzzParseCurl(f *testing.F) {
	f.Add(`curl 'https://example.com/f.zip' -H 'Cookie: a=b' -H 'Referer: https://example.com/' --compressed`)
	f.Add(`curl "https://x" -H "A: \"q\"" -b 'c=d' -A ua -e ref -X GET --data-raw ''`)
	f.Add(`curl ^"https://x^" -H ^"A: b^"`)
	f.Add(`curl 'unterminated -H "`)
	f.Fuzz(func(t *testing.T, cmd string) {
		ParseCurl(cmd)
	})
}

// Patterns expand to at most 5000 links, and quickly.
func FuzzExpandPattern(f *testing.F) {
	for _, s := range []string{"[1-3][1-2600]", "x[0000000000000000000000000000000000-2]", "img[001-120].jpg", "{a,b,c}-[a-c].png", "x[1-999999999999]", "{" + strings.Repeat(",", 200) + "}{" + strings.Repeat(",", 200) + "}", "[9-1]", "[z-a]{,}", "{{a,b},c}"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		start := time.Now()
		out := ExpandPattern(s)
		if len(out) > 5000 {
			t.Fatalf("%q expanded to %d links", s, len(out))
		}
		if el := time.Since(start); el > 2*time.Second {
			t.Fatalf("%q took %s to expand", s, el)
		}
	})
}

func FuzzScrubLinks(f *testing.F) {
	f.Add("Redirected to https://cdn.example.com/a/b.zip?token=SECRET&x=1 and http://u:p@h/")
	f.Add("ftp://[::1]/x?y https:// http://%zz")
	f.Fuzz(func(t *testing.T, s string) {
		out := scrubLinks(s)
		for _, l := range linkRe.FindAllString(out, -1) {
			if strings.ContainsAny(l, "?#@") || strings.Count(l, "/") > 3 {
				t.Fatalf("link %q kept more than its host", l)
			}
		}
		safeLink(s)
	})
}
