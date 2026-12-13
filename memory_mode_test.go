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

func TestSupersedeOutsideWriteScopeNamesUpsertState(t *testing.T) {
	svc := NewMemoryToolService(&modeMemoryBackend{rememberErr: errors.New("superseded memory is unavailable in the write scope")})
	_, err := svc.HandleRemember(map[string]any{
		"content":    "updated fact",
		"mode":       "supersede",
		"supersedes": []string{"missing"},
	})
	if err == nil || !strings.Contains(err.Error(), "outside the current write scope") || !strings.Contains(err.Error(), "mode=upsert_state") {
		t.Fatalf("error = %v", err)
	}
	backend := &modeMemoryBackend{rememberErr: errors.New("disk unavailable")}
	_, err = NewMemoryToolService(backend).HandleRemember(map[string]any{"content": "fact", "mode": "append"})
	if err == nil || err.Error() != "disk unavailable" || backend.calls != 1 {
		t.Fatalf("error = %v calls=%d", err, backend.calls)
	}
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
