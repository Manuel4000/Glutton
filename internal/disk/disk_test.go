package disk

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestAllocateThenWriteFarIn(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.part")
	f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	const size = 1 << 30
	if err := Allocate(f, size); err != nil {
		t.Skipf("can't allocate 1 GB here: %v", err)
	}
	if fi, _ := f.Stat(); fi.Size() != size {
		t.Fatalf("size %d, want %d", fi.Size(), size)
	}
	if isSparseFile(t, f) != expectSparse {
		t.Fatalf("sparse = %v, want %v", !expectSparse, expectSparse)
	}
	t0 := time.Now()
	if _, err := f.WriteAt(make([]byte, 1<<20), size-1<<20); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(t0); took > 2*time.Second {
		t.Fatalf("a write 1 GB in took %v: the system filled the gap with zeros first", took)
	}
	f.Close()
	if err := os.Remove(p); err != nil {
		t.Fatalf("a finished file can't be deleted right away: %v", err)
	}
}

// A download's file can be deleted while Glutton still has it open.
func TestOpenRWLetsGo(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.part")
	f, err := OpenRW(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt([]byte("hello"), 100); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(p); err != nil {
		t.Fatalf("can't delete a file that's being flushed: %v", err)
	}
	if err := f.Sync(); err != nil {
		t.Fatalf("flushing after the delete: %v", err)
	}
}

// A file being read in the background can still be renamed and deleted.
func TestOpenReadLetsGo(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "done.bin")
	os.WriteFile(p, make([]byte, 1<<20), 0o644)
	f, err := OpenRead(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.ReadAt(make([]byte, 4096), 4096); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(dir, "moved.bin")
	if err := os.Rename(p, moved); err != nil {
		t.Fatalf("can't move a file being hashed: %v", err)
	}
	if err := os.Remove(moved); err != nil {
		t.Fatalf("can't delete a file being hashed: %v", err)
	}
	if _, err := f.ReadAt(make([]byte, 4096), 0); err != nil {
		t.Fatalf("reading on after it was deleted: %v", err)
	}
}

func TestFree(t *testing.T) {
	n, ok := Free(t.TempDir())
	if !ok || n <= 0 {
		t.Fatalf("Free = %d, %v", n, ok)
	}
	if _, ok := Free(filepath.Join(t.TempDir(), "no", "such", "folder")); ok {
		t.Fatal("a missing folder has free space?")
	}
}

func TestIsFull(t *testing.T) {
	err := &fs.PathError{Op: "write", Path: "x", Err: syscall.ENOSPC}
	if !IsFull(err) {
		t.Fatal("ENOSPC not seen as a full disk")
	}
	if IsFull(&fs.PathError{Op: "write", Path: "x", Err: syscall.EACCES}) || IsFull(nil) {
		t.Fatal("other errors seen as a full disk")
	}
}
