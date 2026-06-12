//go:build windows
// +build windows

package ui

import (
	"os"
	"syscall"
	"time"
)

// MonitorESC polls for the ESC key using GetAsyncKeyState.
// Sends to escCh when VK_ESCAPE (0x1B) is detected.
func MonitorESC(escCh chan struct{}) {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-escCh:
			return
		case <-ticker.C:
			if isVkPressed(0x1B) { // VK_ESCAPE
				select {
				case escCh <- struct{}{}:
				default:
				}
				return
			}
		}
	}
}

// isVkPressed returns true if the virtual key code is currently pressed.
// Uses GetAsyncKeyState from user32.dll.
func isVkPressed(vk uint16) bool {
	mod := syscall.NewLazyDLL("user32.dll")
	proc := mod.NewProc("GetAsyncKeyState")
	// GetAsyncKeyState(vk int16) -> int16
	// High bit set = key currently pressed
	r0, _, _ := proc.Call(uintptr(vk))
	return int32(r0)&0x8000 != 0
}

// isWindows returns true if running on Windows.
func isWindows() bool {
	return len(os.Args) > 0 &&
		os.Args[0][len(os.Args[0])-4:] == ".exe"
}
