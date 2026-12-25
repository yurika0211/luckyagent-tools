package tool

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestBackgroundShellSurvivesTimeoutAndForegroundStillKills(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("process-group signals are unix-only")
	}
	t.Cleanup(resetShellBackgroundTasks)

	start := time.Now()
	out, err := handleShellWithPolicy(authorizedDevSnapshot(t), map[string]any{
		"command":    "sleep 30",
		"background": true,
		"timeout":    1,
	}, FilesystemPolicy{})
	if err != nil {
		t.Fatalf("background start: %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("background start took %s", time.Since(start))
	}
	id := taskIDFromOutput(out)
	if id == "" {
		t.Fatalf("missing task_id in %q", out)
	}
	task, err := shellBackground.get(id)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond)
	if !task.running() || !shellTaskAlive(task.cmd) {
		t.Fatal("background sleep was killed inside the foreground timeout window")
	}

	snap, err := handleShellOutput(map[string]any{"task_id": id, "timeout": 0})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(snap, "state=running") {
		t.Fatalf("snapshot = %q", snap)
	}

	killed, err := handleShellKill(map[string]any{"task_id": id})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(killed, "state=killed") {
		t.Fatalf("kill = %q", killed)
	}
	if task.running() || shellTaskAlive(task.cmd) {
		t.Fatal("task still alive after kill")
	}

	fgStart := time.Now()
	_, fgErr := handleShellWithPolicy(authorizedDevSnapshot(t), map[string]any{"command": "sleep 30", "timeout": 1}, FilesystemPolicy{})
	if fgErr == nil || !strings.Contains(fgErr.Error(), "timed out after 1 seconds") {
		t.Fatalf("foreground timeout = %v", fgErr)
	}
	if time.Since(fgStart) > 8*time.Second {
		t.Fatalf("foreground kill returned too slowly: %s", time.Since(fgStart))
	}
}

func TestBackgroundWaitDoesNotKill(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("process-group signals are unix-only")
	}
	t.Cleanup(resetShellBackgroundTasks)

	out, err := handleShellWithPolicy(authorizedDevSnapshot(t), map[string]any{"command": "sleep 30", "background": true}, FilesystemPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	id := taskIDFromOutput(out)
	start := time.Now()
	snap, err := handleShellOutput(map[string]any{"task_id": id, "timeout": 1})
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("wait overran: %s", time.Since(start))
	}
	if !strings.Contains(snap, "state=running") {
		t.Fatalf("wait killed or finished early: %q", snap)
	}
	task, _ := shellBackground.get(id)
	if !shellTaskAlive(task.cmd) {
		t.Fatal("process died during wait")
	}
}

func TestOmittedTerminalOutputTimeoutSnapshots(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("process-group signals are unix-only")
	}
	t.Cleanup(resetShellBackgroundTasks)

	out, err := handleShellWithPolicy(authorizedDevSnapshot(t), map[string]any{"command": "sleep 30", "background": true}, FilesystemPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	id := taskIDFromOutput(out)
	start := time.Now()
	snap, err := handleShellOutput(map[string]any{"task_id": id})
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("omitted timeout waited %s", time.Since(start))
	}
	if !strings.Contains(snap, "state=running") {
		t.Fatalf("snapshot = %q", snap)
	}
	if got := shellOutputWaitArg(nil); got != 0 {
		t.Fatalf("nil args wait = %d", got)
	}
	if got := shellOutputWaitArg(map[string]any{}); got != 0 {
		t.Fatalf("omitted wait = %d", got)
	}
	if got := shellOutputWaitArg(map[string]any{"timeout": 0}); got != 0 {
		t.Fatalf("zero wait = %d", got)
	}
	if got := shellOutputWaitArg(map[string]any{"timeout": float64(4)}); got != 4 {
		t.Fatalf("positive wait = %d", got)
	}
}

func taskIDFromOutput(out string) string {
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "task_id=") {
			return strings.TrimPrefix(line, "task_id=")
		}
	}
	return ""
}

func TestShellBackgroundHelperProcess(t *testing.T) {
	mode := os.Getenv("LUCKYAGENT_SHELL_BG_HELPER")
	if mode == "" {
		return
	}
	switch mode {
	case "echo_stdin":
		reader := bufio.NewReader(os.Stdin)
		for {
			line, err := reader.ReadString('\n')
			if len(line) > 0 {
				fmt.Print("got:" + line)
			}
			if err != nil {
				if err == io.EOF {
					os.Exit(0)
				}
				os.Exit(2)
			}
		}
	case "burst_and_exit":
		code, _ := strconv.Atoi(os.Getenv("LUCKYAGENT_SHELL_BG_EXIT"))
		msg := os.Getenv("LUCKYAGENT_SHELL_BG_MSG")
		fmt.Print(msg)
		os.Exit(code)
	case "sleep_forever":
		for {
			time.Sleep(100 * time.Millisecond)
		}
	}
	os.Exit(0)
}

func startHelperBackgroundTask(t *testing.T, mode string, extraEnv ...string) *shellBackgroundTask {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestShellBackgroundHelperProcess$")
	env := append(os.Environ(), "LUCKYAGENT_SHELL_BG_HELPER="+mode)
	env = append(env, extraEnv...)
	cmd.Env = env
	task, err := shellBackground.start(cmd, "helper "+mode, t.TempDir())
	if err != nil {
		t.Fatalf("start helper %s: %v", mode, err)
	}
	return task
}

func TestBackgroundStdinOffsetAndHostHelpers(t *testing.T) {
	t.Cleanup(resetShellBackgroundTasks)

	task := startHelperBackgroundTask(t, "echo_stdin")

	// Reject > 64 KiB single stdin write.
	oversized := strings.Repeat("a", shellBackgroundMaxStdinWriteBytes+1)
	if _, err := ShellBackgroundWriteInput(task.id, oversized, false); err == nil {
		t.Fatal("expected oversized stdin write to fail")
	}

	// Write input via terminal_input tool.
	r := NewRegistry()
	RegisterBuiltinTools(r)
	inRes, err := r.Call("terminal_input", map[string]any{
		"task_id": task.id,
		"input":   "hello\n",
	})
	if err != nil {
		t.Fatalf("terminal_input: %v", err)
	}
	if !strings.Contains(inRes, `"bytes_written": 6`) {
		t.Fatalf("unexpected terminal_input response: %s", inRes)
	}

	// Poll incremental output using ShellBackgroundOutput.
	var collected strings.Builder
	var offset int64
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		chunk, err := ShellBackgroundOutput(task.id, offset, 5)
		if err != nil {
			t.Fatalf("ShellBackgroundOutput: %v", err)
		}
		if chunk.Offset != offset {
			t.Fatalf("offset mismatch: got %d want %d", chunk.Offset, offset)
		}
		collected.WriteString(chunk.Chunk)
		offset = chunk.NextOffset
		if strings.Contains(collected.String(), "got:hello\n") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(collected.String(), "got:hello\n") {
		t.Fatalf("did not receive echoed stdin, got %q", collected.String())
	}

	// Test terminal_output with offset/limit returns JSON chunk.
	rawChunk, err := r.Call("terminal_output", map[string]any{
		"task_id": task.id,
		"offset":  0,
		"limit":   4,
	})
	if err != nil {
		t.Fatalf("terminal_output chunk: %v", err)
	}
	var parsedChunk ShellBackgroundOutputChunk
	if err := json.Unmarshal([]byte(rawChunk), &parsedChunk); err != nil {
		t.Fatalf("unmarshal chunk: %v body=%s", err, rawChunk)
	}
	if parsedChunk.Chunk != "got:" || !parsedChunk.Truncated || parsedChunk.NextOffset != 4 {
		t.Fatalf("unexpected parsed chunk: %+v", parsedChunk)
	}

	// Close stdin with EOF; helper should exit 0.
	if _, err := ShellBackgroundWriteInput(task.id, "bye\n", true); err != nil {
		t.Fatalf("write stdin with eof: %v", err)
	}
	select {
	case <-task.done:
	case <-time.After(5 * time.Second):
		t.Fatal("task did not exit after stdin EOF")
	}

	// Writing after finish/close must fail.
	if _, err := ShellBackgroundWriteInput(task.id, "late\n", false); err == nil {
		t.Fatal("expected write after finish to fail")
	}

	finalChunk, err := ShellBackgroundOutput(task.id, offset, 1024)
	if err != nil {
		t.Fatalf("final ShellBackgroundOutput: %v", err)
	}
	if finalChunk.State != "exited" || finalChunk.ExitCode == nil || *finalChunk.ExitCode != 0 {
		t.Fatalf("expected exited code 0, got %+v", finalChunk)
	}
	if !strings.Contains(finalChunk.Chunk, "got:bye\n") {
		t.Fatalf("expected second line in final chunk, got %q", finalChunk.Chunk)
	}

	// Verify terminal_list / ShellBackgroundList.
	listRaw, err := r.Call("terminal_list", map[string]any{})
	if err != nil {
		t.Fatalf("terminal_list: %v", err)
	}
	var list []ShellBackgroundTaskSummary
	if err := json.Unmarshal([]byte(listRaw), &list); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	if len(list) != 1 || list[0].TaskID != task.id || list[0].State != "exited" || list[0].TotalBytes <= 0 {
		t.Fatalf("unexpected list: %+v", list)
	}
}

func TestBackgroundRetentionEvictionAndKill(t *testing.T) {
	t.Cleanup(resetShellBackgroundTasks)

	task := startHelperBackgroundTask(t, "burst_and_exit", "LUCKYAGENT_SHELL_BG_EXIT=7", "LUCKYAGENT_SHELL_BG_MSG=0123456789ABCDEF")
	task.mu.Lock()
	task.maxRetainedBytes = 6
	task.mu.Unlock()

	select {
	case <-task.done:
	case <-time.After(5 * time.Second):
		t.Fatal("burst helper did not finish")
	}

	// Simulate further write beyond small retention window to guarantee deterministic ring behavior.
	task.mu.Lock()
	task.combined = nil
	task.totalBytes = 0
	task.retainedStartOffset = 0
	task.appendCombinedLocked([]byte("0123456789"))
	task.mu.Unlock()

	chunk, err := ShellBackgroundOutput(task.id, 0, 100)
	if err != nil {
		t.Fatalf("ShellBackgroundOutput: %v", err)
	}
	if chunk.Offset != 4 || chunk.NextOffset != 10 || chunk.Chunk != "456789" || !chunk.Truncated {
		t.Fatalf("unexpected evicted chunk: %+v", chunk)
	}
	if chunk.ExitCode == nil || *chunk.ExitCode != 7 {
		t.Fatalf("expected exit code 7, got %+v", chunk)
	}

	// Verify ShellBackgroundKill kills a running task and updates state to killed.
	sleeper := startHelperBackgroundTask(t, "sleep_forever")
	if err := ShellBackgroundKill(sleeper.id); err != nil {
		t.Fatalf("ShellBackgroundKill: %v", err)
	}
	killChunk, err := ShellBackgroundOutput(sleeper.id, 0, 100)
	if err != nil {
		t.Fatalf("ShellBackgroundOutput after kill: %v", err)
	}
	if killChunk.State != "killed" {
		t.Fatalf("expected state=killed, got %+v", killChunk)
	}
}

func TestBackgroundWriteStdinBlockedAndKillDoesNotDeadlock(t *testing.T) {
	t.Cleanup(resetShellBackgroundTasks)

	task := startHelperBackgroundTask(t, "sleep_forever")
	payload := strings.Repeat("x", shellBackgroundMaxStdinWriteBytes)

	writeErrCh := make(chan error, 1)
	go func() {
		// Write 64 KiB chunks until the pipe fills and blocks inside io.WriteString
		// (blocks on the first write on Windows or second write on 64 KiB Linux pipes).
		for {
			if _, err := ShellBackgroundWriteInput(task.id, payload, false); err != nil {
				writeErrCh <- err
				return
			}
		}
	}()

	// Give the writer goroutine a moment to enter io.WriteString holding stdinMu.
	time.Sleep(80 * time.Millisecond)

	killErrCh := make(chan error, 1)
	go func() {
		killErrCh <- ShellBackgroundKill(task.id)
	}()

	select {
	case err := <-killErrCh:
		if err != nil {
			t.Fatalf("ShellBackgroundKill: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ShellBackgroundKill deadlocked while writeStdin held stdinMu")
	}

	select {
	case err := <-writeErrCh:
		if err == nil {
			t.Fatal("expected blocked writeStdin to fail after process kill")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("blocked writeStdin did not unblock after process kill")
	}

	if task.running() {
		t.Fatal("expected task to stop running after kill")
	}
	if sum := task.summary(); sum.State != "killed" {
		t.Fatalf("expected state=killed, got %+v", sum)
	}
}

func TestHandleShellOutputClampsLargeLimit(t *testing.T) {
	t.Cleanup(resetShellBackgroundTasks)

	task := startHelperBackgroundTask(t, "burst_and_exit", "LUCKYAGENT_SHELL_BG_EXIT=0", "LUCKYAGENT_SHELL_BG_MSG=hello")
	select {
	case <-task.done:
	case <-time.After(5 * time.Second):
		t.Fatal("burst helper did not finish")
	}

	raw, err := handleShellOutput(map[string]any{
		"task_id": task.id,
		"offset":  int64(0),
		"limit":   int64(1) << 40,
	})
	if err != nil {
		t.Fatalf("handleShellOutput: %v", err)
	}
	var chunk ShellBackgroundOutputChunk
	if err := json.Unmarshal([]byte(raw), &chunk); err != nil {
		t.Fatalf("unmarshal chunk: %v", err)
	}
	if chunk.Chunk != "hello" || chunk.NextOffset != 5 {
		t.Fatalf("unexpected chunk: %+v", chunk)
	}
}
