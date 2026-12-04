//go:build windows

package main

import (
	"os"
	"syscall"
)

// attachConsole: the Windows app is built without a console window, so double-clicking it
// shows only Glutton. When it's run from a command prompt instead, borrow that prompt's
// console so terminal downloads and messages still appear there.
func attachConsole() {
	if _, err := os.Stdout.Stat(); err == nil {
		return // already has a console (the command-line build)
	}
	attach := syscall.NewLazyDLL("kernel32.dll").NewProc("AttachConsole")
	if r, _, _ := attach.Call(uintptr(0xFFFFFFFF)); r == 0 { // ATTACH_PARENT_PROCESS
		return
	}
	if f, err := os.OpenFile("CONOUT$", os.O_RDWR, 0); err == nil {
		os.Stdout, os.Stderr = f, f
	}
	if f, err := os.OpenFile("CONIN$", os.O_RDWR, 0); err == nil {
		os.Stdin = f
	}
}
