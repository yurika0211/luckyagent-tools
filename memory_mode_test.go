package tool

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-tools/memory"
)

func TestMemoryModeSchemaMatchesAcceptedModes(t *testing.T) {
	tool := MemoryTool(nil, nil, nil, nil)
	assertModeEnum(t, tool.Parameters["mode"], memoryModeEnum())
	assertModeEnum(t, RememberTool(nil).Parameters["mode"], memoryRememberModes)
	assertModeEnum(t, RecallTool(nil).Parameters["mode"], memoryRecallModes)
	for _, mode := range memoryRememberModes {
		if !strings.Contains(tool.Parameters["mode"].Description, mode) || !strings.Contains(RememberTool(nil).Parameters["mode"].Description, mode) {
			t.Fatalf("remember mode %q missing from description", mode)
		}
	}
	for _, mode := range memoryRecallModes {
		if !strings.Contains(tool.Parameters["mode"].Description, mode) || !strings.Contains(RecallTool(nil).Parameters["mode"].Description, mode) {
			t.Fatalf("recall mode %q missing from description", mode)
		}
	}
}

func TestRememberRejectsModesOutsideTheSharedList(t *testing.T) {
	svc := NewMemoryToolService(&modeMemoryBackend{})
	_, err := svc.HandleRemember(map[string]any{"content": "fact", "mode": "recent"})
	if err == nil || !strings.Contains(err.Error(), strings.Join(memoryRememberModes, ", ")) {
		t.Fatalf("error = %v", err)
	}
	_, err = svc.HandleRecall(map[string]any{"mode": "append"})
	if err == nil || !strings.Contains(err.Error(), strings.Join(memoryRecallModes, ", ")) {
		t.Fatalf("error = %v", err)
	}
}

func TestSupersedeErrorHintDoesNotClaimOneCause(t *testing.T) {
	backendErr := errors.New("superseded memory is unavailable in the write scope")
	svc := NewMemoryToolService(&modeMemoryBackend{rememberErr: backendErr})
	_, err := svc.HandleRemember(map[string]any{
		"content":    "updated fact",
		"mode":       "supersede",
		"supersedes": []string{"missing"},
	})
	if err == nil || !errors.Is(err, backendErr) {
		t.Fatalf("backend error must stay wrapped: %v", err)
	}
	msg := err.Error()
	// The backend reports a missing id and an out-of-scope id identically, so the
	// hint must not assert either one.
	for _, want := range []string{"does not exist", "outside the current write scope", "mode=upsert_state", "state_key", "remove supersedes", "changing mode alone still fails"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("hint lacks %q: %v", want, err)
		}
	}
	if strings.Contains(msg, "that memory is outside") {
		t.Fatalf("hint claims a single cause: %v", err)
	}
}

func TestSupersedeErrorHintWhenOnlyModeWasChanged(t *testing.T) {
	// Following the hint but keeping supersedes still fails in the backend, and the
	// message has to say why.
	svc := NewMemoryToolService(&modeMemoryBackend{rememberErr: errors.New("superseded memory is unavailable in the write scope")})
	_, err := svc.HandleRemember(map[string]any{
		"content":    "updated fact",
		"mode":       "upsert_state",
		"state_key":  "owner",
		"supersedes": []string{"missing"},
	})
	if err == nil || !strings.Contains(err.Error(), "validated in every mode") || !strings.Contains(err.Error(), "remove it") {
		t.Fatalf("error = %v", err)
	}
}

func TestUnrelatedRememberErrorsAreNotAnnotated(t *testing.T) {
	backend := &modeMemoryBackend{rememberErr: errors.New("disk unavailable")}
	_, err := NewMemoryToolService(backend).HandleRemember(map[string]any{"content": "fact", "mode": "append"})
	if err == nil || err.Error() != "disk unavailable" || backend.calls != 1 {
		t.Fatalf("error = %v calls=%d", err, backend.calls)
	}
	// Without supersedes the scope error has nothing to do with this hint.
	scope := errors.New("superseded memory is unavailable in the write scope")
	_, err = NewMemoryToolService(&modeMemoryBackend{rememberErr: scope}).HandleRemember(map[string]any{"content": "fact", "mode": "append"})
	if err != scope {
		t.Fatalf("error = %v", err)
	}
	// Even for supersede-mode with supersedes, a different failure passes through.
	_, err = NewMemoryToolService(&modeMemoryBackend{rememberErr: errors.New("disk unavailable")}).HandleRemember(map[string]any{
		"content": "fact", "mode": "supersede", "supersedes": []string{"a"},
	})
	if err == nil || err.Error() != "disk unavailable" {
		t.Fatalf("error = %v", err)
	}
}

// The operation enum is derived from the table HandleHygiene dispatches through. These
// tests keep the two in step: every enum value must run, and nothing outside it may.
func TestMemoryOperationEnumMatchesAcceptedHygieneOperations(t *testing.T) {
	param := MemoryTool(nil, nil, nil, nil).Parameters["operation"]
	enum, _ := param.Schema["enum"].([]string)
	if len(enum) == 0 {
		t.Fatal("operation has no enum")
	}
	// The aliases the handler has always accepted must be in the schema.
	for _, alias := range []string{"audit", "scan", "dry_run", "dry-run", "quarantine", "archive", "delete", "purge", "restore"} {
		if !containsString(enum, alias) {
			t.Errorf("accepted operation %q missing from enum %v", alias, enum)
		}
		if !strings.Contains(param.Description, alias) {
			t.Errorf("accepted operation %q missing from description %q", alias, param.Description)
		}
	}
	svc := NewMemoryToolService(&modeMemoryBackend{})
	for _, op := range enum {
		_, err := svc.HandleHygiene(map[string]any{"action": op, "dry_run": true, "confirm_delete": true})
		if err != nil {
			t.Errorf("enum value %q is rejected by the handler: %v", op, err)
		}
		// Through the memory tool entry point, with action=hygiene and the operation field.
		tool := MemoryTool(nil, svc.HandleHygiene, nil, nil)
		if _, err := tool.Handler(map[string]any{"action": "hygiene", "operation": op, "dry_run": true, "confirm_delete": true}); err != nil {
			t.Errorf("memory tool rejects operation %q: %v", op, err)
		}
	}
	for _, bogus := range []string{"nuke", "remove", "clean", "scan_all"} {
		if containsString(enum, bogus) {
			t.Errorf("%q should not be in the enum", bogus)
		}
		_, err := svc.HandleHygiene(map[string]any{"action": bogus, "dry_run": true, "confirm_delete": true})
		if err == nil || !strings.Contains(err.Error(), "invalid memory_hygiene action") {
			t.Errorf("handler accepted %q outside the enum: %v", bogus, err)
		}
	}
}

func TestHygieneAliasesRunTheirCanonicalOperation(t *testing.T) {
	for alias, canonical := range map[string]string{
		"scan": "audit", "dry_run": "audit", "dry-run": "audit", "archive": "quarantine", "purge": "delete",
	} {
		backend := &modeMemoryBackend{}
		out, err := NewMemoryToolService(backend).HandleHygiene(map[string]any{"action": alias, "dry_run": true, "confirm_delete": true})
		if err != nil {
			t.Fatalf("%s: %v", alias, err)
		}
		if got, _ := canonicalHygieneOperation(alias); got != canonical {
			t.Fatalf("%s canonical = %q, want %q", alias, got, canonical)
		}
		if canonical != "audit" && !strings.Contains(out, canonical) {
			t.Fatalf("%s did not run %s: %s", alias, canonical, out)
		}
	}
}

func containsString(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

func assertModeEnum(t *testing.T, param Param, want []string) {
	t.Helper()
	got, _ := param.Schema["enum"].([]string)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("enum = %v, want %v", got, want)
	}
}

type modeMemoryBackend struct {
	calls       int
	rememberErr error
}

func (b *modeMemoryBackend) Recall(context.Context, memory.RecallRequest) ([]memory.SearchResult, error) {
	return nil, nil
}
func (b *modeMemoryBackend) Remember(context.Context, memory.RememberRequest) (memory.RememberResult, error) {
	b.calls++
	return memory.RememberResult{}, b.rememberErr
}
func (b *modeMemoryBackend) AnalyzeMemoryContent(string) []memory.HygieneIssue { return nil }
func (b *modeMemoryBackend) AuditHygiene(memory.HygieneOptions) memory.HygieneReport {
	return memory.HygieneReport{}
}
func (b *modeMemoryBackend) QuarantineDirty(memory.HygieneOptions) (memory.HygieneReport, error) {
	return memory.HygieneReport{}, nil
}
func (b *modeMemoryBackend) DeleteDirty(memory.HygieneOptions) (memory.HygieneReport, error) {
	return memory.HygieneReport{}, nil
}
func (b *modeMemoryBackend) RestoreHygiene(memory.HygieneOptions) (memory.HygieneReport, error) {
	return memory.HygieneReport{}, nil
}
func (b *modeMemoryBackend) Recent(int) []memory.Entry { return nil }
func (b *modeMemoryBackend) Source() memory.SourceInfo {
	return memory.SourceInfo{Location: "test"}
}
func (b *modeMemoryBackend) BuildSearchTrace(string, string, string, memory.SearchOptions, []memory.SearchResult, time.Duration) memory.SearchTrace {
	return memory.SearchTrace{}
}
