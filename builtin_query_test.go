package tool

import (
	"database/sql"
	_ "github.com/mattn/go-sqlite3"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHTTPRequestRejectsMutationBodyAndUnsafeHeaders(t *testing.T) {
	r := NewRegistry()
	RegisterBuiltinTools(r)

	if _, err := r.Call("http_request", map[string]any{
		"url":    "https://93.184.216.34/api",
		"method": "POST",
	}); err == nil || !strings.Contains(err.Error(), "allow_mutation") {
		t.Fatalf("expected mutation gate error, got %v", err)
	}

	if _, err := r.Call("http_request", map[string]any{
		"url":            "https://93.184.216.34/api",
		"method":         "POST",
		"allow_mutation": true,
		"body":           strings.Repeat("x", maxHTTPRequestBodyBytes+1),
	}); err == nil || !strings.Contains(err.Error(), "request body") {
		t.Fatalf("expected body size error, got %v", err)
	}

	if _, err := r.Call("http_request", map[string]any{
		"url":          "https://93.184.216.34/api",
		"headers_json": `{"Host":"evil.example"}`,
	}); err == nil || !strings.Contains(err.Error(), "cannot be overridden") {
		t.Fatalf("expected unsafe header error, got %v", err)
	}
}

func TestCSVQueryStreamingProjectionFiltersAndMeta(t *testing.T) {
	r := NewRegistry()
	RegisterBuiltinTools(r)

	tmpDir := t.TempDir()
	csvPath := filepath.Join(tmpDir, "users.csv")
	content := strings.Join([]string{
		"name,role,email,score",
		"Ada,admin,ada@example.com,98",
		"Bob,user,bob@example.net,75",
		"Chen,admin,chen@example.com,88",
		"Drew,user,,64",
		"",
	}, "\n")
	if err := os.WriteFile(csvPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write csv: %v", err)
	}

	result, err := r.Call("data", map[string]any{
		"action":  "csv",
		"path":    csvPath,
		"columns": []any{"name", "email"},
		"filters": []any{
			map[string]any{"column": "role", "op": "eq", "value": "admin"},
			map[string]any{"column": "email", "op": "suffix", "value": "@example.com"},
			map[string]any{"column": "score", "op": "gte", "value": "90"},
		},
		"include_meta": true,
	})
	if err != nil {
		t.Fatalf("csv_query filters: %v", err)
	}
	if !strings.Contains(result, `"name": "Ada"`) || strings.Contains(result, `"name": "Chen"`) {
		t.Fatalf("unexpected filtered result: %q", result)
	}
	if strings.Contains(result, `"role"`) || !strings.Contains(result, `"matched_rows": 1`) {
		t.Fatalf("unexpected projection/meta result: %q", result)
	}
}

func TestCSVQueryDelimiterAndLegacyContains(t *testing.T) {
	r := NewRegistry()
	RegisterBuiltinTools(r)

	tmpDir := t.TempDir()
	tsvPath := filepath.Join(tmpDir, "users.tsv")
	content := "name\trole\temail\nAda\tadmin\tada@example.com\nBob\tuser\tbob@example.net\n"
	if err := os.WriteFile(tsvPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write tsv: %v", err)
	}

	result, err := r.Call("data", map[string]any{
		"action":    "csv",
		"path":      tsvPath,
		"delimiter": `\t`,
		"column":    "email",
		"contains":  "example.net",
	})
	if err != nil {
		t.Fatalf("csv_query tsv: %v", err)
	}
	if !strings.Contains(result, `"name": "Bob"`) || strings.Contains(result, `"name": "Ada"`) {
		t.Fatalf("unexpected tsv result: %q", result)
	}
}

func TestSQLQueryReadOnlyMetadataAndBlob(t *testing.T) {
	r := NewRegistry()
	RegisterBuiltinTools(r)

	dbPath := seedQuerySQLite(t)

	if _, err := r.Call("data", map[string]any{"action": "sql", "path": dbPath, "query": "SELECT name FROM users; DELETE FROM users"}); err == nil {
		t.Fatalf("expected multi-statement query to be rejected")
	}
	if _, err := r.Call("data", map[string]any{"action": "sql", "path": dbPath, "query": "PRAGMA query_only=OFF"}); err == nil {
		t.Fatalf("expected write-like pragma to be rejected")
	}

	result, err := r.Call("data", map[string]any{
		"action":       "sql",
		"path":         dbPath,
		"query":        "SELECT name, avatar FROM users ORDER BY id",
		"limit":        1,
		"include_meta": true,
	})
	if err != nil {
		t.Fatalf("sql_query metadata: %v", err)
	}
	for _, want := range []string{`"columns"`, `"returned_rows": 1`, `"truncated": true`, `"type": "blob"`, `"base64"`} {
		if !strings.Contains(result, want) {
			t.Fatalf("sql_query output missing %s: %q", want, result)
		}
	}
}

func TestDataToolMissingActionListsValidActions(t *testing.T) {
	r := NewRegistry()
	RegisterBuiltinTools(r)

	cases := []map[string]any{
		{},
		{"action": nil},
		{"action": ""},
		{"action": "   "},
	}
	for _, args := range cases {
		_, err := r.Call("data", args)
		if err == nil {
			t.Fatalf("action %v: expected error", args["action"])
		}
		msg := err.Error()
		if strings.Contains(msg, "%!") || strings.Contains(msg, "%!q") {
			t.Fatalf("action %v: error leaked format verb: %q", args["action"], msg)
		}
		for _, action := range []string{"log", "query", "csv", "sql", "schema"} {
			if !strings.Contains(msg, action) {
				t.Fatalf("action %v: error %q missing valid action %s", args["action"], msg, action)
			}
		}
	}
}

func TestDBSchemaWithoutFTS5(t *testing.T) {
	r := NewRegistry()
	RegisterBuiltinTools(r)

	// In-memory file database opened by the stock sqlite3 driver, which is
	// built without SQLITE_ENABLE_FTS5. CREATE VIRTUAL TABLE ... USING fts5
	// cannot run here; the shadow-named tables are ordinary tables whose
	// names match the FTS internals schema used to skip.
	db, err := sql.Open("sqlite3", "file:schema-no-fts5?mode=memory&cache=shared")
	if err != nil {
		t.Fatalf("open memory sqlite: %v", err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`
CREATE TABLE orgs (id INTEGER PRIMARY KEY, name TEXT);
CREATE TABLE users (
	id INTEGER PRIMARY KEY,
	org_id INTEGER REFERENCES orgs(id),
	name TEXT
);
CREATE TABLE docs_fts (body TEXT);
CREATE TABLE docs_fts_data (id INTEGER PRIMARY KEY, block BLOB);
CREATE TABLE docs_fts_idx (segid INTEGER, term TEXT);
CREATE TABLE docs_fts_content (id INTEGER PRIMARY KEY, c0 TEXT);
CREATE TABLE docs_fts_docsize (id INTEGER PRIMARY KEY, sz BLOB);
CREATE TABLE docs_fts_config (k TEXT PRIMARY KEY, v TEXT);
`); err != nil {
		t.Fatalf("seed memory sqlite: %v", err)
	}
	if _, err := db.Exec(`CREATE VIRTUAL TABLE probe USING fts5(body)`); err == nil {
		t.Fatal("expected this sqlite build to reject fts5")
	} else if !strings.Contains(err.Error(), "no such module: fts5") {
		t.Fatalf("expected missing fts5 module, got %v", err)
	}

	dbPath := filepath.Join(t.TempDir(), "schema.db")
	if _, err := db.Exec(`VACUUM main INTO ?`, dbPath); err != nil {
		t.Fatalf("backup memory sqlite: %v", err)
	}

	result, err := r.Call("data", map[string]any{
		"action":  "schema",
		"path":    dbPath,
		"include": "columns,indexes,foreign_keys",
	})
	if err != nil {
		t.Fatalf("schema without fts5: %v", err)
	}
	if strings.Contains(strings.ToLower(result), "no such module: fts5") {
		t.Fatalf("schema failed on missing fts5: %q", result)
	}
	if !strings.Contains(result, `"name": "users"`) || !strings.Contains(result, `"name": "orgs"`) || !strings.Contains(result, `"name": "docs_fts"`) {
		t.Fatalf("schema missing tables: %q", result)
	}
	for _, shadow := range []string{"docs_fts_data", "docs_fts_idx", "docs_fts_content", "docs_fts_docsize", "docs_fts_config"} {
		if strings.Contains(result, shadow) {
			t.Fatalf("schema included fts shadow table %s: %q", shadow, result)
		}
	}
	if _, err := r.Call("data", map[string]any{"action": "schema", "path": dbPath, "table": "docs_fts_data"}); err == nil || strings.Contains(err.Error(), "no such module: fts5") {
		t.Fatalf("shadow table should be skipped without loading fts5, got %v", err)
	}
	one, err := r.Call("data", map[string]any{
		"action":  "schema",
		"path":    dbPath,
		"table":   "users",
		"include": "columns",
	})
	if err != nil || !strings.Contains(one, `"name": "name"`) {
		t.Fatalf("memory-backed schema columns: %v %q", err, one)
	}
}

func TestDBSchemaIncludesIndexesForeignKeysAndDefaults(t *testing.T) {
	r := NewRegistry()
	RegisterBuiltinTools(r)

	dbPath := seedQuerySQLite(t)
	result, err := r.Call("data", map[string]any{
		"action":      "schema",
		"path":        dbPath,
		"table":       "users",
		"include":     "columns,indexes,foreign_keys,triggers",
		"include_sql": true,
	})
	if err != nil {
		t.Fatalf("db_schema: %v", err)
	}
	for _, want := range []string{
		`"indexes"`,
		`"foreign_keys"`,
		`"default": null`,
		`"has_default": false`,
		`"name": "idx_users_name"`,
		`"table": "orgs"`,
		`"triggers"`,
	} {
		if !strings.Contains(result, want) {
			t.Fatalf("db_schema output missing %s: %q", want, result)
		}
	}
}

func seedQuerySQLite(t *testing.T) string {
	t.Helper()

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "sample.db")
	db, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()
	_, err = db.Exec(`
CREATE TABLE orgs (id INTEGER PRIMARY KEY, name TEXT);
CREATE TABLE users (
	id INTEGER PRIMARY KEY,
	org_id INTEGER REFERENCES orgs(id) ON DELETE CASCADE,
	name TEXT,
	role TEXT DEFAULT 'user',
	avatar BLOB
);
CREATE INDEX idx_users_name ON users(name);
CREATE TRIGGER users_ai AFTER INSERT ON users BEGIN UPDATE users SET role = role WHERE id = NEW.id; END;
INSERT INTO orgs(name) VALUES ('core');
INSERT INTO users(org_id, name, avatar) VALUES (1, 'Ada', x'fffefd'), (1, 'Bob', x'00ff');
`)
	if err != nil {
		t.Fatalf("seed sqlite: %v", err)
	}
	return dbPath
}
