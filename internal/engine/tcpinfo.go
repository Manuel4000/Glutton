package engine

import (
	"crypto/tls"
	"net"
	"syscall"
)

// tcpStats is the kernel's view of one connection.
type tcpStats struct {
	RTTus      uint32 // round trip, microseconds
	BytesIn    uint64
	DataSegsIn uint32
	OutOfOrder uint32 // packets that arrived out of order: loss or reordering upstream
	HasOOO     bool
}

// connTCPInfo digs the TCP socket out of TLS and Glutton's own wrappers.
func connTCPInfo(c net.Conn) (tcpStats, bool) {
	for {
		switch x := c.(type) {
		case *tls.Conn:
			c = x.NetConn()
			continue
		case *countingConn:
			c = x.Conn
			continue
		}
		break
	}
	sc, ok := c.(syscall.Conn)
	if !ok {
		return tcpStats{}, false
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		return tcpStats{}, false
	}
	var st tcpStats
	var got bool
	raw.Control(func(fd uintptr) { st, got = readTCPInfo(fd) })
	return st, got
}
