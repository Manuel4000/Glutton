package engine

import "syscall"

// bindControl pins a socket to one network interface. Since Linux 5.7 this
// needs no special privileges for a fresh socket; if it's refused anyway, the
// source address alone still steers the connection on policy-routed systems.
func bindControl(name string, _ int, _ bool) func(string, string, syscall.RawConn) error {
	return func(_, _ string, c syscall.RawConn) error {
		c.Control(func(fd uintptr) { _ = syscall.BindToDevice(int(fd), name) })
		return nil
	}
}
