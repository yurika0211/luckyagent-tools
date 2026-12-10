package tool

import (
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Host-level circuit breaker for outbound web tools (http_request / web_fetch).
//
// Problem (yurika0211/lucky-agent#580): when a remote domain is unreachable
// (DNS failure, connection refused, repeated timeouts), the model keeps
// retrying the same dead host across turns, burning agent turns and tokens.
//
// Behaviour: after hostBreakerThreshold consecutive network-level failures
// against the same host, the breaker opens for hostBreakerCooldown. While
// open, calls targeting that host fail fast with an explicit "switch source"
// error instead of hitting the network. When the cooldown elapses the breaker
// becomes half-open: one more failure re-opens it, one success closes it.
//
// Only network-level failures count (no HTTP response was received at all).
// Any HTTP response, including 4xx/5xx, proves the host is reachable and
// resets its counter.
//
// Tunables (environment):
//   - LUCKY_HOST_BREAKER_THRESHOLD: consecutive failures before opening (default 3)
//   - LUCKY_HOST_BREAKER_COOLDOWN_SECONDS: open-state duration (default 600)

var (
	hostBreakerMu        sync.Mutex
	hostBreakerFailures  = map[string]int{}
	hostBreakerOpenUntil = map[string]time.Time{}
	hostBreakerNow       = time.Now
)

var (
	hostBreakerThreshold = envIntOr("LUCKY_HOST_BREAKER_THRESHOLD", 3)
	hostBreakerCooldown  = time.Duration(envIntOr("LUCKY_HOST_BREAKER_COOLDOWN_SECONDS", 600)) * time.Second
)

func envIntOr(name string, def int) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return def
	}
	if n, err := strconv.Atoi(raw); err == nil && n > 0 {
		return n
	}
	return def
}

// hostBreakerKey normalizes a raw URL into a lowercase host[:port] key.
// It returns "" when the URL carries no usable host, which disables
// breaker tracking for that call.
func hostBreakerKey(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return ""
	}
	if p := u.Port(); p != "" {
		return host + ":" + p
	}
	return host
}

// checkHostBreaker fails fast when the URL's host is inside an open cooldown
// window. Callers should invoke it before spending any network time.
func checkHostBreaker(rawURL string) error {
	host := hostBreakerKey(rawURL)
	if host == "" {
		return nil
	}
	now := hostBreakerNow()
	hostBreakerMu.Lock()
	defer hostBreakerMu.Unlock()
	until, open := hostBreakerOpenUntil[host]
	if !open {
		return nil
	}
	if now.Before(until) {
		return fmt.Errorf("host %q circuit open: %d consecutive network failures; cooling down until %s. Do not retry this host now - switch to another source or domain, or try again after the cooldown", host, hostBreakerFailures[host], until.Format(time.RFC3339))
	}
	// Cooldown elapsed: half-open. A single further failure re-opens the
	// breaker; a success closes it via recordHostSuccess.
	delete(hostBreakerOpenUntil, host)
	hostBreakerFailures[host] = hostBreakerThreshold - 1
	return nil
}

// recordHostSuccess closes the breaker for the URL's host and clears its
// consecutive-failure counter.
func recordHostSuccess(rawURL string) {
	host := hostBreakerKey(rawURL)
	if host == "" {
		return
	}
	hostBreakerMu.Lock()
	defer hostBreakerMu.Unlock()
	delete(hostBreakerFailures, host)
	delete(hostBreakerOpenUntil, host)
}

// recordHostFailure counts one network-level failure for the URL's host and
// opens the breaker once the threshold is reached.
func recordHostFailure(rawURL string) {
	host := hostBreakerKey(rawURL)
	if host == "" {
		return
	}
	hostBreakerMu.Lock()
	defer hostBreakerMu.Unlock()
	hostBreakerFailures[host]++
	if hostBreakerFailures[host] >= hostBreakerThreshold {
		hostBreakerOpenUntil[host] = hostBreakerNow().Add(hostBreakerCooldown)
	}
}
