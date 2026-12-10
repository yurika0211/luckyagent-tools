package tool

import (
	"os/exec"
	"path/filepath"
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

func TestHandleDBSchemaDegradesForVirtualTableWithoutModule(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 CLI not available")
	}
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "fts.db")
	cmd := exec.Command("sqlite3", dbPath,
		`CREATE TABLE plain(id INTEGER PRIMARY KEY, name TEXT); CREATE VIRTUAL TABLE docs USING fts5(title, body);`)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("cannot create fts5 database (sqlite3 CLI lacks fts5?): %v: %s", err, out)
	}

	out, err := handleDBSchema(map[string]any{"path": dbPath})
	if err != nil {
		t.Fatalf("schema should degrade gracefully for virtual tables, got error: %v", err)
	}
	if !strings.Contains(out, "plain") {
		t.Fatalf("regular table should still be listed: %s", out)
	}
	if !strings.Contains(out, "docs") {
		t.Fatalf("virtual table should still be listed: %s", out)
	}
	if !strings.Contains(out, "virtual_table") {
		t.Fatalf("virtual table should be flagged: %s", out)
	}
	upper := strings.ToUpper(out)
	if !strings.Contains(upper, "CREATE VIRTUAL TABLE") || !strings.Contains(upper, "FTS5") {
		t.Fatalf("raw CREATE statement should be included: %s", out)
	}

	// Single-table path degrades too.
	out, err = handleDBSchema(map[string]any{"path": dbPath, "table": "docs"})
	if err != nil {
		t.Fatalf("single-table schema should degrade gracefully: %v", err)
	}
	upper = strings.ToUpper(out)
	if !strings.Contains(out, "virtual_table") || !strings.Contains(upper, "CREATE VIRTUAL TABLE") {
		t.Fatalf("unexpected degraded single-table output: %s", out)
	}
}
