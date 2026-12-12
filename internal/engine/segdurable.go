package engine

import (
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Stream pieces that survive a power cut (see durable.go).
//
// Each piece of an HLS or DASH stream is its own file, and a resume used to
// trust any piece file it found. After a power cut a piece can be there with
// its full length and nothing but zeros in it, and the video would play with
// a glitch. Flushing each piece before naming it was safe but slow on Windows,
// where a flush is costly: pieces arrived late enough that the number fetched
// at once stopped growing. So pieces are written as before, flushed in the
// background every couple of seconds, and listed in a small map file once
// they're on disk. A resume trusts only the pieces in that map.

const segMapName = "ondisk.map"

type segDurable struct {
	dir     string
	path    func(i int) string
	total   int
	mu      sync.Mutex
	pending []int  // named, not flushed yet
	known   []byte // bit i: piece i is on disk for sure
}

// loadSegDurable reads the map. legacy: there is none, from a Glutton that
// didn't keep one, so every complete-looking piece has to be trusted.
func loadSegDurable(dir string, total int, path func(int) string) (sd *segDurable, legacy bool) {
	sd = &segDurable{dir: dir, path: path, total: total, known: make([]byte, (total+7)/8)}
	b, err := os.ReadFile(filepath.Join(dir, segMapName))
	if err != nil || len(b) != len(sd.known) {
		return sd, true
	}
	copy(sd.known, b)
	return sd, false
}

func (sd *segDurable) has(i int) bool { return sd.known[i/8]&(1<<(i%8)) != 0 }

// named notes a piece that just got its name; the next round flushes it.
func (sd *segDurable) named(i int) {
	sd.mu.Lock()
	sd.pending = append(sd.pending, i)
	sd.mu.Unlock()
}

// round flushes the pieces named since the last round, then the map.
func (sd *segDurable) round() {
	sd.mu.Lock()
	todo := sd.pending
	sd.pending = nil
	sd.mu.Unlock()
	if len(todo) == 0 {
		return
	}
	var ok []int
	for _, i := range todo {
		f, err := os.OpenFile(sd.path(i), os.O_RDWR, 0)
		if err != nil {
			continue // gone (the stream was started over): not on disk
		}
		if f.Sync() == nil {
			ok = append(ok, i)
		}
		f.Close()
	}
	sd.mu.Lock()
	for _, i := range ok {
		sd.known[i/8] |= 1 << (i % 8)
	}
	snap := append([]byte(nil), sd.known...)
	sd.mu.Unlock()
	p := filepath.Join(sd.dir, segMapName)
	if writeFileSynced(p+".tmp", snap, 0o644) == nil {
		os.Rename(p+".tmp", p)
	}
}

// run flushes every couple of seconds until stop closes, then once more.
func (sd *segDurable) run(stop <-chan struct{}) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-stop:
			sd.round()
			return
		case <-t.C:
			sd.round()
		}
	}
}
