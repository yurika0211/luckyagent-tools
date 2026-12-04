package tool

import (
	"context"
	"errors"
	"testing"

	"github.com/yurika0211/luckyagent-tools/sandbox"
)

// A terminal call that reaches either gateway entry point without a snapshot
// used to run buildShellCommand on the operator's host. It must fail closed.
func TestGatewayRefusesTerminalWithoutSnapshot(t *testing.T) {
	registry := NewRegistry()
	registry.Register(TerminalTool())
	g := NewGateway(registry)

	_, err := g.ExecuteWithContext("terminal", map[string]any{"command": "echo hi"}, "", ExecutionContext{Context: context.Background()})
	if err == nil || !errors.Is(err, sandbox.ErrModeNotAuthorized) {
		t.Fatalf("ExecuteWithContext: expected ErrModeNotAuthorized, got %v", err)
	}

	_, err = g.Execute("terminal", map[string]any{"command": "echo hi"}, "")
	if err == nil || !errors.Is(err, sandbox.ErrModeNotAuthorized) {
		t.Fatalf("Execute: expected ErrModeNotAuthorized, got %v", err)
	}

	_, err = g.ExecuteWithShellExecutionContext("terminal", map[string]any{"command": "echo hi"}, "", nil, ExecutionContext{Context: context.Background()})
	if err == nil || !errors.Is(err, sandbox.ErrModeNotAuthorized) {
		t.Fatalf("ExecuteWithShellExecutionContext: expected ErrModeNotAuthorized, got %v", err)
	}
}

// An explicit dev snapshot is the operator's authorisation and must still run.
func TestGatewayRunsTerminalWithDevSnapshot(t *testing.T) {
	snapshot, err := sandbox.Prepare(sandbox.ModeDev, "")
	if err != nil {
		t.Fatalf("prepare dev snapshot: %v", err)
	}
	defer snapshot.Close()

	registry := NewRegistry()
	registry.Register(TerminalTool())
	g := NewGateway(registry)

	result, err := g.ExecuteWithContext("terminal", map[string]any{"command": "echo hi", "timeout": 5}, "", ExecutionContext{Context: context.Background(), Sandbox: snapshot})
	if err != nil {
		t.Fatalf("explicit dev snapshot must run: %v", err)
	}
	if result == nil || result.Output == "" {
		t.Fatalf("expected output, got %+v", result)
	}
}
