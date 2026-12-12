package torrent

import (
	"net"
	"syscall"
)

// hearThisMachine lets the listener hear announcements from other programs
// on this computer. Go's multicast listener turns loopback off, and on
// Windows (unlike Linux and macOS) that setting filters what the socket
// receives, so a second torrent program here would never be heard.
func hearThisMachine(c *net.UDPConn) {
	rc, err := c.SyscallConn()
	if err != nil {
		return
	}
	rc.Control(func(fd uintptr) {
		syscall.SetsockoptInt(syscall.Handle(fd), syscall.IPPROTO_IP, syscall.IP_MULTICAST_LOOP, 1)
	})
}
