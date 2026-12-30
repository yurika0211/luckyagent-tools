package sandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestPrivateStorage(t *testing.T) {
	userHome := t.TempDir()
	t.Setenv("HOME", userHome)
	legacy := filepath.Join(userHome, legacyMapDirName)
	if err := os.Mkdir(legacy, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacy, "key.json"), []byte("synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	if err := ProtectStorage(home); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { privateHome.Store(nil) })
	if ProtectStorage(t.TempDir()) == nil {
		t.Fatal("home changed")
	}
	if CheckStorage(filepath.Join(legacy, "key.json"), false) == nil {
		t.Fatal("legacy map key accessible to a file tool")
	}
	work := t.TempDir()
	t.Setenv("DEMO_TOKEN", "not-inherited")
	for _, name := range []string{"runtime/credential.kek", "runtime/credentials.db", "runtime/credentials.db-wal", "tokens/tokens.json"} {
		file := filepath.Join(home, name)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("synthetic"), 0600); err != nil {
			t.Fatal(err)
		}
		if CheckStorage(file, false) == nil || CheckStorage(home, true) == nil || checkWorkspace(home) == nil {
			t.Fatal("private path accepted")
		}
		if err := os.Symlink(file, filepath.Join(work, filepath.Base(name))); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("process_tree", func(t *testing.T) {
		if _, err := os.Stat("/usr/bin/bwrap"); err != nil {
			t.Skip("kernel integration unavailable")
		}
		cmd, err := HostCommand(context.Background(), "/bin/sh", "-c", "test ! -e \"$1\"", "child", filepath.Join(legacy, "key.json"))
		if err != nil {
			t.Fatal(err)
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("legacy key visible to child: %v %s", err, out)
		}
		snap := &Snapshot{Mode: ModeDev}
		cmd, err = snap.CommandWithEphemeralEnv(context.Background(), `sh -c 'for item in *; do test ! -r "$item" || exit 1; done; test -z "$DEMO_TOKEN" && test "$APPROVED" = yes && echo ok > ordinary'`, work, map[string]string{"APPROVED": "yes"})
		if err != nil {
			t.Fatal(err)
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("child %v %s", err, out)
		}
		cmd, err = snap.Command("cat ordinary", work, nil)
		if err != nil {
			t.Fatal(err)
		}
		if b, err := cmd.CombinedOutput(); err != nil || string(b) != "ok\n" {
			t.Fatalf("ordinary read %v %s", err, b)
		}
	})
	alias := filepath.Join(work, "alias")
	if err := os.Link(filepath.Join(home, "runtime/credential.kek"), alias); err != nil {
		t.Fatal(err)
	}
	if CheckStorage(alias, false) == nil || checkWorkspace(work) == nil {
		t.Fatal("hardlink accepted")
	}
	if _, err := HostCommand(context.Background(), "true"); !errors.Is(err, ErrStorage) {
		t.Fatal("unsafe fallback")
	}
}
