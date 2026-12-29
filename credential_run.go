package tool

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"sync/atomic"
	"time"
)

// BeginCredentialRun is called by the host, never from model-controlled IDs.
// Each invocation, including durable replay, has a new non-serializable identity.
type credentialRunKey struct{}
type credentialRun struct{ lifetime context.Context }

func BeginCredentialRun(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	return context.WithValue(ctx, credentialRunKey{}, &credentialRun{ctx}), cancel
}

var errGrant = errors.New("temporary credential grant unavailable for this run")

type credentialGrant struct {
	template     string
	run          *credentialRun
	source, user string
	used         atomic.Bool
}

func currentRun(ctx context.Context) *credentialRun {
	if ctx == nil || ctx.Err() != nil {
		return nil
	}
	run, _ := ctx.Value(credentialRunKey{}).(*credentialRun)
	if run == nil || run.lifetime.Err() != nil {
		return nil
	}
	return run
}
func (g *credentialGrant) claim(exec ExecutionContext, expires time.Time, args map[string]any, params map[string]Param) error {
	if g.run == nil || currentRun(exec.Context) != g.run || exec.Source != g.source || exec.UserID != g.user || !time.Now().Before(expires) {
		return errGrant
	}
	for k, v := range args {
		switch k {
		case "_cwd", "_env", "_sandbox_mode":
			continue
		}
		p, ok := params[k]
		if !ok || !validGrantParam(v, p.Type) {
			return errGrant
		}
	}
	for k, p := range params {
		if p.Required && args[k] == nil {
			return errGrant
		}
	}
	if !g.used.CompareAndSwap(false, true) {
		return errGrant
	}
	return nil
}
func validGrantParam(v any, kind string) bool {
	switch x := v.(type) {
	case string:
		return kind == "string"
	case bool:
		return kind == "boolean"
	case int, int64:
		return kind == "integer" || kind == "number"
	case float64:
		return !math.IsNaN(x) && !math.IsInf(x, 0) && (kind == "number" || kind == "integer" && math.Trunc(x) == x)
	case []any:
		return kind == "array"
	case map[string]any:
		return kind == "object"
	}
	return false
}

// StableTemplate records exact factory constraints independently of a random
// tool name. The raw command, headers and request templates are never stored
// in approval rules.
func StableTemplate(args map[string]any) string {
	data, err := json.Marshal(args)
	if err != nil {
		return ""
	}
	d := sha256.Sum256(data)
	return hex.EncodeToString(d[:])
}

type credentialCallKey struct{}
type credentialCall struct{ name, digest string }

// PinCredentialArguments fixes the host's approved input before pre-tool hooks.
// Only host metadata added by the gateway is excluded from the comparison.
func PinCredentialArguments(ctx context.Context, name string, args map[string]any) context.Context {
	return context.WithValue(ctx, credentialCallKey{}, credentialCall{name, publicCallDigest(args)})
}
func publicCallDigest(args map[string]any) string {
	clean := map[string]any{}
	for k, v := range args {
		switch k {
		case "_cwd", "_env", "_sandbox_mode":
			continue
		}
		clean[k] = v
	}
	return StableTemplate(clean)
}
func approvedCall(ctx context.Context, name string, args map[string]any) bool {
	if ctx == nil || ctx.Err() != nil {
		return false
	}
	p, ok := ctx.Value(credentialCallKey{}).(credentialCall)
	return !ok || p.name == name && p.digest != "" && p.digest == publicCallDigest(args)
}
