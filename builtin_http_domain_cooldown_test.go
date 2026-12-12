package tool

import (
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/yurika0211/luckyagent-tools/search"
)

func TestHTTPRequestDomainCooldownSkipsDial(t *testing.T) {
	search.ResetDomainCooldownForTest()
	t.Cleanup(search.ResetDomainCooldownForTest)
	previousTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previousTransport })
	now := time.Unix(2_000_000_000, 0).UTC()
	prev := search.SetDomainCooldownClock(func() time.Time { return now })
	t.Cleanup(func() { search.SetDomainCooldownClock(prev) })

	const rawURL = "http://A9.COM:80/api"
	dials := 0
	previous := http.DefaultTransport
	http.DefaultTransport = httpTimeoutRoundTripper(func(req *http.Request) (*http.Response, error) {
		dials++
		return nil, &net.DNSError{Err: "no such host", Name: "a9.com", IsNotFound: true}
	})
	t.Cleanup(func() { http.DefaultTransport = previous })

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

	_, err := handleHTTPRequest(map[string]any{"url": "https://a9.com/other", "timeout": 1})
	var cooling *search.DomainCooldownError
	if !errors.As(err, &cooling) || cooling.Host != "a9.com" {
		t.Fatalf("fourth request = %v", err)
	}
	if !strings.Contains(err.Error(), "换源") || dials != 3 {
		t.Fatalf("cooldown dialed or hid the host hint: dials=%d err=%v", dials, err)
	}

	// Another host is independent. A later success clears a9.com.
	http.DefaultTransport = httpTimeoutRoundTripper(func(req *http.Request) (*http.Response, error) {
		dials++
		if req.URL.Hostname() == "example.com" {
			return &http.Response{
				Status:     "200 OK",
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("ok")),
				Request:    req,
			}, nil
		}
		return nil, &net.DNSError{Err: "no such host", Name: req.URL.Hostname(), IsNotFound: true}
	})
	if _, err := handleHTTPRequest(map[string]any{"url": "https://example.com/v", "timeout": 1}); err != nil || dials != 4 {
		t.Fatalf("other host: err=%v dials=%d", err, dials)
	}
	now = now.Add(10 * time.Minute)
	if _, err := handleHTTPRequest(map[string]any{"url": rawURL, "timeout": 1}); err == nil || dials != 5 {
		t.Fatalf("clock did not reopen a9.com: err=%v dials=%d", err, dials)
	}
	http.DefaultTransport = httpTimeoutRoundTripper(func(req *http.Request) (*http.Response, error) {
		dials++
		return &http.Response{
			Status:     "200 OK",
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader("back")),
			Request:    req,
		}, nil
	})
	if _, err := handleHTTPRequest(map[string]any{"url": "http://a9.com/ok", "timeout": 1}); err != nil {
		t.Fatal(err)
	}
	dials = 0
	http.DefaultTransport = httpTimeoutRoundTripper(func(req *http.Request) (*http.Response, error) {
		dials++
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	})
	if _, err := handleHTTPRequest(map[string]any{"url": rawURL, "timeout": 1}); err == nil || dials != 1 {
		t.Fatalf("success did not clear the streak: err=%v dials=%d", err, dials)
	}
}
