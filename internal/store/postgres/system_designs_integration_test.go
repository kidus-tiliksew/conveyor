package postgres

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

func TestSystemDesignOwnershipForeignKeysIntegration(t *testing.T) {
	st, err := Open(store.WithActor(t.Context(), store.SystemActor()), integrationDatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	workspace := "postgres-design-fk-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace)
	if _, err = st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	document, _, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-owned", Title: "Owned design", Category: "Architecture"}, core.SystemDesignVersion{Content: "# Owned\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	session, err := st.CreatePlanningSession(ctx, core.PlanningSession{ID: "session-owned", Goal: core.PlanningGoalSystemDesign, SystemDesignContextID: document.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.FinalizePlanningSession(ctx, store.PlanningFinalizeRequest{SessionID: session.ID, SystemDesignID: document.ID, Title: "Owned design"}); err != nil {
		t.Fatal(err)
	}
	if _, err = st.pool.Exec(ctx, `DELETE FROM system_designs WHERE workspace_id=$1 AND id=$2`, workspace, document.ID); err != nil {
		t.Fatal(err)
	}
	stored, err := st.GetPlanningSession(ctx, session.ID)
	if err != nil || stored.SystemDesignContextID != "" || stored.ProducedSystemDesignID != "" {
		t.Fatalf("planning session=%+v err=%v", stored, err)
	}
	var versions int
	if err = st.pool.QueryRow(ctx, `SELECT count(*) FROM system_design_versions WHERE workspace_id=$1 AND document_id=$2`, workspace, document.ID).Scan(&versions); err != nil || versions != 0 {
		t.Fatalf("remaining versions=%d err=%v", versions, err)
	}
}

func TestListGovernanceDesignsFiltersBeforeLoadingContentIntegration(t *testing.T) {
	st, err := Open(store.WithActor(t.Context(), store.SystemActor()), integrationDatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	workspace := "postgres-governance-scope-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace)
	if _, err = st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "conveyor", Base: "main"}, {Name: "other", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	// The two mixed fixtures hold the repository and a non-empty list on
	// different scope elements, so a filter testing them independently fails
	// (req-task-authority-boundary REQ-5).
	for _, fixture := range []struct{ id, fence string }{
		{"design-conveyor", "- repo: conveyor\n  paths:\n    - internal/**"},
		{"design-other", "- repo: other\n  paths:\n    - internal/**"},
		{"design-no-path", "- repo: conveyor\n  paths: []"},
		{"design-empty-here", "- repo: conveyor\n  paths: []\n- repo: other\n  paths:\n    - internal/**"},
		{"design-empty-elsewhere", "- repo: conveyor\n  paths:\n    - cmd/**\n- repo: other\n  paths: []"},
	} {
		document, version, createErr := st.CreateSystemDesign(ctx, core.SystemDesign{ID: fixture.id, Title: fixture.id, Category: "Architecture"}, core.SystemDesignVersion{Content: "# " + fixture.id + "\n\n```conveyor:governs\n" + fixture.fence + "\n```", Origin: core.SystemDesignOriginOperator})
		if createErr != nil {
			t.Fatal(createErr)
		}
		if _, _, createErr = st.ConfirmSystemDesignVersion(ctx, document.ID, version.Version); createErr != nil {
			t.Fatal(createErr)
		}
	}
	for repository, want := range map[string][]string{
		"conveyor": {"design-conveyor", "design-empty-elsewhere"},
		"other":    {"design-empty-here", "design-other"},
		"absent":   {},
	} {
		designs, listErr := st.ListGovernanceDesigns(ctx, repository)
		if listErr != nil {
			t.Fatal(listErr)
		}
		got := make([]string, 0, len(designs))
		for _, design := range designs {
			if design.Content == "" {
				t.Fatalf("%s governance omitted content: %+v", repository, design)
			}
			got = append(got, design.ID)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%s governance=%v want %v", repository, got, want)
		}
	}
}

// TestListGovernanceDesignsOneStatementIntegration proves the governance
// read is one statement that returns content, admits no design of another
// repository, and succeeds when another repository's design holds a governs
// value that does not decode (req-task-authority-boundary REQ-5).
func TestListGovernanceDesignsOneStatementIntegration(t *testing.T) {
	st, err := Open(store.WithActor(t.Context(), store.SystemActor()), integrationDatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	workspace := "postgres-governance-one-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace)
	if _, err = st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "conveyor", Base: "main"}, {Name: "other", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	contents := map[string]string{}
	for _, fixture := range []struct{ id, fence string }{
		{"design-a", "- repo: conveyor\n  paths:\n    - internal/**"},
		{"design-b", "- repo: conveyor\n  paths:\n    - cmd/**\n- repo: other\n  paths:\n    - web/**"},
		{"design-other", "- repo: other\n  paths:\n    - internal/**"},
		{"design-other-bad", "- repo: other\n  paths:\n    - docs/**"},
		{"design-other-bad-repo", "- repo: other\n  paths:\n    - scripts/**"},
	} {
		content := "# " + fixture.id + "\n\n```conveyor:governs\n" + fixture.fence + "\n```"
		document, version, createErr := st.CreateSystemDesign(ctx, core.SystemDesign{ID: fixture.id, Title: fixture.id, Category: "Architecture"}, core.SystemDesignVersion{Content: content, Origin: core.SystemDesignOriginOperator})
		if createErr != nil {
			t.Fatal(createErr)
		}
		if _, _, createErr = st.ConfirmSystemDesignVersion(ctx, document.ID, version.Version); createErr != nil {
			t.Fatal(createErr)
		}
		contents[fixture.id] = content
	}
	// No command writes a governs value that does not decode, so the two
	// other-repository rows are rewritten directly: one holds a scalar scope
	// element and one names its repository with a number.
	for id, raw := range map[string]string{
		"design-other-bad":      `[{"repository":"other","paths":["docs/**"]},5]`,
		"design-other-bad-repo": `[{"repository":7,"paths":["scripts/**"]},{"repository":"other","paths":"scripts/**"}]`,
	} {
		tag, execErr := st.pool.Exec(ctx, `UPDATE system_design_versions v SET governs=$3::jsonb FROM system_designs d WHERE d.workspace_id=v.workspace_id AND d.id=v.document_id AND v.version=d.current_version AND v.workspace_id=$1 AND v.document_id=$2`, workspace, id, raw)
		if execErr != nil || tag.RowsAffected() != 1 {
			t.Fatalf("rewrite %s governs: rows=%d err=%v", id, tag.RowsAffected(), execErr)
		}
	}
	st.ReadStats(1 << 16) // start from an empty interval
	designs, err := st.ListGovernanceDesigns(ctx, "conveyor")
	if err != nil {
		t.Fatalf("governance read failed on another repository's undecodable governs: %v", err)
	}
	if got := readAccountingTotals(st.ReadStats(1 << 16))["ListGovernanceDesigns"].Queries; got != 1 {
		t.Fatalf("ListGovernanceDesigns statements = %d, want 1", got)
	}
	got := make([]string, 0, len(designs))
	for _, design := range designs {
		got = append(got, design.ID)
		if design.Content != contents[design.ID] {
			t.Fatalf("%s content = %q, want %q", design.ID, design.Content, contents[design.ID])
		}
		if !core.GovernsRepositoryPaths(design.Governs, "conveyor") {
			t.Fatalf("%s returned without a conveyor scope: %+v", design.ID, design.Governs)
		}
	}
	if want := []string{"design-a", "design-b"}; !slices.Equal(got, want) {
		t.Fatalf("conveyor governance = %v, want %v", got, want)
	}
	// The same malformed rows still fail the read of the repository they
	// govern, so a malformed row never silently widens or narrows governance.
	if _, err = st.ListGovernanceDesigns(ctx, "other"); err == nil {
		t.Fatal("other governance read decoded a malformed governs value")
	}
}

// corpusWindowStatement is one statement a window read sent, with the read
// label its metrics carry.
type corpusWindowStatement struct {
	label string
	sql   string
	args  []any
}

// corpusWindowQuerier answers the document window reads with no server. It
// serves the count 2 and two rows for each table, and records every statement.
// badScan makes the second row of the named table fail its scan, and failed
// ends that table's iteration with an error after both rows.
type corpusWindowQuerier struct {
	badScan, failed string
	statements      []corpusWindowStatement
}

var errCorpusWindow = &pgconn.PgError{Code: "XX000", Message: "corpus window fixture failure"}

func (q *corpusWindowQuerier) record(ctx context.Context, sql string, args []any) {
	q.statements = append(q.statements, corpusWindowStatement{dbmetrics.ReadLabel(ctx), strings.Join(strings.Fields(sql), " "), args})
}

func (q *corpusWindowQuerier) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errors.New("a window read executes nothing")
}

func (q *corpusWindowQuerier) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	q.record(ctx, sql, args)
	return &corpusWindowRows{rows: [][]any{{2}}}
}

func (q *corpusWindowQuerier) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	q.record(ctx, sql, args)
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	text, none := "", (*time.Time)(nil)
	table := strings.Fields(sql[strings.Index(sql, "FROM ")+5:])[0]
	row := func(n int) []any {
		id := fmt.Sprintf("row-%d", n)
		switch table {
		case "requirements":
			return []any{"demo", id, id, id, int32(1), 0, none, text, text, text, []string(nil), at, at}
		case "system_designs":
			return []any{"demo", id, id, id, text, 1, none, text, text, text, []string(nil), at, at}
		case "reference_documents":
			return []any{id, id, 1, none, at, at}
		case "requirement_versions":
			return []any{"demo", "parent", n, id, []byte(`[]`), text, text, text, text, false, text, none, false, text, none, nil, at, []byte(nil), text}
		case "system_design_versions":
			return []any{"demo", "parent", n, id, []byte(`[]`), text, text, text, false, text, none, false, text, none, at, text}
		case "reference_document_versions":
			return []any{n, id, text, text, 0, text, at}
		case "decisions":
			return []any{"demo", id, text, text, text, text, text, text, text, text, text, none, text, none, text, at}
		case "decision_supersession_sweeps":
			return []any{"row-1", "row-0", "requirement", id, "open", text, at, text, none}
		}
		if strings.Contains(sql, "COUNT(*)") {
			return []any{id, n}
		}
		return []any{id, text, text, text, text, text, text, 0, int64(0), []string(nil), text, at, none, text}
	}
	rows := &corpusWindowRows{rows: [][]any{row(1), row(2)}}
	if q.badScan == table {
		rows.badScan = 2
	}
	if q.failed == table {
		rows.failure = errCorpusWindow
	}
	return rows, nil
}

// corpusWindowRows is a pgx.Rows that assigns fixture values to the store's
// scan targets.
type corpusWindowRows struct {
	pgx.Rows
	rows    [][]any
	read    int
	badScan int
	failure error
	ended   bool
}

func (r *corpusWindowRows) Next() bool {
	if r.read == len(r.rows) {
		r.ended = true
		return false
	}
	r.read++
	return true
}
func (r *corpusWindowRows) Close() {}
func (r *corpusWindowRows) Err() error {
	if r.ended {
		return r.failure
	}
	return nil
}
func (r *corpusWindowRows) Scan(dest ...any) error {
	if r.read == 0 {
		r.read = 1
	}
	if r.read == r.badScan {
		return errCorpusWindow
	}
	values := r.rows[r.read-1]
	if len(values) != len(dest) {
		return fmt.Errorf("fixture row has %d values for %d targets", len(values), len(dest))
	}
	for i, value := range values {
		target := reflect.ValueOf(dest[i]).Elem()
		source := reflect.ValueOf(value)
		switch {
		case !source.IsValid():
			target.SetZero()
		case source.CanConvert(target.Type()):
			target.Set(source.Convert(target.Type()))
		case target.Kind() == reflect.Pointer && source.CanConvert(target.Type().Elem()):
			target.Set(reflect.New(target.Type().Elem()))
			target.Elem().Set(source.Convert(target.Type().Elem()))
		default:
			return fmt.Errorf("fixture value %d is a %T for a %s", i, value, target.Type())
		}
	}
	return nil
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
	{"ListRequirementPage", []string{"requirements"}, "workspace_id=$1 AND ($2 OR archived_at IS NULL)", "title,id", []any{true}, func(ctx context.Context, s *Store) (int, int, error) {
		rows, total, err := s.ListRequirementPage(ctx, true, corpusWindowPage)
		return corpusWindowLength(rows), total, err
	}},
	{"ListSystemDesignPage", []string{"system_designs"}, "workspace_id=$1 AND ($2 OR archived_at IS NULL)", "category,title,id", []any{false}, func(ctx context.Context, s *Store) (int, int, error) {
		rows, total, err := s.ListSystemDesignPage(ctx, false, corpusWindowPage)
		return corpusWindowLength(rows), total, err
	}},
	{"ListReferenceDocumentPage", []string{"reference_documents"}, "workspace_id=$1 AND ($2 OR deleted_at IS NULL)", "name,id", []any{true}, func(ctx context.Context, s *Store) (int, int, error) {
		rows, total, err := s.ListReferenceDocumentPage(ctx, true, corpusWindowPage)
		return corpusWindowLength(rows), total, err
	}},
	{"ListRequirementVersionPage", []string{"requirement_versions"}, "workspace_id=$1 AND requirement_id=$2", "version", []any{"parent"}, func(ctx context.Context, s *Store) (int, int, error) {
		rows, total, err := s.ListRequirementVersionPage(ctx, "parent", corpusWindowPage)
		return corpusWindowLength(rows), total, err
	}},
	{"ListSystemDesignVersionPage", []string{"system_design_versions"}, "workspace_id=$1 AND document_id=$2", "version", []any{"parent"}, func(ctx context.Context, s *Store) (int, int, error) {
		rows, total, err := s.ListSystemDesignVersionPage(ctx, "parent", corpusWindowPage)
		return corpusWindowLength(rows), total, err
	}},
	{"ListReferenceDocumentVersionPage", []string{"reference_document_versions"}, "workspace_id=$1 AND document_id=$2", "version", []any{"parent"}, func(ctx context.Context, s *Store) (int, int, error) {
		rows, total, err := s.ListReferenceDocumentVersionPage(ctx, "parent", corpusWindowPage)
		return corpusWindowLength(rows), total, err
	}},
	{"ListDecisionPage", []string{"decisions", "decision_supersession_sweeps"}, "workspace_id=$1", "substring(id from 5)::integer,id", nil, func(ctx context.Context, s *Store) (int, int, error) {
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

var corpusWindowPage = store.PageQuery{Limit: 2, Offset: 3}

// corpusWindowLength tells a nil slice, which a failed read returns, from an
// empty one.
func corpusWindowLength[T any](rows []T) int {
	if rows == nil {
		return -1
	}
	return len(rows)
}

func corpusWindowContext(t *testing.T) context.Context {
	t.Helper()
	return store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
}

// TestPostgresCorpusWindowStatements pins each window read's whole statement
// list: a count, then one bounded select with the same filter, then for
// decisions the supersession records of that page alone. Every statement
// filters on the caller's workspace and carries the read's own label
// (DEC-197 rule 5; component-persistence).
func TestPostgresCorpusWindowStatements(t *testing.T) {
	for _, read := range corpusWindowReads {
		t.Run(read.label, func(t *testing.T) {
			querier := &corpusWindowQuerier{}
			rows, total, err := read.read(corpusWindowContext(t), &Store{boundary: boundaryDB{q: querier}})
			if err != nil || rows != 2 || total != 2 {
				t.Fatalf("rows %d of %d, err %v, want 2 of 2", rows, total, err)
			}
			var want []corpusWindowStatement
			switch read.label {
			case "ListRequirementPageDrift":
				want = []corpusWindowStatement{{sql: "SELECT " + driftColumns + " FROM repository_drift WHERE workspace_id=$1 AND resolved_at IS NULL AND (requirement_id=ANY($2::text[]) OR task_id=ANY($3::text[])) ORDER BY detected_at,id", args: []any{"demo", []string{"req-a", "req-b"}, []string{"task-a"}}}}
			case "ListPageDesignDriftCounts":
				want = []corpusWindowStatement{{sql: "SELECT system_design_id,COUNT(*) FROM repository_drift WHERE workspace_id=$1 AND resolved_at IS NULL AND system_design_id=ANY($2::text[]) GROUP BY system_design_id", args: []any{"demo", []string{"design-a", "design-b"}}}}
			default:
				args := append([]any{"demo"}, read.args...)
				selection := querier.statements[1].sql
				selection = selection[:strings.Index(selection, " WHERE ")]
				want = []corpusWindowStatement{
					{sql: "SELECT COUNT(*) FROM " + read.tables[0] + " WHERE " + read.where, args: args},
					{sql: fmt.Sprintf("%s WHERE %s ORDER BY %s LIMIT $%d OFFSET $%d", selection, read.where, read.order, len(args)+1, len(args)+2), args: append(slices.Clone(args), 2, 3)},
				}
				if !strings.HasSuffix(selection, " FROM "+read.tables[0]) {
					t.Fatalf("page selects %q, want table %s", selection, read.tables[0])
				}
			}
			if read.label == "ListDecisionPage" {
				want = append(want, corpusWindowStatement{sql: decisionSupersessionSweepSelect + " WHERE workspace_id=$1 AND decision_id=ANY($2::text[]) ORDER BY decision_id,document_tier,document_id", args: []any{"demo", []string{"row-1", "row-2"}}})
			}
			for i := range want {
				want[i].label = read.label
			}
			if !reflect.DeepEqual(querier.statements, want) {
				t.Fatalf("statements\n%+v\nwant\n%+v", querier.statements, want)
			}
		})
	}
	t.Run("empty selection", func(t *testing.T) {
		querier := &corpusWindowQuerier{}
		st, ctx := &Store{boundary: boundaryDB{q: querier}}, corpusWindowContext(t)
		drift, err := st.ListRequirementPageDrift(ctx, nil, []string{""})
		counts, countErr := st.ListPageDesignDriftCounts(ctx, nil)
		sweeps, sweepErr := st.listPageDecisionSweeps(ctx, nil)
		if err != nil || countErr != nil || sweepErr != nil || len(drift) != 0 || counts == nil || len(counts) != 0 || len(sweeps) != 0 || len(querier.statements) != 0 {
			t.Fatalf("drift %v, counts %v, records %v, statements %v, errors %v %v %v", drift, counts, sweeps, querier.statements, err, countErr, sweepErr)
		}
		if _, err = st.ListRequirementPageDrift(ctx, nil, []string{"task-a"}); err != nil || len(querier.statements) != 1 {
			t.Fatalf("one task: statements %v, err %v", querier.statements, err)
		}
	})
}

// TestPostgresCorpusWindowFailures proves that a row that fails its scan and
// an iteration that ends in an error each return no row and no count, for
// every statement a window read iterates.
func TestPostgresCorpusWindowFailures(t *testing.T) {
	captureDriverLog(t)
	for _, read := range corpusWindowReads {
		for _, table := range read.tables {
			for name, querier := range map[string]*corpusWindowQuerier{
				"second scan": {badScan: table},
				"iteration":   {failed: table},
			} {
				t.Run(read.label+"/"+table+"/"+name, func(t *testing.T) {
					// The same read of two good rows is the control.
					if rows, total, err := read.read(corpusWindowContext(t), &Store{boundary: boundaryDB{q: &corpusWindowQuerier{}}}); err != nil || rows != 2 || total != 2 {
						t.Fatalf("control: rows %d of %d, err %v", rows, total, err)
					}
					rows, total, err := read.read(corpusWindowContext(t), &Store{boundary: boundaryDB{q: querier}})
					if !errors.Is(err, store.ErrBackendOperation) || rows != -1 || total != 0 {
						t.Fatalf("rows %d of %d, err %v, want no row, no count and the backend error", rows, total, err)
					}
				})
			}
		}
	}
}

// corpusWindowTracer records each statement the pool sends with its read label
// and the rows its answer held.
type corpusWindowTracer struct {
	mu         sync.Mutex
	statements []*corpusWindowTrace
}

type corpusWindowTrace struct {
	label, sql string
	rows       int64
}

type corpusWindowTraceKey struct{}

func (r *corpusWindowTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	trace := &corpusWindowTrace{label: dbmetrics.ReadLabel(ctx), sql: strings.Join(strings.Fields(data.SQL), " ")}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.statements = append(r.statements, trace)
	return context.WithValue(ctx, corpusWindowTraceKey{}, trace)
}

func (r *corpusWindowTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if trace, ok := ctx.Value(corpusWindowTraceKey{}).(*corpusWindowTrace); ok {
		trace.rows = data.CommandTag.RowsAffected()
	}
}

// drain returns the statements since the last drain.
func (r *corpusWindowTracer) drain() []corpusWindowTrace {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]corpusWindowTrace, len(r.statements))
	for i, trace := range r.statements {
		out[i] = *trace
	}
	r.statements = nil
	return out
}

// TestPostgresCorpusWindowIntegration records the statements that PostgreSQL
// runs for one list read of each document table. The count is the only
// statement without a bound, no page statement returns a row outside its page,
// and drift is matched by requirement or by task in the database.
func TestPostgresCorpusWindowIntegration(t *testing.T) {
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
	home := "corpus-window-" + core.NewTaskID()
	bind := func(workspace string) context.Context {
		ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace)
		if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "conveyor", Base: "main"}}}); err != nil {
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
	for _, scope := range []context.Context{ctx, away} {
		for n := 1; n <= 3; n++ {
			id := strconv.Itoa(n)
			requireSeed(st.CreateRequirement(scope, core.Requirement{ID: "req-window-" + id, Title: "Window " + id}, core.RequirementVersion{Content: "# Window " + id, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Bound the read."}}, Origin: core.RequirementOriginOperator}))
			requireSeed(st.CreateSystemDesign(scope, core.SystemDesign{ID: "design-window-" + id, Title: "Window " + id, Category: "Architecture"}, core.SystemDesignVersion{Content: "# Window " + id + "\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginOperator}))
			requireSeed(st.CreateReferenceDocument(scope, core.ReferenceDocument{ID: "ref-window-" + id, Name: "Window " + id}, core.ReferenceDocumentVersion{Filename: "window.md", ContentType: "text/markdown", Content: "# Window"}))
			if _, err = st.ProposeDecision(scope, core.Decision{ID: "DEC-" + id, Statement: "Window " + id, Context: "Window.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator}); err != nil {
				t.Fatal(err)
			}
		}
		for n := 2; n <= 3; n++ {
			if _, err = st.ProposeRequirementVersion(scope, core.RequirementVersion{RequirementID: "req-window-1", Content: fmt.Sprintf("# Window %d", n), Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Bound the read."}}, Origin: core.RequirementOriginOperator}); err != nil {
				t.Fatal(err)
			}
			if _, err = st.ProposeSystemDesignVersion(scope, core.SystemDesignVersion{DocumentID: "design-window-1", Content: fmt.Sprintf("# Window %d\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```", n), Origin: core.SystemDesignOriginOperator}); err != nil {
				t.Fatal(err)
			}
			if _, err = st.SupersedeReferenceDocument(scope, "ref-window-1", core.ReferenceDocumentVersion{Filename: "window.md", ContentType: "text/markdown", Content: fmt.Sprintf("# Window %d", n)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	page := store.PageQuery{Limit: 2, Offset: 1}
	for _, read := range []struct {
		label string
		read  func(context.Context) (rows, total int, err error)
	}{
		{"ListRequirementPage", func(ctx context.Context) (int, int, error) {
			rows, total, err := st.ListRequirementPage(ctx, false, page)
			return len(rows), total, err
		}},
		{"ListSystemDesignPage", func(ctx context.Context) (int, int, error) {
			rows, total, err := st.ListSystemDesignPage(ctx, false, page)
			return len(rows), total, err
		}},
		{"ListReferenceDocumentPage", func(ctx context.Context) (int, int, error) {
			rows, total, err := st.ListReferenceDocumentPage(ctx, false, page)
			return len(rows), total, err
		}},
		{"ListRequirementVersionPage", func(ctx context.Context) (int, int, error) {
			rows, total, err := st.ListRequirementVersionPage(ctx, "req-window-1", page)
			return len(rows), total, err
		}},
		{"ListSystemDesignVersionPage", func(ctx context.Context) (int, int, error) {
			rows, total, err := st.ListSystemDesignVersionPage(ctx, "design-window-1", page)
			return len(rows), total, err
		}},
		{"ListReferenceDocumentVersionPage", func(ctx context.Context) (int, int, error) {
			rows, total, err := st.ListReferenceDocumentVersionPage(ctx, "ref-window-1", page)
			return len(rows), total, err
		}},
		{"ListDecisionPage", func(ctx context.Context) (int, int, error) {
			rows, total, err := st.ListDecisionPage(ctx, page)
			return len(rows), total, err
		}},
	} {
		tracer.drain()
		rows, total, err := read.read(ctx)
		statements := tracer.drain()
		if err != nil || rows != 2 || total != 3 {
			t.Fatalf("%s: rows %d of %d, err %v, want 2 of 3", read.label, rows, total, err)
		}
		if len(statements) < 2 || !strings.HasPrefix(statements[0].sql, "SELECT COUNT(*) FROM ") || statements[0].rows != 1 {
			t.Fatalf("%s: statements %+v, want the count first", read.label, statements)
		}
		for i, statement := range statements {
			if statement.label != read.label || !strings.Contains(statement.sql, "WHERE workspace_id=$1") {
				t.Fatalf("%s: statement %+v has another label or no workspace filter", read.label, statement)
			}
			if i == 0 {
				continue
			}
			if statement.rows > int64(page.Limit) || !strings.Contains(statement.sql, "LIMIT $") && !strings.Contains(statement.sql, "decision_id=ANY($2") {
				t.Fatalf("%s: statement %+v is not bounded by the page", read.label, statement)
			}
		}
	}

	task := func(scope context.Context, workspace string) string {
		t.Helper()
		created := phase61Task(workspace, "corpus-window-"+core.NewTaskID(), core.TaskRunning, "")
		if err := st.CreateTask(scope, created); err != nil {
			t.Fatal(err)
		}
		return created.ID
	}
	reachable, elsewhere, awayTask := task(ctx, home), task(ctx, home), task(away, home+"-away")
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
	tracer.drain()
	drift, err := st.ListRequirementPageDrift(ctx, []string{"req-window-1"}, []string{reachable, awayTask})
	statements := tracer.drain()
	ids := make([]string, len(drift))
	for i := range drift {
		ids[i] = drift[i].ID
	}
	if err != nil || !slices.Equal(ids, []string{"both", "by-requirement", "by-task"}) {
		t.Fatalf("page drift %v, err %v", ids, err)
	}
	if len(statements) != 1 || statements[0].rows != 3 || statements[0].label != "ListRequirementPageDrift" {
		t.Fatalf("page drift statements %+v, want one that returns 3 rows", statements)
	}
	counts, err := st.ListPageDesignDriftCounts(ctx, []string{"design-window-1", "design-window-3"})
	statements = tracer.drain()
	if err != nil || !reflect.DeepEqual(counts, map[string]int{"design-window-1": 1}) {
		t.Fatalf("design drift counts %v, err %v", counts, err)
	}
	if len(statements) != 1 || statements[0].rows != 1 || statements[0].label != "ListPageDesignDriftCounts" {
		t.Fatalf("design drift statements %+v, want one that returns 1 row", statements)
	}
}

// planningHistoryArms spells the pending document proposals' three arms out,
// so an arm that loses its workspace filter differs from it, and so does a
// source that gains the task_context arm.
const planningHistoryArms = `SELECT v.document_id AS proposal_id,d.title,'system_design' AS tier,v.version, CASE WHEN v.origin_task_id IS NOT NULL THEN 'task' WHEN v.origin_session_id IS NOT NULL THEN 'session' ELSE 'operator' END AS origin_type, coalesce(v.origin_task_id,v.origin_session_id,'') AS origin_id,'' AS target_kind,'' AS justification,v.created_at AS proposed_at ` +
	`FROM system_design_versions v JOIN system_designs d ON d.workspace_id=v.workspace_id AND d.id=v.document_id WHERE v.workspace_id=$1 AND d.archived_at IS NULL AND NOT v.confirmed AND NOT v.dismissed ` +
	`UNION ALL SELECT v.requirement_id,r.title,'requirement' AS tier,v.version, CASE WHEN v.origin_task_id <> '' THEN 'task' WHEN v.origin_session_id <> '' THEN 'session' WHEN v.origin_drift_id <> '' THEN 'drift' ELSE v.origin END AS origin_type, coalesce(nullif(v.origin_task_id,''),nullif(v.origin_session_id,''),nullif(v.origin_drift_id,''),'') AS origin_id,'' AS target_kind,'' AS justification,v.created_at AS proposed_at ` +
	`FROM requirement_versions v JOIN requirements r ON r.workspace_id=v.workspace_id AND r.id=v.requirement_id WHERE v.workspace_id=$1 AND r.archived_at IS NULL AND NOT v.confirmed AND NOT v.retired AND v.version > coalesce(r.current_version,0) ` +
	`UNION ALL SELECT d.id,d.statement,'decision' AS tier,NULL::integer AS version, CASE WHEN d.origin_task_id IS NOT NULL THEN 'task' WHEN d.origin_session_id IS NOT NULL THEN 'session' ELSE 'operator' END AS origin_type, coalesce(d.origin_task_id,d.origin_session_id,'') AS origin_id,'' AS target_kind,'' AS justification,d.created_at AS proposed_at ` +
	`FROM decisions d WHERE d.workspace_id=$1 AND d.status='proposed'`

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
	{"ListPlanningSessionPage", planningSessionSelect, "planning_sessions", " WHERE workspace_id=$1", "updated_at DESC,id", []any{"demo"}, []string{"session-history-3", "session-history-2"}, func(ctx context.Context, s *Store, page store.PageQuery) ([]string, int, error) {
		rows, total, err := s.ListPlanningSessionPage(ctx, page)
		return planningHistoryKeys(rows, func(row core.PlanningSession) string { return row.ID }), total, err
	}},
	{"ListPlanningMessagePage", planningMessageSelect, "planning_messages", " WHERE workspace_id=$1 AND session_id=$2", "seq", []any{"demo", "session-history-1"}, []string{"session-history-1 2", "session-history-1 3"}, func(ctx context.Context, s *Store, page store.PageQuery) ([]string, int, error) {
		rows, total, err := s.ListPlanningMessagePage(ctx, "session-history-1", page)
		return planningHistoryKeys(rows, func(row core.PlanningMessage) string { return fmt.Sprintf("%s %d", row.SessionID, row.Seq) }), total, err
	}},
	{"ListPlanningBundlePage", planningBundleSelect, "planning_bundles", " WHERE workspace_id=$1", "created_at DESC,id", []any{"demo"}, []string{"bundle-history-2", "bundle-history-3"}, func(ctx context.Context, s *Store, page store.PageQuery) ([]string, int, error) {
		rows, total, err := s.ListPlanningBundlePage(ctx, page)
		return planningHistoryKeys(rows, func(row core.PlanningBundle) string { return row.ID }), total, err
	}},
	{"PendingProposalsProjectionPage", "SELECT proposal_id,title,tier,version,origin_type,origin_id,target_kind,justification,proposed_at FROM ( " + planningHistoryArms + " ) pending", "( " + planningHistoryArms + " ) pending", "", "proposed_at,tier,proposal_id,version NULLS FIRST", []any{"demo"}, []string{"system_design design-history v1", "decision DEC-1 v0"}, func(ctx context.Context, s *Store, page store.PageQuery) ([]string, int, error) {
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

// planningHistoryQuerier answers the planning window reads with no server: the
// count 5 and two rows. failure names the one step that fails: count, page,
// scan of the second row, or iteration.
type planningHistoryQuerier struct {
	corpusWindowQuerier
	failure string
}

func (q *planningHistoryQuerier) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	q.record(ctx, sql, args)
	rows := &corpusWindowRows{rows: [][]any{{5}}}
	if q.failure == "count" {
		rows.badScan = 1
	}
	return rows
}

func (q *planningHistoryQuerier) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	q.record(ctx, sql, args)
	if q.failure == "page" {
		return nil, errCorpusWindow
	}
	at, list := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC), []byte(`[]`)
	row := func(n int) []any {
		id := fmt.Sprintf("row-%d", n)
		switch dbmetrics.ReadLabel(ctx) {
		case "ListPlanningSessionPage":
			return []any{"demo", id, id, "active", "bundle", "", "", "", "", "", "", "", "", "", 0, 0, "", []byte(`{}`), []byte(nil), at, at, nil}
		case "ListPlanningMessagePage":
			return []any{"demo", "session-history-1", n, "user", id, list, at}
		case "ListPlanningBundlePage":
			return []any{id, "session-history-1", id, list, list, "pending", "", "", at, nil, "demo"}
		}
		if n == 1 {
			return []any{id, id, "requirement", 1, "operator", "", "", "", at}
		}
		return []any{id, id, "decision", nil, "operator", "", "", "", at}
	}
	rows := &corpusWindowRows{rows: [][]any{row(1), row(2)}}
	switch q.failure {
	case "scan":
		rows.badScan = 2
	case "iteration":
		rows.failure = errCorpusWindow
	}
	return rows, nil
}

// TestPostgresPlanningHistoryStatements pins the two statements of each paged
// planning read: the count of the whole list, then one bounded select with the
// same filter. Every statement, and each arm of the proposal union, filters on
// the caller's workspace (DEC-197 rule 5; component-persistence).
func TestPostgresPlanningHistoryStatements(t *testing.T) {
	for _, read := range planningHistoryReads {
		t.Run(read.label, func(t *testing.T) {
			querier := &planningHistoryQuerier{}
			keys, total, err := read.read(corpusWindowContext(t), &Store{boundary: boundaryDB{q: querier}}, planningHistoryPage)
			if err != nil || total != 5 || !slices.Equal(keys, planningHistoryFixtureKeys[read.label]) {
				t.Fatalf("rows %v of %d, err %v, want %v of 5", keys, total, err, planningHistoryFixtureKeys[read.label])
			}
			want := []corpusWindowStatement{
				{label: read.label, sql: "SELECT COUNT(*) FROM " + read.source + read.where, args: read.args},
				{label: read.label, sql: fmt.Sprintf("%s%s ORDER BY %s LIMIT $%d OFFSET $%d", strings.Join(strings.Fields(read.selection), " "), read.where, read.order, len(read.args)+1, len(read.args)+2), args: append(slices.Clone(read.args), 2, 1)},
			}
			if !reflect.DeepEqual(querier.statements, want) {
				t.Fatalf("statements\n%+v\nwant\n%+v", querier.statements, want)
			}
		})
	}
}

// TestPostgresPlanningHistoryFailures proves that a failure at any step of a
// paged planning read returns no row and no count.
func TestPostgresPlanningHistoryFailures(t *testing.T) {
	captureDriverLog(t)
	for _, read := range planningHistoryReads {
		for _, failure := range []string{"count", "page", "scan", "iteration"} {
			t.Run(read.label+"/"+failure, func(t *testing.T) {
				// The same read of two good rows is the control.
				if keys, total, err := read.read(corpusWindowContext(t), &Store{boundary: boundaryDB{q: &planningHistoryQuerier{}}}, planningHistoryPage); err != nil || len(keys) != 2 || total != 5 {
					t.Fatalf("control: rows %v of %d, err %v", keys, total, err)
				}
				keys, total, err := read.read(corpusWindowContext(t), &Store{boundary: boundaryDB{q: &planningHistoryQuerier{failure: failure}}}, planningHistoryPage)
				if !errors.Is(err, store.ErrBackendOperation) || keys != nil || total != 0 {
					t.Fatalf("rows %v of %d, err %v, want no row, no count and the backend error", keys, total, err)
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

// TestPostgresPlanningHistoryIntegration records the statements that PostgreSQL
// runs for one read of each planning list. The count is the only statement
// without a bound, and the page statement returns the rows of the page alone.
func TestPostgresPlanningHistoryIntegration(t *testing.T) {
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
	home := "planning-history-" + core.NewTaskID()
	bind := func(workspace, first, rest string) context.Context {
		ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace)
		if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "conveyor", Base: "main"}}}); err != nil {
			t.Fatal(err)
		}
		seedPlanningHistory(t, st, ctx, phase61Task(workspace, "planning-history-"+core.NewTaskID(), core.TaskRunning, ""), first, rest)
		return ctx
	}
	ctx := bind(home, " off page", "")
	bind(home+"-away", " away", " away")
	for _, read := range planningHistoryReads {
		tracer.drain()
		keys, total, err := read.read(ctx, st, planningHistoryPage)
		statements := tracer.drain()
		if err != nil || total != 3 || !slices.Equal(keys, read.window) {
			t.Fatalf("%s: rows %v of %d, err %v, want %v of 3", read.label, keys, total, err, read.window)
		}
		if len(statements) != 2 || !strings.HasPrefix(statements[0].sql, "SELECT COUNT(*) FROM ") || statements[0].rows != 1 ||
			!strings.HasSuffix(statements[1].sql, fmt.Sprintf(" LIMIT $%d OFFSET $%d", len(read.args)+1, len(read.args)+2)) || statements[1].rows != 2 {
			t.Fatalf("%s: statements %+v, want the count and then one page of 2 rows", read.label, statements)
		}
		for _, statement := range statements {
			if statement.label != read.label || !strings.Contains(statement.sql, "workspace_id=$1") {
				t.Fatalf("%s: statement %+v has another label or no workspace filter", read.label, statement)
			}
		}
	}
}
