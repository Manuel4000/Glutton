package disk

import (
	"os"
	"syscall"
	"testing"
)

const expectSparse = true

func isSparseFile(t *testing.T, f *os.File) bool { return isSparse(f) }

func TestDiskFullErrors(t *testing.T) {
	for _, e := range []syscall.Errno{112, 39} {
		if !IsFull(&os.PathError{Op: "write", Path: "x", Err: e}) {
			t.Errorf("Windows error %d not seen as a full disk", e)
		}
	}
}
