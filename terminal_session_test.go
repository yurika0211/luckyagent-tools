package tool

import (
	"context"
	"encoding/json"
	"github.com/yurika0211/luckyagent-tools/sandbox"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestTerminalSessionGateway(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell")
	}
	t.Cleanup(resetShellBackgroundTasks)
	reg := NewRegistry()
	for _, tool := range []*Tool{TerminalTool(), TerminalListTool(), TerminalOutputTool(), TerminalInputTool(), TerminalKillTool()} {
		reg.Register(tool)
	}
	gw := NewGateway(reg)
	snap := authorizedDevSnapshot(t)
	invoke := func(session, name string, args map[string]any) (string, error) {
		res, err := gw.ExecuteWithContext(name, args, "", ExecutionContext{Context: context.Background(), SessionID: session, Sandbox: snap})
		if err != nil {
			return "", err
		}
		return res.Output, nil
	}
	start := func(session, command string) string {
		out, err := invoke(session, "terminal", map[string]any{"command": command, "background": true, "session_id": "forged"})
		if err != nil || !strings.HasPrefix(out, "task_id=shell-") || strings.Contains(out, command) {
			t.Fatalf("start: %q %v", out, err)
		}
		return taskIDFromOutput(out)
	}
	id := start("one", "printf '你好'; read input; printf '完毕'; exit 7")
	other := start("two", "sleep 30")
	done, status, err := TerminalSession("one").Watch(id)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"terminal_output", "terminal_input", "terminal_kill"} {
		if _, err := invoke("two", name, map[string]any{"task_id": id, "input": "\n", "session_id": "one"}); err == nil {
			t.Fatal("foreign access", name)
		}
	}
	list, err := invoke("two", "terminal_list", nil)
	if err != nil || strings.Contains(list, id) || !strings.Contains(list, other) || strings.Contains(list, "sleep") {
		t.Fatal(list, err)
	}
	if _, err := ShellBackgroundOutput(id, 0, 100); err == nil {
		t.Fatal("unscoped read")
	}
	if _, err := invoke("one", "terminal_input", map[string]any{"task_id": id, "input": "\n"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("not finished")
	}
	summary := status()
	if summary.ExitCode == nil || *summary.ExitCode != 7 {
		t.Fatal(summary)
	}
	out, err := invoke("one", "terminal_output", map[string]any{"task_id": id})
	if err != nil || strings.Contains(out, "你好") || !strings.Contains(out, "exit_code=7") {
		t.Fatal(out, err)
	}
	offset := int64(0)
	var body string
	for offset < summary.TotalBytes {
		raw, err := invoke("one", "terminal_output", map[string]any{"task_id": id, "offset": offset, "limit": 4})
		var page ShellBackgroundOutputChunk
		if err != nil || json.Unmarshal([]byte(raw), &page) != nil || page.NextOffset <= offset || page.Offset != offset {
			t.Fatalf("%s: %v", raw, err)
		}
		body += page.Chunk
		offset = page.NextOffset
	}
	if body != "你好完毕" {
		t.Fatal(body)
	}
	out, err = invoke("two", "terminal_kill", map[string]any{"task_id": other})
	if err != nil || !strings.Contains(out, "state=killed") {
		t.Fatal(out, err)
	}
}

func TestTerminalRetainedGap(t *testing.T) {
	t.Cleanup(resetShellBackgroundTasks)
	task := startHelperBackgroundTask(t, "burst_and_exit", "LUCKYAGENT_SHELL_BG_EXIT=0", "LUCKYAGENT_SHELL_BG_MSG=hello")
	<-task.done
	task.mu.Lock()
	task.maxRetainedBytes = 8
	task.appendCombinedLocked([]byte("1234567890"))
	task.mu.Unlock()
	page, err := ShellBackgroundOutput(task.id, 0, 4)
	if err != nil || !page.Truncated || page.Offset != 7 || page.NextOffset != 11 || page.TotalBytes != 15 || page.Chunk != "3456" {
		t.Fatal(page, err)
	}
}

func TestTerminalPartialUTF8AndCancelledRead(t *testing.T) {
	t.Cleanup(resetShellBackgroundTasks)
	task := &shellBackgroundTask{session: "one", done: make(chan struct{}), id: "test-partial"}
	shellBackground.mu.Lock()
	shellBackground.tasks[task.id] = task
	shellBackground.mu.Unlock()
	defer close(task.done)
	bytes := []byte("终")
	task.Write(bytes[:2])
	session := TerminalSession("one")
	if page := task.readFromOffset(0, 4); page.Chunk != "" || page.NextOffset != 0 {
		t.Fatal(page)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := session.handleOutput(ctx, map[string]any{"task_id": task.id, "timeout": 10}); err != context.Canceled {
		t.Fatal(err)
	}
	task.Write(bytes[2:])
	if page := task.readFromOffset(0, 4); page.Chunk != "终" || page.NextOffset != 3 || page.State != "running" {
		t.Fatal(page)
	}
}

func TestTerminalRetainsOnlyIsolatedWorkspaceUntilExit(t *testing.T) {
	parent := t.TempDir()
	snapshot := &sandbox.Snapshot{Mode: sandbox.ModeIso, Root: parent}
	first, err := snapshot.RetainProcess()
	if err != nil {
		t.Fatal(err)
	}
	second, err := snapshot.RetainProcess()
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Close()
	first()
	first()
	if _, err := os.Stat(parent); err != nil {
		t.Fatal(err)
	}
	if _, err := snapshot.RetainProcess(); err == nil {
		t.Fatal("closed snapshot accepted new process")
	}
	second()
	if _, err := os.Stat(parent); !os.IsNotExist(err) {
		t.Fatal("isolated workspace not cleaned up", err)
	}
}
