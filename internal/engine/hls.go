package engine

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// HLS: a video sent as a playlist of small segments (.m3u8).
//
// Many sites (Twitch, Dailymotion, Vimeo and most "live-style" players) only
// offer their videos this way. Players fetch the segments one after another;
// Glutton fetches a dozen or more at once, decrypts AES-128 segments itself,
// races any straggler at the end, and stitches them together in order. Each
// finished segment is kept on disk, so pausing and resuming loses nothing.

type hlsKey struct {
	method string // NONE | AES-128 | SAMPLE-AES…
	uri    string
	iv     []byte // nil: derived from the segment's sequence number
}

type hlsSeg struct {
	url    string
	off    int64 // byte range start, -1 for the whole resource
	length int64
	key    *hlsKey
	seq    int64
}

type hlsPlaylist struct {
	segs   []hlsSeg
	init   *hlsSeg // EXT-X-MAP: fMP4 initialisation segment
	ended  bool    // EXT-X-ENDLIST: not a live stream
	target float64
}

func hlsAttrs(s string) map[string]string {
	out := map[string]string{}
	for len(s) > 0 {
		eq := strings.IndexByte(s, '=')
		if eq < 0 {
			break
		}
		k := strings.TrimSpace(s[:eq])
		s = s[eq+1:]
		var v string
		if strings.HasPrefix(s, `"`) {
			end := strings.IndexByte(s[1:], '"')
			if end < 0 {
				v, s = s[1:], ""
			} else {
				v, s = s[1:end+1], s[end+2:]
			}
		} else if c := strings.IndexByte(s, ','); c >= 0 {
			v, s = s[:c], s[c:]
		} else {
			v, s = s, ""
		}
		out[strings.ToUpper(k)] = v
		s = strings.TrimPrefix(strings.TrimSpace(s), ",")
	}
	return out
}

// parseByteRange reads "length[@offset]"; without an offset the range starts
// where the previous one for the same resource ended.
func parseByteRange(v string, prevEnd int64) (off, length int64, err error) {
	l, o, hasOff := strings.Cut(v, "@")
	length, err = strconv.ParseInt(strings.TrimSpace(l), 10, 64)
	if err != nil {
		return 0, 0, err
	}
	off = prevEnd
	if hasOff {
		if off, err = strconv.ParseInt(strings.TrimSpace(o), 10, 64); err != nil {
			return 0, 0, err
		}
	}
	if length <= 0 || off < 0 || off > math.MaxInt64-length {
		// Nothing to fetch, or a range that can't be asked for ("bytes=0--1").
		return 0, 0, fmt.Errorf("bad byte range %q", v)
	}
	return off, length, nil
}

// parseHLS reads a media playlist. If it's a master playlist instead, it
// returns the URL of its highest-bandwidth variant.
func parseHLS(body []byte, base *url.URL) (*hlsPlaylist, string, error) {
	sc := bufio.NewScanner(bytes.NewReader(body))
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	if !sc.Scan() || !strings.HasPrefix(strings.TrimSpace(strings.TrimPrefix(sc.Text(), "\ufeff")), "#EXTM3U") {
		return nil, "", errors.New("not an HLS playlist")
	}
	resolve := func(u string) string {
		r, err := base.Parse(strings.TrimSpace(u))
		if err != nil {
			return u
		}
		return r.String()
	}
	pl := &hlsPlaylist{}
	var key *hlsKey
	var seq int64
	var pendingRange string
	var bestVariant string
	bestBW := int64(-1)
	expectVariant := int64(-2)
	prevEnd := map[string]int64{}
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "":
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			bw, _ := strconv.ParseInt(hlsAttrs(line[len("#EXT-X-STREAM-INF:"):])["BANDWIDTH"], 10, 64)
			expectVariant = bw
		case strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"):
			seq, _ = strconv.ParseInt(strings.TrimSpace(line[len("#EXT-X-MEDIA-SEQUENCE:"):]), 10, 64)
		case strings.HasPrefix(line, "#EXT-X-TARGETDURATION:"):
			pl.target, _ = strconv.ParseFloat(strings.TrimSpace(line[len("#EXT-X-TARGETDURATION:"):]), 64)
		case strings.HasPrefix(line, "#EXT-X-KEY:"):
			a := hlsAttrs(line[len("#EXT-X-KEY:"):])
			k := &hlsKey{method: strings.ToUpper(a["METHOD"]), uri: resolve(a["URI"])}
			if iv := strings.TrimPrefix(strings.TrimPrefix(a["IV"], "0x"), "0X"); iv != "" {
				b, err := hex.DecodeString(fmt.Sprintf("%032s", iv))
				if err != nil {
					return nil, "", fmt.Errorf("bad IV in playlist: %w", err)
				}
				k.iv = b
			}
			if k.method == "NONE" {
				k = nil
			}
			key = k
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			a := hlsAttrs(line[len("#EXT-X-MAP:"):])
			in := &hlsSeg{url: resolve(a["URI"]), off: -1, key: key}
			if br := a["BYTERANGE"]; br != "" {
				o, l, err := parseByteRange(br, 0)
				if err != nil {
					return nil, "", err
				}
				in.off, in.length = o, l
			}
			if pl.init == nil {
				pl.init = in
			}
		case strings.HasPrefix(line, "#EXT-X-BYTERANGE:"):
			pendingRange = line[len("#EXT-X-BYTERANGE:"):]
		case line == "#EXT-X-ENDLIST":
			pl.ended = true
		case strings.HasPrefix(line, "#"):
		default:
			if expectVariant > -2 {
				if expectVariant > bestBW {
					bestBW, bestVariant = expectVariant, resolve(line)
				}
				expectVariant = -2
				continue
			}
			s := hlsSeg{url: resolve(line), off: -1, key: key, seq: seq}
			if pendingRange != "" {
				o, l, err := parseByteRange(pendingRange, prevEnd[s.url])
				if err != nil {
					return nil, "", err
				}
				s.off, s.length = o, l
				prevEnd[s.url] = o + l
				pendingRange = ""
			}
			pl.segs = append(pl.segs, s)
			seq++
		}
	}
	if bestVariant != "" {
		return nil, bestVariant, nil
	}
	if len(pl.segs) == 0 {
		return nil, "", errors.New("the playlist has no segments")
	}
	return pl, "", nil
}

func (c *Download) hlsGet(ctx context.Context, u string, off, length int64, limit int64, count func(int)) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	c.applyHeaders(req)
	if off >= 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, off+length-1))
	}
	resp, err := c.mgr.client.Do(req)
	if err != nil {
		return nil, errors.New(cleanNetErr(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 && resp.StatusCode != 206 {
		throttle := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable
		return nil, &fetchErr{status: resp.StatusCode, msg: friendlyStatus(resp.StatusCode), throttle: throttle, retryAfter: parseRetryAfter(resp.Header)}
	}
	if count != nil {
		count(0) // the server said yes: it's serving this one
	}
	var buf bytes.Buffer
	chunk := make([]byte, 64<<10)
	for {
		n, err := resp.Body.Read(chunk)
		if n > 0 {
			buf.Write(chunk[:n])
			if count != nil {
				count(n)
			}
			if int64(buf.Len()) > limit {
				return nil, errors.New("segment is unreasonably large")
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, errors.New(cleanNetErr(err))
		}
	}
	b := buf.Bytes()
	if off >= 0 && resp.StatusCode == 200 && int64(len(b)) >= off+length {
		b = b[off : off+length] // server ignored the range: cut it out ourselves
	}
	return b, nil
}

// decryptAES128 undoes HLS AES-128 (CBC, PKCS#7). Without an explicit IV the
// segment's media sequence number is the IV, big-endian.
func decryptAES128(data, key []byte, iv []byte, seq int64) ([]byte, error) {
	if len(data)%aes.BlockSize != 0 || len(data) == 0 {
		return nil, errors.New("encrypted segment has a bad length")
	}
	if iv == nil {
		iv = make([]byte, 16)
		binary.BigEndian.PutUint64(iv[8:], uint64(seq))
	}
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(data))
	cipher.NewCBCDecrypter(b, iv).CryptBlocks(out, data)
	pad := int(out[len(out)-1])
	if pad < 1 || pad > aes.BlockSize || pad > len(out) {
		return nil, errors.New("couldn't decrypt a segment (wrong key?)")
	}
	return out[:len(out)-pad], nil
}

// runHLS downloads every segment of the playlist at c.opts.URLs[0] into
// c.partPath(). It returns nil when the file is complete.
func (c *Download) runHLS() error {
	c.mu.Lock()
	ctx, u := c.ctx, c.opts.URLs[0]
	c.mu.Unlock()
	var pl *hlsPlaylist
	for hop := 0; ; hop++ {
		base, err := url.Parse(u)
		if err != nil {
			return err
		}
		body, err := c.hlsGet(ctx, u, -1, 0, 16<<20, nil)
		if err != nil {
			return fmt.Errorf("couldn't read the stream's playlist: %w", err)
		}
		p, variant, err := parseHLS(body, base)
		if err != nil {
			return err
		}
		if variant != "" && hop < 3 {
			u = variant // a master playlist: take its best variant
			continue
		}
		if p == nil {
			return errors.New("the playlist only lists other playlists")
		}
		pl = p
		break
	}
	if !pl.ended {
		return errors.New("this is a live stream; it can be downloaded once it has ended")
	}
	all := pl.segs
	if pl.init != nil {
		all = append([]hlsSeg{*pl.init}, all...)
	}
	for _, s := range all {
		if s.key != nil && s.key.method != "AES-128" {
			return fmt.Errorf("this stream is protected with %s (DRM), which Glutton doesn't break", s.key.method)
		}
	}
	what := "HLS stream"
	if pl.segs[0].key != nil {
		what += ", AES-128 encrypted (decrypting as they arrive)"
	}
	return c.fetchSegments(pl.segs, pl.init, what)
}
