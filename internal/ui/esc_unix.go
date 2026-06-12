//go:build !windows
// +build !windows

package ui

import "runtime"

// MonitorESC is a no-op on non-Windows systems.
func MonitorESC(_ chan<- struct{}) {
	// No-op on Unix — ESC detection via stdin is complex and
	// would require raw TTY mode which interferes with line editing.
	// For now, Unix users can use Ctrl+C to interrupt.
}

// isWindows returns false on non-Windows systems.
func isWindows() bool {
	return runtime.GOOS == "windows"
}
