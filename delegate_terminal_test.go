//go:build !windows

package tool

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTerminalObservesRequestCancellation(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	exec := ExecutionContext{Context: ctx, Sandbox: authorizedDevSnapshot(t)}
	done := make(chan error, 1)
	go func() {
		_, err := TerminalTool().ContextDetailedHandler(exec, map[string]any{"command": "touch ready && sleep 3", "workdir": dir, "timeout": 5})
		done <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("terminal ended before cancellation: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("terminal did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("terminal error = %v", err)
		}
	case <-time.After(1500 * time.Millisecond):
		t.Error("terminal continued running after cancellation")
		<-done
	}
}

func TestDelegateTerminationJoinsOnlyOwnedShell(t *testing.T) {
	snap := authorizedDevSnapshot(t)
	terminal := TerminalTool()
	dm := NewDelegateManager(DefaultDelegateConfig())
	started := make(chan *shellBackgroundTask, 2)
	finished := make(chan string, 2)
	dm.SetAgentExecutorWithOptions(func(ctx context.Context, desc, input string, _ AgentExecutorOptions) (string, error) {
		result, err := terminal.ContextDetailedHandler(ExecutionContext{Context: ctx, Sandbox: snap, SessionID: DelegateExecutionSessionID(ctx)}, map[string]any{"command": "trap '' TERM; sleep 8", "background": true})
		if err != nil {
			t.Error(err)
			return "", err
		}
		shell, err := shellBackground.get(taskIDFromOutput(result.Output))
		if err != nil {
			t.Error(err)
			return "", err
		}
		started <- shell
		if desc == "first" {
			// The model is done while the launched process still runs.
			finished <- desc
			return "model completed", nil
		}
		<-ctx.Done()
		return "", ctx.Err()
	})
	launch := func(desc string) (string, *shellBackgroundTask) {
		raw, err := dm.HandleDelegate(map[string]any{"description": desc})
		if err != nil {
			t.Fatal(err)
		}
		var job struct {
			ID string `json:"task_id"`
		}
		if err := json.Unmarshal([]byte(raw), &job); err != nil {
			t.Fatal(err)
		}
		select {
		case shell := <-started:
			t.Cleanup(func() {
				_ = dm.CancelTask(job.ID, "cleanup")
				select {
				case <-shell.done:
				case <-time.After(3 * time.Second):
					killTaskInternal(shell)
				}
			})
			return job.ID, shell
		case <-time.After(3 * time.Second):
			t.Fatal("delegate did not start")
		}
		return "", nil
	}
	id, a := launch("first")
	_, b := launch("second")
	select {
	case desc := <-finished:
		if desc != "first" {
			t.Fatalf("stopped %q", desc)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("model did not finish")
	}
	if err := dm.CancelTask(id, "stop"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-a.done:
	case <-time.After(3 * time.Second):
		t.Fatal("owned process still running")
	}
	if !b.running() {
		t.Fatal("sibling shell was interrupted")
	}
}
