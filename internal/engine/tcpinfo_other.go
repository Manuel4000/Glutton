//go:build !linux || 386

package engine

// readTCPInfo: only Linux shares this per-socket view without extra privileges.
func readTCPInfo(uintptr) (tcpStats, bool) { return tcpStats{}, false }
