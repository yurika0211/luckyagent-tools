package tool

import (
	"context"
	"errors"
	"strings"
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

// opencli, document_read, web_search, and the credential terminal also start a
// host process. A missing snapshot must stop at the gateway for each of them.
func TestGatewayRefusesHostProcessToolsWithoutSnapshot(t *testing.T) {
	registry := NewRegistry()
	registry.Register(&Tool{Name: "opencli", Enabled: true, Handler: func(map[string]any) (string, error) {
		t.Fatal("opencli handler ran without a snapshot")
		return "", nil
	}})
	registry.Register(&Tool{Name: "document_read", Enabled: true, Handler: func(map[string]any) (string, error) {
		t.Fatal("document_read handler ran without a snapshot")
		return "", nil
	}})
	registry.Register(&Tool{Name: "web_search", Enabled: true, Handler: func(map[string]any) (string, error) {
		t.Fatal("web_search handler ran without a snapshot")
		return "", nil
	}})
	registry.Register(&Tool{Name: "request_credential", Enabled: true, Handler: func(map[string]any) (string, error) {
		t.Fatal("request_credential handler ran without a snapshot")
		return "", nil
	}})
	registry.Register(&Tool{Name: "file_read", Enabled: true, Handler: func(map[string]any) (string, error) {
		return "file-ok", nil
	}})
	g := NewGateway(registry)

	for _, name := range []string{"opencli", "document_read", "web_search", "request_credential"} {
		_, err := g.ExecuteWithContext(name, map[string]any{}, "", ExecutionContext{Context: context.Background()})
		if err == nil || !errors.Is(err, sandbox.ErrModeNotAuthorized) {
			t.Fatalf("%s: expected ErrModeNotAuthorized, got %v", name, err)
		}
	}
	result, err := g.ExecuteWithContext("file_read", map[string]any{"path": "notes.md"}, "", ExecutionContext{Context: context.Background()})
	if err != nil || result == nil || result.Output != "file-ok" {
		t.Fatalf("file_read does not start a process and must still run: %v %+v", err, result)
	}
}

// Registry.Call skips the gateway. The real host-process tools must refuse
// that entry too, before their handler can start a process.
func TestRegistryCallRefusesHostProcessTools(t *testing.T) {
	registry := NewRegistry()
	RegisterBuiltinTools(registry)

	for _, name := range []string{"terminal", "opencli", "web_search"} {
		_, err := registry.Call(name, map[string]any{"command": "echo hi", "query": "hi"})
		if err == nil || !strings.Contains(err.Error(), "requires request context") {
			t.Fatalf("%s Call: expected request-context refusal, got %v", name, err)
		}
		_, err = registry.CallDetailed(name, map[string]any{"command": "echo hi", "query": "hi"})
		if err == nil || !strings.Contains(err.Error(), "requires request context") {
			t.Fatalf("%s CallDetailed: expected request-context refusal, got %v", name, err)
		}
	}
}
