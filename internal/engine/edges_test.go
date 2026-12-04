package engine

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestHuntEdgesElsewhere(t *testing.T) {
	// A server that really answers, on every loopback address.
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	_, port, _ := net.SplitHostPort(ln.Addr().String())

	// Fake DoH: the plain answer is one edge; asked as if from elsewhere,
	// it hands out others, including one that never answers (TEST-NET-1).
	doh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip := "127.0.0.2"
		switch r.URL.Query().Get("edns_client_subnet") {
		case "":
		case elsewhere[0]:
			ip = "127.0.0.3"
		case elsewhere[1]:
			ip = "192.0.2.1"
		default:
			ip = "127.0.0.4"
		}
		if r.URL.Query().Get("type") != "1" {
			json.NewEncoder(w).Encode(map[string]any{})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"Answer": []map[string]any{{"type": 1, "data": ip}}})
	}))
	defer doh.Close()
	oc, og := dohCloudflare, dohGoogle
	dohCloudflare, dohGoogle = doh.URL, doh.URL
	defer func() { dohCloudflare, dohGoogle = oc, og }()

	sp := &ipSpreader{}
	r := sp.HuntEdges(context.Background(), doh.Client(), "edges.invalid", port)
	if r.Total != 4 || r.BySource["other regions"] != 3 {
		t.Fatalf("found %d addresses %v, want 4 with 3 from other regions", r.Total, r.BySource)
	}
	if r.Answering != 3 {
		t.Fatalf("%d answered, want 3 (192.0.2.1 never does)", r.Answering)
	}
	for _, ip := range sp.cache["edges.invalid"].ips {
		if ip == netip.MustParseAddr("192.0.2.1") {
			t.Fatal("the dead address was kept")
		}
	}
}
