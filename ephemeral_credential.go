package tool

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yurika0211/luckyagent-tools/credentials"
)

const (
	ephemeralCredentialFactoryName = "create_ephemeral_credential_tool"
	ephemeralCredentialToolPrefix  = "tmp_credential_"
	ephemeralCredentialDefaultTTL  = 10 * time.Minute
	ephemeralCredentialMaxTTL      = time.Hour
	ephemeralCredentialMaxBody     = 1 << 20
	ephemeralCredentialMaxOutput   = 1 << 20
)

// UncertainOperationError means a write may have reached the remote side but
// the client did not receive a definitive result. Callers must verify it
// before retrying.
type UncertainOperationError struct {
	Operation string
	Cause     error
}

func (e *UncertainOperationError) Error() string {
	if e == nil {
		return "temporary credential operation result is unknown; verify before retry"
	}
	if e.Cause == nil {
		return fmt.Sprintf("temporary credential operation %q result is unknown; verify before retry", e.Operation)
	}
	return fmt.Sprintf("temporary credential operation %q result is unknown; verify before retry: %v", e.Operation, e.Cause)
}

func (e *UncertainOperationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

var ephemeralTemplateToken = regexp.MustCompile(`\{([A-Za-z][A-Za-z0-9_]*)\}`)

// Kept as a variable so focused tests can use an httptest server without
// weakening the production public-address validation.
var ephemeralCredentialURLValidator = func(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Fragment != "" {
		return errGrant
	}
	return validateFetchURL(raw)
}

// Validate the actual connect address and dial the same IP. No proxy or
// redirect can change the approved recipient of an authentication header.
func credentialDial(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, errGrant
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil || len(ips) == 0 {
		return nil, errGrant
	}
	for _, ip := range ips {
		if ephemeralCredentialURLValidator("https://"+net.JoinHostPort(ip.Unmap().String(), port)) != nil {
			return nil, errGrant
		}
	}
	return (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort(ips[0].String(), port))
}

// EphemeralCredentialToolService creates single-use, run-scoped HTTP
// tools. The generated tool stores only a credential reference; it never
// stores the decrypted credential value.
type EphemeralCredentialToolService struct {
	mu       sync.Mutex
	resolver CredentialProvider
	registry *Registry
	tools    map[string]map[string]*ephemeralCredentialTool
}

type ephemeralCredentialTool struct {
	grant           credentialGrant
	credentialScope string
	scope           string
	name            string
	displayName     string
	description     string
	credentialRef   string
	method          string
	idempotencyKey  string
	urlTemplate     string
	bodyTemplate    string
	authType        string
	headerName      string
	staticHeaders   map[string]string
	parameters      map[string]Param
	expiresAt       time.Time
	maxResponse     int
}

// NewEphemeralCredentialToolService creates the in-memory temporary-tool
// manager. The credential store is opened only for the duration of a call.
func NewEphemeralCredentialToolService(resolver CredentialProvider) *EphemeralCredentialToolService {
	return &EphemeralCredentialToolService{
		resolver: resolver,
		tools:    make(map[string]map[string]*ephemeralCredentialTool),
	}
}

// RegisterTools exposes only the factory. Generated wrappers are hidden from
// the global registry's model list and are added per session by the agent.
func (s *EphemeralCredentialToolService) RegisterTools(r *Registry) {
	if s == nil || r == nil {
		return
	}
	s.mu.Lock()
	s.registry = r
	s.mu.Unlock()
	r.Register(s.factoryTool())
}

// factoryTool is the model-facing tool that creates a temporary credential
// bound HTTP tool after the host's normal approval gate allows the call.
func (s *EphemeralCredentialToolService) factoryTool() *Tool {
	t := &Tool{
		Name:        ephemeralCredentialFactoryName,
		Description: "Create a single-use, run-scoped HTTP tool backed by a stored credential. The credential stays inside the tool executor and is never returned to the model. Use only declarative HTTP templates; no scripts or shell commands.",
		Category:    CatBuiltin,
		Source:      "builtin",
		Permission:  PermApprove,
		Parameters: map[string]Param{
			"credential_ref":     {Type: "string", Description: "Stored credential reference. The secret value must never be supplied as an argument.", Required: true},
			"name":               {Type: "string", Description: "Human-readable operation name. The runtime generates the actual temporary tool name.", Required: true},
			"description":        {Type: "string", Description: "Short description shown to the model when the temporary tool is available.", Required: true},
			"method":             {Type: "string", Description: "HTTP method. GET, HEAD, OPTIONS, POST, PUT, PATCH, and DELETE are supported; mutation methods require approval.", Required: false, Default: "GET"},
			"idempotency_key":    {Type: "string", Description: "Optional stable key for retried writes; sent as Idempotency-Key to compatible servers.", Required: false},
			"url_template":       {Type: "string", Description: "HTTP or HTTPS URL template. Use {parameter} placeholders only in the path or query; the host is fixed at creation time.", Required: true},
			"body_template":      {Type: "string", Description: "Optional JSON template. Use {parameter} placeholders as JSON values, for example {\"query\":{query}}.", Required: false},
			"auth_type":          {Type: "string", Description: "Authentication mode: bearer, api_key, or raw_header.", Required: false, Default: "bearer"},
			"header_name":        {Type: "string", Description: "Header used for raw_header; optional for bearer and api_key.", Required: false},
			"headers_json":       {Type: "string", Description: "Optional static non-sensitive request headers as a JSON object. Authentication headers are rejected here.", Required: false},
			"input_schema":       {Type: "string", Description: "Optional JSON Schema object describing the temporary tool inputs.", Required: false, Default: `{"type":"object","properties":{},"required":[]}`},
			"ttl_seconds":        {Type: "number", Description: "Lifetime in seconds (default 600, maximum 3600).", Required: false, Default: 600},
			"max_response_bytes": {Type: "number", Description: "Maximum response bytes returned by the temporary tool (default 32768, maximum 1048576).", Required: false, Default: 32768},
		},
		ContextDetailedHandler: s.create,
	}
	if _, ok := s.resolver.(RecipeFinder); ok {
		t.Description += " To discover a saved credential recipe first, supply only search_service (exact service or purpose keyword) and optional search_scope. This requires separate approval and grants no access. For creation supply credential_ref, name, description and url_template."
		for _, k := range []string{"credential_ref", "name", "description", "url_template"} {
			p := t.Parameters[k]
			p.Required = false
			t.Parameters[k] = p
		}
		t.Parameters["search_service"] = Param{Type: "string", Description: "Find confirmed metadata for this task. Never submit secrets."}
		t.Parameters["credential_scope"] = Param{Type: "string", Description: "Exact scope for managed HTTP execution, defaults to default."}
		t.Parameters["search_scope"] = Param{Type: "string", Description: "Exact credential scope, defaults to default."}
	}
	return t
}

// VisibleTools returns schemas for temporary tools belonging to one session.
// The wrappers remain hidden from Registry.ListModelVisible so another
// session cannot discover them.
func (s *EphemeralCredentialToolService) VisibleTools(scope string) []map[string]any {
	scope = strings.TrimSpace(scope)
	if s == nil || scope == "" {
		return nil
	}
	names := s.expire(scope, time.Now())
	for _, name := range names {
		s.unregister(name)
	}
	s.mu.Lock()
	items := make([]*ephemeralCredentialTool, 0, len(s.tools[scope]))
	for _, item := range s.tools[scope] {
		if !item.grant.used.Load() {
			items = append(items, item)
		}
	}
	s.mu.Unlock()
	sort.Slice(items, func(i, j int) bool { return items[i].name < items[j].name })
	result := make([]map[string]any, 0, len(items))
	for _, item := range items {
		result = append(result, item.asTool().ToOpenAIFormat())
	}
	return result
}

// RevokeSession removes all temporary tools belonging to a session.
func (s *EphemeralCredentialToolService) RevokeSession(scope string) {
	scope = strings.TrimSpace(scope)
	if s == nil || scope == "" {
		return
	}
	s.mu.Lock()
	items := s.tools[scope]
	delete(s.tools, scope)
	s.mu.Unlock()
	for name := range items {
		s.unregister(name)
	}
}

// Close removes every generated wrapper from the registry.
func (s *EphemeralCredentialToolService) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	var names []string
	for scope, items := range s.tools {
		for name := range items {
			names = append(names, name)
		}
		delete(s.tools, scope)
	}
	s.mu.Unlock()
	for _, name := range names {
		s.unregister(name)
	}
	return nil
}

func (s *EphemeralCredentialToolService) create(exec ExecutionContext, args map[string]any) (ToolCallResult, error) {
	if !approvedCall(exec.Context, ephemeralCredentialFactoryName, args) {
		return ToolCallResult{}, errGrant
	}
	scope := strings.TrimSpace(exec.SessionID)
	if scope == "" {
		return ToolCallResult{}, fmt.Errorf("temporary credential tools require a session")
	}
	if strings.EqualFold(strings.TrimSpace(exec.Source), "autonomy") {
		return ToolCallResult{}, fmt.Errorf("temporary credential tools cannot be created in background autonomy tasks")
	}
	if _, search := args["search_service"]; search {
		finder, ok := s.resolver.(RecipeFinder)
		if !ok || exec.Context == nil {
			return ToolCallResult{}, fmt.Errorf("credential discovery unavailable")
		}
		for k := range args {
			if k != "search_service" && k != "search_scope" {
				return ToolCallResult{}, fmt.Errorf("search and creation require separate approvals")
			}
		}
		result, err := finder.FindRecipe(exec.Context, scope, credentialStringArg(args, "search_service"), credentialStringArg(args, "search_scope"))
		return ToolCallResult{Output: result}, err
	}
	spec, err := parseEphemeralCredentialSpec(args)
	if err != nil {
		return ToolCallResult{}, err
	}
	run := currentRun(exec.Context)
	if run == nil {
		return ToolCallResult{}, errGrant
	}
	s.mu.Lock()
	if s.registry == nil {
		s.mu.Unlock()
		return ToolCallResult{}, fmt.Errorf("temporary credential tool registry is unavailable")
	}
	name, err := randomEphemeralToolName()
	if err != nil {
		s.mu.Unlock()
		return ToolCallResult{}, err
	}
	item := &ephemeralCredentialTool{
		grant:           credentialGrant{template: publicCallDigest(args), run: run, source: exec.Source, user: exec.UserID},
		credentialScope: credentialStringArg(args, "credential_scope"), scope: scope, name: name, displayName: spec.displayName, description: spec.description,
		credentialRef: spec.credentialRef, method: spec.method, idempotencyKey: spec.idempotencyKey, urlTemplate: spec.urlTemplate,
		bodyTemplate: spec.bodyTemplate, authType: spec.authType, headerName: spec.headerName,
		staticHeaders: spec.staticHeaders, parameters: spec.parameters, expiresAt: time.Now().Add(spec.ttl),
		maxResponse: spec.maxResponse,
	}
	s.tools[scope] = appendEphemeralTool(s.tools[scope], item)
	registry := s.registry
	s.mu.Unlock()
	registry.Register(item.asToolBound(s))
	context.AfterFunc(run.lifetime, func() { s.removeGrant(scope, name) })
	if run.lifetime.Err() != nil {
		s.removeGrant(scope, name)
		return ToolCallResult{}, errGrant
	}
	return ToolCallResult{Output: fmt.Sprintf("Temporary credential tool created. tool_name=%s name=%s credential_ref=%s idempotency_key=%s expires_at=%s", item.name, item.displayName, item.credentialRef, item.idempotencyKey, item.expiresAt.UTC().Format(time.RFC3339))}, nil
}

type parsedEphemeralSpec struct {
	displayName    string
	description    string
	credentialRef  string
	method         string
	idempotencyKey string
	urlTemplate    string
	bodyTemplate   string
	authType       string
	headerName     string
	staticHeaders  map[string]string
	parameters     map[string]Param
	ttl            time.Duration
	maxResponse    int
}

func parseEphemeralCredentialSpec(args map[string]any) (parsedEphemeralSpec, error) {
	var spec parsedEphemeralSpec
	spec.displayName = strings.TrimSpace(credentialStringArg(args, "name"))
	spec.description = strings.TrimSpace(credentialStringArg(args, "description"))
	if spec.displayName == "" || len(spec.displayName) > 120 {
		return spec, fmt.Errorf("name is required and must be at most 120 characters")
	}
	if spec.description == "" || len(spec.description) > 500 {
		return spec, fmt.Errorf("description is required and must be at most 500 characters")
	}
	var err error
	spec.credentialRef, err = credentials.ValidateID(credentialStringArg(args, "credential_ref"))
	if err != nil {
		return spec, err
	}
	spec.method = strings.ToUpper(strings.TrimSpace(credentialStringArg(args, "method")))
	if spec.method == "" {
		spec.method = http.MethodGet
	}
	if err := validateHTTPMethod(spec.method, true); err != nil {
		return spec, err
	}
	spec.idempotencyKey = strings.TrimSpace(credentialStringArg(args, "idempotency_key"))
	if len(spec.idempotencyKey) > 200 || strings.ContainsAny(spec.idempotencyKey, "\r\n") {
		return spec, fmt.Errorf("idempotency_key must be at most 200 characters without newlines")
	}
	spec.urlTemplate = strings.TrimSpace(credentialStringArg(args, "url_template"))
	if err := validateEphemeralURLTemplate(spec.urlTemplate); err != nil {
		return spec, err
	}
	spec.bodyTemplate = strings.TrimSpace(credentialStringArg(args, "body_template"))
	if len(spec.bodyTemplate) > ephemeralCredentialMaxBody {
		return spec, fmt.Errorf("body_template exceeds %d bytes", ephemeralCredentialMaxBody)
	}
	spec.authType = strings.ToLower(strings.TrimSpace(credentialStringArg(args, "auth_type")))
	if spec.authType == "" {
		spec.authType = "bearer"
	}
	switch spec.authType {
	case "bearer":
		spec.headerName = "Authorization"
	case "api_key":
		spec.headerName = "X-API-Key"
	case "raw_header":
		spec.headerName = strings.TrimSpace(credentialStringArg(args, "header_name"))
		if spec.headerName == "" {
			return spec, fmt.Errorf("header_name is required for raw_header")
		}
	default:
		return spec, fmt.Errorf("auth_type must be bearer, api_key, or raw_header")
	}
	if err := validateCredentialHeaderName(spec.headerName); err != nil {
		return spec, err
	}
	spec.staticHeaders, err = parseStaticHeaders(credentialStringArg(args, "headers_json"))
	if err != nil {
		return spec, err
	}
	spec.parameters, err = parseEphemeralInputSchema(credentialStringArg(args, "input_schema"))
	if err != nil {
		return spec, err
	}
	if err := validateTemplateParameters(spec.urlTemplate, spec.bodyTemplate, spec.parameters); err != nil {
		return spec, err
	}
	ttlSeconds := credentialIntArg(args, "ttl_seconds", int(ephemeralCredentialDefaultTTL/time.Second))
	if ttlSeconds <= 0 || ttlSeconds > int(ephemeralCredentialMaxTTL/time.Second) {
		return spec, fmt.Errorf("ttl_seconds must be between 1 and %d", int(ephemeralCredentialMaxTTL/time.Second))
	}
	spec.ttl = time.Duration(ttlSeconds) * time.Second
	spec.maxResponse = credentialIntArg(args, "max_response_bytes", 32<<10)
	if spec.maxResponse <= 0 || spec.maxResponse > ephemeralCredentialMaxOutput {
		return spec, fmt.Errorf("max_response_bytes must be between 1 and %d", ephemeralCredentialMaxOutput)
	}
	return spec, nil
}

func (s *EphemeralCredentialToolService) execute(exec ExecutionContext, scope, name string, args map[string]any) (ToolCallResult, error) {
	if !approvedCall(exec.Context, name, args) {
		return ToolCallResult{}, errGrant
	}
	if strings.EqualFold(strings.TrimSpace(exec.Source), "autonomy") {
		return ToolCallResult{}, fmt.Errorf("temporary credential tools cannot run in background autonomy tasks")
	}
	if err := rejectEphemeralSecretArguments(args); err != nil {
		return ToolCallResult{}, err
	}
	item, err := s.lookup(scope, name)
	if err != nil {
		return ToolCallResult{}, err
	}
	if err := item.grant.claim(exec, item.expiresAt, args, item.parameters); err != nil {
		return ToolCallResult{}, err
	}
	defer s.removeGrant(scope, name)
	rawURL, err := renderURLTemplate(item.urlTemplate, args, item.parameters)
	if err != nil {
		return ToolCallResult{}, err
	}
	if err := ephemeralCredentialURLValidator(rawURL); err != nil {
		return ToolCallResult{}, errGrant
	}
	body, err := renderJSONTemplate(item.bodyTemplate, args, item.parameters)
	if err != nil {
		return ToolCallResult{}, err
	}
	if len(body) > ephemeralCredentialMaxBody {
		return ToolCallResult{}, fmt.Errorf("rendered request body exceeds %d bytes", ephemeralCredentialMaxBody)
	}
	requestCtx := exec.Context
	if requestCtx == nil {
		requestCtx = context.Background()
	}
	requestCtx, cancel := context.WithDeadline(requestCtx, item.expiresAt)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, item.method, rawURL, strings.NewReader(body))
	if err != nil {
		return ToolCallResult{}, errGrant
	}
	for key, value := range item.staticHeaders {
		req.Header.Set(key, value)
	}
	if item.idempotencyKey != "" && item.method != http.MethodGet && item.method != http.MethodHead && item.method != http.MethodOptions {
		req.Header.Set("Idempotency-Key", item.idempotencyKey)
	}
	req.Header.Set("User-Agent", "luckyagent-ephemeral-credential-tool")
	client := &http.Client{
		Timeout:       60 * time.Second,
		Transport:     &http.Transport{DisableKeepAlives: true, DialContext: credentialDial},
		CheckRedirect: func(*http.Request, []*http.Request) error { return errGrant },
	}

	var output string
	resolver := credentialResolver{provider: s.resolver}
	resolve := resolver.withCredential
	if provider, ok := s.resolver.(HTTPOnlyProvider); ok {
		resolve = func(ctx context.Context, ref string, use func([]byte) error) error {
			return provider.WithHTTP(ctx, ref, req, client, item.authType, item.credentialScope, use)
		}
	}
	err = resolve(requestCtx, item.credentialRef, func(secret []byte) error {
		if _, err := s.lookup(item.scope, item.name); err != nil {
			return err
		}
		if err := requestCtx.Err(); err != nil {
			return err
		}
		value := string(secret)
		switch item.authType {
		case "bearer":
			req.Header.Set(item.headerName, "Bearer "+value)
		case "api_key", "raw_header":
			req.Header.Set(item.headerName, value)
		}
		defer req.Header.Del(item.headerName)
		resp, requestErr := client.Do(req)
		if requestErr != nil {
			if requestCtx.Err() != nil && item.method != http.MethodGet && item.method != http.MethodHead && item.method != http.MethodOptions {
				return &UncertainOperationError{Operation: item.displayName, Cause: requestCtx.Err()}
			}
			return fmt.Errorf("temporary credential request failed")
		}
		defer resp.Body.Close()
		data, readErr := io.ReadAll(io.LimitReader(resp.Body, int64(item.maxResponse)+6*int64(len(secret))+1))
		if readErr != nil {
			return fmt.Errorf("temporary credential response unavailable")
		}
		truncated := len(data) > item.maxResponse
		// Read one token beyond the limit so a reflected credential that
		// crosses the truncation boundary cannot expose its prefix.
		data = []byte(scrubCredentialOutput(string(data), secret))
		if len(data) > item.maxResponse {
			data = data[:item.maxResponse]
		}
		output = strings.ReplaceAll(formatEphemeralHTTPResult(resp, data, truncated), value, "[REDACTED_CREDENTIAL]")
		return nil
	})
	if err != nil {
		return ToolCallResult{}, err
	}
	return ToolCallResult{Output: output}, nil
}

func rejectEphemeralSecretArguments(args map[string]any) error {
	for key := range args {
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "value", "secret", "password", "token", "api_key", "apikey", "credential":
			return fmt.Errorf("temporary credential tool arguments cannot contain secret field %q", key)
		}
	}
	return nil
}

func (s *EphemeralCredentialToolService) lookup(scope, name string) (*ephemeralCredentialTool, error) {
	if strings.TrimSpace(scope) == "" {
		return nil, fmt.Errorf("temporary credential tool requires a session")
	}
	if strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("temporary credential tool name is required")
	}
	expired := s.expire(scope, time.Now())
	for _, item := range expired {
		s.unregister(item)
	}
	s.mu.Lock()
	item := s.tools[scope][name]
	s.mu.Unlock()
	if item == nil {
		return nil, fmt.Errorf("temporary credential tool %q is not available in this session", name)
	}
	return item, nil
}

func (s *EphemeralCredentialToolService) expire(scope string, now time.Time) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	items := s.tools[scope]
	if len(items) == 0 {
		return nil
	}
	var expired []string
	for name, item := range items {
		if !now.Before(item.expiresAt) || item.grant.run == nil || item.grant.run.lifetime.Err() != nil {
			delete(items, name)
			expired = append(expired, name)
		}
	}
	if len(items) == 0 {
		delete(s.tools, scope)
	}
	return expired
}

func (s *EphemeralCredentialToolService) unregister(name string) {
	if s == nil || s.registry == nil || strings.TrimSpace(name) == "" {
		return
	}
	s.registry.Unregister(name)
}

func appendEphemeralTool(items map[string]*ephemeralCredentialTool, item *ephemeralCredentialTool) map[string]*ephemeralCredentialTool {
	if items == nil {
		items = make(map[string]*ephemeralCredentialTool)
	}
	items[item.name] = item
	return items
}

func (e *ephemeralCredentialTool) asTool() *Tool {
	return &Tool{
		Name:            e.name,
		Description:     e.description,
		Parameters:      e.parameters,
		Category:        CatBuiltin,
		Source:          "ephemeral_credential",
		Permission:      PermApprove,
		ParallelSafe:    false,
		HiddenFromModel: true,
		ContextDetailedHandler: func(exec ExecutionContext, args map[string]any) (ToolCallResult, error) {
			return nilEphemeralServiceResult(), fmt.Errorf("temporary credential wrapper is detached")
		},
	}
}

// nilEphemeralServiceResult keeps the wrapper construction explicit; the
// service replaces this handler with a bound closure before registration.
func nilEphemeralServiceResult() ToolCallResult { return ToolCallResult{} }

type credentialResolver struct{ provider CredentialProvider }

func (r credentialResolver) withCredential(ctx context.Context, ref string, fn func([]byte) error) error {
	if r.provider == nil {
		return fmt.Errorf("credential home directory is unavailable")
	}
	return r.provider.WithCredential(ctx, ref, fn)
}

func randomEphemeralToolName() (string, error) {
	buf := make([]byte, 5)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate temporary credential tool id: %w", err)
	}
	return ephemeralCredentialToolPrefix + hex.EncodeToString(buf), nil
}

func credentialStringArg(args map[string]any, key string) string {
	if args == nil {
		return ""
	}
	value, _ := args[key].(string)
	return value
}

func credentialIntArg(args map[string]any, key string, fallback int) int {
	if args == nil {
		return fallback
	}
	switch value := args[key].(type) {
	case int:
		return value
	case int64:
		return int(value)
	case float64:
		return int(value)
	case json.Number:
		if n, err := strconv.Atoi(string(value)); err == nil {
			return n
		}
	}
	return fallback
}

func validateEphemeralURLTemplate(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return fmt.Errorf("url_template is required")
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return fmt.Errorf("url_template must be an absolute HTTP or HTTPS URL")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("url_template must use http or https")
	}
	if strings.Contains(parsed.Host, "{") || strings.Contains(parsed.Host, "}") {
		return fmt.Errorf("url_template host cannot contain parameters")
	}
	if parsed.User != nil {
		return fmt.Errorf("url_template cannot contain user info")
	}
	return nil
}

func parseEphemeralInputSchema(raw string) (map[string]Param, error) {
	if strings.TrimSpace(raw) == "" {
		return map[string]Param{}, nil
	}
	var schema struct {
		Type       string                    `json:"type"`
		Properties map[string]map[string]any `json:"properties"`
		Required   []string                  `json:"required"`
	}
	if err := json.Unmarshal([]byte(raw), &schema); err != nil {
		return nil, fmt.Errorf("parse input_schema: %w", err)
	}
	if schema.Type != "" && schema.Type != "object" {
		return nil, fmt.Errorf("input_schema.type must be object")
	}
	if len(schema.Properties) > 32 {
		return nil, fmt.Errorf("input_schema supports at most 32 parameters")
	}
	required := make(map[string]struct{}, len(schema.Required))
	for _, name := range schema.Required {
		required[strings.TrimSpace(name)] = struct{}{}
	}
	result := make(map[string]Param, len(schema.Properties))
	for name, rawDef := range schema.Properties {
		if !validEphemeralParameterName(name) {
			return nil, fmt.Errorf("invalid input parameter name %q", name)
		}
		typeName, _ := rawDef["type"].(string)
		if typeName == "" {
			typeName = "string"
		}
		switch typeName {
		case "string", "number", "integer", "boolean", "array", "object":
		default:
			return nil, fmt.Errorf("unsupported input parameter type %q", typeName)
		}
		description, _ := rawDef["description"].(string)
		schemaFields := make(map[string]any)
		for key, value := range rawDef {
			if key != "type" && key != "description" && key != "default" {
				schemaFields[key] = value
			}
		}
		_, isRequired := required[name]
		result[name] = Param{Type: typeName, Description: description, Required: isRequired, Schema: schemaFields}
	}
	return result, nil
}

func parseStaticHeaders(raw string) (map[string]string, error) {
	if strings.TrimSpace(raw) == "" {
		return map[string]string{}, nil
	}
	var headers map[string]string
	if err := json.Unmarshal([]byte(raw), &headers); err != nil {
		return nil, fmt.Errorf("parse headers_json: %w", err)
	}
	if len(headers) > 32 {
		return nil, fmt.Errorf("at most 32 static headers are allowed")
	}
	for name, value := range headers {
		if err := validateRequestHeader(name, value); err != nil {
			return nil, err
		}
		if sensitiveHeader(name) || routingHeader(name) {
			return nil, fmt.Errorf("static header cannot carry credentials")
		}
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "authorization", "cookie", "set-cookie", "proxy-authorization", "x-api-key", "x-auth-token":
			return nil, fmt.Errorf("static header %q cannot carry credentials", name)
		}
	}
	return headers, nil
}

var credentialHeaderName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9-]{0,126}$`)

func routingHeader(name string) bool {
	if !credentialHeaderName.MatchString(name) {
		return true
	}
	lower := strings.ToLower(name)
	switch lower {
	case "forwarded", "te", "upgrade", "trailer", "x-original-url", "x-rewrite-url", "x-http-method", "x-http-method-override", "x-method-override":
		return true
	}
	return strings.HasPrefix(lower, "proxy-") || strings.HasPrefix(lower, "x-forwarded-")
}

func validateCredentialHeaderName(name string) error {
	if routingHeader(name) {
		return errGrant
	}
	if err := validateRequestHeader(name, "placeholder"); err != nil {
		return err
	}
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "host", "cookie", "set-cookie", "proxy-authorization", "content-length", "transfer-encoding", "connection", "upgrade", "te", "trailer", "origin", "referer", "forwarded", "user-agent", "proxy-connection":
		return fmt.Errorf("credential header %q is not allowed", name)
	}
	return nil
}

func validateTemplateParameters(urlTemplate, bodyTemplate string, parameters map[string]Param) error {
	for _, template := range []string{urlTemplate, bodyTemplate} {
		for _, match := range ephemeralTemplateToken.FindAllStringSubmatch(template, -1) {
			if _, ok := parameters[match[1]]; !ok {
				return fmt.Errorf("template parameter %q is missing from input_schema", match[1])
			}
		}
	}
	return nil
}

func validEphemeralParameterName(name string) bool {
	if len(name) == 0 || len(name) > 64 {
		return false
	}
	for i, r := range name {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (i > 0 && r >= '0' && r <= '9') || (i > 0 && r == '_') {
			continue
		}
		return false
	}
	return true
}

func renderURLTemplate(template string, args map[string]any, parameters map[string]Param) (string, error) {
	var firstErr error
	rendered := ephemeralTemplateToken.ReplaceAllStringFunc(template, func(token string) string {
		name := strings.TrimSuffix(strings.TrimPrefix(token, "{"), "}")
		value, ok := args[name]
		if !ok || value == nil {
			firstErr = fmt.Errorf("missing temporary tool parameter %q", name)
			return token
		}
		if _, ok := parameters[name]; !ok {
			firstErr = fmt.Errorf("unknown temporary tool parameter %q", name)
			return token
		}
		text := fmt.Sprint(value)
		if text == "." || text == ".." || strings.ContainsAny(text, "/\\\r\n") {
			firstErr = errGrant
			return ""
		}
		return strings.ReplaceAll(url.QueryEscape(text), "+", "%20")
	})
	if firstErr != nil {
		return "", firstErr
	}
	return rendered, nil
}

func renderJSONTemplate(template string, args map[string]any, parameters map[string]Param) (string, error) {
	if strings.TrimSpace(template) == "" {
		return "", nil
	}
	var firstErr error
	rendered := ephemeralTemplateToken.ReplaceAllStringFunc(template, func(token string) string {
		name := strings.TrimSuffix(strings.TrimPrefix(token, "{"), "}")
		value, ok := args[name]
		if !ok || value == nil {
			firstErr = fmt.Errorf("missing temporary tool parameter %q", name)
			return token
		}
		if _, ok := parameters[name]; !ok {
			firstErr = fmt.Errorf("unknown temporary tool parameter %q", name)
			return token
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			firstErr = fmt.Errorf("encode temporary tool parameter %q: %w", name, err)
			return token
		}
		return string(encoded)
	})
	if firstErr != nil {
		return "", firstErr
	}
	if !json.Valid([]byte(rendered)) {
		return "", fmt.Errorf("body_template must render valid JSON; use placeholders as JSON values")
	}
	return rendered, nil
}

func formatEphemeralHTTPResult(resp *http.Response, data []byte, truncated bool) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("HTTP %d %s\n", resp.StatusCode, http.StatusText(resp.StatusCode)))
	// No caller-controlled status text, response headers or cookies.
	if truncated {
		b.WriteString("[response truncated]\n")
	}
	b.WriteString("\n")
	b.Write(data)
	return b.String()
}

func (e *ephemeralCredentialTool) asToolBound(service *EphemeralCredentialToolService) *Tool {
	t := e.asTool()
	t.ContextDetailedHandler = func(exec ExecutionContext, args map[string]any) (ToolCallResult, error) {
		if strings.TrimSpace(exec.SessionID) != e.scope {
			return ToolCallResult{}, fmt.Errorf("temporary credential tool %q is not available in this session", e.name)
		}
		return service.execute(exec, e.scope, e.name, args)
	}
	return t
}

func (s *EphemeralCredentialToolService) removeGrant(scope, name string) {
	s.mu.Lock()
	delete(s.tools[scope], name)
	if len(s.tools[scope]) == 0 {
		delete(s.tools, scope)
	}
	registry := s.registry
	s.mu.Unlock()
	if registry != nil {
		registry.Unregister(name)
	}
}

// GrantConstraint returns only the public reference and the exact template
// fingerprint of a currently usable grant. It cannot create or consume one.
func (s *EphemeralCredentialToolService) GrantConstraint(ex ExecutionContext, name string) (string, string, string, error) {
	if s == nil {
		return "", "", "", errGrant
	}
	item, err := s.lookup(ex.SessionID, name)
	if err != nil || item.grant.used.Load() || currentRun(ex.Context) != item.grant.run || ex.UserID != item.grant.user || ex.Source != item.grant.source || item.grant.template == "" {
		return "", "", "", errGrant
	}
	return item.credentialRef, item.credentialScope, item.grant.template, nil
}

func sensitiveHeader(k string) bool {
	for _, part := range []string{"token", "secret", "auth", "cookie", "password", "api-key", "apikey", "credential"} {
		if strings.Contains(strings.ToLower(k), part) {
			return true
		}
	}
	return false
}

// GrantTarget returns only the fixed HTTP method and authority, never a
// request body, URL parameters or authentication material.
func (s *EphemeralCredentialToolService) GrantTarget(ex ExecutionContext, name string) string {
	if _, _, _, err := s.GrantConstraint(ex, name); err != nil {
		return ""
	}
	item, err := s.lookup(ex.SessionID, name)
	if err != nil {
		return ""
	}
	target, err := url.Parse(item.urlTemplate)
	if err != nil {
		return ""
	}
	return item.method + " " + target.Scheme + "://" + target.Host
}
