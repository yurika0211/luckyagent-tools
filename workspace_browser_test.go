package tool

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setupWorkspaceTestEnv(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	locksPath := filepath.Join(home, ".luckyagent", "workspace_locks.json")
	SetWorkspaceLocksPathForTest(locksPath)
	t.Cleanup(func() { SetWorkspaceLocksPathForTest("") })

	workspace := filepath.Join(home, ".luckyagent", "workspace")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}
	return workspace
}

func TestWorkspaceLocksCRUDAndEnforcement(t *testing.T) {
	workspace := setupWorkspaceTestEnv(t)

	lockedDir := filepath.Join(workspace, "locked_dir")
	if err := os.MkdirAll(lockedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lockedFile := filepath.Join(lockedDir, "config.yaml")
	if err := os.WriteFile(lockedFile, []byte("key: value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	otherFile := filepath.Join(workspace, "editable.txt")
	if err := os.WriteFile(otherFile, []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := AddWorkspaceLock("../outside.txt", "bad", "user"); err == nil {
		t.Fatal("expected outside workspace lock to fail")
	}

	lock, err := AddWorkspaceLock("locked_dir", "release freeze", "alice")
	if err != nil {
		t.Fatalf("AddWorkspaceLock: %v", err)
	}
	if lock.Path != "locked_dir" || lock.Reason != "release freeze" || lock.LockedBy != "alice" {
		t.Fatalf("unexpected lock: %+v", lock)
	}

	locks, err := ListWorkspaceLocks()
	if err != nil || len(locks) != 1 {
		t.Fatalf("ListWorkspaceLocks = %v, %v", locks, err)
	}

	// Ancestor directory lock must match nested file using both relative and absolute paths.
	if reason, locked := IsWorkspacePathLocked("locked_dir/config.yaml"); !locked || reason != "release freeze" {
		t.Fatalf("IsWorkspacePathLocked rel = (%q, %t)", reason, locked)
	}
	if reason, locked := IsWorkspacePathLocked(lockedFile); !locked || reason != "release freeze" {
		t.Fatalf("IsWorkspacePathLocked abs = (%q, %t)", reason, locked)
	}
	if _, locked := IsWorkspacePathLocked("editable.txt"); locked {
		t.Fatal("editable.txt should not be locked")
	}

	// Enforce lock across all mutating builtin filesystem tools.
	r := NewRegistry()
	RegisterBuiltinTools(r)

	if _, err := r.Call("file_write", map[string]any{"path": lockedFile, "content": "new"}); err == nil || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("expected file_write to be blocked by lock, got %v", err)
	}
	if _, err := r.Call("file_patch", map[string]any{"path": lockedFile, "match": "value", "replace": "other"}); err == nil || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("expected file_patch to be blocked by lock, got %v", err)
	}
	if _, err := r.Call("file_mkdir", map[string]any{"path": filepath.Join(lockedDir, "sub")}); err == nil || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("expected file_mkdir to be blocked by lock, got %v", err)
	}
	if _, err := r.Call("file_move", map[string]any{"src": lockedFile, "dst": filepath.Join(workspace, "moved.yaml")}); err == nil || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("expected file_move(src locked) to be blocked, got %v", err)
	}
	if _, err := r.Call("file_move", map[string]any{"src": otherFile, "dst": filepath.Join(lockedDir, "moved.txt")}); err == nil || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("expected file_move(dst locked) to be blocked, got %v", err)
	}
	if _, err := r.Call("file_delete", map[string]any{"path": lockedFile}); err == nil || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("expected file_delete to be blocked by lock, got %v", err)
	}

	// Reads must continue to succeed on locked paths.
	if out, err := r.Call("file_read", map[string]any{"path": lockedFile}); err != nil || !strings.Contains(out, "key: value") {
		t.Fatalf("expected file_read to succeed on locked file, got err=%v out=%q", err, out)
	}

	// Unlock and verify writes succeed again.
	if err := RemoveWorkspaceLock("locked_dir"); err != nil {
		t.Fatalf("RemoveWorkspaceLock: %v", err)
	}
	if _, locked := IsWorkspacePathLocked(lockedFile); locked {
		t.Fatal("expected lock to be removed")
	}
	if _, err := r.Call("file_write", map[string]any{"path": lockedFile, "content": "updated\n"}); err != nil {
		t.Fatalf("expected file_write after unlock to succeed, got %v", err)
	}
}

func TestWorkspaceLockBlocksParentDirectoryDeleteAndMove(t *testing.T) {
	workspace := setupWorkspaceTestEnv(t)

	parent := filepath.Join(workspace, "project")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(parent, "important.txt")
	if err := os.WriteFile(child, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := AddWorkspaceLock("project/important.txt", "do not delete", "user"); err != nil {
		t.Fatal(err)
	}

	r := NewRegistry()
	RegisterBuiltinTools(r)
	if _, err := r.Call("file_delete", map[string]any{"path": parent, "recursive": true}); err == nil || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("expected recursive delete of parent containing locked child to fail, got %v", err)
	}
	if _, err := r.Call("file_move", map[string]any{"src": parent, "dst": filepath.Join(workspace, "project2")}); err == nil || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("expected move of parent containing locked child to fail, got %v", err)
	}

	// Overwrite move into an existing directory containing a locked child must also be blocked.
	replacement := filepath.Join(workspace, "replacement")
	if err := os.MkdirAll(replacement, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(replacement, "new.txt"), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Call("file_move", map[string]any{
		"src":       replacement,
		"dst":       parent,
		"overwrite": true,
	}); err == nil || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("expected overwrite move into dir containing locked child to fail, got %v", err)
	}
	if data, readErr := os.ReadFile(child); readErr != nil || string(data) != "keep" {
		t.Fatalf("locked child was altered after blocked overwrite move: data=%q err=%v", string(data), readErr)
	}
}

func TestListWorkspaceEntriesConfinementGitIgnoreSymlinkAndLimit(t *testing.T) {
	workspace := setupWorkspaceTestEnv(t)

	if err := os.MkdirAll(filepath.Join(workspace, ".git", "objects"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workspace, "src"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "src", "main.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Symlink(outside, filepath.Join(workspace, "escape.txt"))

	if _, err := AddWorkspaceLock("src/main.go", "locked file", "user"); err != nil {
		t.Fatal(err)
	}

	entries, truncated, err := ListWorkspaceEntries("", true, 100)
	if err != nil {
		t.Fatalf("ListWorkspaceEntries: %v", err)
	}
	if truncated {
		t.Fatal("did not expect truncation")
	}
	foundMain := false
	for _, e := range entries {
		if strings.Contains(e.Path, ".git") {
			t.Fatalf(".git internals should be ignored, saw %+v", e)
		}
		if e.Name == "escape.txt" {
			t.Fatalf("symlink escape should be omitted, saw %+v", e)
		}
		if e.Path == "src/main.go" {
			foundMain = true
			if !e.Locked || e.LockReason != "locked file" {
				t.Fatalf("expected locked metadata on src/main.go, got %+v", e)
			}
		}
	}
	if !foundMain {
		t.Fatalf("expected src/main.go in entries: %+v", entries)
	}

	if _, _, err := ListWorkspaceEntries("../outside", false, 10); err == nil {
		t.Fatal("expected traversal relDir to be rejected")
	}
	for _, gitDir := range []string{".git", ".git/objects"} {
		gitEntries, gitTrunc, gitErr := ListWorkspaceEntries(gitDir, true, 100)
		if gitErr != nil {
			t.Fatalf("ListWorkspaceEntries(%q): %v", gitDir, gitErr)
		}
		if gitTrunc || len(gitEntries) != 0 {
			t.Fatalf("ListWorkspaceEntries(%q) expected empty, got entries=%+v trunc=%t", gitDir, gitEntries, gitTrunc)
		}
	}

	// Verify limit is capped at 1000.
	bulkDir := filepath.Join(workspace, "bulk")
	if err := os.MkdirAll(bulkDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1005; i++ {
		if err := os.WriteFile(filepath.Join(bulkDir, fmt.Sprintf("f-%04d.txt", i)), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	bulkEntries, bulkTrunc, err := ListWorkspaceEntries("bulk", false, 5000)
	if err != nil {
		t.Fatalf("ListWorkspaceEntries bulk: %v", err)
	}
	if len(bulkEntries) != 1000 || !bulkTrunc {
		t.Fatalf("expected 1000 entries and truncated=true, got len=%d truncated=%t", len(bulkEntries), bulkTrunc)
	}
}

func TestReadWorkspaceFilePreviewCapsAndBinary(t *testing.T) {
	workspace := setupWorkspaceTestEnv(t)

	// Text file with > 500 lines.
	var sb strings.Builder
	for i := 1; i <= 550; i++ {
		sb.WriteString(fmt.Sprintf("line-%03d\n", i))
	}
	textPath := filepath.Join(workspace, "long.txt")
	if err := os.WriteFile(textPath, []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	preview, err := ReadWorkspaceFilePreview("long.txt", 10, 999, 999999)
	if err != nil {
		t.Fatalf("ReadWorkspaceFilePreview: %v", err)
	}
	if preview.Binary || !preview.Truncated {
		t.Fatalf("expected truncated text preview, got binary=%t truncated=%t", preview.Binary, preview.Truncated)
	}
	if preview.StartLine != 10 || preview.EndLine != 509 {
		t.Fatalf("expected lines 10..509 (maxLines=500 cap), got %d..%d", preview.StartLine, preview.EndLine)
	}

	// File exceeding 131072 bytes.
	hugeLine := strings.Repeat("x", 2000) + "\n"
	var bigBuf strings.Builder
	for i := 0; i < 80; i++ {
		bigBuf.WriteString(hugeLine)
	}
	if err := os.WriteFile(filepath.Join(workspace, "big.txt"), []byte(bigBuf.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	bigPreview, err := ReadWorkspaceFilePreview("big.txt", 1, 500, 999999)
	if err != nil {
		t.Fatalf("ReadWorkspaceFilePreview big: %v", err)
	}
	if !bigPreview.Truncated || len(bigPreview.Content) > maxWorkspacePreviewBytes {
		t.Fatalf("expected byte cap <= %d and truncated=true, got len=%d truncated=%t", maxWorkspacePreviewBytes, len(bigPreview.Content), bigPreview.Truncated)
	}

	// Binary file detection (NUL / invalid UTF-8).
	binPath := filepath.Join(workspace, "blob.bin")
	if err := os.WriteFile(binPath, []byte{0x00, 0xff, 0xfe, 0x01}, 0o600); err != nil {
		t.Fatal(err)
	}
	binPreview, err := ReadWorkspaceFilePreview("blob.bin", 1, 100, 1000)
	if err != nil {
		t.Fatalf("ReadWorkspaceFilePreview binary: %v", err)
	}
	if !binPreview.Binary || binPreview.Content != "" {
		t.Fatalf("expected binary=true and empty content, got %+v", binPreview)
	}

	// Directory and traversal rejected.
	if err := os.MkdirAll(filepath.Join(workspace, "subdir"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadWorkspaceFilePreview("subdir", 1, 10, 100); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Fatalf("expected directory rejection, got %v", err)
	}
	if _, err := ReadWorkspaceFilePreview("../etc/passwd", 1, 10, 100); err == nil {
		t.Fatal("expected traversal rejection")
	}
}
