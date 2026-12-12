// wincheck measures how NTFS handles the way Glutton writes a download:
// many connections writing interleaved chunks far apart in one new file.
// It compares a plain file (sized with SetEndOfFile, as Glutton does now)
// with a sparse one: how long the first write near the end takes (NTFS
// zero-fills a plain file up to it), the whole pattern, the flush, and how
// many fragments the file ends up in.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	fsctlSetSparse            = 0x000900C4
	fsctlGetRetrievalPointers = 0x00090073
	errMoreData               = syscall.Errno(234)
)

func setSparse(f *os.File) error {
	var n uint32
	return syscall.DeviceIoControl(syscall.Handle(f.Fd()), fsctlSetSparse, nil, 0, nil, 0, &n, nil)
}

// extents counts allocated runs of clusters (holes in a sparse file don't count).
func extents(f *os.File) (int, error) {
	var start int64
	buf := make([]byte, 1<<20)
	count := 0
	for {
		var n uint32
		err := syscall.DeviceIoControl(syscall.Handle(f.Fd()), fsctlGetRetrievalPointers,
			(*byte)(unsafe.Pointer(&start)), 8, &buf[0], uint32(len(buf)), &n, nil)
		if err != nil && err != errMoreData {
			return count, err
		}
		ext := *(*uint32)(unsafe.Pointer(&buf[0]))
		for i := 0; i < int(ext); i++ {
			base := 16 + i*16
			next := *(*int64)(unsafe.Pointer(&buf[base]))
			lcn := *(*int64)(unsafe.Pointer(&buf[base+8]))
			if lcn != -1 {
				count++
			}
			start = next
		}
		if err == nil || ext == 0 {
			return count, nil
		}
	}
}

func farWrite(dir string, sparse bool, size int64) {
	p := filepath.Join(dir, fmt.Sprintf("far-%v.bin", sparse))
	defer os.Remove(p)
	f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		fmt.Println(err)
		return
	}
	defer f.Close()
	if sparse {
		if err := setSparse(f); err != nil {
			fmt.Println("set sparse:", err)
		}
	}
	f.Truncate(size)
	chunk := make([]byte, 1<<20)
	t := time.Now()
	f.WriteAt(chunk, size-int64(len(chunk)))
	first := time.Since(t)
	t = time.Now()
	f.WriteAt(chunk, size/2)
	second := time.Since(t)
	fmt.Printf("  first 1 MB write at %d GB, sparse=%-5v: %8.1f ms (then one in the middle: %.1f ms)\n", size>>30, sparse, first.Seconds()*1000, second.Seconds()*1000)
}

func pattern(dir string, sparse bool, size int64, writers int) {
	p := filepath.Join(dir, fmt.Sprintf("pattern-%v.bin", sparse))
	defer os.Remove(p)
	f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		fmt.Println(err)
		return
	}
	defer f.Close()
	if sparse {
		setSparse(f)
	}
	f.Truncate(size)
	chunk := make([]byte, 256<<10)
	for i := range chunk {
		chunk[i] = byte(i)
	}
	slice := size / int64(writers)
	var firstWrite [64]time.Duration
	t := time.Now()
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			off, end := int64(w)*slice, int64(w+1)*slice
			for at := off; at < end; at += int64(len(chunk)) {
				t0 := time.Now()
				f.WriteAt(chunk, at)
				if at == off {
					firstWrite[w] = time.Since(t0)
				}
			}
		}(w)
	}
	wg.Wait()
	write := time.Since(t)
	t = time.Now()
	f.Sync()
	flush := time.Since(t)
	worst := time.Duration(0)
	for _, d := range firstWrite[:writers] {
		worst = max(worst, d)
	}
	n, err := extents(f)
	fmt.Printf("  %d writers over %d GB, sparse=%-5v: writing %6.2f s (slowest first write %7.1f ms), flush %6.2f s, %d fragments %v\n",
		writers, size>>30, sparse, write.Seconds(), worst.Seconds()*1000, flush.Seconds(), n, errText(err))
}

func errText(err error) string {
	if err != nil {
		return "(" + err.Error() + ")"
	}
	return ""
}

func main() {
	dirs := []string{os.TempDir()}
	if _, err := os.Stat(`D:\`); err == nil {
		dirs = append(dirs, `D:\wincheck`)
	}
	for _, dir := range dirs {
		os.MkdirAll(dir, 0o755)
		fmt.Println("In", dir)
		for _, sparse := range []bool{false, true} {
			farWrite(dir, sparse, 4<<30)
		}
		for _, sparse := range []bool{false, true} {
			pattern(dir, sparse, 2<<30, 16)
		}
		for _, sparse := range []bool{false, true} {
			pattern(dir, sparse, 2<<30, 64)
		}
	}
}
