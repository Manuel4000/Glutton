package engine

import (
	"context"
	"fmt"
	"time"
)

// When a server says "too many" (429 or 503), Glutton cuts down to the
// connections it has open — fast, and right for the common limit on
// connections at once. But a refusal that comes while fewer connections are
// streaming than the server has already allowed at once can't be about the
// number of connections: it's a limit on requests (how fast, or how many in a
// while). Those refusals don't lower the cap; the refused connection just waits
// and asks again. Without this, a download whose connections finish their
// pieces one by one, each refused a new one, used to talk itself down to a
// single connection.

const throttleGiveUp = 3 * time.Minute // refused this long with nothing streaming: give up

type throttleState struct {
	since   time.Time // first refusal (zero = never refused)
	refused int       // refusals since the last event about them
	toldAt  time.Time
	served  time.Time // last time a request was accepted
	toldReq bool      // said once that this looks like a limit on requests
}

// servingLocked marks w as receiving data from the server.
func (d *Download) servingLocked(w *worker, now time.Time) {
	if w.serving {
		return
	}
	w.serving = true
	d.serving++
	d.peakServing = max(d.peakServing, d.serving)
	d.thr.served = now
}

func (d *Download) notServingLocked(w *worker) {
	if w.serving {
		w.serving = false
		d.serving--
	}
}

// throttledLocked handles a "too many" (429/503) on a connection. It returns an
// error when the server has refused everything for long enough that waiting is
// pointless.
func (d *Download) throttledLocked(fe *fetchErr, now time.Time) error {
	t := &d.thr
	if t.since.IsZero() {
		t.since, t.toldAt = now, now
	}
	t.refused++
	quiet := now.Sub(d.throttledAt) > 2*time.Second // a new round of refusals, not more of the last one
	d.throttledAt = now
	if quiet {
		open := 0 // connections streaming or waiting for an answer
		for _, x := range d.workers {
			if x.cancel != nil {
				open++
			}
		}
		switch {
		case d.serving < d.peakServing:
			// Fewer streaming than the server has let in at once: it's
			// limiting requests, not connections. Keep the connections.
			if !t.toldReq {
				d.eventLocked("throttle", "Server refused a new request (%d) with %d of the %d connections it has allowed at once streaming — a limit on requests, not connections, so keeping them", fe.status, d.serving, d.peakServing)
				t.toldReq, t.toldAt, t.refused = true, now, 0
			}
		case max(1, open) < d.target:
			d.target = max(1, open)
			d.maxConns = d.target
			d.phase, d.holdUntil = "hold", now.Add(time.Minute)
			d.eventLocked("throttle", "Server refused more connections (%d) — capping at %d", fe.status, d.target)
			t.toldAt, t.refused = now, 0
		}
	}
	if now.Sub(t.toldAt) > 20*time.Second && t.refused > 0 {
		d.eventLocked("throttle", "Server refused %d request%s in the last %s; %d connection%s streaming", t.refused, plural(t.refused), now.Sub(t.toldAt).Round(time.Second), d.serving, plural(d.serving))
		t.toldAt, t.refused = now, 0
	}
	if d.serving == 0 {
		last := t.served
		if last.Before(t.since) {
			last = t.since
		}
		if now.Sub(last) > throttleGiveUp {
			return &fetchErr{status: fe.status, msg: fmt.Sprintf("the server kept refusing for %s (%s) — try again later", throttleGiveUp, fe.msg), fatal: true}
		}
	}
	return nil
}

// probeThrottled waits out a "too many" on the very first request (common
// right after downloading from the same server), then asks again.
func (d *Download) probeThrottled(ctx context.Context, fe *fetchErr, attempt int) bool {
	if attempt >= 8 {
		return false
	}
	wait := min(time.Duration(1<<attempt)*time.Second, 30*time.Second)
	if fe.retryAfter > wait {
		wait = min(fe.retryAfter, 2*time.Minute)
	}
	d.mu.Lock()
	if d.thr.since.IsZero() {
		d.thr.since = time.Now()
	}
	d.eventLocked("throttle", "Server is rate-limiting (%d) — asking again in %s", fe.status, wait.Round(time.Second))
	d.mu.Unlock()
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
