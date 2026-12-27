package tool

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFileSend(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	workspace := filepath.Join(home, ".luckyagent", "workspace")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}
	src := filepath.Join(workspace, "report.pdf")
	if err := os.WriteFile(src, []byte("pdf-bytes"), 0o600); err != nil {
		t.Fatalf("write source: %v", err)
	}

	r := NewRegistry()
	r.Register(FileSendTool())
	tool, ok := r.Get("file_send")
	if !ok {
		t.Fatal("file_send not registered")
	}
	if tool.Permission != PermApprove || tool.ParallelSafe || !tool.ShellAware {
		t.Fatalf("flags: perm=%v parallel=%v shell=%v", tool.Permission, tool.ParallelSafe, tool.ShellAware)
	}

	t.Run("happy copy", func(t *testing.T) {
		raw, err := r.Call("file_send", map[string]any{"path": src, "name": "report.pdf"})
		if err != nil {
			t.Fatalf("file_send: %v", err)
		}
		var got fileSendResult
		if err := json.Unmarshal([]byte(raw), &got); err != nil {
			t.Fatalf("json: %v body=%s", err, raw)
		}
		if got.FileName != "report.pdf" || got.MimeType != "application/pdf" || got.FileSize != 9 {
			t.Fatalf("payload: %+v", got)
		}
		if !strings.Contains(got.FilePath, filepath.Join(".luckyagent", "workspace", "deliverables")) {
			t.Fatalf("file_path: %s", got.FilePath)
		}
		if !strings.HasPrefix(got.FileURL, "/api/v1/artifacts?path=workspace%2Fdeliverables%2F") || !strings.HasSuffix(got.FileURL, ".pdf") {
			t.Fatalf("file_url: %s", got.FileURL)
		}
		info, err := os.Stat(got.FilePath)
		if err != nil || info.Size() != 9 || info.IsDir() {
			t.Fatalf("copied file: %v %+v", err, info)
		}
		if _, err := os.Stat(src); err != nil {
			t.Fatalf("source removed: %v", err)
		}
	})

	t.Run("reject missing", func(t *testing.T) {
		if _, err := r.Call("file_send", map[string]any{}); err == nil {
			t.Fatal("expected missing path error")
		}
		missing := filepath.Join(workspace, "nope.pdf")
		if _, err := r.Call("file_send", map[string]any{"path": missing}); err == nil {
			t.Fatal("expected missing file error")
		}
	})

	t.Run("reject dir", func(t *testing.T) {
		dir := filepath.Join(workspace, "folder")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Call("file_send", map[string]any{"path": dir}); err == nil || !strings.Contains(err.Error(), "directory") {
			t.Fatalf("expected directory error, got %v", err)
		}
	})

	t.Run("reject symlink escape", func(t *testing.T) {
		outside := filepath.Join(t.TempDir(), "secret.pdf")
		if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(workspace, "escape.pdf")
		if err := os.Symlink(outside, link); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Call("file_send", map[string]any{"path": link}); err == nil {
			t.Fatal("expected symlink escape to be rejected")
		}
	})

	t.Run("reject over 31MiB", func(t *testing.T) {
		big := filepath.Join(workspace, "big.bin")
		f, err := os.Create(big)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(maxFileSendBytes + 1); err != nil {
			t.Fatal(err)
		}
		f.Close()
		if _, err := r.Call("file_send", map[string]any{"path": big}); err == nil || !strings.Contains(err.Error(), "too large") {
			t.Fatalf("expected size error, got %v", err)
		}
	})

	t.Run("reject dotdot", func(t *testing.T) {
		if _, err := r.Call("file_send", map[string]any{"path": filepath.Join(workspace, "..", "..", "etc", "passwd")}); err == nil {
			t.Fatal("expected traversal rejection")
		}
	})
}

func TestStageListAndResolveDeliverables(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	workspace := filepath.Join(home, ".luckyagent", "workspace")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}

	emptyList, err := ListDeliverables(10)
	if err != nil {
		t.Fatalf("empty ListDeliverables: %v", err)
	}
	if len(emptyList) != 0 {
		t.Fatalf("expected 0 deliverables, got %d", len(emptyList))
	}

	src1 := filepath.Join(workspace, "notes.txt")
	if err := os.WriteFile(src1, []byte("hello deliverable"), 0o600); err != nil {
		t.Fatal(err)
	}
	entry1, err := StageDeliverable(src1, "summary.txt")
	if err != nil {
		t.Fatalf("StageDeliverable 1: %v", err)
	}
	if entry1.ID == "" || entry1.FileName != "summary.txt" || entry1.SHA256 == "" || entry1.CreatedAt.IsZero() {
		t.Fatalf("unexpected entry1: %+v", entry1)
	}

	r := NewRegistry()
	r.Register(FileSendTool())
	raw, err := r.Call("file_send", map[string]any{"path": src1, "name": "second.txt"})
	if err != nil {
		t.Fatalf("file_send 2: %v", err)
	}
	var res fileSendResult
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if res.DeliverableID == "" || res.CreatedAt == "" {
		t.Fatalf("expected deliverable_id and created_at in fileSendResult: %+v", res)
	}

	listed, err := ListDeliverables(10)
	if err != nil {
		t.Fatalf("ListDeliverables: %v", err)
	}
	if len(listed) != 2 {
		t.Fatalf("expected 2 deliverables, got %d", len(listed))
	}
	if listed[0].ID != res.DeliverableID {
		t.Fatalf("expected newest deliverable %s first, got %s", res.DeliverableID, listed[0].ID)
	}

	limited, err := ListDeliverables(1)
	if err != nil || len(limited) != 1 {
		t.Fatalf("ListDeliverables(1) = %v, %v", len(limited), err)
	}

	// Resolve by ID, stored filename, and display name.
	for _, lookup := range []string{entry1.ID, filepath.Base(entry1.FilePath), "summary.txt"} {
		resolvedPath, resolvedEntry, err := ResolveDeliverablePath(lookup)
		if err != nil {
			t.Fatalf("ResolveDeliverablePath(%q): %v", lookup, err)
		}
		if resolvedEntry.ID != entry1.ID || resolvedPath == "" {
			t.Fatalf("ResolveDeliverablePath(%q) = %s, %+v", lookup, resolvedPath, resolvedEntry)
		}
	}

	// Reject traversal / invalid lookups.
	for _, bad := range []string{"", ".", "..", "../secret.txt", "sub/file.txt", "missing-id"} {
		if _, _, err := ResolveDeliverablePath(bad); err == nil {
			t.Fatalf("expected ResolveDeliverablePath(%q) to fail", bad)
		}
	}

	// Symlink inside deliverables/ must never be listed or resolved.
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlink := filepath.Join(DeliverablesDir(), "escape.txt")
	if err := os.Symlink(outside, symlink); err == nil {
		afterList, err := ListDeliverables(10)
		if err != nil {
			t.Fatalf("ListDeliverables after symlink: %v", err)
		}
		if len(afterList) != 2 {
			t.Fatalf("expected symlink to be omitted, got %d", len(afterList))
		}
		if _, _, err := ResolveDeliverablePath("escape.txt"); err == nil {
			t.Fatal("expected symlink deliverable to be rejected")
		}
	}
}

func TestDeliverablesDirRejectsSymlinkAndResolveExceeds1000(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	workspace := filepath.Join(home, ".luckyagent", "workspace")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}

	// 1. workspace/deliverables replaced with a symlink outside workspace must be rejected.
	outsideDir := t.TempDir()
	if err := os.Symlink(outsideDir, DeliverablesDir()); err == nil {
		src := filepath.Join(workspace, "a.txt")
		if err := os.WriteFile(src, []byte("abc"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := StageDeliverable(src, "a.txt"); err == nil {
			t.Fatal("expected StageDeliverable to reject symlink deliverables dir")
		}
		if _, err := ListDeliverables(10); err == nil {
			t.Fatal("expected ListDeliverables to reject symlink deliverables dir")
		}
		if _, _, err := ResolveDeliverablePath("a.txt"); err == nil {
			t.Fatal("expected ResolveDeliverablePath to reject symlink deliverables dir")
		}
		if err := os.Remove(DeliverablesDir()); err != nil {
			t.Fatal(err)
		}
	}

	// 2. ResolveDeliverablePath must resolve deliverables beyond the 1000-entry ListDeliverables cap.
	srcOld := filepath.Join(workspace, "oldest.txt")
	if err := os.WriteFile(srcOld, []byte("oldest-content"), 0o600); err != nil {
		t.Fatal(err)
	}
	entryOld, err := StageDeliverable(srcOld, "oldest-display.txt")
	if err != nil {
		t.Fatalf("StageDeliverable old: %v", err)
	}
	past := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(entryOld.FilePath, past, past)

	future := time.Now().Add(time.Hour)
	for i := 0; i < 1005; i++ {
		p := filepath.Join(DeliverablesDir(), fmt.Sprintf("bulk-%04d.txt", i))
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		ts := future.Add(time.Duration(i) * time.Millisecond)
		_ = os.Chtimes(p, ts, ts)
	}

	listed, err := ListDeliverables(1000)
	if err != nil {
		t.Fatalf("ListDeliverables(1000): %v", err)
	}
	if len(listed) != 1000 {
		t.Fatalf("expected 1000 listed deliverables, got %d", len(listed))
	}

	for _, key := range []string{entryOld.ID, filepath.Base(entryOld.FilePath), "oldest-display.txt", "bulk-0000.txt", "bulk-0000"} {
		resolvedPath, resolvedEntry, err := ResolveDeliverablePath(key)
		if err != nil {
			t.Fatalf("ResolveDeliverablePath(%q) failed beyond 1000 entries: %v", key, err)
		}
		if resolvedPath == "" || resolvedEntry.ID == "" {
			t.Fatalf("ResolveDeliverablePath(%q) returned incomplete result: path=%q entry=%+v", key, resolvedPath, resolvedEntry)
		}
	}
}
