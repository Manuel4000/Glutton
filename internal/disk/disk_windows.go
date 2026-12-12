//go:build windows

package disk

import (
	"errors"
	"os"
	"syscall"
	"unsafe"
)

const (
	fsctlSetSparse  = 0x000900C4
	errorDiskFull   = syscall.Errno(112)
	errorHandleDisk = syscall.Errno(39)
	attributeSparse = 0x200
)

var getDiskFreeSpaceEx = syscall.NewLazyDLL("kernel32.dll").NewProc("GetDiskFreeSpaceExW")

func setSparse(f *os.File, on bool) error {
	return control(f, func(fd uintptr) error {
		var in byte // FILE_SET_SPARSE_BUFFER
		if on {
			in = 1
		}
		var n uint32
		return syscall.DeviceIoControl(syscall.Handle(fd), fsctlSetSparse, &in, 1, nil, 0, &n, nil)
	})
}

// Not every file system can (FAT32 and exFAT can't): then writes are slower, nothing worse.
func sparse(f *os.File) { setSparse(f, true) }

func isSparse(f *os.File) bool {
	var info syscall.ByHandleFileInformation
	err := control(f, func(fd uintptr) error {
		return syscall.GetFileInformationByHandle(syscall.Handle(fd), &info)
	})
	return err == nil && info.FileAttributes&attributeSparse != 0
}

// reserve: NTFS can't reserve space without writing zeros (or admin rights).
func reserve(f *os.File, size int64) error { return nil }

func free(dir string) (avail, total int64, err error) {
	p, err := syscall.UTF16PtrFromString(dir)
	if err != nil {
		return 0, 0, err
	}
	var a, t, tf uint64
	r, _, e := getDiskFreeSpaceEx.Call(uintptr(unsafe.Pointer(p)),
		uintptr(unsafe.Pointer(&a)), uintptr(unsafe.Pointer(&t)), uintptr(unsafe.Pointer(&tf)))
	if r == 0 {
		return 0, 0, e
	}
	return int64(min(a, 1<<62)), int64(min(t, 1<<62)), nil
}

func openShared(path string) (*os.File, bool) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, false
	}
	const sequentialScan = 0x08000000
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL|sequentialScan, 0)
	if err != nil {
		return nil, false // a long path, say: os.Open knows those
	}
	return os.NewFile(uintptr(h), path), true
}

func openSharedRW(path string) (*os.File, bool) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, false
	}
	h, err := syscall.CreateFile(p, syscall.GENERIC_READ|syscall.GENERIC_WRITE,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_ALWAYS, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, false // a long path, say: os.OpenFile knows those
	}
	return os.NewFile(uintptr(h), path), true
}

func isFull(err error) bool {
	var en syscall.Errno
	return errors.As(err, &en) && (en == errorDiskFull || en == errorHandleDisk)
}
