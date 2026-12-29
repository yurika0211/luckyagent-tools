package tool

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
)

// A trusted target may inadvertently return a second credential, e.g. an
// OAuth response. Suppress the complete payload if an authentication field
// is present. This is defense in depth; never trust arbitrary shell programs.
var credentialField = regexp.MustCompile(`(?i)(?:\b(?:bearer|basic)\s+|\b(?:[a-z0-9]+[-_])*(?:password|passwd|token|secret|api[-_]?key|authorization|cookie|credential|private[-_]?key)["']?\s*[:=]|-----BEGIN [A-Z ]*PRIVATE KEY-----)`)

func scrubCredentialOutput(text string, secret []byte) string {
	const hidden = "[REDACTED_CREDENTIAL]"
	if credentialField.MatchString(text) {
		return hidden
	}
	if len(secret) == 0 {
		return text
	}
	// Suppress the whole response for encoded echoes, so a truncated
	// replacement cannot partially expose another representation.
	plain := string(secret)
	b, _ := json.Marshal(plain)
	for _, encoded := range []string{url.QueryEscape(plain), url.PathEscape(plain), string(b[1 : len(b)-1]), base64.RawStdEncoding.EncodeToString(secret), base64.RawURLEncoding.EncodeToString(secret)} {
		if encoded != plain && strings.Contains(text, encoded) {
			return hidden
		}
	}
	return strings.ReplaceAll(text, plain, hidden)
}
