package computer

import (
	"runtime"
	"strings"
	"testing"
)

// TestBackendSelectionCrossPlatform exercises the factory routing and the
// per-platform stubs so the cross-platform contract (#621) stays buildable and
// predictable on whatever host runs the suite.
func TestBackendSelectionCrossPlatform(t *testing.T) {
	// A platform backend requested by name on the wrong OS fails with a clear
	// message rather than a nil backend.
	if runtime.GOOS != "windows" {
		if _, err := NewWindowsBackend(); err == nil {
			t.Error("NewWindowsBackend should error off Windows")
		}
		if _, err := NewBackend("windows"); err == nil {
			t.Error("NewBackend(windows) should error off Windows")
		}
	}
	if runtime.GOOS != "darwin" {
		if _, err := NewDarwinBackend(); err == nil {
			t.Error("NewDarwinBackend should error off macOS")
		}
		if _, err := NewBackend("macos"); err == nil {
			t.Error("NewBackend(macos) should error off macOS")
		}
	}
	if _, err := NewBackend("bogus"); err == nil || !strings.Contains(err.Error(), "unsupported") {
		t.Errorf("unknown backend should be rejected, got %v", err)
	}
}
