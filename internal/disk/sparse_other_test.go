//go:build !windows

package disk

import (
	"os"
	"testing"
)

const expectSparse = false

func isSparseFile(t *testing.T, f *os.File) bool { return false }
