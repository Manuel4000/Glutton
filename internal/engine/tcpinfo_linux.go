//go:build linux && !386

package engine

import (
	"encoding/binary"
	"syscall"
	"unsafe"
)

// Offsets into Linux's struct tcp_info (include/uapi/linux/tcp.h). The
// kernel fills as much as it has and reports the length, so older kernels
// just leave the newer fields out.
const (
	tiRTT       = 68  // tcpi_rtt, µs: smoothed RTT of what we sent (the request)
	tiRcvRTT    = 92  // tcpi_rcv_rtt, µs: the receiver's estimate, kept fresh while data flows
	tiBytesRecv = 128 // tcpi_bytes_received (u64)
	tiDataSegIn = 152 // tcpi_data_segs_in
	tiRcvOOO    = 224 // tcpi_rcv_ooopack: packets that arrived out of order (Linux 5.4+)
)

func readTCPInfo(fd uintptr) (tcpStats, bool) {
	var buf [256]byte
	l := uint32(len(buf))
	_, _, e := syscall.Syscall6(syscall.SYS_GETSOCKOPT, fd, syscall.IPPROTO_TCP, syscall.TCP_INFO,
		uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&l)), 0)
	if e != 0 || l < tiRcvRTT+4 {
		return tcpStats{}, false
	}
	u32 := func(off int) uint32 {
		if int(l) < off+4 {
			return 0
		}
		return binary.NativeEndian.Uint32(buf[off:])
	}
	st := tcpStats{RTTus: u32(tiRcvRTT), DataSegsIn: u32(tiDataSegIn), OutOfOrder: u32(tiRcvOOO), HasOOO: int(l) >= tiRcvOOO+4}
	if st.RTTus == 0 {
		st.RTTus = u32(tiRTT)
	}
	if int(l) >= tiBytesRecv+8 {
		st.BytesIn = binary.NativeEndian.Uint64(buf[tiBytesRecv:])
	}
	return st, true
}
