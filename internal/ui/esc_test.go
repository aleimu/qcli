// ESC handling tests. Per PR2 of doc/PLAN.md, this file documents the
// cross-platform difference in how MonitorESC behaves:
//
//   - Windows: polls GetAsyncKeyState every 50ms; sends a signal to the
//     channel when VK_ESCAPE is pressed, then returns.
//   - Unix: no-op. Polling /dev/input would require root and is fragile
//     in CI; users fall back to Ctrl+C.
//
// The tests here run on both platforms and exercise the code that IS
// present on each one. We don't synthesize a real keystroke (that would
// require a TTY, which `go test` doesn't provide), but we do verify
// the contracts that the TUI relies on:
//
//   - On Unix, MonitorESC returns immediately so the TUI's "is ESC
//     available" check is a non-blocking poll.
//   - The monitor stops cleanly when the channel is closed.
package ui

import (
	"runtime"
	"testing"
	"time"
)

// TestMonitorESC_StopsWhenChannelClosed verifies that MonitorESC exits
// when its input channel is closed. This is the contract TUI relies on
// for cleanup: closing the channel is the "stop the goroutine" signal.
//
// Runs on every platform.
func TestMonitorESC_StopsWhenChannelClosed(t *testing.T) {
	ch := make(chan struct{})

	done := make(chan struct{}, 1)
	go func() {
		MonitorESC(ch)
		done <- struct{}{}
	}()

	// Give the goroutine a moment to enter its select.
	time.Sleep(20 * time.Millisecond)
	close(ch)

	select {
	case <-done:
		// good
	case <-time.After(2 * time.Second):
		t.Fatal("MonitorESC did not return within 2s after channel close")
	}
}

// TestMonitorESC_PlatformBehavior is a behaviour smoke test for the
// platform-specific implementation. On Windows, the monitor is a real
// polling loop; on Unix, it must return immediately.
//
// We assert: MonitorESC returns within 200ms when no keystroke arrives.
//   - On Unix: trivially true (no-op).
//   - On Windows: the polling loop runs at 50ms ticks, so it will
//     return at the first tick ONLY if a key is pressed. With no
//     keystroke, it keeps ticking. So on Windows we cancel by closing
//     the channel and assert return within 200ms — this is the same
//     cleanup path the TUI uses.
func TestMonitorESC_PlatformBehavior(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Log("Windows: MonitorESC polls GetAsyncKeyState. Closing the channel is the only way to stop it without a real keypress.")
	} else {
		t.Log("Unix: MonitorESC is a no-op, so this test only verifies it doesn't accidentally block.")
	}

	ch := make(chan struct{})
	done := make(chan struct{}, 1)
	go func() {
		MonitorESC(ch)
		done <- struct{}{}
	}()

	// On Unix the goroutine has already returned (no-op). On Windows
	// we explicitly close the channel to signal stop.
	if runtime.GOOS != "windows" {
		select {
		case <-done:
			// good — Unix no-op returns immediately
		case <-time.After(200 * time.Millisecond):
			t.Fatal("Unix MonitorESC should return immediately (no-op)")
		}
	} else {
		// Windows path: close after a short wait.
		time.Sleep(100 * time.Millisecond)
		close(ch)
		select {
		case <-done:
			// good
		case <-time.After(2 * time.Second):
			t.Fatal("Windows MonitorESC did not return within 2s after channel close")
		}
	}
}

// TestIsWindows_TrueOnWindowsOS documents the cross-platform check
// used by other code paths (e.g. cmd path detection).
func TestIsWindows_TrueOnWindowsOS(t *testing.T) {
	got := isWindows()
	want := runtime.GOOS == "windows"
	if got != want {
		t.Errorf("isWindows()=%v on %q, want %v", got, runtime.GOOS, want)
	}
}
