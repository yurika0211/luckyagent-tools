package compact

import (
	"fmt"
	"strings"
	"testing"
)

func TestSliceCompactInputChunksRespectsTurnBoundaries(t *testing.T) {
	est := EstimatorFunc(func(text string) int { return (len(text) + 3) / 4 })
	var raw []Message
	for i := 0; i < 6; i++ {
		raw = append(raw,
			Message{Role: "user", Content: fmt.Sprintf("goal-%d %s", i, strings.Repeat("context ", 80))},
			Message{Role: "assistant", Content: fmt.Sprintf("answer-%d %s", i, strings.Repeat("result ", 80))},
			Message{Role: "tool", Name: "terminal", Content: strings.Repeat("go test output ", 40)},
		)
	}
	full := EstimateMessages(est, raw)
	maxChunk := full / 3
	if maxChunk < 100 {
		maxChunk = 100
	}
	chunks := SplitChunks(raw, est, maxChunk)
	if len(chunks) < 2 {
		t.Fatalf("expected multiple chunks for oversized input, got %d (full=%d max=%d)", len(chunks), full, maxChunk)
	}
	joined := 0
	for i, chunk := range chunks {
		if len(chunk) == 0 {
			t.Fatalf("chunk %d empty", i)
		}
		if chunk[0].Role != "user" && i > 0 {
			// first chunk may start mid-history only if raw had no leading user; ours always does
			if raw[0].Role == "user" && chunk[0].Role != "user" {
				t.Fatalf("chunk %d must start at user turn, got role=%s", i, chunk[0].Role)
			}
		}
		joined += len(chunk)
	}
	if joined != len(raw) {
		t.Fatalf("chunks must cover full input: joined=%d raw=%d", joined, len(raw))
	}
}

func TestSliceCompactInputChunksSingleWhenSmall(t *testing.T) {
	est := EstimatorFunc(func(text string) int { return (len(text) + 3) / 4 })
	raw := []Message{
		{Role: "user", Content: "short goal"},
		{Role: "assistant", Content: "short answer"},
	}
	chunks := SplitChunks(raw, est, 12000)
	if len(chunks) != 1 || len(chunks[0]) != 2 {
		t.Fatalf("expected one chunk, got %+v", chunks)
	}
}

func TestSelectInputCompressesDownToRetainedTurns(t *testing.T) {
	est := EstimatorFunc(func(text string) int { return (len(text) + 3) / 4 })
	var raw []Message
	for i := 0; i < 6; i++ {
		raw = append(raw,
			Message{Role: "user", Content: fmt.Sprintf("goal-%d", i)},
			Message{Role: "assistant", Content: fmt.Sprintf("answer-%d", i)},
		)
	}
	// Target comfortably exceeds the whole history, so the retained tail already
	// fits. The old positional rule picked the earliest fitting cut (index 0) and
	// compressed nothing. The fix floors the cut at the retained turns.
	target := EstimateMessages(est, raw) + 100
	input, tail := SelectInput(raw, est, 2, target)
	if len(input) != 8 {
		t.Fatalf("expected first 4 turns (8 messages) compacted, got %d", len(input))
	}
	if len(tail) != 4 {
		t.Fatalf("expected last 2 turns (4 messages) retained, got %d", len(tail))
	}
	if tail[0].Content != "goal-4" {
		t.Fatalf("retained tail must start at turn 4, got %q", tail[0].Content)
	}
}

func TestSelectInputAdvancesPastOversizedRetainedTurns(t *testing.T) {
	est := EstimatorFunc(func(text string) int { return (len(text) + 3) / 4 })
	raw := []Message{
		{Role: "user", Content: "small-0"},
		{Role: "assistant", Content: "a0"},
		{Role: "user", Content: "small-1"},
		{Role: "assistant", Content: "a1"},
		{Role: "user", Content: "huge-2"},
		{Role: "assistant", Content: strings.Repeat("big ", 500)},
		{Role: "user", Content: "small-3"},
		{Role: "assistant", Content: "a3"},
	}
	// Retain 3 turns, but a tight target forces the cut past the oversized turn 2.
	target := EstimateMessages(est, raw[6:]) + 10
	input, tail := SelectInput(raw, est, 3, target)
	if EstimateMessages(est, tail) > target {
		t.Fatalf("retained tail %d exceeds target %d", EstimateMessages(est, tail), target)
	}
	if len(input) == 0 {
		t.Fatalf("expected the oversized turn to be compacted, got empty input")
	}
}

func TestSelectInputCutsInsideOversizedRecentTurn(t *testing.T) {
	est := EstimatorFunc(func(text string) int { return (len(text) + 3) / 4 })
	// One recent turn bundles many tool results and alone exceeds the budget.
	// Turn-boundary retention could not fit it; the token budget cuts inside the
	// turn, dropping its oldest messages and keeping the newest within budget.
	raw := []Message{
		{Role: "user", Content: "old goal"},
		{Role: "assistant", Content: "old answer"},
		{Role: "user", Content: "current goal"},
	}
	for i := 0; i < 10; i++ {
		raw = append(raw, Message{Role: "tool", Name: "terminal", Content: fmt.Sprintf("result-%d %s", i, strings.Repeat("output ", 200))})
	}
	raw = append(raw, Message{Role: "assistant", Content: "final answer"})

	// Budget fits only the last couple of messages, far less than the last turn.
	target := EstimateMessages(est, raw[len(raw)-2:]) + 5
	input, tail := SelectInput(raw, est, 6, target)

	if EstimateMessages(est, tail) > target {
		t.Fatalf("retained tail %d exceeds budget %d", EstimateMessages(est, tail), target)
	}
	// The cut landed inside the final turn (which starts at index 2), so some of
	// that turn's own messages were compacted.
	if len(input) <= 2 {
		t.Fatalf("expected the cut inside the oversized turn, compacted only %d messages", len(input))
	}
	if tail[len(tail)-1].Content != "final answer" {
		t.Fatalf("newest message must be retained, got %q", tail[len(tail)-1].Content)
	}
}

func TestMergeCompactSummariesLocalKeepsLatestGoal(t *testing.T) {
	segs := []string{
		"### Segment 1/2\nCurrent user goal:\n- old goal about alpha.go\nCompleted work:\n- did alpha\nPending work:\n- more alpha\nKey files and functions:\n- alpha.go\nCommands and test results:\n- go test alpha passed\nUser constraints:\n- keep tests\nUncertain facts:\n- none\n",
		"### Segment 2/2\nCurrent user goal:\n- new goal about beta.go\nCompleted work:\n- did beta\nPending work:\n- more beta\nKey files and functions:\n- beta.go\nCommands and test results:\n- go test beta passed\nUser constraints:\n- keep tests\nUncertain facts:\n- check beta\n",
	}
	out := MergeLocal(segs, TextOptions{})
	if !strings.Contains(out, "new goal about beta.go") {
		t.Fatalf("expected latest goal, got:\n%s", out)
	}
	if !strings.Contains(out, "alpha.go") || !strings.Contains(out, "beta.go") {
		t.Fatalf("expected both file refs:\n%s", out)
	}
}
