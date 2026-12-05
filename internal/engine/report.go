package engine

import (
	"fmt"
	"net/url"
	"path"
	"regexp"
	"runtime"
	"strings"
	"time"
)

// Report describes a download in plain text, for pasting into a bug report or
// a chat: what Glutton saw and decided. Links are cut to their host (paths and
// query strings can carry names and signed keys), and so is anything that
// looks like a link inside the events. A proxy is only said to be in use.
func (d *Download) Report(version string) string {
	v := d.View(true)
	d.mu.Lock()
	mode, maxC := d.g.Name, d.maxConns
	peakServing := d.peakServing
	d.mu.Unlock()
	set := d.mgr.Settings()

	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	line("Glutton %s report, %s/%s, %s", version, runtime.GOOS, runtime.GOARCH, time.Now().Format("2006-01-02 15:04 MST"))
	line("Link: %s", safeLink(v.URL))
	if ext := path.Ext(v.Filename); ext != "" {
		line("File type: %s", strings.ToLower(ext))
	}
	switch v.Status {
	case StatusDone:
		line("Status: finished, %s in %.1fs, %s/s average", HumanBytes(float64(v.Size)), v.Elapsed, HumanBytes(float64(v.Size)/max(v.Elapsed, 0.1)))
	default:
		size := "unknown size"
		if v.Size > 0 {
			size = fmt.Sprintf("%.1f%% of %s", float64(v.Done)/float64(v.Size)*100, HumanBytes(float64(v.Size)))
		}
		line("Status: %s, %s after %.1fs, %s/s now", v.Status, size, v.Elapsed, HumanBytes(v.Speed))
	}
	if v.Error != "" {
		line("Error: %s", scrubLinks(v.Error))
	}
	if v.Warning != "" {
		line("Warning: %s", scrubLinks(v.Warning))
	}
	if n, ok := map[string]string{"polite": "Nibble", "fast": "Feast", "greedy": "Gorge"}[mode]; ok {
		mode = n
	}
	line("Kind: %s; byte ranges: %s; appetite: %s (up to %d connections); started from a learned number: %s", v.Kind, yesNo(v.RangeOK), mode, maxC, yesNo(v.Learned))
	line("Connections: peak %d open, peak %d streaming at once, %d now, target %d, phase %s", v.PeakConns, peakServing, v.Conns, v.Target, v.Phase)
	line("Splits %d, tail races won %d, slow connections replaced %d", v.Steals, v.Races, v.Evictions)
	if v.Limit != "" {
		line("Diagnosed speed limit: %s", v.Limit)
	}
	if v.TLSFull+v.TLSResumed > 0 {
		line("TLS: %d full handshakes, %d resumed", v.TLSFull, v.TLSResumed)
	}
	proxy := "system setting"
	switch set.Proxy {
	case "direct":
		proxy = "none"
	case "":
	default:
		proxy = "yes"
	}
	line("Settings: proxy %s; hunting %s; networks used together %d; speed limit %s", proxy, yesNo(set.Hunt), max(1, len(v.Networks)), rateText(v.RateLimit))
	if len(v.Mirrors) > 0 {
		var ms []string
		for _, m := range v.Mirrors {
			ms = append(ms, fmt.Sprintf("%s (%s, %s)", m.Host, HumanBytes(float64(m.Bytes)), m.State))
		}
		line("Sources: %s", strings.Join(ms, "; "))
	}
	if len(v.History) > 0 {
		var hs []string
		for _, x := range v.History {
			hs = append(hs, fmt.Sprintf("%.0f", x/1024))
		}
		line("Speed, one figure per second, last %ds (KB/s): %s", len(v.History), strings.Join(hs, " "))
	}
	if len(v.ConnList) > 0 {
		line("Connections now:")
		for _, c := range v.ConnList {
			rtt := ""
			if c.RTT > 0 {
				rtt = fmt.Sprintf(", round trip %.0f ms", c.RTT)
			}
			line("  #%d %s: %s, %s/s for %.0fs%s", c.ID, c.Host, c.State, HumanBytes(c.Speed), c.Age, rtt)
		}
	}
	if len(v.Events) > 0 {
		t0 := v.Events[0].T
		line("Events (seconds from the first one shown):")
		for _, e := range v.Events {
			line("  %7.1f  %-8s %s", float64(e.T-t0)/1000, e.K, scrubLinks(e.M))
		}
	}
	return b.String()
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func rateText(n int64) string {
	if n <= 0 {
		return "none"
	}
	return HumanBytes(float64(n)) + "/s"
}

// safeLink keeps a link's scheme and host: its path and query can carry a
// file name or a signed key.
func safeLink(s string) string {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		if strings.HasPrefix(s, "magnet:") {
			return "magnet link"
		}
		return "(not shown)"
	}
	out := u.Scheme + "://" + u.Hostname()
	if p := u.Port(); p != "" {
		out += ":" + p
	}
	if u.Path != "" && u.Path != "/" || u.RawQuery != "" {
		out += "/… (path and query left out)"
	}
	return out
}

var linkRe = regexp.MustCompile(`(?i)\b(https?|ftp)://[^\s"'<>)]+`)

func scrubLinks(s string) string {
	return linkRe.ReplaceAllStringFunc(s, func(l string) string {
		u, err := url.Parse(l)
		if err != nil || u.Host == "" {
			return "(link)"
		}
		return u.Scheme + "://" + u.Host + "/…"
	})
}
