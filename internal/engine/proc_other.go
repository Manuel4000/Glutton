//go:build !windows

package engine

import "os/exec"

func noWindow(cmd *exec.Cmd) *exec.Cmd { return cmd }
