package tool

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestGrantRunOwnership(t *testing.T) {
	ctx, end := BeginCredentialRun(context.Background())
	defer end()
	svc := NewEphemeralCredentialTerminalToolService(testCredentialProvider{})
	reg := NewRegistry()
	svc.RegisterTools(reg)
	ex := ExecutionContext{Context: ctx, SessionID: "one", UserID: "alice", Source: "chat", Sandbox: authorizedDevSnapshot(t)}
	spec := map[string]any{"credential_ref": "github-main", "name": "demo", "description": "demo", "command_template": "true"}
	result, err := svc.create(ex, spec)
	if err != nil {
		t.Fatal(err)
	}
	fn, _ := reg.Get(parseTerminalTemporaryToolName(t, result.Output))
	other, done := BeginCredentialRun(context.Background())
	defer done()
	for _, bad := range []ExecutionContext{{Context: other, SessionID: "one", UserID: "alice", Source: "chat"}, {Context: ctx, SessionID: "one", UserID: "bob", Source: "chat"}, {Context: ctx, SessionID: "two", UserID: "alice", Source: "chat"}, {Context: ctx, SessionID: "one", UserID: "alice", Source: "other"}} {
		if _, err := fn.ContextDetailedHandler(bad, nil); err == nil {
			t.Fatal("identity mismatch accepted")
		}
	}
	if _, err := fn.ContextDetailedHandler(ex, map[string]any{"unknown": true}); err == nil {
		t.Fatal("extra parameter accepted")
	}
	var wg sync.WaitGroup
	var count atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Go(func() {
			if _, err := fn.ContextDetailedHandler(ex, nil); err == nil {
				count.Add(1)
			}
		})
	}
	wg.Wait()
	if count.Load() != 1 {
		t.Fatal(count.Load())
	}
	result, err = svc.create(ex, spec)
	if err != nil {
		t.Fatal(err)
	}
	stale, _ := reg.Get(parseTerminalTemporaryToolName(t, result.Output))
	end()
	if _, err := stale.ContextDetailedHandler(ex, nil); err == nil || len(svc.VisibleTools("one")) != 0 {
		t.Fatal("ended run remained visible")
	}
	if _, err := svc.create(ex, spec); err == nil {
		t.Fatal("stale run created grant")
	}
	ctx2, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	<-ctx2.Done()
	ex.Context, done = BeginCredentialRun(ctx2)
	defer done()
	if _, err := svc.create(ex, spec); err == nil {
		t.Fatal("expired run created grant")
	}
}

func TestCredentialHookArgumentDrift(t *testing.T) {
	args := map[string]any{"query": "work"}
	ctx := PinCredentialArguments(context.Background(), "tmp", args)
	args["_cwd"] = "/synthetic"
	if !approvedCall(ctx, "tmp", args) || approvedCall(ctx, "other", args) {
		t.Fatal("scope")
	}
	args["query"] = "changed"
	if approvedCall(ctx, "tmp", args) {
		t.Fatal("post-approval input changed")
	}
	var out = credentialOutput{limit: 4}
	if n, err := out.Write([]byte("synthetic")); err != nil || n != 9 || out.Len() != 4 {
		t.Fatal("output limit")
	}
}
