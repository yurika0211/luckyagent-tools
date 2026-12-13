package search

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// Consecutive transport failures against one host:port before fetches stop.
	domainFailureThreshold = 3
	// How long a tripped host is skipped. No network call is made during this window.
	domainCooldownDuration = 10 * time.Minute
	// After the cooldown one probe may go out. If its outcome is never recorded the
	// slot is released after this long so a lost probe cannot block the host forever.
	domainProbeLease = 2 * time.Minute
	// Upper bound on tracked host:port keys, so a model walking many dead hosts
	// cannot grow the map without limit.
	maxTrackedDomains = 512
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

// hostUnreachableError tags an error from an engine that contacted the target host
// directly as evidence the host itself could not be reached (DNS failure, refused
// connection, timeout with no bytes received). Errors from engines that talk to a
// third party (Jina Reader) or through a proxy are never tagged.
type hostUnreachableError struct{ err error }

func (e *hostUnreachableError) Error() string { return e.err.Error() }
func (e *hostUnreachableError) Unwrap() error { return e.err }

func isHostUnreachable(err error) bool {
	var tagged *hostUnreachableError
	return errors.As(err, &tagged)
}

// errNeutralOutcome records an attempt that says nothing about the host (cancelled,
// TLS failure, unattributable error). It only releases a half-open probe slot.
var errNeutralOutcome = errors.New("neutral outcome")

// domainCooldown is a per-process circuit breaker keyed by host:port.
//
//	closed:    failures below the threshold, every request is allowed.
//	open:      the threshold was reached; requests are refused until `until`.
//	half-open: `until` has passed. One probe is allowed at a time. A failed probe
//	           re-opens at once, a success closes.
type domainCooldown struct {
	mu    sync.Mutex
	now   func() time.Time
	hosts map[string]*domainCooldownState
}

type domainCooldownState struct {
	failures   int
	until      time.Time // zero while closed
	probeUntil time.Time // non-zero while a half-open probe is in flight
	touched    time.Time
}

func (s *domainCooldownState) halfOpen(now time.Time) bool {
	return !s.until.IsZero() && !now.Before(s.until)
}

func newDomainCooldown(now func() time.Time) *domainCooldown {
	if now == nil {
		now = time.Now
	}
	return &domainCooldown{now: now, hosts: make(map[string]*domainCooldownState)}
}

// domainKey returns a lowercase host:port key. A trailing dot on the host is
// dropped and the scheme's default port is filled in, so https://a9.com,
// https://A9.com.:443 and https://a9.com:443 share one key while a9.com:8080 does not.
func domainKey(rawURL string) string {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	host := strings.ToLower(strings.TrimRight(parsed.Hostname(), "."))
	if host == "" {
		return ""
	}
	port := parsed.Port()
	if port == "" {
		switch strings.ToLower(parsed.Scheme) {
		case "http":
			port = "80"
		case "https":
			port = "443"
		}
	}
	if port == "" {
		return host
	}
	return net.JoinHostPort(host, port)
}

// Allow reports whether the host may be contacted. A cooling host returns
// DomainCooldownError and must not be dialed. Once the cooldown has elapsed one
// caller at a time is let through as the probe.
func (d *domainCooldown) Allow(rawURL string) error {
	key := domainKey(rawURL)
	if key == "" {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	state := d.hosts[key]
	if state == nil || state.until.IsZero() {
		return nil
	}
	now := d.now()
	if now.Before(state.until) {
		return &DomainCooldownError{Host: key, Until: state.until, Failures: state.failures}
	}
	if now.Before(state.probeUntil) {
		return &DomainCooldownError{Host: key, Until: state.probeUntil, Failures: state.failures}
	}
	state.probeUntil = now.Add(domainProbeLease)
	return nil
}

// Record updates the breaker for the host. A nil error is a success and closes the
// breaker. A host-attributable transport failure counts. Anything else is neutral:
// it changes no streak and only frees a half-open probe slot.
func (d *domainCooldown) Record(rawURL string, err error) {
	key := domainKey(rawURL)
	if key == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	state := d.hosts[key]
	if err == nil {
		delete(d.hosts, key)
		return
	}
	if !countsTowardDomainCooldown(err) {
		if state != nil && state.halfOpen(now) {
			state.probeUntil = time.Time{}
		}
		return
	}
	if state == nil {
		if len(d.hosts) >= maxTrackedDomains {
			d.evictLocked()
		}
		state = &domainCooldownState{}
		d.hosts[key] = state
	}
	state.touched = now
	switch {
	case state.until.IsZero():
		state.failures++
		if state.failures >= domainFailureThreshold {
			state.until = now.Add(domainCooldownDuration)
		}
	case now.Before(state.until):
		// Late result from a request that started before the trip.
	default:
		// The half-open probe failed: re-open at once instead of waiting for a
		// whole new streak.
		state.failures++
		state.until = now.Add(domainCooldownDuration)
		state.probeUntil = time.Time{}
	}
}

// evictLocked drops one entry to make room. Streaks that have not tripped go
// first (oldest first), then the open entry that would expire soonest.
func (d *domainCooldown) evictLocked() {
	var victim string
	var victimState *domainCooldownState
	for key, state := range d.hosts {
		if victimState == nil || evictBefore(state, victimState) {
			victim, victimState = key, state
		}
	}
	if victimState != nil {
		delete(d.hosts, victim)
	}
}

func evictBefore(a, b *domainCooldownState) bool {
	aOpen, bOpen := !a.until.IsZero(), !b.until.IsZero()
	if aOpen != bOpen {
		return !aOpen
	}
	if aOpen {
		return a.until.Before(b.until)
	}
	return a.touched.Before(b.touched)
}

// countsTowardDomainCooldown is true only for transport failures attributable to the
// target host: a tagged engine failure, or a Go transport error for a timeout,
// refused/reset/unreachable connection or DNS failure.
//
// Deliberately not counted:
//   - context.Canceled: the caller's choice.
//   - HTTP 4xx/5xx: any response proves the host is reachable. The tools do not
//     surface status codes as transport errors (curl runs without --fail).
//   - TLS failures (bad certificate, rejected handshake): the TCP connection worked,
//     so the host is up and another source will not help. They are neutral: they
//     neither trip nor clear the breaker.
//   - Proxy dial errors ("proxyconnect"): the proxy is down, not the target.
func countsTowardDomainCooldown(err error) bool {
	if err == nil || errors.Is(err, errNeutralOutcome) || errors.Is(err, context.Canceled) {
		return false
	}
	if isHostUnreachable(err) {
		return true
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "proxyconnect" {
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

// ProxyInUse reports whether a request to rawURL is expected to go through a proxy:
// an explicit proxy, or an environment proxy that NO_PROXY does not exempt. Failures
// behind a proxy cannot be attributed to the target (a dead proxy looks the same as
// a dead host), so the breaker neither checks nor records proxied requests. It is
// deliberately conservative: a proxy variable of either case, or ALL_PROXY, counts.
func ProxyInUse(explicit, rawURL string) bool {
	if strings.TrimSpace(explicit) != "" {
		return true
	}
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	names := []string{"ALL_PROXY", "all_proxy"}
	switch strings.ToLower(parsed.Scheme) {
	case "https":
		names = append(names, "HTTPS_PROXY", "https_proxy")
	case "http":
		names = append(names, "HTTP_PROXY", "http_proxy")
	}
	configured := false
	for _, name := range names {
		if strings.TrimSpace(os.Getenv(name)) != "" {
			configured = true
			break
		}
	}
	if !configured {
		return false
	}
	return !noProxyMatches(strings.ToLower(strings.TrimRight(parsed.Hostname(), ".")))
}

func noProxyMatches(host string) bool {
	for _, name := range []string{"NO_PROXY", "no_proxy"} {
		for _, entry := range strings.Split(os.Getenv(name), ",") {
			entry = strings.ToLower(strings.TrimSpace(entry))
			if entry == "*" {
				return true
			}
			entry = strings.TrimPrefix(strings.TrimPrefix(entry, "*"), ".")
			if entry == "" {
				continue
			}
			if host == entry || strings.HasSuffix(host, "."+entry) {
				return true
			}
		}
	}
	return false
}

// sharedDomainCooldown is process-wide so http_request and web_fetch share one streak per host.
var sharedDomainCooldown = newDomainCooldown(time.Now)

// CheckDomainCooldown returns an error when host is inside its cooldown window.
// The caller must not start a network request when it is non-nil.
func CheckDomainCooldown(rawURL string) error {
	return sharedDomainCooldown.Allow(rawURL)
}

// RecordDomainOutcome records the result of a direct request to rawURL: nil closes
// the breaker, a host-attributable transport failure counts, anything else is neutral.
func RecordDomainOutcome(rawURL string, err error) {
	sharedDomainCooldown.Record(rawURL, err)
}

// RecordHTTPOutcome records a net/http round trip to rawURL. Receiving a response,
// even one whose body later fails or times out, shows the host is reachable, so it
// closes the breaker. Without a response only a host-attributable transport error to
// the requested host counts; a failure on a different redirect hop is neutral.
func RecordHTTPOutcome(rawURL string, resp *http.Response, err error) {
	if resp != nil {
		RecordDomainOutcome(rawURL, nil)
		return
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.URL != "" {
		if hop := domainKey(urlErr.URL); hop != "" && hop != domainKey(rawURL) {
			err = errNeutralOutcome
		}
	}
	RecordDomainOutcome(rawURL, err)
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
