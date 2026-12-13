package search

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// clearProxyEnv hides the developer's proxy variables: the breaker deliberately
// ignores proxied requests, so breaker tests must run without one.
func clearProxyEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(name, "")
	}
}

var dnsFailure = &net.DNSError{Err: "no such host", Name: "a9.com", IsNotFound: true}

func TestDomainCooldownTripsAfterThreeTransportFailures(t *testing.T) {
	breaker := newDomainCooldown(func() time.Time { return time.Unix(0, 0).UTC() })
	const rawURL = "https://A9.COM:443/paper"
	calls := 0
	for i := 0; i < 3; i++ {
		if err := breaker.Allow(rawURL); err != nil {
			t.Fatalf("attempt %d dialed while cooling: %v", i+1, err)
		}
		calls++
		breaker.Record(rawURL, dnsFailure)
	}
	if calls != 3 {
		t.Fatalf("dialed %d times, want 3", calls)
	}
	err := breaker.Allow("https://a9.com/other")
	var cooling *DomainCooldownError
	if !errors.As(err, &cooling) {
		t.Fatalf("fourth attempt should cool down without dialing, got %v", err)
	}
	if cooling.Host != "a9.com:443" {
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
	if err := breaker.Allow("https://example.com:8443/x"); err != nil {
		t.Fatalf("other host affected: %v", err)
	}
	breaker.Record("https://example.com/x", nil)
	if err := breaker.Allow("https://example.com/y"); err != nil {
		t.Fatalf("success on another host cooled it: %v", err)
	}
}

func TestDomainCooldownKeysByHostAndPort(t *testing.T) {
	breaker := newDomainCooldown(func() time.Time { return time.Unix(0, 0).UTC() })
	for i := 0; i < 3; i++ {
		breaker.Record("http://a9.com:8080/x", dnsFailure)
	}
	if err := breaker.Allow("http://a9.com:8080/y"); err == nil {
		t.Fatal("a9.com:8080 should be tripped")
	}
	// The same name on another port, or on the default ports, is a different service.
	for _, other := range []string{"https://a9.com/", "http://a9.com/", "https://a9.com:8443/", "https://a9.com:80/"} {
		if err := breaker.Allow(other); err != nil {
			t.Fatalf("%s was tripped by failures on a9.com:8080: %v", other, err)
		}
	}
}

func TestDomainKeyNormalizesCaseTrailingDotAndDefaultPort(t *testing.T) {
	for rawURL, want := range map[string]string{
		"https://a9.com/x":          "a9.com:443",
		"https://A9.COM:443/x":      "a9.com:443",
		"https://a9.com./x":         "a9.com:443",
		"https://a9.com.:443/x":     "a9.com:443",
		"http://a9.com/x":           "a9.com:80",
		"http://a9.com:80/x":        "a9.com:80",
		"http://a9.com:8080/x":      "a9.com:8080",
		"https://[2001:db8::1]/x":   "[2001:db8::1]:443",
		"https://[2001:db8::1]:9/x": "[2001:db8::1]:9",
		"  https://a9.com/x  ":      "a9.com:443",
		"not a url":                 "",
		"https:///x":                "",
	} {
		if got := domainKey(rawURL); got != want {
			t.Errorf("domainKey(%q) = %q, want %q", rawURL, got, want)
		}
	}
	// A trailing dot must not be a way around an open breaker.
	breaker := newDomainCooldown(func() time.Time { return time.Unix(0, 0).UTC() })
	for i := 0; i < 3; i++ {
		breaker.Record("https://a9.com/", dnsFailure)
	}
	if err := breaker.Allow("https://a9.com./x"); err == nil {
		t.Fatal("trailing-dot host bypassed the breaker")
	}
}

func TestDomainCooldownHalfOpenProbe(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	breaker := newDomainCooldown(func() time.Time { return now })
	const rawURL = "https://a9.com/"
	trip := func() {
		for i := 0; i < domainFailureThreshold; i++ {
			breaker.Record(rawURL, dnsFailure)
		}
	}
	trip()
	if err := breaker.Allow(rawURL); err == nil {
		t.Fatal("expected cooldown")
	}

	// After the window exactly one probe goes out; concurrent callers still wait.
	now = now.Add(domainCooldownDuration)
	if err := breaker.Allow(rawURL); err != nil {
		t.Fatalf("half-open must let one probe through: %v", err)
	}
	if err := breaker.Allow(rawURL); err == nil {
		t.Fatal("a second caller was let through while the probe is in flight")
	}

	// A single failed probe re-opens at once instead of needing three more.
	breaker.Record(rawURL, dnsFailure)
	var cooling *DomainCooldownError
	if err := breaker.Allow(rawURL); !errors.As(err, &cooling) {
		t.Fatalf("failed probe did not re-trip: %v", err)
	}
	if want := now.Add(domainCooldownDuration); !cooling.Until.Equal(want) {
		t.Fatalf("re-trip window = %v, want %v", cooling.Until, want)
	}

	// A successful probe closes the breaker and the next streak starts from zero.
	now = now.Add(domainCooldownDuration)
	if err := breaker.Allow(rawURL); err != nil {
		t.Fatalf("second half-open probe refused: %v", err)
	}
	breaker.Record(rawURL, nil)
	breaker.Record(rawURL, dnsFailure)
	breaker.Record(rawURL, dnsFailure)
	if err := breaker.Allow(rawURL); err != nil {
		t.Fatalf("closed breaker tripped before the threshold: %v", err)
	}
}

func TestDomainCooldownProbeSlotIsReleased(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	breaker := newDomainCooldown(func() time.Time { return now })
	const rawURL = "https://a9.com/"
	for i := 0; i < domainFailureThreshold; i++ {
		breaker.Record(rawURL, dnsFailure)
	}
	now = now.Add(domainCooldownDuration)

	// A neutral outcome (cancel, TLS error) frees the slot at once.
	if err := breaker.Allow(rawURL); err != nil {
		t.Fatal(err)
	}
	breaker.Record(rawURL, context.Canceled)
	if err := breaker.Allow(rawURL); err != nil {
		t.Fatalf("slot still held after a neutral outcome: %v", err)
	}
	// A probe that never reports back frees the slot after the lease.
	if err := breaker.Allow(rawURL); err == nil {
		t.Fatal("probe in flight should block")
	}
	now = now.Add(domainProbeLease)
	if err := breaker.Allow(rawURL); err != nil {
		t.Fatalf("lost probe blocked the host forever: %v", err)
	}
}

func TestDomainCooldownTableIsBounded(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	breaker := newDomainCooldown(func() time.Time { return now })
	for i := 0; i < domainFailureThreshold; i++ {
		breaker.Record("https://tripped.example/", dnsFailure)
	}
	for i := 0; i < maxTrackedDomains*2; i++ {
		now = now.Add(time.Millisecond)
		breaker.Record(fmt.Sprintf("https://h%d.example/", i), dnsFailure)
	}
	if got := len(breaker.hosts); got > maxTrackedDomains {
		t.Fatalf("tracked %d hosts, cap is %d", got, maxTrackedDomains)
	}
	// Eviction drops one-off streaks before an open breaker.
	if err := breaker.Allow("https://tripped.example/"); err == nil {
		t.Fatal("open breaker was evicted ahead of untripped streaks")
	}
}

func TestDomainCooldownCountsOnlyHostTransportFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want bool
	}{
		"dns":              {dnsFailure, true},
		"refused":          {&net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, true},
		"deadline":         {context.DeadlineExceeded, true},
		"timeout":          {timeoutNetError{}, true},
		"url timeout":      {&url.Error{Op: "Get", URL: "https://a9.com/", Err: timeoutNetError{}}, true},
		"tagged curl":      {&hostUnreachableError{err: errors.New("curl failed")}, true},
		"cancel":           {context.Canceled, false},
		"wrapped cancel":   {fmt.Errorf("x: %w", context.Canceled), false},
		"http status text": {errors.New("http 503"), false},
		"parse failure":    {&net.OpError{Op: "read", Err: errors.New("parse failed")}, false},
		"tls bad cert":     {&url.Error{Op: "Get", URL: "https://a9.com/", Err: x509.UnknownAuthorityError{}}, false},
		"proxy refused":    {&net.OpError{Op: "proxyconnect", Net: "tcp", Err: &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}}, false},
		"proxy timeout":    {&net.OpError{Op: "proxyconnect", Net: "tcp", Err: timeoutNetError{}}, false},
		"neutral":          {errNeutralOutcome, false},
		"wrapped deadline": {fmt.Errorf("jina fetch failed: %w", context.DeadlineExceeded), true},
	} {
		if got := countsTowardDomainCooldown(tc.err); got != tc.want {
			t.Errorf("%s: counts = %v, want %v", name, got, tc.want)
		}
	}
}

func TestRecordHTTPOutcome(t *testing.T) {
	ResetDomainCooldownForTest()
	t.Cleanup(ResetDomainCooldownForTest)
	const rawURL = "https://a9.com/start"
	cooling := func() bool { return CheckDomainCooldown(rawURL) != nil }

	// Timeout after a response arrived (partial body) is not a failure.
	for i := 0; i < 5; i++ {
		RecordHTTPOutcome(rawURL, &http.Response{StatusCode: 200}, timeoutNetError{})
	}
	if cooling() {
		t.Fatal("timeouts after a response tripped the host")
	}
	// A failing redirect hop on another host is not this host's fault.
	hop := &url.Error{Op: "Get", URL: "https://elsewhere.example/next", Err: dnsFailure}
	for i := 0; i < 5; i++ {
		RecordHTTPOutcome(rawURL, nil, hop)
	}
	if cooling() {
		t.Fatal("a failing redirect hop tripped the original host")
	}
	// A failure on the requested host itself counts.
	own := &url.Error{Op: "Get", URL: rawURL, Err: dnsFailure}
	for i := 0; i < domainFailureThreshold; i++ {
		RecordHTTPOutcome(rawURL, nil, own)
	}
	if !cooling() {
		t.Fatal("transport failures on the requested host did not trip it")
	}
}

func TestProxyInUse(t *testing.T) {
	clearProxyEnv(t)
	if ProxyInUse("", "https://a9.com/") {
		t.Fatal("no proxy configured")
	}
	if !ProxyInUse("http://127.0.0.1:7897", "https://a9.com/") {
		t.Fatal("explicit proxy not detected")
	}
	t.Setenv("HTTPS_PROXY", "http://proxy.invalid:7897")
	if !ProxyInUse("", "https://a9.com/") {
		t.Fatal("HTTPS_PROXY not detected for https")
	}
	if ProxyInUse("", "http://a9.com/") {
		t.Fatal("HTTPS_PROXY applied to an http URL")
	}
	t.Setenv("NO_PROXY", "localhost,.corp.example,a9.com")
	if ProxyInUse("", "https://a9.com/") || ProxyInUse("", "https://x.corp.example/") {
		t.Fatal("NO_PROXY ignored")
	}
	if !ProxyInUse("", "https://other.example/") {
		t.Fatal("NO_PROXY exempted an unrelated host")
	}
	t.Setenv("NO_PROXY", "*")
	if ProxyInUse("", "https://a9.com/") {
		t.Fatal("NO_PROXY=* ignored")
	}
}

func TestCurlFailureClassification(t *testing.T) {
	exitErr := func(code int) error {
		err := exec.Command("sh", "-c", fmt.Sprintf("exit %d", code)).Run()
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			t.Fatalf("could not produce exit code %d: %v", code, err)
		}
		return err
	}
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	for _, tc := range []struct {
		name  string
		ctx   context.Context
		err   error
		bytes int
		want  bool
	}{
		{"could not resolve host", context.Background(), exitErr(6), 0, true},
		{"could not connect", context.Background(), exitErr(7), 0, true},
		{"timeout", context.Background(), exitErr(28), 0, true},
		{"reset", context.Background(), exitErr(56), 0, true},
		{"killed by deadline", expired, errors.New("signal: killed"), 0, true},
		{"timeout after partial bytes", context.Background(), exitErr(28), 10, false},
		{"deadline after partial bytes", expired, errors.New("signal: killed"), 10, false},
		{"caller cancel", cancelled, errors.New("signal: killed"), 0, false},
		{"proxy resolve failure (5)", context.Background(), exitErr(5), 0, false},
		{"TLS connect error (35)", context.Background(), exitErr(35), 0, false},
		{"bad certificate (60)", context.Background(), exitErr(60), 0, false},
		{"empty reply (52)", context.Background(), exitErr(52), 0, false},
		{"redirect loop (47)", context.Background(), exitErr(47), 0, false},
		{"not an exit error", context.Background(), errors.New("boom"), 0, false},
	} {
		if got := curlFailureIsHostUnreachable(tc.ctx, tc.err, tc.bytes); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestFetchURLCooldownSkipsEngines(t *testing.T) {
	clearProxyEnv(t)
	ResetDomainCooldownForTest()
	t.Cleanup(ResetDomainCooldownForTest)
	now := time.Unix(1_900_000_000, 0).UTC()
	prev := SetDomainCooldownClock(func() time.Time { return now })
	t.Cleanup(func() { SetDomainCooldownClock(prev) })

	const rawURL = "https://A9.com/paper"
	manager := NewManager(DefaultSearchConfig())
	dials := 0
	unreachable := &hostUnreachableError{err: dnsFailure}
	manager.fetchEngines = []FetchEngine{
		&mockFetchEngine{name: "curl", err: unreachable, onFetch: func() { dials++ }},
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
	_, _, err := manager.FetchURLWithDiagnostics(context.Background(), "https://a9.com/other-path", 100)
	var cooling *DomainCooldownError
	if !errors.As(err, &cooling) {
		t.Fatalf("fourth fetch should cool down, got %v", err)
	}
	if dials != 3 {
		t.Fatalf("cooldown still dialed, dials=%d", dials)
	}
	// The same name on another port is a different breaker key.
	if _, _, err := manager.FetchURLWithDiagnostics(context.Background(), "https://a9.com:8443/x", 100); err == nil || errors.As(err, &cooling) || dials != 4 {
		t.Fatalf("port 8443 was blocked by failures on 443: err=%v dials=%d", err, dials)
	}
	dials = 3

	// Half-open: the first fetch after the window is a probe, and one failure re-trips.
	now = now.Add(domainCooldownDuration)
	if _, _, err := manager.FetchURLWithDiagnostics(context.Background(), rawURL, 100); err == nil || errors.As(err, &cooling) || dials != 4 {
		t.Fatalf("probe was not dialed: err=%v dials=%d", err, dials)
	}
	if _, _, err := manager.FetchURLWithDiagnostics(context.Background(), rawURL, 100); !errors.As(err, &cooling) || dials != 4 {
		t.Fatalf("failed probe did not re-trip: err=%v dials=%d", err, dials)
	}

	// A successful probe after the next window closes the breaker.
	now = now.Add(domainCooldownDuration)
	manager.fetchEngines = []FetchEngine{
		&mockFetchEngine{name: "curl", result: &FetchResult{Content: "ok", URL: rawURL}},
	}
	if _, err := manager.FetchURL(context.Background(), "https://a9.com/cleared", 100); err != nil {
		t.Fatal(err)
	}
	dials = 0
	manager.fetchEngines = []FetchEngine{
		&mockFetchEngine{name: "curl", err: unreachable, onFetch: func() { dials++ }},
	}
	for i := 0; i < 2; i++ {
		if _, _, err := manager.FetchURLWithDiagnostics(context.Background(), "https://a9.com/n"+fmt.Sprint(i), 100); err == nil || dials != i+1 {
			t.Fatalf("closed breaker did not dial again: err=%v dials=%d", err, dials)
		}
	}
	if err := CheckDomainCooldown(rawURL); err != nil {
		t.Fatalf("two post-success failures cooled the host: %v", err)
	}
}

func TestFetchURLOnlyDirectEnginesAreAttributedToTheHost(t *testing.T) {
	clearProxyEnv(t)
	ResetDomainCooldownForTest()
	t.Cleanup(ResetDomainCooldownForTest)
	const rawURL = "https://a9.com/paper"

	fetchTimes := func(engines []FetchEngine, n int) {
		manager := NewManager(DefaultSearchConfig())
		manager.fetchEngines = engines
		for i := 0; i < n; i++ {
			_, _, _ = manager.FetchURLWithDiagnostics(context.Background(), rawURL, 100)
		}
	}
	// Jina Reader and Defuddle timing out says nothing about a9.com (a deadline ends
	// the chain, so each is tried alone). An untagged curl error (TLS, exit 52, ...)
	// does not count either.
	fetchTimes([]FetchEngine{&mockFetchEngine{name: "jina", err: fmt.Errorf("jina fetch failed: %w", context.DeadlineExceeded)}}, domainFailureThreshold+2)
	fetchTimes([]FetchEngine{&mockFetchEngine{name: "defuddle", err: fmt.Errorf("defuddle fetch failed: %w", context.DeadlineExceeded)}}, domainFailureThreshold+2)
	fetchTimes([]FetchEngine{
		&mockFetchEngine{name: "jina", err: errors.New("jina fetch failed (status=error, bytes_read=0): exit status 7")},
		&mockFetchEngine{name: "defuddle", err: errors.New("defuddle fetch failed (status=error, bytes_read=0): exit status 1")},
		&mockFetchEngine{name: "curl", err: errors.New("curl fetch failed (status=error, bytes_read=0): exit status 60")},
	}, domainFailureThreshold+2)
	if err := CheckDomainCooldown(rawURL); err != nil {
		t.Fatalf("third-party or untagged failures tripped the target: %v", err)
	}

	// Bytes that arrived before a transfer broke show the host answered: that is
	// not a failure, and it clears the streak.
	unreachable := &hostUnreachableError{err: dnsFailure}
	fetchTimes([]FetchEngine{&mockFetchEngine{name: "curl", err: unreachable}}, domainFailureThreshold-1)
	partial := &partialFetchEngine{result: &FetchResult{Content: "some text", BytesRead: 9, Partial: true}, err: context.DeadlineExceeded}
	fetchTimes([]FetchEngine{partial}, 1)
	fetchTimes([]FetchEngine{&mockFetchEngine{name: "curl", err: unreachable}}, domainFailureThreshold-1)
	if err := CheckDomainCooldown(rawURL); err != nil {
		t.Fatalf("a partial response did not clear the streak: %v", err)
	}

	// Jina fetching the page from its own servers does not show this machine can reach
	// the host, so it must not clear a streak.
	ResetDomainCooldownForTest()
	fetchTimes([]FetchEngine{&mockFetchEngine{name: "curl", err: unreachable}}, domainFailureThreshold-1)
	fetchTimes([]FetchEngine{&mockFetchEngine{name: "jina", result: &FetchResult{Content: "ok via jina", URL: rawURL}}}, 1)
	fetchTimes([]FetchEngine{&mockFetchEngine{name: "curl", err: unreachable}}, 1)
	if err := CheckDomainCooldown(rawURL); err == nil {
		t.Fatal("a Jina success cleared the streak")
	}
	ResetDomainCooldownForTest()

	// The same failures from curl itself, tagged as unreachable, do trip it.
	fetchTimes([]FetchEngine{
		&mockFetchEngine{name: "jina", err: errors.New("jina fetch failed: exit status 7")},
		&mockFetchEngine{name: "curl", err: &hostUnreachableError{err: dnsFailure}},
	}, domainFailureThreshold)
	if err := CheckDomainCooldown(rawURL); err == nil {
		t.Fatal("curl DNS failures did not trip the host")
	}
}

func TestFetchURLProxiedFetchBypassesBreaker(t *testing.T) {
	clearProxyEnv(t)
	ResetDomainCooldownForTest()
	t.Cleanup(ResetDomainCooldownForTest)
	const rawURL = "https://a9.com/paper"
	cfg := DefaultSearchConfig()
	cfg.Proxy = "http://127.0.0.1:1" // dead proxy
	manager := NewManager(cfg)
	dials := 0
	// Whatever curl reports through a dead proxy, the target is not to blame.
	manager.fetchEngines = []FetchEngine{
		&mockFetchEngine{name: "curl", err: &hostUnreachableError{err: errors.New("exit 7")}, onFetch: func() { dials++ }},
	}
	for i := 0; i < domainFailureThreshold+2; i++ {
		if _, _, err := manager.FetchURLWithDiagnostics(context.Background(), rawURL, 100); err == nil {
			t.Fatal("expected failure")
		}
	}
	if dials != domainFailureThreshold+2 {
		t.Fatalf("dials = %d: proxied fetch was blocked by the breaker", dials)
	}
	if err := CheckDomainCooldown(rawURL); err != nil {
		t.Fatalf("dead proxy tripped the target host: %v", err)
	}

	// The same holds for a proxy taken from the environment.
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	manager = NewManager(DefaultSearchConfig())
	manager.fetchEngines = []FetchEngine{
		&mockFetchEngine{name: "curl", err: &hostUnreachableError{err: errors.New("exit 7")}},
	}
	for i := 0; i < domainFailureThreshold+2; i++ {
		_, _, _ = manager.FetchURLWithDiagnostics(context.Background(), rawURL, 100)
	}
	if err := CheckDomainCooldown(rawURL); err != nil {
		t.Fatalf("env proxy failure tripped the target host: %v", err)
	}
}

func TestSharedDomainCooldownHooks(t *testing.T) {
	ResetDomainCooldownForTest()
	t.Cleanup(ResetDomainCooldownForTest)
	now := time.Unix(1_800_000_000, 0).UTC()
	prev := SetDomainCooldownClock(func() time.Time { return now })
	t.Cleanup(func() { SetDomainCooldownClock(prev) })

	rawURL := "https://A9.com:443/a"
	for i := 0; i < 3; i++ {
		if err := CheckDomainCooldown(rawURL); err != nil {
			t.Fatalf("shared breaker tripped early: %v", err)
		}
		RecordDomainOutcome(rawURL, &net.DNSError{Err: "no such host", Name: "a9.com"})
	}
	err := CheckDomainCooldown("https://a9.com/b")
	var cooling *DomainCooldownError
	if !errors.As(err, &cooling) || cooling.Host != "a9.com:443" {
		t.Fatalf("shared cooldown = %v", err)
	}
	RecordDomainOutcome("https://a9.com/c", nil)
	if err := CheckDomainCooldown(rawURL); err != nil {
		t.Fatalf("shared success did not clear: %v", err)
	}
	if err := CheckDomainCooldown("https://other.example/a"); err != nil {
		t.Fatalf("unrelated host: %v", err)
	}
}

// partialFetchEngine reports a result and an error together, like curl does when a
// transfer breaks after some bytes arrived. Named "curl" so the host is attributed.
type partialFetchEngine struct {
	result *FetchResult
	err    error
}

func (e *partialFetchEngine) Name() string { return "curl" }
func (e *partialFetchEngine) Fetch(ctx context.Context, rawURL string, maxChars int) (*FetchResult, error) {
	return e.result, e.err
}

type timeoutNetError struct{}

func (timeoutNetError) Error() string   { return "i/o timeout" }
func (timeoutNetError) Timeout() bool   { return true }
func (timeoutNetError) Temporary() bool { return true }
