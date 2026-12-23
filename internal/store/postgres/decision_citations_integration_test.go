package postgres

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestDecisionCitationsIntegration pins the database-membership citation read
// on one workspace: only whole, case-exact ASCII tokens count, a decision of
// any state is citable, archived and unconfirmed documents are not, a legacy
// confirmation stays citable, and the statement count follows decision
// chunks rather than the document corpus
// (component-document-corpus, Decision citations;
// req-document-operating-surfaces AC-8.5).
func TestDecisionCitationsIntegration(t *testing.T) {
	st, err := Open(store.WithActor(t.Context(), store.SystemActor()), integrationDatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	workspace := "decision-citations-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace)
	if _, err = st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	decide := func(id, supersedes string, confirm bool) {
		t.Helper()
		if _, err := st.ProposeDecision(ctx, core.Decision{ID: id, Statement: "Fixture " + id + ".", Context: "Citation fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator, Supersedes: supersedes}); err != nil {
			t.Fatal(err)
		}
		if confirm {
			if _, err = st.ConfirmDecision(ctx, id); err != nil {
				t.Fatal(err)
			}
		}
	}
	requirement := func(id, title, body string, confirm bool) {
		t.Helper()
		_, version, err := st.CreateRequirement(ctx, core.Requirement{ID: id, Title: title}, core.RequirementVersion{Content: "# " + title + "\n\n" + body, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Cite decisions."}}, Origin: core.RequirementOriginOperator})
		if err != nil {
			t.Fatal(err)
		}
		if confirm {
			if _, _, err = st.ConfirmRequirementVersion(ctx, id, version.Version); err != nil {
				t.Fatal(err)
			}
		}
	}
	decide("DEC-4", "", true)
	decide("DEC-40", "", false)
	decide("DEC-9", "", false)
	if _, err = st.DismissDecision(ctx, "DEC-9"); err != nil {
		t.Fatal(err)
	}
	decide("DEC-10", "", false)
	requirement("req-punct", "Tokens", "Cites (DEC-4), DEC-4, DEC-4/DEC-4, _DEC-40_, DEC-4_DEC-9, DEC-4DEC-9, DEC 4, dec-4, and DEC\u20114.", true)
	requirement("req-unicode", "Unicode", "Cites DEC-4é, éDEC-10, and DEC-10.", true)
	requirement("req-forty", "Forty", "Cites DEC-40 and DEC-4.", true)
	requirement("req-archived", "Archived", "Cites DEC-4.", true)
	requirement("req-pending", "Pending", "Cites DEC-9 and DEC-10.", false)
	requirement("req-oldconfirm", "Old confirmation", "Cites DEC-4.", true)
	_, version, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-cite", Title: "Design", Category: "Component design"},
		core.SystemDesignVersion{Content: "# Design\n\nCites DEC-9 and DEC-10.\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/store/**\n```", Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmSystemDesignVersion(ctx, "design-cite", version.Version); err != nil {
		t.Fatal(err)
	}
	if err = st.ArchiveRequirement(ctx, "req-archived", "operator", nil); err != nil {
		t.Fatal(err)
	}
	// A version confirmed before that column had an actor stays citable: the
	// read must not filter by confirmer.
	if _, err = st.pool.Exec(ctx, `UPDATE requirement_versions SET confirmed_by='legacy' WHERE workspace_id=$1 AND requirement_id='req-oldconfirm'`, workspace); err != nil {
		t.Fatal(err)
	}

	req, sd := core.DecisionSweepTierRequirement, core.DecisionSweepTierSystemDesign
	want := []core.DecisionCitation{
		{DecisionID: "DEC-4", Tier: req, DocumentID: "req-forty", Title: "Forty", Version: 1},
		{DecisionID: "DEC-4", Tier: req, DocumentID: "req-oldconfirm", Title: "Old confirmation", Version: 1},
		{DecisionID: "DEC-4", Tier: req, DocumentID: "req-punct", Title: "Tokens", Version: 1},
		{DecisionID: "DEC-4", Tier: req, DocumentID: "req-unicode", Title: "Unicode", Version: 1},
		{DecisionID: "DEC-9", Tier: sd, DocumentID: "design-cite", Title: "Design", Version: 1},
		{DecisionID: "DEC-10", Tier: req, DocumentID: "req-unicode", Title: "Unicode", Version: 1},
		{DecisionID: "DEC-10", Tier: sd, DocumentID: "design-cite", Title: "Design", Version: 1},
		{DecisionID: "DEC-40", Tier: req, DocumentID: "req-forty", Title: "Forty", Version: 1},
	}
	got, err := st.ListDecisionCitations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("citations = %+v\nwant %+v", got, want)
	}
}

// TestDecisionCitationsBoundedStatementsIntegration proves the citation read
// costs one statement per bounded decision chunk, not one per document:
// noise documents' large bodies never leave the database
// (component-document-corpus, Decision citations).
func TestDecisionCitationsBoundedStatementsIntegration(t *testing.T) {
	st, err := Open(store.WithActor(t.Context(), store.SystemActor()), integrationDatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	workspace := "decision-citations-chunks-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace)
	if _, err = st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	const decisions = 250
	const noiseDocuments = 20
	const noiseBodyBytes = 4 << 10
	for i := range decisions {
		if _, err = st.ProposeDecision(ctx, core.Decision{ID: fmt.Sprintf("DEC-%d", 100+i), Statement: "Fixture.", Context: "Citation fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator}); err != nil {
			t.Fatal(err)
		}
	}
	pad := strings.Repeat("unrelated requirement prose. ", noiseBodyBytes/28+1)
	for i := range noiseDocuments {
		id := fmt.Sprintf("req-chunk-noise-%d", i)
		if _, _, err = st.CreateRequirement(ctx, core.Requirement{ID: id, Title: "Chunk noise " + id}, core.RequirementVersion{Content: "# Chunk noise\n\n" + pad, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Cite decisions."}}, Origin: core.RequirementOriginOperator}); err != nil {
			t.Fatal(err)
		}
	}
	st.ReadStats(1000)
	citations, err := st.ListDecisionCitations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if citations == nil || len(citations) != 0 {
		t.Fatalf("citations = %+v, want a non-nil empty list", citations)
	}
	total := readAccountingTotals(st.ReadStats(1000))["ListDecisionCitations"]
	wantQueries := 1 + (decisions+core.DecisionCitationChunk-1)/core.DecisionCitationChunk
	if total.Queries != uint64(wantQueries) {
		t.Fatalf("ListDecisionCitations queries = %d, want %d chunks plus the decision list", total.Queries, wantQueries)
	}
	if total.Rows != uint64(decisions) {
		t.Fatalf("ListDecisionCitations rows = %d, want %d decision IDs only", total.Rows, decisions)
	}
	if total.Bytes >= noiseDocuments*noiseBodyBytes {
		t.Fatalf("ListDecisionCitations returned %d bytes, want less than the %d noise body bytes", total.Bytes, noiseDocuments*noiseBodyBytes)
	}
}

// The two statements of a citation page, whole and with single spaces.
const (
	citationWindowFrom = `FROM ( SELECT 'requirement' AS tier,r.id AS document_id,r.title AS title,r.current_version AS version, '|'||regexp_replace(v.content,'[^A-Za-z0-9_-]','|','g')||'|' AS tokens ` +
		`FROM requirements r JOIN requirement_versions v ON v.workspace_id=r.workspace_id AND v.requirement_id=r.id AND v.version=r.current_version ` +
		`WHERE r.workspace_id=$1 AND r.archived_at IS NULL AND v.confirmed ` +
		`UNION ALL SELECT 'system_design' AS tier,d.id AS document_id,d.title AS title,d.current_version AS version, '|'||regexp_replace(v.content,'[^A-Za-z0-9_-]','|','g')||'|' ` +
		`FROM system_designs d JOIN system_design_versions v ON v.workspace_id=d.workspace_id AND v.document_id=d.id AND v.version=d.current_version ` +
		`WHERE d.workspace_id=$1 AND d.archived_at IS NULL AND v.confirmed ) doc ` +
		`CROSS JOIN (SELECT id AS decision_id FROM decisions WHERE workspace_id=$1) k ` +
		`WHERE k.decision_id COLLATE "C" ~ '^DEC-[1-9][0-9]*$' AND (strpos(doc.tokens,'|'||k.decision_id||'|')>0 OR strpos(doc.tokens,'|'||k.decision_id||'-')>0 ` +
		`OR strpos(doc.tokens,'-'||k.decision_id||'|')>0 OR strpos(doc.tokens,'-'||k.decision_id||'-')>0)`
	citationWindowPageSQL = `SELECT k.decision_id,doc.tier,doc.document_id,doc.title,doc.version ` + citationWindowFrom +
		` ORDER BY octet_length(substr(k.decision_id,5)),substr(k.decision_id,5) COLLATE "C", CASE doc.tier WHEN 'requirement' THEN 0 ELSE 1 END,doc.title COLLATE "C",doc.document_id COLLATE "C" LIMIT $2 OFFSET $3`
	citationWindowCountSQL = `SELECT COUNT(*) ` + citationWindowFrom
)

// citationWindowQuerier answers the two statements of a citation page with no
// server: rows for the page and total for the count. badScan makes that row of
// the page fail its scan, failed ends the page's iteration with an error, and
// badCount makes the count fail.
type citationWindowQuerier struct {
	corpusWindowQuerier
	rows     [][]any
	total    int
	badScan  int
	failed   bool
	badCount bool
}

func (q *citationWindowQuerier) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	q.record(ctx, sql, args)
	rows := &corpusWindowRows{rows: q.rows, badScan: q.badScan}
	if q.failed {
		rows.failure = errCorpusWindow
	}
	return rows, nil
}

func (q *citationWindowQuerier) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	q.record(ctx, sql, args)
	row := &corpusWindowRows{rows: [][]any{{q.total}}}
	if q.badCount {
		row.badScan = 1
	}
	return row
}

func citationWindowFixture() ([][]any, []core.DecisionCitation) {
	return [][]any{{"DEC-9", "requirement", "req-a", "Alpha", 3}, {"DEC-10", "system_design", "design-b", "Beta", 1}},
		[]core.DecisionCitation{
			{DecisionID: "DEC-9", Tier: core.DecisionSweepTierRequirement, DocumentID: "req-a", Title: "Alpha", Version: 3},
			{DecisionID: "DEC-10", Tier: core.DecisionSweepTierSystemDesign, DocumentID: "design-b", Title: "Beta", Version: 1},
		}
}

// TestPostgresCitationWindowStatements pins the whole statement list of a
// citation page: the bounded page first, then the count over the same
// selection, also past the end. The workspace binds the decisions and both
// document tiers, and an unrepresentable page sends nothing (DEC-197 rule 5;
// component-document-corpus).
func TestPostgresCitationWindowStatements(t *testing.T) {
	fixture, want := citationWindowFixture()
	statements := func(limit, offset int) []corpusWindowStatement {
		return []corpusWindowStatement{
			{label: "ListDecisionCitationPage", sql: citationWindowPageSQL, args: []any{"demo", limit, offset}},
			{label: "ListDecisionCitationPage", sql: citationWindowCountSQL, args: []any{"demo"}},
		}
	}
	querier := &citationWindowQuerier{rows: fixture, total: 7}
	st, ctx := &Store{boundary: boundaryDB{q: querier}}, corpusWindowContext(t)
	rows, total, err := st.ListDecisionCitationPage(ctx, store.PageQuery{Limit: 2, Offset: 3})
	if err != nil || !reflect.DeepEqual(rows, want) || total != 7 {
		t.Fatalf("rows %+v of %d, err %v, want %+v of 7", rows, total, err, want)
	}
	if !reflect.DeepEqual(querier.statements, statements(2, 3)) {
		t.Fatalf("statements\n%+v\nwant\n%+v", querier.statements, statements(2, 3))
	}
	from := func(statement corpusWindowStatement) string {
		selection, _, _ := strings.Cut(statement.sql[strings.Index(statement.sql, "FROM "):], " ORDER BY ")
		return selection
	}
	if page, count := querier.statements[0], querier.statements[1]; from(page) != from(count) || page.args[0] != count.args[0] {
		t.Fatalf("the count selects\n%s for %v\nand the page\n%s for %v", from(count), count.args, from(page), page.args)
	}

	querier.rows, querier.statements = nil, nil
	rows, total, err = st.ListDecisionCitationPage(ctx, store.PageQuery{Limit: 200, Offset: 200})
	if err != nil || rows == nil || len(rows) != 0 || total != 7 {
		t.Fatalf("past the end: rows %+v of %d, err %v, want an empty list of 7", rows, total, err)
	}
	if !reflect.DeepEqual(querier.statements, statements(200, 200)) {
		t.Fatalf("past the end: statements\n%+v\nwant\n%+v", querier.statements, statements(200, 200))
	}

	querier.statements = nil
	for _, page := range []store.PageQuery{{Limit: 0}, {Limit: store.MaxTaskOperationsLimit + 1}, {Limit: 1, Offset: -1}} {
		if rows, total, err = st.ListDecisionCitationPage(ctx, page); err == nil || rows != nil || total != 0 || len(querier.statements) != 0 {
			t.Fatalf("page %+v: rows %+v of %d, err %v, statements %+v, want a refusal without a statement", page, rows, total, err, querier.statements)
		}
	}
}

// TestPostgresCitationWindowFailures proves that a row that fails its scan, an
// iteration that ends in an error, and a failed count each return no citation
// and no count.
func TestPostgresCitationWindowFailures(t *testing.T) {
	captureDriverLog(t)
	fixture, want := citationWindowFixture()
	for _, failure := range []struct {
		name    string
		querier citationWindowQuerier
	}{
		{"second scan", citationWindowQuerier{badScan: 2}},
		{"iteration", citationWindowQuerier{failed: true}},
		{"count", citationWindowQuerier{badCount: true}},
	} {
		t.Run(failure.name, func(t *testing.T) {
			page := store.PageQuery{Limit: 2}
			control := &Store{boundary: boundaryDB{q: &citationWindowQuerier{rows: fixture, total: 2}}}
			if rows, total, err := control.ListDecisionCitationPage(corpusWindowContext(t), page); err != nil || !reflect.DeepEqual(rows, want) || total != 2 {
				t.Fatalf("control: rows %+v of %d, err %v", rows, total, err)
			}
			querier := failure.querier
			querier.rows, querier.total = fixture, 2
			broken := &Store{boundary: boundaryDB{q: &querier}}
			rows, total, err := broken.ListDecisionCitationPage(corpusWindowContext(t), page)
			if !errors.Is(err, store.ErrBackendOperation) || rows != nil || total != 0 {
				t.Fatalf("rows %+v of %d, err %v, want no row, no count and the backend error", rows, total, err)
			}
		})
	}
}

// TestPostgresCitationWindowIntegration records what PostgreSQL runs for one
// citation page of a workspace with more than one batch of decisions, beside a
// workspace that holds the same IDs. The count is the only statement without a
// bound. Decision IDs that no command stores then match as
// core.DeriveDecisionCitations states.
func TestPostgresCitationWindowIntegration(t *testing.T) {
	cfg, err := pgxpool.ParseConfig(integrationDatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	tracer := &corpusWindowTracer{}
	cfg.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err = Migrate(store.WithActor(t.Context(), store.SystemActor()), pool); err != nil {
		t.Fatal(err)
	}
	st := newStore(pool)
	home := "citation-window-" + core.NewTaskID()
	bind := func(workspace string) context.Context {
		ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace)
		if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "conveyor", Base: "main"}}}); err != nil {
			t.Fatal(err)
		}
		return ctx
	}
	requirement := func(ctx context.Context, id, title, content string) {
		t.Helper()
		_, version, err := st.CreateRequirement(ctx, core.Requirement{ID: id, Slug: id, Title: title}, core.RequirementVersion{Content: content, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Cite decisions."}}, Origin: core.RequirementOriginOperator})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = st.ConfirmRequirementVersion(ctx, id, version.Version); err != nil {
			t.Fatal(err)
		}
	}
	const decisions = core.DecisionCitationChunk + 20
	var cited strings.Builder
	for n := 1; n <= decisions; n++ {
		fmt.Fprintf(&cited, " DEC-%d", n)
	}
	// The body is far larger than the page's metadata.
	body := cited.String() + "\n\n" + strings.Repeat("unrelated requirement prose. ", 1000)
	ctx, away := bind(home), bind(home+"-away")
	want := make([]core.DecisionCitation, decisions)
	for i := range want {
		id := fmt.Sprintf("DEC-%d", i+1)
		want[i] = core.DecisionCitation{DecisionID: id, Tier: core.DecisionSweepTierRequirement, DocumentID: "req-window", Title: "Home", Version: 1}
		for _, scope := range []context.Context{ctx, away} {
			if _, err = st.ProposeDecision(scope, core.Decision{ID: id, Statement: "Window.", Context: "Window.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator}); err != nil {
				t.Fatal(err)
			}
		}
	}
	requirement(ctx, "req-window", "Home", "# Home\n\nFollows"+body)
	requirement(away, "req-window", "Away", "# Away\n\nFollows"+body)

	page := store.PageQuery{Limit: 3, Offset: 100}
	tracer.drain()
	rows, total, err := st.ListDecisionCitationPage(ctx, page)
	statements := tracer.drain()
	if err != nil || !reflect.DeepEqual(rows, want[100:103]) || total != decisions {
		t.Fatalf("rows %+v of %d, err %v, want %+v of %d", rows, total, err, want[100:103], decisions)
	}
	if !reflect.DeepEqual(statements, []corpusWindowTrace{
		{label: "ListDecisionCitationPage", sql: citationWindowPageSQL, rows: 3},
		{label: "ListDecisionCitationPage", sql: citationWindowCountSQL, rows: 1},
	}) {
		t.Fatalf("statements %+v, want the page of 3 rows and then one count row", statements)
	}
	// A store that Open returns accounts for the bytes of each read.
	accounted, err := Open(store.WithActor(t.Context(), store.SystemActor()), integrationDatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer accounted.Close()
	accounted.ReadStats(1000)
	if rows, total, err = accounted.ListDecisionCitationPage(ctx, page); err != nil || !reflect.DeepEqual(rows, want[100:103]) || total != decisions {
		t.Fatalf("accounted read: rows %+v of %d, err %v, want %+v of %d", rows, total, err, want[100:103], decisions)
	}
	read := readAccountingTotals(accounted.ReadStats(1000))["ListDecisionCitationPage"]
	if read.Queries != 2 || read.Rows != 4 || read.Bytes == 0 || read.Bytes >= uint64(len(body)) {
		t.Fatalf("read accounting %+v, want 2 statements, 4 rows and less than the %d body bytes", read, len(body))
	}

	// The decisions table refuses a malformed ID, so a temporary table without
	// that check stands in for it inside one transaction.
	odd := bind(home + "-odd")
	const content = "# Odd\n\nFollows DEC-4, DEC-04, DEC-0, DEC-4', O'Brien, DEC\\-4, C:\\DEC-4\\, DEC-7\n, DEC-18446744073709551617, DEC-9 and DEC-18446744073709551616."
	requirement(odd, "req-odd", "Odd", content)
	tx, err := pool.Begin(odd)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(odd)) }()
	if _, err = tx.Exec(odd, `CREATE TEMP TABLE decisions (workspace_id text NOT NULL,id text NOT NULL) ON COMMIT DROP`); err != nil {
		t.Fatal(err)
	}
	ids := []string{"DEC-18446744073709551617", "DEC-18446744073709551616", "DEC-9", "DEC-4", "DEC-04", "DEC-0", "DEC-4'", `O'Brien`, `DEC\-4`, `DEC-4\`, "DEC-7\n", "dec-9", "DEC-", ""}
	for _, id := range ids {
		if _, err = tx.Exec(odd, `INSERT INTO decisions(workspace_id,id) VALUES($1,$2)`, home+"-odd", id); err != nil {
			t.Fatalf("insert decision %q: %v", id, err)
		}
	}
	reference := core.DeriveDecisionCitations(ids, []core.DecisionCitationSource{{Tier: core.DecisionSweepTierRequirement, DocumentID: "req-odd", Title: "Odd", Version: 1, Content: content}})
	if len(reference) != 4 || reference[0].DecisionID != "DEC-4" {
		t.Fatalf("reference derivation = %+v, want DEC-4, DEC-9 and the two long IDs", reference)
	}
	inTx := &Store{boundary: boundaryDB{q: tx}}
	for offset := range len(reference) + 1 {
		rows, total, err = inTx.ListDecisionCitationPage(odd, store.PageQuery{Limit: 1, Offset: offset})
		if single := reference[offset:min(offset+1, len(reference))]; err != nil || !slices.Equal(rows, single) || total != len(reference) {
			t.Fatalf("odd IDs, offset %d: rows %+v of %d, err %v, want %+v of %d", offset, rows, total, err, single, len(reference))
		}
	}
}
