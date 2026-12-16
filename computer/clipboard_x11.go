package computer

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"sort"
	"strings"
)

// errNoClipboardTool signals that no clipboard helper (wl-copy/xclip/xsel) is
// installed, so the caller must fall back to direct key synthesis. #615 requires
// that this degrade loudly rather than silently paste into nothing.
var errNoClipboardTool = errors.New("computer: no clipboard tool (wl-copy/xclip/xsel) available")

// clipboardTool captures the resolved copy/read commands for one session type.
// Text is written to the copy command's stdin; the read command prints the
// current clipboard contents to stdout. Model text is never interpolated into a
// shell string: it travels through argv and stdin only.
type clipboardTool struct {
	name string
	copy []string // argv prefix; target text is piped to stdin
	read []string // argv prefix; emits the current clipboard bytes to stdout
}

// resolveClipboardTool picks a clipboard helper, preferring the one that matches
// the active session (Wayland vs X11) but accepting any installed tool so an X11
// app under XWayland or a Wayland app under a stray DISPLAY still works.
func resolveClipboardTool() (clipboardTool, error) {
	wayland := strings.TrimSpace(os.Getenv("WAYLAND_DISPLAY")) != ""
	type candidate struct {
		tool    clipboardTool
		wayland bool
	}
	candidates := []candidate{
		{clipboardTool{"wl-copy", []string{"wl-copy"}, []string{"wl-paste", "--no-newline"}}, true},
		{clipboardTool{"xclip", []string{"xclip", "-selection", "clipboard"}, []string{"xclip", "-selection", "clipboard", "-o"}}, false},
		{clipboardTool{"xsel", []string{"xsel", "--clipboard", "--input"}, []string{"xsel", "--clipboard", "--output"}}, false},
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		li, lj := 1, 1
		if candidates[i].wayland == wayland {
			li = 0
		}
		if candidates[j].wayland == wayland {
			lj = 0
		}
		return li < lj
	})
	for _, c := range candidates {
		if _, err := exec.LookPath(c.tool.copy[0]); err == nil {
			return c.tool, nil
		}
	}
	return clipboardTool{}, errNoClipboardTool
}

// readClipboard returns the current clipboard bytes. An empty, missing, or
// non-text clipboard is not treated as an error: the goal is only to capture
// whatever is there so it can be restored, and callers tolerate a nil result.
func (t clipboardTool) readClipboard(ctx context.Context, display string) []byte {
	cmd := exec.CommandContext(ctx, t.read[0], t.read[1:]...)
	cmd.Env = clipboardEnv(display)
	var out bytes.Buffer
	cmd.Stdout = &out
	_ = cmd.Run()
	return out.Bytes()
}

// writeClipboard replaces the clipboard with data. Writing nil clears it, which
// is the correct restore when the clipboard was empty before the paste.
func (t clipboardTool) writeClipboard(ctx context.Context, display string, data []byte) error {
	cmd := exec.CommandContext(ctx, t.copy[0], t.copy[1:]...)
	cmd.Env = clipboardEnv(display)
	cmd.Stdin = bytes.NewReader(data)
	return cmd.Run()
}

func clipboardEnv(display string) []string {
	if display == "" {
		return os.Environ()
	}
	return append(os.Environ(), "DISPLAY="+display)
}
