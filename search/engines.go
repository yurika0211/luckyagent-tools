// Package search — engine implementations (curl-based, no external Go deps).
package search

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/url"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	utils "github.com/yurika0211/luckyagent-tools/textutil"
)

// Keep transport and HTTP failures separate from valid empty search responses.
// -q prevents local curlrc output options from corrupting the status trailer.
func searchCurl(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "curl", append([]string{"-q", "-w", "\\n%{http_code}"}, args...)...)
	data, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			switch exit.ExitCode() {
			case 6:
				return nil, engineError("dns_failed")
			case 7:
				return nil, engineError("connect_failed")
			case 28:
				return nil, context.DeadlineExceeded
			}
		}
		return nil, reason(err)
	}
	i := bytes.LastIndexByte(data, '\n')
	if i < 0 {
		return nil, invalidResponse
	}
	code, err := strconv.Atoi(string(data[i+1:]))
	if err != nil || code < 100 || code > 599 {
		return nil, invalidResponse
	}
	if code < 200 || code >= 300 {
		return nil, engineError(fmt.Sprintf("http_%d", code))
	}
	return data[:i], nil
}

// ---------------------------------------------------------------------------
// Brave Search API
// ---------------------------------------------------------------------------

func searchWithBrave(ctx context.Context, apiKey, proxy, query string, count int) ([]SearchResult, error) {
	reqURL := fmt.Sprintf("https://api.search.brave.com/res/v1/web/search?q=%s&count=%d",
		urlEncode(query), count)

	args := []string{"-s", "-L", reqURL,
		"-H", "Accept: application/json",
		"-H", "X-Subscription-Token: " + apiKey,
		"--max-time", "10",
	}
	if proxy != "" {
		args = append(args, "--proxy", proxy)
	}

	body, err := searchCurl(ctx, args...)
	if err != nil {
		return nil, err
	}

	var resp struct {
		Web struct {
			Results []struct {
				Title       string `json:"title"`
				URL         string `json:"url"`
				Description string `json:"description"`
			} `json:"results"`
		} `json:"web"`
	}
	if json.Unmarshal(body, &resp) != nil || resp.Web.Results == nil {
		return nil, invalidResponse
	}
	results := make([]SearchResult, 0, len(resp.Web.Results))
	for _, r := range resp.Web.Results {
		results = append(results, SearchResult{Title: r.Title, URL: r.URL, Snippet: r.Description, Source: "brave"})
	}
	return results, nil
}

// ---------------------------------------------------------------------------
// ddgs Python Package
// ---------------------------------------------------------------------------

func searchWithDDGS(ctx context.Context, query string, count int) ([]SearchResult, error) {
	const script = `import json,sys
try:
    from ddgs import DDGS
except ModuleNotFoundError:
    sys.exit(78)
print(json.dumps(DDGS(timeout=10).text(sys.argv[1], max_results=int(sys.argv[2])), ensure_ascii=False))`
	output, err := exec.CommandContext(ctx, "python3", "-c", script, query, strconv.Itoa(count)).Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 78 {
			return nil, missingDependency
		}
		return nil, reason(err)
	}
	var rawResults []map[string]any
	if json.Unmarshal(output, &rawResults) != nil || rawResults == nil {
		return nil, invalidResponse
	}
	results := make([]SearchResult, 0, len(rawResults))
	for _, r := range rawResults {
		title, _ := r["title"].(string)
		href, _ := r["href"].(string)
		body, _ := r["body"].(string)
		results = append(results, SearchResult{Title: title, URL: href, Snippet: body, Source: "ddgs"})
	}
	return results, nil
}

// ---------------------------------------------------------------------------
// DDG Lite (HTML scraping)
// ---------------------------------------------------------------------------

func searchWithDDGLite(ctx context.Context, query string, count int) ([]SearchResult, error) {
	args := []string{"-s", "-L",
		"https://lite.duckduckgo.com/lite/",
		"-d", "q=" + urlEncode(query),
		"-d", "kl=cn-zh",
		"--max-time", "10"}
	body, err := searchCurl(ctx, args...)
	if err != nil {
		return nil, err
	}

	return readDDGLite(string(body), count)
}

func readDDGLite(output string, count int) ([]SearchResult, error) {
	if strings.Contains(output, "challenge-form") || strings.Contains(output, "anomaly-modal") || strings.Contains(output, "confirm this search was made by a human") {
		return nil, challenge
	}
	rows := parseDDGLiteResults(output, count)
	if len(rows) == 0 && !strings.Contains(output, "No results found") && !strings.Contains(output, "no-results") {
		return nil, invalidResponse
	}
	return rows, nil
}

var (
	liteLink    = regexp.MustCompile(`(?is)<a\b([^>]*\sclass=["'](?:result__a|result-link)["'][^>]*)>(.*?)</a>`)
	liteHref    = regexp.MustCompile(`(?i)\shref=["']([^"']+)["']`)
	liteSnippet = regexp.MustCompile(`(?is)<(?:a|td)\b[^>]*\sclass=["'](?:result__snippet|result-snippet)["'][^>]*>(.*?)</(?:a|td)>`)
)

func parseDDGLiteResults(page string, count int) []SearchResult {
	links := liteLink.FindAllStringSubmatch(page, count)
	snippets := liteSnippet.FindAllStringSubmatch(page, count)
	var results []SearchResult
	for i, link := range links {
		href := liteHref.FindStringSubmatch(link[1])
		if href == nil {
			continue
		}
		target := html.UnescapeString(href[1])
		if u, err := url.Parse(target); err == nil && u.Path == "/l/" && (u.Hostname() == "duckduckgo.com" || u.Hostname() == "lite.duckduckgo.com") {
			target = u.Query().Get("uddg")
		}
		r := SearchResult{URL: target, Title: utils.StripHTMLTags(link[2]), Source: "ddg-lite"}
		if i < len(snippets) {
			r.Snippet = utils.StripHTMLTags(snippets[i][1])
		}
		results = append(results, r)
	}
	return results
}

// ---------------------------------------------------------------------------
// SearXNG
// ---------------------------------------------------------------------------

func searchWithSearXNG(ctx context.Context, baseURL, proxy, query string, count int) ([]SearchResult, error) {
	reqURL := fmt.Sprintf("%s/search?q=%s&format=json&limit=%d",
		strings.TrimRight(baseURL, "/"), urlEncode(query), count)

	args := []string{"-s", "-L", reqURL,
		"-H", "User-Agent: RightClaw/1.0",
		"--max-time", "10",
	}
	if proxy != "" {
		args = append(args, "--proxy", proxy)
	}

	body, err := searchCurl(ctx, args...)
	if err != nil {
		return nil, err
	}

	var resp struct {
		Unresponsive []json.RawMessage `json:"unresponsive_engines"`
		Error        any               `json:"error"`
		Results      []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if json.Unmarshal(body, &resp) != nil || resp.Results == nil {
		return nil, invalidResponse
	}
	if len(resp.Results) == 0 && (len(resp.Unresponsive) > 0 || resp.Error != nil) {
		return nil, upstreamUnavailable
	}
	results := make([]SearchResult, 0, len(resp.Results))
	for _, r := range resp.Results {
		results = append(results, SearchResult{Title: r.Title, URL: r.URL, Snippet: r.Content, Source: "searxng"})
	}
	return results, nil
}

// ---------------------------------------------------------------------------
// Exa AI Search
// ---------------------------------------------------------------------------

func searchWithExa(ctx context.Context, apiKey, query string, count int) ([]SearchResult, error) {
	payload, _ := json.Marshal(map[string]any{
		"query":      query,
		"numResults": count,
		"type":       "auto",
		"contents": map[string]any{
			"text": map[string]any{
				"maxCharacters": 200,
			},
		},
	})

	args := []string{"-s", "-L",
		"https://api.exa.ai/search",
		"-H", "Content-Type: application/json",
		"-H", "x-api-key: " + apiKey,
		"-d", string(payload),
		"--max-time", "15"}
	body, err := searchCurl(ctx, args...)
	if err != nil {
		return nil, err
	}

	var resp struct {
		Results []struct {
			Title string  `json:"title"`
			URL   string  `json:"url"`
			Text  string  `json:"text"`
			Score float64 `json:"score"`
		} `json:"results"`
	}
	if json.Unmarshal(body, &resp) != nil || resp.Results == nil {
		return nil, invalidResponse
	}
	results := make([]SearchResult, 0, len(resp.Results))
	for _, r := range resp.Results {
		results = append(results, SearchResult{Title: r.Title, URL: r.URL, Snippet: r.Text, Source: "exa"})
	}
	return results, nil
}

// ---------------------------------------------------------------------------
// Fetch: Defuddle CLI
// ---------------------------------------------------------------------------

func fetchWithDefuddle(ctx context.Context, rawURL string, maxChars int) (*FetchResult, error) {
	ctx, cancel := fetchContext(ctx)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Check if defuddle is available
	if _, err := exec.LookPath("defuddle"); err != nil {
		return nil, fmt.Errorf("defuddle not installed")
	}

	cmd := exec.CommandContext(ctx, "defuddle", "parse", rawURL, "--md")
	cmd.WaitDelay = 100 * time.Millisecond
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = nil

	runErr := cmd.Run()
	output := stdout.String()
	if runErr != nil {
		var partial *FetchResult
		if output != "" {
			partial = &FetchResult{Content: output, URL: rawURL, Source: "defuddle", BytesRead: stdout.Len(), Partial: true}
			limitFetchContent(partial, maxChars)
		}
		return partial, fetchCommandFailure(ctx, "defuddle", runErr, stdout.Len())
	}
	if output == "" {
		return nil, fmt.Errorf("defuddle: empty result")
	}

	result := &FetchResult{
		Content:   output,
		URL:       rawURL,
		Source:    "defuddle",
		BytesRead: stdout.Len(),
	}
	limitFetchContent(result, maxChars)
	return result, nil
}

// ---------------------------------------------------------------------------
// Fetch: Jina Reader
// ---------------------------------------------------------------------------

func fetchWithJina(ctx context.Context, apiKey, proxy, rawURL string, maxChars int) (*FetchResult, error) {
	ctx, cancel := fetchContext(ctx)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	args := []string{"-s", "-L", "--no-buffer",
		"https://r.jina.ai/" + rawURL,
		"-H", "Accept: application/json",
		"-H", "User-Agent: RightClaw/1.0",
		"--max-time", fetchCurlMaxTime(ctx),
	}
	if apiKey != "" {
		args = append(args, "-H", "Authorization: Bearer "+apiKey)
	}
	if proxy != "" {
		args = append(args, "--proxy", proxy)
	}

	cmd := exec.CommandContext(ctx, "curl", args...)
	cmd.WaitDelay = 100 * time.Millisecond
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = nil

	runErr := cmd.Run()
	output := stdout.String()
	if runErr != nil {
		var partial *FetchResult
		if output != "" {
			// A cut-off JSON envelope may not decode. Keep its raw bytes as
			// explicitly partial content rather than discarding the response.
			partial = &FetchResult{Content: output, URL: rawURL, Source: "jina", BytesRead: stdout.Len(), Partial: true}
			limitFetchContent(partial, maxChars)
		}
		return partial, fetchCommandFailure(ctx, "jina", runErr, stdout.Len())
	}
	if output == "" {
		return nil, fmt.Errorf("jina: empty response")
	}

	var resp struct {
		Data struct {
			Title   string `json:"title"`
			Content string `json:"content"`
			URL     string `json:"url"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(output), &resp); err != nil {
		return nil, fmt.Errorf("jina: parse failed: %w", err)
	}

	if resp.Data.Content == "" {
		return nil, fmt.Errorf("jina: no content extracted")
	}

	result := &FetchResult{
		Title:     resp.Data.Title,
		Content:   resp.Data.Content,
		URL:       resp.Data.URL,
		Source:    "jina",
		BytesRead: stdout.Len(),
	}
	limitFetchContent(result, maxChars)
	return result, nil
}

// ---------------------------------------------------------------------------
// Fetch: curl + strip HTML
// ---------------------------------------------------------------------------

func fetchWithCurl(ctx context.Context, proxy, rawURL string, maxChars int) (*FetchResult, error) {
	ctx, cancel := fetchContext(ctx)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	args := []string{"-s", "-L", "--no-buffer", rawURL,
		"-H", "User-Agent: Mozilla/5.0 (Macintosh; Intel Mac OS X 14_7_2) AppleWebKit/537.36",
		"--max-time", fetchCurlMaxTime(ctx),
	}
	if proxy != "" {
		args = append(args, "--proxy", proxy)
	}

	cmd := exec.CommandContext(ctx, "curl", args...)
	cmd.WaitDelay = 100 * time.Millisecond
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = nil

	runErr := cmd.Run()
	output := stdout.String()
	if runErr != nil {
		var partial *FetchResult
		if output != "" {
			partial = &FetchResult{
				Content: utils.NormalizeWhitespace(utils.StripHTMLTags(output)),
				URL:     rawURL, Source: "curl", BytesRead: stdout.Len(), Partial: true,
			}
			limitFetchContent(partial, maxChars)
		}
		failure := fetchCommandFailure(ctx, "curl", runErr, stdout.Len())
		if curlFailureIsHostUnreachable(ctx, runErr, stdout.Len()) {
			failure = &hostUnreachableError{err: failure}
		}
		return partial, failure
	}
	if output == "" {
		return nil, fmt.Errorf("curl: empty response")
	}

	text := utils.StripHTMLTags(output)
	text = utils.NormalizeWhitespace(text)

	if len(text) < 50 {
		return nil, fmt.Errorf("curl: too little content extracted")
	}

	result := &FetchResult{
		Content:   text,
		URL:       rawURL,
		Source:    "curl",
		BytesRead: stdout.Len(),
	}
	limitFetchContent(result, maxChars)
	return result, nil
}

// Standalone engine callers still get a bound; a tool-provided deadline owns
// the entire fallback chain and is never replaced by a fresh per-engine clock.
func fetchContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, 30*time.Second)
}

func fetchCurlMaxTime(ctx context.Context) string {
	deadline, _ := ctx.Deadline()
	seconds := time.Until(deadline).Seconds()
	if seconds < 0.001 {
		seconds = 0.001 // curl interprets zero as unlimited
	}
	return strconv.FormatFloat(seconds, 'f', 3, 64)
}

func fetchCommandFailure(ctx context.Context, engine string, err error, bytesRead int) error {
	if contextErr := ctx.Err(); contextErr != nil {
		err = contextErr
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 28 {
		err = context.DeadlineExceeded
	}
	status := "error"
	if errors.Is(err, context.DeadlineExceeded) {
		status = "timeout"
	}
	if bytesRead > 0 {
		status = "partial"
	}
	return fmt.Errorf("%s fetch failed (status=%s, bytes_read=%d): %w", engine, status, bytesRead, err)
}

// curlFailureIsHostUnreachable decides whether a failed curl run is evidence that the
// target itself is unreachable. Only no-byte failures count: 6 (could not resolve
// host), 7 (could not connect), 28 (timeout) and 56 (connection reset while
// receiving), plus the caller's deadline killing curl. Proxy problems are excluded
// by the caller (proxied fetches are not tracked). TLS errors (35, 51, 58, 60, ...),
// 52 (empty reply), 47 (redirect loop) and HTTP status codes are not counted: the
// host answered. A bad hop of a -L redirect chain is still attributed to the
// requested host; curl does not say which hop failed.
func curlFailureIsHostUnreachable(ctx context.Context, runErr error, bytesRead int) bool {
	if bytesRead > 0 {
		return false
	}
	if contextErr := ctx.Err(); contextErr != nil {
		return errors.Is(contextErr, context.DeadlineExceeded)
	}
	var exit *exec.ExitError
	if !errors.As(runErr, &exit) {
		return false
	}
	switch exit.ExitCode() {
	case 6, 7, 28, 56:
		return true
	}
	return false
}

func limitFetchContent(result *FetchResult, maxChars int) {
	if maxChars > 0 && len(result.Content) > maxChars {
		result.Content = result.Content[:maxChars] + "\n... (truncated)"
		result.Truncated = true
	}
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func urlEncode(s string) string {
	return utils.URLEncode(s)
}

// Ensure unused import hint
var _ = time.Second
