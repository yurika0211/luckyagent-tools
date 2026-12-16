package computer

import (
	"context"
	"errors"
	"testing"
)

// a11yFallbackBackend fails any native element action (ElementID set) but records
// and succeeds coordinate actions, so a test can prove the Manager degrades an
// element action to a bounds-center click (#621).
type a11yFallbackBackend struct {
	fakeBackend
	tree AccessibilityTree
}

func (b *a11yFallbackBackend) Accessibility(context.Context, Target) (AccessibilityTree, error) {
	return b.tree, nil
}

func (b *a11yFallbackBackend) Perform(ctx context.Context, action Action) error {
	if action.ElementID != "" {
		return errors.New("native element action unsupported")
	}
	b.mu.Lock()
	b.performs = append(b.performs, action)
	b.mu.Unlock()
	return nil
}

func TestBoundsFallbackActions(t *testing.T) {
	tree := &AccessibilityTree{Nodes: []AccessibilityNode{
		{ID: "btn", Role: RoleButton, Bounds: Rect{100, 200, 40, 20}, Enabled: true},
	}}
	// invoke -> single click at center (120, 210).
	got, ok := boundsFallbackActions(Action{Kind: ActionInvoke, ElementID: "btn"}, tree)
	if !ok || len(got) != 1 || got[0].Kind != ActionClick || got[0].X != 120 || got[0].Y != 210 {
		t.Fatalf("invoke fallback = %+v ok=%v, want one click at (120,210)", got, ok)
	}
	// set_text -> focusing click then type.
	got, ok = boundsFallbackActions(Action{Kind: ActionSetText, ElementID: "btn", Text: "hi"}, tree)
	if !ok || len(got) != 2 || got[0].Kind != ActionClick || got[1].Kind != ActionTypeText || got[1].Text != "hi" {
		t.Fatalf("set_text fallback = %+v ok=%v, want click+type", got, ok)
	}
	// No element id, or unknown id, or zero bounds -> no fallback.
	if _, ok := boundsFallbackActions(Action{Kind: ActionInvoke}, tree); ok {
		t.Error("no element id should not produce a fallback")
	}
	if _, ok := boundsFallbackActions(Action{Kind: ActionInvoke, ElementID: "missing"}, tree); ok {
		t.Error("unknown element id should not produce a fallback")
	}
}

func TestManagerBoundsFallbackOnNativeFailure(t *testing.T) {
	b := &a11yFallbackBackend{tree: AccessibilityTree{
		Window: "App",
		Nodes: []AccessibilityNode{
			{ID: "btn", Name: "OK", Role: "push button", Bounds: Rect{100, 200, 40, 20}, Actions: []string{"click"}, Focusable: true, Enabled: true},
		},
	}}
	m := newTestManager(t, b)
	ctx := context.Background()

	obs, err := m.Observe(ctx, "s", ObserveRequest{Format: "both"})
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	obs, err = m.Step(ctx, "s", Action{Kind: ActionInvoke, FrameID: obs.FrameID, ElementID: "btn"})
	if err != nil {
		t.Fatalf("step: %v", err)
	}
	if len(obs.ActionResults) != 1 || !obs.ActionResults[0].FellBackToCoordinates {
		t.Fatalf("expected FellBackToCoordinates, got %+v", obs.ActionResults)
	}
	// The backend should have received exactly one coordinate click at the node's
	// bounds center (120, 210) — the element Perform failed and was not recorded.
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.performs) != 1 || b.performs[0].Kind != ActionClick || b.performs[0].X != 120 || b.performs[0].Y != 210 {
		t.Fatalf("recorded performs = %+v, want one click at (120,210)", b.performs)
	}
}
