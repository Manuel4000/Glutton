package engine

import (
	"sort"
	"time"
)

// Shortest-remaining-first across downloads.
//
// When several downloads squeeze through the same bottleneck (usually your
// line), finishing the nearest one first lowers everyone's average wait
// without making the last one any later: that's SRPT, provably optimal for
// mean completion time. Bandwidth over TCP follows connection counts, so the
// download closest to done keeps its connections and the rest drop to two.
//
// But downloads from different servers often don't share a bottleneck, and
// then starving the others helps nobody. So Glutton never assumes: it runs a
// trial, and keeps the arrangement only if the leader got clearly faster
// while the total held up. Otherwise everything goes back to full speed and
// it doesn't try again for a while.

var (
	shareWarmup  = 5 * time.Second // let every download find its speed first
	shareTrial   = 6 * time.Second // long enough for the leader to ramp up
	shareBackoff = 2 * time.Minute // after a trial that didn't pay off
)

const shareConns = 2 // connections a download keeps while lending bandwidth

type shareState struct {
	phase   string // "" | trial | on
	leader  *Download
	until   time.Time
	backoff time.Time
	total   float64 // EWMA of the candidates' combined speed
	t0, s0  float64 // combined and leader speed before the trial
	wins    int     // trial: seconds in a row the leader has been clearly faster
	lenders map[*Download]bool
}

func (d *Download) remainingLocked() int64 { return d.size - d.done.Load() }

// setShareCap caps (n > 0) or uncaps (n == 0) a download's connections.
func (d *Download) setShareCap(n int, leader string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if n > 0 {
		if d.shareCap == 0 {
			d.preShare = d.target
			d.eventLocked("share", "Lending bandwidth to %s, which is closer to finishing — %d connections until it's done", leader, n)
		}
		d.shareCap = n
		d.target = min(d.target, n)
		return
	}
	if d.shareCap > 0 {
		d.shareCap = 0
		d.target = max(d.target, min(d.preShare, d.maxConns))
		d.phase, d.lastAdded = "probe", 0
		d.eventLocked("share", "Back to full appetite: %d connections", d.target)
	}
}

func (m *Manager) shareTick(now time.Time) {
	var cands []*Download
	for _, d := range m.list() {
		d.mu.Lock()
		ok := d.kind == "http" && d.status == StatusRunning && d.rangeOK && d.size > 0 && !d.opts.Static &&
			!d.startedAt.IsZero() && now.Sub(d.startedAt) > shareWarmup && d.remainingLocked() > 0
		d.mu.Unlock()
		if ok {
			cands = append(cands, d)
		}
	}
	s := &m.share
	total := 0.0
	for _, d := range cands {
		d.mu.Lock()
		total += d.speed
		d.mu.Unlock()
	}
	s.total = ewma(s.total, total, 0.4)

	release := func(backoff bool) {
		for d := range s.lenders {
			d.setShareCap(0, "")
		}
		s.phase, s.leader, s.lenders = "", nil, nil
		if backoff {
			s.backoff = now.Add(shareBackoff)
		}
	}
	if len(cands) < 2 {
		if s.phase != "" {
			release(false)
		}
		return
	}
	sort.Slice(cands, func(i, j int) bool {
		cands[i].mu.Lock()
		a := cands[i].remainingLocked()
		cands[i].mu.Unlock()
		cands[j].mu.Lock()
		b := cands[j].remainingLocked()
		cands[j].mu.Unlock()
		return a < b
	})
	speedOf := func(d *Download) float64 { d.mu.Lock(); defer d.mu.Unlock(); return d.speed }
	lend := func(leader *Download) {
		name := leader.View(false).Filename
		if s.lenders == nil {
			s.lenders = map[*Download]bool{}
		}
		for d := range s.lenders {
			if d == leader {
				d.setShareCap(0, "")
				delete(s.lenders, d)
			}
		}
		for _, d := range cands {
			if d != leader {
				d.setShareCap(shareConns, name)
				s.lenders[d] = true
			}
		}
		s.leader = leader
		leader.mu.Lock() // re-probe now, so it grows into the freed bandwidth
		if leader.phase == "hold" {
			leader.phase, leader.holdUntil = "probe", now
		}
		leader.mu.Unlock()
	}

	switch s.phase {
	case "":
		if now.Before(s.backoff) || s.total <= 0 {
			return
		}
		s.t0, s.s0, s.wins = s.total, speedOf(cands[0]), 0
		lend(cands[0])
		s.phase, s.until = "trial", now.Add(shareTrial)
	case "trial":
		if s.leader != cands[0] {
			release(false) // the field changed mid-trial: start over
			return
		}
		lead := speedOf(s.leader)
		if s.total >= 0.85*s.t0 && lead >= 1.2*s.s0 {
			s.wins++
		} else {
			s.wins = 0
		}
		// A gain must last: a burst of catch-up after a short stall (Windows
		// holds writes while it flushes a file) looks like one for a second.
		won := s.wins >= 2
		if now.Before(s.until) && !(won && now.After(s.until.Add(-shareTrial*2/3))) {
			return // a clear win can be called early; a loss only at the end
		}
		if won {
			s.phase = "on"
			s.leader.event("share", "Shortest first: the other downloads lent this one their bandwidth, %s/s → %s/s — it finishes sooner and theirs don't finish later", HumanBytes(s.s0), HumanBytes(lead))
		} else {
			s.leader.event("share", "Tried giving this download the others' bandwidth: no gain (%s/s → %s/s), so they don't share a bottleneck — everyone keeps full speed", HumanBytes(s.s0), HumanBytes(lead))
			release(true)
		}
	case "on":
		if s.total < 0.6*s.t0 { // conditions changed: the arrangement no longer pays
			release(true)
			return
		}
		if s.leader != cands[0] {
			// The leader finished (or a shorter one arrived): the bottleneck is
			// known to be shared, so pass the baton straight away.
			lend(cands[0])
			cands[0].event("share", "Your turn: the other downloads are lending this one their bandwidth")
		}
		for d := range s.lenders { // finished or paused lenders drop out
			if !contains(cands, d) {
				d.setShareCap(0, "")
				delete(s.lenders, d)
			}
		}
	}
}

func contains(ds []*Download, x *Download) bool {
	for _, d := range ds {
		if d == x {
			return true
		}
	}
	return false
}
