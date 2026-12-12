//go:build !windows && !linux

package disk

import "os"

func sparse(f *os.File)                         {}
func reserve(f *os.File, size int64) error      { return nil }
func isFull(err error) bool                     { return false }
func openShared(path string) (*os.File, bool)   { return nil, false }
func openSharedRW(path string) (*os.File, bool) { return nil, false }
