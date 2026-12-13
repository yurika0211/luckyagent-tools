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
