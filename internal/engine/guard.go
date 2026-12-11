package engine

import (
	"fmt"
	"os"
	"runtime/debug"
	"sync"
	"time"
)

// A bug hit while one connection handles what a server sent shouldn't take
// every other download down with it: Go ends the whole program on a panic
// nobody recovers. guard turns such a panic into that one download stopping
// with an error — but only when the download's lock is free. A panic in the
// middle of a locked change leaves things half-done and locked for good, and
// then crashing, as Go does by default, is the honest outcome.

func lockFree(mu *sync.Mutex) bool {
	deadline := time.Now().Add(2 * time.Second)
	for {
		if mu.TryLock() {
			mu.Unlock()
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// guard is deferred at the top of a goroutine working on d.
func (d *Download) guard(where string) {
	r := recover()
	if r == nil {
		return
	}
	first := !d.bugged.Swap(true) // its other connections may well hit the same bug: say it once
	if first {
		fmt.Fprintf(os.Stderr, "glutton: bug in %s of %s: %v\n%s\n", where, d.ID, r, debug.Stack())
	}
	if !lockFree(&d.mu) {
		panic(r)
	}
	if first {
		d.event("error", "Stopped: %s hit a bug in Glutton (%v). Please report it, with Copy report.", where, r)
	}
	d.sendFatal(fmt.Errorf("Glutton hit a bug (%v); please report it", r))
}
