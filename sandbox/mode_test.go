package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkspaceWriteKeepsOriginalRoot(t *testing.T) {
	root := t.TempDir()
	snapshot, err := Prepare(ModeWorkspaceWrite, root)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Mode != ModeWorkspaceWrite || snapshot.Root != root || snapshot.OriginalRoot != root {
		t.Fatalf("workspace-write copied or changed root: %+v", snapshot)
	}
	snapshot.Close()
}

func TestWorkspaceWriteStillEnforcesBoundary(t *testing.T) {
	root := t.TempDir()
	snapshot, err := Prepare(ModeWorkspaceWrite, root)
	if err != nil {
		t.Fatal(err)
	}
	if err := snapshot.ValidateToolArgs("file_write", map[string]any{"path": filepath.Join(root, "ok.txt")}); err != nil {
		t.Fatalf("workspace path rejected: %v", err)
	}
	if err := snapshot.ValidateToolArgs("file_write", map[string]any{"path": filepath.Join(t.TempDir(), "outside.txt")}); err == nil {
		t.Fatal("outside write was accepted")
	}
	if err := snapshot.ValidateToolArgs("web_fetch", map[string]any{}); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("network tool was not blocked: %v", err)
	}
}

func TestPrepareIsoRejectsCopyLimitsBeforeCopying(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "large.txt"), []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareWithLimits(ModeIso, root, CopyLimits{MaxBytes: 4, MaxFiles: 10, MaxSymlinks: 0}); err == nil || !strings.Contains(err.Error(), "cap 4") {
		t.Fatalf("expected byte cap error, got %v", err)
	}
}

func TestPrepareIsoRejectsSymlinksBeforeCopying(t *testing.T) {
	root := t.TempDir()
	if err := os.Symlink("missing", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareWithLimits(ModeIso, root, CopyLimits{MaxBytes: 100, MaxFiles: 10, MaxSymlinks: 0}); err == nil || !strings.Contains(err.Error(), "symlink count") {
		t.Fatalf("expected symlink cap error, got %v", err)
	}
}

// The tests below are fault injection: every one of them used to resolve to
// ModeDev, which meant a broken state file silently granted host execution.

func newTestManager(t *testing.T) *Manager {
	t.Helper()
	m, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	return m
}

func requireNotAuthorized(t *testing.T, mode Mode, err error) {
	t.Helper()
	if !errors.Is(err, ErrModeNotAuthorized) {
		t.Fatalf("expected ErrModeNotAuthorized, got mode=%q err=%v", mode, err)
	}
	if mode == ModeDev {
		t.Fatal("a failed read must not report dev: that is host execution")
	}
	if mode != ModeUnknown {
		t.Fatalf("expected ModeUnknown, got %q", mode)
	}
}

func TestCurrentModeMissingFileIsNotDev(t *testing.T) {
	m := newTestManager(t)
	mode, err := m.CurrentMode()
	requireNotAuthorized(t, mode, err)
	if got := m.Current(); got == ModeDev || got != ModeUnknown {
		t.Fatalf("Current() = %q, want %q", got, ModeUnknown)
	}
}

func TestCurrentModeUnreadablePathIsNotDev(t *testing.T) {
	m := newTestManager(t)
	if err := os.MkdirAll(m.Path(), 0o700); err != nil {
		t.Fatal(err)
	}
	mode, err := m.CurrentMode()
	requireNotAuthorized(t, mode, err)
	if got := m.Current(); got == ModeDev {
		t.Fatal("Current() fell back to dev on an unreadable state file")
	}
}

func TestCurrentModeInvalidJSONIsNotDev(t *testing.T) {
	m := newTestManager(t)
	if err := os.WriteFile(m.Path(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	mode, err := m.CurrentMode()
	requireNotAuthorized(t, mode, err)
	if got := m.Current(); got == ModeDev {
		t.Fatal("Current() fell back to dev on malformed JSON")
	}
}

func TestCurrentModeInvalidModeIsNotDev(t *testing.T) {
	m := newTestManager(t)
	if err := os.WriteFile(m.Path(), []byte(`{"mode":"host"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	mode, err := m.CurrentMode()
	requireNotAuthorized(t, mode, err)
	if got := m.Current(); got == ModeDev {
		t.Fatal("Current() fell back to dev on an unknown persisted mode")
	}
}

func TestNilManagerIsNotDev(t *testing.T) {
	var m *Manager
	mode, err := m.CurrentMode()
	requireNotAuthorized(t, mode, err)
	if got := m.Current(); got == ModeDev {
		t.Fatal("a nil manager must not mean dev")
	}
}

func TestExplicitDevAuthorizationStillWorks(t *testing.T) {
	m := newTestManager(t)
	if err := m.Set(ModeDev); err != nil {
		t.Fatalf("set dev: %v", err)
	}
	mode, err := m.CurrentMode()
	if err != nil || mode != ModeDev {
		t.Fatalf("explicit dev must be authorised: mode=%q err=%v", mode, err)
	}
	snapshot, err := Prepare(mode, t.TempDir())
	if err != nil {
		t.Fatalf("prepare dev: %v", err)
	}
	if !snapshot.HostExecution() {
		t.Fatalf("explicit dev must allow host execution: %+v", snapshot)
	}
}

func TestPrepareRejectsUnknownMode(t *testing.T) {
	for _, mode := range []Mode{ModeUnknown, "", "host", Mode("Dev")} {
		snapshot, err := Prepare(mode, t.TempDir())
		if err == nil || !errors.Is(err, ErrModeNotAuthorized) {
			t.Fatalf("Prepare(%q) = %+v, %v; want ErrModeNotAuthorized", mode, snapshot, err)
		}
		if snapshot != nil {
			t.Fatalf("Prepare(%q) returned a snapshot on failure", mode)
		}
	}
}

func TestNilSnapshotDoesNotAllowHostExecution(t *testing.T) {
	var snapshot *Snapshot
	if snapshot.HostExecution() || snapshot.Restricted() {
		t.Fatal("a nil snapshot is neither host nor restricted; callers must fail closed")
	}
}
