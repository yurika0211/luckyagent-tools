package tool

import (
	"strings"
	"testing"
	"time"
)

func resetHostBreakerForTest() {
	hostBreakerMu.Lock()
	defer hostBreakerMu.Unlock()
	hostBreakerFailures = map[string]int{}
	hostBreakerOpenUntil = map[string]time.Time{}
	hostBreakerNow = time.Now
}

func TestHostBreakerOpensAfterConsecutiveFailures(t *testing.T) {
	resetHostBreakerForTest()
	defer resetHostBreakerForTest()
	const rawURL = "https://dead.example.invalid/page"
	for i := 0; i < hostBreakerThreshold; i++ {
		if err := checkHostBreaker(rawURL); err != nil {
			t.Fatalf("call %d: unexpected error before threshold reached: %v", i+1, err)
		}
		recordHostFailure(rawURL)
	}
	err := checkHostBreaker(rawURL)
	if err == nil {
		t.Fatal("expected circuit-open error after threshold consecutive failures")
	}
	if !strings.Contains(err.Error(), "circuit open") || !strings.Contains(err.Error(), "switch to another source") {
		t.Fatalf("error should mention circuit open and advise switching sources, got: %v", err)
	}
	// An unrelated host must stay usable.
	if err := checkHostBreaker("https://healthy.example.com/x"); err != nil {
		t.Fatalf("unrelated host should not be blocked: %v", err)
	}
}

func TestHostBreakerSuccessResetsFailureStreak(t *testing.T) {
	resetHostBreakerForTest()
	defer resetHostBreakerForTest()
	const rawURL = "https://flaky.example.net/a"
	recordHostFailure(rawURL)
	recordHostFailure(rawURL)
	recordHostSuccess(rawURL)
	recordHostFailure(rawURL)
	recordHostFailure(rawURL)
	if err := checkHostBreaker(rawURL); err != nil {
		t.Fatalf("a success should reset the consecutive-failure counter: %v", err)
	}
}

func TestHostBreakerCooldownExpiryEntersHalfOpen(t *testing.T) {
	resetHostBreakerForTest()
	defer resetHostBreakerForTest()
	const rawURL = "https://cooldown.example.org/b"
	base := time.Now()
	hostBreakerNow = func() time.Time { return base }
	for i := 0; i < hostBreakerThreshold; i++ {
		recordHostFailure(rawURL)
	}
	if err := checkHostBreaker(rawURL); err == nil {
		t.Fatal("expected open circuit during cooldown")
	}
	// Advance past the cooldown window.
	hostBreakerNow = func() time.Time { return base.Add(hostBreakerCooldown + time.Second) }
	if err := checkHostBreaker(rawURL); err != nil {
		t.Fatalf("expected half-open state after cooldown expiry: %v", err)
	}
	// In half-open, one further failure re-opens the breaker.
	recordHostFailure(rawURL)
	if err := checkHostBreaker(rawURL); err == nil {
		t.Fatal("expected circuit to re-open after a half-open failure")
	}
	// A success closes it again.
	recordHostSuccess(rawURL)
	if err := checkHostBreaker(rawURL); err != nil {
		t.Fatalf("expected closed circuit after success: %v", err)
	}
}

func TestHostBreakerKeyNormalization(t *testing.T) {
	resetHostBreakerForTest()
	defer resetHostBreakerForTest()
	if k := hostBreakerKey("https://Example.COM:8443/Path?Q=1"); k != "example.com:8443" {
		t.Fatalf("unexpected key %q", k)
	}
	if k := hostBreakerKey("https://example.com/path"); k != "example.com" {
		t.Fatalf("unexpected key %q", k)
	}
	if k := hostBreakerKey("not a url"); k != "" {
		t.Fatalf("expected empty key for URL without host, got %q", k)
	}
	if k := hostBreakerKey(""); k != "" {
		t.Fatalf("expected empty key for empty URL, got %q", k)
	}
}
