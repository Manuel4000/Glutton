package engine

import (
	"context"
	"os/exec"
	"strings"
	"time"
)

// interfaceLabels asks macOS what each interface is ("Wi-Fi", "iPhone USB").
func interfaceLabels() map[string]string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/sbin/networksetup", "-listallhardwareports").Output()
	m := map[string]string{}
	if err != nil {
		return m
	}
	port := ""
	for _, l := range strings.Split(string(out), "\n") {
		if v, ok := strings.CutPrefix(l, "Hardware Port: "); ok {
			port = strings.TrimSpace(v)
		} else if v, ok := strings.CutPrefix(l, "Device: "); ok && port != "" {
			m[strings.TrimSpace(v)] = port
		}
	}
	return m
}
