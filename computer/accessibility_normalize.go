package computer

import (
	"sort"
	"strings"
)

// Unified component-tree contract (#621).
//
// Every platform backend (Linux AT-SPI, Windows UIA, macOS AX) reports a tree
// in its own vocabulary. normalizeTree rewrites that tree into one cross-platform
// shape so an agent can act on a Linux button exactly as it acts on a Windows or
// macOS button: the same Role strings, the same Actions names, and a tree with
// the decorative/invisible clutter already removed.

// Canonical roles. A node whose native role maps to none of these keeps a
// best-effort snake_case form of its raw role, but these eight are the ones the
// contract guarantees and that validateElement/agents can rely on.
const (
	RoleButton    = "button"
	RoleTextField = "text_field"
	RoleCheckBox  = "check_box"
	RoleMenuItem  = "menu_item"
	RoleTab       = "tab"
	RoleLink      = "link"
	RoleListItem  = "list_item"
	RoleWindow    = "window"
)

// Canonical node actions. Backends map their native action/pattern names onto
// these; unrecognized native actions are dropped so the set stays uniform. The
// invoke/set_text/focus strings deliberately match the ActionKind wire names so
// an element action maps straight onto a Manager action.
const (
	nodeActionInvoke         = "invoke"           // click / press / activate / InvokePattern / AXPress
	nodeActionSetText        = "set_text"         // EditableText / ValuePattern.SetValue / kAXValue
	nodeActionToggle         = "toggle"           // TogglePattern / toggle
	nodeActionSelect         = "select"           // SelectionItemPattern / select
	nodeActionExpand         = "expand"           // ExpandCollapsePattern / expand or collapse
	nodeActionFocus          = "focus"            // grab focus
	nodeActionScrollIntoView = "scroll_into_view" // ScrollItemPattern / scroll
)

// roleAliases maps a lowercased, de-prefixed native role to a canonical role.
// Keys cover AT-SPI, Windows UIA ControlType, and macOS AX role names.
var roleAliases = map[string]string{
	// button
	"push button":   RoleButton,
	"toggle button": RoleButton,
	"button":        RoleButton,
	// text entry
	"text":          RoleTextField,
	"entry":         RoleTextField,
	"password text": RoleTextField,
	"edit":          RoleTextField,
	"textfield":     RoleTextField,
	"textarea":      RoleTextField,
	"text area":     RoleTextField,
	"document":      RoleTextField,
	// check box
	"check box":       RoleCheckBox,
	"checkbox":        RoleCheckBox,
	"check menu item": RoleCheckBox,
	"radio button":    RoleCheckBox,
	"radiobutton":     RoleCheckBox,
	"radio menu item": RoleCheckBox,
	// menu item
	"menu item": RoleMenuItem,
	"menuitem":  RoleMenuItem,
	// tab
	"page tab": RoleTab,
	"tabitem":  RoleTab,
	"tab item": RoleTab,
	"tab":      RoleTab,
	// link
	"link":      RoleLink,
	"hyperlink": RoleLink,
	// list item
	"list item": RoleListItem,
	"listitem":  RoleListItem,
	"row":       RoleListItem,
	"cell":      RoleListItem,
	"treeitem":  RoleListItem,
	"tree item": RoleListItem,
	// window
	"frame":  RoleWindow,
	"window": RoleWindow,
	"dialog": RoleWindow,
}

// decorativeRoles never carry an actionable control; they are dropped even when
// visible so the tree stays small and agent-relevant.
var decorativeRoles = map[string]bool{
	"separator":        true,
	"filler":           true,
	"scroll bar":       true,
	"scrollbar":        true,
	"tool tip":         true,
	"tooltip":          true,
	"redundant object": true,
	"unknown":          true,
}

// actionAliases maps a native action/pattern name to a canonical action.
var actionAliases = map[string]string{
	"click":              nodeActionInvoke,
	"press":              nodeActionInvoke,
	"activate":           nodeActionInvoke,
	"invoke":             nodeActionInvoke,
	"axpress":            nodeActionInvoke,
	"jump":               nodeActionInvoke,
	"open":               nodeActionInvoke,
	"set_text":           nodeActionSetText,
	"settext":            nodeActionSetText,
	"setvalue":           nodeActionSetText,
	"toggle":             nodeActionToggle,
	"check":              nodeActionToggle,
	"uncheck":            nodeActionToggle,
	"select":             nodeActionSelect,
	"selectitem":         nodeActionSelect,
	"expand":             nodeActionExpand,
	"collapse":           nodeActionExpand,
	"expand or collapse": nodeActionExpand,
	"expandcollapse":     nodeActionExpand,
	"focus":              nodeActionFocus,
	"grabfocus":          nodeActionFocus,
	"grab focus":         nodeActionFocus,
	"scroll":             nodeActionScrollIntoView,
	"scrollto":           nodeActionScrollIntoView,
	"scrollitem":         nodeActionScrollIntoView,
}

// rolePrefixes are stripped before alias lookup so "AXButton" and "button" match
// the same entry.
var rolePrefixes = []string{"ax", "uia_", "role_system_", "atk_role_"}

// normalizeRole returns the canonical role for a native role string, or a
// best-effort snake_case fallback for roles outside the guaranteed set.
func normalizeRole(raw string) string {
	key := strings.ToLower(strings.TrimSpace(raw))
	for _, p := range rolePrefixes {
		key = strings.TrimPrefix(key, p)
	}
	key = strings.TrimSpace(key)
	if canonical, ok := roleAliases[key]; ok {
		return canonical
	}
	// Fallback: snake_case the raw role so callers still get a stable string.
	key = strings.ReplaceAll(key, " ", "_")
	key = strings.ReplaceAll(key, "-", "_")
	if key == "" {
		return "unknown"
	}
	return key
}

// normalizeActions maps native actions onto the canonical set, then injects the
// capability-implied actions (set_text when Editable, focus when Focusable) and
// returns a deduplicated, stably ordered slice.
func normalizeActions(raw []string, editable, focusable bool) []string {
	seen := map[string]bool{}
	for _, a := range raw {
		key := strings.ToLower(strings.TrimSpace(a))
		key = strings.ReplaceAll(key, "pattern", "")
		key = strings.TrimSpace(key)
		if canonical, ok := actionAliases[key]; ok {
			seen[canonical] = true
		}
	}
	if editable {
		seen[nodeActionSetText] = true
	}
	if focusable {
		seen[nodeActionFocus] = true
	}
	out := make([]string, 0, len(seen))
	for a := range seen {
		out = append(out, a)
	}
	sort.Strings(out)
	return out
}

// keepNode reports whether a node survives filtering: it must be enabled-or-named,
// have a non-decorative role, and occupy a non-zero on-screen rectangle. Named
// static text is kept (it labels nearby controls); anonymous decorations are not.
func keepNode(n AccessibilityNode) bool {
	rawRole := strings.ToLower(strings.TrimSpace(n.Role))
	for _, p := range rolePrefixes {
		rawRole = strings.TrimPrefix(rawRole, p)
	}
	rawRole = strings.TrimSpace(rawRole)
	if decorativeRoles[rawRole] {
		return false
	}
	interactive := n.Editable || n.Focusable || len(n.Actions) > 0
	// Zero-size nodes are off-screen clutter, unless they are still actionable via
	// a native accessibility action (an element with no geometry can be driven by
	// set_text/invoke even though it has no bounds-center to click).
	if (n.Bounds.Width <= 0 || n.Bounds.Height <= 0) && !interactive {
		return false
	}
	// Anonymous, non-interactive image/icon/label nodes are visual chrome.
	if n.Name == "" && len(n.Actions) == 0 && !n.Focusable && !n.Editable {
		switch rawRole {
		case "image", "icon", "label", "panel", "section", "group", "pane", "static text", "statictext":
			return false
		}
	}
	return true
}

// normalizeTree applies the unified contract to a backend tree: it canonicalizes
// each surviving node's Role and Actions, drops invisible/zero-size/decorative
// nodes, re-parents the children of dropped nodes onto their nearest surviving
// ancestor (so the forest stays connected), and preserves the incoming Truncated
// flag. The returned tree is a new value; the input is not mutated.
func normalizeTree(tree AccessibilityTree) AccessibilityTree {
	byID := make(map[string]AccessibilityNode, len(tree.Nodes))
	for _, n := range tree.Nodes {
		byID[n.ID] = n
	}
	// nearestKeptParent walks up the original parent chain until it finds a node
	// that will be kept, so a dropped container does not orphan its children.
	kept := make(map[string]bool, len(tree.Nodes))
	for _, n := range tree.Nodes {
		kept[n.ID] = keepNode(n)
	}
	nearestKeptParent := func(start string) string {
		seen := map[string]bool{}
		id := start
		for id != "" && !seen[id] {
			seen[id] = true
			parent, ok := byID[id]
			if !ok {
				return ""
			}
			pid := parent.ParentID
			if pid == "" {
				return ""
			}
			if kept[pid] {
				return pid
			}
			id = pid
		}
		return ""
	}

	out := AccessibilityTree{Window: tree.Window, Truncated: tree.Truncated}
	out.Nodes = make([]AccessibilityNode, 0, len(tree.Nodes))
	for _, n := range tree.Nodes {
		if !kept[n.ID] {
			continue
		}
		node := n
		node.Role = normalizeRole(n.Role)
		node.Actions = normalizeActions(n.Actions, n.Editable, n.Focusable)
		if node.ParentID != "" && !kept[node.ParentID] {
			node.ParentID = nearestKeptParent(n.ID)
		}
		out.Nodes = append(out.Nodes, node)
	}
	return out
}
