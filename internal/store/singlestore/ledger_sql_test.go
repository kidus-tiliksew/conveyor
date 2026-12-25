package singlestore

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// DEC-38, component-persistence: ledger writers must remain append-only even
// when a new query bypasses writeRow. Runtime checks cover generated SQL.
var ledgerMutationSQL = regexp.MustCompile(`(?i)\b(?:UPDATE\s+|DELETE\s+FROM\s+)(?:[a-z_][a-z_0-9]*\s*\.\s*)?(?:events|events_columnstore|interventions)\b`)

func mutatesLedgerSQL(query string) bool {
	return ledgerMutationSQL.MatchString(strings.ReplaceAll(query, "`", ""))
}

func TestPackageSQLPreservesAppendOnlyLedgers(t *testing.T) {
	err := filepath.WalkDir(".", func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		switch filepath.Ext(path) {
		case ".go":
			positions := token.NewFileSet()
			file, err := parser.ParseFile(positions, path, nil, 0)
			if err != nil {
				return err
			}
			ast.Inspect(file, func(node ast.Node) bool {
				literal, ok := node.(*ast.BasicLit)
				if !ok || literal.Kind != token.STRING {
					return true
				}
				query, err := strconv.Unquote(literal.Value)
				if err != nil {
					t.Error(err)
				} else if mutatesLedgerSQL(query) {
					t.Errorf("%s: SQL mutates an append-only ledger", positions.Position(literal.Pos()))
				}
				return true
			})
		case ".sql":
			query, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if mutatesLedgerSQL(string(query)) {
				t.Errorf("%s: SQL mutates an append-only ledger", path)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestLedgerMutationSQLDetection(t *testing.T) {
	for _, query := range []string{
		"UPDATE events SET actor_id=?",
		"UPDATE events_columnstore SET actor_id=?",
		"DELETE FROM `conveyor_test`.`events_columnstore` WHERE id=?",
		"delete\nfrom `interventions` WHERE id=?",
		"UPDATE `conveyor_test`.`events` SET kind=?",
		"DELETE FROM conveyor_test.interventions WHERE id=?",
	} {
		if !mutatesLedgerSQL(query) {
			t.Errorf("missed forbidden statement %q", query)
		}
	}
	for _, query := range []string{
		"INSERT INTO events_columnstore (kind) VALUES (?)",
		"SELECT * FROM interventions",
		"UPDATE tasks SET state=?",
		"DELETE FROM events_archive WHERE id=?",
	} {
		if mutatesLedgerSQL(query) {
			t.Errorf("rejected unrelated statement %q", query)
		}
	}
}

// All live queries use the approved stable table. Migration 16's legacy
// writer is deliberately separate; it predates the columnstore prerequisite.
func TestApplicationSQLDoesNotReadLegacyEvents(t *testing.T) {
	legacySQL := regexp.MustCompile("(?i)\\b(?:FROM|JOIN|INTO|UPDATE)\\s+events\\b")
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		positions := token.NewFileSet()
		file, err := parser.ParseFile(positions, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(node ast.Node) bool {
			lit, ok := node.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			query, err := strconv.Unquote(lit.Value)
			if err != nil {
				t.Fatal(err)
			}
			if legacySQL.MatchString(strings.ReplaceAll(query, "`", "")) {
				t.Errorf("%s: application SQL targets legacy events", positions.Position(lit.Pos()))
			}
			return true
		})
	}
	if claimedEventsTable != "events_columnstore" {
		t.Fatalf("claimed event lookups target %q", claimedEventsTable)
	}
}

func TestLegacyClaimedEventHolderUsesStableTable(t *testing.T) {
	record, err := parseClaimedRecord("events:42:event/42:3")
	want := claimedRecord{Table: claimedEventsTable, ID: 42, Shard: "event/42", Note: "3"}
	if err != nil || record != want {
		t.Fatalf("legacy holder = %+v, %v; want %+v", record, err, want)
	}
	if record.holder() != "events_columnstore:42:event/42:3" {
		t.Fatal(record.holder())
	}
}

var auditTailInsertSQL = regexp.MustCompile("(?i)\\bINTO\\s+`?events_columnstore\\b")

// auditTailWriterProblems names every way in the given sources by which an
// event could reach the ledger without its counters. The start-up check of
// lifecycle history cannot see such an event. Each function of required must
// hold a call of the named one, and no statement text may insert an event: the
// row writer builds its statement from the table's name.
func auditTailWriterProblems(sources map[string]string, required map[string][]string) ([]string, error) {
	var problems []string
	found := map[string]bool{}
	for name, source := range sources {
		positions := token.NewFileSet()
		file, err := parser.ParseFile(positions, name, source, 0)
		if err != nil {
			return nil, err
		}
		for _, decl := range file.Decls {
			function, isFunction := decl.(*ast.FuncDecl)
			calls := map[string]bool{}
			ast.Inspect(decl, func(node ast.Node) bool {
				switch node := node.(type) {
				case *ast.CallExpr:
					if callee, ok := node.Fun.(*ast.Ident); ok {
						calls[callee.Name] = true
					}
				case *ast.BasicLit:
					if text, err := strconv.Unquote(node.Value); err == nil && node.Kind == token.STRING && auditTailInsertSQL.MatchString(text) {
						problems = append(problems, positions.Position(node.Pos()).String()+": a statement inserts events past their counters")
					}
				}
				return true
			})
			if !isFunction || required[function.Name.Name] == nil {
				continue
			}
			found[function.Name.Name] = true
			for _, call := range required[function.Name.Name] {
				if !calls[call] {
					problems = append(problems, function.Name.Name+" does not call "+call)
				}
			}
		}
	}
	for name := range required {
		if !found[name] {
			problems = append(problems, name+" is gone")
		}
	}
	return problems, nil
}

// TestAuditTailWriterGuard keeps every event writer of the package on the path
// that counts: the row writer notes the event, and the commit flushes the notes
// after the task rows.
func TestAuditTailWriterGuard(t *testing.T) {
	required := map[string][]string{
		"writeRow": {"bumpActivityEventCounter", "markTaskEvent"},
		"commitTx": {"flushTaskActivityMarkers", "prepareTaskEventPositions", "prepareActivityRevisions"},
	}
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	sources, writer := map[string]string{}, ""
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		sources[name] = string(raw)
		if strings.Contains(string(raw), "bumpActivityEventCounter(ctx, tx, ws, 1, id)") {
			writer = name
		}
	}
	problems, err := auditTailWriterProblems(sources, required)
	if err != nil {
		t.Fatal(err)
	}
	for _, problem := range problems {
		t.Error(problem)
	}
	if writer == "" {
		t.Fatal("no source counts an event insert")
	}

	// The guard sees a writer that stops counting and a statement of its own.
	counted := sources[writer]
	sources[writer] = strings.Replace(counted, "bumpActivityEventCounter(ctx, tx, ws, 1, id)", "error(nil)", 1)
	if problems, err = auditTailWriterProblems(sources, required); err != nil || len(problems) != 1 || !strings.Contains(problems[0], "writeRow does not call bumpActivityEventCounter") {
		t.Fatalf("problems=%q err=%v, want the uncounted insert", problems, err)
	}
	sources[writer] = counted
	sources["stray.go"] = "package singlestore\nconst stray = `INSERT INTO events_columnstore (kind) VALUES (?)`\n"
	if problems, err = auditTailWriterProblems(sources, required); err != nil || len(problems) != 1 || !strings.HasPrefix(problems[0], "stray.go:2") {
		t.Fatalf("problems=%q err=%v, want the stray statement", problems, err)
	}
}
