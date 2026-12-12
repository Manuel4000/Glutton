package torrent

import (
	"bytes"
	"crypto/sha1"
	"fmt"
	"math/rand/v2"
	"os"
	"strings"
	"sync"
	"testing"
)

// layout builds a multi-file torrent of n files of size each, cut into pieces.
func layout(n int, size, piece int64) (*Info, []byte) {
	in := &Info{Name: "many", PieceLength: piece, MultiFile: true}
	for i := 0; i < n; i++ {
		in.Files = append(in.Files, File{Path: []string{fmt.Sprintf("d%d", i%7), fmt.Sprintf("f%04d.bin", i)}, Length: size, Offset: in.Total})
		in.Total += size
	}
	data := make([]byte, in.Total)
	for i := range data {
		data[i] = byte(rand.IntN(256))
	}
	for off := int64(0); off < in.Total; off += piece {
		h := sha1.Sum(data[off:min(off+piece, in.Total)])
		in.Pieces = append(in.Pieces, h[:]...)
	}
	return in, data
}

// A torrent with more files than may be open at once, written from many
// peers at once: every write lands (no file is closed under a write) and
// the files stay within the cap.
func TestStorageManyFilesAtOnce(t *testing.T) {
	in, data := layout(700, 3000, 4096) // pieces straddle files
	st, _, err := openStorage(t.TempDir(), in, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	order := rand.Perm(in.NumPieces())
	var wg sync.WaitGroup
	errs := make(chan error, 32)
	for w := 0; w < 32; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for k := w; k < len(order); k += 32 {
				i := order[k]
				off := int64(i) * in.PieceLength
				if err := st.WriteAt(data[off:off+in.PieceLen(i)], off); err != nil {
					errs <- err
					return
				}
				if !st.Verify(i) {
					errs <- fmt.Errorf("piece %d didn't verify right after writing it", i)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	st.mu.Lock()
	open := len(st.files)
	st.mu.Unlock()
	if open > maxOpen+32 {
		t.Fatalf("%d files open, cap %d", open, maxOpen)
	}
	got := make([]byte, in.Total)
	if err := st.ReadAt(got, 0); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read back differs (err %v)", err)
	}
}

func TestStorageFlush(t *testing.T) {
	in, data := layout(3, 5000, 4096)
	st, _, err := openStorage(t.TempDir(), in, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.WriteAt(data[:4096], 0); err != nil {
		t.Fatal(err)
	}
	st.mu.Lock()
	n := len(st.dirty)
	st.mu.Unlock()
	if n != 1 {
		t.Fatalf("%d files waiting for a flush, want 1", n)
	}
	if err := st.Flush(); err != nil {
		t.Fatal(err)
	}
	st.mu.Lock()
	n = len(st.dirty)
	st.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d files still waiting after a flush", n)
	}
	// Reading a file that isn't there doesn't make an empty one.
	os.Remove(st.path(2))
	if st.ReadAt(make([]byte, 10), in.Files[2].Offset) == nil {
		t.Fatal("read a missing file")
	}
	if _, err := os.Stat(st.path(2)); err == nil {
		t.Fatal("a read created the missing file")
	}
}

func TestTorrentNeedsRoom(t *testing.T) {
	in, _ := layout(4, 1<<20, 1<<18)
	free := func(string) (int64, bool) { return 3 << 20, true }
	testFree.Store(&free)
	defer testFree.Store(nil)
	_, _, err := openStorage(t.TempDir(), in, nil)
	if err == nil || !strings.Contains(err.Error(), "not enough space") {
		t.Fatalf("4 MB of files on a drive with 3 MB free: %v", err)
	}
	// Picking only some files: they fit.
	if _, _, err := openStorage(t.TempDir(), in, []int{0, 1}); err != nil {
		t.Fatalf("2 MB of picked files on a drive with 3 MB free: %v", err)
	}
}
