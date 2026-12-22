package singlestore

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/s2log"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// TestTaskDetailReadsSelectBoundedRowsIntegration observes every value the
// database returns to the three detail selections before and after unrelated
// orders, document versions and bodies, other documents, and artifact blobs
// grow: each selection stays one query with the same rows and value bytes,
// and no returned value carries the unrelated sentinel (component-persistence,
// Task-detail batch reads).
func TestTaskDetailReadsSelectBoundedRowsIntegration(t *testing.T) {
	const sentinel = "SINGLESTORE-DETAIL-READ-SENTINEL"
	st := integrationStore(t)
	workspace := "detail-reads-" + strings.ToLower(core.NewTaskID())
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace)
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	seed := storetest.SeedTaskDetailReads(t, st, ctx, "s2-detail-"+strings.ToLower(core.NewTaskID()))

	recorder := &selectedBytesRecorder{needles: [][]byte{[]byte(sentinel)}}
	connector, err := mysql.NewConnector(sharedDatabase.cfg)
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(recordingConnector{Connector: connector, recorder: recorder})
	t.Cleanup(func() { _ = db.Close() })
	recorded := &Store{db: db, log: s2log.New(db)}

	type observation struct{ queries, rows, bytes int }
	observe := func() (map[string]observation, string) {
		t.Helper()
		out := map[string]observation{}
		for name, read := range map[string]func() error{
			"metadata": func() error { _, err := recorded.ListDocumentMetadata(ctx, seed.DocumentIDs); return err },
		} {
			recorder.start()
			if err := read(); err != nil {
				t.Fatal(err)
			}
			rows, bytes := recorder.totals()
			queries, hits := recorder.stop()
			if len(hits) != 0 {
				t.Fatalf("%s returned unrelated values: %v", name, hits)
			}
			out[name] = observation{queries: len(queries), rows: rows, bytes: bytes}
		}
		return out, storetest.ReadTaskDetailSelections(t, recorded, ctx, seed)
	}
	before, beforeValues := observe()
	for name, rows := range map[string]int{"metadata": 2} {
		if before[name].queries != 1 || before[name].rows != rows {
			t.Fatalf("%s = %+v, want one query returning %d rows", name, before[name], rows)
		}
	}
	storetest.GrowUnrelatedTaskDetailHistory(t, st, ctx, seed, sentinel, 2)
	storetest.GrowUnrelatedTaskDetailHistory(t, st, ctx, seed, sentinel, 8)
	after, afterValues := observe()
	for name := range before {
		if after[name] != before[name] {
			t.Fatalf("unrelated growth changed %s: before %+v after %+v", name, before[name], after[name])
		}
	}
	if afterValues != beforeValues || strings.Contains(afterValues, sentinel) {
		t.Fatalf("unrelated growth changed returned values:\nbefore %s\nafter  %s", beforeValues, afterValues)
	}
	// Growing the selected output keeps one query and one metadata row per
	// requested tier and ID.
	storetest.GrowSelectedTaskDetail(t, st, ctx, &seed, 4)
	grown, _ := observe()
	if grown["metadata"].queries != 1 || grown["metadata"].rows != before["metadata"].rows+4 || grown["metadata"].bytes <= before["metadata"].bytes {
		t.Fatalf("selected growth metadata = %+v (before %+v)", grown["metadata"], before["metadata"])
	}
}

// TestCitedDecisionsBatch observes the cited-decision read at the driver: one
// set statement for each step of the longest chain, however many decisions are
// cited, no result with a failed row, and an end to a cycle that only raw SQL
// can record (DEC-199).
func TestCitedDecisionsBatch(t *testing.T) {
	st := integrationStore(t)
	workspaceID := "cited-decisions-" + strings.ToLower(core.NewTaskID())
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspaceID)
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspaceID, Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	var roots []string
	for range 3 {
		root := storetest.ConfirmCitedDecision(t, st, ctx, "")
		storetest.ProposeCitedDecision(t, st, ctx, root)
		storetest.ConfirmCitedDecision(t, st, ctx, storetest.ConfirmCitedDecision(t, st, ctx, root))
		roots = append(roots, root)
	}
	recorder := &selectedBytesRecorder{}
	connector, err := mysql.NewConnector(sharedDatabase.cfg)
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(recordingConnector{Connector: connector, recorder: recorder})
	t.Cleanup(func() { _ = db.Close() })
	recorded := &Store{db: db, log: s2log.New(db)}
	// Each cited decision was replaced twice, so its chain has three steps:
	// the cited decision with its proposal, and each replacement.
	var decisions map[string]core.Decision
	for _, cited := range [][]string{roots[:1], roots} {
		recorder.start()
		if decisions, err = recorded.ListCitedDecisions(ctx, cited); err != nil {
			t.Fatal(err)
		}
		rows, _ := recorder.totals()
		if queries, _ := recorder.stop(); len(queries) != 3 || rows != 4*len(cited) || len(decisions) != rows {
			t.Fatalf("%d cited decisions took %d statements for %d rows and %d decisions, want 3 for %d: %q", len(cited), len(queries), rows, len(decisions), 4*len(cited), queries)
		}
	}
	recorder.start()
	if _, err = recorded.ListCitedDecisions(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if queries, _ := recorder.stop(); len(queries) != 0 {
		t.Fatalf("empty selection issued %q", queries)
	}

	cyclic := decisions[roots[0]]
	if _, err = st.db.ExecContext(ctx, `UPDATE decisions SET superseded_by=? WHERE workspace_id=? AND id=?`, cyclic.ID, workspaceID, cyclic.SupersededBy); err != nil {
		t.Fatal(err)
	}
	page, err := st.ListCitedDecisions(ctx, roots[:2])
	if err != nil {
		t.Fatalf("a cycle failed the page read: %v", err)
	}
	var locked map[string]core.Decision
	if err = st.withTx(ctx, func(tx *sql.Tx) (readErr error) {
		locked, readErr = citedDecisionsTx(ctx, tx, workspaceID, roots[:2])
		return readErr
	}); err != nil {
		t.Fatalf("a cycle failed the clock read: %v", err)
	}
	for name, read := range map[string]map[string]core.Decision{"page": page, "clock": locked} {
		answer := nextaction.ResolveCitedAuthority([]core.WorkOrderAuthorityConflictCitation{{DocumentID: roots[0]}, {DocumentID: roots[1]}}, nextaction.CitedAuthorityFacts{Decisions: read})
		if answer.Answered || answer.Direction != "" || answer.Citations[0].Successor != "" || answer.Citations[1].Successor == "" {
			t.Fatalf("%s answer = %+v, want only %s answered", name, answer, roots[1])
		}
	}

	requireNoPartialDecisions(t, collectCitedDecisions)
}

// requireNoPartialDecisions fails the second row, and then the iteration
// after two good rows, and requires no decision with either error.
func requireNoPartialDecisions(t *testing.T, collect func(detailRows) (map[string]core.Decision, error)) {
	t.Helper()
	if got, err := collect(&failingDecisionRows{rows: 2}); err != nil || len(got) != 2 {
		t.Fatalf("good rows = %+v, %v", got, err)
	}
	for name, rows := range map[string]*failingDecisionRows{"scan": {rows: 2, scanErrAt: 2}, "iteration": {rows: 2, iterationErr: true}} {
		if got, err := collect(rows); err == nil || got != nil {
			t.Fatalf("%s error returned %+v, %v; want no decision and the error", name, got, err)
		}
	}
}

type failingDecisionRows struct {
	rows, scanErrAt, read int
	iterationErr          bool
}

func (r *failingDecisionRows) Next() bool { r.read++; return r.read <= r.rows }

func (r *failingDecisionRows) Scan(dest ...any) error {
	if r.read == r.scanErrAt {
		return errors.New("scan failed")
	}
	*dest[0].(*string) = fmt.Sprintf("DEC-%d", r.read)
	return nil
}

func (r *failingDecisionRows) Err() error {
	if r.iterationErr {
		return errors.New("iteration failed")
	}
	return nil
}
