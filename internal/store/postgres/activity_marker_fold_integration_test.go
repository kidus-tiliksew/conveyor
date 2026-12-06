package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// markerFoldSeed writes marker fold fixtures through the store's own
// methods, each event at an explicit instant.
type markerFoldSeed struct {
	t   *testing.T
	st  *Store
	ctx context.Context
	ws  string
	at  time.Time
	now time.Time
}

func newMarkerFoldSeed(t *testing.T) *markerFoldSeed {
	t.Helper()
	st := conformanceStore(t)
	ws := "marker-fold-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), ws)
	if _, err := st.BootstrapWorkspaceConfig(ctx, isolationConfig(ws)); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	return &markerFoldSeed{t: t, st: st, ctx: ctx, ws: ws, at: now.Add(-time.Hour), now: now}
}

// next returns the next instant, one second after the previous one and
// before now.
func (s *markerFoldSeed) next() time.Time {
	s.at = s.at.Add(time.Second)
	return s.at
}

// lease is an RFC 3339 lease offset from now.
func (s *markerFoldSeed) lease(offset time.Duration) string {
	return s.now.Add(offset).Format(time.RFC3339Nano)
}

func (s *markerFoldSeed) task(name string) string {
	s.t.Helper()
	id := core.NewTaskID()
	task := core.Task{ID: id, Workspace: s.ws, Source: "test", Title: name, Level: core.L2, Repo: "repo", BaseBranch: "main", Branch: "conveyor/task-" + id,
		State: core.TaskRunning, NextStage: core.StageReview, CreatedAt: s.at}
	if err := s.st.CreateTask(s.ctx, task); err != nil {
		s.t.Fatal(err)
	}
	return id
}

func (s *markerFoldSeed) job(taskID, name string, stage core.Stage) string {
	s.t.Helper()
	id := taskID + "-" + name
	if err := s.st.CreateJob(s.ctx, core.Job{ID: id, TaskID: taskID, Stage: stage, State: core.JobPending, StartedAt: s.at}); err != nil {
		s.t.Fatal(err)
	}
	return id
}

// order creates a queued work order on its own job and moves it to state
// with command when command is not empty.
func (s *markerFoldSeed) order(taskID, name string, stage core.Stage, command core.WorkOrderCommand, state core.WorkOrderState) (string, string) {
	s.t.Helper()
	job := s.job(taskID, name, stage)
	order := core.WorkOrder{ID: job, TaskID: taskID, JobID: job, Stage: stage, State: core.WorkOrderQueued, QueueEnteredAt: s.at, QueueDeadline: s.now.Add(24 * time.Hour), CreatedAt: s.at}
	if err := storetest.CreateWorkOrder(s.ctx, s.st, order); err != nil {
		s.t.Fatal(err)
	}
	if command != "" {
		stored, err := s.st.GetWorkOrder(s.ctx, order.ID)
		if err != nil {
			s.t.Fatal(err)
		}
		stored.State = state
		if err = storetest.UpdateWorkOrder(s.ctx, s.st, stored, command); err != nil {
			s.t.Fatal(err)
		}
	}
	return order.ID, job
}

func (s *markerFoldSeed) eventAt(taskID, jobID, kind, payload string, at time.Time) {
	s.t.Helper()
	if err := s.st.AppendEvent(s.ctx, core.Event{TaskID: taskID, JobID: jobID, Kind: kind, ActorRole: core.ActorSystem, At: at, Payload: json.RawMessage(payload)}); err != nil {
		s.t.Fatalf("append %s %s: %v", kind, payload, err)
	}
}

func (s *markerFoldSeed) event(taskID, jobID, kind, payload string) {
	s.t.Helper()
	s.eventAt(taskID, jobID, kind, payload, s.next())
}

// markerJSON compares two values by their JSON encoding.
func markerJSON(t *testing.T, label string, got, want any) {
	t.Helper()
	g, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	w, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if string(g) != string(w) {
		t.Fatalf("%s\n got: %s\nwant: %s", label, g, w)
	}
}

func markerUTCDiagnostics(in []store.ReviewVerdictDiagnostic) []store.ReviewVerdictDiagnostic {
	out := make([]store.ReviewVerdictDiagnostic, len(in))
	for i, d := range in {
		d.ClaimedAt, d.LeaseExpiresAt = d.ClaimedAt.UTC(), d.LeaseExpiresAt.UTC()
		out[i] = d
	}
	return out
}

// markerLedgerReference folds one task's markers from every event it
// stored, with the orders the bounded read folded, as the in-memory
// reference backend does (component-web-task-surfaces invariant 19).
func markerLedgerReference(t *testing.T, s *markerFoldSeed, taskID string, orders []core.WorkOrder) (store.ActivityMarker, []core.Event) {
	t.Helper()
	events, err := s.st.ListEvents(s.ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	task, err := s.st.GetTask(s.ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	var mine []core.WorkOrder
	for _, order := range orders {
		if order.TaskID == taskID {
			mine = append(mine, order)
		}
	}
	return store.ActivityMarker{
		TaskID:                    taskID,
		ForgeFailure:              store.LatestForgeFailure(events),
		ReviewDiagnostics:         store.ReviewVerdictDiagnostics(mine, events, s.now),
		ReviewRecovery:            store.ReviewRecoveryNeeded(mine, events),
		InterruptedReviewRecovery: store.InterruptedReviewRecoveryNeeded(task, store.CurrentReviewOrders(mine, events), events),
		Stalled:                   store.StalledTask(mine),
		UserChangesRequested:      store.UserRequestChangesPending(events),
	}, events
}

func compareMarkerWithLedger(t *testing.T, label string, got, want store.ActivityMarker) {
	t.Helper()
	label += " " + got.TaskID
	if got.TaskID != want.TaskID {
		t.Fatalf("%s task = %s, want %s", label, got.TaskID, want.TaskID)
	}
	markerJSON(t, label+" forge failure", got.ForgeFailure, want.ForgeFailure)
	markerJSON(t, label+" review diagnostics", markerUTCDiagnostics(got.ReviewDiagnostics), markerUTCDiagnostics(want.ReviewDiagnostics))
	markerJSON(t, label+" review recovery", got.ReviewRecovery, want.ReviewRecovery)
	markerJSON(t, label+" interrupted review recovery", got.InterruptedReviewRecovery, want.InterruptedReviewRecovery)
	markerJSON(t, label+" stalled", got.Stalled, want.Stalled)
	if got.UserChangesRequested != want.UserChangesRequested {
		t.Fatalf("%s user changes requested = %t, want %t", label, got.UserChangesRequested, want.UserChangesRequested)
	}
}

// markerFoldInputOf builds the fold input listActivityMarkers builds from
// one order selection.
func markerFoldInputOf(ws string, page []string, orders []core.WorkOrder, now time.Time) store.MarkerFoldInput {
	in := store.MarkerFoldInput{Workspace: ws, Page: page, Now: now}
	review, live := map[string]bool{}, map[string]bool{}
	for _, order := range orders {
		if order.Stage != core.StageReview {
			continue
		}
		if !review[order.TaskID] {
			review[order.TaskID] = true
			in.ReviewTasks = append(in.ReviewTasks, order.TaskID)
		}
		if order.State == core.WorkOrderClaimed || order.State == core.WorkOrderQueued {
			in.OpenReviewOrders = append(in.OpenReviewOrders, store.MarkerReviewOrder{TaskID: order.TaskID, ID: order.ID, JobID: order.JobID})
			if !live[order.TaskID] {
				live[order.TaskID] = true
				in.LiveReviewTasks = append(in.LiveReviewTasks, order.TaskID)
			}
		}
	}
	return in
}

// TestMarkerFoldRowsFullLedgerParityIntegration proves the narrowed
// PostgreSQL marker passes fold to the same markers and the same review
// lease horizon as folds over every stored event, at the same clock and
// with the same orders (component-web-task-surfaces v75 invariant 19). The
// page covers every forge page kind, every review-round kind, releases,
// completed and accepted reviews, setup changes, bounces, updates, claims,
// and renewals: no open review order, a claim or renewal on a wrong or
// missing job, an inactive review job, malformed and case-variant JSON, the
// latest renewal and the earliest future lease, a merge failure with
// submissions before and after it, and user change requests with earlier,
// equal-time, and later claims. One task forces the claim read-back with an
// invalid newest review claim above a valid older claim.
func TestMarkerFoldRowsFullLedgerParityIntegration(t *testing.T) {
	s := newMarkerFoldSeed(t)
	request := `{"source":"` + store.UserRequestChangesSource + `"}`
	implementClaim := func(id string, lease time.Duration) string {
		return fmt.Sprintf(`{"id":%q,"stage":"implement","lease_expires_at":%q}`, id, s.lease(lease))
	}
	reviewClaim := func(id string, lease time.Duration) string {
		return fmt.Sprintf(`{"id":%q,"stage":"review","lease_expires_at":%q}`, id, s.lease(lease))
	}
	renewal := func(lease time.Duration) string {
		return fmt.Sprintf(`{"attempt_id":"attempt","lease_expires_at":%q}`, s.lease(lease))
	}
	submission := func(id, head string) string {
		return fmt.Sprintf(`{"id":%q,"stage":"implement","state":"submitted","head_sha":%q}`, id, head)
	}

	// A review task whose review orders are all closed: the review kinds
	// still reach the review folds, and its claims and renewals reach none.
	closed := s.task("closed review")
	closedOrder, closedJob := s.order(closed, "review-1-seat-1", core.StageReview, core.WorkOrderCmdCancel, core.WorkOrderCancelled)
	s.event(closed, closedJob, "work_order.claimed", reviewClaim(closedOrder, time.Minute))
	s.event(closed, closedJob, "work_order.lease_renewed", renewal(time.Minute))
	s.event(closed, closedJob, "work_order.released", fmt.Sprintf(`{"id":%q}`, closedOrder))
	s.event(closed, "", "review.completed", fmt.Sprintf(`{"review_work_order_id":%q,"review_round":1}`, closedOrder))
	s.event(closed, "", "review.accepted", fmt.Sprintf(`{"id":%q}`, closedOrder))
	s.event(closed, "", "task.setup.changed", fmt.Sprintf(`{"review_work_order_id":%q,"review_transition":"retired"}`, closedOrder))
	s.event(closed, "", "review.round_completed", `{"review_round":1}`)
	s.event(closed, "", "review.round_retried", `{"automatic":true,"prior_round":1,"new_round":2,"review_round":2}`)
	s.event(closed, "", "review.round_recovered", `{"automatic":false,"review_round":2}`)
	for i, kind := range store.MarkerForgePageKinds() {
		s.event(closed, "", kind, fmt.Sprintf(`{"review_work_order_id":%q,"forge_error_category":"forge","error":"failure %d","automatic":%t,"head_sha":"head-%d"}`, closedOrder, i, i%2 == 0, i))
	}
	s.event(closed, "", "pipeline.bounced", `{"source":"review"}`)

	// A task with an open review order, with claims and renewals on the
	// open job, on an inactive review job, on its implement job, and on no
	// job, and review kinds that match by job and by payload.
	open := s.task("open review")
	staleOrder, staleJob := s.order(open, "review-1-seat-1", core.StageReview, core.WorkOrderCmdTimeout, core.WorkOrderTimedOut)
	openOrder, openJob := s.order(open, "review-2-seat-1", core.StageReview, "", core.WorkOrderQueued)
	openImplement := s.job(open, "implement-1", core.StageImplement)
	s.event(open, staleJob, "work_order.claimed", reviewClaim(staleOrder, time.Second))
	s.event(open, staleJob, "work_order.lease_renewed", renewal(2*time.Second))
	s.event(open, staleJob, "review.completed", fmt.Sprintf(`{"id":%q,"review_round":1}`, staleOrder))
	s.event(open, openImplement, "work_order.claimed", implementClaim(openImplement, 3*time.Second))
	s.event(open, openImplement, "work_order.lease_renewed", renewal(4*time.Second))
	s.event(open, "", "work_order.claimed", reviewClaim(openOrder, 5*time.Second))
	s.event(open, "", "work_order.lease_renewed", renewal(6*time.Second))
	s.event(open, openJob, "work_order.claimed", reviewClaim(openOrder, -time.Hour))
	s.event(open, openJob, "work_order.claimed", reviewClaim(openOrder, 3*time.Hour))
	s.event(open, "", "pipeline.bounced", request)
	s.event(open, openJob, "work_order.claimed", reviewClaim(openOrder, 2*time.Hour))
	s.event(open, openJob, "work_order.lease_renewed", renewal(90*time.Minute))
	s.event(open, openJob, "work_order.lease_renewed", renewal(50*time.Minute))
	s.event(open, openJob, "work_order.lease_renewed", fmt.Sprintf(`{"Lease_Expires_At":%q}`, s.lease(40*time.Minute)))
	s.event(open, openJob, "work_order.lease_renewed", fmt.Sprintf(`{"attempt_id":"attempt","lease_expires_at":%q,"extra":1}`, s.lease(45*time.Minute)))
	s.event(open, openJob, "work_order.lease_renewed", `{"lease_expires_at":"not a time"}`)
	s.event(open, openJob, "work_order.lease_renewed", `[1]`)
	s.event(open, openJob, "work_order.lease_renewed", renewal(-time.Minute))
	s.event(open, "", "review.accepted", fmt.Sprintf(`{"review_work_order_id":%q}`, staleOrder))
	s.event(open, "", "task.setup.changed", fmt.Sprintf(`{"id":%q,"review_transition":"carried"}`, openOrder))

	// The open review task of the read-back: its newest claim does not
	// decode, and the older valid claim the reduction leaves out must
	// return.
	readBack := s.task("claim read-back")
	readBackOrder, readBackJob := s.order(readBack, "review-1-seat-1", core.StageReview, "", core.WorkOrderQueued)
	s.event(readBack, readBackJob, "work_order.lease_renewed", renewal(70*time.Minute))
	s.event(readBack, readBackJob, "work_order.claimed", reviewClaim(readBackOrder, -2*time.Hour))
	s.event(readBack, readBackJob, "work_order.claimed", fmt.Sprintf(`{"id":%q,"stage":"review","lease_expires_at":"not a time"}`, readBackOrder))

	// Merge failures: one answered by a later submission of a new head, one
	// still open with submissions before and after it, and one whose
	// payload is malformed.
	answered := s.task("merge failure answered")
	answeredJob := s.job(answered, "implement-1", core.StageImplement)
	s.event(answered, answeredJob, "work_order.updated", submission(answeredJob, "head-a"))
	s.event(answered, "", "merge.failed", `{"head_sha":"head-a","error":"conflict"}`)
	answeredRetry := s.job(answered, "implement-2", core.StageImplement)
	s.event(answered, answeredRetry, "work_order.updated", fmt.Sprintf(`{"ID":%q,"STAGE":"implement","State":"submitted","head_SHA":"head-b"}`, answeredRetry))
	failed := s.task("merge failure open")
	failedJob := s.job(failed, "implement-1", core.StageImplement)
	s.event(failed, failedJob, "work_order.updated", submission(failedJob, "head-a"))
	s.event(failed, failedJob, "work_order.updated", fmt.Sprintf(`{"id":%q,"stage":"implement","state":"claimed"}`, failedJob))
	s.event(failed, "", "merge.failed", `{"error":"checks failed"}`)
	s.event(failed, failedJob, "work_order.updated", submission(failedJob, "head-a"))
	s.event(failed, failedJob, "work_order.updated", `{"stage":["implement"]}`)
	malformed := s.task("merge failure malformed")
	malformedJob := s.job(malformed, "implement-1", core.StageImplement)
	s.event(malformed, malformedJob, "work_order.updated", submission(malformedJob, "head-a"))
	s.event(malformed, "", "merge.failed", `[1]`)
	s.event(malformed, malformedJob, "work_order.updated", submission(malformedJob, "head-c"))
	updatesOnly := s.task("updates without a merge failure")
	updatesJob := s.job(updatesOnly, "implement-1", core.StageImplement)
	s.event(updatesOnly, updatesJob, "work_order.updated", submission(updatesJob, "head-a"))

	// User change requests and the claims around them.
	pending := s.task("request with an earlier claim")
	pendingJob := s.job(pending, "implement-1", core.StageImplement)
	s.event(pending, pendingJob, "work_order.claimed", implementClaim(pendingJob, time.Hour))
	s.event(pending, "", "pipeline.bounced", request)
	s.event(pending, pendingJob, "work_order.claimed", reviewClaim(pendingJob, time.Hour))
	s.event(pending, "", "pipeline.bounced", `{"Source":"`+store.UserRequestChangesSource+`","source":5}`)
	tieAfter := s.task("request with an equal-time later claim")
	tieAfterJob := s.job(tieAfter, "implement-1", core.StageImplement)
	tie := s.next()
	s.eventAt(tieAfter, "", "pipeline.bounced", request, tie)
	s.eventAt(tieAfter, tieAfterJob, "work_order.claimed", implementClaim(tieAfterJob, time.Hour), tie)
	tieBefore := s.task("request with an equal-time earlier claim")
	tieBeforeJob := s.job(tieBefore, "implement-1", core.StageImplement)
	tie = s.next()
	s.eventAt(tieBefore, tieBeforeJob, "work_order.claimed", implementClaim(tieBeforeJob, time.Hour), tie)
	s.eventAt(tieBefore, "", "pipeline.bounced", request, tie)
	again := s.task("request after a cleared request")
	againJob := s.job(again, "implement-1", core.StageImplement)
	s.event(again, "", "pipeline.bounced", request)
	s.event(again, againJob, "work_order.claimed", implementClaim(againJob, time.Hour))
	s.event(again, "", "pipeline.bounced", `{"SOURCE":"`+store.UserRequestChangesSource+`"}`)
	s.event(again, "", "pipeline.bounced", `{"source":"review"}`)
	s.event(again, againJob, "work_order.claimed", reviewClaim(againJob, time.Hour))
	cleared := s.task("request cleared by a case-variant claim")
	clearedJob := s.job(cleared, "implement-1", core.StageImplement)
	s.event(cleared, "", "pipeline.bounced", request)
	s.event(cleared, clearedJob, "work_order.claimed", `{"STAGE":"implement"}`)
	s.event(cleared, "", "pipeline.bounced", `"user-request-changes"`)

	page := []string{closed, open, readBack, answered, failed, malformed, updatesOnly, pending, tieAfter, tieBefore, again, cleared}
	inputs, err := s.st.ReadActivityInputs(s.ctx, page, s.now)
	if err != nil {
		t.Fatal(err)
	}
	if len(inputs.Markers) != len(page) {
		t.Fatalf("ReadActivityInputs = %d markers, want %d", len(inputs.Markers), len(page))
	}
	references := map[string]store.ActivityMarker{}
	var horizon time.Time
	for _, taskID := range page {
		want, events := markerLedgerReference(t, s, taskID, inputs.Orders)
		references[taskID] = want
		var mine []core.WorkOrder
		for _, order := range inputs.Orders {
			if order.TaskID == taskID {
				mine = append(mine, order)
			}
		}
		if lease := store.ActivityReviewLeaseHorizon(mine, events, s.now); !lease.IsZero() && (horizon.IsZero() || lease.Before(horizon)) {
			horizon = lease
		}
	}
	// The fixture reaches every fold, so the comparisons cannot pass on
	// empty markers.
	switch {
	case horizon.IsZero() || !horizon.Equal(s.now.Add(40*time.Minute)):
		t.Fatalf("reference horizon = %s, want the case-variant renewal's lease %s", horizon, s.now.Add(40*time.Minute))
	case references[failed].ForgeFailure == nil || references[answered].ForgeFailure != nil:
		t.Fatalf("reference forge failures open=%+v answered=%+v", references[failed].ForgeFailure, references[answered].ForgeFailure)
	case !references[pending].UserChangesRequested || references[tieAfter].UserChangesRequested || !references[tieBefore].UserChangesRequested ||
		!references[again].UserChangesRequested || references[cleared].UserChangesRequested || !references[open].UserChangesRequested:
		t.Fatalf("reference user change requests do not cover both answers: %+v", references)
	case len(references[open].ReviewDiagnostics) == 0 || len(references[readBack].ReviewDiagnostics) == 0:
		t.Fatalf("reference review diagnostics open=%+v read-back=%+v", references[open].ReviewDiagnostics, references[readBack].ReviewDiagnostics)
	}
	for _, got := range inputs.Markers {
		compareMarkerWithLedger(t, "activity input marker", got, references[got.TaskID])
	}
	if !inputs.ValidUntil.Equal(horizon) {
		t.Fatalf("review lease horizon = %s, want %s", inputs.ValidUntil, horizon)
	}
	scoped, err := s.st.ListActivityMarkersForTasks(s.ctx, page)
	if err != nil {
		t.Fatal(err)
	}
	all, err := s.st.ListActivityMarkers(s.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(scoped) != len(page) || len(all) != len(page) {
		t.Fatalf("scoped markers = %d and workspace markers = %d, want %d", len(scoped), len(all), len(page))
	}
	for _, got := range append(scoped, all...) {
		// These reads project at their own clock; every lease above is far
		// from now, so the folds agree with the reference at s.now.
		compareMarkerWithLedger(t, "marker", got, references[got.TaskID])
	}
	// Each task alone gives the same marker as the page.
	for _, taskID := range page {
		single, err := s.st.ReadActivityInputs(s.ctx, []string{taskID}, s.now)
		if err != nil || len(single.Markers) != 1 {
			t.Fatalf("single read of %s = %+v err=%v", taskID, single.Markers, err)
		}
		compareMarkerWithLedger(t, "single-task marker", single.Markers[0], references[taskID])
	}

	// The passes are bounded: the read-back runs for the invalid newest
	// claim, the submission pass reads only tasks with a merge failure, and
	// no pass reads a claim or renewal of another job for the review folds.
	in := markerFoldInputOf(s.ws, page, inputs.Orders, s.now)
	passes := map[markerFoldPass][]store.MarkerFoldRow{}
	var order []markerFoldPass
	if _, err = markerFoldPasses(s.ctx, in, func(ctx context.Context, pass markerFoldPass, query string, args []any) ([]store.MarkerFoldRow, error) {
		rows, err := markerFoldScan(ctx, s.st.boundary, query, args)
		passes[pass] = rows
		order = append(order, pass)
		return rows, err
	}); err != nil {
		t.Fatal(err)
	}
	if want := []markerFoldPass{markerPassNarrow, markerPassLifecycle, markerPassLifecycleReadBack, markerPassSubmissions, markerPassRequestClaims}; !slices.Equal(order, want) {
		t.Fatalf("passes = %v, want %v", order, want)
	}
	for _, row := range passes[markerPassLifecycleReadBack] {
		if (row.Event.TaskID != open || row.Event.JobID != openJob) && (row.Event.TaskID != readBack || row.Event.JobID != readBackJob) {
			t.Fatalf("lifecycle read-back row %+v is not on an open review job", row.Event)
		}
	}
	readBackClaims := 0
	for _, row := range passes[markerPassLifecycleReadBack] {
		if row.Event.TaskID == readBack && row.Event.Kind == "work_order.claimed" {
			readBackClaims++
		}
	}
	if readBackClaims != 2 {
		t.Fatalf("read-back returned %d claims of the read-back task, want both", readBackClaims)
	}
	for _, row := range passes[markerPassSubmissions] {
		// The closed review task records every forge kind, merge.failed
		// among them.
		if row.Event.Kind != "work_order.updated" || !slices.Contains([]string{closed, answered, failed, malformed}, row.Event.TaskID) {
			t.Fatalf("submission pass read %+v", row.Event)
		}
	}
	for _, row := range passes[markerPassNarrow] {
		if slices.Contains([]string{"work_order.claimed", "work_order.lease_renewed", "work_order.updated"}, row.Event.Kind) {
			t.Fatalf("narrow pass read %+v", row.Event)
		}
	}
	for _, row := range passes[markerPassRequestClaims] {
		if row.Event.Kind != "work_order.claimed" || slices.Contains([]string{closed, readBack, answered, failed, malformed, updatesOnly}, row.Event.TaskID) {
			t.Fatalf("request claim pass read %+v", row.Event)
		}
	}
}

// hookedMarkerFoldTx runs after once its first pass returns, inside the
// read's open snapshot.
type hookedMarkerFoldTx struct {
	markerFoldTx
	after  func()
	failOn func(query string) bool
	scans  int
}

var errHookedReadBack = errors.New("read-back failed")

func (h *hookedMarkerFoldTx) scan(ctx context.Context, query string, args []any) ([]store.MarkerFoldRow, error) {
	if h.failOn != nil && h.failOn(query) {
		return nil, errHookedReadBack
	}
	rows, err := h.markerFoldTx.scan(ctx, query, args)
	h.scans++
	if h.scans == 1 && h.after != nil {
		h.after()
	}
	return rows, err
}

// TestMarkerFoldSnapshotAcrossPassesIntegration proves that a commit between
// two passes of one fold read cannot change part of the fold: the read sees
// the events of its snapshot only, and the next read includes the commit. A
// failed claim read-back fails the whole read with no events.
func TestMarkerFoldSnapshotAcrossPassesIntegration(t *testing.T) {
	s := newMarkerFoldSeed(t)
	task := s.task("snapshot")
	order, job := s.order(task, "review-1-seat-1", core.StageReview, "", core.WorkOrderQueued)
	implement := s.job(task, "implement-1", core.StageImplement)
	s.event(task, job, "work_order.claimed", fmt.Sprintf(`{"id":%q,"stage":"review","lease_expires_at":%q}`, order, s.lease(time.Hour)))
	s.event(task, "", "pipeline.bounced", `{"source":"`+store.UserRequestChangesSource+`"}`)
	s.event(task, implement, "work_order.updated", fmt.Sprintf(`{"id":%q,"stage":"implement","state":"submitted","head_sha":"head-a"}`, implement))
	s.event(task, "", "merge.failed", `{"head_sha":"head-a"}`)
	orders, err := s.st.ListWorkOrdersForTasks(s.ctx, []string{task})
	if err != nil {
		t.Fatal(err)
	}
	in := markerFoldInputOf(s.ws, []string{task}, orders, s.now)
	if len(in.OpenReviewOrders) != 1 {
		t.Fatalf("fold input = %+v, want one open review order", in)
	}
	before, err := s.st.markerFoldRows(s.ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	ids := func(events []core.Event) []int64 {
		out := make([]int64, len(events))
		for i, event := range events {
			out[i] = event.ID
		}
		return out
	}
	begin := func(hook *hookedMarkerFoldTx) func(context.Context) (markerFoldTx, error) {
		return func(ctx context.Context) (markerFoldTx, error) {
			tx, err := s.st.beginWith(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
			if err != nil {
				return nil, err
			}
			hook.markerFoldTx = pgMarkerFoldTx{tx: tx}
			return hook, nil
		}
	}
	// After the narrow pass, commit one event for each later pass: a claim
	// the request claim pass would read, a renewal the lifecycle pass would
	// read, and an update the submission pass would read.
	hook := &hookedMarkerFoldTx{after: func() {
		s.event(task, implement, "work_order.claimed", fmt.Sprintf(`{"id":%q,"stage":"implement"}`, implement))
		s.event(task, job, "work_order.lease_renewed", fmt.Sprintf(`{"lease_expires_at":%q}`, s.lease(10*time.Minute)))
		s.event(task, implement, "work_order.updated", fmt.Sprintf(`{"id":%q,"stage":"implement","state":"submitted","head_sha":"head-b"}`, implement))
	}}
	during, err := markerFoldRead(s.ctx, in, begin(hook))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids(during), ids(before)) {
		t.Fatalf("a commit between passes changed the fold: during=%v before=%v", ids(during), ids(before))
	}
	after, err := s.st.markerFoldRows(s.ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before)+3 {
		t.Fatalf("the next read holds %d events, want the %d earlier ones and the 3 committed", len(after), len(before))
	}
	if store.UserRequestChangesPending(during) == store.UserRequestChangesPending(after) {
		t.Fatal("the committed implement claim did not reach the next read's request fold")
	}

	// A failed claim read-back fails the read with no events. The past
	// claim is left out under the invalid newest claim, so the read-back
	// runs.
	s.event(task, job, "work_order.claimed", fmt.Sprintf(`{"id":%q,"stage":"review","lease_expires_at":%q}`, order, s.lease(-time.Hour)))
	s.event(task, job, "work_order.claimed", fmt.Sprintf(`{"id":%q,"stage":"review","lease_expires_at":"not a time"}`, order))
	failing := &hookedMarkerFoldTx{failOn: func(query string) bool {
		return strings.Contains(query, "scoped_rows AS MATERIALIZED") && !strings.Contains(query, "claim_horizon_rank>1")
	}}
	events, err := markerFoldRead(s.ctx, in, begin(failing))
	if !errors.Is(err, errHookedReadBack) || events != nil {
		t.Fatalf("read-back failure: events=%v err=%v, want no events and the error", events, err)
	}
}
