package tool

import (
	"context"
	"fmt"
	"time"

	"github.com/yurika0211/luckyagent-tools/sandbox"
	utils "github.com/yurika0211/luckyagent-tools/textutil"
)

// Gateway is the unified tool execution entry point.
type Gateway struct {
	registry *Registry
	tracker  *UsageTracker
	sub      *SubscriptionManager
	router   *ToolRouter
}

func NewGateway(registry *Registry) *Gateway {
	return &Gateway{
		registry: registry,
		tracker:  NewUsageTracker(),
		sub:      NewSubscriptionManager(),
		router:   NewToolRouter(registry),
	}
}

func (g *Gateway) Execute(name string, args map[string]any, userID string) (*GatewayResult, error) {
	return g.ExecuteWithContext(name, args, userID, ExecutionContext{Context: context.Background(), UserID: userID})
}

// ExecuteWithContext is the request-aware gateway entry point. It preserves
// the legacy Execute behavior while allowing desktop tools to receive session,
// source, cancellation, and approval metadata.
func (g *Gateway) ExecuteWithContext(name string, args map[string]any, userID string, exec ExecutionContext) (*GatewayResult, error) {
	start := time.Now()
	if err := g.checkExecutable(name, userID); err != nil {
		return nil, err
	}

	if exec.Context == nil {
		exec.Context = context.Background()
	}
	if exec.UserID == "" {
		exec.UserID = userID
	}
	if err := g.requireSandboxForShellTool(name, exec, args); err != nil {
		return nil, err
	}
	result, execErr := g.registry.CallDetailedWithContext(name, args, exec)
	duration := time.Since(start)
	g.recordUsage(name, userID, duration, execErr == nil)

	return &GatewayResult{
		ToolName:     name,
		Output:       result.Output,
		Metadata:     result.Metadata,
		Observations: result.Observations,
		Duration:     duration,
		Success:      execErr == nil,
		Timestamp:    start,
	}, execErr
}

func (g *Gateway) ExecuteWithShellContext(name string, args map[string]any, userID string, sc *ShellContext) (*GatewayResult, error) {
	return g.ExecuteWithShellExecutionContext(name, args, userID, sc, ExecutionContext{Context: context.Background(), UserID: userID})
}

// ExecuteWithShellExecutionContext combines shell injection with request-aware
// context dispatch.
func (g *Gateway) ExecuteWithShellExecutionContext(name string, args map[string]any, userID string, sc *ShellContext, exec ExecutionContext) (*GatewayResult, error) {
	start := time.Now()
	if err := g.checkExecutable(name, userID); err != nil {
		return nil, err
	}

	if exec.Context == nil {
		exec.Context = context.Background()
	}
	if exec.UserID == "" {
		exec.UserID = userID
	}
	if err := g.requireSandboxForShellTool(name, exec, args); err != nil {
		return nil, err
	}
	result, execErr := g.registry.CallDetailedWithShellExecutionContext(name, args, sc, exec)
	duration := time.Since(start)
	g.recordUsage(name, userID, duration, execErr == nil)

	return &GatewayResult{
		ToolName:     name,
		Output:       result.Output,
		Metadata:     result.Metadata,
		Observations: result.Observations,
		Duration:     duration,
		Success:      execErr == nil,
		Timestamp:    start,
	}, execErr
}

func (g *Gateway) checkExecutable(name, userID string) error {
	t, ok := g.registry.Get(name)
	if !ok {
		return ErrToolNotFound{name: name}
	}
	if !t.Enabled {
		return ErrToolDisabled{name: name}
	}

	perm, err := g.registry.CheckPermission(name)
	if err != nil {
		return err
	}
	if perm == PermDeny {
		return ErrToolDenied{name: name}
	}
	canonicalName := t.Name

	if userID != "" && !g.sub.CanUse(userID, canonicalName) {
		return ErrQuotaExceeded{
			Tool:   canonicalName,
			UserID: userID,
			Reason: "subscription does not allow this tool",
		}
	}
	if userID != "" && !g.tracker.CheckQuota(userID, canonicalName) {
		return ErrQuotaExceeded{
			Tool:   canonicalName,
			UserID: userID,
			Reason: "usage quota exceeded",
		}
	}
	return nil
}

func (g *Gateway) recordUsage(name, userID string, duration time.Duration, success bool) {
	if userID == "" {
		return
	}
	name = g.canonicalToolName(name)
	g.tracker.Record(userID, name, duration, success)
	g.sub.RecordUsage(userID, name)
}

func (g *Gateway) canonicalToolName(name string) string {
	if g == nil || g.registry == nil {
		return name
	}
	if resolved, ok := g.registry.Get(name); ok && resolved != nil {
		return resolved.Name
	}
	return name
}

func (g *Gateway) Tracker() *UsageTracker {
	return g.tracker
}

func (g *Gateway) Subscriptions() *SubscriptionManager {
	return g.sub
}

func (g *Gateway) Router() *ToolRouter {
	return g.router
}

type GatewayResult struct {
	ToolName     string
	Output       string
	Metadata     map[string]any
	Observations []Observation
	Duration     time.Duration
	Success      bool
	Timestamp    time.Time
}

func (r *GatewayResult) Format() string {
	status := "✅"
	if !r.Success {
		status = "❌"
	}
	return fmt.Sprintf("%s [%s] %s (%v)", status, r.ToolName, utils.Truncate(r.Output, 100), r.Duration)
}

type ErrQuotaExceeded struct {
	Tool   string
	UserID string
	Reason string
}

func (e ErrQuotaExceeded) Error() string {
	return fmt.Sprintf("quota exceeded for tool %s (user: %s): %s", e.Tool, e.UserID, e.Reason)
}

// hostProcessTools start a process on the operator's machine. A nil snapshot
// used to fall through to exec.Command, so a caller that lost its snapshot
// silently ran on the host. Dev mode still works: it arrives as an explicit
// dev snapshot built from a persisted, authorised mode. File, memory, and
// network tools that do not start a process are not in this list.
func hostProcessTool(name string) bool {
	switch name {
	case "terminal", "opencli", "document_read", "web_search", "request_credential":
		return true
	default:
		return false
	}
}

// requireSandboxForShellTool refuses a host-process tool that arrived without
// a snapshot.
func (g *Gateway) requireSandboxForShellTool(name string, exec ExecutionContext, args map[string]any) error {
	canonical := g.canonicalToolName(name)
	if exec.Sandbox == nil {
		if hostProcessTool(canonical) {
			return fmt.Errorf("%w: tool %s needs an authorized sandbox snapshot", sandbox.ErrModeNotAuthorized, canonical)
		}
		return nil
	}
	if !sandboxModeCanStartProcess(exec.Sandbox) {
		if hostProcessTool(canonical) {
			return fmt.Errorf("%w: tool %s snapshot mode is not authorized", sandbox.ErrModeNotAuthorized, canonical)
		}
	}
	return exec.Sandbox.ValidateToolArgs(canonical, args)
}
