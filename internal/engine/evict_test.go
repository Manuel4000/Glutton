package engine

import (
	"testing"
	"time"
)

// A connection that's slowish but not slow enough for the usual rule, with
// packets taking ten times as long to come back as everyone else's.
func TestEvictLongWayRound(t *testing.T) {
	d := &Download{workers: map[int]*worker{}, g: GreedProfile("greedy"), mgr: &Manager{}}
	now := time.Now()
	for i := 0; i < 6; i++ {
		seg := &segment{start: int64(i) << 24, pos: int64(i) << 24, end: int64(i+1) << 24}
		w := &worker{id: i, seg: seg, cancel: func() {}, connAt: now.Add(-10 * time.Second), speed: 2 << 20, rttUs: 30000}
		if i == 5 {
			w.speed, w.rttUs = 1<<20, 300000 // half the median: above the 40% rule, but 300 ms vs 30 ms
		}
		d.workers[i] = w
	}
	d.evictSlowLocked(now)
	if !d.workers[5].evicted.Load() {
		t.Fatal("the long-way-round connection wasn't replaced")
	}
	for i := 0; i < 5; i++ {
		if d.workers[i].evicted.Load() {
			t.Fatalf("connection #%d was replaced for no reason", i)
		}
	}
	if len(d.events) == 0 {
		t.Fatal("no event")
	}
	t.Log(d.events[0].M)
}
