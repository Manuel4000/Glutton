package engine

import (
	"testing"
	"time"
)

func TestLearnedSitesForgetOne(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, false)
	m.learn("a.example", 8)
	m.learn("b.example", 32)
	m.learn("c.example", 4)
	m.profMu.Lock()
	m.profiles["old.example"] = HostProfile{Conns: 16, At: time.Now().Add(-40 * 24 * time.Hour)} // too old to be used
	m.profMu.Unlock()
	got := m.LearnedSites()
	if len(got) != 3 || got[0].Host != "c.example" {
		t.Fatalf("listed %+v, want a, b, c newest first, without the stale one", got)
	}
	m.ForgetHost("b.example")
	m2 := NewManager(dir, false) // what's on disk
	hosts := map[string]bool{}
	for _, s := range m2.LearnedSites() {
		hosts[s.Host] = true
	}
	if !hosts["a.example"] || !hosts["c.example"] || hosts["b.example"] {
		t.Fatalf("after forgetting b, on disk: %v", hosts)
	}
}
