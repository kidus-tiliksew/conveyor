package singlestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/s2log"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

const (
	batchReadRequirement = "req-batch-read"
	batchReadDesign      = "component-batch-read"
	batchReadMissing     = "batch-read-missing"
)

// batchReadSeed is one workspace where every batch read of this file selects
// at least two real rows from each of its row sets.
type batchReadSeed struct {
	st        *Store
	ctx       context.Context
	workspace string
	// base blocks first and second, the two tasks every task read names.
	base, first, second string
	// orders holds the one work order of first and of second.
	orders map[string]string
	// approved are two tasks at the merge gate, which alone take approvals.
	approved []string
	// origins holds the monitor observation that filed first and second.
	origins map[string]string
}

func newBatchReadSeed(t *testing.T, st *Store) batchReadSeed {
	t.Helper()
	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	s := batchReadSeed{st: st, workspace: "batch-read-" + core.NewTaskID(), orders: map[string]string{}, origins: map[string]string{}}
	s.ctx = store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), s.workspace)
	human := store.WithActor(s.ctx, store.Actor{ID: "operator", Role: core.ActorHuman})
	_, err := st.BootstrapWorkspaceConfig(s.ctx, &config.Config{Workspace: s.workspace, Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}})
	ok(err)
	now := time.Now().UTC().Truncate(time.Second)

	statements := []core.RequirementStatement{{ID: "REQ-1", Statement: "A failed read returns nothing."}}
	_, requirement, err := st.CreateRequirement(human, core.Requirement{ID: batchReadRequirement, Title: "Batch read"}, core.RequirementVersion{Content: "# Batch read", Origin: core.RequirementOriginOperator, Statements: statements})
	ok(err)
	_, _, err = st.ConfirmRequirementVersion(human, batchReadRequirement, requirement.Version)
	ok(err)
	content := func(label string) string {
		return "# Batch read " + label + "\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/store/**\n```"
	}
	_, design, err := st.CreateSystemDesign(human, core.SystemDesign{ID: batchReadDesign, Title: "Batch read", Category: "Component design"}, core.SystemDesignVersion{Content: content("first"), Origin: core.SystemDesignOriginOperator})
	ok(err)
	_, _, err = st.ConfirmSystemDesignVersion(human, batchReadDesign, design.Version)
	ok(err)

	task := func(name, source string, change func(*core.Task), dependencies ...string) string {
		t.Helper()
		id := core.NewTaskID()
		row := core.Task{ID: id, Workspace: s.workspace, Source: source, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-" + id, Title: "Batch " + name, State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: now}
		if change != nil {
			change(&row)
		}
		ok(st.CreateTaskWithDependencies(s.ctx, row, dependencies))
		return id
	}
	s.base = task("base", "test", nil)
	source := "monitor:" + string(monitor.PostMergeFailure)
	s.first, s.second = task("first", source, nil, s.base), task("second", source, nil, s.base)
	for i, id := range []string{s.first, s.second} {
		order := id + "-implement-1"
		s.orders[id] = order
		at := now.Add(time.Duration(i) * time.Minute)
		ok(st.CreateJob(s.ctx, core.Job{ID: order, TaskID: id, Stage: core.StageImplement, State: core.JobPending}))
		ok(storetest.For(st).CreateWorkOrder(s.ctx, core.WorkOrder{ID: order, TaskID: id, JobID: order, Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: at, QueueDeadline: at.Add(time.Hour), CreatedAt: at}))
		_, err = st.RecordWorkOrderClaimFailure(s.ctx, order, core.WorkOrderClaimFailureClassBackendOperation, at)
		ok(err)
		_, err = st.CreateSpecVersion(s.ctx, core.SpecVersion{TaskID: id, Content: "# Plan", Acceptance: core.JSONPayload([]any{}), Decomposition: core.JSONPayload([]any{}), CreatedAt: at})
		ok(err)
		_, err = st.UpdateTaskContext(human, id, store.TaskContextChange{Add: store.TaskContextInput{RequirementIDs: []string{batchReadRequirement}, DesignIDs: []string{batchReadDesign}}})
		ok(err)
		ok(st.AppendEvent(s.ctx, core.Event{TaskID: id, Kind: "review.round_completed", ActorRole: core.ActorSystem, Payload: core.JSONPayload(map[string]any{"verdict": "changes_requested", "reviewed_commit_sha": "sha"})}))
		// Two openings each, so the newest one differs from the list.
		for number := 1; number <= 2; number++ {
			ok(st.AppendEvent(s.ctx, core.Event{TaskID: id, Kind: "pull_request.opened", ActorRole: core.ActorSystem, Payload: core.JSONPayload(map[string]any{"number": number})}))
		}
		observation := monitor.Observation{WorkspaceID: s.workspace, Repository: "conveyor", Kind: monitor.PostMergeFailure, OccurrenceID: id, SourceURL: "https://example.test/runs/" + id, CommitSHA: "sha", ObservedAt: at}
		_, _, err = st.Observe(s.ctx, observation)
		ok(err)
		_, err = st.LinkTask(s.ctx, observation.Identity(), id, "created")
		ok(err)
		s.origins[id] = observation.Identity()
		// Only the row counts matter to a batch read, so each snapshot table
		// takes one plain row per task. The context row comes first, because
		// the other tables refer to it.
		for _, table := range store.VerificationSnapshotTables {
			s.verificationRow(t, table, id)
		}
	}
	statements = append(statements, core.RequirementStatement{ID: "REQ-2", Statement: "A good read returns every row."})
	_, err = st.ProposeRequirementVersion(human, core.RequirementVersion{RequirementID: batchReadRequirement, Content: "# Batch read again", Origin: core.RequirementOriginOperator, Statements: statements})
	ok(err)
	_, err = st.ProposeSystemDesignVersion(human, core.SystemDesignVersion{DocumentID: batchReadDesign, Content: content("second"), Origin: core.SystemDesignOriginOperator})
	ok(err)

	for i := range 2 {
		id := task(fmt.Sprintf("approved %d", i), "test", func(row *core.Task) {
			row.NextStage, row.ReviewedHeadSHA, row.PolicyVersion, row.MergeApproval = core.StageReview, "batch-head", 1, true
			row.SetupContract = config.PolicyContract{MaxBounces: 3, Risk: &riskpolicy.Policy{Mode: riskpolicy.ModeEnforce, Tiers: riskpolicy.DefaultTable()}, Review: config.ReviewPanel{Seats: []config.ReviewSeat{{}}}}
		})
		_, err = taskops.New(st).Perform(s.ctx, id, taskops.Command{Kind: core.TaskGateMerge, RecoveryStage: core.StageImplement, ProjectStages: true})
		ok(err)
		for _, user := range []string{"usr-a", "usr-b"} {
			_, _, err = st.RecordTaskApproval(s.ctx, core.TaskApproval{TaskID: id, Kind: core.TaskApprovalPerson, HeadSHA: "batch-head", ReviewRound: 1, UserID: user, Source: "approval"})
			ok(err)
		}
		s.approved = append(s.approved, id)
	}
	return s
}

func (s batchReadSeed) verificationRow(t *testing.T, table, taskID string) {
	t.Helper()
	id, contextID := table+"-"+taskID, "verification_contexts-"+taskID
	if _, err := s.st.db.ExecContext(s.ctx, `INSERT INTO `+table+`(workspace_id,id,task_id,context_id,logical_key,key_hash,state,body) VALUES (?,?,?,?,?,MD5(?),?,?)`,
		s.workspace, id, taskID, contextID, id, id, "open", fmt.Sprintf(`{"SubjectKey":%q}`, taskID)); err != nil {
		t.Fatalf("seed %s: %v", table, err)
	}
}

// reviewRefs names the orders of first and second under their own tasks.
func (s batchReadSeed) reviewRefs() []store.VerificationReviewRef {
	return []store.VerificationReviewRef{{TaskID: s.first, OrderID: s.orders[s.first]}, {TaskID: s.second, OrderID: s.orders[s.second]}}
}

// batchRead is one read under test: the row sets it passes through the
// wrapper, the call over rows that exist, and the exact answer.
type batchRead struct {
	name string
	// wrapped is the read name the row sets carry when the call reaches them
	// through a helper of another name.
	wrapped string
	sets    []string
	call    func(ctx context.Context, st *Store) (any, error)
	check   func(t *testing.T, got any)
	// empty holds the selections that must answer without a query, and zero is
	// the answer to each.
	empty []func(ctx context.Context, st *Store) (any, error)
	zero  any
	// failed is what a failed read returns; nil means a nil map or slice of
	// the read's own type.
	failed any
}

// batchResult drops the static type of a read's answer and keeps its typed nil.
func batchResult[T any](value T, err error) (any, error) { return value, err }

func batchEqual(want any) func(*testing.T, any) {
	return func(t *testing.T, got any) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("answer = %#v\nwant %#v", got, want)
		}
	}
}

// byTaskIDs is a read that takes task IDs alone.
func byTaskIDs[T any](ids []string, read func(*Store, context.Context, []string) (T, error)) (func(context.Context, *Store) (any, error), []func(context.Context, *Store) (any, error)) {
	with := func(ids []string) func(context.Context, *Store) (any, error) {
		return func(ctx context.Context, st *Store) (any, error) { return batchResult(read(st, ctx, ids)) }
	}
	return with(ids), []func(context.Context, *Store) (any, error){with(nil), with([]string{})}
}

func batchEventIDs(events map[string][]core.Event) map[string][]int64 {
	out := map[string][]int64{}
	for id, list := range events {
		for _, event := range list {
			out[id] = append(out[id], event.ID)
		}
	}
	return out
}

// reads lists every batch read, with the answers taken from the seed or from
// the single-task reads.
func (s batchReadSeed) reads(t *testing.T) []batchRead {
	t.Helper()
	tasks := []string{s.first, s.second, batchReadMissing}
	// kinds is each task's own event list, cut to the named kinds.
	kinds := func(names ...string) map[string][]int64 {
		t.Helper()
		out := map[string][]int64{}
		for _, id := range []string{s.first, s.second} {
			events, err := s.st.ListEvents(s.ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			for _, event := range events {
				if slices.Contains(names, event.Kind) {
					out[id] = append(out[id], event.ID)
				}
			}
			if len(out[id]) == 0 {
				t.Fatalf("task %s has no event of %v", id, names)
			}
		}
		return out
	}
	head := func(id, name string) store.TaskHead {
		return store.TaskHead{ID: id, Title: "Batch " + name, State: core.TaskRunning}
	}
	heads := []store.TaskHead{head(s.first, "first"), head(s.second, "second")}
	dependents := slices.Clone(heads)
	slices.SortFunc(dependents, func(a, b store.TaskHead) int {
		if a.ID < b.ID {
			return -1
		}
		return 1
	})
	reference := []store.TaskMapRequirementRef{{ID: batchReadRequirement, Title: "Batch read"}}
	rounds := kinds("review.round_completed")
	opened, delivered := kinds("pull_request.opened"), kinds("task.context_requirement_added")
	proposals := func(t *testing.T, got any) {
		t.Helper()
		var names []string
		for _, item := range got.([]core.PendingProposal) {
			names = append(names, fmt.Sprintf("%s %s v%d", item.Tier, item.ID, item.Version))
		}
		batchEqual([]string{"requirement " + batchReadRequirement + " v2", "system_design " + batchReadDesign + " v2"})(t, names)
	}

	var out []batchRead
	add := func(name, set string, call func(context.Context, *Store) (any, error), empty []func(context.Context, *Store) (any, error), zero any, check func(*testing.T, any)) *batchRead {
		out = append(out, batchRead{name: name, wrapped: name, sets: []string{set}, call: call, empty: empty, zero: zero, check: check})
		return &out[len(out)-1]
	}

	call, empty := byTaskIDs(tasks, (*Store).ListLatestSpecVersionNumbers)
	add("ListLatestSpecVersionNumbers", "specs", call, empty, map[string]int{}, batchEqual(map[string]int{s.first: 1, s.second: 1}))
	call, empty = byTaskIDs(tasks, (*Store).ListAgentReviewEvidence)
	add("ListAgentReviewEvidence", "events", call, empty, map[string][]core.Event{}, func(t *testing.T, got any) {
		t.Helper()
		batchEqual(rounds)(t, batchEventIDs(got.(map[string][]core.Event)))
	})
	call, empty = byTaskIDs(tasks, (*Store).ListTaskHeads)
	add("ListTaskHeads", "tasks", call, empty, map[string]store.TaskHead{}, batchEqual(map[string]store.TaskHead{s.first: heads[0], s.second: heads[1]}))
	call, empty = byTaskIDs([]string{s.base, batchReadMissing}, (*Store).ListOpenDependents)
	add("ListOpenDependents", "dependents", call, empty, []store.TaskHead{}, batchEqual(dependents))
	pins := func(tasks, documents []string) func(context.Context, *Store) (any, error) {
		return func(ctx context.Context, st *Store) (any, error) {
			return batchResult(st.ListTaskContextDesignPins(ctx, tasks, documents))
		}
	}
	documents := []string{batchReadRequirement, batchReadDesign, batchReadMissing}
	add("ListTaskContextDesignPins", "pins", pins(tasks, documents), []func(context.Context, *Store) (any, error){pins(nil, documents), pins([]string{}, documents), pins(tasks, nil), pins(tasks, []string{})},
		map[string]map[string]int{}, batchEqual(map[string]map[string]int{s.first: {batchReadDesign: 1}, s.second: {batchReadDesign: 1}}))
	call, empty = byTaskIDs(documents, (*Store).ListDocumentHeads)
	add("ListDocumentHeads", "documents", call, empty, map[string]store.DocumentHead{}, batchEqual(map[string]store.DocumentHead{
		batchReadRequirement: {ID: batchReadRequirement, Tier: store.DocumentHeadRequirement, CurrentVersion: 1},
		batchReadDesign:      {ID: batchReadDesign, Tier: store.DocumentHeadSystemDesign, CurrentVersion: 1},
	}))

	reviews := func(refs []store.VerificationReviewRef) func(context.Context, *Store) (any, error) {
		return func(ctx context.Context, st *Store) (any, error) {
			return batchResult(st.ReadVerificationReviews(ctx, refs))
		}
	}
	add("ReadVerificationReviews", "work_orders", reviews(s.reviewRefs()), []func(context.Context, *Store) (any, error){reviews(nil), reviews([]store.VerificationReviewRef{})}, map[string]store.VerificationReviewState{}, func(t *testing.T, got any) {
		t.Helper()
		answer := got.(map[string]store.VerificationReviewState)
		if len(answer) != 2 {
			t.Fatalf("orders = %v, want two", slices.Collect(maps.Keys(answer)))
		}
		for _, ref := range s.reviewRefs() {
			state := answer[ref.OrderID]
			var tables []string
			for _, row := range state.Rows {
				if row.TaskID != ref.TaskID {
					t.Fatalf("order %s carries a row of task %s", ref.OrderID, row.TaskID)
				}
				tables = append(tables, row.Table)
			}
			if state.Order.ID != ref.OrderID || state.Order.TaskID != ref.TaskID || !slices.Equal(tables, []string(store.VerificationSnapshotTables)) {
				t.Fatalf("order %s = %s of task %s with rows of %v", ref.OrderID, state.Order.ID, state.Order.TaskID, tables)
			}
		}
	}).sets = append(slices.Clone([]string(store.VerificationSnapshotTables)), "work_orders")

	references := func(ids []string) func(context.Context, *Store) (any, error) {
		return func(ctx context.Context, st *Store) (any, error) {
			return batchResult(st.listTaskMapReferences(ctx, s.workspace, ids))
		}
	}
	add("listTaskMapReferences", "references", references(tasks), []func(context.Context, *Store) (any, error){references(nil), references([]string{})},
		map[string][]store.TaskMapRequirementRef(nil), batchEqual(map[string][]store.TaskMapRequirementRef{s.first: reference, s.second: reference}))
	mapRead := add("ListTaskMap", "references", func(ctx context.Context, st *Store) (any, error) {
		return batchResult(st.ListTaskMap(ctx, store.TaskMapQuery{}))
	}, nil, nil, func(t *testing.T, got any) {
		t.Helper()
		served := map[string][]store.TaskMapRequirementRef{}
		for _, node := range got.(store.TaskMap).Tasks {
			if len(node.Requirements) > 0 {
				served[node.Task.ID] = node.Requirements
			}
		}
		batchEqual(map[string][]store.TaskMapRequirementRef{s.first: reference, s.second: reference})(t, served)
	})
	mapRead.wrapped, mapRead.failed = "listTaskMapReferences", store.TaskMap{}

	call, empty = byTaskIDs(tasks, (*Store).ListWorkOrdersForTasks)
	add("ListWorkOrdersForTasks", "orders", call, empty, []core.WorkOrder{}, func(t *testing.T, got any) {
		t.Helper()
		var ids []string
		for _, order := range got.([]core.WorkOrder) {
			ids = append(ids, order.ID)
		}
		batchEqual([]string{s.orders[s.first], s.orders[s.second]})(t, ids)
	})
	call, empty = byTaskIDs([]string{s.orders[s.first], s.orders[s.second], batchReadMissing}, (*Store).ListWorkOrderClaimFailures)
	add("ListWorkOrderClaimFailures", "failures", call, empty, []core.WorkOrderClaimFailure{}, func(t *testing.T, got any) {
		t.Helper()
		var ids []string
		for _, record := range got.([]core.WorkOrderClaimFailure) {
			if record.ConsecutiveFailures != 1 || record.ErrorClass != core.WorkOrderClaimFailureClassBackendOperation {
				t.Fatalf("record = %+v", record)
			}
			ids = append(ids, record.WorkOrderID)
		}
		want := []string{s.orders[s.first], s.orders[s.second]}
		slices.Sort(want)
		batchEqual(want)(t, ids)
	})
	call, empty = byTaskIDs(tasks, (*Store).ListDependencyBlockers)
	add("ListDependencyBlockers", "blockers", call, empty, map[string]store.DependencyBlockers{}, batchEqual(map[string]store.DependencyBlockers{s.first: {BlockingTaskIDs: []string{s.base}}, s.second: {BlockingTaskIDs: []string{s.base}}}))
	call, empty = byTaskIDs(documents, (*Store).ListPendingProposalsForDocuments)
	add("ListPendingProposalsForDocuments", "proposals", call, empty, []core.PendingProposal{}, proposals)
	add("ListPendingProposals", "proposals", func(ctx context.Context, st *Store) (any, error) { return batchResult(st.ListPendingProposals(ctx)) }, nil, nil, proposals)
	call, empty = byTaskIDs(append(slices.Clone(s.approved), batchReadMissing), (*Store).ListTaskApprovalsForTasks)
	add("ListTaskApprovalsForTasks", "approvals", call, empty, map[string][]core.TaskApproval{}, func(t *testing.T, got any) {
		t.Helper()
		users := map[string][]string{}
		for id, approvals := range got.(map[string][]core.TaskApproval) {
			for _, approval := range approvals {
				users[id] = append(users[id], approval.UserID)
			}
		}
		batchEqual(map[string][]string{s.approved[0]: {"usr-a", "usr-b"}, s.approved[1]: {"usr-a", "usr-b"}})(t, users)
	})

	eventsAre := func(want map[string][]int64) func(*testing.T, any) {
		return func(t *testing.T, got any) {
			t.Helper()
			batchEqual(want)(t, batchEventIDs(got.(map[string][]core.Event)))
		}
	}
	call, empty = byTaskIDs(tasks, (*Store).ListRequirementDeliveryEventsForTasks)
	add("ListRequirementDeliveryEventsForTasks", "events", call, empty, map[string][]core.Event{}, eventsAre(delivered))
	call, empty = byTaskIDs(tasks, (*Store).ListMonitorPullRequestEventsForTasks)
	add("ListMonitorPullRequestEventsForTasks", "events", call, empty, map[string][]core.Event{}, eventsAre(opened))
	call, empty = byTaskIDs(tasks, (*Store).ListLatestPullRequestEventsForTasks)
	add("ListLatestPullRequestEventsForTasks", "events", call, empty, map[string]core.Event{}, func(t *testing.T, got any) {
		t.Helper()
		latest, want := map[string]int64{}, map[string]int64{}
		for id, event := range got.(map[string]core.Event) {
			latest[id] = event.ID
		}
		for id, events := range opened {
			want[id] = events[len(events)-1]
		}
		batchEqual(want)(t, latest)
	})
	call, empty = byTaskIDs(tasks, (*Store).MonitorOriginsForTasks)
	add("MonitorOriginsForTasks", "observations", call, empty, map[string]monitor.ObservationRecord{}, func(t *testing.T, got any) {
		t.Helper()
		identities := map[string]string{}
		for id, record := range got.(map[string]monitor.ObservationRecord) {
			identities[id] = record.Identity()
		}
		batchEqual(s.origins)(t, identities)
	}).sets = []string{"sources", "observations"}
	// scanNextActionRows has no caller, so its five columns come from a query
	// of this test alone.
	add("scanNextActionRows", "events", func(ctx context.Context, st *Store) (any, error) {
		raw, err := documentRows(ctx, st.db, `SELECT id,task_id,kind,payload_json,at FROM events_columnstore WHERE workspace_id=? AND task_id IN (?,?) AND kind='pull_request.opened' ORDER BY task_id,at,id`, s.workspace, s.first, s.second)
		if err != nil {
			return nil, err
		}
		return batchResult(scanNextActionRows(ssBatchFailureRows(ctx, "scanNextActionRows", "events", raw)))
	}, nil, nil, func(t *testing.T, got any) {
		t.Helper()
		byTask := map[string][]core.Event{}
		for _, event := range got.([]core.Event) {
			byTask[event.TaskID] = append(byTask[event.TaskID], event)
		}
		batchEqual(opened)(t, batchEventIDs(byTask))
	})
	return out
}

type batchRowsMode string

const (
	batchRowsLate batchRowsMode = "late"
	batchRowsScan batchRowsMode = "scan"
)

// batchFaultRows passes one real row through and then fails: late stops the
// iteration and reports err from Err, and scan refuses the second row's Scan.
type batchFaultRows struct {
	ssBatchRows
	mode batchRowsMode
	err  error
	// scanned counts good rows, second notes that a second real row followed,
	// and injected and closed note the fault and the read's own Close.
	scanned                  int
	second, injected, closed bool
}

func (r *batchFaultRows) Next() bool {
	more := r.ssBatchRows.Next()
	if r.scanned == 0 {
		return more
	}
	r.second = more
	if r.mode == batchRowsLate {
		r.injected = true
		return false
	}
	return more
}

func (r *batchFaultRows) Scan(dest ...any) error {
	if r.mode == batchRowsScan && r.scanned == 1 {
		r.injected = true
		return r.err
	}
	err := r.ssBatchRows.Scan(dest...)
	if err == nil {
		r.scanned++
	}
	return err
}

func (r *batchFaultRows) Err() error {
	if r.mode == batchRowsLate && r.injected {
		return r.err
	}
	return r.ssBatchRows.Err()
}

func (r *batchFaultRows) Close() error {
	r.closed = true
	return r.ssBatchRows.Close()
}

// A batch read that fails returns no row it already read, whether the
// iteration breaks after a good row or the second row does not scan. Each
// read runs against real rows; a hook in the call's context fails one of its
// row sets. The same cases hold the answers of good and empty reads.
func TestSingleStoreBatchReadFailuresIntegration(t *testing.T) {
	seed := newBatchReadSeed(t, integrationStore(t))
	recorder := &selectedBytesRecorder{}
	connector, err := mysql.NewConnector(sharedDatabase.cfg)
	if err != nil {
		t.Fatal(err)
	}
	database := sql.OpenDB(recordingConnector{Connector: connector, recorder: recorder})
	t.Cleanup(func() { _ = database.Close() })
	st := &Store{db: database, log: s2log.New(database)}
	observe := func(t *testing.T, read func() error) int {
		t.Helper()
		recorder.start()
		err := read()
		queries, _ := recorder.stop()
		if err != nil {
			t.Fatal(err)
		}
		return len(queries)
	}
	for _, read := range seed.reads(t) {
		t.Run(read.name, func(t *testing.T) {
			t.Run("success", func(t *testing.T) {
				var got any
				statements := observe(t, func() (err error) {
					got, err = read.call(seed.ctx, st)
					return err
				})
				read.check(t, got)
				if statements == 0 {
					t.Fatal("the recorder saw no statement of a read with rows")
				}
			})
			if len(read.empty) > 0 {
				t.Run("empty", func(t *testing.T) {
					// The recorder sees this read's statement, so the zero
					// below is the read's own and not a blind recorder's.
					if statements := observe(t, func() error { _, err := read.call(seed.ctx, st); return err }); statements == 0 {
						t.Fatal("the recorder saw no statement of a read with rows")
					}
					for i, empty := range read.empty {
						var got any
						statements := observe(t, func() (err error) {
							got, err = empty(seed.ctx, st)
							return err
						})
						if statements != 0 || !reflect.DeepEqual(got, read.zero) {
							t.Errorf("empty selection %d sent %d statements and returned %#v, want none and %#v", i, statements, got, read.zero)
						}
					}
				})
			}
			for _, set := range read.sets {
				for _, mode := range []batchRowsMode{batchRowsLate, batchRowsScan} {
					t.Run(set+"/"+string(mode), func(t *testing.T) {
						injected := fmt.Errorf("injected %s fault", mode)
						var fault *batchFaultRows
						hits := 0
						hook := ssBatchRowsHook(func(name, part string, rows ssBatchRows) ssBatchRows {
							if name != read.wrapped || part != set {
								return rows
							}
							hits++
							fault = &batchFaultRows{ssBatchRows: rows, mode: mode, err: injected}
							return fault
						})
						got, err := read.call(context.WithValue(seed.ctx, ssBatchRowsHookKey{}, hook), st)
						if hits != 1 {
							t.Fatalf("the read passed row set %s through the wrapper %d times, want once", set, hits)
						}
						if fault.scanned != 1 || !fault.second || !fault.injected || !fault.closed {
							t.Fatalf("good rows scanned=%d second row=%t fault injected=%t closed=%t, want one good row, then the fault, then a closed set", fault.scanned, fault.second, fault.injected, fault.closed)
						}
						if !errors.Is(err, injected) {
							t.Fatalf("error = %v, want %v", err, injected)
						}
						if read.failed != nil {
							if !reflect.DeepEqual(got, read.failed) {
								t.Fatalf("the failed read returned %#v with error %v, want its zero value", got, err)
							}
							return
						}
						if value := reflect.ValueOf(got); !value.IsNil() {
							t.Fatalf("the failed read returned a non-nil %T of %d entries with error %v, want nil", got, value.Len(), err)
						}
					})
				}
			}
		})
	}

	// Without a hook, as in production, the wrapper hands back its argument.
	t.Run("without a hook", func(t *testing.T) {
		rows := &batchFaultRows{}
		if got := ssBatchFailureRows(seed.ctx, "read", "set", rows); got != ssBatchRows(rows) {
			t.Fatalf("wrapper returned %T %p, want its argument %p", got, got, rows)
		}
	})
}
