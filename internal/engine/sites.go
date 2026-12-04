package engine

import (
	"net/url"
	"path"
	"strings"
	"sync"
	"time"
)

// Video sites Glutton recognises from the link alone. Any of the many
// sites yt-dlp reads works, these just skip a step: for other pages, the
// "Look for a video" button asks yt-dlp first.
var videoSites = []struct{ host, name string }{
	{"vimeo.com", "Vimeo"}, {"twitch.tv", "Twitch"}, {"x.com", "X"}, {"twitter.com", "X"},
	{"tiktok.com", "TikTok"}, {"instagram.com", "Instagram"}, {"facebook.com", "Facebook"}, {"fb.watch", "Facebook"},
	{"reddit.com", "Reddit"}, {"v.redd.it", "Reddit"}, {"soundcloud.com", "SoundCloud"}, {"bandcamp.com", "Bandcamp"},
	{"dailymotion.com", "Dailymotion"}, {"dai.ly", "Dailymotion"}, {"bilibili.com", "Bilibili"}, {"b23.tv", "Bilibili"},
	{"nicovideo.jp", "Niconico"}, {"rumble.com", "Rumble"}, {"odysee.com", "Odysee"}, {"streamable.com", "Streamable"},
	{"kick.com", "Kick"}, {"mixcloud.com", "Mixcloud"}, {"ted.com", "TED"}, {"bsky.app", "Bluesky"},
	{"threads.net", "Threads"}, {"loom.com", "Loom"}, {"bitchute.com", "BitChute"}, {"vk.com", "VK"},
	{"9gag.com", "9GAG"}, {"imdb.com", "IMDb"}, {"arte.tv", "ARTE"}, {"bbc.co.uk", "BBC"}, {"cnn.com", "CNN"},
	{"pbs.org", "PBS"}, {"nhk.or.jp", "NHK"}, {"zdf.de", "ZDF"}, {"ardmediathek.de", "ARD"}, {"weibo.com", "Weibo"},
	{"douyin.com", "Douyin"}, {"youku.com", "Youku"}, {"peertube.tv", "PeerTube"}, {"vidio.com", "Vidio"},
}

// Links that are plain files go to the download engine, wherever they are.
var fileExts = map[string]bool{".mp4": true, ".m4v": true, ".webm": true, ".mkv": true, ".mov": true, ".avi": true,
	".mp3": true, ".m4a": true, ".flac": true, ".wav": true, ".ogg": true, ".opus": true, ".zip": true, ".7z": true,
	".rar": true, ".iso": true, ".jpg": true, ".jpeg": true, ".png": true, ".gif": true, ".webp": true, ".pdf": true,
	".exe": true, ".dmg": true, ".gz": true, ".xz": true, ".torrent": true}

// VideoSite names the video site a link is a page of, or "".
func VideoSite(u string) string {
	pu, err := url.Parse(strings.TrimSpace(u))
	if err != nil || (pu.Scheme != "http" && pu.Scheme != "https") {
		return ""
	}
	h := strings.TrimPrefix(strings.ToLower(pu.Hostname()), "www.")
	p := pu.Path
	switch h {
	case "youtu.be":
		if ytID.MatchString(strings.Trim(p, "/")) {
			return "YouTube"
		}
		return ""
	case "youtube.com", "m.youtube.com", "music.youtube.com", "youtube-nocookie.com":
		switch {
		case p == "/watch" && pu.Query().Get("v") != "",
			p == "/playlist" && pu.Query().Get("list") != "",
			strings.HasPrefix(p, "/shorts/"), strings.HasPrefix(p, "/live/"), strings.HasPrefix(p, "/embed/"):
			return "YouTube"
		}
		return ""
	}
	ext := strings.ToLower(path.Ext(p))
	if ext == ".m3u8" {
		return "HLS stream" // yt-dlp reads a bare playlist too
	}
	if fileExts[ext] || strings.Trim(p, "/") == "" {
		return "" // a plain file, or a site's front page
	}
	for _, s := range videoSites {
		if h == s.host || strings.HasSuffix(h, "."+s.host) {
			return s.name
		}
	}
	return ""
}

// siteName is what to call the site a video came from.
func siteName(info *ytInfo, page string) string {
	if s := VideoSite(page); s != "" && s != "HLS stream" {
		return s
	}
	switch e := info.Extractor; {
	case e == "", e == "Generic":
		if pu, err := url.Parse(page); err == nil && pu.Hostname() != "" {
			return strings.TrimPrefix(pu.Hostname(), "www.")
		}
		return ""
	case e == "Youtube" || strings.HasPrefix(e, "Youtube"):
		return "YouTube"
	default:
		return e
	}
}

// Thumbnails are relayed through Glutton (the page may only load images from
// it), but only the exact addresses yt-dlp reported, never anything else.
var thumbs = struct {
	sync.Mutex
	ok map[string]time.Time
}{ok: map[string]time.Time{}}

func (m *Manager) allowThumb(u string) {
	if !strings.HasPrefix(u, "https://") {
		return
	}
	thumbs.Lock()
	defer thumbs.Unlock()
	for k, t := range thumbs.ok {
		if time.Since(t) > 24*time.Hour {
			delete(thumbs.ok, k)
		}
	}
	thumbs.ok[u] = time.Now()
}

// ThumbAllowed reports whether u is a thumbnail yt-dlp reported recently.
func ThumbAllowed(u string) bool {
	thumbs.Lock()
	defer thumbs.Unlock()
	_, ok := thumbs.ok[u]
	return ok
}
