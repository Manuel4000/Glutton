package engine

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func waitUntil(t *testing.T, limit time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func liveLeft(d *Download) [][2]int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out [][2]int64
	for _, s := range d.segs {
		if p, e := s.bounds(); p < e {
			out = append(out, [2]int64{p, e})
		}
	}
	return mergeRanges(out)
}

// uncovered counts the bytes of b outside every range of a.
func uncovered(a, b [][2]int64) int64 {
	var n int64
	for _, r := range b {
		for x := r[0]; x < r[1]; {
			moved := false
			for _, s := range a {
				if s[0] <= x && x < s[1] {
					x, moved = min(s[1], r[1]), true
					break
				}
			}
			if !moved {
				n++
				x++
			}
		}
	}
	return n
}

// The progress saved for a download never claims bytes the disk hasn't
// confirmed: while a flush is outstanding the saved note stays behind, and it
// catches up once the flush is done. Pausing saves the exact position.
func TestSavedProgressWaitsForTheDisk(t *testing.T) {
	data := randData(24 << 20)
	s := serveBytes(data, nil)
	defer s.Close()
	release := make(chan struct{})
	var asked atomic.Int32
	var holding atomic.Bool
	holding.Store(true)
	hook := func(d *Download, f *os.File) error {
		asked.Add(1)
		if holding.Load() {
			<-release
		}
		return f.Sync()
	}
	testSync.Store(&hook)
	defer testSync.Store(nil)

	dir := t.TempDir()
	m := NewManager(t.TempDir(), true)
	defer m.Shutdown()
	d, err := m.Add(Options{URLs: []string{s.URL + "/f.bin"}, Dir: dir, RateLimit: 3 << 20})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 20*time.Second, func() bool { return asked.Load() > 0 && d.done.Load() > 4<<20 })
	d.mu.Lock()
	d.opts.RateLimit = 0
	d.mu.Unlock()
	r := d.record()
	if r.Done != 0 || !reflect.DeepEqual(r.Segs, [][2]int64{{0, int64(len(data))}}) {
		t.Fatalf("saved progress ran ahead of the disk: done %d, left %v", r.Done, r.Segs)
	}
	holding.Store(false)
	close(release)
	waitUntil(t, 10*time.Second, func() bool { return d.record().Done > 0 })
	for i := 0; i < 20; i++ {
		saved := d.record().Segs
		if n := uncovered(saved, liveLeft(d)); n > 0 {
			t.Fatalf("saved progress claims %d bytes not yet written", n)
		}
		time.Sleep(50 * time.Millisecond)
	}

	if err := m.Pause(d.ID); err != nil {
		t.Fatal(err)
	}
	m.Settle(10 * time.Second)
	r = d.record()
	if !reflect.DeepEqual(mergeRanges(r.Segs), liveLeft(d)) || r.Done != d.done.Load() {
		t.Fatalf("after pausing, the saved progress should be exact: saved %v/%d, live %v/%d", r.Segs, r.Done, liveLeft(d), d.done.Load())
	}
	if err := m.Resume(d.ID); err != nil {
		t.Fatal(err)
	}
	if v := waitDone(t, d); v.Status != StatusDone {
		t.Fatalf("%s: %s", v.Status, v.Error)
	}
	checkFile(t, filepath.Join(dir, "f.bin"), data)
	if r := d.record(); len(r.Segs) != 0 || r.Done != int64(len(data)) {
		t.Fatalf("a finished download is saved with %v left and %d done", r.Segs, r.Done)
	}
}

// A restart resumes from the saved progress and the file comes out right.
func TestResumeFromSavedProgress(t *testing.T) {
	data := randData(16 << 20)
	s := serveBytes(data, nil)
	defer s.Close()
	state, dir := t.TempDir(), t.TempDir()
	m := NewManager(state, true)
	d, err := m.Add(Options{URLs: []string{s.URL + "/f.bin"}, Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 20*time.Second, func() bool { return d.record().Done > 3<<20 })
	m.Shutdown()

	m2 := NewManager(state, true)
	defer m2.Shutdown()
	d2 := m2.Get(d.ID)
	if d2 == nil {
		t.Fatal("the download was not in the saved list")
	}
	if d2.done.Load() == 0 {
		t.Fatal("no progress came back")
	}
	if v := waitDone(t, d2); v.Status != StatusDone {
		t.Fatalf("%s: %s", v.Status, v.Error)
	}
	checkFile(t, filepath.Join(dir, "f.bin"), data)
}

func TestDamagedListUsesTheCopyBefore(t *testing.T) {
	state := t.TempDir()
	list := filepath.Join(state, "downloads.json")
	recs := []record{{ID: "keep", Status: StatusPaused, Opts: Options{URLs: []string{"http://127.0.0.1:1/a.bin"}}, Filename: "a.bin", Dir: t.TempDir(), Kind: "http"}}
	writeJSONKeep(list, recs)
	writeJSONKeep(list, recs) // the first version becomes .bak
	os.WriteFile(list, make([]byte, 300), 0o600)

	m := NewManager(state, true)
	defer m.Shutdown()
	if m.Get("keep") == nil {
		t.Fatal("the list from the save before was not used")
	}
	if _, err := os.Stat(list + ".damaged"); err != nil {
		t.Fatal("the damaged list was not kept aside")
	}
}

func TestDamagedSettingsKeepDefaults(t *testing.T) {
	want := NewManager(t.TempDir(), false).Settings()
	state := t.TempDir()
	os.WriteFile(filepath.Join(state, "settings.json"), []byte(`{"maxActive": 3, "downloadDir": `), 0o600)
	got := NewManager(state, false).Settings()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("damaged settings with no copy: got %+v, want the defaults %+v", got, want)
	}
	// One field of the wrong type is damage too: never half-loaded.
	state = t.TempDir()
	os.WriteFile(filepath.Join(state, "settings.json"), []byte(`{"maxActive": "three"}`), 0o600)
	if got := NewManager(state, false).Settings(); !reflect.DeepEqual(got, want) {
		t.Fatalf("settings with a wrong type: got %+v", got)
	}
}

func TestInterruptedSaveIsUsed(t *testing.T) {
	state := t.TempDir()
	list := filepath.Join(state, "downloads.json")
	recs := []record{{ID: "tmp", Status: StatusPaused, Opts: Options{URLs: []string{"http://127.0.0.1:1/a.bin"}}, Filename: "a.bin", Dir: t.TempDir(), Kind: "http"}}
	writeJSON(list, recs)
	os.Rename(list, list+".tmp") // stopped after writing the new version, before swapping it in
	m := NewManager(state, true)
	defer m.Shutdown()
	if m.Get("tmp") == nil {
		t.Fatal("the finished .tmp was not used")
	}
	if _, err := os.Stat(list); err != nil {
		t.Fatal("the .tmp was not put in place")
	}
}

func TestNotEnoughSpace(t *testing.T) {
	data := randData(8 << 20)
	s := serveBytes(data, nil)
	defer s.Close()
	free := func(string) (int64, bool) { return 5 << 20, true }
	testFree.Store(&free)
	defer testFree.Store(nil)
	dir := t.TempDir()
	m := NewManager("", false)
	d, _ := m.Add(Options{URLs: []string{s.URL + "/f.bin"}, Dir: dir})
	v := waitDone(t, d)
	if v.Status != StatusError || !strings.Contains(v.Error, "not enough space") || !strings.Contains(v.Error, "8.0 MB") {
		t.Fatalf("8 MB file, 5 MB free: %s %q", v.Status, v.Error)
	}
	testFree.Store(nil) // space freed up: try again
	m.Resume(d.ID)
	if v := waitDone(t, d); v.Status != StatusDone {
		t.Fatalf("%s: %s", v.Status, v.Error)
	}
	checkFile(t, filepath.Join(dir, "f.bin"), data)
}

func TestMergeRanges(t *testing.T) {
	got := mergeRanges([][2]int64{{50, 60}, {0, 10}, {5, 20}, {20, 30}, {55, 70}})
	want := [][2]int64{{0, 20}, {20, 30}, {50, 70}} // touching stays apart, overlapping joins
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// Pausing everything pauses the queue too, without starting any of it.
func TestPauseAll(t *testing.T) {
	data := randData(16 << 20)
	s := serveBytes(data, nil)
	defer s.Close()
	m := NewManager("", false)
	m.mu.Lock()
	m.settings.MaxActive = 2
	m.mu.Unlock()
	var ds []*Download
	for i := 0; i < 4; i++ {
		d, err := m.Add(Options{URLs: []string{s.URL + "/f.bin"}, Dir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		ds = append(ds, d)
	}
	waitUntil(t, 10*time.Second, func() bool { return ds[0].done.Load() > 0 && ds[1].done.Load() > 0 })
	m.PauseAll()
	time.Sleep(300 * time.Millisecond)
	for i, d := range ds {
		if v := d.View(false); v.Status != StatusPaused {
			t.Fatalf("download %d is %s after pausing everything", i, v.Status)
		}
	}
	if ds[2].done.Load() != 0 || ds[3].done.Load() != 0 {
		t.Fatal("queued downloads started while everything was being paused")
	}
}

// A pause's flush that finishes after the download was started over must not
// bring the old progress back (the old part file is gone).
func TestStartOverIgnoresLateFlush(t *testing.T) {
	data := randData(16 << 20)
	s := serveBytes(data, nil)
	defer s.Close()
	release := make(chan struct{})
	var hold atomic.Bool
	hook := func(d *Download, f *os.File) error {
		if hold.Load() {
			<-release
		}
		return f.Sync()
	}
	testSync.Store(&hook)
	defer testSync.Store(nil)
	m := NewManager(t.TempDir(), true)
	defer m.Shutdown()
	d, _ := m.Add(Options{URLs: []string{s.URL + "/f.bin"}, Dir: t.TempDir(), RateLimit: 4 << 20})
	waitUntil(t, 20*time.Second, func() bool { return d.done.Load() > 3<<20 })
	hold.Store(true)
	m.Pause(d.ID) // its flush waits
	if err := m.Restart(d.ID); err != nil {
		t.Fatal(err)
	}
	m.Pause(d.ID)
	hold.Store(false)
	close(release)
	m.Settle(10 * time.Second)
	if r := d.record(); r.Done > 0 && len(r.Segs) > 0 && r.Segs[0][0] > 0 {
		t.Fatalf("the old progress came back after starting over: done %d, left %v", r.Done, r.Segs)
	}
}
