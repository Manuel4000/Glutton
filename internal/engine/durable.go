package engine

import (
	"errors"
	"os"
	"sort"
	"sync/atomic"
	"time"

	"github.com/Manuel4000/Glutton/internal/disk"
)

// errDiskFull is what a download says when the disk fills up under it.
var errDiskFull = errors.New("the disk is full. Free up some space and try again: the download picks up where it stopped")

// Progress that survives a power cut.
//
// A write lands in the system's memory first and reaches the disk a few
// seconds later. If the program stops, nothing is lost; if the whole machine
// stops (power cut, crash), those seconds are. So the progress Glutton saves
// may only claim bytes the system has confirmed are on the disk. Otherwise a
// resume would skip a stretch the disk never got, and the finished file
// would quietly hold zeros there.
//
// While a file downloads, every couple of seconds Glutton notes what is left
// to fetch, asks the system to flush the file, and only then lets that note be
// saved. In between, the saved progress is a little behind; that costs at most
// a few seconds of re-downloading after a restart, never a damaged file.

// durable is a note of what was left to fetch, and how much was done.
type durable struct {
	seq  uint64
	gen  uint64 // a start-over makes every older note worthless
	segs [][2]int64
	done int64
}

// snapshotLocked notes what is left to fetch right now. Caller holds d.mu.
func (d *Download) snapshotLocked() durable {
	d.snapSeq++
	s := durable{seq: d.snapSeq, gen: d.durGen, done: d.done.Load()}
	for _, sg := range d.segs {
		if p, e := sg.bounds(); p < e {
			s.segs = append(s.segs, [2]int64{p, e})
		}
	}
	return s
}

// settleLocked takes a note whose bytes are now on disk, unless a newer one
// already was. Caller holds d.mu.
func (d *Download) settleLocked(s durable) {
	if s.gen != d.durGen {
		return // taken before the download started over
	}
	if !d.durSet || s.seq > d.dur.seq {
		d.dur, d.durSet = s, true
	}
}

// savedLocked is the progress to save: the last note known to be on disk.
// (A finished download has nothing left to fetch.) Caller holds d.mu.
func (d *Download) savedLocked() ([][2]int64, int64) {
	if d.durSet && d.status != StatusDone {
		return mergeRanges(d.dur.segs), d.dur.done
	}
	var segs [][2]int64
	for _, s := range d.segs {
		if p, e := s.bounds(); p < e {
			segs = append(segs, [2]int64{p, e})
		}
	}
	return segs, d.done.Load()
}

// checkpoint flushes the file in the background and then lets the progress
// up to that moment be saved. One at a time per download: false if one is
// still under way.
func (d *Download) checkpoint() bool {
	if !d.syncing.CompareAndSwap(false, true) {
		return false
	}
	d.mu.Lock()
	f := d.file
	if f == nil {
		d.mu.Unlock()
		d.syncing.Store(false)
		d.mgr.markDirty()
		return true
	}
	s := d.snapshotLocked()
	d.mu.Unlock()
	go func() {
		defer d.syncing.Store(false)
		if d.flush(f) != nil {
			return // closed meanwhile, or the disk refused: keep the older note
		}
		d.mu.Lock()
		d.settleLocked(s)
		d.mu.Unlock()
		d.mgr.markDirty()
	}()
	return true
}

// closeFile lets go of the file when a download pauses or stops, then
// flushes it in the background and makes the saved progress exact. Pausing
// stays instant: on a slow disk the flush can take seconds, and on Windows
// it holds up writes to the file meanwhile. The file was opened so that it
// can be deleted even while that flush runs (disk.OpenRW).
func (d *Download) closeFile() {
	d.mu.Lock()
	f := d.file
	d.file = nil
	var s durable
	if f != nil {
		s = d.snapshotLocked()
	}
	d.mu.Unlock()
	if f == nil {
		return
	}
	d.mgr.flushing.Add(1)
	go func() {
		defer d.mgr.flushing.Done()
		err := d.flush(f)
		f.Close()
		if err == nil {
			d.mu.Lock()
			d.settleLocked(s)
			d.mu.Unlock()
		}
		d.mgr.markDirty()
	}()
}

// Settle waits (up to limit) for paused downloads to finish flushing, so
// what is saved next is exact. For quitting.
func (m *Manager) Settle(limit time.Duration) {
	done := make(chan struct{})
	go func() { m.flushing.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(limit):
	}
}

// releaseFile closes the file without flushing it: for a finished piece that
// is about to be renamed, joined or deleted anyway.
func (d *Download) releaseFile() {
	d.mu.Lock()
	f := d.file
	d.file = nil
	d.mu.Unlock()
	if f != nil {
		f.Close()
	}
}

// forgetProgressLocked drops the notes when a download starts over.
func (d *Download) forgetProgressLocked() {
	d.durGen++
	d.dur, d.durSet = durable{}, false
}

// testSync stands in for flushing a download's file, and testFree for the
// free space check (tests only).
var (
	testSync atomic.Pointer[func(*Download, *os.File) error]
	testFree atomic.Pointer[func(dir string) (int64, bool)]
)

func (d *Download) flush(f *os.File) error {
	if h := testSync.Load(); h != nil {
		return (*h)(d, f)
	}
	return f.Sync()
}

func freeSpace(dir string) (int64, bool) {
	if h := testFree.Load(); h != nil {
		return (*h)(dir)
	}
	return disk.Free(dir)
}

// mergeRanges sorts ranges and joins any that overlap (ranges that only
// touch stay apart: in classic mode each is one connection's piece).
func mergeRanges(in [][2]int64) [][2]int64 {
	if len(in) < 2 {
		return in
	}
	r := append([][2]int64(nil), in...)
	sort.Slice(r, func(i, j int) bool { return r[i][0] < r[j][0] })
	out := r[:1]
	for _, x := range r[1:] {
		last := &out[len(out)-1]
		if x[0] < last[1] {
			last[1] = max(last[1], x[1])
			continue
		}
		out = append(out, x)
	}
	return out
}
