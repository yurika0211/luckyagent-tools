package tool

import (
	"context"
	"sync"
)

// Scope is attached to an individual executor invocation, not a reusable
// session ID. A short-lived tool call can finish before its shell does.
type delegateShellKey struct{}
type delegateShellScope struct {
	ctx     context.Context
	mu      sync.Mutex
	closed  bool
	workers sync.WaitGroup
}

func (scope *delegateShellScope) trackLocked(task *shellBackgroundTask) {
	scope.workers.Add(1)
	go func() {
		defer scope.workers.Done()
		select {
		case <-scope.ctx.Done():
			killTaskInternal(task)
		case <-task.done:
		}
	}()
}

func (scope *delegateShellScope) join() {
	scope.mu.Lock()
	scope.closed = true
	scope.mu.Unlock()
	scope.workers.Wait()
}

func (dm *DelegateManager) SetAgentExecutorWithOptions(fn AgentExecutorWithOptionsFunc) {
	if fn == nil {
		dm.DelegateManager.SetAgentExecutorWithOptions(nil)
		return
	}
	dm.DelegateManager.SetAgentExecutorWithOptions(func(ctx context.Context, description, input string, opts AgentExecutorOptions) (string, error) {
		scope := &delegateShellScope{ctx: ctx}
		defer scope.join()
		return fn(context.WithValue(ctx, delegateShellKey{}, scope), description, input, opts)
	})
}

func (dm *DelegateManager) SetAgentExecutor(fn AgentExecutorFunc) {
	if fn == nil {
		dm.DelegateManager.SetAgentExecutor(nil)
		return
	}
	dm.SetAgentExecutorWithOptions(func(ctx context.Context, description, input string, _ AgentExecutorOptions) (string, error) {
		return fn(ctx, description, input)
	})
}
