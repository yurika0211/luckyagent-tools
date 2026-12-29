package search

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestSearchFailureFallbackAndCache(t *testing.T) {
	mgr := NewManager(DefaultSearchConfig())
	mgr.searchEngines = []SearchEngine{
		&mockSearchEngine{name: "invalid", results: []SearchResult{{URL: "/relative"}, {URL: "https://user@example.org"}}},
		&mockSearchEngine{name: "offline", err: errors.New("private provider message")},
		&mockSearchEngine{name: "empty"},
	}
	ctx := context.Background()
	for _, deep := range []bool{false, true} {
		var err error
		if deep {
			var dr *DeepSearchResult
			dr, err = mgr.DeepSearch(ctx, "private query", 5)
			if len(dr.Sources) > 0 {
				t.Fatal("non-contributing sources", dr.Sources)
			}
		} else {
			_, err = mgr.QuickSearch(ctx, "private query", 5)
		}
		if err == nil || strings.Contains(err.Error(), "private") || !strings.Contains(err.Error(), "web_search filtered") || !strings.Contains(err.Error(), "empty: no_results") {
			t.Fatalf("deep=%v: %v", deep, err)
		}
	}
	mgr.searchEngines = append(mgr.searchEngines, &mockSearchEngine{name: "working", results: []SearchResult{{URL: "https://example.org"}}})
	got := mgr.QuickSearchDiagnostics(ctx, "private query", 5)
	if got.FromCache || got.Status != SearchSuccess || len(got.Results) != 1 || got.Source != "working" || len(got.Errors) != 3 {
		t.Fatal(got)
	}
	cached := mgr.QuickSearchDiagnostics(ctx, "private query", 5)
	if !cached.FromCache || cached.Status != SearchSuccess || cached.Source != "working" {
		t.Fatal(cached)
	}
}

func TestSearchChallengeAndMalformed(t *testing.T) {
	for _, tc := range []struct {
		page  string
		cause engineError
	}{
		{`<form id="challenge-form"></form>`, challenge},
		{`<h1>Service down</h1>`, invalidResponse},
		{`<h1>No results found</h1>`, "no_results"},
		{`<a href='//duckduckgo.com/l/?uddg=https%3A%2F%2Fexample.org' class='result-link'>Example</a><td class='result-snippet'>Content</td>`, ""},
	} {
		rows, cause := checkResults(readDDGLite(tc.page, 5))
		if cause != tc.cause || cause == "" && (len(rows) != 1 || rows[0].URL != "https://example.org" || rows[0].Snippet != "Content") {
			t.Errorf("%s: %q %#v", tc.page, cause, rows)
		}
	}
}

func TestSearchCurlFailureReasons(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl unavailable")
	}
	t.Setenv("no_proxy", "127.0.0.1")
	for _, tc := range []struct {
		status int
		cause  engineError
	}{{401, "http_401"}, {429, "http_429"}, {502, "http_502"}, {200, invalidResponse}} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "private", tc.status)
		}))
		_, err := NewSearXNGEngine(srv.URL, "").Search(context.Background(), "private", 5)
		srv.Close()
		if err == nil || reason(err) != tc.cause || strings.Contains(err.Error(), "private") {
			t.Errorf("status=%d err=%v", tc.status, err)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	_, err := NewSearXNGEngine(srv.URL, "").Search(ctx, "private", 5)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("timeout: %v", err)
	}
	ctx, cancel = context.WithCancel(context.Background())
	cancel()
	_, err = NewSearXNGEngine(srv.URL, "").Search(ctx, "private", 5)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("cancel: %v", err)
	}
}
