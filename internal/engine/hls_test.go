package engine

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseHLS(t *testing.T) {
	base, _ := url.Parse("https://cdn.example/v/master.m3u8")
	master := "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000\nlow/index.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=5000000,RESOLUTION=1920x1080\nhd/index.m3u8\n"
	if pl, v, err := parseHLS([]byte(master), base); err != nil || pl != nil || v != "https://cdn.example/v/hd/index.m3u8" {
		t.Fatalf("master: %v %v %q", pl, err, v)
	}
	media := `#EXTM3U
#EXT-X-TARGETDURATION:4
#EXT-X-MEDIA-SEQUENCE:7
#EXT-X-KEY:METHOD=AES-128,URI="key.bin",IV=0x0000000000000000000000000000002A
#EXT-X-MAP:URI="init.mp4",BYTERANGE="720@0"
#EXTINF:4.0,
#EXT-X-BYTERANGE:1000@720
all.mp4
#EXTINF:4.0,
#EXT-X-BYTERANGE:500
all.mp4
#EXT-X-KEY:METHOD=NONE
#EXTINF:2.5,
https://other.example/last.m4s
#EXT-X-ENDLIST
`
	pl, _, err := parseHLS([]byte(media), base)
	if err != nil {
		t.Fatal(err)
	}
	if !pl.ended || len(pl.segs) != 3 || pl.init == nil || pl.init.length != 720 {
		t.Fatalf("parsed %+v", pl)
	}
	s0, s1, s2 := pl.segs[0], pl.segs[1], pl.segs[2]
	if s0.off != 720 || s0.length != 1000 || s1.off != 1720 || s1.length != 500 || s0.seq != 7 || s1.seq != 8 {
		t.Fatalf("byte ranges/sequence: %+v %+v", s0, s1)
	}
	if s0.key == nil || s0.key.uri != "https://cdn.example/v/key.bin" || s0.key.iv[15] != 0x2a || s2.key != nil || s2.url != "https://other.example/last.m4s" {
		t.Fatalf("keys/urls: %+v %+v", s0.key, s2)
	}
}

func TestDecryptAES128SequenceIV(t *testing.T) {
	key := []byte("0123456789abcdef")
	plain := []byte("segment payload that isn't a multiple of sixteen")
	pad := 16 - len(plain)%16
	padded := append(append([]byte(nil), plain...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	iv := make([]byte, 16)
	iv[15] = 9 // sequence number 9
	b, _ := aes.NewCipher(key)
	enc := make([]byte, len(padded))
	cipher.NewCBCEncrypter(b, iv).CryptBlocks(enc, padded)
	got, err := decryptAES128(enc, key, nil, 9)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("got %q, %v", got, err)
	}
}

// A "Vimeo" page whose only stream is AES-128 encrypted HLS, one segment of
// which stalls: Glutton must fetch, decrypt, race the straggler, stitch, and
// remux into a playable MP4.
func TestHLSVideoEndToEnd(t *testing.T) {
	ff, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	media := t.TempDir()
	vf, af := makeMedia(t, media)
	hls := filepath.Join(media, "hls")
	os.MkdirAll(hls, 0o755)
	os.WriteFile(filepath.Join(media, "key.bin"), []byte("0123456789abcdef"), 0o644)
	os.WriteFile(filepath.Join(media, "keyinfo"), []byte("key.bin\n"+filepath.Join(media, "key.bin")+"\n"), 0o644)
	out, err := exec.Command(ff, "-hide_banner", "-loglevel", "error", "-y", "-i", vf, "-i", af, "-c:v", "libx264", "-preset", "ultrafast", "-g", "30", "-c:a", "copy", "-f", "hls",
		"-hls_time", "1", "-hls_playlist_type", "vod", "-hls_key_info_file", filepath.Join(media, "keyinfo"),
		"-hls_segment_filename", filepath.Join(hls, "seg%03d.ts"), filepath.Join(hls, "index.m3u8")).CombinedOutput()
	if err != nil {
		t.Skipf("ffmpeg can't make HLS: %v %s", err, out)
	}
	os.Rename(filepath.Join(media, "key.bin"), filepath.Join(hls, "key.bin"))
	os.WriteFile(filepath.Join(hls, "master.m3u8"), []byte("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=100000\nmissing-low.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=2000000\nindex.m3u8\n"), 0o644)

	var slowOnce atomic.Bool
	var segReqs atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Referer") != "https://vimeo.com/" {
			http.Error(w, "headers from yt-dlp weren't used", 403)
			return
		}
		name := filepath.Base(r.URL.Path)
		if strings.HasSuffix(name, ".ts") {
			segReqs.Add(1)
			if name == "seg002.ts" && slowOnce.CompareAndSwap(false, true) {
				select { // the first request for this segment hangs
				case <-r.Context().Done():
					return
				case <-time.After(20 * time.Second):
				}
			}
		}
		http.ServeFile(w, r, filepath.Join(hls, name))
	}))
	defer srv.Close()

	info := &ytInfo{Extractor: "Vimeo", ID: "123456", Title: "An HLS-only film", Duration: 6, Formats: []ytFormat{
		{ID: "hls-360", URL: srv.URL + "/master.m3u8", Ext: "mp4", Protocol: "m3u8_native", Height: 360, Headers: map[string]string{"Referer": "https://vimeo.com/"}},
	}}
	data := t.TempDir()
	fakeYtDlp(t, data, info)
	m := NewManager(data, false)
	dir := t.TempDir()
	t0 := time.Now()
	d, err := m.Add(Options{URLs: []string{"https://vimeo.com/123456"}, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	for time.Since(t0) < 40*time.Second {
		if st := d.View(false).Status; st == StatusDone || st == StatusError {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	v := d.View(true)
	for _, e := range v.Events {
		t.Log(e.K, e.M)
	}
	if v.PeakConns < 2 { // pieces in flight count as connections; this stream had several at once
		t.Errorf("peak connections %d: the pieces fetched side by side weren't counted", v.PeakConns)
	}
	if v.Status != StatusDone {
		t.Fatalf("status %s: %s", v.Status, v.Error)
	}
	if v.Video == nil || v.Video.Site != "Vimeo" || !strings.HasSuffix(v.Filename, ".mp4") {
		t.Fatalf("site %+v, file %q", v.Video, v.Filename)
	}
	if took := time.Since(t0); took > 15*time.Second {
		t.Fatalf("took %s: the stalled segment wasn't raced", took)
	}
	if !said(d, "Raced 1 straggling piece") || !said(d, "AES-128") {
		t.Fatal("expected a decrypted stream and a raced segment")
	}
	fp, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("no ffprobe to check the result with")
	}
	probe, err := exec.Command(fp, "-v", "error", "-show_entries", "stream=codec_type:format=duration",
		"-of", "csv=p=0", filepath.Join(dir, v.Filename)).CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe: %v %s", err, probe)
	}
	p := string(probe)
	if !strings.Contains(p, "video") || !strings.Contains(p, "audio") {
		t.Fatalf("the stitched file isn't a playable video with sound: %s", p)
	}
	lines := strings.Fields(p)
	dur, _ := strconv.ParseFloat(lines[len(lines)-1], 64)
	if dur < 5 || dur > 7 {
		t.Fatalf("duration %.2fs, want about 6s (%s)", dur, p)
	}
	t.Logf("%s: %d segment requests, %.2fs of video and sound", v.Filename, segReqs.Load(), dur)
}
