package engine

// Video pages (YouTube and the many other sites yt-dlp reads). yt-dlp reads the page and reports the separate video and audio
// streams with their signed addresses. Glutton then downloads each stream with its own
// many-connection engine (YouTube streams accept byte ranges), and ffmpeg joins them
// without re-encoding. Addresses expire after a few hours, so they are fetched again
// whenever a download starts or resumes; progress on disk is kept.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// VideoSpec is kept with a video download: the page, what was chosen, and stream progress.
type VideoSpec struct {
	Page      string        `json:"page"`
	ID        string        `json:"id,omitempty"`
	Title     string        `json:"title,omitempty"`
	Uploader  string        `json:"uploader,omitempty"`
	Thumb     string        `json:"thumb,omitempty"`
	Duration  float64       `json:"duration,omitempty"`
	Container string        `json:"container,omitempty"`
	MP3       bool          `json:"mp3,omitempty"`
	Choice    string        `json:"choice,omitempty"` // human description of what was picked
	Site      string        `json:"site,omitempty"`   // the site's name, as yt-dlp knows it
	HLS       bool          `json:"hls,omitempty"`    // a stream came in pieces (HLS or DASH): remux when joining
	Streams   []StreamState `json:"streams,omitempty"`
}

// StreamState is one stream's progress, saved so a restart resumes it.
type StreamState struct {
	Role     string     `json:"role"`   // video | audio | both
	Format   string     `json:"format"` // yt-dlp format id
	Desc     string     `json:"desc"`
	File     string     `json:"file"`
	Est      int64      `json:"est,omitempty"`
	Size     int64      `json:"size"`
	RangeOK  bool       `json:"rangeOK"`
	Probed   bool       `json:"probed"`
	ETag     string     `json:"etag,omitempty"`
	LastMod  string     `json:"lastMod,omitempty"`
	Done     int64      `json:"done"`
	Segs     [][2]int64 `json:"segs,omitempty"`
	Finished bool       `json:"finished,omitempty"`
}

type videoKid struct {
	d        *Download
	role     string
	format   string
	desc     string
	est      int64
	finished bool
	seg      string   // "" one file; "hls" or "dash": a list of pieces
	frags    []hlsSeg // DASH: the pieces, as yt-dlp listed them
}

type videoState struct {
	kids []*videoKid
}

// ---------- recognising video pages ----------

var ytID = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)

// IsVideoPage reports whether u is a page on a video site Glutton knows (see
// sites.go), or a raw .m3u8 stream.
func IsVideoPage(u string) bool { return VideoSite(u) != "" }

// IsPlaylistPage reports whether u is a playlist on its own (not a video in a playlist).
func IsPlaylistPage(u string) bool {
	pu, err := url.Parse(strings.TrimSpace(u))
	return err == nil && IsVideoPage(u) && pu.Path == "/playlist"
}

// ---------- asking yt-dlp ----------

type ytFormat struct {
	ID         string            `json:"format_id"`
	Ext        string            `json:"ext"`
	VCodec     string            `json:"vcodec"`
	ACodec     string            `json:"acodec"`
	Height     float64           `json:"height"`
	Width      float64           `json:"width"`
	FPS        float64           `json:"fps"`
	TBR        float64           `json:"tbr"`
	ABR        float64           `json:"abr"`
	Size       float64           `json:"filesize"`
	SizeApprox float64           `json:"filesize_approx"`
	URL        string            `json:"url"`
	Protocol   string            `json:"protocol"`
	Headers    map[string]string `json:"http_headers"`
	Note       string            `json:"format_note"`
	DRM        any               `json:"has_drm"`
	LangPref   float64           `json:"language_preference"`
	Language   string            `json:"language"`
	Range      string            `json:"dynamic_range"`
	Downloader struct {
		Chunk float64 `json:"http_chunk_size"`
	} `json:"downloader_options"`
	FragmentBase string `json:"fragment_base_url"`
	Fragments    []struct {
		URL  string `json:"url"`
		Path string `json:"path"`
	} `json:"fragments"`
}

type ytInfo struct {
	Extractor string            `json:"extractor_key"`
	Ext       string            `json:"ext"`
	Protocol  string            `json:"protocol"`
	Headers   map[string]string `json:"http_headers"`
	Type      string            `json:"_type"`
	ID        string            `json:"id"`
	Title     string            `json:"title"`
	Uploader  string            `json:"uploader"`
	Channel   string            `json:"channel"`
	Duration  float64           `json:"duration"`
	Thumbnail string            `json:"thumbnail"`
	Page      string            `json:"webpage_url"`
	URL       string            `json:"url"`
	IsLive    bool              `json:"is_live"`
	Formats   []ytFormat        `json:"formats"`
	Entries   []ytInfo          `json:"entries"`
}

// Codecs left blank on both sides (common outside YouTube, especially for
// HLS) mean yt-dlp didn't look inside: such a stream carries picture and sound.
func (f *ytFormat) unknownCodecs() bool { return f.VCodec == "" && f.ACodec == "" }
func (f *ytFormat) hasVideo() bool {
	return (f.VCodec != "" && f.VCodec != "none") || (f.unknownCodecs() && f.Ext != "mp3" && f.Ext != "m4a")
}
func (f *ytFormat) hasAudio() bool {
	return (f.ACodec != "" && f.ACodec != "none") || f.unknownCodecs()
}

// isHLS: a playlist of segments (.m3u8) rather than one file.
func (f *ytFormat) isHLS() bool { return f.Protocol == "m3u8_native" || f.Protocol == "m3u8" }

// isDASH: a list of fragments yt-dlp spelled out (http_dash_segments).
func (f *ytFormat) isDASH() bool { return f.Protocol == "http_dash_segments" && len(f.Fragments) > 0 }

// isSegmented: many pieces to fetch and stitch, rather than one file to split.
func (f *ytFormat) isSegmented() bool { return f.isHLS() || f.isDASH() }

// dashFrags turns yt-dlp's fragment list into pieces to fetch.
func (f *ytFormat) dashFrags() []hlsSeg {
	base, _ := url.Parse(f.FragmentBase)
	var out []hlsSeg
	for i, fr := range f.Fragments {
		u := fr.URL
		if u == "" && base != nil {
			if ref, err := url.Parse(fr.Path); err == nil {
				u = base.ResolveReference(ref).String()
			}
		}
		if u == "" {
			continue
		}
		out = append(out, hlsSeg{url: u, off: -1, seq: int64(i)})
	}
	return out
}

func (f *ytFormat) usable() bool {
	if f.URL == "" || f.Ext == "mhtml" || strings.Contains(f.Note, "storyboard") {
		return false
	}
	if b, ok := f.DRM.(bool); ok && b {
		return false
	}
	return f.Protocol == "https" || f.Protocol == "http" || f.Protocol == "" || f.isSegmented()
}

func (f *ytFormat) size(dur float64) int64 {
	switch {
	case f.Size > 0:
		return int64(f.Size)
	case f.SizeApprox > 0:
		return int64(f.SizeApprox)
	case f.TBR > 0 && dur > 0:
		return int64(f.TBR * 1000 / 8 * dur)
	}
	return -1
}

func codecName(c string) string {
	c = strings.ToLower(c)
	switch {
	case strings.HasPrefix(c, "avc1"), strings.HasPrefix(c, "h264"):
		return "H.264"
	case strings.HasPrefix(c, "vp09"), strings.HasPrefix(c, "vp9"):
		return "VP9"
	case strings.HasPrefix(c, "av01"):
		return "AV1"
	case strings.HasPrefix(c, "hev1"), strings.HasPrefix(c, "hvc1"):
		return "H.265"
	case strings.HasPrefix(c, "mp4a"):
		return "AAC"
	case c == "opus":
		return "Opus"
	case strings.HasPrefix(c, "ec-3"), strings.HasPrefix(c, "ac-3"):
		return "Dolby"
	}
	return strings.ToUpper(strings.SplitN(c, ".", 2)[0])
}

// VideoInfo is what the quality picker shows.
type VideoInfo struct {
	Site     string          `json:"site,omitempty"`
	Title    string          `json:"title"`
	Uploader string          `json:"uploader,omitempty"`
	Duration float64         `json:"duration,omitempty"`
	Thumb    string          `json:"thumb,omitempty"`
	Page     string          `json:"page"`
	Choices  []VideoChoice   `json:"choices,omitempty"`
	Default  string          `json:"default,omitempty"`
	Playlist []PlaylistEntry `json:"playlist,omitempty"`
	FFmpeg   bool            `json:"ffmpeg"`
	Live     bool            `json:"live,omitempty"`
}

type PlaylistEntry struct {
	URL      string  `json:"url"`
	Title    string  `json:"title"`
	Duration float64 `json:"duration,omitempty"`
}

// VideoChoice is one row of the quality picker.
type VideoChoice struct {
	Key         string `json:"key"`   // what to send back as "quality"
	Group       string `json:"group"` // video | audio
	Label       string `json:"label"` // 1080p
	Detail      string `json:"detail"`
	Size        int64  `json:"size"`
	NeedsFFmpeg bool   `json:"needsFFmpeg,omitempty"`
}

type infoCacheEntry struct {
	at   time.Time
	info *ytInfo
}

var ErrNeedsHelpers = errors.New("video pages need yt-dlp, which Glutton couldn't install on this computer — see Settings › Video components")

// ytdlp runs yt-dlp and decodes its JSON. Results are cached briefly so the quality
// picker and the download that follows don't ask twice.
func (m *Manager) ytdlp(ctx context.Context, page string, playlist, fresh bool) (*ytInfo, error) {
	key := fmt.Sprint(page, playlist)
	m.tools.mu.Lock()
	if e, ok := m.tools.info[key]; ok && !fresh && time.Since(e.at) < 3*time.Minute {
		m.tools.mu.Unlock()
		return e.info, nil
	}
	m.tools.mu.Unlock()
	bin, from := m.toolLocate("yt-dlp")
	if bin == "" {
		return nil, ErrNeedsHelpers
	}
	args := append([]string{"-J", "--no-warnings", "--no-progress", "--ignore-config", "--no-check-formats"}, m.spread.ytdlpProxyArgs()...)
	if playlist {
		args = append(args, "--flat-playlist", "--yes-playlist", "--playlist-end", "500")
	} else {
		args = append(args, "--no-playlist")
	}
	// Deno is found on the PATH (Glutton's tools folder is put first); Node has to be named.
	if m.toolPath("deno") == "" {
		if _, ok := m.nodeRuntime(); ok {
			args = append(args, "--js-runtimes", "node")
		}
	}
	run := func(args []string) ([]byte, string, error) {
		cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		cmd := noWindow(exec.CommandContext(cctx, bin, append(args, "--", page)...))
		cmd.Env = m.toolEnv()
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		err := cmd.Run()
		return out.Bytes(), errb.String(), err
	}
	out, stderr, err := run(args)
	if err != nil && strings.Contains(stderr, "no such option") && strings.Contains(stderr, "js-runtimes") {
		// An older yt-dlp: try again without the newer option.
		var trimmed []string
		for i := 0; i < len(args); i++ {
			if args[i] == "--js-runtimes" {
				i++
				continue
			}
			trimmed = append(trimmed, args[i])
		}
		out, stderr, err = run(trimmed)
	}
	if err != nil && ctx.Err() == nil && !strings.Contains(stderr, "ERROR:") {
		// Failed without saying why: try once more with nothing but the essentials.
		minimal := append([]string{"-J", "--ignore-config"}, m.spread.ytdlpProxyArgs()...)
		if playlist {
			minimal = append(minimal, "--flat-playlist")
		} else {
			minimal = append(minimal, "--no-playlist")
		}
		if o, e, er := run(minimal); er == nil {
			out, stderr, err = o, e, nil
		} else if strings.TrimSpace(e) != "" {
			stderr = e
		}
	}
	if err != nil && ctx.Err() == nil && from == "glutton" && m.selfUpdate(ctx, bin) {
		// Sites change often; a fresh yt-dlp usually fixes it.
		out, stderr, err = run(args)
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if m.dataDir != "" {
			os.MkdirAll(m.logsDir(), 0o755)
			os.WriteFile(filepath.Join(m.logsDir(), "yt-dlp-last-error.txt"), []byte(fmt.Sprintf("%s\n%s %s\n%v\n\n%s", time.Now().Format(time.RFC3339), bin, strings.Join(args, " "), err, stderr)), 0o644)
		}
		return nil, ytError(stderr, err)
	}
	var info ytInfo
	if err := json.Unmarshal(out, &info); err != nil {
		return nil, errors.New("yt-dlp gave an answer Glutton couldn't read")
	}
	m.tools.mu.Lock()
	if m.tools.info == nil {
		m.tools.info = map[string]infoCacheEntry{}
	}
	for k, e := range m.tools.info {
		if time.Since(e.at) > 3*time.Minute {
			delete(m.tools.info, k)
		}
	}
	m.tools.info[key] = infoCacheEntry{time.Now(), &info}
	m.tools.mu.Unlock()
	return &info, nil
}

// selfUpdate updates Glutton's own copy of yt-dlp, at most once an hour.
func (m *Manager) selfUpdate(ctx context.Context, bin string) bool {
	m.tools.mu.Lock()
	if time.Since(m.tools.updated) < time.Hour {
		m.tools.mu.Unlock()
		return false
	}
	m.tools.updated = time.Now()
	m.tools.mu.Unlock()
	cctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	out, err := noWindow(exec.CommandContext(cctx, bin, "-U")).CombinedOutput()
	return err == nil && strings.Contains(string(out), "Updated yt-dlp")
}

func ytError(stderr string, err error) error {
	msg := ""
	for _, l := range strings.Split(stderr, "\n") {
		if i := strings.Index(l, "ERROR:"); i >= 0 {
			msg = strings.TrimSpace(l[i+6:])
		}
	}
	msg = regexp.MustCompile(`^\[[^\]]+\] [A-Za-z0-9_-]+: `).ReplaceAllString(msg, "")
	low := strings.ToLower(msg)
	switch {
	case msg == "":
		// No ERROR line: keep what it did say, which is usually the real reason.
		var said []string
		for _, l := range strings.Split(strings.ReplaceAll(stderr, "\r", ""), "\n") {
			l = strings.TrimSpace(l)
			if l == "" || strings.HasPrefix(l, "WARNING:") || strings.HasPrefix(l, "[debug]") || strings.HasPrefix(l, "Traceback") || strings.HasPrefix(l, "File \"") {
				continue
			}
			said = append(said, l)
		}
		if len(said) > 2 {
			said = said[len(said)-2:]
		}
		if len(said) == 0 {
			return fmt.Errorf("yt-dlp stopped without saying why (%v) — Settings › Video components › Check components shows whether it runs at all, and Reinstall usually fixes it", err)
		}
		return fmt.Errorf("yt-dlp failed: %s", tail(strings.Join(said, " — "), 300))
	case strings.Contains(low, "sign in to confirm your age"), strings.Contains(low, "age-restricted"):
		return errors.New("the site only shows this video to signed-in adults, so it can't be downloaded without an account")
	case strings.Contains(low, "private video"):
		return errors.New("this video is private")
	case strings.Contains(low, "video unavailable"), strings.Contains(low, "has been removed"):
		return errors.New("the site says this video is unavailable")
	case strings.Contains(low, "sign in to confirm you"), strings.Contains(low, "not a bot"):
		return errors.New("YouTube is asking this connection to prove it isn't a bot — try again later or from another network")
	case strings.Contains(low, "members-only"), strings.Contains(low, "join this channel"):
		return errors.New("this video is for channel members only")
	case strings.Contains(low, "unsupported url"):
		return errors.New("yt-dlp didn't find a video it can read on this page")
	case strings.Contains(low, "premieres in"), strings.Contains(low, "live event will begin"):
		return errors.New("this video hasn't started yet")
	}
	return errors.New("yt-dlp: " + msg)
}

// VideoPageInfo describes a video page for the quality picker, or lists a playlist.
func (m *Manager) VideoPageInfo(ctx context.Context, page string, playlist bool) (*VideoInfo, error) {
	info, err := m.ytdlp(ctx, page, playlist, false)
	if err != nil {
		return nil, err
	}
	vi := &VideoInfo{Site: siteName(info, page), Title: info.Title, Uploader: firstNonEmpty(info.Uploader, info.Channel), Duration: info.Duration,
		Thumb: info.Thumbnail, Page: firstNonEmpty(info.Page, page), Live: info.IsLive}
	m.allowThumb(info.Thumbnail)
	if info.Type == "playlist" {
		for _, e := range info.Entries {
			u := e.URL
			if u == "" || !strings.HasPrefix(u, "http") {
				u = e.Page
			}
			if (u == "" || !strings.HasPrefix(u, "http")) && ytID.MatchString(e.ID) && VideoSite(page) == "YouTube" {
				u = "https://www.youtube.com/watch?v=" + e.ID
			}
			if !strings.HasPrefix(u, "http") {
				continue
			}
			vi.Playlist = append(vi.Playlist, PlaylistEntry{URL: u, Title: firstNonEmpty(e.Title, e.ID), Duration: e.Duration})
		}
		return vi, nil
	}
	vi.FFmpeg = m.toolPath("ffmpeg") != ""
	vi.Choices = videoChoices(info, vi.FFmpeg)
	if v, a, _, _, err := pickFormats(info, "auto", vi.FFmpeg); err == nil {
		vi.Default = "fmt:" + v.ID
		if a != nil {
			vi.Default += "+" + a.ID
		}
	}
	return vi, nil
}

// titleFilename turns a video title into a file name that reads like the title:
// "AC/DC: Live" becomes "AC-DC - Live", not "Live" or "AC_DC_ Live".
func titleFilename(t string) string {
	t = strings.NewReplacer(": ", " - ", ":", "-", "/", "-", "\\", "-", "|", "-", "?", "", "*", "", "\"", "'", "<", "", ">", "").Replace(t)
	t = strings.Join(strings.Fields(t), " ")
	if r := []rune(t); len(r) > 120 {
		t = strings.TrimSpace(string(r[:120]))
	}
	return sanitizeFilename(t)
}

func firstNonEmpty(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}

// ---------- choosing streams ----------

func (info *ytInfo) usable() []ytFormat {
	var out []ytFormat
	if len(info.Formats) == 0 && info.URL != "" { // a page with one plain file on it
		f := ytFormat{ID: "0", URL: info.URL, Ext: firstNonEmpty(info.Ext, "mp4"), Protocol: info.Protocol, Headers: info.Headers}
		if f.usable() {
			out = append(out, f)
		}
		return out
	}
	for _, f := range info.Formats {
		if f.usable() {
			out = append(out, f)
		}
	}
	// HLS is the fallback: keep an HLS stream only if no plain file offers as
	// much (Vimeo, say, has a 360p file but HD only as HLS). Plain files split
	// across many connections far better than a playlist of segments.
	var fileH float64
	fileAudio := false
	for _, f := range out {
		if !f.isSegmented() {
			if f.hasVideo() {
				fileH = max(fileH, f.Height)
			} else if f.hasAudio() {
				fileAudio = true
			}
		}
	}
	keep := out[:0]
	for _, f := range out {
		if f.isSegmented() && ((f.hasVideo() && f.Height <= fileH) || (!f.hasVideo() && fileAudio)) {
			continue
		}
		keep = append(keep, f)
	}
	return keep
}

// bestAudio picks the original-language audio track, preferring AAC when mp4 is wanted.
func bestAudio(fs []ytFormat, wantM4A bool, dur float64) *ytFormat {
	var best *ytFormat
	score := func(f *ytFormat) float64 {
		s := f.LangPref * 1000
		if strings.Contains(strings.ToLower(f.Note), "original") || strings.Contains(strings.ToLower(f.Note), "default") {
			s += 5000
		}
		if strings.Contains(strings.ToLower(f.Note), "drc") { // dynamic-range-compressed duplicates
			s -= 50
		}
		if wantM4A == (f.Ext == "m4a" || f.Ext == "mp4") {
			s += 10000
		}
		return s + math.Max(f.ABR, f.TBR)
	}
	for i := range fs {
		f := &fs[i]
		if !f.hasAudio() || f.hasVideo() {
			continue
		}
		if best == nil || score(f) > score(best) {
			best = f
		}
	}
	return best
}

func videoScore(f *ytFormat, preferH264 bool) float64 {
	s := f.Height*1000 + f.FPS*10
	if preferH264 && codecName(f.VCodec) == "H.264" {
		s += 500
	}
	if codecName(f.VCodec) == "AV1" && !preferH264 {
		s += 2 // same height: AV1 looks best per byte
	}
	if f.Range != "" && f.Range != "SDR" {
		s -= 1 // HDR plays oddly on many screens; only pick it when it is all there is
	}
	if f.isSegmented() {
		s -= 100 // same picture as one plain file: take the file, it splits better
	}
	return s + f.TBR/1e4
}

func containerFor(v, a *ytFormat) string {
	switch {
	case a == nil && v != nil:
		return v.Ext
	case v == nil && a != nil:
		return a.Ext
	case (v.Ext == "mp4" || v.Ext == "m4v") && (a.Ext == "m4a" || a.Ext == "mp4"):
		return "mp4"
	case v.Ext == "webm" && a.Ext == "webm":
		return "webm"
	}
	return "mkv"
}

// pickFormats turns a quality setting into one or two streams and an output container.
func pickFormats(info *ytInfo, quality string, ffmpeg bool) (v, a *ytFormat, container string, mp3 bool, err error) {
	fs := info.usable()
	if len(fs) == 0 {
		return nil, nil, "", false, errors.New("yt-dlp found no downloadable streams (live streams aren't supported)")
	}
	byID := map[string]*ytFormat{}
	for i := range fs {
		byID[fs[i].ID] = &fs[i]
	}
	if strings.HasPrefix(quality, "fmt:") {
		ids := strings.SplitN(strings.TrimPrefix(quality, "fmt:"), "+", 2)
		v = byID[ids[0]]
		if len(ids) == 2 {
			a = byID[ids[1]]
			if a == nil {
				return nil, nil, "", false, errors.New("that quality is no longer offered — choose again")
			}
		}
		if v == nil {
			return nil, nil, "", false, errors.New("that quality is no longer offered — choose again")
		}
		if !v.hasVideo() && a == nil { // audio only
			return nil, v, containerFor(nil, v), false, nil
		}
		if a != nil && !ffmpeg {
			return nil, nil, "", false, errors.New("joining video and audio needs ffmpeg — get it in Settings › Video components")
		}
		return v, a, containerFor(v, a), false, nil
	}
	switch quality {
	case "audio", "mp3":
		a = bestAudio(fs, true, info.Duration)
		if a == nil {
			return nil, nil, "", false, errors.New("this video has no separate audio stream")
		}
		if quality == "mp3" {
			if !ffmpeg {
				return nil, nil, "", false, errors.New("MP3 needs ffmpeg to convert the audio — get it in Settings › Video components")
			}
			return nil, a, "mp3", true, nil
		}
		return nil, a, containerFor(nil, a), false, nil
	}
	maxH, preferH264 := math.Inf(1), true
	switch quality {
	case "best":
		preferH264 = false
	case "2160", "1440", "1080", "720", "480", "360":
		fmt.Sscanf(quality, "%g", &maxH)
		preferH264 = maxH <= 1080
	default: // auto: the best that plays everywhere
		maxH = 1080
	}
	var bestV, bestMuxed *ytFormat
	for i := range fs {
		f := &fs[i]
		if !f.hasVideo() || f.Height > maxH {
			continue
		}
		if f.hasAudio() {
			if bestMuxed == nil || videoScore(f, preferH264) > videoScore(bestMuxed, preferH264) {
				bestMuxed = f
			}
			continue
		}
		if quality == "auto" && codecName(f.VCodec) != "H.264" && hasH264(fs, maxH) {
			continue
		}
		if bestV == nil || videoScore(f, preferH264) > videoScore(bestV, preferH264) {
			bestV = f
		}
	}
	if bestV != nil && ffmpeg && (bestMuxed == nil || bestV.Height > bestMuxed.Height) {
		a = bestAudio(fs, bestV.Ext == "mp4", info.Duration)
		if a != nil {
			return bestV, a, containerFor(bestV, a), false, nil
		}
	}
	if bestMuxed != nil {
		return bestMuxed, nil, containerFor(bestMuxed, nil), false, nil
	}
	if bestV != nil && !ffmpeg {
		return nil, nil, "", false, errors.New("this video comes as separate video and audio, which need ffmpeg to join — get it in Settings › Video components")
	}
	anyVideo := false
	for i := range fs {
		anyVideo = anyVideo || fs[i].hasVideo()
	}
	if !anyVideo { // a sound-only site (SoundCloud, Bandcamp…): the best sound
		if a = bestAudio(fs, true, info.Duration); a != nil {
			return nil, a, containerFor(nil, a), false, nil
		}
	}
	return nil, nil, "", false, errors.New("no stream matches that quality")
}

func hasH264(fs []ytFormat, maxH float64) bool {
	for i := range fs {
		if fs[i].hasVideo() && !fs[i].hasAudio() && fs[i].Height <= maxH && codecName(fs[i].VCodec) == "H.264" {
			return true
		}
	}
	return false
}

func describe(v, a *ytFormat, container string, mp3 bool) string {
	var parts []string
	if v != nil {
		d := fmt.Sprintf("%gp", v.Height)
		if v.FPS > 30 {
			d += fmt.Sprintf("%g", math.Round(v.FPS))
		}
		parts = append(parts, d+" "+codecName(v.VCodec))
	}
	if a != nil {
		ad := codecName(a.ACodec)
		if a.ABR > 0 {
			ad += fmt.Sprintf(" %.0fk", a.ABR)
		}
		if v == nil {
			ad = "audio " + ad
		}
		parts = append(parts, ad)
	}
	out := strings.Join(parts, " + ")
	if mp3 {
		out += ", converted to MP3"
	}
	return out + " (" + strings.ToUpper(container) + ")"
}

// videoChoices lists one row per height plus audio-only rows, largest first.
func videoChoices(info *ytInfo, ffmpeg bool) []VideoChoice {
	fs := info.usable()
	byH := map[float64]*ytFormat{}
	for i := range fs {
		f := &fs[i]
		if !f.hasVideo() || f.Height <= 0 {
			continue
		}
		// One row per height. At 1080p and below H.264 wins (plays everywhere); above, the best codec.
		cur := byH[f.Height]
		pref := f.Height <= 1080
		better := cur == nil || videoScore(f, pref) > videoScore(cur, pref)
		if cur != nil && f.hasAudio() != cur.hasAudio() {
			better = !f.hasAudio() && ffmpeg || f.hasAudio() && !ffmpeg
		}
		if better {
			byH[f.Height] = f
		}
	}
	var hs []float64
	for h := range byH {
		hs = append(hs, h)
	}
	sort.Sort(sort.Reverse(sort.Float64Slice(hs)))
	var out []VideoChoice
	for _, h := range hs {
		v := byH[h]
		c := VideoChoice{Group: "video", Label: fmt.Sprintf("%gp", h)}
		if v.FPS > 30 {
			c.Label += fmt.Sprintf("%g", math.Round(v.FPS))
		}
		if v.hasAudio() {
			c.Key, c.Size = "fmt:"+v.ID, v.size(info.Duration)
			c.Detail = fmt.Sprintf("%s · %s, sound included", strings.ToUpper(v.Ext), codecName(v.VCodec))
		} else {
			a := bestAudio(fs, v.Ext == "mp4", info.Duration)
			if a == nil {
				continue
			}
			ct := containerFor(v, a)
			c.Key = "fmt:" + v.ID + "+" + a.ID
			c.Size = v.size(info.Duration) + a.size(info.Duration)
			c.Detail = fmt.Sprintf("%s · %s + %s", strings.ToUpper(ct), codecName(v.VCodec), codecName(a.ACodec))
			if v.Range != "" && v.Range != "SDR" {
				c.Detail += " · " + v.Range
			}
			c.NeedsFFmpeg = !ffmpeg
		}
		out = append(out, c)
	}
	if a := bestAudio(fs, true, info.Duration); a != nil {
		out = append(out, VideoChoice{Key: "fmt:" + a.ID, Group: "audio", Label: "Audio",
			Detail: fmt.Sprintf("%s · %s %.0fk", strings.ToUpper(a.Ext), codecName(a.ACodec), a.ABR), Size: a.size(info.Duration)})
		out = append(out, VideoChoice{Key: "mp3", Group: "audio", Label: "MP3", Detail: "Converted from the best audio, plays on anything",
			Size: int64(info.Duration * 190 * 1000 / 8), NeedsFFmpeg: !ffmpeg})
	}
	return out
}

// ---------- running ----------

func (d *Download) newKid(role, format, desc, file string, est int64) *videoKid {
	page := ""
	if d.opts.Video != nil {
		page = d.opts.Video.Page
	}
	c := &Download{ID: d.ID + "-" + role, mgr: d.mgr, dir: d.dir, filename: file, size: -1, opts: Options{URLs: []string{page}},
		workers: map[int]*worker{}, kind: "http", status: StatusQueued, addedAt: time.Now()}
	return &videoKid{d: c, role: role, format: format, desc: desc, est: est}
}

func (d *Download) restoreKidsLocked() {
	if len(d.vid.kids) > 0 || d.opts.Video == nil {
		return
	}
	for _, st := range d.opts.Video.Streams {
		k := d.newKid(st.Role, st.Format, st.Desc, st.File, st.Est)
		c := k.d
		c.size, c.rangeOK, c.probed, c.etag, c.lastMod = st.Size, st.RangeOK, st.Probed, st.ETag, st.LastMod
		c.done.Store(st.Done)
		for _, s := range st.Segs {
			c.segs = append(c.segs, &segment{start: s[0], pos: s[0], end: s[1]})
		}
		if len(st.Segs) > 0 {
			c.dur, c.durSet = durable{segs: st.Segs, done: st.Done}, true
		}
		k.finished = st.Finished
		if st.Finished {
			c.status = StatusDone
		}
		d.vid.kids = append(d.vid.kids, k)
	}
}

// streamStatesLocked snapshots the streams for saving (caller holds d.mu; locks each stream).
func (d *Download) streamStatesLocked() []StreamState {
	var out []StreamState
	for _, k := range d.vid.kids {
		c := k.d
		c.mu.Lock()
		st := StreamState{Role: k.role, Format: k.format, Desc: k.desc, File: c.filename, Est: k.est, Size: c.size,
			RangeOK: c.rangeOK, Probed: c.probed, ETag: c.etag, LastMod: c.lastMod, Finished: k.finished}
		st.Segs, st.Done = c.savedLocked()
		c.mu.Unlock()
		out = append(out, st)
	}
	return out
}

func (d *Download) removeStreamFilesLocked() {
	for _, k := range d.vid.kids {
		os.Remove(k.d.partPath())
		os.Remove(k.d.finalPath())
		k.d.segFlush.Wait() // a paused stream's last flush of its pieces (segdurable.go)
		os.RemoveAll(k.d.partPath() + ".segs")
	}
}

func (d *Download) runVideo() {
	d.mu.Lock()
	spec := *d.opts.Video
	quality := d.opts.Quality
	d.status = StatusProbing
	d.restoreKidsLocked()
	d.mu.Unlock()
	d.mgr.markDirty()
	fail := func(err error) {
		if d.ctx.Err() == nil {
			d.event("error", "%s", err.Error())
			d.setError(err.Error())
		}
	}

	// First video download: install what's missing (yt-dlp, Deno, ffmpeg), then carry on.
	var missing []string
	for _, n := range toolNames {
		if d.mgr.toolPath(n) == "" && !(n == "deno" && d.mgr.hasNode()) {
			if _, can := toolAssetFor(n, runtime.GOOS, runtime.GOARCH); can {
				missing = append(missing, n)
			}
		}
	}
	if len(missing) > 0 {
		mb := 0
		for _, n := range missing {
			mb += approxMB(n, runtime.GOOS)
		}
		d.mu.Lock()
		d.phase = "installing"
		d.eventLocked("info", "Installing what video downloads need: %s (about %d MB, only this once)", strings.Join(missing, ", "), mb)
		d.mu.Unlock()
		err := d.mgr.EnsureTools(d.ctx, missing, nil)
		d.mu.Lock()
		d.phase = ""
		if err == nil {
			d.eventLocked("done", "Installed %s", strings.Join(missing, ", "))
		}
		d.mu.Unlock()
		if err != nil && d.mgr.toolPath("yt-dlp") == "" {
			fail(err)
			return
		}
		if err != nil {
			d.event("info", "%s — carrying on without it", err.Error())
		}
	}
	d.event("info", "Asking yt-dlp where this video's streams are…")

	info, err := d.mgr.ytdlp(d.ctx, spec.Page, false, false) // a cached answer is minutes old at most; addresses last hours
	if err != nil {
		fail(err)
		return
	}
	if info.Type == "playlist" {
		fail(errors.New("this link is a playlist — paste it and choose Pick videos"))
		return
	}
	if info.IsLive {
		fail(errors.New("live streams can't be downloaded while they're live"))
		return
	}
	ffmpeg := d.mgr.toolPath("ffmpeg")
	fs := info.usable()
	byID := map[string]*ytFormat{}
	for i := range fs {
		byID[fs[i].ID] = &fs[i]
	}

	d.mu.Lock()
	// Streams already chosen (resuming): they must still be on offer, or we choose again.
	for _, k := range d.vid.kids {
		if byID[k.format] == nil {
			d.eventLocked("info", "The site no longer offers the stream chosen before — choosing again")
			d.removeStreamFilesLocked()
			d.vid.kids = nil
			break
		}
	}
	needName := false
	if len(d.vid.kids) == 0 {
		v, a, container, mp3, err := pickFormats(info, quality, ffmpeg != "")
		if err != nil {
			d.mu.Unlock()
			fail(err)
			return
		}
		spec.ID, spec.Title, spec.Uploader, spec.Thumb, spec.Duration = info.ID, info.Title, firstNonEmpty(info.Uploader, info.Channel), info.Thumbnail, info.Duration
		spec.Site = siteName(info, spec.Page)
		d.mgr.allowThumb(info.Thumbnail)
		spec.Container, spec.MP3, spec.Choice = container, mp3, describe(v, a, container, mp3)
		stem := titleFilename(firstNonEmpty(info.Title, info.ID, "video"))
		add := func(role string, f *ytFormat) {
			desc := describe(f, nil, f.Ext, false)
			if role == "audio" {
				desc = strings.TrimPrefix(describe(nil, f, f.Ext, false), "audio ")
			}
			file := fmt.Sprintf("%s.f%s.%s", stem, sanitizeFilename(f.ID), f.Ext)
			d.vid.kids = append(d.vid.kids, d.newKid(role, f.ID, desc, file, f.size(info.Duration)))
		}
		switch {
		case v != nil && a != nil:
			add("video", v)
			add("audio", a)
		case v != nil:
			add("both", v)
		default:
			add("audio", a)
		}
		needName = d.opts.Filename == "" || d.filename == ""
		d.eventLocked("info", "Chose %s for “%s”", spec.Choice, firstNonEmpty(info.Title, info.ID))
	}
	// Fresh signed addresses for every stream, every run.
	spec.HLS = false
	for _, k := range d.vid.kids {
		f := byID[k.format]
		k.seg, k.frags = "", nil
		switch {
		case f.isHLS():
			k.seg = "hls"
		case f.isDASH():
			k.seg, k.frags = "dash", f.dashFrags()
		}
		spec.HLS = spec.HLS || k.seg != ""
		c := k.d
		c.mu.Lock()
		hdr := map[string]string{}
		for h, v := range f.Headers {
			if !strings.EqualFold(h, "Accept-Encoding") {
				hdr[h] = v
			}
		}
		chunk := int64(f.Downloader.Chunk)
		if chunk <= 0 && strings.Contains(f.URL, "googlevideo.com") {
			chunk = 10 << 20
		}
		c.opts = Options{URLs: []string{f.URL}, Headers: hdr, ChunkSize: chunk, NoHunt: true,
			MaxConns: d.opts.MaxConns, InitConns: d.opts.InitConns, RateLimit: d.opts.RateLimit}
		c.mirrors, c.resolved, c.dir = nil, "", d.dir
		c.mu.Unlock()
	}
	spec.Streams = nil
	d.opts.Video = &spec
	d.mu.Unlock()

	if needName {
		want := firstNonEmpty(d.opts.Filename, titleFilename(firstNonEmpty(spec.Title, spec.ID, "video"))+"."+spec.Container)
		if d.opts.Filename != "" && filepath.Ext(want) == "" {
			want += "." + spec.Container
		}
		name := filepath.Base(uniquePath(filepath.Join(d.dir, sanitizeFilename(want)), d.mgr.pathTakenBy(d)))
		d.mu.Lock()
		d.filename = name
		d.mu.Unlock()
	}
	if err := os.MkdirAll(d.dir, 0o755); err != nil {
		fail(fmt.Errorf("cannot create folder: %w", err))
		return
	}

	// Download the streams side by side.
	d.mu.Lock()
	kids := append([]*videoKid(nil), d.vid.kids...)
	d.status = StatusRunning
	d.startedAt, d.secAt = time.Now(), time.Now()
	d.g = d.mgr.greed()
	d.mu.Unlock()
	errCh := make(chan error, len(kids))
	var wg sync.WaitGroup
	for _, k := range kids {
		if k.finished {
			continue
		}
		c := k.d
		c.mu.Lock()
		c.ctx, c.cancel = context.WithCancel(d.ctx)
		c.fatalCh = make(chan error, 1)
		c.wake = make(chan struct{}, 1)
		c.errMsg, c.failStreak = "", 0
		c.status = StatusProbing
		c.mu.Unlock()
		wg.Add(1)
		go func(k *videoKid) {
			defer wg.Done()
			c := k.d
			defer func() {
				c.mu.Lock()
				c.cancel = nil
				if c.first != nil {
					c.first.Body.Close()
					c.firstCancel()
					c.first = nil
				}
				c.mu.Unlock()
			}()
			if k.seg != "" {
				run := c.runHLS
				if k.seg == "dash" {
					run = func() error { return c.runDASH(k.frags) }
				}
				if err := run(); err != nil {
					if c.ctx.Err() == nil {
						errCh <- fmt.Errorf("%s stream: %w", k.role, err)
					}
					return
				}
			} else if err := c.prepare(); err != nil {
				if c.ctx.Err() == nil {
					errCh <- fmt.Errorf("%s stream: %w", k.role, err)
				}
				return
			} else if !c.loop() {
				c.mu.Lock()
				st, msg := c.status, c.errMsg
				c.mu.Unlock()
				if st == StatusError {
					errCh <- fmt.Errorf("%s stream: %s", k.role, msg)
				}
				return
			}
			c.releaseFile() // joined into the video next, then deleted: no need to flush
			if err := os.Rename(c.partPath(), c.finalPath()); err != nil {
				errCh <- fmt.Errorf("could not keep the %s stream: %w", k.role, err)
				return
			}
			c.mu.Lock()
			c.status, c.finishedAt = StatusDone, time.Now()
			c.mu.Unlock()
			d.mu.Lock()
			k.finished = true
			d.eventLocked("done", "%s stream finished: %s", strings.ToUpper(k.role[:1])+k.role[1:], HumanBytes(float64(c.done.Load())))
			d.mu.Unlock()
			d.mgr.markDirty()
		}(k)
	}
	allDone := make(chan struct{})
	go func() { wg.Wait(); close(allDone) }()
	t := time.NewTicker(tick)
	defer t.Stop()
	last := time.Now()
	for running := true; running; {
		select {
		case err := <-errCh:
			for _, k := range kids {
				k.d.mu.Lock()
				if k.d.cancel != nil {
					k.d.cancel()
				}
				k.d.mu.Unlock()
			}
			<-allDone
			d.videoTick(time.Now(), time.Since(last).Seconds())
			fail(err)
			return
		case <-allDone:
			running = false
		case now := <-t.C:
			d.videoTick(now, now.Sub(last).Seconds())
			last = now
		}
	}
	d.videoTick(time.Now(), time.Since(last).Seconds())
	if d.ctx.Err() != nil {
		return // paused: progress is kept
	}
	d.mu.Lock()
	for _, k := range kids {
		if !k.finished {
			d.mu.Unlock()
			return
		}
	}
	d.mu.Unlock()
	if err := d.joinStreams(); err != nil {
		fail(err)
	}
}

// videoTick adds up the streams' progress into the parent download.
func (d *Download) videoTick(now time.Time, dt float64) {
	d.mu.Lock()
	kids := append([]*videoKid(nil), d.vid.kids...)
	d.mu.Unlock()
	var size, done int64
	var speed float64
	steals, evictions, peak := 0, 0, 0
	for _, k := range kids {
		c := k.d
		c.mu.Lock()
		steals += c.steals
		evictions += c.evictions
		peak += max(c.peakConns, int(c.segPeak.Load()))
		if c.size > 0 {
			size += c.size
		} else if k.est > 0 {
			size += k.est
		}
		done += c.done.Load()
		if c.status == StatusRunning {
			speed += c.speed
		}
		c.mu.Unlock()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if size > 0 {
		d.size = size
	}
	d.done.Store(done)
	d.speed = speed
	d.steals, d.evictions, d.peakConns = steals, evictions, max(d.peakConns, peak)
	d.activeSecs += dt
	if now.Sub(d.secAt) >= time.Second {
		d.history = append(d.history, speed)
		if len(d.history) > 90 {
			d.history = d.history[len(d.history)-90:]
		}
		d.secAt = now
	}
}

// joinStreams makes the final file: ffmpeg joins video and audio (or converts to MP3);
// a single stream is just renamed.
func (d *Download) joinStreams() error {
	d.mu.Lock()
	spec := *d.opts.Video
	var files []string
	var roles []string
	for _, k := range d.vid.kids {
		files = append(files, k.d.finalPath())
		roles = append(roles, k.role)
	}
	out := d.finalPath()
	d.mu.Unlock()
	if _, err := os.Stat(out); err == nil {
		out = uniquePath(out, nil)
	}
	ffmpeg := d.mgr.toolPath("ffmpeg")
	needFF := len(files) > 1 || spec.MP3
	if needFF && ffmpeg == "" {
		return errors.New("joining video and audio needs ffmpeg — get it in Settings › Video components, then choose Try again")
	}
	if ffmpeg == "" && spec.HLS { // stitched HLS segments without ffmpeg: say what it is
		out = strings.TrimSuffix(out, filepath.Ext(out)) + ".ts"
		if _, err := os.Stat(out); err == nil {
			out = uniquePath(out, nil)
		}
	}
	if ffmpeg == "" || (len(files) == 1 && !spec.MP3 && roles[0] == "both" && !spec.HLS) {
		if err := os.Rename(files[0], out); err != nil {
			return fmt.Errorf("could not move the finished file into place: %w", err)
		}
	} else {
		d.mu.Lock()
		d.status, d.phase = StatusVerifying, "joining"
		switch {
		case spec.MP3:
			d.eventLocked("info", "Converting the audio to MP3 with ffmpeg…")
		case len(files) > 1:
			d.eventLocked("info", "Joining video and audio with ffmpeg — copying the streams, no re-encoding")
		case spec.HLS:
			d.eventLocked("info", "Putting the stream's segments into one %s with ffmpeg — copying, no re-encoding", strings.ToUpper(spec.Container))
		default:
			d.eventLocked("info", "Tidying the audio file's container with ffmpeg (no re-encoding)")
		}
		d.mu.Unlock()
		d.mgr.markDirty()
		tmp := out + ".joining"
		args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y"}
		for _, f := range files {
			args = append(args, "-i", f)
		}
		if spec.MP3 {
			args = append(args, "-vn", "-c:a", "libmp3lame", "-q:a", "2")
		} else if len(files) > 1 {
			args = append(args, "-map", "0:v:0", "-map", "1:a:0", "-c", "copy")
		} else {
			args = append(args, "-c", "copy")
		}
		if spec.Title != "" {
			args = append(args, "-metadata", "title="+spec.Title)
		}
		if spec.Uploader != "" {
			args = append(args, "-metadata", "artist="+spec.Uploader)
		}
		format := map[string]string{"mp4": "mp4", "m4a": "mp4", "webm": "webm", "mkv": "matroska", "mp3": "mp3"}[spec.Container]
		if format == "" {
			format = "matroska"
		}
		if format == "mp4" {
			args = append(args, "-movflags", "+faststart")
		}
		args = append(args, "-f", format, tmp)
		cmd := noWindow(exec.CommandContext(d.ctx, ffmpeg, args...))
		msg, err := cmd.CombinedOutput()
		if err != nil {
			os.Remove(tmp)
			if d.ctx.Err() != nil {
				return nil
			}
			m := strings.TrimSpace(string(msg))
			if i := strings.LastIndex(m, "\n"); i >= 0 {
				m = m[i+1:]
			}
			return fmt.Errorf("ffmpeg couldn't join the streams: %s", firstNonEmpty(m, err.Error()))
		}
		if err := os.Rename(tmp, out); err != nil {
			return fmt.Errorf("could not move the finished file into place: %w", err)
		}
		for _, f := range files {
			os.Remove(f)
		}
	}
	fi, err := os.Stat(out)
	if err != nil {
		return err
	}
	d.mu.Lock()
	d.filename = filepath.Base(out)
	d.size = fi.Size()
	d.done.Store(fi.Size())
	d.status, d.phase, d.finishedAt, d.speed = StatusDone, "", time.Now(), 0
	el := d.activeSecs
	// Keep what the streams said (they're about to go).
	for _, k := range d.vid.kids {
		label := map[string]string{"video": "Video", "audio": "Audio", "both": "Stream"}[k.role]
		k.d.mu.Lock()
		for _, e := range k.d.events {
			e.M = label + ": " + e.M
			d.events = append(d.events, e)
		}
		k.d.mu.Unlock()
	}
	sort.SliceStable(d.events, func(i, j int) bool { return d.events[i].T < d.events[j].T })
	d.eventLocked("done", "Finished: %s, %s in %.1fs", d.filename, HumanBytes(float64(fi.Size())), el)
	d.vid.kids = nil
	if d.opts.Video != nil {
		v := *d.opts.Video
		v.Streams = nil
		d.opts.Video = &v
	}
	d.mu.Unlock()
	d.mgr.markDirty()
	d.mgr.notifyDone(d)
	return nil
}

// ---------- views ----------

// StreamView is one stream in the Under the hood tab.
type StreamView struct {
	Role  string  `json:"role"`
	Desc  string  `json:"desc"`
	Size  int64   `json:"size"`
	Done  int64   `json:"done"`
	Speed float64 `json:"speed"`
	Conns int     `json:"conns"`
	State string  `json:"state"`
}

// VideoView describes the page a video download came from.
type VideoView struct {
	Page     string  `json:"page"`
	Title    string  `json:"title,omitempty"`
	Uploader string  `json:"uploader,omitempty"`
	Thumb    string  `json:"thumb,omitempty"`
	Duration float64 `json:"duration,omitempty"`
	Choice   string  `json:"choice,omitempty"`
	Site     string  `json:"site,omitempty"`
}

// videoViewLocked fills in a video download's view from its streams (caller holds d.mu).
func (d *Download) videoViewLocked(v *View, detail bool) {
	spec := d.opts.Video
	if spec != nil {
		v.URL = spec.Page
		v.Video = &VideoView{Page: spec.Page, Title: spec.Title, Uploader: spec.Uploader, Thumb: spec.Thumb, Duration: spec.Duration, Choice: spec.Choice, Site: spec.Site}
		if v.Filename == "" {
			v.Filename = firstNonEmpty(spec.Title, strings.TrimSpace(spec.Site+" video"))
		}
	}
	if d.filename != "" {
		v.Path = d.finalPath()
	}
	v.Phase = d.phase
	v.Media = d.status == StatusDone && IsMedia(d.filename)
	if d.status == StatusRunning {
		v.Speed = d.speed
		if d.speed > 1 && d.size > 0 {
			v.ETA = float64(d.size-v.Done) / d.speed
		}
	}
	if d.activeSecs > 0 {
		v.AvgSpeed = float64(v.Done) / d.activeSecs
	}
	if detail {
		v.History = append([]float64(nil), d.history...)
	}
	if len(d.vid.kids) == 0 {
		if detail && d.status == StatusDone && d.size > 0 {
			n := int(min(max(d.size/(256<<10), 64), 1024))
			v.Map = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{10}, n))
		}
		return
	}
	var total int64
	sizes := make([]int64, len(d.vid.kids))
	for i, k := range d.vid.kids {
		k.d.mu.Lock()
		sizes[i] = k.d.size
		k.d.mu.Unlock()
		if sizes[i] <= 0 {
			sizes[i] = max(k.est, 1)
		}
		total += sizes[i]
	}
	nc := int(min(max(total/(256<<10), 64), 1024))
	var cells, acts []byte
	var events []Event
	for i, k := range d.vid.kids {
		kv := k.d.View(detail)
		v.Conns += kv.Conns
		v.Target += kv.Target
		v.MaxConns += kv.MaxConns
		if v.Phase == "" && k.role != "audio" {
			v.Phase = kv.Phase
		}
		v.RangeOK = v.RangeOK || kv.RangeOK
		state := "waiting"
		switch {
		case k.finished:
			state = "done"
		case kv.Status == StatusRunning:
			state = "downloading"
		case kv.Status == StatusProbing:
			state = "connecting"
		case kv.Status == StatusError:
			state = "failed"
		}
		v.Streams = append(v.Streams, StreamView{Role: k.role, Desc: k.desc, Size: kv.Size, Done: kv.Done, Speed: kv.Speed, Conns: kv.Conns, State: state})
		if !detail {
			continue
		}
		for _, c := range kv.ConnList {
			c.Host = k.role
			v.ConnList = append(v.ConnList, c)
		}
		label := map[string]string{"video": "Video", "audio": "Audio", "both": "Stream"}[k.role]
		for _, e := range kv.Events {
			e.M = label + ": " + e.M
			events = append(events, e)
		}
		n := int(math.Round(float64(nc) * float64(sizes[i]) / float64(total)))
		if i == len(d.vid.kids)-1 {
			n = nc - len(cells)
		}
		n = max(n, 1)
		k.d.mu.Lock()
		var kc, ka []byte
		if k.finished {
			kc, ka = bytes.Repeat([]byte{10}, n), make([]byte, n)
		} else {
			kc, ka = k.d.httpCellsN(n)
		}
		k.d.mu.Unlock()
		cells = append(cells, kc...)
		acts = append(acts, ka...)
	}
	if detail {
		events = append(events, d.events...)
		sort.SliceStable(events, func(i, j int) bool { return events[i].T < events[j].T })
		if len(events) > 80 {
			events = events[len(events)-80:]
		}
		v.Events = events
		v.Map, v.Act = base64.StdEncoding.EncodeToString(cells), base64.StdEncoding.EncodeToString(acts)
	}
}
