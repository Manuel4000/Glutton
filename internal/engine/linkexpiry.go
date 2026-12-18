package engine

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Links that stop working part way.
//
// Signed links (Amazon S3, Cloudflare R2, Google Cloud Storage, CloudFront,
// Azure, and the many sites built on them) carry an expiry time. After it,
// the server refuses every new request, but connections already open keep
// streaming. So the moment a link stops taking new connections, every open
// one is precious: Glutton stops opening, replacing and splitting
// connections, and a connection that finishes its own piece carries on into
// the next one if nobody else can fetch it, as far as its request reaches
// (the first connection asked for the whole file). Whatever still can't be
// reached waits for a fresh link (Manager.Relink), keeping what's done.

// linkExpiry reads when a signed link stops working; zero if it doesn't say.
func linkExpiry(raw string) time.Time {
	u, err := url.Parse(raw)
	if err != nil {
		return time.Time{}
	}
	q := map[string]string{}
	for k, v := range u.Query() {
		if len(v) > 0 {
			q[strings.ToLower(k)] = v[0]
		}
	}
	signed := func(dateKey, expKey string) time.Time {
		t, err := time.Parse("20060102T150405Z", q[dateKey])
		n, err2 := strconv.ParseInt(q[expKey], 10, 64)
		if err != nil || err2 != nil || n <= 0 || n > 400*86400 {
			return time.Time{}
		}
		return t.Add(time.Duration(n) * time.Second)
	}
	if t := signed("x-amz-date", "x-amz-expires"); !t.IsZero() { // S3 SigV4, R2, MinIO, B2, Wasabi...
		return t
	}
	if t := signed("x-goog-date", "x-goog-expires"); !t.IsZero() { // Google Cloud Storage V4
		return t
	}
	if v := q["se"]; v != "" && q["sig"] != "" { // Azure shared access signature
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			return t
		}
	}
	for _, k := range []string{"expires", "x-expires"} { // S3 SigV2, CloudFront, GCS V2, many CDNs
		if n, err := strconv.ParseInt(q[k], 10, 64); err == nil && n > 1_000_000_000 && n < 10_000_000_000_000 {
			if n > 100_000_000_000 {
				n /= 1000 // milliseconds
			}
			return time.Unix(n, 0)
		}
	}
	return time.Time{}
}

// noteExpiryLocked says when the link expires, once, when the download starts.
func (d *Download) noteExpiryLocked(now time.Time) {
	if len(d.opts.URLs) == 0 {
		return
	}
	d.linkExp = linkExpiry(d.opts.URLs[0])
	if d.linkExp.IsZero() || d.linkShut {
		return
	}
	left := d.linkExp.Sub(now)
	switch {
	case left <= 0:
		d.eventLocked("info", "This link was signed to stop working at %s, %s ago: if the server agrees, it needs a fresh one", d.linkExp.Local().Format("15:04:05"), left.Abs().Round(time.Second))
	case left < 24*time.Hour:
		d.eventLocked("info", "This link is signed to stop working at %s (in %s). Connections open by then keep going", d.linkExp.Local().Format("15:04:05"), left.Round(time.Second))
	}
}

// shutLinkLocked: the link takes no new connections. Keep every open one.
func (d *Download) shutLinkLocked(why string) {
	if d.linkShut {
		return
	}
	d.linkShut = true
	d.target = len(d.workers)
	d.eventLocked("info", "The link stopped taking new connections (%s). The %d still open carry on, each finishing its own part and any part next to it that nobody else can fetch; nothing gets replaced or split from now on", why, d.serving)
}

// linkGoneErr is how a download ends when the link died with bytes left.
func (d *Download) linkGoneErrLocked() error {
	left := max(0, d.size-d.done.Load())
	return fmt.Errorf("the link expired with %s still to fetch. Copy a fresh link for the same file from the site and choose Use a new link: the %s already here is kept",
		HumanBytes(float64(left)), HumanBytes(float64(d.done.Load())))
}

// carryOnLocked finds the piece that starts where a connection's piece just
// ended, if nobody is fetching it, and hands it to that connection: its
// response is already streaming those bytes. Caller holds d.mu.
func (d *Download) carryOnLocked(w *worker, done *segment, from, respEnd int64) *segment {
	if !d.linkShut || from >= respEnd {
		return nil
	}
	for _, nx := range d.segs {
		if nx == done || nx.w != nil || nx.racer != nil {
			continue
		}
		p, e := nx.bounds()
		if nx.start == from && p < e {
			done.release(w)
			nx.w, w.seg = w, nx
			d.carried++
			return nx
		}
	}
	return nil
}

// Relink gives a download a fresh link for the same file (a signed link
// that expired, say) and carries on from where it is. The size and the
// file's version tag are checked on the first bytes, so a link to another
// file can't be stitched in.
func (m *Manager) Relink(id, link string) error {
	d := m.Get(id)
	if d == nil {
		return errors.New("not found")
	}
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("that isn't a web address")
	}
	d.mu.Lock()
	kind, st := d.kind, d.status
	d.mu.Unlock()
	if kind != "http" {
		return errors.New("only a plain web download can take a new link")
	}
	if st == StatusDone {
		return errors.New("that download is already finished")
	}
	d.stop(StatusPaused)
	d.mu.Lock()
	urls := append([]string{u.String()}, d.opts.URLs[min(1, len(d.opts.URLs)):]...)
	d.opts.URLs, d.mirrors, d.resolved = urls, nil, ""
	d.linkShut, d.linkExp = false, time.Time{}
	d.status, d.errMsg = StatusQueued, ""
	d.eventLocked("info", "New link from you: %s — carrying on from %s", u.Host, HumanBytes(float64(d.done.Load())))
	d.mu.Unlock()
	m.markDirty()
	m.schedule()
	return nil
}
