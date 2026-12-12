package search

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestDomainCooldownTripsAfterThreeTransportFailures(t *testing.T) {
	breaker := newDomainCooldown(func() time.Time { return time.Unix(0, 0).UTC() })
	const rawURL = "https://A9.COM:443/paper"
	calls := 0
	var last error
	for i := 0; i < 3; i++ {
		if err := breaker.Allow(rawURL); err != nil {
			t.Fatalf("attempt %d dialed while cooling: %v", i+1, err)
		}
		calls++
		last = &net.DNSError{Err: "no such host", Name: "a9.com", IsNotFound: true}
		breaker.Record(rawURL, last)
	}
	if calls != 3 {
		t.Fatalf("dialed %d times, want 3", calls)
	}
	err := breaker.Allow("http://a9.com/other")
	var cooling *DomainCooldownError
	if !errors.As(err, &cooling) {
		t.Fatalf("fourth attempt should cool down without dialing, got %v", err)
	}
	if cooling.Host != "a9.com" {
		t.Fatalf("host = %q", cooling.Host)
	}
	for _, part := range []string{"a9.com", "unreachable", "换源"} {
		if !strings.Contains(err.Error(), part) {
			t.Fatalf("cooldown error should name the host in both languages: %v", err)
		}
	}
}

func TestDomainCooldownSuccessClearsAndHostsAreIndependent(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	breaker := newDomainCooldown(func() time.Time { return now })
	breaker.Record("https://Export.Arxiv.org/pdf", context.DeadlineExceeded)
	breaker.Record("https://export.arxiv.org/pdf", &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED})
	// Two failures are not enough, and a success wipes the streak.
	if err := breaker.Allow("https://export.arxiv.org/abs"); err != nil {
		t.Fatalf("two failures must not cool: %v", err)
	}
	breaker.Record("https://export.arxiv.org/abs", nil)
	breaker.Record("https://export.arxiv.org/abs", context.DeadlineExceeded)
	if err := breaker.Allow("https://export.arxiv.org/abs"); err != nil {
		t.Fatalf("success should reset the streak: %v", err)
	}

	for i := 0; i < 3; i++ {
		breaker.Record("https://export.arxiv.org/pdf", context.DeadlineExceeded)
	}
	if err := breaker.Allow("https://export.arxiv.org/pdf"); err == nil {
		t.Fatal("tripped host was still allowed")
	}
	// A different host keeps its own streak, including the port-stripped form.
	if err := breaker.Allow("https://example.com:8443/x"); err != nil {
		t.Fatalf("other host affected: %v", err)
	}
	breaker.Record("https://example.com/x", nil)
	if err := breaker.Allow("https://example.com/y"); err != nil {
		t.Fatalf("success on another host cooled it: %v", err)
	}
}

func TestDomainCooldownClockExpiresWithoutWaiting(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	breaker := newDomainCooldown(func() time.Time { return now })
	for i := 0; i < 3; i++ {
		breaker.Record("https://a9.com/", timeoutNetError{})
	}
	if err := breaker.Allow("https://a9.com/"); err == nil {
		t.Fatal("expected cooldown")
	}
	now = now.Add(domainCooldownDuration)
	if err := breaker.Allow("https://a9.com/next"); err != nil {
		t.Fatalf("cooldown should end at the injected clock: %v", err)
	}
	// The next failure starts at 1 again, so two more still dial.
	breaker.Record("https://a9.com/next", timeoutNetError{})
	breaker.Record("https://a9.com/next", timeoutNetError{})
	if err := breaker.Allow("https://a9.com/next"); err != nil {
		t.Fatalf("fresh streak cooled too early: %v", err)
	}
}

func TestDomainCooldownIgnoresCancelAndHTTPStatus(t *testing.T) {
	breaker := newDomainCooldown(nil)
	const rawURL = "https://a9.com/x"
	for i := 0; i < 5; i++ {
		breaker.Record(rawURL, context.Canceled)
		breaker.Record(rawURL, fmt.Errorf("wrapped cancel: %w", context.Canceled))
		breaker.Record(rawURL, errors.New("http 503"))
		breaker.Record(rawURL, &net.OpError{Op: "read", Err: errors.New("parse failed")})
	}
	if err := breaker.Allow(rawURL); err != nil {
		t.Fatalf("non-transport errors cooled the host: %v", err)
	}
}

func TestFetchURLCooldownSkipsEngines(t *testing.T) {
	ResetDomainCooldownForTest()
	t.Cleanup(ResetDomainCooldownForTest)
	now := time.Unix(1_900_000_000, 0).UTC()
	prev := SetDomainCooldownClock(func() time.Time { return now })
	t.Cleanup(func() { SetDomainCooldownClock(prev) })

	const rawURL = "https://A9.com/paper"
	manager := NewManager(DefaultSearchConfig())
	dials := 0
	manager.fetchEngines = []FetchEngine{
		&mockFetchEngine{name: "down", err: &net.DNSError{Err: "no such host", Name: "a9.com", IsNotFound: true}, onFetch: func() { dials++ }},
	}
	for i := 0; i < 3; i++ {
		_, _, err := manager.FetchURLWithDiagnostics(context.Background(), rawURL, 100)
		if err == nil {
			t.Fatalf("attempt %d succeeded", i+1)
		}
		var cooling *DomainCooldownError
		if errors.As(err, &cooling) {
			t.Fatalf("attempt %d cooled before three dials: %v", i+1, err)
		}
	}
	if dials != 3 {
		t.Fatalf("dials = %d, want 3", dials)
	}
	_, _, err := manager.FetchURLWithDiagnostics(context.Background(), "http://a9.com/other-path", 100)
	var cooling *DomainCooldownError
	if !errors.As(err, &cooling) {
		t.Fatalf("fourth fetch should cool down, got %v", err)
	}
	if dials != 3 {
		t.Fatalf("cooldown still dialed, dials=%d", dials)
	}

	// The tripped host stays cooling while another host still dials.
	otherDials := 0
	manager.fetchEngines = []FetchEngine{
		&mockFetchEngine{name: "other", err: context.DeadlineExceeded, onFetch: func() { otherDials++ }},
	}
	if _, _, err := manager.FetchURLWithDiagnostics(context.Background(), "https://example.com/x", 100); err == nil || otherDials != 1 {
		t.Fatalf("other host was blocked: err=%v dials=%d", err, otherDials)
	}
	if _, _, err := manager.FetchURLWithDiagnostics(context.Background(), rawURL, 100); !errors.As(err, &cooling) || dials != 3 {
		t.Fatalf("cooled host dialed after a different host: err=%v dials=%d", err, dials)
	}

	now = now.Add(domainCooldownDuration)
	manager.fetchEngines = []FetchEngine{
		&mockFetchEngine{name: "reopened", err: context.DeadlineExceeded, onFetch: func() { dials++ }},
	}
	if _, _, err := manager.FetchURLWithDiagnostics(context.Background(), rawURL, 100); err == nil || dials != 4 {
		t.Fatalf("injected clock did not reopen the host: err=%v dials=%d", err, dials)
	}

	// One success clears the new streak, so the following failure is not number three.
	manager.fetchEngines = []FetchEngine{
		&mockFetchEngine{name: "up", result: &FetchResult{Content: "ok", URL: rawURL}},
	}
	if _, err := manager.FetchURL(context.Background(), "https://a9.com/cleared", 100); err != nil {
		t.Fatal(err)
	}
	dials = 0
	manager.fetchEngines = []FetchEngine{
		&mockFetchEngine{name: "down", err: &net.DNSError{Err: "no such host", Name: "a9.com", IsNotFound: true}, onFetch: func() { dials++ }},
		&mockFetchEngine{name: "down-again", err: &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, onFetch: func() { dials++ }},
	}
	if _, _, err := manager.FetchURLWithDiagnostics(context.Background(), rawURL, 100); err == nil || dials != 2 {
		t.Fatalf("cleared host did not dial again: err=%v dials=%d", err, dials)
	}
	if err := CheckDomainCooldown(rawURL); err != nil {
		t.Fatalf("one post-success attempt cooled the host: %v", err)
	}
}

func TestSharedDomainCooldownHooks(t *testing.T) {
	ResetDomainCooldownForTest()
	t.Cleanup(ResetDomainCooldownForTest)
	start := time.Unix(1_800_000_000, 0).UTC()
	now := start
	prev := SetDomainCooldownClock(func() time.Time { return now })
	t.Cleanup(func() { SetDomainCooldownClock(prev) })

	rawURL := "https://A9.com:443/a"
	for i := 0; i < 3; i++ {
		if err := CheckDomainCooldown(rawURL); err != nil {
			t.Fatalf("shared breaker tripped early: %v", err)
		}
		RecordDomainOutcome(rawURL, &net.DNSError{Err: "no such host", Name: "a9.com"})
	}
	err := CheckDomainCooldown("http://a9.com/b")
	var cooling *DomainCooldownError
	if !errors.As(err, &cooling) || cooling.Host != "a9.com" {
		t.Fatalf("shared cooldown = %v", err)
	}
	RecordDomainOutcome("https://a9.com/c", nil)
	if err := CheckDomainCooldown(rawURL); err != nil {
		t.Fatalf("shared success did not clear: %v", err)
	}
	now = now.Add(time.Minute)
	if err := CheckDomainCooldown("https://other.example/a"); err != nil {
		t.Fatalf("unrelated host: %v", err)
	}
}

type timeoutNetError struct{}

func (timeoutNetError) Error() string   { return "i/o timeout" }
func (timeoutNetError) Timeout() bool   { return true }
func (timeoutNetError) Temporary() bool { return true }
