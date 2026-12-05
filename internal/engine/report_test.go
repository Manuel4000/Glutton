package engine

import (
	"strings"
	"testing"
)

func TestReportKeepsLinksPrivate(t *testing.T) {
	data := randData(3 << 20)
	srv, _ := limitServer(data, 0, 0, 0, 0, 1) // first request refused: the report has a throttle event
	defer srv.Close()
	secret := "/files/My%20Holiday.mp4?token=SECRET123&sig=abc"
	d := runDownload(t, Options{URLs: []string{srv.URL + secret}, Dir: t.TempDir()})
	d.event("info", "Redirected to %s", srv.URL+"/other/path?key=SECRET456")
	r := d.Report("9.9.9")
	t.Log("\n" + r)
	for _, bad := range []string{"SECRET", "Holiday", "/files/", "/other/"} {
		if strings.Contains(r, bad) {
			t.Errorf("report leaks %q", bad)
		}
	}
	for _, want := range []string{"Glutton 9.9.9", "Link: http://127.0.0.1:", "path and query left out", "Status: finished", "File type: .mp4", "asking again", "Events"} {
		if !strings.Contains(r, want) {
			t.Errorf("report lacks %q", want)
		}
	}
}
