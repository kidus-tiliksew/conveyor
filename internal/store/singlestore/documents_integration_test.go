package singlestore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/s2log"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func TestSingleStoreDocumentsIntegration(t *testing.T) {
	st := integrationStore(t)
	ctx := store.WithActor(store.WithWorkspace(t.Context(), "documents"), store.Actor{ID: "operator", Role: core.ActorHuman})
	if _, err := st.CreateWorkspace(ctx, "documents", "Documents", &config.Config{Workspace: "documents"}); err != nil {
		t.Fatal(err)
	}
	create := func(id, text string) core.Requirement {
		t.Helper()
		r, v, err := st.CreateRequirement(ctx, core.Requirement{ID: id, Title: id}, core.RequirementVersion{Content: "# " + id + "\n\n" + text, Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: text}}})
		if err != nil {
			t.Fatal(err)
		}
		got, err := st.GetRequirementVersion(ctx, id, 1)
		if err != nil || got.Content != v.Content || !reflect.DeepEqual(got.Statements, v.Statements) {
			t.Fatalf("version round trip: %v", err)
		}
		if _, _, err = st.ConfirmRequirementVersion(ctx, id, 1); err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := create("req-large", strings.Repeat("Keep the recorded document history. ", 2000))
	a, b := create("req-a", "Keep A."), create("req-b", "Keep B.")
	if err := st.ArchiveRequirement(ctx, r.ID, "operator", []string{b.ID, a.ID, b.ID}); err != nil {
		t.Fatal(err)
	}
	archived, err := st.GetRequirement(ctx, r.ID)
	if err != nil || !reflect.DeepEqual(archived.SupersededBy, []string{b.ID, a.ID}) {
		t.Fatalf("archive order: %+v %v", archived, err)
	}
	if err = st.RestoreRequirement(ctx, r.ID, "operator"); err != nil {
		t.Fatal(err)
	}
	restored, err := st.GetRequirement(ctx, r.ID)
	if err != nil || restored.Archived || len(restored.SupersededBy) != 0 {
		t.Fatalf("restore: %+v %v", restored, err)
	}

	t.Run("large design and immutable versions", func(t *testing.T) {
		content := strings.Repeat("Detailed storage behavior and acceptance evidence.\n", 2000) + "\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/store/**\n```"
		d, v, e := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-large", Title: "Large design", Category: "component"}, core.SystemDesignVersion{Content: content, Origin: core.SystemDesignOriginOperator})
		if e != nil {
			t.Fatal(e)
		}
		got, e := st.GetSystemDesignVersion(ctx, d.ID, v.Version)
		if e != nil || got.Content != content {
			t.Fatalf("large design round trip: %v", e)
		}
		if _, _, e = st.ConfirmSystemDesignVersion(ctx, d.ID, v.Version); e != nil {
			t.Fatal(e)
		}
		if _, e = st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: d.ID, Content: "A later design.\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/store/**\n```", Origin: core.SystemDesignOriginOperator}); e != nil {
			t.Fatal(e)
		}
		got, e = st.GetSystemDesignVersion(ctx, d.ID, v.Version)
		if e != nil || got.Content != content || !got.Confirmed {
			t.Fatalf("immutable design changed: %v", e)
		}
	})
	t.Run("reference name concurrency", func(t *testing.T) {
		var wg sync.WaitGroup
		results := make(chan error, 2)
		for i, name := range []string{"Operator Notes", "operator notes"} {
			wg.Add(1)
			go func(i int, name string) {
				defer wg.Done()
				_, _, e := st.CreateReferenceDocument(ctx, core.ReferenceDocument{ID: []string{"ref-a", "ref-b"}[i], Name: name}, core.ReferenceDocumentVersion{Content: "notes", Filename: "notes.md", ContentType: "text/markdown"})
				results <- e
			}(i, name)
		}
		wg.Wait()
		close(results)
		success, conflict := 0, 0
		for e := range results {
			if e == nil {
				success++
			} else if errors.Is(e, store.ErrReferenceDocumentNameConflict) {
				conflict++
			} else {
				t.Fatal(e)
			}
		}
		if success != 1 || conflict != 1 {
			t.Fatalf("success=%d conflict=%d", success, conflict)
		}
	})
	t.Run("planning messages and finalization", func(t *testing.T) {
		session, e := st.CreatePlanningSession(ctx, core.PlanningSession{ID: "session-docs", Title: "Document planning", RequirementContextID: r.ID})
		if e != nil {
			t.Fatal(e)
		}
		parts := json.RawMessage(`[{"type":"text","text":"recorded planning"}]`)
		for i := 1; i <= 2; i++ {
			m, e := st.AppendPlanningMessage(ctx, core.PlanningMessage{SessionID: session.ID, Role: "user", Content: "recorded planning", Parts: parts})
			if e != nil || m.Seq != i {
				t.Fatalf("message sequence: %+v %v", m, e)
			}
		}
		messages, e := st.ListPlanningMessages(ctx, session.ID)
		if e != nil || len(messages) != 2 {
			t.Fatalf("messages: %+v %v", messages, e)
		}
		var got, want any
		_ = json.Unmarshal(messages[0].Parts, &got)
		_ = json.Unmarshal(parts, &want)
		if !reflect.DeepEqual(got, want) {
			t.Fatal("planning parts changed")
		}
		request := store.PlanningFinalizeRequest{SessionID: session.ID, RequirementID: r.ID}
		if _, e = st.FinalizePlanningSession(ctx, request); e != nil {
			t.Fatal(e)
		}
		if _, e = st.FinalizePlanningSession(ctx, request); e != nil {
			t.Fatalf("finalize retry: %v", e)
		}
		if _, e = st.AppendPlanningMessage(ctx, core.PlanningMessage{SessionID: session.ID, Role: "user", Content: "late"}); e == nil {
			t.Fatal("terminal session accepted message")
		}
		if _, e = st.ListPlanningSessions(ctx); e != nil {
			t.Fatal(e)
		}
		if _, e = st.ListPendingProposals(ctx); e != nil {
			t.Fatal(e)
		}
	})

	t.Run("event rollback", func(t *testing.T) {
		err := st.documentTx(ctx, func(tx *sql.Tx) error {
			if _, e := tx.ExecContext(ctx, `UPDATE requirements SET title='must roll back' WHERE workspace_id=? AND id=?`, "documents", r.ID); e != nil {
				return e
			}
			return insertWorkspaceEvent(ctx, tx, core.Event{Kind: "requirement.invalid", Payload: json.RawMessage(`{`)})
		})
		if err == nil {
			t.Fatal("invalid audit event committed")
		}
		got, e := st.GetRequirement(ctx, r.ID)
		if e != nil || got.Title != r.Title {
			t.Fatalf("projection escaped rollback: %+v %v", got, e)
		}
	})
	t.Run("pagination and workspace isolation", func(t *testing.T) {
		first, e := st.ListDocumentEventPage(ctx, core.LineageRequirement, r.ID, store.DocumentEventQuery{Limit: 2})
		if e != nil || first.Total < 4 || len(first.Events) != 2 {
			t.Fatalf("page: %+v %v", first, e)
		}
		if _, e = st.ProposeRequirementVersion(ctx, core.RequirementVersion{RequirementID: r.ID, Content: "# Keep a later revision.", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Keep a later revision."}}}); e != nil {
			t.Fatal(e)
		}
		pinned, e := st.ListDocumentEventPage(ctx, core.LineageRequirement, r.ID, store.DocumentEventQuery{Limit: 2, Offset: 2, SnapshotID: first.SnapshotID})
		if e != nil || pinned.Total != first.Total {
			t.Fatalf("snapshot changed: %+v %v", pinned, e)
		}
		for _, event := range pinned.Events {
			if event.ID > first.SnapshotID {
				t.Fatal("new event leaked into snapshot")
			}
		}
		other := store.WithWorkspace(ctx, "another-workspace")
		if _, e = st.GetRequirement(other, r.ID); !errors.Is(e, store.ErrNotFound) {
			t.Fatal(e)
		}
		empty, e := st.ListDocumentEventPage(other, core.LineageRequirement, r.ID, store.DocumentEventQuery{Limit: 2})
		if e != nil || empty.Total != 0 {
			t.Fatalf("workspace leak: %+v %v", empty, e)
		}
		if _, e = st.CreatePlanningSession(ctx, core.PlanningSession{ID: "bad-parent", RequirementContextID: "missing"}); !errors.Is(e, store.ErrNotFound) {
			t.Fatalf("missing parent: %v", e)
		}
	})
	t.Run("lineage rebuild and request identity", func(t *testing.T) {
		// Durable historical confirmation cannot prove its predecessor. Two
		// identical reference events deliberately make one ambiguous edge.
		e := st.documentTx(ctx, func(tx *sql.Tx) error {
			for _, event := range []core.Event{
				{Kind: "requirement.version_confirmed", Payload: core.JSONPayload(map[string]any{"requirement_id": "historical", "version": 2})},
				{Kind: "reference_document.created", Payload: core.JSONPayload(map[string]any{"document_id": "historical-reference", "version": 1})},
				{Kind: "reference_document.created", Payload: core.JSONPayload(map[string]any{"document_id": "historical-reference", "version": 1})},
				{Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"number": 99})},
			} {
				if err := insertWorkspaceEvent(ctx, tx, event); err != nil {
					return err
				}
			}
			return nil
		})
		if e != nil {
			t.Fatal(e)
		}
		request := core.LineageRebuildRequest{RequestID: "repeatable", Reason: "integration test"}
		first, e := st.RebuildLineage(ctx, request)
		if e != nil {
			t.Fatal(e)
		}
		if first.PreservedUnregenerable != 1 || first.Ambiguous != 1 || first.Unsupported != 1 {
			t.Fatalf("rebuild counts: %+v", first)
		}
		second, e := st.RebuildLineage(ctx, request)
		if e != nil || !reflect.DeepEqual(first, second) {
			t.Fatalf("rebuild retry: %+v %+v %v", first, second, e)
		}
		request.Reason = "different"
		if _, e = st.RebuildLineage(ctx, request); !errors.Is(e, store.ErrLineageRebuildConflict) {
			t.Fatal(e)
		}
		links, e := st.ListLineageNeighborhood(ctx, []core.LineageNode{{Type: core.LineageReferenceDocument, ID: "historical-reference"}}, core.LineageTraversalBudget{MaxDepth: 3, MaxNodes: 20, MaxLinks: 100})
		if e != nil || len(links) == 0 {
			t.Fatalf("neighborhood: %d %v", len(links), e)
		}
	})
	t.Run("batched lineage records and shard plan", func(t *testing.T) {
		nodes := []core.LineageNode{{Type: core.LineageRequirement, ID: r.ID}, {Type: core.LineageSystemDesign, ID: "design-large"}}
		records, e := st.ListLineageNodeRecords(ctx, nodes)
		if e != nil || records[nodes[0]].Title != r.Title || records[nodes[1]].Title != "Large design" {
			t.Fatalf("labels: %+v %v", records, e)
		}
		contexts, e := st.ListLineageContextRecords(ctx, nodes)
		if e != nil || contexts.Requirements[r.ID].Version != 1 {
			t.Fatalf("contexts: %+v %v", contexts, e)
		}
		artifacts, e := st.ListArtifactsForLineage(ctx, nodes)
		if e != nil || len(artifacts) != 0 {
			t.Fatalf("artifacts: %+v %v", artifacts, e)
		}
		rows, e := st.db.QueryContext(ctx, `EXPLAIN SELECT src_type,src_id,dst_type,dst_id,kind FROM links WHERE workspace_id='documents'`)
		if e != nil {
			t.Fatal(e)
		}
		defer rows.Close()
		var plan []string
		for rows.Next() {
			var line string
			if e = rows.Scan(&line); e != nil {
				t.Fatal(e)
			}
			plan = append(plan, line)
		}
		if e = rows.Err(); e != nil {
			t.Fatal(e)
		}
		t.Logf("workspace lineage plan:\n%s", strings.Join(plan, "\n"))
		if len(plan) == 0 {
			t.Fatal("missing query plan")
		}
	})

	t.Run("nonwaiting planning run", func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- st.WithPlanningSessionRun(ctx, "run-lock", func(context.Context) error { close(entered); <-release; return nil })
		}()
		select {
		case <-entered:
		case e := <-done:
			t.Fatal(e)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		err := st.WithPlanningSessionRun(ctx, "run-lock", func(context.Context) error { t.Error("competing callback ran"); return nil })
		close(release)
		if !errors.Is(err, store.ErrPlanningSessionRunConflict) {
			t.Fatalf("competing run=%v", err)
		}
		if err = <-done; err != nil {
			t.Fatal(err)
		}
		func() {
			defer func() {
				if recover() == nil {
					t.Error("callback panic swallowed")
				}
			}()
			_ = st.WithPlanningSessionRun(ctx, "run-lock", func(context.Context) error { panic("test release") })
		}()
		if err = st.WithPlanningSessionRun(ctx, "run-lock", func(context.Context) error { return nil }); err != nil {
			t.Fatalf("lock retained after panic: %v", err)
		}
	})
	t.Run("bundle approval and initial task activity", func(t *testing.T) {
		session, e := st.CreatePlanningSession(ctx, core.PlanningSession{ID: "bundle-session", Title: "Bundle session"})
		if e != nil {
			t.Fatal(e)
		}
		bundle, e := st.CreatePlanningBundle(ctx, core.PlanningBundle{ID: "bundle-docs", SessionID: session.ID, Title: "Document bundle", Documents: []core.PlanningBundleDocument{{Kind: core.PlanningBundleRequirement, ID: r.ID, Version: 2}}, Tasks: []core.PlanningBundleTask{{MemberID: "one", Title: "Implement document", Body: "Implement the documented change.", Repo: "conveyor"}}})
		if e != nil {
			t.Fatal(e)
		}
		approved, e := st.ApprovePlanningBundle(ctx, bundle.ID)
		if e != nil || approved.Status != core.PlanningBundleApproved {
			t.Fatalf("approve: %+v %v", approved, e)
		}
		if _, e = st.ApprovePlanningBundle(ctx, bundle.ID); e != nil {
			t.Fatalf("approve retry: %v", e)
		}
		var count int
		if e = st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE workspace_id=? AND id=?`, "documents", bundle.Tasks[0].CreatedTaskID).Scan(&count); e != nil || count != 1 {
			t.Fatalf("task identity: %d %v", count, e)
		}
		markers, e := st.ListActivityMarkers(ctx)
		if e != nil || len(markers) != 1 || markers[0].TaskID != bundle.Tasks[0].CreatedTaskID || markers[0].LastEventID == 0 {
			t.Fatalf("activity: %+v %v", markers, e)
		}
		if _, e = st.PendingProposalsProjection(ctx); e != nil {
			t.Fatal(e)
		}
	})

}

var corpusWindowPage = store.PageQuery{Limit: 2, Offset: 3}

// corpusWindowLength tells a nil slice, which a failed read returns, from an
// empty one.
func corpusWindowLength[T any](rows []T) int {
	if rows == nil {
		return -1
	}
	return len(rows)
}

// corpusWindowReads calls each new read once and reports how many rows and
// what count it returned.
var corpusWindowReads = []struct {
	label  string
	tables []string
	where  string
	order  string
	args   []any
	read   func(context.Context, *Store) (rows, total int, err error)
}{
	{"ListRequirementPage", []string{"requirements"}, "workspace_id=? AND (? OR archived_at IS NULL)", "title,id", []any{true}, func(ctx context.Context, s *Store) (int, int, error) {
		rows, total, err := s.ListRequirementPage(ctx, true, corpusWindowPage)
		return corpusWindowLength(rows), total, err
	}},
	{"ListSystemDesignPage", []string{"system_designs"}, "workspace_id=? AND (? OR archived_at IS NULL)", "category,title,id", []any{false}, func(ctx context.Context, s *Store) (int, int, error) {
		rows, total, err := s.ListSystemDesignPage(ctx, false, corpusWindowPage)
		return corpusWindowLength(rows), total, err
	}},
	{"ListReferenceDocumentPage", []string{"reference_documents"}, "workspace_id=? AND (? OR deleted_at IS NULL)", "name,id", []any{true}, func(ctx context.Context, s *Store) (int, int, error) {
		rows, total, err := s.ListReferenceDocumentPage(ctx, true, corpusWindowPage)
		return corpusWindowLength(rows), total, err
	}},
	{"ListRequirementVersionPage", []string{"requirement_versions"}, "workspace_id=? AND requirement_id=?", "version", []any{"parent"}, func(ctx context.Context, s *Store) (int, int, error) {
		rows, total, err := s.ListRequirementVersionPage(ctx, "parent", corpusWindowPage)
		return corpusWindowLength(rows), total, err
	}},
	{"ListSystemDesignVersionPage", []string{"system_design_versions"}, "workspace_id=? AND document_id=?", "version", []any{"parent"}, func(ctx context.Context, s *Store) (int, int, error) {
		rows, total, err := s.ListSystemDesignVersionPage(ctx, "parent", corpusWindowPage)
		return corpusWindowLength(rows), total, err
	}},
	{"ListReferenceDocumentVersionPage", []string{"reference_document_versions"}, "workspace_id=? AND document_id=?", "version", []any{"parent"}, func(ctx context.Context, s *Store) (int, int, error) {
		rows, total, err := s.ListReferenceDocumentVersionPage(ctx, "parent", corpusWindowPage)
		return corpusWindowLength(rows), total, err
	}},
	{"ListDecisionPage", []string{"decisions", "decision_supersession_sweeps"}, "workspace_id=?", "CAST(SUBSTRING(id,5) AS SIGNED),id", nil, func(ctx context.Context, s *Store) (int, int, error) {
		rows, total, err := s.ListDecisionPage(ctx, corpusWindowPage)
		return corpusWindowLength(rows), total, err
	}},
	{"ListRequirementPageDrift", []string{"repository_drift"}, "", "", nil, func(ctx context.Context, s *Store) (int, int, error) {
		rows, err := s.ListRequirementPageDrift(ctx, []string{"req-b", "req-a"}, []string{"task-a"})
		return corpusWindowLength(rows), len(rows), err
	}},
	{"ListPageDesignDriftCounts", []string{"repository_drift"}, "", "", nil, func(ctx context.Context, s *Store) (int, int, error) {
		counts, err := s.ListPageDesignDriftCounts(ctx, []string{"design-b", "design-a"})
		if counts == nil {
			return -1, 0, err
		}
		return len(counts), len(counts), err
	}},
}

// corpusWindowTable names the table a statement reads.
func corpusWindowTable(query string) string {
	return strings.Fields(query[strings.Index(query, "FROM ")+5:])[0]
}

// corpusWindowConnector answers the document window reads with no server: the
// count 2, and two rows for each table. badScan makes the second row of the
// named table fail its scan, and failed ends that table's iteration with an
// error after both rows.
func corpusWindowConnector(badScan, failed string) *monitorPageConnector {
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	const text = ""
	answer := func(query string) ([]string, [][]driver.Value, error) {
		table := corpusWindowTable(query)
		if strings.HasPrefix(query, "SELECT COUNT(*)") {
			return []string{"count"}, [][]driver.Value{{int64(2)}}, nil
		}
		rows := make([][]driver.Value, 2)
		for i := range rows {
			n, id := int64(i+1), fmt.Sprintf("row-%d", i+1)
			switch table {
			case "requirements":
				rows[i] = []driver.Value{"demo", id, id, id, int64(1), int64(0), nil, text, text, text, []byte("[]"), at, at}
			case "system_designs":
				rows[i] = []driver.Value{"demo", id, id, id, text, int64(1), nil, text, text, text, []byte("[]"), at, at}
			case "reference_documents":
				rows[i] = []driver.Value{id, id, int64(1), nil, at, at}
			case "requirement_versions":
				rows[i] = []driver.Value{"demo", "parent", n, id, []byte("[]"), text, text, text, text, false, text, nil, false, text, nil, nil, at, nil, text}
			case "system_design_versions":
				rows[i] = []driver.Value{"demo", "parent", n, id, []byte("[]"), text, text, text, false, text, nil, false, text, nil, at, text}
			case "reference_document_versions":
				rows[i] = []driver.Value{n, id, text, text, int64(0), text, at}
			case "decisions":
				rows[i] = []driver.Value{"demo", id, text, text, text, text, text, text, text, text, text, nil, text, nil, text, at}
			case "decision_supersession_sweeps":
				rows[i] = []driver.Value{"row-1", "row-0", "requirement", id, "open", text, at, text, nil}
			default:
				rows[i] = []driver.Value{id, text, text, text, text, text, text, int64(0), int64(0), []byte("[]"), text, at, nil, text}
				if strings.Contains(query, "COUNT(*)") {
					rows[i] = []driver.Value{id, n}
				}
			}
		}
		if table == badScan {
			// No scan target accepts this value.
			for column := range rows[1] {
				rows[1][column] = struct{}{}
			}
		}
		return make([]string, len(rows[0])), rows, nil
	}
	return &monitorPageConnector{answer: answer, iteration: func(query string) error {
		if corpusWindowTable(query) == failed && !strings.HasPrefix(query, "SELECT COUNT(*)") {
			return injectedDriverError
		}
		return nil
	}}
}

// TestSingleStoreCorpusWindowStatements pins each window read's whole
// statement list: a count, then one bounded select with the same filter, then
// for decisions the supersession records of that page alone. Every statement
// filters on the caller's workspace (DEC-197 rule 5; component-persistence).
func TestSingleStoreCorpusWindowStatements(t *testing.T) {
	for _, read := range corpusWindowReads {
		t.Run(read.label, func(t *testing.T) {
			connector := corpusWindowConnector("", "")
			st, ctx := monitorPageStore(t, connector)
			rows, total, err := read.read(ctx, st)
			if err != nil || rows != 2 || total != 2 {
				t.Fatalf("rows %d of %d, err %v, want 2 of 2", rows, total, err)
			}
			got := connector.recorded()
			var want []monitorPageStatement
			switch read.label {
			case "ListRequirementPageDrift":
				want = []monitorPageStatement{{query: "SELECT " + driftColumns + " FROM repository_drift WHERE workspace_id=? AND resolved_at IS NULL AND (requirement_id IN (?,?,?,?) OR task_id IN (?)) ORDER BY detected_at,id", args: []any{"demo", "req-a", "req-b", "req-a", "req-a", "task-a"}}}
			case "ListPageDesignDriftCounts":
				want = []monitorPageStatement{{query: "SELECT system_design_id,COUNT(*) FROM repository_drift WHERE workspace_id=? AND resolved_at IS NULL AND system_design_id IN (?,?,?,?) GROUP BY system_design_id", args: []any{"demo", "design-a", "design-b", "design-a", "design-a"}}}
			default:
				args := append([]any{"demo"}, read.args...)
				if len(got) < 2 {
					t.Fatalf("statements %+v, want a count and a page", got)
				}
				selection := got[1].query[:strings.Index(got[1].query, " WHERE ")]
				if !strings.HasSuffix(selection, " FROM "+read.tables[0]) {
					t.Fatalf("page selects %q, want table %s", selection, read.tables[0])
				}
				want = []monitorPageStatement{
					{query: "SELECT COUNT(*) FROM " + read.tables[0] + " WHERE " + read.where, args: args},
					{query: selection + " WHERE " + read.where + " ORDER BY " + read.order + " LIMIT ? OFFSET ?", args: append(slices.Clone(args), 2, 3)},
				}
			}
			if read.label == "ListDecisionPage" {
				want = append(want, monitorPageStatement{query: decisionSupersessionSweepSelect + " WHERE workspace_id=? AND decision_id IN (?,?,?,?) ORDER BY decision_id,document_tier,document_id", args: []any{"demo", "row-1", "row-2", "row-1", "row-1"}})
			}
			for i := range want {
				want[i].label = read.label
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("statements\n%+v\nwant\n%+v", got, want)
			}
		})
	}
	t.Run("empty selection", func(t *testing.T) {
		connector := corpusWindowConnector("", "")
		st, ctx := monitorPageStore(t, connector)
		drift, err := st.ListRequirementPageDrift(ctx, nil, []string{""})
		counts, countErr := st.ListPageDesignDriftCounts(ctx, nil)
		sweeps, sweepErr := st.listPageDecisionSweeps(ctx, nil)
		if err != nil || countErr != nil || sweepErr != nil || len(drift) != 0 || counts == nil || len(counts) != 0 || len(sweeps) != 0 || len(connector.recorded()) != 0 {
			t.Fatalf("drift %v, counts %v, records %v, statements %v, errors %v %v %v", drift, counts, sweeps, connector.recorded(), err, countErr, sweepErr)
		}
		if _, err = st.ListRequirementPageDrift(ctx, nil, []string{"task-a"}); err != nil {
			t.Fatal(err)
		}
		want := []monitorPageStatement{{query: "SELECT " + driftColumns + " FROM repository_drift WHERE workspace_id=? AND resolved_at IS NULL AND (task_id IN (?)) ORDER BY detected_at,id", args: []any{"demo", "task-a"}, label: "ListRequirementPageDrift"}}
		if got := connector.recorded(); !reflect.DeepEqual(got, want) {
			t.Fatalf("one task: statements %+v, want %+v", got, want)
		}
	})
	t.Run("more IDs than one statement binds", func(t *testing.T) {
		previous := hydrationChunk
		hydrationChunk = 1
		t.Cleanup(func() { hydrationChunk = previous })
		connector := corpusWindowConnector("", "")
		st, ctx := monitorPageStore(t, connector)
		drift, err := st.ListRequirementPageDrift(ctx, []string{"req-a", "req-b"}, []string{"task-a"})
		// Each statement returns the same two records, and the read keeps one
		// copy of each.
		if err != nil || len(drift) != 2 || drift[0].ID != "row-1" || drift[1].ID != "row-2" {
			t.Fatalf("drift %+v, err %v", drift, err)
		}
		const selection = " FROM repository_drift WHERE workspace_id=? AND resolved_at IS NULL AND ("
		want := []monitorPageStatement{
			{query: "SELECT " + driftColumns + selection + "requirement_id IN (?) OR task_id IN (?)) ORDER BY detected_at,id", args: []any{"demo", "req-a", "task-a"}, label: "ListRequirementPageDrift"},
			{query: "SELECT " + driftColumns + selection + "requirement_id IN (?)) ORDER BY detected_at,id", args: []any{"demo", "req-b"}, label: "ListRequirementPageDrift"},
		}
		if got := connector.recorded(); !reflect.DeepEqual(got, want) {
			t.Fatalf("statements %+v, want %+v", got, want)
		}
	})
}

// TestSingleStoreCorpusWindowFailures proves that a row that fails its scan
// and an iteration that ends in an error each return no row and no count, for
// every statement a window read iterates.
func TestSingleStoreCorpusWindowFailures(t *testing.T) {
	captureLog(t)
	for _, read := range corpusWindowReads {
		for _, table := range read.tables {
			for name, connector := range map[string]*monitorPageConnector{
				"second scan": corpusWindowConnector(table, ""),
				"iteration":   corpusWindowConnector("", table),
			} {
				t.Run(read.label+"/"+table+"/"+name, func(t *testing.T) {
					// The same read of two good rows is the control.
					st, ctx := monitorPageStore(t, corpusWindowConnector("", ""))
					if rows, total, err := read.read(ctx, st); err != nil || rows != 2 || total != 2 {
						t.Fatalf("control: rows %d of %d, err %v", rows, total, err)
					}
					st, ctx = monitorPageStore(t, connector)
					rows, total, err := read.read(ctx, st)
					if err == nil || rows != -1 || total != 0 {
						t.Fatalf("rows %d of %d, err %v, want an error with no row and no count", rows, total, err)
					}
				})
			}
		}
	}
}

// TestSingleStoreCorpusWindowIntegration records the statements that
// SingleStore runs for one list read of each document table. The count is the
// only statement without a bound, no page returns a row outside it, and drift
// is matched by requirement or by task in the database.
func TestSingleStoreCorpusWindowIntegration(t *testing.T) {
	st := integrationStore(t)
	connector, err := mysql.NewConnector(sharedDatabase.cfg)
	if err != nil {
		t.Fatal(err)
	}
	const offPage = "CORPUS-WINDOW-OFF-PAGE"
	recorder := &selectedBytesRecorder{needles: [][]byte{[]byte(offPage)}}
	db := sql.OpenDB(recordingConnector{Connector: connector, recorder: recorder})
	t.Cleanup(func() { _ = db.Close() })
	recorded := &Store{db: db, log: s2log.New(db)}
	const home = "corpus-window"
	bind := func(workspace string) context.Context {
		ctx := store.WithActor(store.WithWorkspace(t.Context(), workspace), store.Actor{ID: "operator", Role: core.ActorHuman})
		if _, err := st.CreateWorkspace(ctx, workspace, workspace, &config.Config{Workspace: workspace}); err != nil {
			t.Fatal(err)
		}
		return ctx
	}
	ctx, away := bind(home), bind(home+"-away")
	requireSeed := func(_, _ any, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const governs = "\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```"
	for _, scope := range []context.Context{ctx, away} {
		for n := 1; n <= 3; n++ {
			// The page below starts at the second row, so the first row of
			// each list carries the marker. So does every row of the other
			// workspace.
			id, marker := strconv.Itoa(n), ""
			if n == 1 || scope == away {
				marker = " " + offPage
			}
			requireSeed(st.CreateRequirement(scope, core.Requirement{ID: "req-window-" + id, Slug: "req-window-" + id, Title: "Window " + id + marker}, core.RequirementVersion{Content: "# Window " + id + marker, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Bound the read."}}, Origin: core.RequirementOriginOperator}))
			requireSeed(st.CreateSystemDesign(scope, core.SystemDesign{ID: "design-window-" + id, Slug: "design-window-" + id, Title: "Window " + id + marker, Category: "Architecture"}, core.SystemDesignVersion{Content: "# Window " + id + marker + governs, Origin: core.SystemDesignOriginOperator}))
			requireSeed(st.CreateReferenceDocument(scope, core.ReferenceDocument{ID: "ref-window-" + id, Name: "Window " + id + marker}, core.ReferenceDocumentVersion{Filename: "window.md", ContentType: "text/markdown", Content: "# Window" + marker}))
			if _, err = st.ProposeDecision(scope, core.Decision{ID: "DEC-" + id, Statement: "Window " + id + marker, Context: "Window.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator}); err != nil {
				t.Fatal(err)
			}
		}
		for n := 2; n <= 3; n++ {
			marker := ""
			if scope == away {
				marker = " " + offPage
			}
			content := fmt.Sprintf("# Window %d%s", n, marker)
			if _, err = st.ProposeRequirementVersion(scope, core.RequirementVersion{RequirementID: "req-window-1", Content: content, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Bound the read."}}, Origin: core.RequirementOriginOperator}); err != nil {
				t.Fatal(err)
			}
			if _, err = st.ProposeSystemDesignVersion(scope, core.SystemDesignVersion{DocumentID: "design-window-1", Content: content + governs, Origin: core.SystemDesignOriginOperator}); err != nil {
				t.Fatal(err)
			}
			if _, err = st.SupersedeReferenceDocument(scope, "ref-window-1", core.ReferenceDocumentVersion{Filename: "window.md", ContentType: "text/markdown", Content: content}); err != nil {
				t.Fatal(err)
			}
		}
	}
	page := store.PageQuery{Limit: 2, Offset: 1}
	for _, read := range []struct {
		label string
		read  func(context.Context, store.PageQuery) (rows, total int, err error)
	}{
		{"ListRequirementPage", func(ctx context.Context, page store.PageQuery) (int, int, error) {
			rows, total, err := recorded.ListRequirementPage(ctx, false, page)
			return len(rows), total, err
		}},
		{"ListSystemDesignPage", func(ctx context.Context, page store.PageQuery) (int, int, error) {
			rows, total, err := recorded.ListSystemDesignPage(ctx, false, page)
			return len(rows), total, err
		}},
		{"ListReferenceDocumentPage", func(ctx context.Context, page store.PageQuery) (int, int, error) {
			rows, total, err := recorded.ListReferenceDocumentPage(ctx, false, page)
			return len(rows), total, err
		}},
		{"ListRequirementVersionPage", func(ctx context.Context, page store.PageQuery) (int, int, error) {
			rows, total, err := recorded.ListRequirementVersionPage(ctx, "req-window-1", page)
			return len(rows), total, err
		}},
		{"ListSystemDesignVersionPage", func(ctx context.Context, page store.PageQuery) (int, int, error) {
			rows, total, err := recorded.ListSystemDesignVersionPage(ctx, "design-window-1", page)
			return len(rows), total, err
		}},
		{"ListReferenceDocumentVersionPage", func(ctx context.Context, page store.PageQuery) (int, int, error) {
			rows, total, err := recorded.ListReferenceDocumentVersionPage(ctx, "ref-window-1", page)
			return len(rows), total, err
		}},
		{"ListDecisionPage", func(ctx context.Context, page store.PageQuery) (int, int, error) {
			rows, total, err := recorded.ListDecisionPage(ctx, page)
			return len(rows), total, err
		}},
	} {
		recorder.start()
		rows, total, err := read.read(ctx, page)
		returned, _ := recorder.totals()
		queries, hits := recorder.stop()
		if err != nil || rows != 2 || total != 3 {
			t.Fatalf("%s: rows %d of %d, err %v, want 2 of 3", read.label, rows, total, err)
		}
		// One count row and the two rows of the page reach the store, and none
		// of them carries the marker.
		if returned != 3 || len(hits) != 0 {
			t.Fatalf("%s: %d rows reached the store, off-page rows from %v", read.label, returned, hits)
		}
		if len(queries) < 2 || !strings.HasPrefix(queries[0], "SELECT COUNT(*) FROM ") {
			t.Fatalf("%s: statements %q, want the count first", read.label, queries)
		}
		for i, query := range queries {
			if !strings.Contains(query, "WHERE workspace_id=?") {
				t.Fatalf("%s: statement %q has no workspace filter", read.label, query)
			}
			if i > 0 && !strings.HasSuffix(query, " LIMIT ? OFFSET ?") && !strings.Contains(query, "decision_id IN (") {
				t.Fatalf("%s: statement %q is not bounded by the page", read.label, query)
			}
		}
		// The recorder sees the marker when the page holds the first row.
		recorder.start()
		_, _, err = read.read(ctx, store.PageQuery{Limit: 1})
		if _, hits = recorder.stop(); err != nil || len(hits) != 1 {
			t.Fatalf("%s: first row carries no marker: hits %v, err %v", read.label, hits, err)
		}
	}

	task := func(scope context.Context, workspace, id string) string {
		t.Helper()
		if err := st.CreateTask(scope, core.Task{ID: id, Workspace: workspace, Branch: "conveyor/" + id, Title: id, State: core.TaskQueued, NextStage: core.StageTriage}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	reachable, elsewhere, awayTask := task(ctx, home, "corpus-window-reachable"), task(ctx, home, "corpus-window-elsewhere"), task(away, home+"-away", "corpus-window-away")
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	for _, drift := range []monitor.Drift{
		{ID: "both", RequirementID: "req-window-1", SystemDesignID: "design-window-1", TaskID: reachable},
		{ID: "by-requirement", RequirementID: "req-window-1", TaskID: elsewhere},
		{ID: "by-task", TaskID: reachable},
		{ID: "off-page", RequirementID: "req-window-2", SystemDesignID: "design-window-2", TaskID: elsewhere},
		{ID: "resolved", RequirementID: "req-window-1", SystemDesignID: "design-window-1", TaskID: reachable},
		{ID: "away", RequirementID: "req-window-1", SystemDesignID: "design-window-1", TaskID: awayTask},
	} {
		scope, workspace := ctx, home
		if drift.ID == "away" {
			scope, workspace = away, home+"-away"
		}
		if drift.SystemDesignID != "" {
			drift.SystemDesignVersion = 1
		}
		drift.WorkspaceID, drift.Repository, drift.Kind, drift.DetectedAt = workspace, "conveyor", monitor.DirectPush, at
		if _, _, err = st.RecordDrift(scope, drift); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = st.ResolveDrift(ctx, "resolved", "change_reverted", ""); err != nil {
		t.Fatal(err)
	}
	pageDrift := func() []string {
		t.Helper()
		drift, err := recorded.ListRequirementPageDrift(ctx, []string{"req-window-1", "req-window-3"}, []string{reachable, awayTask})
		if err != nil {
			t.Fatal(err)
		}
		ids := make([]string, len(drift))
		for i := range drift {
			ids[i] = drift[i].ID
		}
		return ids
	}
	recorder.start()
	ids := pageDrift()
	returned, _ := recorder.totals()
	if queries, _ := recorder.stop(); returned != 3 || len(queries) != 1 || !slices.Equal(ids, []string{"both", "by-requirement", "by-task"}) {
		t.Fatalf("page drift %v from %d rows of %q", ids, returned, queries)
	}
	recorder.start()
	counts, err := recorded.ListPageDesignDriftCounts(ctx, []string{"design-window-1", "design-window-3"})
	returned, _ = recorder.totals()
	if queries, _ := recorder.stop(); err != nil || returned != 1 || len(queries) != 1 || !reflect.DeepEqual(counts, map[string]int{"design-window-1": 1}) {
		t.Fatalf("design drift counts %v from %d rows of %q, err %v", counts, returned, queries, err)
	}
	// Two statements select one record twice, and the read keeps one copy.
	previous := hydrationChunk
	hydrationChunk = 1
	t.Cleanup(func() { hydrationChunk = previous })
	if ids = pageDrift(); !slices.Equal(ids, []string{"both", "by-requirement", "by-task"}) {
		t.Fatalf("page drift over several statements = %v", ids)
	}
}

// planningHistoryArms spells the pending document proposals' three arms out,
// so an arm that loses its workspace filter differs from it, and so does a
// source that gains the task_context arm.
const planningHistoryArms = `SELECT v.document_id AS proposal_id,d.title,'system_design' AS tier,v.version, CASE WHEN v.origin_task_id IS NOT NULL THEN 'task' WHEN v.origin_session_id IS NOT NULL THEN 'session' ELSE 'operator' END AS origin_type, coalesce(v.origin_task_id,v.origin_session_id,'') AS origin_id,'' AS target_kind,'' AS justification,v.created_at AS proposed_at ` +
	`FROM system_design_versions v JOIN system_designs d ON d.workspace_id=v.workspace_id AND d.id=v.document_id WHERE v.workspace_id=? AND d.archived_at IS NULL AND NOT v.confirmed AND NOT v.dismissed ` +
	`UNION ALL SELECT v.requirement_id,r.title,'requirement' AS tier,v.version, CASE WHEN v.origin_task_id <> '' THEN 'task' WHEN v.origin_session_id <> '' THEN 'session' WHEN v.origin_drift_id <> '' THEN 'drift' ELSE v.origin END AS origin_type, coalesce(nullif(v.origin_task_id,''),nullif(v.origin_session_id,''),nullif(v.origin_drift_id,''),'') AS origin_id,'' AS target_kind,'' AS justification,v.created_at AS proposed_at ` +
	`FROM requirement_versions v JOIN requirements r ON r.workspace_id=v.workspace_id AND r.id=v.requirement_id WHERE v.workspace_id=? AND r.archived_at IS NULL AND NOT v.confirmed AND NOT v.retired AND v.version > coalesce(r.current_version,0) ` +
	`UNION ALL SELECT d.id,d.statement,'decision' AS tier,NULL AS version, CASE WHEN d.origin_task_id IS NOT NULL THEN 'task' WHEN d.origin_session_id IS NOT NULL THEN 'session' ELSE 'operator' END AS origin_type, coalesce(d.origin_task_id,d.origin_session_id,'') AS origin_id,'' AS target_kind,'' AS justification,d.created_at AS proposed_at ` +
	`FROM decisions d WHERE d.workspace_id=? AND d.status='proposed'`

var planningHistoryPage = store.PageQuery{Limit: 2, Offset: 1}

// planningHistoryKeys names each row a read returned. A failed read returns a
// nil slice, which stays nil.
func planningHistoryKeys[T any](rows []T, key func(T) string) []string {
	if rows == nil {
		return nil
	}
	keys := make([]string, len(rows))
	for i, row := range rows {
		keys[i] = key(row)
	}
	return keys
}

// planningHistoryReads calls each paged planning read once. selection is the
// page statement before its filter, source is what the count reads, and window
// is what the integration fixture serves for planningHistoryPage.
var planningHistoryReads = []struct {
	label     string
	selection string
	source    string
	where     string
	order     string
	args      []any
	window    []string
	read      func(context.Context, *Store, store.PageQuery) (keys []string, total int, err error)
}{
	{"ListPlanningSessionPage", planningSessionSelect, "planning_sessions", " WHERE workspace_id=?", "updated_at DESC,id", []any{"demo"}, []string{"session-history-3", "session-history-2"}, func(ctx context.Context, s *Store, page store.PageQuery) ([]string, int, error) {
		rows, total, err := s.ListPlanningSessionPage(ctx, page)
		return planningHistoryKeys(rows, func(row core.PlanningSession) string { return row.ID }), total, err
	}},
	{"ListPlanningMessagePage", planningMessageSelect, "planning_messages", " WHERE workspace_id=? AND session_id=?", "seq", []any{"demo", "session-history-1"}, []string{"session-history-1 2", "session-history-1 3"}, func(ctx context.Context, s *Store, page store.PageQuery) ([]string, int, error) {
		rows, total, err := s.ListPlanningMessagePage(ctx, "session-history-1", page)
		return planningHistoryKeys(rows, func(row core.PlanningMessage) string { return fmt.Sprintf("%s %d", row.SessionID, row.Seq) }), total, err
	}},
	{"ListPlanningBundlePage", planningBundleSelect, "planning_bundles", " WHERE workspace_id=?", "created_at DESC,id", []any{"demo"}, []string{"bundle-history-2", "bundle-history-3"}, func(ctx context.Context, s *Store, page store.PageQuery) ([]string, int, error) {
		rows, total, err := s.ListPlanningBundlePage(ctx, page)
		return planningHistoryKeys(rows, func(row core.PlanningBundle) string { return row.ID }), total, err
	}},
	{"PendingProposalsProjectionPage", "SELECT proposal_id,title,tier,version,origin_type,origin_id,target_kind,justification,proposed_at FROM ( " + planningHistoryArms + " ) pending", "( " + planningHistoryArms + " ) pending", "", "proposed_at,tier,proposal_id,version", []any{"demo", "demo", "demo"}, []string{"system_design design-history v1", "decision DEC-1 v0"}, func(ctx context.Context, s *Store, page store.PageQuery) ([]string, int, error) {
		rows, total, err := s.PendingProposalsProjectionPage(ctx, page)
		return planningHistoryKeys(rows, func(row core.PendingProposal) string { return fmt.Sprintf("%s %s v%d", row.Tier, row.ID, row.Version) }), total, err
	}},
}

// planningHistoryFixtureKeys are the two rows the scripted answers hold for
// each read. The second proposal has no version.
var planningHistoryFixtureKeys = map[string][]string{
	"ListPlanningSessionPage":        {"row-1", "row-2"},
	"ListPlanningMessagePage":        {"session-history-1 1", "session-history-1 2"},
	"ListPlanningBundlePage":         {"row-1", "row-2"},
	"PendingProposalsProjectionPage": {"requirement row-1 v1", "decision row-2 v0"},
}

// planningHistoryConnector answers the planning window reads with no server:
// the count 5 and two rows. failure names the one step that fails: count,
// page, scan of the second row, or iteration.
func planningHistoryConnector(failure string) *monitorPageConnector {
	at, list := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC), []byte(`[]`)
	counts := func(query string) bool { return strings.HasPrefix(query, "SELECT COUNT(*)") }
	answer := func(query string) ([]string, [][]driver.Value, error) {
		if counts(query) {
			if failure == "count" {
				return nil, nil, injectedDriverError
			}
			return []string{"count"}, [][]driver.Value{{int64(5)}}, nil
		}
		if failure == "page" {
			return nil, nil, injectedDriverError
		}
		rows := make([][]driver.Value, 2)
		for i := range rows {
			n, id := int64(i+1), fmt.Sprintf("row-%d", i+1)
			switch {
			case strings.Contains(query, "FROM planning_sessions"):
				rows[i] = []driver.Value{"demo", id, id, "active", "bundle", "", "", "", "", "", "", "", "", "", int64(0), int64(0), "", []byte(`{}`), nil, at, at, nil}
			case strings.Contains(query, "FROM planning_messages"):
				rows[i] = []driver.Value{"demo", "session-history-1", n, "user", id, list, at}
			case strings.Contains(query, "FROM planning_bundles"):
				rows[i] = []driver.Value{id, "session-history-1", id, list, list, "pending", "", "", at, nil, "demo"}
			case n == 1:
				rows[i] = []driver.Value{id, id, "requirement", n, "operator", "", "", "", at}
			default:
				rows[i] = []driver.Value{id, id, "decision", nil, "operator", "", "", "", at}
			}
		}
		if failure == "scan" {
			// No scan target accepts this value.
			for column := range rows[1] {
				rows[1][column] = struct{}{}
			}
		}
		return make([]string, len(rows[0])), rows, nil
	}
	return &monitorPageConnector{answer: answer, iteration: func(query string) error {
		if failure == "iteration" && !counts(query) {
			return injectedDriverError
		}
		return nil
	}}
}

// TestSingleStorePlanningHistoryStatements pins the two statements of each
// paged planning read: the count of the whole list, then one bounded select
// with the same filter. Every statement, and each arm of the proposal union,
// filters on the caller's workspace (DEC-197 rule 5; component-persistence).
func TestSingleStorePlanningHistoryStatements(t *testing.T) {
	for _, read := range planningHistoryReads {
		t.Run(read.label, func(t *testing.T) {
			connector := planningHistoryConnector("")
			st, ctx := monitorPageStore(t, connector)
			keys, total, err := read.read(ctx, st, planningHistoryPage)
			if err != nil || total != 5 || !slices.Equal(keys, planningHistoryFixtureKeys[read.label]) {
				t.Fatalf("rows %v of %d, err %v, want %v of 5", keys, total, err, planningHistoryFixtureKeys[read.label])
			}
			got := connector.recorded()
			for i := range got {
				got[i].query = strings.Join(strings.Fields(got[i].query), " ")
			}
			want := []monitorPageStatement{
				{label: read.label, query: "SELECT COUNT(*) FROM " + read.source + read.where, args: read.args},
				{label: read.label, query: strings.Join(strings.Fields(read.selection), " ") + read.where + " ORDER BY " + read.order + " LIMIT ? OFFSET ?", args: append(slices.Clone(read.args), 2, 1)},
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("statements\n%+v\nwant\n%+v", got, want)
			}
		})
	}
}

// TestSingleStorePlanningHistoryFailures proves that a failure at any step of
// a paged planning read returns no row and no count.
func TestSingleStorePlanningHistoryFailures(t *testing.T) {
	captureLog(t)
	for _, read := range planningHistoryReads {
		for _, failure := range []string{"count", "page", "scan", "iteration"} {
			t.Run(read.label+"/"+failure, func(t *testing.T) {
				// The same read of two good rows is the control.
				st, ctx := monitorPageStore(t, planningHistoryConnector(""))
				if keys, total, err := read.read(ctx, st, planningHistoryPage); err != nil || len(keys) != 2 || total != 5 {
					t.Fatalf("control: rows %v of %d, err %v", keys, total, err)
				}
				st, ctx = monitorPageStore(t, planningHistoryConnector(failure))
				keys, total, err := read.read(ctx, st, planningHistoryPage)
				if err == nil || keys != nil || total != 0 {
					t.Fatalf("rows %v of %d, err %v, want an error with no row and no count", keys, total, err)
				}
			})
		}
	}
}

// seedPlanningHistory stores three sessions, three messages, three bundles, and
// three pending document proposals in one workspace, and one proposed task
// context, which no page holds. first marks the first row of each list, and
// rest marks every other row.
func seedPlanningHistory(t *testing.T, st *Store, ctx context.Context, task core.Task, first, rest string) {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	past := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	statements := []core.RequirementStatement{{ID: "REQ-1", Statement: "Bound the read."}}
	for _, id := range []string{"req-history", "req-history-confirmed"} {
		_, _, err := st.CreateRequirement(ctx, core.Requirement{ID: id, Slug: id, Title: "History" + first}, core.RequirementVersion{Content: "# History" + first, Statements: statements, Origin: core.RequirementOriginOperator, CreatedAt: past})
		must(err)
	}
	_, _, err := st.ConfirmRequirementVersion(ctx, "req-history-confirmed", 1)
	must(err)
	_, _, err = st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-history", Slug: "design-history", Title: "History" + rest, Category: "Architecture"}, core.SystemDesignVersion{Content: "# History" + rest + "\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginOperator})
	must(err)
	_, err = st.ProposeDecision(ctx, core.Decision{ID: "DEC-1", Statement: "History" + rest, Context: "History.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator})
	must(err)
	must(st.CreateTask(ctx, task))
	_, suppressed, err := st.ProposeTaskContext(ctx, core.TaskContextProposalInput{TaskID: task.ID, TargetKind: core.TaskContextProposalRequirement, TargetID: "req-history-confirmed", Source: core.TaskContextProposalTriage, Justification: "History context."})
	must(err)
	if suppressed {
		t.Fatal("the context proposal was suppressed")
	}
	for n := 1; n <= 3; n++ {
		marker := rest
		if n == 1 {
			marker = first
		}
		id := strconv.Itoa(n)
		_, err = st.CreatePlanningSession(ctx, core.PlanningSession{ID: "session-history-" + id, Title: "History " + id + marker, Goal: core.PlanningGoalBundle})
		must(err)
		_, err = st.CreatePlanningBundle(ctx, core.PlanningBundle{ID: "bundle-history-" + id, SessionID: "session-history-1", Title: "History " + id + marker, CreatedAt: past.Add(-time.Duration(n) * time.Hour),
			Documents: []core.PlanningBundleDocument{{Kind: core.PlanningBundleSystemDesign, ID: "design-history", Version: 1}},
			Tasks:     []core.PlanningBundleTask{{MemberID: "one", Title: "History task", Body: "Fixture.", Repo: "conveyor"}}})
		must(err)
	}
	// The messages move the first session to the front.
	for n := 1; n <= 3; n++ {
		marker := rest
		if n == 1 {
			marker = first
		}
		_, err = st.AppendPlanningMessage(ctx, core.PlanningMessage{SessionID: "session-history-1", Role: core.PlanningMessageUser, Content: fmt.Sprintf("History %d%s", n, marker)})
		must(err)
	}
}

// TestSingleStorePlanningHistoryIntegration records the statements that
// SingleStore runs for one read of each planning list. The count is the only
// statement without a bound, and no row outside the page reaches the store.
func TestSingleStorePlanningHistoryIntegration(t *testing.T) {
	st := integrationStore(t)
	connector, err := mysql.NewConnector(sharedDatabase.cfg)
	if err != nil {
		t.Fatal(err)
	}
	const offPage = "PLANNING-HISTORY-OFF-PAGE"
	recorder := &selectedBytesRecorder{needles: [][]byte{[]byte(offPage)}}
	db := sql.OpenDB(recordingConnector{Connector: connector, recorder: recorder})
	t.Cleanup(func() { _ = db.Close() })
	recorded := &Store{db: db, log: s2log.New(db)}
	bind := func(workspace, rest string) context.Context {
		ctx := store.WithActor(store.WithWorkspace(t.Context(), workspace), store.Actor{ID: "operator", Role: core.ActorHuman})
		if _, err := st.CreateWorkspace(ctx, workspace, workspace, &config.Config{Workspace: workspace}); err != nil {
			t.Fatal(err)
		}
		// The page starts at the second row, so the first row of each list
		// carries the marker. So does every row of the other workspace.
		id := workspace + "-task"
		seedPlanningHistory(t, st, ctx, core.Task{ID: id, Workspace: workspace, Branch: "conveyor/" + id, Title: id, State: core.TaskQueued, NextStage: core.StageTriage}, " "+offPage, rest)
		return ctx
	}
	ctx := bind("planning-history", "")
	bind("planning-history-away", " "+offPage)
	for _, read := range planningHistoryReads {
		recorder.start()
		keys, total, err := read.read(ctx, recorded, planningHistoryPage)
		returned, _ := recorder.totals()
		queries, hits := recorder.stop()
		if err != nil || total != 3 || !slices.Equal(keys, read.window) {
			t.Fatalf("%s: rows %v of %d, err %v, want %v of 3", read.label, keys, total, err, read.window)
		}
		// One count row and the two rows of the page reach the store.
		if returned != 3 || len(hits) != 0 {
			t.Fatalf("%s: %d rows reached the store, off-page rows from %v", read.label, returned, hits)
		}
		if len(queries) != 2 || !strings.HasPrefix(queries[0], "SELECT COUNT(*) FROM ") || !strings.HasSuffix(queries[1], " LIMIT ? OFFSET ?") {
			t.Fatalf("%s: statements %q, want the count and then one bounded page", read.label, queries)
		}
		for _, query := range queries {
			if !strings.Contains(query, "workspace_id=?") {
				t.Fatalf("%s: statement %q has no workspace filter", read.label, query)
			}
		}
		// The recorder sees the marker when the page holds the first row.
		recorder.start()
		_, _, err = read.read(ctx, recorded, store.PageQuery{Limit: 1})
		if _, hits = recorder.stop(); err != nil || len(hits) != 1 {
			t.Fatalf("%s: first row carries no marker: hits %v, err %v", read.label, hits, err)
		}
	}
}
