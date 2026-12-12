package engine

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Manuel4000/Glutton/internal/torrent"
)

type btState struct {
	meta *torrent.Meta
	sess *torrent.Session
	have []byte
	last torrent.Stats
	mini string // low-resolution chunk map for the list view
}

func (d *Download) isTorrent() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.kind == "torrent"
}

// restoreTorrentMeta rebuilds torrent metadata after a restart.
func (d *Download) restoreTorrentMeta(infoRaw []byte) {
	if d.opts.Torrent != "" {
		if raw, err := base64.StdEncoding.DecodeString(d.opts.Torrent); err == nil {
			if m, err := torrent.ParseTorrentFile(raw); err == nil {
				d.bt.meta = m
				return
			}
		}
	}
	if len(d.opts.URLs) > 0 {
		if m, err := torrent.ParseMagnet(d.opts.URLs[0]); err == nil {
			if len(infoRaw) > 0 {
				if in, err := torrent.ParseInfo(infoRaw); err == nil && sha1Of(infoRaw) == m.InfoHash {
					m.Info = in
				}
			}
			d.bt.meta = m
		}
	}
}

func (d *Download) runTorrent() {
	cl, err := d.mgr.btClient()
	if err != nil {
		d.setError(err.Error())
		return
	}
	d.mu.Lock()
	meta := d.bt.meta
	src := d.opts.URLs[0]
	d.mu.Unlock()
	if meta == nil && isTorrentURL(src) {
		d.event("info", "Fetching the .torrent file from %s", hostOf(src))
		ctx, cancel := context.WithTimeout(d.ctx, 45*time.Second)
		meta, err = torrent.FetchTorrentFile(ctx, d.mgr.client, src)
		cancel()
		if err != nil {
			if d.ctx.Err() == nil {
				d.setError("could not get the .torrent file: " + err.Error())
			}
			return
		}
		if dup := d.mgr.findTorrent(meta.InfoHash, d); dup != nil {
			d.setError("this torrent is already in your list")
			return
		}
		d.mu.Lock()
		d.bt.meta = meta
		d.mu.Unlock()
	}
	if meta == nil {
		d.setError("this torrent's details were lost — remove it and add the link again")
		return
	}
	g := d.mgr.greed()
	set := d.mgr.Settings()
	d.mu.Lock()
	d.limiter = NewLimiter(d.opts.RateLimit)
	cfg := torrent.SessionConfig{Dir: d.dir, MaxPeers: g.MaxPeers, HalfOpen: g.HalfOpen, Slots: g.Slots,
		PipelineMin: g.Pipeline, DupBlocks: g.DupBlocks, WebseedConns: g.WebseedConns, Sequential: d.opts.Sequential,
		SeedRatio: set.SeedRatio, Down: multiWaiter{d.limiter, d.mgr.limiter}, Up: d.mgr.upLimiter, Have: d.bt.have, Files: d.opts.Files,
		OnEvent: func(k, m string) { d.event(k, "%s", m) }}
	d.filename = meta.Name()
	d.status = StatusRunning
	d.startedAt = time.Now()
	d.secAt = time.Now()
	d.mu.Unlock()

	sess, err := cl.NewSession(meta, cfg)
	if err != nil {
		d.setError(err.Error())
		return
	}
	d.mu.Lock()
	d.bt.sess = sess
	d.eventLocked("info", "Joining the swarm (%s mode: up to %d peers, %d connection attempts at once, %d-deep request pipelines)", g.Name, g.MaxPeers, g.HalfOpen, g.Pipeline)
	if meta.Info == nil {
		d.eventLocked("info", "Magnet link: asking trackers and the DHT network who has it")
	}
	d.mu.Unlock()

	errCh := make(chan error, 1)
	go func() { errCh <- sess.Run(d.ctx) }()
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	last := time.Now()
	lastSave := time.Now()

	// The pieces saved as finished must be on disk (see durable.go): note
	// them, flush, then save the note; a newer note always wins.
	var (
		flushing      atomic.Bool
		noteMu        sync.Mutex
		noted, stored uint64
	)
	keep := func(n uint64, bits []byte) {
		noteMu.Lock()
		defer noteMu.Unlock()
		if n <= stored {
			return
		}
		stored = n
		d.mu.Lock()
		d.bt.have = bits
		d.mu.Unlock()
		d.mgr.markDirty()
	}
	note := func() uint64 {
		noteMu.Lock()
		defer noteMu.Unlock()
		noted++
		return noted
	}
	for {
		select {
		case err := <-errCh:
			d.syncTorrent(sess, time.Now(), &last)
			keep(note(), sess.HaveBits()) // the session flushed its files as it ended
			d.mu.Lock()
			d.bt.sess = nil
			if err == nil {
				d.status = StatusDone
				d.finishedAt = time.Now()
				d.speed = 0
			}
			d.mu.Unlock()
			d.mgr.markDirty()
			switch {
			case err == nil:
				d.mgr.notifyDone(d)
			case d.ctx.Err() != nil:
			default:
				d.event("error", "%s", err.Error())
				d.setError(err.Error())
			}
			return
		case now := <-t.C:
			d.syncTorrent(sess, now, &last)
			if now.Sub(lastSave) > 3*time.Second && flushing.CompareAndSwap(false, true) {
				lastSave = now
				n, bits := note(), sess.HaveBits()
				go func() {
					defer flushing.Store(false)
					if sess.Flush() == nil {
						keep(n, bits)
					}
				}()
			}
		}
	}
}

func (d *Download) syncTorrent(sess *torrent.Session, now time.Time, last *time.Time) {
	st := sess.Stats(240, false)
	info := sess.Info()
	dt := now.Sub(*last).Seconds()
	*last = now
	d.mu.Lock()
	defer d.mu.Unlock()
	d.bt.last = st
	if len(st.Cells) > 0 {
		d.bt.mini = base64.StdEncoding.EncodeToString(st.Cells)
	}
	if info != nil {
		d.size = info.Total
		d.filename = info.Name
		if d.bt.meta.Info == nil {
			d.bt.meta.Info = info
		}
	}
	d.done.Store(st.Done)
	d.speed = st.Down
	if st.Peers > d.peakConns {
		d.peakConns = st.Peers
	}
	switch st.Phase {
	case "seeding":
		d.status = StatusSeeding
	case "done":
	default:
		d.status = StatusRunning
		d.activeSecs += dt
	}
	if now.Sub(d.secAt) >= time.Second {
		d.history = append(d.history, st.Down)
		if len(d.history) > 90 {
			d.history = d.history[len(d.history)-90:]
		}
		d.secAt = now
	}
}

// TorrentView is the swarm part of a download's view.
type TorrentView struct {
	torrent.Stats
	Map   string `json:"map,omitempty"`
	Act   string `json:"act,omitempty"`
	Avail string `json:"avail,omitempty"`
}

func (d *Download) torrentViewLocked(detail bool) *TorrentView {
	if d.bt.sess != nil && detail {
		sess := d.bt.sess
		d.mu.Unlock()
		st := sess.Stats(1024, true)
		d.mu.Lock()
		return &TorrentView{Stats: st, Map: base64.StdEncoding.EncodeToString(st.Cells),
			Act: base64.StdEncoding.EncodeToString(st.Act), Avail: base64.StdEncoding.EncodeToString(st.Avail)}
	}
	v := &TorrentView{Stats: d.bt.last}
	v.PeerList, v.Trackers, v.Files, v.Webseeds = nil, nil, nil, nil
	if d.bt.meta != nil {
		v.InfoHash = d.bt.meta.HexHash()
		if v.Name == "" {
			v.Name = d.bt.meta.Name()
		}
	}
	return v
}

func short(h string) string {
	if len(h) > 10 {
		return h[:10]
	}
	return h
}

var _ = fmt.Sprint

func sha1Of(b []byte) [20]byte { return sha1.Sum(b) }
