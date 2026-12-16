package computer

import (
	"reflect"
	"testing"
)

func TestNormalizeRoleAcrossPlatforms(t *testing.T) {
	cases := map[string]string{
		// AT-SPI (Linux)
		"push button":   RoleButton,
		"entry":         RoleTextField,
		"password text": RoleTextField,
		"check box":     RoleCheckBox,
		"page tab":      RoleTab,
		"list item":     RoleListItem,
		"frame":         RoleWindow,
		// Windows UIA ControlType
		"Button":    RoleButton,
		"Edit":      RoleTextField,
		"CheckBox":  RoleCheckBox,
		"TabItem":   RoleTab,
		"Hyperlink": RoleLink,
		"ListItem":  RoleListItem,
		"Window":    RoleWindow,
		// macOS AX
		"AXButton":    RoleButton,
		"AXTextField": RoleTextField,
		"AXTextArea":  RoleTextField,
		"AXCheckBox":  RoleCheckBox,
		"AXMenuItem":  RoleMenuItem,
		"AXLink":      RoleLink,
		"AXRow":       RoleListItem,
		"AXWindow":    RoleWindow,
	}
	for raw, want := range cases {
		if got := normalizeRole(raw); got != want {
			t.Errorf("normalizeRole(%q) = %q, want %q", raw, got, want)
		}
	}
	// Unknown roles get a stable snake_case fallback, never dropped silently.
	if got := normalizeRole("Split Button"); got != "split_button" {
		t.Errorf("fallback = %q, want split_button", got)
	}
	if got := normalizeRole(""); got != "unknown" {
		t.Errorf("empty role = %q, want unknown", got)
	}
}

func TestNormalizeActionsCanonicalAndInjected(t *testing.T) {
	// Native names (any platform casing) collapse to the canonical set; editable
	// and focusable inject set_text/focus; the result is deduped and sorted.
	got := normalizeActions([]string{"Press", "InvokePattern", "ExpandCollapse", "wiggle"}, true, true)
	want := []string{"expand", "focus", "invoke", "set_text"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("normalizeActions = %v, want %v", got, want)
	}
	// No capabilities, unrecognized action only -> empty set, not the junk name.
	if got := normalizeActions([]string{"wiggle"}, false, false); len(got) != 0 {
		t.Fatalf("unrecognized action should be dropped, got %v", got)
	}
}

func TestNormalizeTreeFiltersAndReparents(t *testing.T) {
	// root(window) > panel(decorative, dropped) > button(kept)
	//                         \> separator(dropped)
	//               > icon(anonymous, dropped)
	in := AccessibilityTree{
		Window:    "App",
		Truncated: true,
		Nodes: []AccessibilityNode{
			{ID: "root", Role: "frame", Bounds: Rect{0, 0, 800, 600}, Enabled: true},
			{ID: "panel", ParentID: "root", Role: "filler", Bounds: Rect{0, 0, 800, 40}, Enabled: true},
			{ID: "btn", ParentID: "panel", Name: "OK", Role: "push button", Bounds: Rect{10, 10, 60, 20}, Actions: []string{"click"}, Focusable: true, Enabled: true},
			{ID: "sep", ParentID: "panel", Role: "separator", Bounds: Rect{0, 30, 800, 1}, Enabled: true},
			{ID: "icon", ParentID: "root", Role: "image", Bounds: Rect{0, 0, 16, 16}, Enabled: true},
			{ID: "zero", ParentID: "root", Name: "ghost", Role: "push button", Bounds: Rect{0, 0, 0, 0}, Enabled: true},
		},
	}
	out := normalizeTree(in)

	if !out.Truncated {
		t.Error("Truncated flag must be preserved")
	}
	ids := map[string]AccessibilityNode{}
	for _, n := range out.Nodes {
		ids[n.ID] = n
	}
	if len(ids) != 2 {
		t.Fatalf("kept nodes = %d (%v), want root+btn", len(ids), ids)
	}
	if _, ok := ids["panel"]; ok {
		t.Error("decorative filler must be dropped")
	}
	if _, ok := ids["sep"]; ok {
		t.Error("separator must be dropped")
	}
	if _, ok := ids["icon"]; ok {
		t.Error("anonymous icon must be dropped")
	}
	if _, ok := ids["zero"]; ok {
		t.Error("zero-size node must be dropped")
	}
	btn, ok := ids["btn"]
	if !ok {
		t.Fatal("button must survive")
	}
	// Its dropped panel parent re-parents onto the nearest surviving ancestor.
	if btn.ParentID != "root" {
		t.Errorf("btn.ParentID = %q, want root (reparented past dropped panel)", btn.ParentID)
	}
	if btn.Role != RoleButton {
		t.Errorf("btn.Role = %q, want %q", btn.Role, RoleButton)
	}
	// click -> invoke, focusable -> focus.
	if !reflect.DeepEqual(btn.Actions, []string{"focus", "invoke"}) {
		t.Errorf("btn.Actions = %v, want [focus invoke]", btn.Actions)
	}
}

func TestNormalizeTreeDoesNotMutateInput(t *testing.T) {
	in := AccessibilityTree{Nodes: []AccessibilityNode{
		{ID: "b", Role: "push button", Bounds: Rect{0, 0, 10, 10}, Actions: []string{"click"}, Enabled: true},
	}}
	_ = normalizeTree(in)
	if in.Nodes[0].Role != "push button" {
		t.Errorf("input mutated: role became %q", in.Nodes[0].Role)
	}
}
