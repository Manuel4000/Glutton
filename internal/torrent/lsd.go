package torrent

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"
)

// Local Service Discovery (BEP 14): announce our torrents on the LAN by
// multicast and pick up neighbours in the same swarm — LAN-speed transfers.

var lsdGroup = &net.UDPAddr{IP: net.IPv4(239, 192, 152, 143), Port: 6771}

func (c *Client) startLSD() {
	conn, err := net.ListenMulticastUDP("udp4", nil, lsdGroup)
	if err != nil {
		c.mu.Lock()
		c.LSDInfo = "unavailable"
		c.mu.Unlock()
		return
	}
	hearThisMachine(conn)
	cookie := make([]byte, 4)
	rand.Read(cookie)
	c.lsdCookie = hex.EncodeToString(cookie)
	c.mu.Lock()
	c.LSDInfo = "listening"
	c.mu.Unlock()
	go func() {
		<-c.closed
		conn.Close()
	}()
	go func() {
		buf := make([]byte, 2048)
		for {
			n, from, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			func() {
				defer survive("a local network announcement", nil, &c.mu)
				c.handleLSD(buf[:n], from)
			}()
		}
	}()
	go func() {
		t := time.NewTicker(5 * time.Minute)
		defer t.Stop()
		for {
			c.announceLSD()
			select {
			case <-c.closed:
				return
			case <-t.C:
			case <-c.lsdKick:
			}
		}
	}()
}

func (c *Client) announceLSD() {
	c.mu.Lock()
	sessions := make(map[[20]byte]*Session, len(c.sessions))
	for ih, s := range c.sessions {
		sessions[ih] = s
	}
	c.mu.Unlock()
	var hashes []string
	for ih, s := range sessions {
		s.mu.Lock()
		private := s.info != nil && s.info.Private
		s.mu.Unlock()
		if !private {
			hashes = append(hashes, hex.EncodeToString(ih[:]))
		}
	}
	if len(hashes) == 0 {
		return
	}
	conn, err := net.DialUDP("udp4", nil, lsdGroup)
	if err != nil {
		return
	}
	defer conn.Close()
	var b strings.Builder
	fmt.Fprintf(&b, "BT-SEARCH * HTTP/1.1\r\nHost: 239.192.152.143:6771\r\nPort: %d\r\n", c.Port)
	for _, h := range hashes {
		fmt.Fprintf(&b, "Infohash: %s\r\n", h)
	}
	fmt.Fprintf(&b, "cookie: %s\r\n\r\n\r\n", c.lsdCookie)
	conn.Write([]byte(b.String()))
}

func (c *Client) handleLSD(msg []byte, from *net.UDPAddr) {
	r := bufio.NewReader(bytes.NewReader(msg))
	line, err := r.ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "BT-SEARCH") {
		return
	}
	req, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(append([]byte("GET / HTTP/1.1\r\n"), msg[len(line):]...))))
	if err != nil {
		return
	}
	if req.Header.Get("Cookie") == c.lsdCookie {
		return // our own announcement
	}
	port, err := strconv.Atoi(req.Header.Get("Port"))
	if err != nil || port <= 0 || port > 65535 {
		return
	}
	ip, ok := netip.AddrFromSlice(from.IP.To4())
	if !ok {
		return
	}
	ap := netip.AddrPortFrom(ip, uint16(port))
	for _, h := range req.Header.Values("Infohash") {
		b, err := hex.DecodeString(strings.TrimSpace(h))
		if err != nil || len(b) != 20 {
			continue
		}
		var ih [20]byte
		copy(ih[:], b)
		c.mu.Lock()
		s := c.sessions[ih]
		c.mu.Unlock()
		if s == nil {
			continue
		}
		s.mu.Lock()
		if s.info != nil && s.info.Private {
			s.mu.Unlock()
			continue
		}
		if s.addPeersLocked([]netip.AddrPort{ap}, "lan") > 0 {
			s.event("lan", "Found a peer on your local network: %s — LAN-speed transfers", ap)
		}
		s.mu.Unlock()
	}
}

// LSDStatus reports whether local peer discovery is running.
func (c *Client) LSDStatus() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.LSDInfo
}
