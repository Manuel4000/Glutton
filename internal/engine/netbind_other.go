//go:build !linux && !darwin && !windows

package engine

import "syscall"

// bindControl: elsewhere the source address alone picks the network.
func bindControl(string, int, bool) func(string, string, syscall.RawConn) error { return nil }
