package engine

import (
	"math"
	"time"
)

// Naming the server's speed limit.
//
// Every measurement window the controller knows how many connections were
// open, the total speed, and the typical speed of one connection. Two of
// those, taken at different connection counts, tell the two common limits
// apart:
//
//   - a cap per connection (a token bucket, or a TCP window on a far-away
//     server): total speed grows in step with connections, while each one
//     keeps the same speed. More connections, more speed.
//   - a cap on the total (the server's per-download limit, or your line):
//     total speed stays put while each connection's share shrinks. More
//     connections only add load, so Glutton goes back to the smaller count.

type diagSample struct {
	at    time.Time
	n     int
	total float64
	med   float64
}

type limitDiag struct {
	samples []diagSample
	kind    string // "" | conn | total
	rate    float64
}

func (d *Download) diagnoseLocked(now time.Time, active int, cur float64) {
	med := d.medianConnSpeedLocked()
	if active < 2 || cur <= 0 || med <= 0 {
		return
	}
	g := &d.diag
	g.samples = append(g.samples, diagSample{now, active, cur, med})
	keep := g.samples[:0]
	for _, s := range g.samples {
		if now.Sub(s.at) < 40*time.Second {
			keep = append(keep, s)
		}
	}
	g.samples = keep
	// Compare with the earliest recent sample taken at clearly fewer connections.
	var old *diagSample
	for i := range g.samples {
		if s := &g.samples[i]; float64(active) >= 1.3*float64(s.n) {
			old = s
			break
		}
	}
	if old == nil {
		return
	}
	nRatio := float64(active) / float64(old.n)
	tRatio := cur / old.total
	mRatio := med / old.med
	switch {
	case math.Abs(tRatio/nRatio-1) < 0.15 && math.Abs(mRatio-1) < 0.12:
		if g.kind != "conn" || math.Abs(med/g.rate-1) > 0.25 {
			g.kind, g.rate = "conn", med
			d.eventLocked("diag", "Diagnosis: each connection tops out at about %s/s (%d connections gave %s/s, %d give %s/s) — a per-connection cap, so more connections means more speed",
				HumanBytes(med), old.n, HumanBytes(old.total), active, HumanBytes(cur))
		}
	case nRatio >= 1.5 && math.Abs(tRatio-1) < 0.06 && mRatio < 0.8:
		if g.kind != "total" || math.Abs(cur/g.rate-1) > 0.25 {
			g.kind, g.rate = "total", cur
			back := ""
			if d.target > old.n && d.shareCap == 0 {
				d.target, d.lastAdded = old.n, 0
				d.phase, d.holdUntil = "hold", now.Add(60*time.Second)
				back = " Going back to " + itoa64(int64(old.n)) + ": same speed, less load."
			}
			d.eventLocked("diag", "Diagnosis: the total is capped at about %s/s — %d connections and %d both get it, each just gets a smaller share. The limit is the server's total or your line, not per connection.%s",
				HumanBytes(cur), old.n, active, back)
		}
	}
}

// text describes the diagnosed limit for "Under the hood".
func (g *limitDiag) text() string {
	switch g.kind {
	case "conn":
		return "about " + HumanBytes(g.rate) + "/s per connection"
	case "total":
		return "about " + HumanBytes(g.rate) + "/s in total"
	}
	return ""
}
