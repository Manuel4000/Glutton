package engine

import "syscall"

const ipUnicastIF = 31 // IP_UNICAST_IF and IPV6_UNICAST_IF (ws2ipdef.h)

// bindControl pins a socket to one network interface (IP_UNICAST_IF). For
// IPv4, Windows wants the interface index in network byte order.
func bindControl(_ string, index int, v6 bool) func(string, string, syscall.RawConn) error {
	return func(_, _ string, c syscall.RawConn) error {
		var err error
		c.Control(func(fd uintptr) {
			if v6 {
				err = syscall.SetsockoptInt(syscall.Handle(fd), syscall.IPPROTO_IPV6, ipUnicastIF, index)
			} else {
				u := uint32(index)
				be := u>>24 | (u>>8)&0xff00 | (u<<8)&0xff0000 | u<<24
				err = syscall.SetsockoptInt(syscall.Handle(fd), syscall.IPPROTO_IP, ipUnicastIF, int(int32(be)))
			}
		})
		return err
	}
}
