package torrent

import (
	"bytes"
	"crypto/sha1"
	"errors"
	"os"
	"path/filepath"
	"sync"
)

// storage maps the torrent's byte space onto files and writes blocks in place.
type storage struct {
	dir   string
	info  *Info
	mu    sync.Mutex
	files map[int]*os.File
}

func (st *storage) path(i int) string {
	f := st.info.Files[i]
	if !st.info.MultiFile {
		return filepath.Join(st.dir, st.info.Name)
	}
	return filepath.Join(append([]string{st.dir, st.info.Name}, f.Path...)...)
}

func isPad(f File) bool { return len(f.Path) == 2 && f.Path[0] == ".pad" }

// openStorage creates/allocates files. existing reports whether any file already had data.
func openStorage(dir string, info *Info, selected []int) (*storage, bool, error) {
	st := &storage{dir: dir, info: info, files: map[int]*os.File{}}
	existing := false
	sel := map[int]bool{}
	for _, f := range selected {
		sel[f] = true
	}
	for i, f := range info.Files {
		if isPad(f) {
			continue
		}
		if selected != nil && !sel[i] {
			if fi, err := os.Stat(st.path(i)); err == nil && fi.Size() > 0 {
				existing = true
			}
			continue // unselected files are only created if a shared piece needs them
		}
		p := st.path(i)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return nil, false, err
		}
		fi, err := os.Stat(p)
		if err == nil && fi.Size() > 0 {
			existing = true
		}
		if err != nil || fi.Size() < f.Length {
			fh, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE, 0o644)
			if err != nil {
				return nil, false, err
			}
			if err := fh.Truncate(f.Length); err != nil {
				fh.Close()
				return nil, false, err
			}
			fh.Close()
		}
	}
	return st, existing, nil
}

func (st *storage) file(i int) (*os.File, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if f, ok := st.files[i]; ok {
		return f, nil
	}
	if len(st.files) > 256 {
		for k, f := range st.files {
			f.Close()
			delete(st.files, k)
		}
	}
	f, err := os.OpenFile(st.path(i), os.O_RDWR, 0o644)
	if os.IsNotExist(err) {
		os.MkdirAll(filepath.Dir(st.path(i)), 0o755)
		f, err = os.OpenFile(st.path(i), os.O_RDWR|os.O_CREATE, 0o644)
	}
	if err != nil {
		return nil, err
	}
	st.files[i] = f
	return f, nil
}

func (st *storage) span(off int64, n int, fn func(fi int, fileOff int64, lo, hi int) error) error {
	end := off + int64(n)
	for i, f := range st.info.Files {
		if f.Length == 0 || f.Offset+f.Length <= off {
			continue
		}
		if f.Offset >= end {
			break
		}
		a := max(off, f.Offset)
		b := min(end, f.Offset+f.Length)
		if err := fn(i, a-f.Offset, int(a-off), int(b-off)); err != nil {
			return err
		}
	}
	return nil
}

func (st *storage) WriteAt(p []byte, off int64) error {
	return st.span(off, len(p), func(fi int, fo int64, lo, hi int) error {
		if isPad(st.info.Files[fi]) {
			return nil
		}
		f, err := st.file(fi)
		if err != nil {
			return err
		}
		_, err = f.WriteAt(p[lo:hi], fo)
		return err
	})
}

func (st *storage) ReadAt(p []byte, off int64) error {
	return st.span(off, len(p), func(fi int, fo int64, lo, hi int) error {
		if isPad(st.info.Files[fi]) {
			clear(p[lo:hi])
			return nil
		}
		f, err := st.file(fi)
		if err != nil {
			return err
		}
		n, err := f.ReadAt(p[lo:hi], fo)
		if n == hi-lo {
			return nil
		}
		if err == nil {
			err = errors.New("short read")
		}
		return err
	})
}

var pieceBufs sync.Pool

func (st *storage) Verify(i int) bool {
	n := int(st.info.PieceLen(i))
	bp, _ := pieceBufs.Get().(*[]byte)
	if bp == nil || cap(*bp) < n {
		b := make([]byte, n)
		bp = &b
	}
	buf := (*bp)[:n]
	defer pieceBufs.Put(bp)
	if st.ReadAt(buf, int64(i)*st.info.PieceLength) != nil {
		return false
	}
	h := sha1.Sum(buf)
	return bytes.Equal(h[:], st.info.PieceHash(i))
}

func (st *storage) Close() {
	st.mu.Lock()
	defer st.mu.Unlock()
	for k, f := range st.files {
		f.Close()
		delete(st.files, k)
	}
}

// Paths lists the files on disk (for "open"/"show in folder").
func (st *storage) Root() string {
	if st.info.MultiFile {
		return filepath.Join(st.dir, st.info.Name)
	}
	return filepath.Join(st.dir, st.info.Name)
}
