package tool

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yurika0211/luckyagent-tools/sandbox"
)

func TestWebSearchGatewayOutcomes(t *testing.T) {
	// Keep fallback attempts local. No Python, no keys and no external CONNECT.
	useOnlyCurlForWebFetch(t)
	for _, key := range []string{"LH_SEARCH_PROVIDER", "LH_SEARCH_BRAVE_KEY", "LH_SEARCH_EXA_KEY", "LH_SEARCH_SEARXNG_URL", "LH_SEARCH_PROXY", "BRAVE_API_KEY", "EXA_API_KEY"} {
		t.Setenv(key, "")
	}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "proxy-private", http.StatusBadGateway)
	}))
	defer proxy.Close()
	t.Setenv("https_proxy", proxy.URL)
	t.Setenv("no_proxy", "127.0.0.1,localhost")
	ss, err := sandbox.Prepare(sandbox.ModeDev, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	t.Run("caller cancellation stops quick fallback", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("cancelled search contacted an engine")
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer srv.Close()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		reg := NewRegistry()
		reg.Register(WebSearchTool(&WebSearchConfig{Provider: "searxng", BaseURL: srv.URL}))
		got, err := NewGateway(reg).ExecuteWithContext("web_search", map[string]any{"query": "query-private"}, "", ExecutionContext{Context: ctx, Sandbox: ss})
		if got == nil || got.Success || err == nil || !strings.Contains(err.Error(), "searxng: cancelled") || strings.Contains(err.Error(), "ddgs") {
			t.Fatalf("cancelled search: %+v err=%v", got, err)
		}
	})
	for _, tc := range []struct {
		status string
		code   int
		body   string
		reason string
	}{
		{"no_results", 200, `{"results":[]}`, "no_results"},
		{"unavailable", 503, `{"results":[],"error":"body-private"}`, "http_503"},
		{"unavailable", 200, `{"results":[],"unresponsive_engines":[["private","refused"]]}`, "upstream_unavailable"},
		{"unavailable", 200, `{"error":"body-private"}`, "invalid_response"},
		{"filtered", 200, `{"results":[{"url":""},{"url":"javascript:void(0)"}]}`, "filtered"},
		{"success", 200, `{"results":[{"url":"https://example.org","title":"Example"}]}`, ""},
	} {
		t.Run(tc.status+"_"+tc.reason, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.code)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			reg := NewRegistry()
			reg.Register(WebSearchTool(&WebSearchConfig{Provider: "searxng", BaseURL: server.URL}))
			gateway := NewGateway(reg)
			for _, mode := range []string{"quick", "deep"} {
				for _, format := range []string{"text", "json"} {
					got, err := gateway.ExecuteWithContext("web_search", map[string]any{"mode": mode, "format": format, "query": "query-private", "verbose": format == "json"}, "", ExecutionContext{Context: context.Background(), Sandbox: ss})
					ok := tc.status == "success"
					if got == nil || got.Success != ok || (err == nil) != ok {
						t.Fatalf("%s/%s expected %s: %+v err=%v", mode, format, tc.status, got, err)
					}
					if ok {
						if !strings.Contains(got.Output, "example.org") {
							t.Errorf("missing result: %s", got.Output)
						}
					} else {
						if !strings.Contains(err.Error(), tc.status) || !strings.Contains(err.Error(), "searxng: "+tc.reason) {
							t.Errorf("%s/%s wrong reason: %v", mode, format, err)
						}
						for _, want := range []string{"ddgs: dependency_missing", "brave: not_configured"} {
							if !strings.Contains(err.Error(), want) {
								t.Errorf("missing fallback reason %q: %v", want, err)
							}
						}
						for _, secret := range []string{"private", server.URL, "web_fetch"} {
							if strings.Contains(err.Error()+got.Output, secret) {
								t.Errorf("%s/%s unsafe failure: %s %v", mode, format, got.Output, err)
							}
						}
					}
					if format == "json" {
						var response struct {
							Status  string
							Results []any
						}
						if json.Unmarshal([]byte(got.Output), &response) != nil || response.Status != tc.status || response.Results == nil || (len(response.Results) > 0) != ok {
							t.Errorf("wrong JSON: %s", got.Output)
						}
					}
				}
			}
		})
	}
}
