// Package disk prepares download files for the way Glutton writes them: many
// connections at once, each writing far into the file.
package disk

import (
	"errors"
	"os"
	"syscall"
)

// Allocate gives a download file its full size.
//
// On Windows the file is made sparse first. Otherwise NTFS writes zeros over
// everything before the first byte written far into a file, while the
// connection that wrote it waits: 25 seconds for a byte 4 GB into a new file
// on a GitHub runner, and the whole file written twice
// (see test/bench/wincheck). The file stays sparse when it's done, as
// torrent clients leave theirs: once every byte is written it reads like any
// other, and turning the flag off takes NTFS seconds on a file written by
// many connections. On Linux the space is reserved, so a full disk shows up
// now rather than half way through.
func Allocate(f *os.File, size int64) error {
	sparse(f)
	if err := f.Truncate(size); err != nil {
		return err
	}
	if err := reserve(f, size); IsFull(err) {
		return err
	}
	return nil
}

// Sparse marks a file that is written in scattered pieces without being
// sized first, so a write near its end doesn't fill the start with zeros
// (Windows; elsewhere files are like that anyway).
func Sparse(f *os.File) { sparse(f) }

// OpenRW opens (or creates) a download's file for reading and writing,
// letting the person rename or delete it while Glutton has it open (on
// Windows that has to be asked for): a pause that's still flushing in the
// background mustn't stop "Delete from disk".
func OpenRW(path string) (*os.File, error) {
	if f, ok := openSharedRW(path); ok {
		return f, nil
	}
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
}

// OpenRead opens a file for reading in the background (hashing, mostly)
// without getting in the way: on Windows the person can still rename,
// move or delete it meanwhile.
func OpenRead(path string) (*os.File, error) {
	if f, ok := openShared(path); ok {
		return f, nil
	}
	return os.Open(path)
}

// Free is how many bytes a new file in dir can still take. ok is false when
// the system can't tell (some network and cloud drives report nothing).
func Free(dir string) (n int64, ok bool) {
	avail, total, err := free(dir)
	if err != nil || total <= 0 {
		return 0, false
	}
	return avail, true
}

// IsFull says whether err means the disk ran out of space.
func IsFull(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, syscall.ENOSPC) || isFull(err)
}

// control runs fn with the file's handle.
func control(f *os.File, fn func(fd uintptr) error) error {
	rc, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var ferr error
	if err := rc.Control(func(fd uintptr) { ferr = fn(fd) }); err != nil {
		return err
	}
	return ferr
}
