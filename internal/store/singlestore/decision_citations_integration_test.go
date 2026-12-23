package singlestore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/s2log"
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
	st := integrationStore(t)
	workspace := "decision-citations-" + core.NewTaskID()
	ctx := documentPlanWorkspace(t, st, workspace)
	decide := func(id, supersedes string, confirm bool) {
		t.Helper()
		if _, err := st.ProposeDecision(ctx, core.Decision{ID: id, Statement: "Fixture " + id + ".", Context: "Citation fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator, Supersedes: supersedes}); err != nil {
			t.Fatal(err)
		}
		if confirm {
			if _, err := st.ConfirmDecision(ctx, id); err != nil {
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
	if _, err := st.DismissDecision(ctx, "DEC-9"); err != nil {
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
	if _, err = st.db.ExecContext(ctx, `UPDATE requirement_versions SET confirmed_by='legacy' WHERE workspace_id=? AND requirement_id='req-oldconfirm'`, workspace); err != nil {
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
	st := integrationStore(t)
	workspace := "decision-citations-chunks-" + core.NewTaskID()
	ctx := documentPlanWorkspace(t, st, workspace)
	const decisions = 250
	const noiseDocuments = 20
	const noiseBodyBytes = 4 << 10
	for i := range decisions {
		if _, err := st.ProposeDecision(ctx, core.Decision{ID: fmt.Sprintf("DEC-%d", 100+i), Statement: "Fixture.", Context: "Citation fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator}); err != nil {
			t.Fatal(err)
		}
	}
	pad := strings.Repeat("unrelated requirement prose. ", noiseBodyBytes/28+1)
	for i := range noiseDocuments {
		id := fmt.Sprintf("req-chunk-noise-%d", i)
		if _, _, err := st.CreateRequirement(ctx, core.Requirement{ID: id, Title: "Chunk noise " + id}, core.RequirementVersion{Content: "# Chunk noise\n\n" + pad, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Cite decisions."}}, Origin: core.RequirementOriginOperator}); err != nil {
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

// TestDecisionCitationsBindQuoteAndBackslashIDsIntegration proves decision
// IDs reach the citation statement as bound arguments: IDs that hold ' and \
// neither break the statement nor change in transit. A literal \- would read
// as -, so the stored ID DEC\-4 must not take DEC-4's citations
// (component-document-corpus, Decision citations).
func TestDecisionCitationsBindQuoteAndBackslashIDsIntegration(t *testing.T) {
	st := integrationStore(t)
	workspace := "decision-citations-bind-" + core.NewTaskID()
	ctx := documentPlanWorkspace(t, st, workspace)
	if _, err := st.ProposeDecision(ctx, core.Decision{ID: "DEC-4", Statement: "Fixture DEC-4.", Context: "Citation fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator}); err != nil {
		t.Fatal(err)
	}
	_, version, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-bind", Title: "Bound IDs"}, core.RequirementVersion{Content: "# Bound IDs\n\nCites DEC-4, O'Brien, and a path C:\\DEC-4\\.", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Cite decisions."}}, Origin: core.RequirementOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, "req-bind", version.Version); err != nil {
		t.Fatal(err)
	}
	// ValidateDecision admits only DEC-n, so no command stores these IDs;
	// they are inserted directly, as rows an older writer could have left.
	odd := []string{`DEC-4'`, `O'Brien`, `DEC\-4`, `DEC-4\`, `\'DEC-4`, `DEC-4\\`}
	for _, id := range odd {
		if _, err = st.db.ExecContext(ctx, `INSERT INTO decisions(workspace_id,id,statement,context,alternatives_rejected,status,origin,created_at) VALUES(?,?,'Fixture.','Citation fixture.','None.','proposed','operator',UTC_TIMESTAMP(6))`, workspace, id); err != nil {
			t.Fatalf("insert decision %q: %v", id, err)
		}
	}
	st.ReadStats(1000)
	got, err := st.ListDecisionCitations(ctx)
	if err != nil {
		t.Fatalf("citations with quote and backslash IDs: %v", err)
	}
	want := []core.DecisionCitation{{DecisionID: "DEC-4", Tier: core.DecisionSweepTierRequirement, DocumentID: "req-bind", Title: "Bound IDs", Version: 1}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("citations = %+v\nwant %+v", got, want)
	}
	reference := core.DeriveDecisionCitations(append([]string{"DEC-4"}, odd...), []core.DecisionCitationSource{{Tier: core.DecisionSweepTierRequirement, DocumentID: "req-bind", Title: "Bound IDs", Version: 1, Content: "# Bound IDs\n\nCites DEC-4, O'Brien, and a path C:\\DEC-4\\."}})
	if !reflect.DeepEqual(got, reference) {
		t.Fatalf("citations = %+v, reference derivation %+v", got, reference)
	}
	if queries := readAccountingTotals(st.ReadStats(1000))["ListDecisionCitations"].Queries; queries != 2 {
		t.Fatalf("ListDecisionCitations queries = %d, want the decision list and one batch", queries)
	}
}

// documentPlanWorkspace bootstraps workspace ws with one repository and
// returns a context that acts in it as the system actor.
func documentPlanWorkspace(t *testing.T, st *Store, ws string) context.Context {
	t.Helper()
	ctx := store.WithActor(store.WithWorkspace(t.Context(), ws), store.SystemActor())
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: ws, Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	return ctx
}

// The two statements of a citation page, whole and with single spaces.
const (
	citationWindowFrom = `FROM (SELECT 'requirement' AS tier,r.id AS document_id,r.title AS title,r.current_version AS version, CONCAT('|',REGEXP_REPLACE(v.content,'[^A-Za-z0-9_-]','|','g'),'|') AS tokens ` +
		`FROM requirements r JOIN requirement_versions v ON v.workspace_id=r.workspace_id AND v.requirement_id=r.id AND v.version=r.current_version ` +
		`WHERE r.workspace_id=? AND r.archived_at IS NULL AND v.confirmed ` +
		`UNION ALL SELECT 'system_design' AS tier,d.id AS document_id,d.title AS title,d.current_version AS version, CONCAT('|',REGEXP_REPLACE(v.content,'[^A-Za-z0-9_-]','|','g'),'|') AS tokens ` +
		`FROM system_designs d JOIN system_design_versions v ON v.workspace_id=d.workspace_id AND v.document_id=d.id AND v.version=d.current_version ` +
		`WHERE d.workspace_id=? AND d.archived_at IS NULL AND v.confirmed) doc ` +
		`JOIN (SELECT id AS decision_id FROM decisions WHERE workspace_id=?) k ` +
		`ON (LOCATE(BINARY(CONCAT('|',k.decision_id,'|')),BINARY(doc.tokens))>0 OR LOCATE(BINARY(CONCAT('|',k.decision_id,'-')),BINARY(doc.tokens))>0 ` +
		`OR LOCATE(BINARY(CONCAT('-',k.decision_id,'|')),BINARY(doc.tokens))>0 OR LOCATE(BINARY(CONCAT('-',k.decision_id,'-')),BINARY(doc.tokens))>0) ` +
		`WHERE BINARY(LEFT(k.decision_id,4))=BINARY('DEC-') AND LENGTH(SUBSTRING(k.decision_id,5))>0 AND BINARY(SUBSTRING(k.decision_id,5,1))<>BINARY('0') ` +
		`AND BINARY(REGEXP_REPLACE(SUBSTRING(k.decision_id,5),'[^0-9]','','g'))=BINARY(SUBSTRING(k.decision_id,5))`
	citationWindowPageSQL = `SELECT k.decision_id,doc.tier,doc.document_id,doc.title,doc.version ` + citationWindowFrom +
		` ORDER BY LENGTH(SUBSTRING(k.decision_id,5)),BINARY SUBSTRING(k.decision_id,5), CASE doc.tier WHEN 'requirement' THEN 0 ELSE 1 END,BINARY doc.title,BINARY doc.document_id LIMIT ? OFFSET ?`
	citationWindowCountSQL = `SELECT COUNT(*) ` + citationWindowFrom
)

// citationWindowStatement puts single spaces in a statement, so it compares
// with the two constants. No bracket of theirs has a space inside it.
func citationWindowStatement(query string) string {
	return strings.NewReplacer("( ", "(", " )", ")").Replace(strings.Join(strings.Fields(query), " "))
}

// citationWindowConnector serves two citation rows, or none, to the page and
// total to the count.
func citationWindowConnector(empty bool, total int64) *monitorPageConnector {
	return &monitorPageConnector{answer: func(query string) ([]string, [][]driver.Value, error) {
		if strings.HasPrefix(query, "SELECT COUNT(*)") {
			return []string{"count"}, [][]driver.Value{{total}}, nil
		}
		rows := [][]driver.Value{}
		if !empty {
			rows = append(rows, []driver.Value{"DEC-9", "requirement", "req-a", "Alpha", int64(3)}, []driver.Value{"DEC-10", "system_design", "design-b", "Beta", int64(1)})
		}
		return []string{"decision_id", "tier", "document_id", "title", "version"}, rows, nil
	}}
}

var citationWindowRows = []core.DecisionCitation{
	{DecisionID: "DEC-9", Tier: core.DecisionSweepTierRequirement, DocumentID: "req-a", Title: "Alpha", Version: 3},
	{DecisionID: "DEC-10", Tier: core.DecisionSweepTierSystemDesign, DocumentID: "design-b", Title: "Beta", Version: 1},
}

// TestSingleStoreCitationWindowStatements pins the whole statement list of a
// citation page: the bounded page first, then the count over the same
// selection, also past the end. The workspace binds the decisions and both
// document tiers, and an unrepresentable page sends nothing (DEC-197 rule 5;
// component-document-corpus).
func TestSingleStoreCitationWindowStatements(t *testing.T) {
	recorded := func(connector *monitorPageConnector) []monitorPageStatement {
		statements := connector.recorded()
		for i := range statements {
			statements[i].query = citationWindowStatement(statements[i].query)
		}
		return statements
	}
	statements := func(limit, offset int64) []monitorPageStatement {
		return []monitorPageStatement{
			{query: citationWindowPageSQL, args: []any{"demo", "demo", "demo", limit, offset}, label: "ListDecisionCitationPage"},
			{query: citationWindowCountSQL, args: []any{"demo", "demo", "demo"}, label: "ListDecisionCitationPage"},
		}
	}
	connector := citationWindowConnector(false, 7)
	st, ctx := monitorPageStore(t, connector)
	rows, total, err := st.ListDecisionCitationPage(ctx, store.PageQuery{Limit: 2, Offset: 3})
	if err != nil || !reflect.DeepEqual(rows, citationWindowRows) || total != 7 {
		t.Fatalf("rows %+v of %d, err %v, want %+v of 7", rows, total, err, citationWindowRows)
	}
	got := recorded(connector)
	if fmt.Sprintf("%#v", got) != fmt.Sprintf("%#v", statements(2, 3)) {
		t.Fatalf("statements\n%+v\nwant\n%+v", got, statements(2, 3))
	}
	from := func(statement monitorPageStatement) string {
		selection, _, _ := strings.Cut(statement.query[strings.Index(statement.query, "FROM "):], " ORDER BY ")
		return selection
	}
	if page, count := got[0], got[1]; from(page) != from(count) || !reflect.DeepEqual(page.args[:3], count.args) {
		t.Fatalf("the count selects\n%s for %v\nand the page\n%s for %v", from(count), count.args, from(page), page.args)
	}

	connector = citationWindowConnector(true, 7)
	st, ctx = monitorPageStore(t, connector)
	rows, total, err = st.ListDecisionCitationPage(ctx, store.PageQuery{Limit: 200, Offset: 200})
	if err != nil || rows == nil || len(rows) != 0 || total != 7 {
		t.Fatalf("past the end: rows %+v of %d, err %v, want an empty list of 7", rows, total, err)
	}
	if got = recorded(connector); fmt.Sprintf("%#v", got) != fmt.Sprintf("%#v", statements(200, 200)) {
		t.Fatalf("past the end: statements\n%+v\nwant\n%+v", got, statements(200, 200))
	}

	for _, page := range []store.PageQuery{{Limit: 0}, {Limit: store.MaxTaskOperationsLimit + 1}, {Limit: 1, Offset: -1}} {
		if rows, total, err = st.ListDecisionCitationPage(ctx, page); err == nil || rows != nil || total != 0 || len(connector.recorded()) != 2 {
			t.Fatalf("page %+v: rows %+v of %d, err %v, statements %+v, want a refusal without a new statement", page, rows, total, err, connector.recorded())
		}
	}
}

// TestSingleStoreCitationWindowFailures proves that a row that fails its scan,
// an iteration that ends in an error, and a failed count each return no
// citation and no count.
func TestSingleStoreCitationWindowFailures(t *testing.T) {
	captureLog(t)
	for _, failure := range []struct {
		name   string
		damage func(*monitorPageConnector)
	}{
		{"second scan", func(connector *monitorPageConnector) {
			answer := connector.answer
			connector.answer = func(query string) ([]string, [][]driver.Value, error) {
				columns, rows, err := answer(query)
				if !strings.HasPrefix(query, "SELECT COUNT(*)") {
					rows[1][4] = "not a version"
				}
				return columns, rows, err
			}
		}},
		{"iteration", func(connector *monitorPageConnector) {
			connector.iteration = func(query string) error {
				if strings.HasPrefix(query, "SELECT COUNT(*)") {
					return nil
				}
				return injectedDriverError
			}
		}},
		{"count", func(connector *monitorPageConnector) {
			answer := connector.answer
			connector.answer = func(query string) ([]string, [][]driver.Value, error) {
				columns, rows, err := answer(query)
				if strings.HasPrefix(query, "SELECT COUNT(*)") {
					rows[0][0] = "not a count"
				}
				return columns, rows, err
			}
		}},
	} {
		t.Run(failure.name, func(t *testing.T) {
			page := store.PageQuery{Limit: 2}
			st, ctx := monitorPageStore(t, citationWindowConnector(false, 2))
			if rows, total, err := st.ListDecisionCitationPage(ctx, page); err != nil || !reflect.DeepEqual(rows, citationWindowRows) || total != 2 {
				t.Fatalf("control: rows %+v of %d, err %v", rows, total, err)
			}
			connector := citationWindowConnector(false, 2)
			failure.damage(connector)
			st, ctx = monitorPageStore(t, connector)
			if rows, total, err := st.ListDecisionCitationPage(ctx, page); err == nil || rows != nil || total != 0 {
				t.Fatalf("rows %+v of %d, err %v, want an error with no row and no count", rows, total, err)
			}
		})
	}
}

// TestSingleStoreCitationWindowIntegration records what SingleStore runs for
// one citation page of a workspace with more than one batch of decisions,
// beside a workspace that holds the same IDs. The count is the only statement
// without a bound, and no document body reaches the store. Decision IDs that no
// command stores then match as core.DeriveDecisionCitations states.
func TestSingleStoreCitationWindowIntegration(t *testing.T) {
	st := integrationStore(t)
	connector, err := mysql.NewConnector(sharedDatabase.cfg)
	if err != nil {
		t.Fatal(err)
	}
	const bodyMarker = "CITATION-WINDOW-BODY"
	recorder := &selectedBytesRecorder{needles: [][]byte{[]byte(bodyMarker)}}
	db := sql.OpenDB(recordingConnector{Connector: connector, recorder: recorder})
	t.Cleanup(func() { _ = db.Close() })
	recorded := &Store{db: db, log: s2log.New(db)}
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
	home := "citation-window-" + core.NewTaskID()
	ctx, away := documentPlanWorkspace(t, st, home), documentPlanWorkspace(t, st, home+"-away")
	const decisions = core.DecisionCitationChunk + 20
	var cited strings.Builder
	want := make([]core.DecisionCitation, decisions)
	for i := range want {
		id := fmt.Sprintf("DEC-%d", i+1)
		cited.WriteString(" " + id)
		want[i] = core.DecisionCitation{DecisionID: id, Tier: core.DecisionSweepTierRequirement, DocumentID: "req-window", Title: "Home", Version: 1}
		for _, scope := range []context.Context{ctx, away} {
			if _, err = st.ProposeDecision(scope, core.Decision{ID: id, Statement: "Window.", Context: "Window.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator}); err != nil {
				t.Fatal(err)
			}
		}
	}
	requirement(ctx, "req-window", "Home", "# Home\n\n"+bodyMarker+" follows"+cited.String()+".")
	requirement(away, "req-window", "Away", "# Away\n\n"+bodyMarker+" follows"+cited.String()+".")

	recorder.start()
	if _, err = recorded.GetRequirementVersion(ctx, "req-window", 1); err != nil {
		t.Fatal(err)
	}
	if _, hits := recorder.stop(); len(hits) != 1 {
		t.Fatalf("control: the recorder saw the body marker in %v, want one statement", hits)
	}
	recorder.start()
	rows, total, err := recorded.ListDecisionCitationPage(ctx, store.PageQuery{Limit: 3, Offset: 100})
	returned, _ := recorder.totals()
	queries, hits := recorder.stop()
	if err != nil || !reflect.DeepEqual(rows, want[100:103]) || total != decisions {
		t.Fatalf("rows %+v of %d, err %v, want %+v of %d", rows, total, err, want[100:103], decisions)
	}
	for i := range queries {
		queries[i] = citationWindowStatement(queries[i])
	}
	if !reflect.DeepEqual(queries, []string{citationWindowPageSQL, citationWindowCountSQL}) {
		t.Fatalf("statements %q, want the page and then the count", queries)
	}
	if returned != 4 || len(hits) != 0 {
		t.Fatalf("%d rows reached the store, bodies in %v, want 3 rows, one count and no body", returned, hits)
	}

	odd := documentPlanWorkspace(t, st, home+"-odd")
	const content = "# Odd\n\nFollows DEC-4, DEC-04, DEC-0, DEC-4', O'Brien, DEC\\-4, C:\\DEC-4\\, DEC-7\n, DEC-18446744073709551617, DEC-9 and DEC-18446744073709551616."
	requirement(odd, "req-odd", "Odd", content)
	ids := []string{"DEC-18446744073709551617", "DEC-18446744073709551616", "DEC-9", "DEC-4", "DEC-04", "DEC-0", "DEC-4'", `O'Brien`, `DEC\-4`, `DEC-4\`, "DEC-7\n", "dec-9", "DEC-", ""}
	for _, id := range ids {
		if _, err = st.db.ExecContext(odd, `INSERT INTO decisions(workspace_id,id,statement,context,alternatives_rejected,status,origin,created_at) VALUES(?,?,'Fixture.','Citation fixture.','None.','proposed','operator',UTC_TIMESTAMP(6))`, home+"-odd", id); err != nil {
			t.Fatalf("insert decision %q: %v", id, err)
		}
	}
	reference := core.DeriveDecisionCitations(ids, []core.DecisionCitationSource{{Tier: core.DecisionSweepTierRequirement, DocumentID: "req-odd", Title: "Odd", Version: 1, Content: content}})
	if len(reference) != 4 || reference[0].DecisionID != "DEC-4" {
		t.Fatalf("reference derivation = %+v, want DEC-4, DEC-9 and the two long IDs", reference)
	}
	for offset := range len(reference) + 1 {
		rows, total, err = recorded.ListDecisionCitationPage(odd, store.PageQuery{Limit: 1, Offset: offset})
		if single := reference[offset:min(offset+1, len(reference))]; err != nil || !slices.Equal(rows, single) || total != len(reference) {
			t.Fatalf("odd IDs, offset %d: rows %+v of %d, err %v, want %+v of %d", offset, rows, total, err, single, len(reference))
		}
	}
}
