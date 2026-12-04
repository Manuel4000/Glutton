package engine

import (
	"context"
	"errors"
	"io"
	"mime"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Stream lets a media player read a file while it downloads. Reads block until
// the bytes arrive, and wherever the player seeks, the engine fetches next.
type Stream struct {
	Name    string
	Size    int64
	ModTime time.Time
	Type    string
	path    string
	avail   func(off int64) int64
	focus   func(off int64)
	done    func() bool
}

var mediaExt = map[string]bool{".mp4": true, ".m4v": true, ".webm": true, ".mkv": true, ".mov": true, ".avi": true,
	".mp3": true, ".m4a": true, ".flac": true, ".ogg": true, ".opus": true, ".wav": true, ".aac": true, ".ts": true, ".ogv": true}

func IsMedia(name string) bool { return mediaExt[strings.ToLower(filepath.Ext(name))] }

func contentType(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	switch ext {
	case ".mkv":
		return "video/x-matroska"
	case ".ts":
		return "video/mp2t"
	}
	if t := mime.TypeByExtension(ext); t != "" {
		return t
	}
	return "application/octet-stream"
}

// Stream opens download id for streaming. For torrents, file picks a file
// (-1 = the largest media file).
func (m *Manager) Stream(id string, file int) (*Stream, error) {
	d := m.Get(id)
	if d == nil {
		return nil, errors.New("not found")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.kind == "video" && d.status != StatusDone {
		return nil, errors.New("a YouTube download can be played once its video and audio are joined")
	}
	if d.kind == "torrent" {
		sess := d.bt.sess
		info := d.bt.meta.Info
		if info == nil {
			return nil, errors.New("metadata not here yet — try again in a moment")
		}
		if file < 0 {
			var best int64 = -1
			for i, f := range info.Files {
				name := f.Path[len(f.Path)-1]
				if f.Length > best && (IsMedia(name) || best < 0) {
					best, file = f.Length, i
				}
			}
		}
		if file < 0 || file >= len(info.Files) {
			return nil, errors.New("no such file")
		}
		f := info.Files[file]
		name := f.Path[len(f.Path)-1]
		p := filepath.Join(d.dir, info.Name)
		if info.MultiFile {
			p = filepath.Join(append([]string{d.dir, info.Name}, f.Path...)...)
		}
		st := &Stream{Name: name, Size: f.Length, Type: contentType(name), path: p, ModTime: d.addedAt}
		st.done = func() bool {
			d.mu.Lock()
			defer d.mu.Unlock()
			return d.status == StatusDone || d.status == StatusSeeding
		}
		st.avail = func(off int64) int64 {
			if st.done() {
				return f.Length - off
			}
			if sess == nil {
				return 0
			}
			return min(sess.Contiguous(f.Offset+off), f.Length-off)
		}
		st.focus = func(off int64) {
			if sess != nil {
				sess.SetFocus(f.Offset + off)
			}
		}
		return st, nil
	}
	if d.size <= 0 {
		return nil, errors.New("streaming needs a server that reports the file size")
	}
	p := d.partPath()
	if d.status == StatusDone {
		p = d.finalPath()
	}
	st := &Stream{Name: d.filename, Size: d.size, Type: contentType(d.filename), path: p, ModTime: d.addedAt}
	st.done = func() bool { d.mu.Lock(); defer d.mu.Unlock(); return d.status == StatusDone }
	st.avail = func(off int64) int64 { return d.contiguous(off) }
	st.focus = func(off int64) { d.setFocus(off) }
	return st, nil
}

// contiguous: bytes available from off before the next not-yet-downloaded byte.
func (d *Download) contiguous(off int64) int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.status == StatusDone {
		return d.size - off
	}
	next := d.size
	for _, s := range d.segs {
		p, e := s.bounds()
		if p >= e {
			continue
		}
		if p <= off && off < e {
			return 0
		}
		if p > off && p < next {
			next = p
		}
	}
	return next - off
}

func (d *Download) setFocus(off int64) {
	if d.focus.Swap(off) != off {
		d.event("focus", "Player jumped to %s — opening a connection right there", HumanBytes(float64(off)))
	}
}

// focusSegLocked: the pending piece containing the focus byte, if it needs a
// connection (unowned, or its owner is still far behind the focus point).
func (d *Download) focusSegLocked() (*segment, bool) {
	f := d.focus.Load()
	if f <= 0 {
		return nil, false
	}
	for _, s := range d.segs {
		p, e := s.bounds()
		if p <= f && f < e {
			return s, s.w == nil || f-p > 1<<20
		}
	}
	d.focus.Store(0) // already downloaded
	return nil, false
}

// Reader returns a blocking ReadSeeker over the stream.
func (st *Stream) Reader(ctx context.Context) (io.ReadSeeker, func(), error) {
	f, err := openWait(ctx, st.path)
	if err != nil {
		return nil, nil, err
	}
	r := &streamReader{ctx: ctx, st: st, f: f}
	return r, func() { f.Close() }, nil
}

func openWait(ctx context.Context, p string) (*os.File, error) {
	for i := 0; i < 100; i++ {
		f, err := os.Open(p)
		if err == nil {
			return f, nil
		}
		if alt := strings.TrimSuffix(p, partSuffix); alt != p {
			if f, err := os.Open(alt); err == nil {
				return f, nil
			}
		} else if f, err := os.Open(p + partSuffix); err == nil {
			return f, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return nil, errors.New("file not created yet")
}

type streamReader struct {
	ctx context.Context
	st  *Stream
	f   *os.File
	off int64
}

func (r *streamReader) Seek(off int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
		r.off = off
	case io.SeekCurrent:
		r.off += off
	case io.SeekEnd:
		r.off = r.st.Size + off
	}
	return r.off, nil
}

func (r *streamReader) Read(p []byte) (int, error) {
	if r.off >= r.st.Size {
		return 0, io.EOF
	}
	waited := time.Duration(0)
	asked := false
	for {
		if a := r.st.avail(r.off); a > 0 {
			n := int(min(int64(len(p)), a))
			n, err := r.f.ReadAt(p[:n], r.off)
			r.off += int64(n)
			if err == io.EOF && n > 0 {
				err = nil
			}
			if err != nil && r.st.done() {
				// the .part file was renamed: reopen the final file
				if f, e := openWait(r.ctx, strings.TrimSuffix(r.st.path, partSuffix)); e == nil {
					r.f.Close()
					r.f = f
					err = nil
				}
			}
			return n, err
		}
		if !asked {
			r.st.focus(r.off)
			asked = true
		}
		select {
		case <-r.ctx.Done():
			return 0, r.ctx.Err()
		case <-time.After(120 * time.Millisecond):
		}
		waited += 120 * time.Millisecond
		if waited > 2*time.Minute {
			return 0, errors.New("the download stalled while streaming")
		}
	}
}
