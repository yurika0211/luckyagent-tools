package tool

import "strings"

// memoryRememberModes and memoryRecallModes are the only mode values the
// handlers accept. Schema enums are derived from these slices.
var (
	memoryRememberModes = []string{"append", "upsert_state", "supersede"}
	memoryRecallModes   = []string{"recent", "search"}
)

func memoryModeEnum() []string {
	out := make([]string, 0, len(memoryRememberModes)+len(memoryRecallModes))
	out = append(out, memoryRememberModes...)
	out = append(out, memoryRecallModes...)
	return out
}

func acceptedMemoryMode(modes []string, mode string) bool {
	for _, candidate := range modes {
		if strings.EqualFold(candidate, mode) {
			return true
		}
	}
	return false
}

// memoryHygieneOperations lists every operation the memory_hygiene handler accepts,
// aliases included, with the canonical operation each one runs. HandleHygiene
// dispatches through it and the memory tool's operation enum is derived from it,
// so the schema cannot drift from what is accepted.
var memoryHygieneOperations = []struct{ name, canonical string }{
	{"audit", "audit"},
	{"scan", "audit"},
	{"dry_run", "audit"},
	{"dry-run", "audit"},
	{"quarantine", "quarantine"},
	{"archive", "quarantine"},
	{"delete", "delete"},
	{"purge", "delete"},
	{"restore", "restore"},
}

// canonicalHygieneOperation maps an accepted operation or alias to its canonical name.
func canonicalHygieneOperation(name string) (string, bool) {
	for _, op := range memoryHygieneOperations {
		if op.name == name {
			return op.canonical, true
		}
	}
	return "", false
}

func memoryHygieneOperationEnum() []string {
	out := make([]string, 0, len(memoryHygieneOperations))
	for _, op := range memoryHygieneOperations {
		out = append(out, op.name)
	}
	return out
}

// memoryHygieneOperationDescription names the canonical operations first, then the
// aliases, so the model sees every accepted value.
func memoryHygieneOperationDescription() string {
	var canonical, aliases []string
	for _, op := range memoryHygieneOperations {
		if op.name == op.canonical {
			canonical = append(canonical, op.name)
		} else {
			aliases = append(aliases, op.name+" (="+op.canonical+")")
		}
	}
	return "For action=hygiene: " + strings.Join(canonical, ", ") + ". Also accepted: " + strings.Join(aliases, ", ") + ". Defaults to audit."
}
