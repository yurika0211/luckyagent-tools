package tool

import (
	"strings"
	"testing"
)

func TestCredentialSecondaryOutput(t *testing.T) {
	for _, body := range []string{`{"access_token":"SYNTHETIC"}`, `{"refresh_token":"SYNTHETIC"}`, "Authorization: Bearer SYNTHETIC", "Set-Cookie: test=SYNTHETIC", "password=SYNTHETIC", "X-Api-Key: SYNTHETIC", "YWFhIGJiYg==", "aaa+bbb", "aaa%20bbb"} {
		if got := scrubCredentialOutput(body, []byte("aaa bbb")); got != "[REDACTED_CREDENTIAL]" {
			t.Fatal("unsafe output")
		}
	}
	if !strings.Contains(scrubCredentialOutput(`{"ok":true}`, []byte("aaa bbb")), "true") {
		t.Fatal("safe result suppressed")
	}
	for _, k := range []string{"X-Forwarded-Host", "X-HTTP-Method-Override", "Proxy-Connection", "X-Original-URL", "Upgrade", "Bad Header"} {
		if _, err := parseStaticHeaders(`{"` + k + `":"synthetic"}`); err == nil {
			t.Fatal("routing header", k)
		}
	}
}
