package singlestore

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestActivityStatementParsesWrites proves the parser that decides which
// direct writes advance the activity revision: the written table, and for an
// UPDATE every assigned column up to the WHERE clause, with commas inside
// calls and quotes kept in one assignment.
func TestActivityStatementParsesWrites(t *testing.T) {
	for _, tc := range []struct {
		query   string
		table   string
		columns []string
		ok      bool
	}{
		{query: "INSERT INTO task_dependencies (workspace_id,task_id) VALUES (?,?)", table: "task_dependencies", ok: true},
		{query: "INSERT IGNORE INTO `jobs`(id) VALUES (?)", table: "jobs", ok: true},
		{query: "REPLACE INTO users (id) VALUES (?)", table: "users", ok: true},
		{query: "\n\tDELETE FROM workspace_role_bindings WHERE workspace_id=?", table: "workspace_role_bindings", ok: true},
		{query: "UPDATE jobs SET state='failed',ended_at=COALESCE(ended_at,?),updated_at=? WHERE workspace_id=? AND id=?", table: "jobs", columns: []string{"state", "ended_at", "updated_at"}, ok: true},
		{query: "UPDATE feedback_reports SET fix_check_answers='{\"a\",\"b\"}', `fix_check_next_attempt_at`=?\nWHERE workspace_id='fixes'", table: "feedback_reports", columns: []string{"fix_check_answers", "fix_check_next_attempt_at"}, ok: true},
		{query: "UPDATE work_orders\nSET queue_blocked_at=?,updated_at=?\n\t\tWHERE workspace_id=?", table: "work_orders", columns: []string{"queue_blocked_at", "updated_at"}, ok: true},
		{query: "SELECT id FROM tasks WHERE workspace_id=?"},
		{query: "INSERT tasks"},
	} {
		table, columns, ok := activityStatement(tc.query)
		if ok != tc.ok || table != tc.table || !slices.Equal(columns, tc.columns) {
			t.Errorf("activityStatement(%q) = %q %q %v, want %q %q %v", tc.query, table, columns, ok, tc.table, tc.columns, tc.ok)
		}
	}
}

// TestActivityRevisionKeyFollowsCoverage proves which writes advance which
// revision row: a covered workspace table advances its workspace, users
// advances the shared row, a write of only excluded columns or of an
// uncovered table advances none, and a covered write with no workspace fails.
func TestActivityRevisionKeyFollowsCoverage(t *testing.T) {
	for _, tc := range []struct {
		table, workspace string
		columns          []string
		want             string
		fails            bool
	}{
		{table: "tasks", workspace: "w", want: "w"},
		{table: "tasks", workspace: "w", columns: []string{"title"}, want: "w"},
		{table: "tasks", workspace: "w", columns: []string{"body"}},
		{table: "feedback_reports", workspace: "w", columns: []string{"fix_check_answers", "fix_check_next_attempt_at"}},
		{table: "feedback_reports", workspace: "w", columns: []string{"fix_check_answers", "came_back_at"}, want: "w"},
		{table: "users", columns: []string{"display_name"}, want: activityGlobalUsers},
		{table: "users", columns: []string{"password_hash"}},
		{table: "events_columnstore", workspace: "w"},
		{table: "jobs", fails: true},
	} {
		got, err := activityRevisionKey(tc.table, tc.workspace, tc.columns)
		if got != tc.want || (err != nil) != tc.fails {
			t.Errorf("activityRevisionKey(%q, %q, %v) = %q, %v; want %q, fails %v", tc.table, tc.workspace, tc.columns, got, err, tc.want, tc.fails)
		}
	}
}

// activityWritePaths are the helpers that advance the revision after the
// statement they run.
var activityWritePaths = []string{"activityExec", "backendExec", "documentExec"}

// activityWriteExempt names the startup data fills of migrations older than
// 0057, which run before workspace_activity_revisions exists. They write
// nothing after their migration has run once, and the first read after 0057
// changes every signature anyway.
var activityWriteExempt = map[string]bool{
	"migrate.go:migrateGovernanceSnapshots":    true,
	"plan_state_upgrade.go:fillTaskPlanStates": true,
}

// TestActivityWritesAdvanceRevision keeps every write statement to a covered
// table of package source behind a path that advances the activity revision:
// the statement literal is a direct argument of activityExec, backendExec, or
// documentExec, or its function advances the revision itself. writeRow
// advances it for the rows it writes. It needs no database.
func TestActivityWritesAdvanceRevision(t *testing.T) {
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	sources := map[string]string{}
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		body, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		sources[name] = string(body)
	}
	for _, finding := range activityWriteFindings(t, sources) {
		t.Error(finding)
	}
}

// TestActivityWriteGuardRejectsRawWrite proves the guard fails on a raw
// covered write and stays quiet on the advancing forms.
func TestActivityWriteGuardRejectsRawWrite(t *testing.T) {
	const header = "package singlestore\nimport (\"context\"\n\"database/sql\")\n"
	raw := map[string]string{
		"raw update":      `func f(ctx context.Context, tx *sql.Tx) error { _, err := tx.ExecContext(ctx, "UPDATE users SET display_name=? WHERE id=?", 1, 2); return err }`,
		"built statement": `func f(ctx context.Context, tx *sql.Tx) error { q := "UPDATE tasks SET " + "title=?"; _, err := tx.ExecContext(ctx, q, 1); return err }`,
	}
	for name, body := range raw {
		if findings := activityWriteFindings(t, map[string]string{"raw.go": header + body}); len(findings) != 1 {
			t.Errorf("%s: findings %v, want one", name, findings)
		}
	}
	clean := map[string]string{
		"activityExec":  `func f(ctx context.Context, tx *sql.Tx) error { _, err := activityExec(ctx, tx, "", "UPDATE users SET display_name=? WHERE id=?", 1, 2); return err }`,
		"excluded only": `func f(ctx context.Context, tx *sql.Tx) error { _, err := tx.ExecContext(ctx, "UPDATE users SET password_hash=? WHERE id=?", 1, 2); return err }`,
		"explicit bump": `func f(ctx context.Context, tx *sql.Tx) error { q := "UPDATE tasks SET " + "title=?"; if _, err := tx.ExecContext(ctx, q, 1); err != nil { return err }; return bumpActivityRevision(ctx, tx, "w") }`,
		"uncovered":     `func f(ctx context.Context, tx *sql.Tx) error { _, err := tx.ExecContext(ctx, "UPDATE oauth_grants SET revoked_at=?", 1); return err }`,
	}
	for name, body := range clean {
		if findings := activityWriteFindings(t, map[string]string{"clean.go": header + body}); len(findings) != 0 {
			t.Errorf("%s: findings %v, want none", name, findings)
		}
	}
}

func activityWriteFindings(t *testing.T, sources map[string]string) []string {
	t.Helper()
	fset := token.NewFileSet()
	var findings []string
	for name, body := range sources {
		file, err := parser.ParseFile(fset, name, body, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil || activityWriteExempt[name+":"+fn.Name.Name] {
				continue
			}
			bumps := false
			guarded := map[*ast.BasicLit]bool{}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if id, ok := call.Fun.(*ast.Ident); ok {
					if id.Name == "bumpActivityRevision" || id.Name == "touchActivity" || id.Name == "touchActivityTable" {
						bumps = true
					}
					if slices.Contains(activityWritePaths, id.Name) {
						for _, arg := range call.Args {
							ast.Inspect(arg, func(m ast.Node) bool {
								if lit, ok := m.(*ast.BasicLit); ok {
									guarded[lit] = true
								}
								return true
							})
						}
					}
				}
				return true
			})
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING || bumps || guarded[lit] {
					return true
				}
				text, err := strconv.Unquote(lit.Value)
				if err != nil {
					return true
				}
				table, columns, ok := activityStatement(text)
				if !ok {
					return true
				}
				if strings.HasSuffix(strings.TrimSpace(text), "SET") {
					// A built UPDATE names its columns later; treat it as
					// covering every column.
					columns = nil
				}
				if key, err := activityRevisionKey(table, "w", columns); err == nil && key == "" {
					return true
				}
				findings = append(findings, fset.Position(lit.Pos()).String()+": "+fn.Name.Name+" writes "+table+" without advancing the activity revision")
				return true
			})
		}
	}
	slices.Sort(findings)
	return findings
}

// TestActivityWriteExemptionsExist keeps the exemption list to functions that
// still exist.
func TestActivityWriteExemptionsExist(t *testing.T) {
	for key := range activityWriteExempt {
		file, function, _ := strings.Cut(key, ":")
		body, err := os.ReadFile(file)
		if err != nil || !strings.Contains(string(body), "func "+function+"(") && !strings.Contains(string(body), ") "+function+"(") {
			t.Errorf("exempt function %s no longer exists", key)
		}
	}
}

// TestEventsColumnstoreInsertsUseWriteRow ensures no non-test file in
// internal/store/singlestore inserts directly into events_columnstore outside
// writeRow / migrate.go, so workspace_activity_revisions event counters stay
// accurate.
func TestEventsColumnstoreInsertsUseWriteRow(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || name == "migrate.go" {
			continue
		}
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(strings.ToUpper(string(data)), "INSERT INTO EVENTS_COLUMNSTORE") {
			t.Errorf("%s contains raw INSERT INTO events_columnstore; route through writeRow", name)
		}
	}
}
