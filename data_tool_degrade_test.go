package tool

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestDataToolInvalidActionErrorMessage(t *testing.T) {
	tl := DataTool()

	_, err := tl.Handler(map[string]any{})
	if err == nil {
		t.Fatal("expected error for missing action")
	}
	msg := err.Error()
	if strings.Contains(msg, "%!") {
		t.Fatalf("error contains unformatted verb: %s", msg)
	}
	if !strings.Contains(msg, "<missing>") {
		t.Fatalf("missing action should render as <missing>: %s", msg)
	}
	for _, want := range []string{"log", "query", "csv", "sql", "schema"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("error should list valid action %q: %s", want, msg)
		}
	}

	// Blank strings are validated after trimming, so they are as good as missing.
	for _, blank := range []string{"", "   "} {
		_, err = tl.Handler(map[string]any{"action": blank})
		if err == nil || !strings.Contains(err.Error(), "<missing>") || strings.Contains(err.Error(), `""`) {
			t.Fatalf("blank action %q should render as <missing>: %v", blank, err)
		}
		_, err = tl.Handler(map[string]any{"action": "log", "mode": blank})
		if err == nil || !strings.Contains(err.Error(), "<missing>") {
			t.Fatalf("blank mode %q should render as <missing>: %v", blank, err)
		}
	}

	_, err = tl.Handler(map[string]any{"action": "bogus"})
	if err == nil {
		t.Fatal("expected error for unknown action")
	}
	msg = err.Error()
	if strings.Contains(msg, "%!") {
		t.Fatalf("error contains unformatted verb: %s", msg)
	}
	if !strings.Contains(msg, `"bogus"`) {
		t.Fatalf("unknown string action should be quoted: %s", msg)
	}

	_, err = tl.Handler(map[string]any{"action": "log", "mode": 42})
	if err == nil {
		t.Fatal("expected error for invalid log mode")
	}
	msg = err.Error()
	if strings.Contains(msg, "%!") {
		t.Fatalf("error contains unformatted verb: %s", msg)
	}
	if !strings.Contains(msg, "42") {
		t.Fatalf("non-string mode should render its value: %s", msg)
	}
}

func TestMemoryToolInvalidActionErrorMessage(t *testing.T) {
	tl := MemoryTool(nil, nil, nil, nil)
	for name, args := range map[string]map[string]any{
		"missing": {},
		"blank":   {"action": ""},
	} {
		_, err := tl.Handler(args)
		if err == nil {
			t.Fatalf("%s: expected error", name)
		}
		if strings.Contains(err.Error(), "%!") || !strings.Contains(err.Error(), "<missing>") {
			t.Fatalf("%s action should render as <missing>: %v", name, err)
		}
	}
	_, err := tl.Handler(map[string]any{"action": "bogus"})
	if err == nil || !strings.Contains(err.Error(), `"bogus"`) {
		t.Fatalf("unknown action should be quoted: %v", err)
	}
}

// createVirtualTableFixture builds a database whose schema names a virtual-table
// module the driver does not have, which is what an FTS5 table looks like to a
// build without the sqlite_fts5 tag. It uses only the Go driver (no sqlite3 CLI) and
// a module name no build provides, so the result does not depend on build tags.
func createVirtualTableFixture(t *testing.T) string {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "virtual.db")
	db, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// One connection, so the pragma and the insert share a session.
	db.SetMaxOpenConns(1)
	for _, stmt := range []string{
		`CREATE TABLE plain(id INTEGER PRIMARY KEY, name TEXT)`,
		`PRAGMA writable_schema=ON`,
		`INSERT INTO sqlite_master(type, name, tbl_name, rootpage, sql)
		 VALUES('table', 'docs', 'docs', 0, 'CREATE VIRTUAL TABLE docs USING luckyagent_missing_module(title, body)')`,
		`PRAGMA writable_schema=OFF`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("fixture %q: %v", stmt, err)
		}
	}
	return dbPath
}

func decodeSchemaJSON(t *testing.T, out string) map[string]any {
	t.Helper()
	var decoded map[string]any
	if err := json.Unmarshal([]byte(out), &decoded); err != nil {
		t.Fatalf("schema output is not JSON: %v\n%s", err, out)
	}
	return decoded
}

func TestHandleDBSchemaFixtureFailsLikeAMissingModule(t *testing.T) {
	// Guards the fixture: without the degradation path the introspection error
	// reaches the caller, so the tests below exercise the real failure.
	dbPath := createVirtualTableFixture(t)
	db, err := sql.Open("sqlite3", sqliteReadOnlyDSN(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = sqliteTableDetails(db, "docs", map[string]bool{"columns": true})
	if !isMissingModuleError(err) {
		t.Fatalf("fixture should fail with a missing module error, got %v", err)
	}
}

func TestHandleDBSchemaDegradesForVirtualTableWithoutModule(t *testing.T) {
	dbPath := createVirtualTableFixture(t)

	out, err := handleDBSchema(map[string]any{"path": dbPath})
	if err != nil {
		t.Fatalf("schema should degrade gracefully for virtual tables, got error: %v", err)
	}
	listed := decodeSchemaJSON(t, out)
	var docs map[string]any
	names := map[string]bool{}
	for _, raw := range listed["tables"].([]any) {
		entry := raw.(map[string]any)
		names[entry["name"].(string)] = true
		if entry["name"] == "docs" {
			docs = entry
		}
	}
	if !names["plain"] || docs == nil {
		t.Fatalf("regular and virtual tables should both be listed: %s", out)
	}
	if docs["virtual_table"] != true {
		t.Fatalf("virtual table should be flagged: %s", out)
	}
	upper := strings.ToUpper(docs["sql"].(string))
	if !strings.Contains(upper, "CREATE VIRTUAL TABLE") || !strings.Contains(upper, "LUCKYAGENT_MISSING_MODULE") {
		t.Fatalf("raw CREATE statement should be included: %s", out)
	}
	if note, _ := docs["note"].(string); !strings.Contains(note, "not compiled") {
		t.Fatalf("missing-module note expected: %s", out)
	}

	// The single-table path has the normal result shape: "table" instead of "name",
	// and the same detail fields as the entry in the table list.
	out, err = handleDBSchema(map[string]any{"path": dbPath, "table": "docs"})
	if err != nil {
		t.Fatalf("single-table schema should degrade gracefully: %v", err)
	}
	single := decodeSchemaJSON(t, out)
	if single["table"] != "docs" {
		t.Fatalf(`single-table result must carry "table": %s`, out)
	}
	if _, hasName := single["name"]; hasName {
		t.Fatalf(`single-table result must use "table", not "name": %s`, out)
	}
	want := map[string]any{}
	for k, v := range docs {
		if k != "name" {
			want[k] = v
		}
	}
	got := map[string]any{}
	for k, v := range single {
		if k != "table" {
			got[k] = v
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("single-table details differ from the list entry:\nsingle: %v\nlist:   %v", got, want)
	}

	// Requested sections are still honored: triggers are listed like for a normal table.
	out, err = handleDBSchema(map[string]any{"path": dbPath, "table": "docs", "include": "columns,triggers"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := decodeSchemaJSON(t, out)["triggers"]; !ok {
		t.Fatalf("degraded single-table result dropped the triggers section: %s", out)
	}

	// A table that does not exist still reports the original error.
	if _, err := handleDBSchema(map[string]any{"path": dbPath, "table": "nope"}); err == nil {
		t.Fatal("unknown table must still fail")
	}
}
