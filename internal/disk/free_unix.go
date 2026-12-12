//go:build unix

package disk

import "syscall"

func free(dir string) (avail, total int64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, 0, err
	}
	bs := uint64(st.Bsize)
	return int64(min(uint64(st.Bavail)*bs, 1<<62)), int64(min(uint64(st.Blocks)*bs, 1<<62)), nil
}
