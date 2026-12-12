package torrent

import (
	"bytes"
	"crypto/sha1"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/Manuel4000/Glutton/internal/disk"
)

// storage maps the torrent's byte space onto files and writes blocks in place.
type storage struct {
	dir   string
	info  *Info
	mu    sync.Mutex
	files map[int]*handle // open files, at most maxOpen of them idle
	dirty map[int]bool    // written since the last Flush
	tick  uint64
	shut  bool // closed: no file opens again (it may be about to be deleted)
}

// handle is an open file; it is only closed while no read or write uses it.
type handle struct {
	f    *os.File
	refs int
	used uint64
}

// maxOpen caps open files (a torrent can hold thousands; systems limit them).
const maxOpen = 256

// testFree stands in for the free space check (tests only).
var testFree atomic.Pointer[func(dir string) (int64, bool)]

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
	st := &storage{dir: dir, info: info, files: map[int]*handle{}, dirty: map[int]bool{}}
	existing := false
	sel := map[int]bool{}
	for _, f := range selected {
		sel[f] = true
	}
	if err := st.roomFor(selected, sel); err != nil {
		return nil, false, err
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
			if err := disk.Allocate(fh, f.Length); err != nil {
				fh.Close()
				if disk.IsFull(err) {
					return nil, false, errors.New("the disk is full. Free up some space and try again")
				}
				return nil, false, err
			}
			fh.Close()
		}
	}
	return st, existing, nil
}

// roomFor checks there is space for the files still to be created.
func (st *storage) roomFor(selected []int, sel map[int]bool) error {
	var need int64
	for i, f := range st.info.Files {
		if isPad(f) || (selected != nil && !sel[i]) {
			continue
		}
		have := int64(0)
		if fi, err := os.Stat(st.path(i)); err == nil {
			have = fi.Size()
		}
		need += max(0, f.Length-have)
	}
	if need == 0 {
		return nil
	}
	os.MkdirAll(st.dir, 0o755)
	free, ok := disk.Free(st.dir)
	if h := testFree.Load(); h != nil {
		free, ok = (*h)(st.dir)
	}
	if ok && free < need {
		return fmt.Errorf("not enough space: this torrent needs %s more and its folder's drive has %s free. Free up some space and try again",
			human(need), human(free))
	}
	return nil
}

// use runs fn with file i open: it can't be closed under fn. A write marks
// the file for the next Flush, and creates it if a piece it shares with a
// wanted file needs it.
func (st *storage) use(i int, write bool, fn func(f *os.File) error) error {
	h, err := st.acquire(i, write)
	if err != nil {
		return err
	}
	defer func() {
		st.mu.Lock()
		h.refs--
		st.mu.Unlock()
	}()
	return fn(h.f)
}

func (st *storage) acquire(i int, write bool) (*handle, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.shut {
		return nil, os.ErrClosed
	}
	st.tick++
	if write {
		st.dirty[i] = true
	}
	if h, ok := st.files[i]; ok {
		h.refs++
		h.used = st.tick
		return h, nil
	}
	if len(st.files) >= maxOpen {
		st.closeIdleLocked()
	}
	p := st.path(i)
	f, err := os.OpenFile(p, os.O_RDWR, 0o644)
	if os.IsNotExist(err) && write {
		os.MkdirAll(filepath.Dir(p), 0o755)
		if f, err = os.OpenFile(p, os.O_RDWR|os.O_CREATE, 0o644); err == nil {
			disk.Sparse(f) // a file you didn't pick: only the shared piece goes in it
		}
	}
	if err != nil {
		return nil, err
	}
	h := &handle{f: f, refs: 1, used: st.tick}
	st.files[i] = h
	return h, nil
}

// closeIdleLocked closes the least recently used files nobody is using,
// a quarter of the cap at a time, files not waiting for a flush first.
func (st *storage) closeIdleLocked() {
	type cand struct {
		i     int
		used  uint64
		dirty bool
	}
	var idle []cand
	for i, h := range st.files {
		if h.refs == 0 {
			idle = append(idle, cand{i, h.used, st.dirty[i]})
		}
	}
	sort.Slice(idle, func(a, b int) bool {
		if idle[a].dirty != idle[b].dirty {
			return !idle[a].dirty
		}
		return idle[a].used < idle[b].used
	})
	for _, c := range idle[:min(len(idle), maxOpen/4)] {
		st.files[c.i].f.Close()
		delete(st.files, c.i)
	}
}

// Flush waits until everything written so far is on disk, so what the
// session saves as finished survives a power cut.
func (st *storage) Flush() error {
	st.mu.Lock()
	dirty := st.dirty
	st.dirty = map[int]bool{}
	st.mu.Unlock()
	var first error
	for i := range dirty {
		err := st.use(i, false, func(f *os.File) error { return f.Sync() })
		if err != nil {
			st.mu.Lock()
			st.dirty[i] = true // try again next time
			st.mu.Unlock()
			if first == nil {
				first = err
			}
		}
	}
	return first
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
		return st.use(fi, true, func(f *os.File) error {
			_, err := f.WriteAt(p[lo:hi], fo)
			return err
		})
	})
}

func (st *storage) ReadAt(p []byte, off int64) error {
	return st.span(off, len(p), func(fi int, fo int64, lo, hi int) error {
		if isPad(st.info.Files[fi]) {
			clear(p[lo:hi])
			return nil
		}
		return st.use(fi, false, func(f *os.File) error {
			n, err := f.ReadAt(p[lo:hi], fo)
			if n == hi-lo {
				return nil
			}
			if err == nil {
				err = errors.New("short read")
			}
			return err
		})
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

// Close flushes and closes every file.
func (st *storage) Close() {
	st.Flush()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.shut = true
	for k, h := range st.files {
		h.f.Close()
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
