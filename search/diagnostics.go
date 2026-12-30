package search

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"strings"
)

// SearchStatus describes the combined outcome, independent of completion order.
type SearchStatus string

const (
	SearchSuccess     SearchStatus = "success"
	SearchFiltered    SearchStatus = "filtered"
	SearchEmpty       SearchStatus = "no_results"
	SearchUnavailable SearchStatus = "unavailable"
)

// Only forward known codes. Arbitrary engine errors may contain URLs, credentials or queries.
type engineError string

func (e engineError) Error() string { return string(e) }

const (
	notConfigured       engineError = "not_configured"
	missingDependency   engineError = "dependency_missing"
	invalidResponse     engineError = "invalid_response"
	upstreamUnavailable engineError = "upstream_unavailable"
	challenge           engineError = "challenge"
)

func reason(err error) engineError {
	var code engineError
	switch {
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, exec.ErrNotFound):
		return missingDependency
	case errors.As(err, &code):
		return code
	default:
		return "request_failed"
	}
}

// Check links before stopping fallback, caching or counting a source.
func checkResults(rows []SearchResult, err error) ([]SearchResult, engineError) {
	if err != nil {
		return nil, reason(err)
	}
	if len(rows) == 0 {
		return nil, engineError(SearchEmpty)
	}
	valid := make([]SearchResult, 0, len(rows))
	for _, r := range rows {
		r.URL = strings.TrimSpace(r.URL)
		u, e := url.Parse(r.URL)
		if e != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
			continue
		}
		valid = append(valid, r)
	}
	if len(valid) == 0 {
		return nil, engineError(SearchFiltered)
	}
	return valid, ""
}

// Prefer usable results, then rejected links, then confirmed empty responses.
// Keep all per-engine failures even when another engine succeeds.
func (s *SearchStatus) record(name string, cause engineError, diagnostics *[]string) {
	if cause == "" {
		*s = SearchSuccess
		return
	}
	*diagnostics = append(*diagnostics, name+": "+string(cause))
	if *s == SearchSuccess || *s == SearchFiltered {
		return
	}
	switch SearchStatus(cause) {
	case SearchFiltered:
		*s = SearchFiltered
	case SearchEmpty:
		*s = SearchEmpty
	}
}

// Failure includes the reason for callers that discard tool output on errors.
func (s SearchStatus) Failure(diagnostics []string) error {
	switch s {
	case SearchSuccess:
		return nil
	case SearchEmpty, SearchFiltered:
		return fmt.Errorf("web_search %s (%s)", s, strings.Join(diagnostics, ", "))
	default:
		return fmt.Errorf("web_search unavailable: all search engines failed (%s)", strings.Join(diagnostics, ", "))
	}
}
