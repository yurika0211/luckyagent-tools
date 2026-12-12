package search

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// Consecutive transport failures against one host before fetches stop.
	domainFailureThreshold = 3
	// How long a tripped host is skipped. No network call is made during this window.
	domainCooldownDuration = 10 * time.Minute
)

// DomainCooldownError is returned instead of dialing a host that recently failed.
// Callers should try a different source until RetryAt.
type DomainCooldownError struct {
	Host     string
	Until    time.Time
	Failures int
}

func (e *DomainCooldownError) Error() string {
	if e == nil {
		return "domain cooldown"
	}
	return fmt.Sprintf("host %s is unreachable after %d consecutive failures and is cooling down until %s; this domain was recently unreachable, try another source / 该域名近期不可达，请换源", e.Host, e.Failures, e.Until.UTC().Format(time.RFC3339))
}

// domainCooldown tracks consecutive transport failures per host in process memory.
type domainCooldown struct {
	mu    sync.Mutex
	now   func() time.Time
	hosts map[string]*domainCooldownState
}

type domainCooldownState struct {
	failures int
	until    time.Time
}

func newDomainCooldown(now func() time.Time) *domainCooldown {
	if now == nil {
		now = time.Now
	}
	return &domainCooldown{now: now, hosts: make(map[string]*domainCooldownState)}
}

// Allow reports whether host may be contacted. A cooling host returns DomainCooldownError
// and must not be dialed.
func (d *domainCooldown) Allow(rawURL string) error {
	host, err := fetchHost(rawURL)
	if err != nil || host == "" {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	state := d.hosts[host]
	if state == nil || state.until.IsZero() {
		return nil
	}
	if !d.now().Before(state.until) {
		// Window elapsed. The next real failure starts a fresh streak.
		delete(d.hosts, host)
		return nil
	}
	return &DomainCooldownError{Host: host, Until: state.until, Failures: state.failures}
}

// Record updates the streak for host. A success clears it. Only transport failures
// (timeout, connection refused, DNS) count; cancellation and other errors do not.
func (d *domainCooldown) Record(rawURL string, err error) {
	host, hostErr := fetchHost(rawURL)
	if hostErr != nil || host == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if err == nil {
		delete(d.hosts, host)
		return
	}
	if !countsTowardDomainCooldown(err) {
		return
	}
	state := d.hosts[host]
	now := d.now()
	if state == nil || (!state.until.IsZero() && !now.Before(state.until)) {
		state = &domainCooldownState{}
		d.hosts[host] = state
	}
	if !state.until.IsZero() && now.Before(state.until) {
		return
	}
	state.failures++
	if state.failures >= domainFailureThreshold {
		state.until = now.Add(domainCooldownDuration)
	}
}

func fetchHost(rawURL string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return "", err
	}
	host := parsed.Hostname()
	if host == "" {
		return "", nil
	}
	return strings.ToLower(host), nil
}

// countsTowardDomainCooldown is true only for transport failures: timeouts,
// connection refused / reset / unreachable, and DNS failures. Context
// cancellation is the caller's choice and is ignored. HTTP 4xx/5xx never reach
// this helper: net/http returns them as a successful round trip, and the fetch
// engines do not surface status codes as transport errors.
func countsTowardDomainCooldown(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.ErrNoProgress) {
		return true
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return true
	}
	if errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.ENETUNREACH) ||
		errors.Is(err, syscall.ETIMEDOUT) {
		return true
	}
	var timeout net.Error
	return errors.As(err, &timeout) && timeout.Timeout()
}

// sharedDomainCooldown is process-wide so http_request and web_fetch share one streak per host.
var sharedDomainCooldown = newDomainCooldown(time.Now)

// CheckDomainCooldown returns an error when host is inside its cooldown window.
// The caller must not start a network request when it is non-nil.
func CheckDomainCooldown(rawURL string) error {
	return sharedDomainCooldown.Allow(rawURL)
}

// RecordDomainOutcome counts a transport failure or clears the host after success.
func RecordDomainOutcome(rawURL string, err error) {
	sharedDomainCooldown.Record(rawURL, err)
}

// SetDomainCooldownClock replaces the process-wide clock. Tests use it so cooldown
// does not wait out the real window. Returns the previous clock.
func SetDomainCooldownClock(now func() time.Time) func() time.Time {
	sharedDomainCooldown.mu.Lock()
	defer sharedDomainCooldown.mu.Unlock()
	prev := sharedDomainCooldown.now
	if now == nil {
		now = time.Now
	}
	sharedDomainCooldown.now = now
	return prev
}

// ResetDomainCooldownForTest drops every host streak.
func ResetDomainCooldownForTest() {
	sharedDomainCooldown.mu.Lock()
	defer sharedDomainCooldown.mu.Unlock()
	sharedDomainCooldown.hosts = make(map[string]*domainCooldownState)
}
