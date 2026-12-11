package torrent

import (
	"crypto/sha1"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// File is one file inside a torrent, at Offset within the concatenated data.
type File struct {
	Path   []string `json:"path"`
	Length int64    `json:"length"`
	Offset int64    `json:"offset"`
}

// Info is the parsed info dictionary.
type Info struct {
	Name        string
	PieceLength int64
	Pieces      []byte // 20 bytes per piece
	Files       []File
	Total       int64
	Private     bool
	Raw         []byte
	MultiFile   bool
}

func (in *Info) NumPieces() int { return len(in.Pieces) / 20 }

func (in *Info) PieceLen(i int) int64 {
	if i == in.NumPieces()-1 {
		if r := in.Total - int64(i)*in.PieceLength; r > 0 {
			return r
		}
	}
	return in.PieceLength
}

func (in *Info) PieceHash(i int) []byte { return in.Pieces[i*20 : i*20+20] }

// Meta is what we know about a torrent: from a .torrent file or a magnet link.
type Meta struct {
	InfoHash    [20]byte
	Info        *Info // nil until metadata is known (magnet)
	Trackers    []string
	WebSeeds    []string
	DisplayName string
	Peers       []string
	Source      string // xs= exact source (.torrent URL)
}

func (m *Meta) Name() string {
	if m.Info != nil {
		return m.Info.Name
	}
	if m.DisplayName != "" {
		return m.DisplayName
	}
	return hex.EncodeToString(m.InfoHash[:])
}

func (m *Meta) HexHash() string { return hex.EncodeToString(m.InfoHash[:]) }

// Magnet returns a magnet link for the torrent.
func (m *Meta) Magnet() string {
	v := url.Values{}
	v.Set("xt", "urn:btih:"+m.HexHash())
	if n := m.Name(); n != "" {
		v.Set("dn", n)
	}
	s := "magnet:?" + v.Encode()
	for _, t := range m.Trackers {
		s += "&tr=" + url.QueryEscape(t)
	}
	return s
}

// cleanComponent makes one part of a path from a torrent safe to create on
// any system: no separators or characters Windows refuses, valid UTF-8, no
// "." or "..", no trailing dots or spaces (Windows drops them, so the name
// would mean something else), not a Windows device name, at most 200 bytes.
func cleanComponent(s string) string {
	s = strings.ToValidUTF8(s, "_")
	s = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 || strings.ContainsRune(`/\:*?"<>|`, r) {
			return '_'
		}
		return r
	}, s)
	s = strings.TrimRight(strings.TrimSpace(s), ". ")
	if len(s) > 200 {
		cut := 200
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut-- // don't split a character
		}
		s = strings.TrimRight(s[:cut], ". ")
	}
	if s == "" {
		return "_"
	}
	if WindowsReserved(s) {
		s = "_" + s
	}
	return s
}

// WindowsReserved reports whether name is a device on Windows (CON, NUL,
// COM1, LPT¹...), with or without an extension: such a "file" can't be created.
func WindowsReserved(name string) bool {
	base, _, _ := strings.Cut(name, ".")
	base = strings.ToUpper(strings.TrimRight(base, " "))
	switch base {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
		return true
	}
	if len(base) > 3 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) {
		switch base[3:] {
		case "0", "1", "2", "3", "4", "5", "6", "7", "8", "9", "¹", "²", "³":
			return true
		}
	}
	return false
}

// ParseInfo validates an info dictionary.
func ParseInfo(raw []byte) (*Info, error) {
	v, err := Decode(raw)
	if err != nil {
		return nil, err
	}
	d, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("info is not a dictionary")
	}
	in := &Info{Raw: raw}
	in.Name = dstr(d, "name.utf-8")
	if in.Name == "" {
		in.Name = dstr(d, "name")
	}
	in.Name = cleanComponent(in.Name)
	pl, _ := dint(d, "piece length")
	if pl <= 0 || pl > 256<<20 {
		return nil, errors.New("bad piece length")
	}
	in.PieceLength = pl
	in.Pieces = []byte(dstr(d, "pieces"))
	if len(in.Pieces) == 0 || len(in.Pieces)%20 != 0 {
		if _, v2 := d["meta version"]; v2 {
			return nil, errors.New("BitTorrent v2-only torrents are not supported yet")
		}
		return nil, errors.New("bad pieces field")
	}
	if p, _ := dint(d, "private"); p == 1 {
		in.Private = true
	}
	if files := dlist(d, "files"); files != nil {
		in.MultiFile = true
		var off int64
		for _, f := range files {
			fd, ok := f.(map[string]any)
			if !ok {
				return nil, errors.New("bad file entry")
			}
			ln, _ := dint(fd, "length")
			if ln < 0 {
				return nil, errors.New("bad file length")
			}
			if ln > math.MaxInt64-off {
				// Sizes chosen to wrap around would pass the piece-count check below.
				return nil, errors.New("file sizes add up to more than any disk holds")
			}
			pathL := dlist(fd, "path.utf-8")
			if pathL == nil {
				pathL = dlist(fd, "path")
			}
			var parts []string
			for _, p := range pathL {
				if s, ok := p.(string); ok {
					parts = append(parts, cleanComponent(s))
				}
			}
			if len(parts) == 0 {
				return nil, errors.New("file without path")
			}
			if attr := dstr(fd, "attr"); strings.Contains(attr, "p") {
				// BEP 47 padding file: keep it for offsets, it is never written.
				parts = append([]string{".pad"}, parts[len(parts)-1])
			}
			in.Files = append(in.Files, File{Path: parts, Length: ln, Offset: off})
			off += ln
		}
		in.Total = off
	} else {
		ln, ok := dint(d, "length")
		if !ok || ln < 0 {
			return nil, errors.New("missing length")
		}
		in.Files = []File{{Path: []string{in.Name}, Length: ln}}
		in.Total = ln
	}
	want := (in.Total + in.PieceLength - 1) / in.PieceLength
	if in.Total == 0 {
		want = 0
	}
	if int64(in.NumPieces()) != want {
		return nil, fmt.Errorf("piece count %d does not match size (want %d)", in.NumPieces(), want)
	}
	return in, nil
}

// ParseTorrentFile parses .torrent file contents.
func ParseTorrentFile(b []byte) (*Meta, error) {
	v, raw, err := decodeWithInfo(b)
	if err != nil {
		return nil, fmt.Errorf("not a valid .torrent file: %w", err)
	}
	d, ok := v.(map[string]any)
	if !ok || raw == nil {
		return nil, errors.New("not a valid .torrent file (no info)")
	}
	in, err := ParseInfo(raw)
	if err != nil {
		return nil, err
	}
	m := &Meta{InfoHash: sha1.Sum(raw), Info: in}
	seen := map[string]bool{}
	addT := func(t string) {
		t = strings.TrimSpace(t)
		if t != "" && !seen[t] {
			seen[t] = true
			m.Trackers = append(m.Trackers, t)
		}
	}
	for _, tier := range dlist(d, "announce-list") {
		if l, ok := tier.([]any); ok {
			for _, t := range l {
				if s, ok := t.(string); ok {
					addT(s)
				}
			}
		}
	}
	addT(dstr(d, "announce"))
	switch ws := d["url-list"].(type) {
	case string:
		if ws != "" {
			m.WebSeeds = append(m.WebSeeds, ws)
		}
	case []any:
		for _, u := range ws {
			if s, ok := u.(string); ok && s != "" {
				m.WebSeeds = append(m.WebSeeds, s)
			}
		}
	}
	return m, nil
}

// ParseMagnet parses a magnet: URI.
func ParseMagnet(s string) (*Meta, error) {
	u, err := url.Parse(strings.TrimSpace(s))
	if err != nil || u.Scheme != "magnet" {
		return nil, errors.New("not a magnet link")
	}
	q := u.Query()
	m := &Meta{}
	found := false
	for _, xt := range q["xt"] {
		if !strings.HasPrefix(xt, "urn:btih:") {
			continue
		}
		h := strings.TrimPrefix(xt, "urn:btih:")
		var b []byte
		switch len(h) {
		case 40:
			b, err = hex.DecodeString(h)
		case 32:
			b, err = base32.StdEncoding.DecodeString(strings.ToUpper(h))
		default:
			err = errors.New("bad length")
		}
		if err != nil || len(b) != 20 {
			return nil, errors.New("magnet link has an invalid info hash")
		}
		copy(m.InfoHash[:], b)
		found = true
		break
	}
	if !found {
		for _, xt := range q["xt"] {
			if strings.HasPrefix(xt, "urn:btmh:") {
				return nil, errors.New("BitTorrent v2-only magnet links are not supported yet")
			}
		}
		return nil, errors.New("magnet link has no BitTorrent info hash")
	}
	if dn := q.Get("dn"); dn != "" {
		// Until the metadata arrives this names the download, and its file.
		m.DisplayName = cleanComponent(dn)
	}
	m.Trackers = q["tr"]
	m.WebSeeds = q["ws"]
	m.Peers = q["x.pe"]
	m.Source = q.Get("xs")
	return m, nil
}

// MakeTorrent hashes a single file into a .torrent (used for tests and sharing).
func MakeTorrent(path string, pieceLen int64, trackers, webseeds []string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, _ := f.Stat()
	var pieces []byte
	buf := make([]byte, pieceLen)
	for {
		n, err := io.ReadFull(f, buf)
		if n > 0 {
			h := sha1.Sum(buf[:n])
			pieces = append(pieces, h[:]...)
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	info := map[string]any{"name": filepath.Base(path), "piece length": pieceLen, "pieces": string(pieces), "length": fi.Size()}
	t := map[string]any{"info": info, "created by": "Glutton"}
	if len(trackers) > 0 {
		t["announce"] = trackers[0]
		var tiers []any
		for _, tr := range trackers {
			tiers = append(tiers, []any{tr})
		}
		t["announce-list"] = tiers
	}
	if len(webseeds) > 0 {
		var l []any
		for _, w := range webseeds {
			l = append(l, w)
		}
		t["url-list"] = l
	}
	return Encode(t), nil
}
