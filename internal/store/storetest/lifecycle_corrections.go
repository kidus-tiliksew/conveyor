package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// runLifecycleCorrections proves that the history repair appends one record
// for each violation and changes nothing else. Each case takes a fresh
// fixture, because one repair settles its whole workspace.
func runLifecycleCorrections(t *testing.T, factory Factory) {
	for _, c := range []struct {
		name string
		run  func(*testing.T, Fixture)
	}{
		{"Repair", runCorrectionRepair},
		{"JobIdentity", runCorrectionJobIdentity},
		{"Parity", runCorrectionParity},
		{"Repeat", runCorrectionRepeat},
		{"Scope", runCorrectionScope},
		{"Concurrent", runCorrectionConcurrent},
		{"Mismatch", runCorrectionMismatch},
		{"CredentialIdentifier", runCorrectionCredentialIdentifier},
		{"Rebuild", runCorrectionRebuild},
		{"Activity", runCorrectionActivity},
		{"Notices", runCorrectionNotices},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := factory.fresh(t, nil)
			if x.SeedLifecycleCorrectionEdge == nil || x.SeedEvents == nil {
				t.Fatal("conformance fixture must provide SeedLifecycleCorrectionEdge and SeedEvents")
			}
			c.run(t, x)
		})
	}
}

func correctionContext(x Fixture) context.Context {
	return store.WithActor(x.Context, store.SystemActor("startup-check"))
}

// recordCorrections runs the repair and requires the count it reports.
func recordCorrections(t *testing.T, x Fixture, want int) {
	t.Helper()
	written, err := x.Backend.RecordLifecycleHistoryCorrections(correctionContext(x))
	if err != nil || written != want {
		t.Fatalf("repair wrote %d corrections, err=%v, want %d", written, err, want)
	}
}

// foreignCorrectionFixture is x bound to a second workspace of the backend.
func foreignCorrectionFixture(t *testing.T, x Fixture) Fixture {
	t.Helper()
	foreign := x
	foreign.Workspace = x.Workspace + "-other"
	foreign.Context = store.WithWorkspace(x.Context, foreign.Workspace)
	cfg := &config.Config{Workspace: foreign.Workspace, Repos: x.Config.Repos}
	if _, err := x.Backend.BootstrapWorkspaceConfig(foreign.Context, cfg); err != nil {
		t.Fatal(err)
	}
	return foreign
}

// badTaskEdge moves a running task back to claiming, which no command does.
// The created task is running, so the recorded source is right.
func badTaskEdge(taskID string) core.Event {
	return core.Event{TaskID: taskID, Kind: "task.state_changed", At: correctionSeedTime(),
		Payload: core.JSONPayload(map[string]any{"from": core.TaskRunning, "to": core.TaskClaiming})}
}

func badOrderEdge(order core.WorkOrder) core.Event {
	return core.Event{TaskID: order.TaskID, JobID: order.JobID, Kind: "work_order.updated", At: correctionSeedTime(),
		Payload: core.JSONPayload(map[string]any{"state": core.WorkOrderCompleted, "unrelated": "kept out of the record"})}
}

// correctionSeedTime follows every ordinary event already written and precedes
// the repair, at the precision every backend stores.
func correctionSeedTime() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }

type storedCorrection struct {
	event   core.Event
	payload store.LifecycleCorrection
}

// storedCorrections returns a task's corrections, and requires each to hold
// exactly the agreed members, no job, and the start-up actor.
func storedCorrections(t *testing.T, x Fixture, taskID string) []storedCorrection {
	t.Helper()
	want := []string{"command", "corrected_event_id", "entity", "from", "prior_state", "reason", "space", "to"}
	var out []storedCorrection
	for _, event := range mustEvents(t, x.Context, x.Backend, taskID) {
		if event.Kind != store.TaskHistoryCorrected {
			continue
		}
		var members map[string]json.RawMessage
		requireOK(t, json.Unmarshal(event.Payload, &members))
		if got := slices.Sorted(maps.Keys(members)); !slices.Equal(got, want) {
			t.Fatalf("correction members=%v, want %v", got, want)
		}
		if event.TaskID != taskID || event.JobID != "" || event.ActorID != "startup-check" || event.ActorRole != core.ActorSystem || event.At.IsZero() {
			t.Fatalf("correction envelope=%+v, want task %s, no job, and the start-up actor", event, taskID)
		}
		record := storedCorrection{event: event}
		requireOK(t, json.Unmarshal(event.Payload, &record.payload))
		out = append(out, record)
	}
	return out
}

func requireOneCorrection(t *testing.T, x Fixture, taskID string, want store.LifecycleCorrection) {
	t.Helper()
	got := storedCorrections(t, x, taskID)
	if len(got) != 1 || got[0].payload != want {
		t.Fatalf("corrections of %s=%+v, want exactly %+v", taskID, got, want)
	}
}

// correctionSnapshot is every stored fact the repair must leave alone: the
// events before it with their identity, bytes and times, and the task, job,
// order, risk and lineage rows.
type correctionSnapshot struct {
	Events, Rows []string
}

func snapshotCorrections(t *testing.T, x Fixture, taskIDs ...string) correctionSnapshot {
	t.Helper()
	var s correctionSnapshot
	add := func(dst *[]string, value any, err error) {
		t.Helper()
		requireOK(t, err)
		raw, err := json.Marshal(value)
		requireOK(t, err)
		*dst = append(*dst, string(raw))
	}
	for _, id := range taskIDs {
		for _, event := range mustEvents(t, x.Context, x.Backend, id) {
			if event.Kind != store.TaskHistoryCorrected {
				add(&s.Events, event, nil)
			}
		}
		task, err := x.Backend.GetTask(x.Context, id)
		add(&s.Rows, task, err)
		jobs, err := x.Backend.ListJobs(x.Context, id)
		add(&s.Rows, jobs, err)
		orders, err := x.Backend.ListTaskWorkOrdersStored(x.Context, id)
		add(&s.Rows, orders, err)
		ratings, err := x.Backend.ListTaskRiskRatings(x.Context, id)
		add(&s.Rows, ratings, err)
	}
	links, err := x.Backend.ListLineageLinks(x.Context)
	requireOK(t, err)
	var rows []string
	for _, link := range links {
		add(&rows, link, nil)
	}
	slices.Sort(rows)
	s.Rows = append(s.Rows, rows...)
	return s
}

func requireSameSnapshot(t *testing.T, what string, before, after correctionSnapshot) {
	t.Helper()
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("%s:\nbefore %+v\nafter  %+v", what, before, after)
	}
}

// runCorrectionRepair: one bad task edge and one bad order edge each get one
// record on their own task, and nothing stored before the repair changes.
func runCorrectionRepair(t *testing.T, x Fixture) {
	task, order := newAggregateTask(t, x), newAggregateOrder(t, x)
	seedReviewerRiskRating(t, x, task.ID, core.RiskRating{TaskID: task.ID, Key: core.ReviewerRiskKey(task.ID + "-review-1"), Source: core.RiskSourceReviewer,
		Tier: riskpolicy.TierMedium, HeadSHA: "head", Reason: "a stored rating", ReviewWorkOrderID: task.ID + "-review-1", ReviewRound: 1, ReviewSeat: 1, ReviewerModel: "model"})
	foreign := foreignCorrectionFixture(t, x)
	clean := newAggregateTask(t, foreign)
	taskEdge := x.SeedLifecycleCorrectionEdge(t, x.Context, badTaskEdge(task.ID))
	orderEdge := x.SeedLifecycleCorrectionEdge(t, x.Context, badOrderEdge(order))
	before := snapshotCorrections(t, x, task.ID, order.TaskID)
	cleanBefore := committedEvents(mustEvents(t, foreign.Context, x.Backend, clean.ID))

	for name, refused := range map[string]struct {
		ctx  context.Context
		want error
	}{
		"no workspace": {store.WithActor(t.Context(), store.SystemActor("startup-check")), store.ErrWorkspaceRequired},
		"no actor":     {store.WithWorkspace(t.Context(), x.Workspace), store.ErrMissingActor},
		"wrong actor":  {store.WithActor(x.Context, store.SystemActor("repair")), store.ErrLifecycleCorrectionActor},
	} {
		if written, err := x.Backend.RecordLifecycleHistoryCorrections(refused.ctx); written != 0 || !errors.Is(err, refused.want) {
			t.Fatalf("%s: written=%d err=%v, want %v", name, written, err, refused.want)
		}
	}
	if got := len(storedCorrections(t, x, task.ID)) + len(storedCorrections(t, x, order.TaskID)); got != 0 {
		t.Fatalf("refused runs left %d corrections", got)
	}

	recordCorrections(t, x, 2)
	const absent = "edge is absent from the canonical table"
	requireOneCorrection(t, x, task.ID, store.LifecycleCorrection{CorrectedEventID: taskEdge.ID, Space: core.TaskLifecycle, Entity: task.ID,
		From: string(core.TaskRunning), To: string(core.TaskClaiming), PriorState: string(core.TaskRunning), Reason: absent})
	requireOneCorrection(t, x, order.TaskID, store.LifecycleCorrection{CorrectedEventID: orderEdge.ID, Space: core.WorkOrderLifecycle, Entity: order.JobID,
		To: string(core.WorkOrderCompleted), PriorState: string(core.WorkOrderQueued), Reason: absent})
	requireSameSnapshot(t, "the repair changed stored history or rows", before, snapshotCorrections(t, x, task.ID, order.TaskID))
	if after := committedEvents(mustEvents(t, foreign.Context, x.Backend, clean.ID)); !slices.Equal(after, cleanBefore) {
		t.Fatalf("clean workspace history=%+v, want %+v", after, cleanBefore)
	}
}

// runCorrectionJobIdentity: the repair folds each order's events under its own
// job, so valid claim chains report nothing and an invalid update of a third
// order is found.
func runCorrectionJobIdentity(t *testing.T, x Fixture) {
	released, expired, broken := newAggregateOrder(t, x), newAggregateOrder(t, x), newAggregateOrder(t, x)
	at := correctionSeedTime()
	var events []core.Event
	for i, kinds := range [][2]string{{"work_order.claimed", "work_order.claimed"}, {"work_order.released", "work_order.expired"}, {"work_order.claimed", "work_order.claimed"}} {
		for j, order := range []core.WorkOrder{released, expired} {
			events = append(events, core.Event{ID: int64(2*i + j + 1), TaskID: order.TaskID, JobID: order.JobID, Kind: kinds[j], At: at.Add(time.Duration(i) * time.Microsecond)})
		}
	}
	x.SeedEvents(t, x.Context, 0, events)
	bad := x.SeedLifecycleCorrectionEdge(t, x.Context, badOrderEdge(broken))
	recordCorrections(t, x, 1)
	if got := storedCorrections(t, x, broken.TaskID); len(got) != 1 || got[0].payload.CorrectedEventID != bad.ID || got[0].payload.Entity != broken.JobID {
		t.Fatalf("corrections of the broken order=%+v, want event %d of %s", got, bad.ID, broken.JobID)
	}
	for _, order := range []core.WorkOrder{released, expired} {
		if got := storedCorrections(t, x, order.TaskID); len(got) != 0 {
			t.Fatalf("valid chain of %s got corrections %+v", order.ID, got)
		}
	}
}

// runCorrectionParity: the store's selected, ordered cursor finds exactly what
// the audit of the whole stored history finds. The histories interleave two
// tasks and two orders, tie on time, and hold IDs that fall as time advances.
func runCorrectionParity(t *testing.T, x Fixture) {
	first, second := newAggregateOrder(t, x), newAggregateOrder(t, x)
	at := correctionSeedTime()
	id := int64(100)
	var events []core.Event
	add := func(order core.WorkOrder, offset int, kind, payload string) {
		id--
		event := core.Event{ID: id, TaskID: order.TaskID, Kind: kind, At: at.Add(time.Duration(offset) * time.Microsecond), Payload: json.RawMessage(payload)}
		if strings.HasPrefix(kind, "work_order.") {
			event.JobID = order.JobID
		}
		events = append(events, event)
	}
	// Tied: the higher ID was added first, so it folds after its neighbour.
	add(first, 1, "task.state_changed", `{"from":"queued","to":"running","command":"dispatch.start"}`)
	add(first, 1, "task.state_changed", `{"from":"running","to":"queued","command":"stage.advance"}`)
	add(second, 2, "task.state_changed", `{"from":"running","to":"claiming"}`)
	add(first, 3, "task.state_changed", `{"from":7,"to":"queued"}`)
	add(second, 3, "task.state_changed", `{"to":"running"}`)
	add(first, 4, "task.state_changed", `{"from":null,"to":"approved","command":"no.such_command"}`)
	add(second, 4, "task.created", `{"state":"queued","title":"an older whole-task payload","policy_contract":{"verify_stage":true}}`)
	add(second, 5, "task.state_changed", `{"from":"queued","to":"running","command":"dispatch.start"}`)
	add(second, 6, "task.created", `{"state":"approved","plan_version":"not a number"}`)
	add(second, 6, "task.state_changed", `{"from":"queued","to":"running","command":9}`)
	add(second, 7, "task.state_changed", `{"from":"running","to":"awaiting_human","command":"triage.route_human"}`)
	add(first, 7, "task.state_changed", `["queued","running"]`)
	add(first, 8, "task.note", `{"from":"running","to":"merged"}`)
	add(first, 9, "work_order.lease_renewed", `{}`)
	add(first, 10, "work_order.claimed", `{"id":"whole-order","state":"claimed","stage":"implement"}`)
	add(second, 10, "work_order.claimed", `{}`)
	add(first, 11, "work_order.lease_renewed", `{"state":"claimed"}`)
	add(second, 12, "work_order.updated", `{"state":"claimed","new_state":"cancelled"}`)
	add(first, 13, "work_order.updated", `{"state":5}`)
	add(first, 14, "work_order.updated", `{}`)
	add(second, 15, "work_order.recovered", `{}`)
	add(first, 16, "work_order.released", `{"state":"completed"}`)
	stored := x.SeedEvents(t, x.Context, 0, events)

	var history []core.Event
	for _, order := range []core.WorkOrder{first, second} {
		history = append(history, mustEvents(t, x.Context, x.Backend, order.TaskID)...)
	}
	want := map[store.LifecycleCorrection]string{}
	for _, pending := range store.PendingLifecycleCorrections(store.AuditLifecycleHistory(history), nil) {
		want[pending.Correction] = pending.TaskID
	}
	if len(want) < 8 {
		t.Fatalf("the full audit found only %d violations, so the case proves too little: %+v", len(want), want)
	}
	recordCorrections(t, x, len(want))
	got := map[store.LifecycleCorrection]string{}
	for _, order := range []core.WorkOrder{first, second} {
		for _, record := range storedCorrections(t, x, order.TaskID) {
			got[record.payload] = order.TaskID
		}
	}
	if !maps.Equal(got, want) {
		t.Fatalf("stored corrections differ from the full audit:\n got %+v\nwant %+v", got, want)
	}
	// The audit computes both sides above, so these faults are written out: an
	// update's new_state wins over its state, and a malformed member is empty
	// while the readable ones beside it stay.
	for kind, expect := range map[string]store.LifecycleCorrection{
		"work_order.recovered": {Space: core.WorkOrderLifecycle, Entity: second.JobID, PriorState: string(core.WorkOrderCancelled)},
		`{"from":7`:            {Space: core.TaskLifecycle, Entity: first.TaskID, To: string(core.TaskQueued), PriorState: string(core.TaskRunning)},
		`{"from":"queued","to":"running","command":9`: {Space: core.TaskLifecycle, Entity: second.TaskID, From: string(core.TaskQueued), To: string(core.TaskRunning), PriorState: string(core.TaskRunning)},
		`["queued"`: {Space: core.TaskLifecycle, Entity: first.TaskID, PriorState: string(core.TaskApproved)},
	} {
		i := slices.IndexFunc(events, func(event core.Event) bool {
			return event.Kind == kind || strings.HasPrefix(string(event.Payload), kind)
		})
		found := 0
		for record := range got {
			if record.CorrectedEventID != stored[i].ID {
				continue
			}
			found++
			expect.CorrectedEventID, expect.Reason = record.CorrectedEventID, record.Reason
			if record != expect {
				t.Fatalf("correction of %s=%+v, want %+v", kind, record, expect)
			}
		}
		if found != 1 {
			t.Fatalf("%s has %d corrections, want 1", kind, found)
		}
	}
}

func runCorrectionRepeat(t *testing.T, x Fixture) {
	task, order := newAggregateTask(t, x), newAggregateOrder(t, x)
	x.SeedLifecycleCorrectionEdge(t, x.Context, badTaskEdge(task.ID))
	x.SeedLifecycleCorrectionEdge(t, x.Context, badOrderEdge(order))
	recordCorrections(t, x, 2)
	history := func() []committedEvent {
		return append(committedEvents(mustEvents(t, x.Context, x.Backend, task.ID)), committedEvents(mustEvents(t, x.Context, x.Backend, order.TaskID))...)
	}
	first := history()
	recordCorrections(t, x, 0)
	if again := history(); !slices.Equal(again, first) {
		t.Fatalf("a repeated repair changed history:\n got %+v\nwant %+v", again, first)
	}
	// A new violation is still found, so the quiet repeat did read history.
	later := newAggregateTask(t, x)
	x.SeedLifecycleCorrectionEdge(t, x.Context, badTaskEdge(later.ID))
	recordCorrections(t, x, 1)
}

func runCorrectionScope(t *testing.T, x Fixture) {
	foreign := foreignCorrectionFixture(t, x)
	home, away := newAggregateTask(t, x), newAggregateTask(t, foreign)
	x.SeedLifecycleCorrectionEdge(t, x.Context, badTaskEdge(home.ID))
	x.SeedLifecycleCorrectionEdge(t, foreign.Context, badTaskEdge(away.ID))
	awayBefore := committedEvents(mustEvents(t, foreign.Context, x.Backend, away.ID))
	recordCorrections(t, x, 1)
	homeAfter := committedEvents(mustEvents(t, x.Context, x.Backend, home.ID))
	if got := committedEvents(mustEvents(t, foreign.Context, x.Backend, away.ID)); !slices.Equal(got, awayBefore) {
		t.Fatalf("repair of %s changed %s: got %+v want %+v", x.Workspace, foreign.Workspace, got, awayBefore)
	}
	recordCorrections(t, foreign, 1)
	if got := storedCorrections(t, foreign, away.ID); len(got) != 1 {
		t.Fatalf("foreign corrections=%+v, want one under its own binding", got)
	}
	if got := committedEvents(mustEvents(t, x.Context, x.Backend, home.ID)); !slices.Equal(got, homeAfter) {
		t.Fatalf("repair of %s changed %s", foreign.Workspace, x.Workspace)
	}
}

func runCorrectionConcurrent(t *testing.T, x Fixture) {
	task, order := newAggregateTask(t, x), newAggregateOrder(t, x)
	x.SeedLifecycleCorrectionEdge(t, x.Context, badTaskEdge(task.ID))
	x.SeedLifecycleCorrectionEdge(t, x.Context, badOrderEdge(order))
	type result struct {
		written int
		err     error
	}
	ready, release, results := make(chan struct{}, 2), make(chan struct{}), make(chan result, 2)
	for range 2 {
		go func() {
			ready <- struct{}{}
			<-release
			written, err := x.Backend.RecordLifecycleHistoryCorrections(correctionContext(x))
			results <- result{written, err}
		}()
	}
	<-ready
	<-ready
	close(release)
	total := 0
	for range 2 {
		r := <-results
		requireOK(t, r.err)
		total += r.written
	}
	stored := len(storedCorrections(t, x, task.ID)) + len(storedCorrections(t, x, order.TaskID))
	if total != 2 || stored != 2 {
		t.Fatalf("concurrent repairs reported %d and stored %d corrections, want 2 and 2", total, stored)
	}
}

// runCorrectionMismatch: one event can hold a wrong source and an absent edge.
// Both get a record, and each keeps the recorded source apart from the state
// that earlier history resolves to.
func runCorrectionMismatch(t *testing.T, x Fixture) {
	task := newAggregateTask(t, x)
	edge := x.SeedLifecycleCorrectionEdge(t, x.Context, core.Event{TaskID: task.ID, Kind: "task.state_changed", At: correctionSeedTime(),
		Payload: core.JSONPayload(map[string]any{"from": core.TaskQueued, "to": core.TaskClaiming})})
	// An earlier release worded the same fault differently. Its record stays,
	// and the present wording is a new key.
	older := store.LifecycleCorrection{CorrectedEventID: edge.ID, Space: core.TaskLifecycle, Entity: task.ID, Reason: "an earlier release's wording"}
	x.SeedEvents(t, x.Context, 0, []core.Event{{ID: 1, TaskID: task.ID, Kind: store.TaskHistoryCorrected, ActorID: "startup-check", ActorRole: core.ActorSystem, At: correctionSeedTime(), Payload: core.JSONPayload(older)}})
	recordCorrections(t, x, 2)
	base := store.LifecycleCorrection{CorrectedEventID: edge.ID, Space: core.TaskLifecycle, Entity: task.ID,
		From: string(core.TaskQueued), To: string(core.TaskClaiming), PriorState: string(core.TaskRunning)}
	mismatch, absent := base, base
	mismatch.Reason = `event records source "queued", prior history resolves to "running"`
	absent.Reason = "edge is absent from the canonical table"
	got := map[store.LifecycleCorrection]bool{}
	for _, record := range storedCorrections(t, x, task.ID) {
		got[record.payload] = true
	}
	if want := map[store.LifecycleCorrection]bool{older: true, mismatch: true, absent: true}; !maps.Equal(got, want) {
		t.Fatalf("corrections=%+v, want %+v", got, want)
	}
	recordCorrections(t, x, 0)
}

// runCorrectionCredentialIdentifier: a corrupt order ID can hold a credential.
// The stored record loses it, stays on the right task, and is still found by
// the next run.
func runCorrectionCredentialIdentifier(t *testing.T, x Fixture) {
	secret := "ghp_" + strings.Repeat("aB3", 12)
	task := newAggregateTask(t, x)
	requireOK(t, x.Backend.CreateJob(x.Context, core.Job{ID: secret, TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}))
	edge := x.SeedLifecycleCorrectionEdge(t, x.Context, badOrderEdge(core.WorkOrder{TaskID: task.ID, JobID: secret}))
	recordCorrections(t, x, 1)
	got := storedCorrections(t, x, task.ID)
	if len(got) != 1 || got[0].payload.CorrectedEventID != edge.ID || got[0].payload.Entity == "" {
		t.Fatalf("the task has %d corrections, want one that names event %d and an entity", len(got), edge.ID)
	}
	if strings.Contains(string(got[0].event.Payload), secret) {
		t.Fatal("the stored correction holds the credential-shaped order ID")
	}
	recordCorrections(t, x, 0)
}

func runCorrectionRebuild(t *testing.T, x Fixture) {
	order := newAggregateOrder(t, x)
	x.SeedLifecycleCorrectionEdge(t, x.Context, badOrderEdge(order))
	// This event projects one link with an empty end, so the unsupported total
	// is not zero and a wrongly projected correction would move it.
	requireOK(t, x.Backend.AppendEvent(x.Context, core.Event{TaskID: order.TaskID, Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"number": 99})}))
	rebuild := func() (core.LineageRebuildResult, map[string]int64) {
		t.Helper()
		result, err := x.Backend.RebuildLineage(x.Context, core.LineageRebuildRequest{Reason: "history corrections", RequestID: core.NewTaskID()})
		requireOK(t, err)
		return result, lineageSnapshot(t, x.Backend, x.Context)
	}
	rebuild()
	result, links := rebuild()
	if len(links) == 0 || result.Projected == 0 || result.Unsupported == 0 {
		t.Fatalf("baseline rebuild=%+v links=%v, want projected and unsupported rows", result, links)
	}
	recordCorrections(t, x, 1)
	if got := lineageSnapshot(t, x.Backend, x.Context); !maps.Equal(got, links) {
		t.Fatalf("appending a correction changed links: got %v want %v", got, links)
	}
	if again, got := rebuild(); again != result || !maps.Equal(got, links) {
		t.Fatalf("rebuild with a correction=%+v links=%v, want %+v links=%v", again, got, result, links)
	}
}

func runCorrectionActivity(t *testing.T, x Fixture) {
	task := newAggregateTask(t, x)
	edge := x.SeedLifecycleCorrectionEdge(t, x.Context, badTaskEdge(task.ID))
	requireNewest := func(what string, at time.Time, id int64) {
		t.Helper()
		markers, err := x.Backend.ListActivityMarkersForTasks(x.Context, []string{task.ID})
		requireOK(t, err)
		if len(markers) != 1 || markers[0].LastEventID != id || !markers[0].LastEventAt.Equal(at) {
			t.Fatalf("%s: marker=%+v, want event %d at %s", what, markers, id, at)
		}
		// The updated-time filter reads the same instant.
		for since, want := range map[time.Time]bool{at: true, at.Add(time.Microsecond): false} {
			tasks, err := x.Backend.ListTasksFiltered(x.Context, store.TaskFilter{UpdatedFrom: since})
			requireOK(t, err)
			if got := slices.ContainsFunc(tasks, func(item core.Task) bool { return item.ID == task.ID }); got != want {
				t.Fatalf("%s: updated since %s lists the task=%t, want %t", what, since, got, want)
			}
		}
	}
	requireNewest("before the repair", edge.At, edge.ID)
	recordCorrections(t, x, 1)
	correction := storedCorrections(t, x, task.ID)[0].event
	if !correction.At.After(edge.At) {
		t.Fatalf("correction at %s does not follow the newest activity at %s, so the case proves nothing", correction.At, edge.At)
	}
	requireNewest("after the repair", edge.At, edge.ID)
	appended := func(kind string, at time.Time) core.Event {
		t.Helper()
		requireOK(t, x.Backend.AppendEvent(x.Context, core.Event{TaskID: task.ID, Kind: kind, At: at}))
		for _, event := range mustEvents(t, x.Context, x.Backend, task.ID) {
			if event.Kind == kind {
				return event
			}
		}
		t.Fatalf("event %s was not stored", kind)
		return core.Event{}
	}
	// An older ordinary event recomputes the newest activity and must not
	// pick up the correction; a newer one still advances it.
	appended("fixture.older", edge.At.Add(-time.Second))
	requireNewest("after a recomputation", edge.At, edge.ID)
	newer := appended("fixture.newer", correction.At.Add(time.Second).Truncate(time.Microsecond))
	requireNewest("after a newer event", newer.At, newer.ID)
}

func runCorrectionNotices(t *testing.T, x Fixture) {
	order := newAggregateOrder(t, x)
	x.SeedLifecycleCorrectionEdge(t, x.Context, badOrderEdge(order))
	hub := x.Backend.Changes()
	tasks, jobs, deadlines := hub.SubscribeTask(x.Workspace, order.TaskID), hub.Subscribe(x.Workspace, changes.Job), hub.Subscribe(x.Workspace, changes.Deadline)
	defer tasks.Close()
	defer jobs.Close()
	defer deadlines.Close()
	collected, collector := store.WithOccurrenceCollector(correctionContext(x))
	written, err := x.Backend.RecordLifecycleHistoryCorrections(collected)
	if err != nil || written != 1 {
		t.Fatalf("written=%d err=%v, want one correction", written, err)
	}
	if n := awaitNotice(t, tasks, "task notice after the correction"); n.Kind != changes.Task || n.TaskID != order.TaskID {
		t.Fatalf("task notice=%+v", n)
	}
	expectNoneQueued(t, jobs, "the correction")
	expectNoneQueued(t, deadlines, "the correction")

	// Ordinary writes reach the same three observers.
	requireOK(t, x.Backend.AppendEvent(collected, core.Event{TaskID: order.TaskID, Kind: "review.publication_failed"}))
	if occurrences := collector.Events(); len(occurrences) != 1 || occurrences[0].Kind != "review.publication_failed" {
		t.Fatalf("occurrences=%+v, want only the ordinary event", occurrences)
	}
	awaitNotice(t, deadlines, "deadline notice after an ordinary event")
	inserted, err := logqueue.Enqueue(x.Context, x.Backend.Log(), x.Workspace, "history_correction_probe", core.NewTaskID(), struct{}{}, 1, time.Now().UTC())
	if err != nil || !inserted {
		t.Fatalf("enqueue inserted=%t err=%v", inserted, err)
	}
	awaitNotice(t, jobs, "job notice after an enqueue")
}
