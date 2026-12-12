//go:build !windows

package torrent

import "net"

// hearThisMachine: elsewhere loopback is a sending-side setting, and the
// announcing socket keeps the default (on).
func hearThisMachine(c *net.UDPConn) {}
