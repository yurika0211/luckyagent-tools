package tool

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yurika0211/luckyagent-tools/sandbox"
)

func TestPrivateStorageTools(t *testing.T) {
	// Registration is process scoped. Never replace the test runner's home.
	if os.Getenv("STORAGE_FIXTURE_CHILD") != "yes" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestPrivateStorageTools$")
		cmd.Env = []string{"STORAGE_FIXTURE_CHILD=yes", "HOME=" + t.TempDir(), "PATH=/usr/bin:/bin"}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		return
	}
	base := t.TempDir()
	home := filepath.Join(base, "app")
	work := filepath.Join(base, "work")
	private := filepath.Join(home, "runtime")
	for _, d := range []string{work, private} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := sandbox.ProtectStorage(home); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(private, "credentials.db")
	if err := os.WriteFile(file, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(work, "demo")
	if err := os.Symlink(private, alias); err != nil {
		t.Fatal(err)
	}
	policy := FilesystemPolicy{AllowOutsideSandbox: true}
	for _, p := range []string{file, filepath.Join(alias, "credentials.db"), filepath.Join(alias, "new")} {
		if _, err := resolvePathForOperation(p, work, filesystemRead, policy); !errors.Is(err, sandbox.ErrStorage) {
			t.Fatal("unexpected file access", err)
		}
	}
	if _, err := resolvePathForOperation(work, work, filesystemWrite, policy); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat("/usr/bin/bwrap"); err != nil {
		return
	}
	reg := NewRegistry()
	reg.Register(TerminalTool(policy))
	reg.Register(TerminalOutputTool())
	gw := NewGateway(reg)
	ctx := ExecutionContext{Context: context.Background(), SessionID: "fixture", Sandbox: &sandbox.Snapshot{Mode: sandbox.ModeDev}}
	for _, background := range []bool{false, true} {
		res, err := gw.ExecuteWithContext("terminal", map[string]any{"workdir": work, "command": `sh -c 'test ! -r demo/credentials.db && printf "%s%s" isolated -ok'`, "background": background}, "", ctx)
		if err != nil {
			t.Fatal(err)
		}
		if background {
			res, err = gw.ExecuteWithContext("terminal_output", map[string]any{"task_id": taskIDFromOutput(res.Output), "limit": 64, "timeout": float64(5)}, "", ctx)
		}
		if err != nil || !strings.Contains(res.Output, "isolated-ok") {
			t.Fatal("terminal check failed", err, res.Output)
		}
	}
}
