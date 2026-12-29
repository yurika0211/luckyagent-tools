package tool

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestEphemeralCredentialToolInjectsAndRedactsSecret(t *testing.T) {
	run, finish := BeginCredentialRun(context.Background())
	defer finish()
	provider := testCredentialProvider{}

	var gotAuthorization string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuthorization = r.Header.Get("Authorization")
		_, _ = w.Write([]byte("echoed super-secret"))
	}))
	defer server.Close()

	oldValidator := ephemeralCredentialURLValidator
	ephemeralCredentialURLValidator = func(string) error { return nil }
	defer func() { ephemeralCredentialURLValidator = oldValidator }()

	service := NewEphemeralCredentialToolService(provider)
	registry := NewRegistry()
	service.RegisterTools(registry)
	created, err := service.create(ExecutionContext{Context: run, SessionID: "session-a"}, map[string]any{
		"credential_ref": "github-main",
		"name":           "get-user",
		"description":    "Read the current user",
		"url_template":   server.URL + "/user",
		"auth_type":      "bearer",
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(created.Output, "super-secret") {
		t.Fatalf("creation output leaked secret: %s", created.Output)
	}
	name := parseTemporaryToolName(t, created.Output)
	generated, ok := registry.Get(name)
	if !ok || generated == nil {
		t.Fatalf("generated tool %q was not registered", name)
	}

	result, err := generated.ContextDetailedHandler(ExecutionContext{Context: run, SessionID: "session-a"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if gotAuthorization != "Bearer super-secret" {
		t.Fatalf("authorization = %q", gotAuthorization)
	}
	if strings.Contains(result.Output, "super-secret") {
		t.Fatalf("tool result leaked secret: %s", result.Output)
	}
	if !strings.Contains(result.Output, "[REDACTED_CREDENTIAL]") {
		t.Fatalf("tool result was not redacted: %s", result.Output)
	}
	if _, err := generated.ContextDetailedHandler(ExecutionContext{Context: run, SessionID: "session-a"}, map[string]any{"token": "should-not-be-passed"}); err == nil {
		t.Fatal("temporary tool accepted a secret-shaped argument")
	}

	if _, err := generated.ContextDetailedHandler(ExecutionContext{Context: run, SessionID: "session-b"}, nil); err == nil {
		t.Fatal("temporary tool was callable from another session")
	}
}

func TestEphemeralCredentialToolSendsIdempotencyKeyForWrites(t *testing.T) {
	run, finish := BeginCredentialRun(context.Background())
	defer finish()
	provider := testCredentialProvider{}
	var gotKey string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("Idempotency-Key")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("created"))
	}))
	defer server.Close()
	oldValidator := ephemeralCredentialURLValidator
	ephemeralCredentialURLValidator = func(string) error { return nil }
	defer func() { ephemeralCredentialURLValidator = oldValidator }()

	service := NewEphemeralCredentialToolService(provider)
	registry := NewRegistry()
	service.RegisterTools(registry)
	created, err := service.create(ExecutionContext{Context: run, SessionID: "session-write"}, map[string]any{
		"credential_ref": "github-main", "name": "create", "description": "Create a resource",
		"method": "POST", "url_template": server.URL + "/resource", "idempotency_key": "operation-123",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(created.Output, "idempotency_key=operation-123") {
		t.Fatalf("creation output did not expose the retry key: %s", created.Output)
	}
	name := parseTemporaryToolName(t, created.Output)
	generated, ok := registry.Get(name)
	if !ok {
		t.Fatal("generated tool missing")
	}
	if _, err := generated.ContextDetailedHandler(ExecutionContext{Context: run, SessionID: "session-write"}, nil); err != nil {
		t.Fatal(err)
	}
	if gotKey != "operation-123" {
		t.Fatalf("Idempotency-Key = %q", gotKey)
	}
}

func TestUncertainOperationErrorRequiresVerification(t *testing.T) {
	err := &UncertainOperationError{Operation: "create-resource", Cause: context.DeadlineExceeded}
	if !strings.Contains(err.Error(), "unknown") || !strings.Contains(err.Error(), "verify before retry") {
		t.Fatalf("unexpected uncertainty error: %v", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("uncertainty error did not preserve the cause")
	}
}

func TestEphemeralCredentialToolExpiresAndRevokes(t *testing.T) {
	run, finish := BeginCredentialRun(context.Background())
	defer finish()
	service := NewEphemeralCredentialToolService(testCredentialProvider{})
	registry := NewRegistry()
	service.RegisterTools(registry)
	created, err := service.create(ExecutionContext{Context: run, SessionID: "session-a"}, map[string]any{
		"credential_ref": "ref-1",
		"name":           "temporary",
		"description":    "Temporary read",
		"url_template":   "https://example.com/resource",
		"ttl_seconds":    1,
	})
	if err != nil {
		t.Fatal(err)
	}
	name := parseTemporaryToolName(t, created.Output)
	service.mu.Lock()
	service.tools["session-a"][name].expiresAt = time.Now().Add(-time.Second)
	service.mu.Unlock()
	if got := service.VisibleTools("session-a"); len(got) != 0 {
		t.Fatalf("expired temporary tools still visible: %d", len(got))
	}
	if _, ok := registry.Get(name); ok {
		t.Fatalf("expired temporary tool %q still registered", name)
	}

	created, err = service.create(ExecutionContext{Context: run, SessionID: "session-a"}, map[string]any{
		"credential_ref": "ref-1",
		"name":           "temporary-2",
		"description":    "Temporary read",
		"url_template":   "https://example.com/resource",
	})
	if err != nil {
		t.Fatal(err)
	}
	name = parseTemporaryToolName(t, created.Output)
	service.RevokeSession("session-a")
	if _, ok := registry.Get(name); ok {
		t.Fatalf("revoked temporary tool %q still registered", name)
	}
}

func TestEphemeralCredentialToolRejectsSensitiveStaticHeaders(t *testing.T) {
	_, err := parseEphemeralCredentialSpec(map[string]any{
		"credential_ref": "ref-1",
		"name":           "temporary",
		"description":    "Temporary read",
		"url_template":   "https://example.com/resource",
		"headers_json":   `{"Authorization":"should-not-be-here"}`,
	})
	if err == nil || !strings.Contains(err.Error(), "cannot carry credentials") {
		t.Fatalf("expected sensitive header rejection, got %v", err)
	}
}

func parseTemporaryToolName(t *testing.T, output string) string {
	t.Helper()
	for _, field := range strings.Fields(output) {
		if strings.HasPrefix(field, "tool_name=") {
			return strings.TrimPrefix(field, "tool_name=")
		}
	}
	t.Fatalf("tool name missing from output: %s", output)
	return ""
}

type recipeProvider struct{ testCredentialProvider }

func (recipeProvider) FindRecipe(ctx context.Context, session, q, scope string) (string, error) {
	if q != "calendar" {
		return "[]", nil
	}
	return "calendar-read", ctx.Err()
}
func TestCredentialRecipeSeparateSessionApproval(t *testing.T) {
	run, finish := BeginCredentialRun(context.Background())
	defer finish()
	svc := NewEphemeralCredentialToolService(recipeProvider{})
	svc.RegisterTools(NewRegistry())
	args := map[string]any{"search_service": "calendar"}
	exec := ExecutionContext{Context: run, SessionID: "second"}
	if svc.factoryTool().Permission != PermApprove {
		t.Fatal("missing gate")
	}
	result, err := svc.create(exec, args)
	if err != nil || result.Output != "calendar-read" || len(svc.VisibleTools("second")) != 0 {
		t.Fatal("search must not grant a tool")
	}
	args["credential_ref"] = "calendar-read"
	if _, err = svc.create(exec, args); err == nil {
		t.Fatal("combined operation")
	}
	delete(args, "credential_ref")
	exec.Source = "autonomy"
	if _, err = svc.create(exec, args); err == nil {
		t.Fatal("background search")
	}
	exec.Source = ""
	exec.SessionID = ""
	if _, err = svc.create(exec, args); err == nil {
		t.Fatal("anonymous search")
	}
}

func TestCredentialTruncationCannotRevealPrefix(t *testing.T) {
	run, finish := BeginCredentialRun(context.Background())
	defer finish()
	old := ephemeralCredentialURLValidator
	ephemeralCredentialURLValidator = func(string) error { return nil }
	defer func() { ephemeralCredentialURLValidator = old }()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "super-secret")
		_, _ = w.Write([]byte(strings.Repeat("x", 1018) + "super-secret"))
	}))
	defer srv.Close()
	svc := NewEphemeralCredentialToolService(testCredentialProvider{})
	registry := NewRegistry()
	svc.RegisterTools(registry)
	exec := ExecutionContext{Context: run, SessionID: "one"}
	_, err := svc.create(exec, map[string]any{"credential_ref": "github-main", "name": "read", "description": "read", "url_template": srv.URL, "max_response_bytes": 1024})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range svc.tools["one"] {
		result, err := svc.execute(exec, "one", item.name, nil)
		if err != nil || strings.Contains(result.Output, "super") || !strings.Contains(result.Output, "truncated") {
			t.Fatal("reflection at byte limit", err)
		}
		return
	}
	t.Fatal("missing wrapper")
}

func TestGrantRedirectDenied(t *testing.T) {
	ctx, end := BeginCredentialRun(context.Background())
	defer end()
	old := ephemeralCredentialURLValidator
	ephemeralCredentialURLValidator = func(string) error { return nil }
	defer func() { ephemeralCredentialURLValidator = old }()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/approved" {
			t.Error("redirect followed")
		}
		http.Redirect(w, r, "/other?synthetic=PRIVATE", http.StatusFound)
	}))
	defer srv.Close()
	s := NewEphemeralCredentialToolService(testCredentialProvider{})
	s.RegisterTools(NewRegistry())
	ex := ExecutionContext{Context: ctx, SessionID: "test"}
	result, err := s.create(ex, map[string]any{"name": "demo", "description": "check", "url_template": srv.URL + "/approved", "credential_ref": "github-main"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.execute(ex, "test", parseTemporaryToolName(t, result.Output), nil)
	if err == nil || strings.Contains(err.Error(), "PRIVATE") {
		t.Fatal("unsafe redirect response")
	}
	if _, err := renderEphemeralTerminalCommand(`printf 'hello {arg}'`, map[string]any{"arg": "value"}, map[string]Param{"arg": {Type: "string"}}); err == nil {
		t.Fatal("quoted interpolation")
	}
}
