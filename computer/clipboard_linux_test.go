package computer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// writeFakeTool drops an executable shell script named tool into dir.
func writeFakeTool(t *testing.T, dir, name, body string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatalf("write fake %s: %v", name, err)
	}
}

func TestResolveClipboardToolNoneAvailable(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("WAYLAND_DISPLAY", "")
	if _, err := resolveClipboardTool(); !errors.Is(err, errNoClipboardTool) {
		t.Fatalf("want errNoClipboardTool, got %v", err)
	}
}

func TestResolveClipboardToolPrefersSession(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"wl-copy", "wl-paste", "xclip"} {
		writeFakeTool(t, dir, name, "exit 0")
	}
	t.Setenv("PATH", dir)

	t.Setenv("WAYLAND_DISPLAY", "wayland-0")
	if tool, err := resolveClipboardTool(); err != nil || tool.name != "wl-copy" {
		t.Fatalf("wayland session should pick wl-copy, got %q err=%v", tool.name, err)
	}

	t.Setenv("WAYLAND_DISPLAY", "")
	if tool, err := resolveClipboardTool(); err != nil || tool.name != "xclip" {
		t.Fatalf("x11 session should pick xclip, got %q err=%v", tool.name, err)
	}
}

// TestClipboardRoundTrip verifies the copy/read argv plumbing using a fake tool
// backed by a file that stands in for the system clipboard.
func TestClipboardRoundTrip(t *testing.T) {
	dir := t.TempDir()
	store := filepath.Join(dir, "clip.dat")
	// fakeclip write: cat stdin > store ; fakeclip read: cat store.
	writeFakeTool(t, dir, "fakeclip-copy", "cat > "+store)
	writeFakeTool(t, dir, "fakeclip-read", "cat "+store+" 2>/dev/null || true")
	tool := clipboardTool{name: "fakeclip", copy: []string{filepath.Join(dir, "fakeclip-copy")}, read: []string{filepath.Join(dir, "fakeclip-read")}}

	ctx := context.Background()
	want := "你好，world 🎉"
	if err := tool.writeClipboard(ctx, "", []byte(want)); err != nil {
		t.Fatalf("writeClipboard: %v", err)
	}
	if got := string(tool.readClipboard(ctx, "")); got != want {
		t.Fatalf("round trip = %q, want %q", got, want)
	}
	// Restoring nil clears the store without error.
	if err := tool.writeClipboard(ctx, "", nil); err != nil {
		t.Fatalf("writeClipboard(nil): %v", err)
	}
	if got := string(tool.readClipboard(ctx, "")); got != "" {
		t.Fatalf("after clear = %q, want empty", got)
	}
}
