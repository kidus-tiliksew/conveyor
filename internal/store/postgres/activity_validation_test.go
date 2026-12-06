package postgres

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestActivityValidationSQL proves the Board validation statement reads only
// the two counter rows and the work orders' passed timestamps
// (component-web-task-surfaces v76 invariant 18): it names no events table,
// hashes no row, reads no staged trigger record, keys the counters by the
// workspace ($1) and the shared users key ($3), and keeps one comparison per
// discovered timestamp column with the same inclusive instant ($2).
func TestActivityValidationSQL(t *testing.T) {
	deadlines := []string{`"created_at"`, `"lease_expires_at"`, `"next_retry_at"`, `"queue_deadline"`}
	query := activityValidationSQL(&activityValidationSchema{deadlines: deadlines})
	for _, forbidden := range []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bevents\b`),
		regexp.MustCompile(`(?i)hashtext`),
		regexp.MustCompile(`(?i)\bROW\s*\(`),
		regexp.MustCompile(`(?i)workspace_activity_revision_pending`),
		regexp.MustCompile(`(?i)\bUNION\b`),
		regexp.MustCompile(`(?i)\bFOR\s+(UPDATE|SHARE)\b`),
	} {
		if forbidden.MatchString(query) {
			t.Fatalf("validation SQL matches %s:\n%s", forbidden, query)
		}
	}
	counters := regexp.MustCompile(`workspace_activity_revisions (\w+) ON (\w+)\.workspace_id=\$(\d)`).FindAllStringSubmatch(query, -1)
	if len(counters) != 2 || counters[0][1] != counters[0][2] || counters[1][1] != counters[1][2] || counters[0][3] != "1" || counters[1][3] != "3" {
		t.Fatalf("counter lookups = %v, want one by the workspace ($1) and one by the users key ($3)", counters)
	}
	if strings.Count(query, "workspace_activity_revisions") != 2 {
		t.Fatalf("validation SQL reads the counters %d times, want 2", strings.Count(query, "workspace_activity_revisions"))
	}
	if !strings.Contains(query, "FROM work_orders WHERE workspace_id=$1") {
		t.Fatalf("validation SQL does not scope the deadline count to the workspace:\n%s", query)
	}
	for _, column := range deadlines {
		if strings.Count(query, "(CASE WHEN "+column+" <= $2 THEN 1 ELSE 0 END)") != 1 {
			t.Fatalf("validation SQL drops or repeats the timestamp %s:\n%s", column, query)
		}
	}
	if empty := activityValidationSQL(&activityValidationSchema{}); !strings.Contains(empty, "coalesce(sum(0), 0)") {
		t.Fatalf("validation SQL without timestamp columns:\n%s", empty)
	}
}

// TestActivityRevisionSignatureBindsBothRevisions proves the signature
// changes with each revision, does not let the two swap, and differs from
// the earlier per-table fold of the same numbers.
func TestActivityRevisionSignatureBindsBothRevisions(t *testing.T) {
	base := activityRevisionSignature(3, 5)
	if activityRevisionSignature(3, 5) != base {
		t.Fatal("signature is not deterministic")
	}
	for name, changed := range map[string][32]byte{
		"workspace revision": activityRevisionSignature(4, 5),
		"users revision":     activityRevisionSignature(3, 6),
		"swapped":            activityRevisionSignature(5, 3),
		"untagged":           store.FoldActivityValidationTables([]store.ActivityTableSignature{{Table: "workspace", Rows: 3}, {Table: activityGlobalUsers, Rows: 5}}),
	} {
		if changed == base {
			t.Fatalf("%s left the signature unchanged", name)
		}
	}
}

// activityRevisionDeclaration is one covered table as migration 190 declares
// it for its triggers.
type activityRevisionDeclaration struct {
	table    string
	scope    string
	excluded []string
}

var activityRevisionDeclarationLine = regexp.MustCompile(`^\s*\('([a-z_]+)', '([a-z]+)', ARRAY\[(.*)\]::text\[\]\),?$`)

// activityRevisionDeclarations parses the VALUES list migration 190 builds
// its capture triggers from.
func activityRevisionDeclarations(t *testing.T) []activityRevisionDeclaration {
	t.Helper()
	raw, err := migrationFiles.ReadFile("migrations/190_workspace_activity_revisions.sql")
	if err != nil {
		t.Fatal(err)
	}
	var out []activityRevisionDeclaration
	for _, line := range strings.Split(string(raw), "\n") {
		match := activityRevisionDeclarationLine.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		declaration := activityRevisionDeclaration{table: match[1], scope: match[2], excluded: []string{}}
		for _, quoted := range strings.Split(match[3], ",") {
			if quoted = strings.TrimSpace(quoted); quoted != "" {
				declaration.excluded = append(declaration.excluded, strings.Trim(quoted, "'"))
			}
		}
		out = append(out, declaration)
	}
	return out
}

// TestActivityRevisionMigrationCoverage keeps migration 190's trigger
// declarations equal to store.ActivityValidationTables: the same 16 tables in
// order, the same scope, and exactly the same excluded columns, so a missing
// or extra exclusion on either side fails. It also checks the file fences
// every covered table and events, installs the event capture, flushes
// through a deferred constraint trigger, and writes no events row
// (component-persistence v118 invariants 35 and 37).
func TestActivityRevisionMigrationCoverage(t *testing.T) {
	declarations := activityRevisionDeclarations(t)
	if len(declarations) != len(store.ActivityValidationTables) {
		t.Fatalf("migration 190 declares %d tables, the shared list has %d", len(declarations), len(store.ActivityValidationTables))
	}
	scopes := map[store.ActivityValidationScope]string{store.ActivityScopeWorkspace: "workspace", store.ActivityScopeTask: "task", store.ActivityScopeMember: "member"}
	for i, table := range store.ActivityValidationTables {
		declared := declarations[i]
		if declared.table != table.Name || declared.scope != scopes[table.Scope] {
			t.Fatalf("declaration %d = %s/%s, want %s/%s", i, declared.table, declared.scope, table.Name, scopes[table.Scope])
		}
		want := table.Exclude
		if want == nil {
			want = []string{}
		}
		if !slices.Equal(declared.excluded, want) {
			t.Fatalf("migration 190 excludes %v from %s, the shared list excludes %v", declared.excluded, table.Name, want)
		}
	}
	raw, err := migrationFiles.ReadFile("migrations/190_workspace_activity_revisions.sql")
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	lock := regexp.MustCompile(`(?s)LOCK TABLE (.*?)\s+IN SHARE ROW EXCLUSIVE MODE;`).FindStringSubmatch(text)
	if lock == nil {
		t.Fatal("migration 190 takes no writer fence")
	}
	fenced := strings.FieldsFunc(lock[1], func(r rune) bool { return r == ',' || r == ' ' || r == '\n' })
	for _, table := range store.ActivityValidationTables {
		if !slices.Contains(fenced, table.Name) {
			t.Fatalf("the writer fence leaves out %s: %v", table.Name, fenced)
		}
	}
	if fenced[len(fenced)-1] != "events" {
		t.Fatalf("the writer fence locks events last: %v", fenced)
	}
	for _, required := range []string{
		"CREATE OR REPLACE TRIGGER conveyor_activity_events_insert\n    AFTER INSERT ON events\n    REFERENCING NEW TABLE AS n\n    FOR EACH STATEMENT",
		"CREATE CONSTRAINT TRIGGER conveyor_activity_flush\n    AFTER INSERT ON workspace_activity_revision_pending\n    DEFERRABLE INITIALLY DEFERRED",
		"ORDER BY counter_key COLLATE \"C\"",
		"CREATE OR REPLACE TRIGGER %I AFTER INSERT ON %I REFERENCING NEW TABLE AS n FOR EACH STATEMENT",
		"CREATE OR REPLACE TRIGGER %I AFTER UPDATE ON %I REFERENCING OLD TABLE AS o NEW TABLE AS n FOR EACH STATEMENT",
		"CREATE OR REPLACE TRIGGER %I AFTER DELETE ON %I REFERENCING OLD TABLE AS o FOR EACH STATEMENT",
	} {
		if !strings.Contains(text, required) {
			t.Fatalf("migration 190 lacks %q", required)
		}
	}
	lower := strings.ToLower(text)
	for _, forbidden := range []string{"insert into events", "update events", "delete from events", "set constraints", "session_replication_role", "{{"} {
		if strings.Contains(lower, forbidden) {
			t.Fatalf("migration 190 contains %q", forbidden)
		}
	}
	// The flush is the only place a counter row is written outside the
	// baseline, so no capture trigger locks a counter row.
	if strings.Count(text, "INSERT INTO workspace_activity_revisions AS w") != 1 {
		t.Fatal("migration 190 writes the counters outside the commit flush")
	}
}
