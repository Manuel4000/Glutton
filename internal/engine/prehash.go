package engine

import (
	"encoding/hex"
	"hash"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Manuel4000/Glutton/internal/disk"
)

// Checksums while eating.
//
// Verifying a 4 GB file at the end means reading 4 GB back off the disk
// while you wait. Instead, a background reader follows the download: it
// hashes the finished start of the file (everything before the first byte
// still missing) as it grows, usually straight from the OS's cache of what
// was just written. When the last byte lands, the hash is already all but
// done. If self-repair rewrites a piece, the hashes start over.

type prehash struct {
	mu     sync.Mutex
	at     int64 // bytes hashed so far
	hs     map[string]hash.Hash
	gen    int // bumped when bytes already hashed may have changed
	seen   int
	finish chan struct{}
	done   chan struct{}
	halt   atomic.Bool // stop where it is (see stop), rather than finish
}

// sumAlgo splits "sha256:abc…" (or a bare hex digest) into algorithm and digest.
func sumAlgo(spec string) (string, string) {
	algo, want, ok := strings.Cut(strings.TrimSpace(spec), ":")
	if !ok {
		want, algo = algo, ""
	}
	want = strings.ToLower(strings.TrimSpace(want))
	if algo == "" {
		switch len(want) {
		case 32:
			algo = "md5"
		case 40:
			algo = "sha1"
		case 128:
			algo = "sha512"
		default:
			algo = "sha256"
		}
	}
	return strings.ToLower(algo), want
}

// contiguousLocked is how much of the file, from the start, is on disk.
func (d *Download) contiguousLocked() int64 {
	if d.size <= 0 {
		return 0
	}
	for _, s := range d.segs { // sorted by start
		if p, e := s.bounds(); p < e {
			return p
		}
	}
	return d.size
}

func (d *Download) wantedAlgos() map[string]bool {
	d.mu.Lock()
	sum := d.opts.Checksum
	if sum == "" {
		sum = d.foundSum
	}
	d.mu.Unlock()
	want := map[string]bool{}
	if sum != "" {
		a, _ := sumAlgo(sum)
		want[a] = true
	}
	if d.mgr.Settings().Dedup {
		want["sha256"] = true // for "already ate that"
	}
	return want
}

// startPrehash runs the follower until the download stops or finishes.
func (d *Download) startPrehash() *prehash {
	d.mu.Lock()
	size, path := d.size, d.partPath()
	d.mu.Unlock()
	if size <= 0 {
		return nil
	}
	ph := &prehash{hs: map[string]hash.Hash{}, finish: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(ph.done)
		f, err := disk.OpenRead(path)
		if err != nil {
			return
		}
		defer f.Close()
		buf := make([]byte, 1<<20)
		finishing := false
		for {
			want := d.wantedAlgos()
			ph.mu.Lock()
			restart := ph.gen != ph.seen
			for a := range want {
				if ph.hs[a] == nil {
					restart = true // a new algorithm (the checksum was found later): catch up from the start
				}
			}
			if restart {
				ph.seen, ph.at, ph.hs = ph.gen, 0, map[string]hash.Hash{}
				for a := range want {
					ph.hs[a] = newHash(a)
				}
			}
			at := ph.at
			ws := make([]io.Writer, 0, len(ph.hs))
			for _, h := range ph.hs {
				ws = append(ws, h)
			}
			ph.mu.Unlock()
			d.mu.Lock()
			upTo := d.contiguousLocked()
			d.mu.Unlock()
			w := io.MultiWriter(ws...)
			for at < upTo && len(ws) > 0 && !ph.halt.Load() {
				n, err := f.ReadAt(buf[:min(int64(len(buf)), upTo-at)], at)
				if n > 0 {
					w.Write(buf[:n])
					at += int64(n)
				}
				if err != nil && err != io.EOF {
					return
				}
				if n == 0 {
					break
				}
			}
			ph.mu.Lock()
			if ph.seen == ph.gen {
				ph.at = at
			}
			ph.mu.Unlock()
			if finishing || at >= size || ph.halt.Load() {
				return
			}
			select {
			case <-d.ctx.Done():
				// Finished (the controller cancels before finalizing) or paused:
				// either way, catch up with what's on disk, then stop.
				finishing = true
			case <-ph.finish:
				finishing = true // one last pass up to the end
			case <-time.After(250 * time.Millisecond):
			}
		}
	}()
	return ph
}

// invalidate restarts the hashes (a piece already hashed was rewritten).
func (ph *prehash) invalidate() {
	if ph == nil {
		return
	}
	ph.mu.Lock()
	ph.gen++
	ph.mu.Unlock()
}

// stop ends the follower where it is, for a download with nothing to check:
// it hands over how far it got and the hashes so far (nil if they no longer
// match the file), so the rest can be hashed after the download is done
// instead of before.
func (ph *prehash) stop() (int64, map[string]hash.Hash) {
	if ph == nil {
		return 0, nil
	}
	ph.halt.Store(true)
	close(ph.finish)
	<-ph.done
	ph.mu.Lock()
	defer ph.mu.Unlock()
	if ph.seen != ph.gen {
		return 0, nil
	}
	return ph.at, ph.hs
}

// finishHash hashes the rest of a finished file from at, carrying on from h,
// then notes it for "you already have this file".
func (m *Manager) finishHash(path string, at int64, h hash.Hash) {
	f, err := disk.OpenRead(path)
	if err != nil {
		return
	}
	_, err = io.Copy(h, io.NewSectionReader(f, at, 1<<62))
	f.Close()
	if err != nil {
		m.rememberHash(path, "") // start over from the file
		return
	}
	m.rememberHash(path, "sha256:"+hex.EncodeToString(h.Sum(nil)))
}

// result waits for the follower to reach the end, then returns the digest
// for algo if it covered all size bytes.
func (ph *prehash) result(size int64) map[string]string {
	if ph == nil {
		return nil
	}
	close(ph.finish)
	<-ph.done
	ph.mu.Lock()
	defer ph.mu.Unlock()
	if ph.at != size || ph.seen != ph.gen {
		return nil
	}
	out := map[string]string{}
	for a, h := range ph.hs {
		out[a] = hex.EncodeToString(h.Sum(nil))
	}
	return out
}
