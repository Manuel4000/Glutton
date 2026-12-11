package torrent

import (
	"fmt"
	"os"
	"runtime/debug"
	"sync"
	"time"
)

// A bug hit while handling one stranger's input (a peer's message, a DHT
// packet, a local announcement) shouldn't take every download down with it:
// Go ends the whole program on a panic nobody recovers. These helpers turn
// such a panic into dropping that one input — but only when the lock it might
// have been holding is free. A panic in the middle of a locked change leaves
// things half-done and locked for good; then crashing, as Go does by default,
// is the honest outcome, and that's what happens.

// lockFree waits up to 2 s for mu to be free (someone else may hold it
// briefly), and says whether it is.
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

// survive is deferred by code handling outside input. If it panicked and
// every lock in mus is free, it prints the details for a bug report, calls
// dropped, and lets the program go on; otherwise it panics again.
func survive(where string, dropped func(r any), mus ...*sync.Mutex) {
	r := recover()
	if r == nil {
		return
	}
	fmt.Fprintf(os.Stderr, "glutton: bug while handling %s: %v\n%s\n", where, r, debug.Stack())
	for _, mu := range mus {
		if !lockFree(mu) {
			panic(r)
		}
	}
	if dropped != nil {
		dropped(r)
	}
}
