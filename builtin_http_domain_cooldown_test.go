package tool

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-tools/search"
)

// clearProxyEnv hides the developer's proxy variables: the breaker deliberately
// ignores proxied requests, so breaker tests must run without one.
func clearProxyEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(name, "")
	}
}

func okRoundTripper(body string, dials *int) httpTimeoutRoundTripper {
	return func(req *http.Request) (*http.Response, error) {
		*dials++
		return &http.Response{
			Status:     "200 OK",
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	}
}

func TestHTTPRequestDomainCooldownSkipsDial(t *testing.T) {
	clearProxyEnv(t)
	search.ResetDomainCooldownForTest()
	t.Cleanup(search.ResetDomainCooldownForTest)
	now := time.Unix(2_000_000_000, 0).UTC()
	prev := search.SetDomainCooldownClock(func() time.Time { return now })
	t.Cleanup(func() { search.SetDomainCooldownClock(prev) })
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })

	const rawURL = "http://A9.COM:80/api"
	dials := 0
	http.DefaultTransport = httpTimeoutRoundTripper(func(req *http.Request) (*http.Response, error) {
		dials++
		return nil, &net.DNSError{Err: "no such host", Name: "a9.com", IsNotFound: true}
	})

	for i := 0; i < 3; i++ {
		_, err := handleHTTPRequest(map[string]any{"url": rawURL, "timeout": 1})
		if err == nil {
			t.Fatalf("attempt %d succeeded", i+1)
		}
		var cooling *search.DomainCooldownError
		if errors.As(err, &cooling) {
			t.Fatalf("attempt %d cooled before three dials: %v", i+1, err)
		}
	}
	if dials != 3 {
		t.Fatalf("dials = %d, want 3", dials)
	}

	_, err := handleHTTPRequest(map[string]any{"url": "http://a9.com/other", "timeout": 1})
	var cooling *search.DomainCooldownError
	if !errors.As(err, &cooling) || cooling.Host != "a9.com:80" {
		t.Fatalf("fourth request = %v", err)
	}
	if !strings.Contains(err.Error(), "换源") || dials != 3 {
		t.Fatalf("cooldown dialed or hid the host hint: dials=%d err=%v", dials, err)
	}
	// Another port or scheme of the same name is a separate service.
	if _, err := handleHTTPRequest(map[string]any{"url": "https://a9.com/other", "timeout": 1}); err == nil || errors.As(err, &cooling) || dials != 4 {
		t.Fatalf("https://a9.com was cooled by failures on a9.com:80: err=%v dials=%d", err, dials)
	}
	dials = 3

	// Half-open: after the window one probe goes out, and a single failure re-trips.
	now = now.Add(10 * time.Minute)
	if _, err := handleHTTPRequest(map[string]any{"url": rawURL, "timeout": 1}); err == nil || errors.As(err, &cooling) || dials != 4 {
		t.Fatalf("probe was not dialed: err=%v dials=%d", err, dials)
	}
	if _, err := handleHTTPRequest(map[string]any{"url": rawURL, "timeout": 1}); !errors.As(err, &cooling) || dials != 4 {
		t.Fatalf("failed probe did not re-trip: err=%v dials=%d", err, dials)
	}

	// A successful probe closes the breaker.
	now = now.Add(10 * time.Minute)
	http.DefaultTransport = okRoundTripper("back", &dials)
	if _, err := handleHTTPRequest(map[string]any{"url": rawURL, "timeout": 1}); err != nil {
		t.Fatal(err)
	}
	dials = 0
	http.DefaultTransport = httpTimeoutRoundTripper(func(req *http.Request) (*http.Response, error) {
		dials++
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	})
	for i := 0; i < 2; i++ {
		if _, err := handleHTTPRequest(map[string]any{"url": rawURL, "timeout": 1}); err == nil || dials != i+1 {
			t.Fatalf("closed breaker stopped dialing early: err=%v dials=%d", err, dials)
		}
	}
}

func TestHTTPRequestDeadProxyDoesNotTripTargetHost(t *testing.T) {
	clearProxyEnv(t)
	search.ResetDomainCooldownForTest()
	t.Cleanup(search.ResetDomainCooldownForTest)
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })

	const rawURL = "https://a9.com/api"
	dials := 0
	// The transport reports a failed proxy dial the way net/http does.
	http.DefaultTransport = httpTimeoutRoundTripper(func(req *http.Request) (*http.Response, error) {
		dials++
		return nil, &net.OpError{Op: "proxyconnect", Net: "tcp", Err: &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}}
	})
	for i := 0; i < 5; i++ {
		_, err := handleHTTPRequest(map[string]any{"url": rawURL, "timeout": 1})
		if err == nil {
			t.Fatal("expected failure")
		}
		var cooling *search.DomainCooldownError
		if errors.As(err, &cooling) {
			t.Fatalf("dead proxy tripped the target after %d attempts: %v", i, err)
		}
	}
	if dials != 5 {
		t.Fatalf("dials = %d, want 5", dials)
	}

	// With a proxy configured nothing is attributed to the target, whatever the
	// error looks like (a blackholed proxy only ever shows up as a timeout).
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	http.DefaultTransport = httpTimeoutRoundTripper(func(req *http.Request) (*http.Response, error) {
		dials++
		return nil, &net.DNSError{Err: "i/o timeout", Name: "proxy", IsTimeout: true}
	})
	for i := 0; i < 5; i++ {
		_, err := handleHTTPRequest(map[string]any{"url": rawURL, "timeout": 1})
		var cooling *search.DomainCooldownError
		if err == nil || errors.As(err, &cooling) {
			t.Fatalf("proxied request was tracked by the breaker: attempt %d err=%v", i, err)
		}
	}
	if dials != 10 {
		t.Fatalf("dials = %d, want 10", dials)
	}
}

func TestHTTPRequestTimeoutAfterPartialBodyDoesNotTripHost(t *testing.T) {
	clearProxyEnv(t)
	search.ResetDomainCooldownForTest()
	t.Cleanup(search.ResetDomainCooldownForTest)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.WriteString(w, "partial body that arrived before the deadline")
		w.(http.Flusher).Flush()
		<-req.Context().Done()
	}))
	t.Cleanup(server.Close)
	routeHTTPTimeoutTestTo(t, server)

	for i := 0; i < 4; i++ {
		_, err := handleHTTPRequest(map[string]any{"url": httpTimeoutTestURL, "timeout": 1})
		if err == nil {
			t.Fatal("expected a body timeout")
		}
		var cooling *search.DomainCooldownError
		if errors.As(err, &cooling) {
			t.Fatalf("partial-body timeouts tripped the host after %d attempts: %v", i, err)
		}
	}
	if err := search.CheckDomainCooldown(httpTimeoutTestURL); err != nil {
		t.Fatalf("host is cooling: %v", err)
	}
}
