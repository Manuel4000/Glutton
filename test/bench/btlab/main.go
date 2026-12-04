// btlab: a tiny tracker and .torrent maker for testing Glutton swarms locally.
//
//	btlab tracker [-addr 127.0.0.1:6969]
//	btlab make -o out.torrent [-tracker URL] [-webseed URL] [-piece 1048576] FILE
package main

import (
	"encoding/binary"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"sync"

	"github.com/Manuel4000/Glutton/internal/torrent"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Println("usage: btlab tracker | btlab make")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "tracker":
		fs := flag.NewFlagSet("tracker", flag.ExitOnError)
		addr := fs.String("addr", "127.0.0.1:6969", "listen address")
		fs.Parse(os.Args[2:])
		var mu sync.Mutex
		swarm := map[string]map[netip.AddrPort]bool{}
		http.HandleFunc("/announce", func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			ih := q.Get("info_hash")
			port, _ := strconv.Atoi(q.Get("port"))
			host, _, _ := netSplit(r.RemoteAddr)
			ip, err := netip.ParseAddr(host)
			if err != nil || port <= 0 {
				w.Write(torrent.Encode(map[string]any{"failure reason": "bad request"}))
				return
			}
			me := netip.AddrPortFrom(ip.Unmap(), uint16(port))
			mu.Lock()
			if swarm[ih] == nil {
				swarm[ih] = map[netip.AddrPort]bool{}
			}
			if q.Get("event") == "stopped" {
				delete(swarm[ih], me)
			} else {
				swarm[ih][me] = true
			}
			var peers []byte
			seeds := 0
			for p := range swarm[ih] {
				if p != me {
					peers = append(peers, p.Addr().AsSlice()...)
					peers = binary.BigEndian.AppendUint16(peers, p.Port())
				}
			}
			n := len(swarm[ih])
			mu.Unlock()
			if q.Get("left") == "0" {
				seeds++
			}
			w.Write(torrent.Encode(map[string]any{"interval": int64(60), "complete": int64(seeds), "incomplete": int64(n - seeds), "peers": string(peers)}))
		})
		log.Printf("tracker on http://%s/announce", *addr)
		log.Fatal(http.ListenAndServe(*addr, nil))
	case "make":
		fs := flag.NewFlagSet("make", flag.ExitOnError)
		out := fs.String("o", "out.torrent", "output file")
		tr := fs.String("tracker", "", "tracker URL")
		ws := fs.String("webseed", "", "web seed URL")
		piece := fs.Int64("piece", 1<<20, "piece length")
		fs.Parse(os.Args[2:])
		var trs, wss []string
		if *tr != "" {
			trs = []string{*tr}
		}
		if *ws != "" {
			wss = []string{*ws}
		}
		b, err := torrent.MakeTorrent(fs.Arg(0), *piece, trs, wss)
		if err != nil {
			log.Fatal(err)
		}
		os.WriteFile(*out, b, 0o644)
		m, _ := torrent.ParseTorrentFile(b)
		fmt.Println(m.Magnet())
	}
}

func netSplit(a string) (string, string, error) {
	for i := len(a) - 1; i >= 0; i-- {
		if a[i] == ':' {
			h := a[:i]
			if len(h) > 1 && h[0] == '[' {
				h = h[1 : len(h)-1]
			}
			return h, a[i+1:], nil
		}
	}
	return a, "", fmt.Errorf("bad addr")
}
