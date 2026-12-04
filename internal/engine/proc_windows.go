//go:build windows

package engine

import (
	"os/exec"
	"syscall"
)

// noWindow keeps helper programs (yt-dlp, ffmpeg) from flashing a console window.
func noWindow(cmd *exec.Cmd) *exec.Cmd {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	return cmd
}
