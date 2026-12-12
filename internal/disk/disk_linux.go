//go:build linux

package disk

import (
	"os"
	"syscall"
)

func sparse(f *os.File) {}

// reserve claims the space without writing it (ext4, XFS, btrfs). File
// systems that can't (ZFS, network shares) just skip it.
func reserve(f *os.File, size int64) error {
	if size <= 0 {
		return nil
	}
	return control(f, func(fd uintptr) error {
		for {
			err := syscall.Fallocate(int(fd), 0, 0, size)
			if err != syscall.EINTR {
				return err
			}
		}
	})
}

func isFull(err error) bool { return false }

func openShared(path string) (*os.File, bool)   { return nil, false }
func openSharedRW(path string) (*os.File, bool) { return nil, false }
