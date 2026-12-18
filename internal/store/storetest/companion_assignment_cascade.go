package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// runCompanionAssignmentCascadeSuite holds every backend to the Companion
// assignment cascade: a revoke, or an update that removes claim_work, clears
// every task assignment to the connection in the same transaction, with one
// task.assignee.cleared per task naming the connection and the acting
// operator, and nothing else clears one (req-companion-connections AC-1.5;
// req-task-lifecycle-and-queue AC-2.7, AC-2.8; component-companions
// invariants 2, 3, and 10; DEC-173(4)). Each case starts from a fresh
// Companion fixture.
func runCompanionAssignmentCascadeSuite(t *testing.T, factory Factory) {
	if !factory.Capabilities.Identity || !factory.Capabilities.Membership {
		t.Skip("factory does not report this capability")
	}
	for _, c := range []struct {
		name string
		run  func(*testing.T, cascadeFixture)
	}{
		{"Revoke", func(t *testing.T, c cascadeFixture) { runCascadeClear(t, c, cascadeTriggers[0]) }},
		{"RemoveClaimWork", func(t *testing.T, c cascadeFixture) { runCascadeClear(t, c, cascadeTriggers[1]) }},
		{"KeepClaimWork", runCascadeKeepClaimWork},
		{"StageLoss", runCascadeStageLoss},
		{"OwnerDeactivated", runCascadeOwnerDeactivated},
		{"OwnerDemoted", runCascadeOwnerDemoted},
		{"OwnerRemoved", runCascadeOwnerRemoved},
		{"OwnerChanged", runCascadeOwnerChanged},
		{"RotateToken", runCascadeRotateToken},
		{"HandleRemoved", runCascadeHandleRemoved},
		{"NonClaimWrites", runCascadeNonClaimWrites},
		{"NoLoss", runCascadeNoLoss},
		{"RepeatAndRefusal", runCascadeRepeatAndRefusal},
	} {
		t.Run(c.name, func(t *testing.T) { c.run(t, newCascadeFixture(t, factory)) })
	}
	t.Run("RevokeVsAssignment", func(t *testing.T) { runCascadeRevokeVsAssignment(t, factory) })
	t.Run("RevokeVsClaim", func(t *testing.T) { runCascadeRevokeVsClaim(t, factory) })
}

// cascadeFixture is a Companion fixture with a second, acting operator. The
// fixture operator owns the connections and makes the assignments; the
// acting operator revokes and updates, so a clear's actor is never the
// owner's or the assigner's.
type cascadeFixture struct {
	companionFixture
	actor    string
	actorCtx context.Context
	plane    *taskops.Plane
	sessions *int
}

func newCascadeFixture(t *testing.T, factory Factory) cascadeFixture {
	t.Helper()
	f := newCompanionFixture(t, factory)
	actor := f.member(t, f.Workspace, "acting-operator", core.WorkspaceRoleOperator)
	return cascadeFixture{companionFixture: f, actor: actor, actorCtx: f.as(actor), plane: taskops.New(f.Backend), sessions: new(int)}
}

// cascadeTrigger is one act that clears a connection's assignments, and the
// refusal an assignment to the connection meets after it, and the text of
// the Companion claim refusal that names its cause (companion_claim_policy.go,
// CompanionClaimRefusal). respond returns the connection the command answers.
type cascadeTrigger struct {
	name          string
	respond       func(ctx context.Context, st store.Backend, workspaceID, companionID string) (store.CompanionConnection, error)
	assignRefusal error
	claimRefusal  string
}

// run runs the trigger and returns only its error.
func (trigger cascadeTrigger) run(ctx context.Context, st store.Backend, workspaceID, companionID string) error {
	_, err := trigger.respond(ctx, st, workspaceID, companionID)
	return err
}

var cascadeTriggers = []cascadeTrigger{
	{"Revoke", func(ctx context.Context, st store.Backend, workspaceID, companionID string) (store.CompanionConnection, error) {
		return st.RevokeCompanionConnection(ctx, workspaceID, companionID)
	}, store.ErrAssigneeCompanionRevoked, "the companion connection is revoked"},
	{"RemoveClaimWork", func(ctx context.Context, st store.Backend, workspaceID, companionID string) (store.CompanionConnection, error) {
		capabilities := []core.Capability{core.CapabilityForumParticipate}
		issued, err := st.UpdateCompanionConnection(ctx, workspaceID, companionID, store.CompanionConnectionUpdate{Capabilities: &capabilities})
		return issued.CompanionConnection, err
	}, store.ErrAssigneeLacksCapability, "the companion connection does not hold claim_work"},
}

// requireTriggerRefusal requires the Companion claim refusal whose cause is
// the trigger: a revoked connection for a revoke, a missing claim_work for
// the capability loss. Another refusal cause, such as a wrong owner, a
// missing connection, or an excluded stage, fails.
func requireTriggerRefusal(t *testing.T, what string, err error, trigger cascadeTrigger) {
	t.Helper()
	if !errors.Is(err, store.ErrCompanionClaimRefused) || !strings.Contains(store.RefusalCauseText(err), trigger.claimRefusal) {
		t.Fatalf("%s: err=%v, want ErrCompanionClaimRefused because %s", what, err, trigger.claimRefusal)
	}
}

// requireTriggerResponse holds the connection a trigger answered to the
// expected result and to the stored record: the same identity, workspace,
// owner, and name, the revocation status and time, and the capabilities.
func requireTriggerResponse(t *testing.T, what string, trigger cascadeTrigger, response, stored store.CompanionConnection, id, workspace, owner, name string) {
	t.Helper()
	wantCapabilities := cascadeClaimWork
	if trigger.name != "Revoke" {
		wantCapabilities = []core.Capability{core.CapabilityForumParticipate}
	}
	for _, c := range []struct {
		label      string
		connection store.CompanionConnection
	}{{"response", response}, {"stored record", stored}} {
		got := c.connection
		if got.ID != id || got.WorkspaceID != workspace || got.OwnerUserID != owner || got.Name != name {
			t.Fatalf("%s: %s identity %s/%s owner %s name %q, want %s/%s owner %s name %q", what, c.label, got.WorkspaceID, got.ID, got.OwnerUserID, got.Name, workspace, id, owner, name)
		}
		if got.Active() != (trigger.name != "Revoke") {
			t.Fatalf("%s: %s revoked_at %v, want revoked %v", what, c.label, got.RevokedAt, trigger.name == "Revoke")
		}
		if !slices.Equal(got.Capabilities, wantCapabilities) {
			t.Fatalf("%s: %s capabilities %v, want %v", what, c.label, got.Capabilities, wantCapabilities)
		}
	}
	if (response.RevokedAt == nil) != (stored.RevokedAt == nil) || (response.RevokedAt != nil && !response.RevokedAt.Equal(*stored.RevokedAt)) {
		t.Fatalf("%s: response revoked_at %v, stored %v", what, response.RevokedAt, stored.RevokedAt)
	}
}

var cascadeClaimWork = []core.Capability{core.CapabilityClaimWork}

// connection creates an active connection with claim_work, owned by the
// fixture operator, that allows stages (implement when none is named).
func (c cascadeFixture) connection(t *testing.T, name string, stages ...string) store.IssuedCompanionConnection {
	t.Helper()
	if len(stages) == 0 {
		stages = []string{"implement"}
	}
	return c.create(t, name, store.CompanionConnectionInput{Capabilities: cascadeClaimWork, AllowedStages: stages})
}

func (c cascadeFixture) assign(t *testing.T, taskID, userID, companionID string) {
	t.Helper()
	_, err := c.plane.SetAssignee(c.ctx, taskID, userID, companionID)
	requireOK(t, err)
}

func (c cascadeFixture) events(t *testing.T, taskID string) []core.Event {
	t.Helper()
	events, err := c.Backend.ListEvents(c.Context, taskID)
	requireOK(t, err)
	return events
}

func (c cascadeFixture) task(t *testing.T, taskID string) core.Task {
	t.Helper()
	task, err := c.Backend.GetTask(c.Context, taskID)
	requireOK(t, err)
	return task
}

func (c cascadeFixture) assigneeID(t *testing.T, taskID string) string {
	t.Helper()
	return c.task(t, taskID).Assignee.AssigneeID()
}

// queuedOrder makes one claimable order of stage on a fresh queued task, so
// the order's first claim moves the task to running and writes its row.
func (c cascadeFixture) queuedOrder(t *testing.T, stage core.Stage) core.WorkOrder {
	t.Helper()
	id := fixtureTaskID()
	task := core.Task{ID: id, Workspace: c.Workspace, Repo: "conveyor", Title: id, BaseBranch: "main", Branch: "conveyor/task-" + id, State: core.TaskQueued, NextStage: stage, CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}
	requireOK(t, c.Backend.CreateTask(c.Context, task))
	job := core.Job{ID: id + "-" + string(stage) + "-1", TaskID: id, Stage: stage, State: core.JobPending}
	order := core.WorkOrder{ID: job.ID, TaskID: id, JobID: job.ID, Stage: stage, State: core.WorkOrderQueued, QueueEnteredAt: task.CreatedAt, QueueDeadline: task.CreatedAt.Add(time.Hour), CreatedAt: task.CreatedAt}
	created, err := CreateStageWorkOrder(c.Context, c.Backend, job, order)
	requireOK(t, err)
	if !created {
		t.Fatal("the stage order was not created")
	}
	return order
}

// terminalTask makes a task in a terminal state.
func (c cascadeFixture) terminalTask(t *testing.T, workspace string, ctx context.Context, state core.TaskState) core.Task {
	t.Helper()
	id := fixtureTaskID()
	task := core.Task{ID: id, Workspace: workspace, Repo: "conveyor", Title: "Terminal " + id, BaseBranch: "main", Branch: "conveyor/task-" + id, State: state, NextStage: core.StageImplement, CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}
	requireOK(t, c.Backend.CreateTask(ctx, task))
	return task
}

func (c cascadeFixture) companionClaim(connection store.IssuedCompanionConnection, handle string) core.WorkOrderClaim {
	*c.sessions++
	id := fmt.Sprintf("cascade-companion-%d", *c.sessions)
	return core.WorkOrderClaim{ClaimantID: "worker", SessionID: id, ClientToken: id + "-token", Lease: time.Minute, ExecutionTimeout: time.Hour,
		CompanionID: connection.ID, OwnerUserID: connection.OwnerUserID, AgentHandle: handle}
}

func (c cascadeFixture) memberClaim(userID string) core.WorkOrderClaim {
	*c.sessions++
	id := fmt.Sprintf("cascade-member-%d", *c.sessions)
	return core.WorkOrderClaim{ClaimantID: "worker", SessionID: id, ClientToken: id + "-token", Lease: time.Minute, ExecutionTimeout: time.Hour, OwnerUserID: userID}
}

// renew renews a claim through the taskops plane with the order already
// read, so the renewal takes no preliminary read.
func (c cascadeFixture) renew(ctx context.Context, st store.Backend, order core.WorkOrder, sessionID string) (core.WorkOrder, error) {
	return taskops.ExecuteWorkOrder(ctx, st, order.TaskID, core.WorkOrderCmdRenew, func(lease taskops.TaskLease) (core.WorkOrder, error) {
		return st.RenewWorkerClaimCommand(ctx, lease, order.ID, core.WorkOrderClaimIdentity{ClaimantID: "worker", SessionID: sessionID}, 2*time.Minute)
	})
}

func (c cascadeFixture) requireClaimRefused(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, store.ErrCompanionClaimRefused) {
		t.Fatalf("%s: err=%v, want ErrCompanionClaimRefused", what, err)
	}
}

// requireNoTaskEvents fails when taskID has any event past before.
func (c cascadeFixture) requireNoTaskEvents(t *testing.T, what, taskID string, before int) {
	t.Helper()
	if events := c.events(t, taskID); len(events) != before {
		t.Fatalf("%s: task %s events %d -> %d: %v", what, taskID, before, len(events), eventKinds(events[min(before, len(events)):]))
	}
}

func eventKinds(events []core.Event) []string {
	kinds := make([]string, 0, len(events))
	for _, event := range events {
		kinds = append(kinds, event.Kind)
	}
	return kinds
}

// requireCascadeClear holds one task.assignee.cleared to exactly three
// payload keys, the connection's ID and its name at the clear, and the
// acting operator as its actor (component-companions invariant 10).
func requireCascadeClear(t *testing.T, what string, event core.Event, companionID, name, actorUserID string) {
	t.Helper()
	if event.Kind != store.TaskAssigneeClearedEvent {
		t.Fatalf("%s: event kind %q, want %s", what, event.Kind, store.TaskAssigneeClearedEvent)
	}
	var payload map[string]any
	requireOK(t, json.Unmarshal(event.Payload, &payload))
	want := map[string]any{"assignee_user_id": "", "revoked_companion_id": companionID, "revoked_companion_name": name}
	if len(payload) != len(want) {
		t.Fatalf("%s: payload %v has %d keys, want exactly %v", what, payload, len(payload), want)
	}
	for key, value := range want {
		got, ok := payload[key]
		if !ok || got != value {
			t.Fatalf("%s: payload %v, want %v", what, payload, want)
		}
	}
	if event.ActorID != store.UserActorID(actorUserID) || event.ActorRole != core.ActorUser {
		t.Fatalf("%s: clear actor %s/%s, want %s/%s", what, event.ActorID, event.ActorRole, store.UserActorID(actorUserID), core.ActorUser)
	}
}

// clearsOf returns the task.assignee.cleared events of taskID.
func (c cascadeFixture) clearsOf(t *testing.T, taskID string) []core.Event {
	t.Helper()
	var out []core.Event
	for _, event := range c.events(t, taskID) {
		if event.Kind == store.TaskAssigneeClearedEvent {
			out = append(out, event)
		}
	}
	return out
}

// eventIndex returns the position of the first event of kind in events
// that match accepts, or -1.
func eventIndex(events []core.Event, kind string, accept func(core.Event) bool) int {
	for i, event := range events {
		if event.Kind == kind && (accept == nil || accept(event)) {
			return i
		}
	}
	return -1
}

// orderView is the part of an order a clear must leave as it is.
type orderView struct {
	ID, TaskID     string
	State          core.WorkOrderState
	QueueEnteredAt time.Time
	QueueDeadline  time.Time
	Position       int
}

// orderViews reads the listed orders' state, queue clock, and relative
// position in the workspace order list. Every listed order must be there.
func (c cascadeFixture) orderViews(t *testing.T, ids ...string) []orderView {
	t.Helper()
	orders, err := c.Backend.ListWorkOrders(c.Context)
	requireOK(t, err)
	views := make([]orderView, 0, len(ids))
	position := 0
	for _, order := range orders {
		if !slices.Contains(ids, order.ID) {
			continue
		}
		views = append(views, orderView{ID: order.ID, TaskID: order.TaskID, State: order.State, QueueEnteredAt: order.QueueEnteredAt.UTC(), QueueDeadline: order.QueueDeadline.UTC(), Position: position})
		position++
	}
	if len(views) != len(ids) {
		t.Fatalf("the order list holds %d of the %d listed orders: %+v", len(views), len(ids), views)
	}
	return views
}

// companionAuditsSince returns the Companion audits of companionID after the
// first before of them.
func (c cascadeFixture) companionAuditsSince(t *testing.T, companionID string, before int) []core.Event {
	t.Helper()
	audits := c.audits(t, companionID)
	if len(audits) < before {
		t.Fatalf("Companion audits of %s shrank from %d to %d", companionID, before, len(audits))
	}
	return audits[before:]
}

// foreignWorkspace creates a second workspace that registers the conveyor
// repository, whose operator is the fixture operator.
func (c cascadeFixture) foreignWorkspace(t *testing.T, suffix string) string {
	t.Helper()
	other := c.Workspace + "-" + suffix
	systemCtx := store.WithActor(store.WithWorkspace(context.Background(), other), store.SystemActor())
	_, err := c.Backend.CreateWorkspace(systemCtx, other, "Companion "+suffix, &config.Config{Workspace: other, Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}})
	requireOK(t, err)
	c.grant(t, other, c.operator, c.email(t, c.operator), core.WorkspaceRoleOperator)
	return other
}

// runCascadeClear proves one trigger on a workspace that holds every kind of
// task: three queued tasks, a merged task, and a closed task assigned to the
// connection, a task assigned to another connection, one assigned to a
// member, an unassigned task, and a second workspace's task assigned to a
// connection of that workspace. Only the connection's tasks are cleared, in
// one act, with the name the connection holds at the clear.
func runCascadeClear(t *testing.T, c cascadeFixture, trigger cascadeTrigger) {
	st := c.Backend
	target := c.connection(t, "Cascade target")
	otherConnection := c.connection(t, "Cascade other")
	member := c.member(t, c.Workspace, "cascade-member", core.WorkspaceRoleExecutor)

	queued := []core.WorkOrder{newAggregateOrder(t, c.Fixture), newAggregateOrder(t, c.Fixture), newAggregateOrder(t, c.Fixture)}
	merged := c.terminalTask(t, c.Workspace, c.Context, core.TaskMerged)
	closed := c.terminalTask(t, c.Workspace, c.Context, core.TaskClosed)
	otherOrder := newAggregateOrder(t, c.Fixture)
	memberOrder := newAggregateOrder(t, c.Fixture)
	unassignedOrder := newAggregateOrder(t, c.Fixture)
	cleared := []string{queued[0].TaskID, queued[1].TaskID, queued[2].TaskID, merged.ID, closed.ID}
	for _, taskID := range cleared {
		c.assign(t, taskID, "", target.ID)
	}
	c.assign(t, otherOrder.TaskID, "", otherConnection.ID)
	c.assign(t, memberOrder.TaskID, member, "")

	foreignWorkspace := c.foreignWorkspace(t, "cascade")
	foreignCtx := store.WithWorkspace(c.Context, foreignWorkspace)
	foreignConnection, err := st.CreateCompanionConnection(store.WithWorkspace(c.ctx, foreignWorkspace), foreignWorkspace, store.CompanionConnectionInput{Name: "Cascade target", OwnerUserID: c.operator, Capabilities: cascadeClaimWork, AllowedStages: []string{"implement"}})
	requireOK(t, err)
	foreignTask := c.terminalTask(t, foreignWorkspace, foreignCtx, core.TaskMerged)
	_, err = c.plane.SetAssignee(store.WithWorkspace(c.ctx, foreignWorkspace), foreignTask.ID, "", foreignConnection.ID)
	requireOK(t, err)

	// The reservation holds before the trigger: a member's claim at a stage
	// the connection allows is refused.
	if _, err := ClaimWorkOrder(c.Context, st, queued[0].ID, c.memberClaim(member)); err == nil {
		t.Fatal("a member claimed a task reserved to the connection before the trigger")
	}
	// The connection is renamed after the assignments: the clear names it
	// as it is at the clear, not as the set event did.
	name := "Cascade target renamed"
	_, err = st.UpdateCompanionConnection(c.ctx, c.Workspace, target.ID, store.CompanionConnectionUpdate{Name: &name})
	requireOK(t, err)

	kept := []string{otherOrder.TaskID, memberOrder.TaskID, unassignedOrder.TaskID}
	wantAssignee := map[string]string{otherOrder.TaskID: otherConnection.ID, memberOrder.TaskID: member, unassignedOrder.TaskID: ""}
	all := append(append([]string{}, cleared...), kept...)
	eventsBefore := map[string]int{}
	statesBefore := map[string]core.TaskState{}
	for _, taskID := range all {
		eventsBefore[taskID] = len(c.events(t, taskID))
		statesBefore[taskID] = c.task(t, taskID).State
	}
	foreignEvents, err := st.ListEvents(foreignCtx, foreignTask.ID)
	requireOK(t, err)
	orderIDs := []string{queued[0].ID, queued[1].ID, queued[2].ID, otherOrder.ID, memberOrder.ID, unassignedOrder.ID}
	ordersBefore := c.orderViews(t, orderIDs...)
	auditsBefore := len(c.audits(t, target.ID))
	otherAuditsBefore := len(c.audits(t, otherConnection.ID))

	response, err := trigger.respond(c.actorCtx, st, c.Workspace, target.ID)
	requireOK(t, err)

	// The connection write answers as it did before the cascade: the
	// command's own response and the stored record name the connection,
	// its revocation, and its capabilities after the trigger.
	stored, err := st.GetCompanionConnection(c.Context, c.Workspace, target.ID)
	requireOK(t, err)
	requireTriggerResponse(t, "the trigger", trigger, response, stored, target.ID, c.Workspace, c.operator, name)
	audits := c.companionAuditsSince(t, target.ID, auditsBefore)
	wantAudit := store.CompanionRevokedEvent
	if trigger.name != "Revoke" {
		wantAudit = store.CompanionUpdatedEvent
	}
	if len(audits) != 1 || audits[0].Kind != wantAudit {
		t.Fatalf("Companion audits after the trigger = %v, want one %s", companionAuditKinds(audits), wantAudit)
	}
	var audit store.CompanionEventAudit
	requireOK(t, json.Unmarshal(audits[0].Payload, &audit))
	if audit.CompanionID != target.ID || (trigger.name != "Revoke" && !slices.Equal(audit.ChangedFields, []string{"capabilities"})) {
		t.Fatalf("Companion audit = %+v", audit)
	}
	if audits[0].ActorID != store.UserActorID(c.actor) {
		t.Fatalf("Companion audit actor = %s, want the acting operator", audits[0].ActorID)
	}
	if got := len(c.audits(t, otherConnection.ID)); got != otherAuditsBefore {
		t.Fatalf("the other connection's audits changed: %d -> %d", otherAuditsBefore, got)
	}

	for _, taskID := range cleared {
		events := c.events(t, taskID)
		if len(events) != eventsBefore[taskID]+1 {
			t.Fatalf("task %s events %d -> %d, want one clear: %v", taskID, eventsBefore[taskID], len(events), eventKinds(events[min(eventsBefore[taskID], len(events)):]))
		}
		requireCascadeClear(t, "task "+taskID, events[len(events)-1], target.ID, name, c.actor)
		task := c.task(t, taskID)
		if task.Assignee != nil {
			t.Fatalf("task %s keeps assignee %+v", taskID, task.Assignee)
		}
		if task.State != statesBefore[taskID] {
			t.Fatalf("task %s state %s -> %s", taskID, statesBefore[taskID], task.State)
		}
	}
	for _, taskID := range kept {
		c.requireNoTaskEvents(t, "a task the connection does not hold", taskID, eventsBefore[taskID])
		if got := c.assigneeID(t, taskID); got != wantAssignee[taskID] {
			t.Fatalf("task %s assignee %q, want %q", taskID, got, wantAssignee[taskID])
		}
	}
	foreignAfter, err := st.ListEvents(foreignCtx, foreignTask.ID)
	requireOK(t, err)
	foreignStored, err := st.GetTask(foreignCtx, foreignTask.ID)
	requireOK(t, err)
	if len(foreignAfter) != len(foreignEvents) || foreignStored.Assignee.AssigneeID() != foreignConnection.ID {
		t.Fatalf("the other workspace's task changed: events %d -> %d, assignee %+v", len(foreignEvents), len(foreignAfter), foreignStored.Assignee)
	}
	// The clear moves no order: states, queue clocks, and positions hold.
	if after := c.orderViews(t, orderIDs...); !slices.Equal(after, ordersBefore) {
		t.Fatalf("orders after the clear = %+v, want %+v", after, ordersBefore)
	}

	// A repeat adds no clear and no audit, and answers the same connection.
	repeated, err := trigger.respond(c.actorCtx, st, c.Workspace, target.ID)
	requireOK(t, err)
	storedAgain, err := st.GetCompanionConnection(c.Context, c.Workspace, target.ID)
	requireOK(t, err)
	requireTriggerResponse(t, "the repeated trigger", trigger, repeated, storedAgain, target.ID, c.Workspace, c.operator, name)
	for _, taskID := range cleared {
		c.requireNoTaskEvents(t, "a repeated trigger", taskID, eventsBefore[taskID]+1)
	}
	if audits := c.companionAuditsSince(t, target.ID, auditsBefore); len(audits) != 1 {
		t.Fatalf("a repeated trigger wrote Companion audits %v", companionAuditKinds(audits))
	}

	// The released orders are claimable as an unassigned task's are: by an
	// eligible member and by another eligible connection, never by the
	// connection that lost its claim.
	requireTriggerRefusal(t, "the connection's claim after the clear", func() error {
		_, err := ClaimWorkOrder(c.Context, st, queued[2].ID, c.companionClaim(target, ""))
		return err
	}(), trigger)
	memberClaimed, err := ClaimWorkOrder(c.Context, st, queued[0].ID, c.memberClaim(member))
	requireOK(t, err)
	if memberClaimed.State != core.WorkOrderClaimed || memberClaimed.CompanionID != "" {
		t.Fatalf("the member's claim = %+v", memberClaimed)
	}
	another := c.connection(t, "Cascade another")
	anotherClaimed, err := ClaimWorkOrder(c.Context, st, queued[1].ID, c.companionClaim(another, ""))
	requireOK(t, err)
	if anotherClaimed.CompanionID != another.ID {
		t.Fatalf("another connection's claim = %+v", anotherClaimed)
	}
}

// requireCascadeUntouched fails when any listed task changed its assignee or
// gained an event since before.
func (c cascadeFixture) requireCascadeUntouched(t *testing.T, what string, before map[string]int, assignees map[string]string) {
	t.Helper()
	for taskID, count := range before {
		c.requireNoTaskEvents(t, what, taskID, count)
		if got := c.assigneeID(t, taskID); got != assignees[taskID] {
			t.Fatalf("%s: task %s assignee %q, want %q", what, taskID, got, assignees[taskID])
		}
	}
}

// assignedTasks makes n orders on fresh running tasks assigned to
// connection and returns them with each task's event count and assignee.
func (c cascadeFixture) assignedTasks(t *testing.T, connection store.IssuedCompanionConnection, n int) ([]core.WorkOrder, map[string]int, map[string]string) {
	t.Helper()
	orders := make([]core.WorkOrder, 0, n)
	counts, assignees := map[string]int{}, map[string]string{}
	for range n {
		order := newAggregateOrder(t, c.Fixture)
		c.assign(t, order.TaskID, "", connection.ID)
		orders = append(orders, order)
		counts[order.TaskID] = len(c.events(t, order.TaskID))
		assignees[order.TaskID] = connection.ID
	}
	return orders, counts, assignees
}

// runCascadeKeepClaimWork proves that no update that keeps claim_work clears
// anything: a rename, other capabilities with claim_work, an omitted or
// explicit unchanged capability list, subscriptions, a webhook URL set and
// removed, and an update that changes nothing.
func runCascadeKeepClaimWork(t *testing.T, c cascadeFixture) {
	st := c.Backend
	connection := c.connection(t, "Keep claim_work")
	_, counts, assignees := c.assignedTasks(t, connection, 2)
	name := "Keep claim_work renamed"
	wider := []core.Capability{core.CapabilityClaimWork, core.CapabilityForumParticipate, core.CapabilityRequestChanges}
	same := []core.Capability{core.CapabilityClaimWork}
	subscriptions := []string{store.CompanionEventGateResolved}
	webhook, noWebhook := "https://hooks.example.test/keep", ""
	for _, u := range []struct {
		name   string
		update store.CompanionConnectionUpdate
	}{
		{"rename", store.CompanionConnectionUpdate{Name: &name}},
		{"other capabilities", store.CompanionConnectionUpdate{Capabilities: &wider}},
		{"explicit claim_work", store.CompanionConnectionUpdate{Capabilities: &same}},
		{"subscriptions with capabilities omitted", store.CompanionConnectionUpdate{SubscribedEventTypes: &subscriptions}},
		{"webhook set", store.CompanionConnectionUpdate{WebhookURL: &webhook}},
		{"webhook removed", store.CompanionConnectionUpdate{WebhookURL: &noWebhook}},
		{"no change", store.CompanionConnectionUpdate{}},
	} {
		_, err := st.UpdateCompanionConnection(c.actorCtx, c.Workspace, connection.ID, u.update)
		requireOK(t, err)
		c.requireCascadeUntouched(t, u.name, counts, assignees)
	}
}

// runCascadeStageLoss proves that a narrower or empty stage allowlist keeps
// the assignment: the connection is refused at the excluded stage, and the
// task stays reserved to it.
func runCascadeStageLoss(t *testing.T, c cascadeFixture) {
	st := c.Backend
	connection := c.connection(t, "Stage loss")
	orders, counts, assignees := c.assignedTasks(t, connection, 1)
	for _, stages := range [][]string{{"review"}, {}} {
		_, err := st.UpdateCompanionConnection(c.actorCtx, c.Workspace, connection.ID, store.CompanionConnectionUpdate{AllowedStages: &stages})
		requireOK(t, err)
		c.requireCascadeUntouched(t, fmt.Sprintf("allowed stages %v", stages), counts, assignees)
		_, err = ClaimWorkOrder(c.Context, st, orders[0].ID, c.companionClaim(connection, ""))
		c.requireClaimRefused(t, fmt.Sprintf("a claim outside allowed stages %v", stages), err)
		c.requireCascadeUntouched(t, fmt.Sprintf("a refused claim under %v", stages), counts, assignees)
	}
}

// ownedConnection creates an operator who owns a new connection.
func (c cascadeFixture) ownedConnection(t *testing.T, name string) (string, store.IssuedCompanionConnection) {
	t.Helper()
	owner := c.member(t, c.Workspace, strings.ToLower(strings.ReplaceAll(name, " ", "-")), core.WorkspaceRoleOperator)
	connection, err := c.Backend.CreateCompanionConnection(c.as(owner), c.Workspace, store.CompanionConnectionInput{Name: name, OwnerUserID: owner, Capabilities: cascadeClaimWork, AllowedStages: []string{"implement"}})
	requireOK(t, err)
	return owner, connection
}

// requireOwnerLapse proves that a connection whose owner lapsed is refused
// on its token and its claim, and keeps its assignments.
func (c cascadeFixture) requireOwnerLapse(t *testing.T, what string, connection store.IssuedCompanionConnection, order core.WorkOrder, counts map[string]int, assignees map[string]string) {
	t.Helper()
	if _, err := c.Backend.VerifyCompanionToken(c.Context, connection.BearerToken); !errors.Is(err, store.ErrCompanionUnauthorized) {
		t.Fatalf("%s: token err=%v, want ErrCompanionUnauthorized", what, err)
	}
	_, err := ClaimWorkOrder(c.Context, c.Backend, order.ID, c.companionClaim(connection, ""))
	c.requireClaimRefused(t, what+": a claim", err)
	c.requireCascadeUntouched(t, what, counts, assignees)
}

func runCascadeOwnerDeactivated(t *testing.T, c cascadeFixture) {
	owner, connection := c.ownedConnection(t, "Owner deactivated")
	orders, counts, assignees := c.assignedTasks(t, connection, 2)
	deactivateUser(t, c.Fixture, c.Context, owner)
	c.requireOwnerLapse(t, "a deactivated owner", connection, orders[0], counts, assignees)
}

func runCascadeOwnerDemoted(t *testing.T, c cascadeFixture) {
	owner, connection := c.ownedConnection(t, "Owner demoted")
	orders, counts, assignees := c.assignedTasks(t, connection, 2)
	email := c.email(t, owner)
	for _, role := range []core.WorkspaceRole{core.WorkspaceRoleMaintainer, core.WorkspaceRoleViewer} {
		c.grant(t, c.Workspace, owner, email, role)
		c.requireOwnerLapse(t, "an owner demoted to "+string(role), connection, orders[0], counts, assignees)
	}
	c.grant(t, c.Workspace, owner, email, core.WorkspaceRoleOperator)
	if _, err := c.Backend.VerifyCompanionToken(c.Context, connection.BearerToken); err != nil {
		t.Fatalf("the token after the owner's role was restored: %v", err)
	}
	c.requireCascadeUntouched(t, "a restored owner", counts, assignees)
}

func runCascadeOwnerRemoved(t *testing.T, c cascadeFixture) {
	st := c.Backend
	owner, connection := c.ownedConnection(t, "Owner removed")
	orders, counts, assignees := c.assignedTasks(t, connection, 2)
	// The owner's own member assignment is cleared by the member cascade,
	// which this task leaves as it is.
	ownerOrder := newAggregateOrder(t, c.Fixture)
	c.assign(t, ownerOrder.TaskID, owner, "")
	requireOK(t, st.RevokeWorkspaceRole(store.WithWorkspace(c.ctx, c.Workspace), owner, c.Workspace))
	c.requireOwnerLapse(t, "a removed owner", connection, orders[0], counts, assignees)
	memberClears := c.clearsOf(t, ownerOrder.TaskID)
	if len(memberClears) != 1 {
		t.Fatalf("the owner's member assignment clears = %d, want 1", len(memberClears))
	}
	var payload map[string]any
	requireOK(t, json.Unmarshal(memberClears[0].Payload, &payload))
	if len(payload) != 2 || payload["revoked_user_id"] != owner || payload["assignee_user_id"] != "" {
		t.Fatalf("the member cascade payload changed: %v", payload)
	}
	c.grant(t, c.Workspace, owner, c.email(t, owner), core.WorkspaceRoleOperator)
	if _, err := st.VerifyCompanionToken(c.Context, connection.BearerToken); err != nil {
		t.Fatalf("the token after the owner was restored: %v", err)
	}
	claimed, err := ClaimWorkOrder(c.Context, st, orders[0].ID, c.companionClaim(connection, ""))
	requireOK(t, err)
	if claimed.CompanionID != connection.ID {
		t.Fatalf("the claim after the owner was restored = %+v", claimed)
	}
	if got := c.assigneeID(t, orders[1].TaskID); got != connection.ID {
		t.Fatalf("the restored connection's second task assignee = %q", got)
	}
}

func runCascadeOwnerChanged(t *testing.T, c cascadeFixture) {
	st := c.Backend
	connection := c.connection(t, "Owner changed")
	orders, counts, assignees := c.assignedTasks(t, connection, 2)
	newOwner := c.actor
	_, err := st.UpdateCompanionConnection(c.actorCtx, c.Workspace, connection.ID, store.CompanionConnectionUpdate{OwnerUserID: &newOwner})
	requireOK(t, err)
	c.requireCascadeUntouched(t, "an owner transfer", counts, assignees)
	_, err = ClaimWorkOrder(c.Context, st, orders[0].ID, c.companionClaim(connection, ""))
	c.requireClaimRefused(t, "a claim under the old owner", err)
	moved := connection
	moved.OwnerUserID = newOwner
	claimed, err := ClaimWorkOrder(c.Context, st, orders[0].ID, c.companionClaim(moved, ""))
	requireOK(t, err)
	if claimed.OwnerUserID != newOwner {
		t.Fatalf("the claim under the new owner = %+v", claimed)
	}
}

func runCascadeRotateToken(t *testing.T, c cascadeFixture) {
	st := c.Backend
	connection := c.connection(t, "Rotate token")
	_, counts, assignees := c.assignedTasks(t, connection, 2)
	rotated, err := st.RotateCompanionToken(c.actorCtx, c.Workspace, connection.ID)
	requireOK(t, err)
	if _, err := st.VerifyCompanionToken(c.Context, connection.BearerToken); !errors.Is(err, store.ErrCompanionUnauthorized) {
		t.Fatalf("the old token err=%v", err)
	}
	if _, err := st.VerifyCompanionToken(c.Context, rotated.BearerToken); err != nil {
		t.Fatalf("the new token: %v", err)
	}
	c.requireCascadeUntouched(t, "a token rotation", counts, assignees)
}

func runCascadeHandleRemoved(t *testing.T, c cascadeFixture) {
	st := c.Backend
	connection := c.connection(t, "Handle removed")
	orders, counts, assignees := c.assignedTasks(t, connection, 2)
	_, err := st.ReplaceCompanionRoster(c.ctx, c.Workspace, connection.ID, []store.CompanionAgentInput{companionAgent("cascade-bot")})
	requireOK(t, err)
	_, err = st.ReplaceCompanionRoster(c.ctx, c.Workspace, connection.ID, []store.CompanionAgentInput{companionAgent("cascade-other")})
	requireOK(t, err)
	_, err = ClaimWorkOrder(c.Context, st, orders[0].ID, c.companionClaim(connection, "cascade-bot"))
	c.requireClaimRefused(t, "a claim under a removed handle", err)
	stored, err := st.GetCompanionConnection(c.Context, c.Workspace, connection.ID)
	requireOK(t, err)
	if !stored.Active() {
		t.Fatal("a roster replacement revoked the connection")
	}
	c.requireCascadeUntouched(t, "a roster replacement", counts, assignees)
	claimed, err := ClaimWorkOrder(c.Context, st, orders[0].ID, c.companionClaim(connection, "cascade-other"))
	requireOK(t, err)
	if claimed.AgentHandle != "cascade-other" {
		t.Fatalf("the claim under the kept handle = %+v", claimed)
	}
}

func runCascadeNonClaimWrites(t *testing.T, c cascadeFixture) {
	st := c.Backend
	connection := c.create(t, "Non-claim writes", store.CompanionConnectionInput{Capabilities: cascadeClaimWork, AllowedStages: []string{"implement"}, WebhookURL: "https://hooks.example.test/cascade", SubscribedEventTypes: []string{store.CompanionEventGateResolved}})
	_, counts, assignees := c.assignedTasks(t, connection, 2)
	_, err := st.RotateCompanionWebhookSecret(c.actorCtx, c.Workspace, connection.ID)
	requireOK(t, err)
	c.requireCascadeUntouched(t, "a webhook secret rotation", counts, assignees)
	requireOK(t, st.RecordCompanionWebhookDelivery(c.Context, c.Workspace, connection.ID, store.CompanionDeliveryStatus{HTTPStatus: 503, ErrorClass: "http_status", At: time.Now().UTC(), DeliveryID: "dlv_cascade"}))
	c.requireCascadeUntouched(t, "a delivery status", counts, assignees)
	_, err = st.AppendCompanionEvent(c.ctx, c.Workspace, store.CompanionEventInput{EventType: store.CompanionEventGateResolved, Payload: store.CompanionEventPayload{TaskID: "task-cascade"}})
	requireOK(t, err)
	c.requireCascadeUntouched(t, "a feed append", counts, assignees)
}

// runCascadeNoLoss proves that creating a connection, giving one claim_work,
// and an update of a connection that stays without claim_work touch no
// other connection's assignments.
func runCascadeNoLoss(t *testing.T, c cascadeFixture) {
	st := c.Backend
	connection := c.connection(t, "No loss holder")
	_, counts, assignees := c.assignedTasks(t, connection, 2)
	c.connection(t, "No loss created")
	c.requireCascadeUntouched(t, "a new connection", counts, assignees)
	gainer := c.create(t, "No loss gainer", store.CompanionConnectionInput{Capabilities: []core.Capability{core.CapabilityForumParticipate}})
	gained := []core.Capability{core.CapabilityClaimWork, core.CapabilityForumParticipate}
	_, err := st.UpdateCompanionConnection(c.actorCtx, c.Workspace, gainer.ID, store.CompanionConnectionUpdate{Capabilities: &gained})
	requireOK(t, err)
	c.requireCascadeUntouched(t, "a gained claim_work", counts, assignees)
	without := c.create(t, "No loss without", store.CompanionConnectionInput{Capabilities: []core.Capability{core.CapabilityForumParticipate}})
	still := []core.Capability{core.CapabilityForumParticipate, core.CapabilityRequestChanges}
	_, err = st.UpdateCompanionConnection(c.actorCtx, c.Workspace, without.ID, store.CompanionConnectionUpdate{Capabilities: &still})
	requireOK(t, err)
	c.requireCascadeUntouched(t, "a connection that stays without claim_work", counts, assignees)
}

// runCascadeRepeatAndRefusal proves that a refused update, a name conflict
// that would also remove claim_work, and an invalid owner roll back with no
// clear, that a repeated revoke adds nothing, and that a revoked connection
// takes no update.
func runCascadeRepeatAndRefusal(t *testing.T, c cascadeFixture) {
	st := c.Backend
	connection := c.connection(t, "Repeat target")
	c.connection(t, "Repeat taken")
	_, counts, assignees := c.assignedTasks(t, connection, 2)
	auditsBefore := len(c.audits(t, connection.ID))
	forumOnly := []core.Capability{core.CapabilityForumParticipate}
	invalid := []core.Capability{core.CapabilityForumParticipate, core.CapabilityManageWorkspace}
	taken := "Repeat taken"
	viewer := c.member(t, c.Workspace, "repeat-viewer", core.WorkspaceRoleViewer)
	for _, r := range []struct {
		name   string
		update store.CompanionConnectionUpdate
		want   error
	}{
		{"an inadmissible capability", store.CompanionConnectionUpdate{Capabilities: &invalid}, store.ErrCompanionValidation},
		{"a name conflict", store.CompanionConnectionUpdate{Name: &taken, Capabilities: &forumOnly}, store.ErrCompanionNameConflict},
		{"an owner who is not an operator", store.CompanionConnectionUpdate{OwnerUserID: &viewer, Capabilities: &forumOnly}, store.ErrCompanionValidation},
	} {
		_, err := st.UpdateCompanionConnection(c.actorCtx, c.Workspace, connection.ID, r.update)
		if !errors.Is(err, r.want) {
			t.Fatalf("%s: err=%v, want %v", r.name, err, r.want)
		}
		c.requireCascadeUntouched(t, r.name, counts, assignees)
		if audits := c.companionAuditsSince(t, connection.ID, auditsBefore); len(audits) != 0 {
			t.Fatalf("%s wrote Companion audits %v", r.name, companionAuditKinds(audits))
		}
		stored, err := st.GetCompanionConnection(c.Context, c.Workspace, connection.ID)
		requireOK(t, err)
		if !slices.Contains(stored.Capabilities, core.CapabilityClaimWork) || stored.Name != "Repeat target" {
			t.Fatalf("%s changed the connection: %+v", r.name, stored)
		}
	}
	_, err := st.RevokeCompanionConnection(c.actorCtx, c.Workspace, connection.ID)
	requireOK(t, err)
	after := map[string]int{}
	for taskID, count := range counts {
		clears := c.clearsOf(t, taskID)
		if len(clears) != 1 {
			t.Fatalf("task %s clears after the revoke = %d", taskID, len(clears))
		}
		requireCascadeClear(t, "the revoke", clears[0], connection.ID, "Repeat target", c.actor)
		after[taskID] = count + 1
	}
	unassigned := map[string]string{}
	for taskID := range counts {
		unassigned[taskID] = ""
	}
	_, err = st.RevokeCompanionConnection(c.actorCtx, c.Workspace, connection.ID)
	requireOK(t, err)
	c.requireCascadeUntouched(t, "a repeated revoke", after, unassigned)
	_, err = st.UpdateCompanionConnection(c.actorCtx, c.Workspace, connection.ID, store.CompanionConnectionUpdate{Capabilities: &forumOnly})
	if !errors.Is(err, store.ErrCompanionValidation) {
		t.Fatalf("an update of a revoked connection err=%v", err)
	}
	c.requireCascadeUntouched(t, "an update of a revoked connection", after, unassigned)
	if audits := c.companionAuditsSince(t, connection.ID, auditsBefore); len(audits) != 1 || audits[0].Kind != store.CompanionRevokedEvent {
		t.Fatalf("Companion audits after the revokes = %v", companionAuditKinds(audits))
	}
}

// Controlled races. Each case runs on a fresh fixture under a 30-second
// deadline that bounds every wait. Order comes only from the cascade's own
// test points, an entry signal of the other act's store command, and the
// task's event sequence; no case infers order from elapsed time.

const cascadeRaceDeadline = 30 * time.Second

// cascadeProbe records the cascade test points of one trigger, runs actions
// at them, and parks the trigger at the first occurrence of chosen points.
type cascadeProbe struct {
	mu      sync.Mutex
	stages  []string
	gates   map[string]*cascadeGate
	actions map[string]func() error
}

type cascadeGate struct {
	park        bool
	reached     chan struct{}
	release     chan struct{}
	once        sync.Once
	releaseOnce sync.Once
}

func newCascadeProbe() *cascadeProbe {
	return &cascadeProbe{gates: map[string]*cascadeGate{}, actions: map[string]func() error{}}
}

// park parks the trigger at the first occurrence of stage until open.
func (p *cascadeProbe) park(stage string) *cascadeGate {
	gate := &cascadeGate{park: true, reached: make(chan struct{}), release: make(chan struct{})}
	p.gates[stage] = gate
	return gate
}

// signal reports the first occurrence of stage without parking.
func (p *cascadeProbe) signal(stage string) *cascadeGate {
	gate := &cascadeGate{reached: make(chan struct{}), release: make(chan struct{})}
	p.gates[stage] = gate
	return gate
}

// on runs fn at every occurrence of stage, on the trigger's goroutine.
func (p *cascadeProbe) on(stage string, fn func() error) { p.actions[stage] = fn }

func (g *cascadeGate) open() { g.releaseOnce.Do(func() { close(g.release) }) }

func (p *cascadeProbe) hook(ctx context.Context) func(string) error {
	return func(stage string) error {
		switch stage {
		case store.CompanionHookCascadeDiscovered, store.CompanionHookCascadeCandidatesLocked, store.CompanionHookCascadeRestart, store.CompanionHookCascadeLocked:
		default:
			return nil
		}
		p.mu.Lock()
		p.stages = append(p.stages, stage)
		gate, action := p.gates[stage], p.actions[stage]
		p.mu.Unlock()
		if action != nil {
			if err := action(); err != nil {
				return err
			}
		}
		if gate != nil {
			first := false
			gate.once.Do(func() {
				first = true
				close(gate.reached)
			})
			if first && gate.park {
				select {
				case <-gate.release:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
		}
		return nil
	}
}

func (p *cascadeProbe) sequence() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.stages...)
}

// cascadeSequence is the test point sequence of attempts that each end in
// "restart" or "locked". A SQL backend runs the candidate lock point; the
// memory store has no candidate locks and never restarts.
func cascadeSequence(sql bool, outcomes ...string) []string {
	var out []string
	for _, outcome := range outcomes {
		out = append(out, store.CompanionHookCascadeDiscovered)
		if sql {
			out = append(out, store.CompanionHookCascadeCandidatesLocked)
		}
		if outcome == "restart" {
			out = append(out, store.CompanionHookCascadeRestart)
		} else {
			out = append(out, store.CompanionHookCascadeLocked)
		}
	}
	return out
}

func requireCascadeSequence(t *testing.T, probe *cascadeProbe, want []string) {
	t.Helper()
	if got := probe.sequence(); !slices.Equal(got, want) {
		t.Fatalf("cascade test points = %v, want %v", got, want)
	}
}

// sqlCascade reports whether the fixture's backend runs the SQL cascade
// protocol, read from the test points of one revoke of an unassigned
// connection.
func (c cascadeFixture) sqlCascade(t *testing.T) bool {
	t.Helper()
	probe := newCascadeProbe()
	connection := c.connection(t, "Cascade protocol probe")
	_, err := c.Backend.RevokeCompanionConnection(store.WithCompanionClaimTestHook(c.actorCtx, probe.hook(c.actorCtx)), c.Workspace, connection.ID)
	requireOK(t, err)
	switch got := probe.sequence(); {
	case slices.Equal(got, cascadeSequence(true, "locked")):
		return true
	case slices.Equal(got, cascadeSequence(false, "locked")):
		return false
	default:
		t.Fatalf("a revoke ran cascade test points %v", got)
	}
	return false
}

// startTrigger runs trigger on its own goroutine with the probe installed.
func (c cascadeFixture) startTrigger(ctx context.Context, trigger cascadeTrigger, probe *cascadeProbe, companionID string) <-chan error {
	done := make(chan error, 1)
	hooked := store.WithCompanionClaimTestHook(ctx, probe.hook(ctx))
	go func() { done <- trigger.run(hooked, c.Backend, c.Workspace, companionID) }()
	return done
}

// waitCascade waits for reached, failing when early delivers first or the
// deadline passes.
func waitCascade[T any](t *testing.T, ctx context.Context, what string, reached <-chan struct{}, early <-chan T) {
	t.Helper()
	select {
	case <-reached:
	case result := <-early:
		t.Fatalf("%s: the act finished first with %v", what, result)
	case <-ctx.Done():
		t.Fatalf("%s: %v", what, ctx.Err())
	}
}

// joinCascade waits for one result within the deadline.
func joinCascade[T any](t *testing.T, ctx context.Context, what string, done <-chan T) T {
	t.Helper()
	select {
	case result := <-done:
		return result
	case <-ctx.Done():
		t.Fatalf("%s did not finish: %v", what, ctx.Err())
	}
	var zero T
	return zero
}

// cascadeEntryBackend forwards to a backend and signals entry to the
// store command of the act under test before it delegates, so a test knows
// that the act entered its store command after the trigger parked.
type cascadeEntryBackend struct {
	store.Backend
	entered chan struct{}
	once    sync.Once
}

func newCascadeEntryBackend(backend store.Backend) *cascadeEntryBackend {
	return &cascadeEntryBackend{Backend: backend, entered: make(chan struct{})}
}

func (b *cascadeEntryBackend) signal() { b.once.Do(func() { close(b.entered) }) }

func (b *cascadeEntryBackend) SetTaskAssigneeCommand(ctx context.Context, lease taskops.TaskLease, id, assigneeUserID, assigneeCompanionID string) (core.Task, error) {
	b.signal()
	return b.Backend.SetTaskAssigneeCommand(ctx, lease, id, assigneeUserID, assigneeCompanionID)
}

func (b *cascadeEntryBackend) ClaimWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, id string, claim core.WorkOrderClaim) (core.WorkOrder, error) {
	b.signal()
	return b.Backend.ClaimWorkOrderCommand(ctx, lease, id, claim)
}

func (b *cascadeEntryBackend) RenewWorkerClaimCommand(ctx context.Context, lease taskops.TaskLease, id string, claim core.WorkOrderClaimIdentity, duration time.Duration) (core.WorkOrder, error) {
	b.signal()
	return b.Backend.RenewWorkerClaimCommand(ctx, lease, id, claim, duration)
}

// cascadeRace is one race case's fixture and bounded contexts: trigger
// carries the acting operator, other the fixture operator who assigns, and
// claimer the fixture context that claims and renews, as an agent session's
// store calls do.
type cascadeRace struct {
	cascadeFixture
	sql     bool
	trigger context.Context
	other   context.Context
	claimer context.Context
}

func newCascadeRace(t *testing.T, factory Factory) cascadeRace {
	t.Helper()
	c := newCascadeFixture(t, factory)
	sql := c.sqlCascade(t)
	trigger, cancelTrigger := context.WithTimeout(c.actorCtx, cascadeRaceDeadline)
	t.Cleanup(cancelTrigger)
	other, cancelOther := context.WithTimeout(c.ctx, cascadeRaceDeadline)
	t.Cleanup(cancelOther)
	claimer, cancelClaimer := context.WithTimeout(c.Context, cascadeRaceDeadline)
	t.Cleanup(cancelClaimer)
	return cascadeRace{cascadeFixture: c, sql: sql, trigger: trigger, other: other, claimer: claimer}
}

// assigneeEvents returns the task.assignee.* events of taskID in order.
func (c cascadeFixture) assigneeEvents(t *testing.T, taskID string) []core.Event {
	t.Helper()
	var out []core.Event
	for _, event := range c.events(t, taskID) {
		if strings.HasPrefix(event.Kind, "task.assignee.") {
			out = append(out, event)
		}
	}
	return out
}

func setTo(companionID string) func(core.Event) bool {
	return func(event core.Event) bool {
		var payload map[string]any
		return json.Unmarshal(event.Payload, &payload) == nil && payload["assignee_companion_id"] == companionID
	}
}

func claimedBy(order core.WorkOrder) func(core.Event) bool {
	return func(event core.Event) bool { return event.JobID == order.JobID }
}

// runCascadeRevokeVsAssignment races each trigger against an initial
// assignment to the connection and against a replacement of the connection
// by another eligible connection, in both orders, plus a trigger whose every
// SQL attempt meets a new match, repeated simultaneous starts, and serial
// controls.
func runCascadeRevokeVsAssignment(t *testing.T, factory Factory) {
	for _, trigger := range cascadeTriggers {
		t.Run(trigger.name+"/InitialAssignmentFirst", func(t *testing.T) {
			// The assignment commits while the trigger is parked after an
			// empty discovery. A SQL trigger sees the new match under its
			// locks, rolls back, and discovers again before its one clear.
			r := newCascadeRace(t, factory)
			a := r.connection(t, "Race A")
			order := newAggregateOrder(t, r.Fixture)
			probe := newCascadeProbe()
			gate := probe.park(store.CompanionHookCascadeDiscovered)
			defer gate.open()
			done := r.startTrigger(r.trigger, trigger, probe, a.ID)
			waitCascade(t, r.trigger, "the trigger's discovery", gate.reached, done)
			_, err := r.plane.SetAssignee(r.other, order.TaskID, "", a.ID)
			requireOK(t, err)
			if eventIndex(r.events(t, order.TaskID), "task.assignee.set", setTo(a.ID)) < 0 {
				t.Fatal("the assignment committed no set event")
			}
			gate.open()
			requireOK(t, joinCascade(t, r.trigger, "the trigger", done))
			events := r.assigneeEvents(t, order.TaskID)
			if len(events) != 2 || events[0].Kind != "task.assignee.set" {
				t.Fatalf("assignee events = %v, want the set then one clear", eventKinds(events))
			}
			requireCascadeClear(t, "the clear after the assignment", events[1], a.ID, "Race A", r.actor)
			if got := r.assigneeID(t, order.TaskID); got != "" {
				t.Fatalf("the task stays assigned to %q", got)
			}
			if r.sql {
				requireCascadeSequence(t, probe, cascadeSequence(true, "restart", "locked"))
			} else {
				requireCascadeSequence(t, probe, cascadeSequence(false, "locked"))
			}
		})

		t.Run(trigger.name+"/InitialAssignmentSecond", func(t *testing.T) {
			// The assignment enters its store command while the trigger
			// holds every lock, and meets the committed trigger.
			r := newCascadeRace(t, factory)
			a := r.connection(t, "Race A")
			order := newAggregateOrder(t, r.Fixture)
			probe := newCascadeProbe()
			gate := probe.park(store.CompanionHookCascadeLocked)
			defer gate.open()
			done := r.startTrigger(r.trigger, trigger, probe, a.ID)
			waitCascade(t, r.trigger, "the trigger's locks", gate.reached, done)
			entry := newCascadeEntryBackend(r.Backend)
			assigned := make(chan error, 1)
			go func() {
				_, err := taskops.New(entry).SetAssignee(r.other, order.TaskID, "", a.ID)
				assigned <- err
			}()
			waitCascade(t, r.other, "the assignment's entry", entry.entered, assigned)
			gate.open()
			requireOK(t, joinCascade(t, r.trigger, "the trigger", done))
			if err := joinCascade(t, r.other, "the assignment", assigned); !errors.Is(err, trigger.assignRefusal) {
				t.Fatalf("the assignment after the trigger err=%v, want %v", err, trigger.assignRefusal)
			}
			if events := r.assigneeEvents(t, order.TaskID); len(events) != 0 {
				t.Fatalf("a refused assignment wrote %v", eventKinds(events))
			}
			if got := r.assigneeID(t, order.TaskID); got != "" {
				t.Fatalf("the task is assigned to %q", got)
			}
			requireCascadeSequence(t, probe, cascadeSequence(r.sql, "locked"))
		})

		t.Run(trigger.name+"/ReplacementFirst", func(t *testing.T) {
			// A reassignment to B commits while the trigger is parked after
			// it discovered the task: the trigger clears nothing, and B
			// keeps the task.
			r := newCascadeRace(t, factory)
			a, b := r.connection(t, "Race A"), r.connection(t, "Race B")
			order := newAggregateOrder(t, r.Fixture)
			r.assign(t, order.TaskID, "", a.ID)
			probe := newCascadeProbe()
			gate := probe.park(store.CompanionHookCascadeDiscovered)
			defer gate.open()
			done := r.startTrigger(r.trigger, trigger, probe, a.ID)
			waitCascade(t, r.trigger, "the trigger's discovery", gate.reached, done)
			_, err := r.plane.SetAssignee(r.other, order.TaskID, "", b.ID)
			requireOK(t, err)
			if eventIndex(r.events(t, order.TaskID), "task.assignee.set", setTo(b.ID)) < 0 {
				t.Fatal("the replacement committed no set event")
			}
			gate.open()
			requireOK(t, joinCascade(t, r.trigger, "the trigger", done))
			if clears := r.clearsOf(t, order.TaskID); len(clears) != 0 {
				t.Fatalf("the trigger cleared the replaced task: %d clears", len(clears))
			}
			if got := r.assigneeID(t, order.TaskID); got != b.ID {
				t.Fatalf("the task assignee %q, want B %s", got, b.ID)
			}
			requireCascadeSequence(t, probe, cascadeSequence(r.sql, "locked"))
		})

		t.Run(trigger.name+"/ReplacementSecond", func(t *testing.T) {
			// The reassignment to B enters while the trigger holds the
			// task's locks: one clear of A comes first, then the set to B.
			r := newCascadeRace(t, factory)
			a, b := r.connection(t, "Race A"), r.connection(t, "Race B")
			order := newAggregateOrder(t, r.Fixture)
			r.assign(t, order.TaskID, "", a.ID)
			probe := newCascadeProbe()
			gate := probe.park(store.CompanionHookCascadeLocked)
			defer gate.open()
			done := r.startTrigger(r.trigger, trigger, probe, a.ID)
			waitCascade(t, r.trigger, "the trigger's locks", gate.reached, done)
			entry := newCascadeEntryBackend(r.Backend)
			assigned := make(chan error, 1)
			go func() {
				_, err := taskops.New(entry).SetAssignee(r.other, order.TaskID, "", b.ID)
				assigned <- err
			}()
			waitCascade(t, r.other, "the replacement's entry", entry.entered, assigned)
			gate.open()
			requireOK(t, joinCascade(t, r.trigger, "the trigger", done))
			requireOK(t, joinCascade(t, r.other, "the replacement", assigned))
			events := r.assigneeEvents(t, order.TaskID)
			clearAt := eventIndex(events, store.TaskAssigneeClearedEvent, nil)
			setBAt := eventIndex(events, "task.assignee.set", setTo(b.ID))
			if len(r.clearsOf(t, order.TaskID)) != 1 || clearAt < 0 || setBAt < 0 || clearAt > setBAt {
				t.Fatalf("assignee events = %v, want one clear of A before the set to B", eventKinds(events))
			}
			requireCascadeClear(t, "the clear before the replacement", events[clearAt], a.ID, "Race A", r.actor)
			if got := r.assigneeID(t, order.TaskID); got != b.ID {
				t.Fatalf("the task assignee %q, want B %s", got, b.ID)
			}
			requireCascadeSequence(t, probe, cascadeSequence(r.sql, "locked"))
		})

		t.Run(trigger.name+"/GrowthEveryAttempt", func(t *testing.T) {
			// A new match commits at every discovery. A SQL trigger rolls
			// back all three attempts and returns ErrRetryable with no
			// effect; the memory store takes its mutex after the one
			// assignment and clears it.
			r := newCascadeRace(t, factory)
			a := r.connection(t, "Race A")
			grow := []core.WorkOrder{newAggregateOrder(t, r.Fixture), newAggregateOrder(t, r.Fixture), newAggregateOrder(t, r.Fixture)}
			auditsBefore := len(r.audits(t, a.ID))
			next := 0
			probe := newCascadeProbe()
			probe.on(store.CompanionHookCascadeDiscovered, func() error {
				if next >= len(grow) {
					return fmt.Errorf("discovery ran %d times", next+1)
				}
				order := grow[next]
				next++
				_, err := r.plane.SetAssignee(r.other, order.TaskID, "", a.ID)
				return err
			})
			err := joinCascade(t, r.trigger, "the trigger", r.startTrigger(r.trigger, trigger, probe, a.ID))
			if !r.sql {
				requireOK(t, err)
				requireCascadeSequence(t, probe, cascadeSequence(false, "locked"))
				if clears := r.clearsOf(t, grow[0].TaskID); len(clears) != 1 {
					t.Fatalf("the memory trigger cleared the assignment %d times", len(clears))
				}
				return
			}
			if !errors.Is(err, store.ErrRetryable) {
				t.Fatalf("a trigger whose every attempt grew err=%v, want ErrRetryable", err)
			}
			requireCascadeSequence(t, probe, cascadeSequence(true, "restart", "restart", "restart"))
			for _, order := range grow {
				if got := r.assigneeID(t, order.TaskID); got != a.ID {
					t.Fatalf("task %s assignee %q after a rolled-back trigger", order.TaskID, got)
				}
				if clears := r.clearsOf(t, order.TaskID); len(clears) != 0 {
					t.Fatalf("a rolled-back trigger cleared task %s", order.TaskID)
				}
			}
			stored, err := r.Backend.GetCompanionConnection(r.Context, r.Workspace, a.ID)
			requireOK(t, err)
			if !stored.Active() || !slices.Contains(stored.Capabilities, core.CapabilityClaimWork) {
				t.Fatalf("a rolled-back trigger changed the connection: %+v", stored)
			}
			if _, err := r.Backend.VerifyCompanionToken(r.Context, a.BearerToken); err != nil {
				t.Fatalf("the token after a rolled-back trigger: %v", err)
			}
			if audits := r.companionAuditsSince(t, a.ID, auditsBefore); len(audits) != 0 {
				t.Fatalf("a rolled-back trigger wrote Companion audits %v", companionAuditKinds(audits))
			}
		})

		t.Run(trigger.name+"/Simultaneous", func(t *testing.T) {
			// Repeated simultaneous starts of a trigger, an initial
			// assignment, and a replacement. Each ends within the deadline
			// with an allowed answer, and no task stays assigned to the
			// connection.
			r := newCascadeRace(t, factory)
			b := r.connection(t, "Race B")
			for attempt := range 4 {
				a := r.connection(t, fmt.Sprintf("Race A %d", attempt))
				initial := newAggregateOrder(t, r.Fixture)
				replaced := newAggregateOrder(t, r.Fixture)
				r.assign(t, replaced.TaskID, "", a.ID)
				start := make(chan struct{})
				triggered, initialDone, replacedDone := make(chan error, 1), make(chan error, 1), make(chan error, 1)
				go func() {
					<-start
					triggered <- trigger.run(r.trigger, r.Backend, r.Workspace, a.ID)
				}()
				go func() {
					<-start
					_, err := r.plane.SetAssignee(r.other, initial.TaskID, "", a.ID)
					initialDone <- err
				}()
				go func() {
					<-start
					_, err := r.plane.SetAssignee(r.other, replaced.TaskID, "", b.ID)
					replacedDone <- err
				}()
				close(start)
				requireOK(t, joinCascade(t, r.trigger, "the trigger", triggered))
				initialErr := joinCascade(t, r.other, "the initial assignment", initialDone)
				requireOK(t, joinCascade(t, r.other, "the replacement", replacedDone))
				events := r.assigneeEvents(t, initial.TaskID)
				switch {
				case initialErr == nil:
					if len(events) != 2 || events[0].Kind != "task.assignee.set" {
						t.Fatalf("attempt %d: an accepted initial assignment has events %v, want the set then one clear", attempt, eventKinds(events))
					}
					requireCascadeClear(t, "the clear after the assignment", events[1], a.ID, a.Name, r.actor)
				case errors.Is(initialErr, trigger.assignRefusal):
					if len(events) != 0 {
						t.Fatalf("attempt %d: a refused initial assignment wrote %v", attempt, eventKinds(events))
					}
				default:
					t.Fatalf("attempt %d: the initial assignment err=%v", attempt, initialErr)
				}
				replacedEvents := r.assigneeEvents(t, replaced.TaskID)
				clears := r.clearsOf(t, replaced.TaskID)
				if len(clears) > 1 {
					t.Fatalf("attempt %d: the replaced task was cleared %d times", attempt, len(clears))
				}
				if len(clears) == 1 && eventIndex(replacedEvents, store.TaskAssigneeClearedEvent, nil) > eventIndex(replacedEvents, "task.assignee.set", setTo(b.ID)) {
					t.Fatalf("attempt %d: the clear of A came after the set to B: %v", attempt, eventKinds(replacedEvents))
				}
				for taskID, want := range map[string]string{initial.TaskID: "", replaced.TaskID: b.ID} {
					if got := r.assigneeID(t, taskID); got != want {
						t.Fatalf("attempt %d: task %s assignee %q, want %q", attempt, taskID, got, want)
					}
				}
			}
		})

		t.Run(trigger.name+"/Serial", func(t *testing.T) {
			// Serial controls: an assignment after the trigger is refused,
			// and one before it is cleared once.
			r := newCascadeRace(t, factory)
			a := r.connection(t, "Race A")
			before := newAggregateOrder(t, r.Fixture)
			after := newAggregateOrder(t, r.Fixture)
			r.assign(t, before.TaskID, "", a.ID)
			requireOK(t, trigger.run(r.trigger, r.Backend, r.Workspace, a.ID))
			if _, err := r.plane.SetAssignee(r.other, after.TaskID, "", a.ID); !errors.Is(err, trigger.assignRefusal) {
				t.Fatalf("an assignment after the trigger err=%v, want %v", err, trigger.assignRefusal)
			}
			clears := r.clearsOf(t, before.TaskID)
			if len(clears) != 1 {
				t.Fatalf("the earlier assignment was cleared %d times", len(clears))
			}
			requireCascadeClear(t, "the serial clear", clears[0], a.ID, "Race A", r.actor)
			if events := r.assigneeEvents(t, after.TaskID); len(events) != 0 {
				t.Fatalf("the refused assignment wrote %v", eventKinds(events))
			}
		})
	}
}

// runCascadeRevokeVsClaim races each trigger against the connection's own
// claim at a stage it allows, against a member's claim at a stage outside
// the connection's allowlist, and against the connection's renewal, in both
// orders, plus a claim that holds its locks when the trigger starts,
// repeated simultaneous starts, and serial controls. Each claimed task is
// queued, so the claim moves it to running and writes its row.
func runCascadeRevokeVsClaim(t *testing.T, factory Factory) {
	for _, trigger := range cascadeTriggers {
		t.Run(trigger.name+"/CompanionClaimFirst", func(t *testing.T) {
			r := newCascadeRace(t, factory)
			a := r.connection(t, "Race A")
			order := r.queuedOrder(t, core.StageImplement)
			r.assign(t, order.TaskID, "", a.ID)
			probe := newCascadeProbe()
			gate := probe.park(store.CompanionHookCascadeDiscovered)
			defer gate.open()
			done := r.startTrigger(r.trigger, trigger, probe, a.ID)
			waitCascade(t, r.trigger, "the trigger's discovery", gate.reached, done)
			claimed, err := ClaimWorkOrder(r.claimer, r.Backend, order.ID, r.companionClaim(a, ""))
			requireOK(t, err)
			if eventIndex(r.events(t, order.TaskID), "work_order.claimed", claimedBy(order)) < 0 {
				t.Fatal("the claim committed no claim event")
			}
			gate.open()
			requireOK(t, joinCascade(t, r.trigger, "the trigger", done))
			r.requireClaimThenClear(t, order, a, claimed, trigger)
			requireCascadeSequence(t, probe, cascadeSequence(r.sql, "locked"))
		})

		t.Run(trigger.name+"/CompanionClaimSecond", func(t *testing.T) {
			r := newCascadeRace(t, factory)
			a := r.connection(t, "Race A")
			order := r.queuedOrder(t, core.StageImplement)
			r.assign(t, order.TaskID, "", a.ID)
			probe := newCascadeProbe()
			gate := probe.park(store.CompanionHookCascadeLocked)
			defer gate.open()
			done := r.startTrigger(r.trigger, trigger, probe, a.ID)
			waitCascade(t, r.trigger, "the trigger's locks", gate.reached, done)
			entry := newCascadeEntryBackend(r.Backend)
			claimDone := make(chan error, 1)
			go func() {
				_, err := taskops.New(entry).ClaimWorkOrder(r.claimer, order.TaskID, order.ID, r.companionClaim(a, ""))
				claimDone <- err
			}()
			waitCascade(t, r.claimer, "the claim's entry", entry.entered, claimDone)
			gate.open()
			requireOK(t, joinCascade(t, r.trigger, "the trigger", done))
			requireTriggerRefusal(t, "a claim that entered under the trigger's locks", joinCascade(t, r.claimer, "the claim", claimDone), trigger)
			if eventIndex(r.events(t, order.TaskID), "work_order.claimed", claimedBy(order)) >= 0 {
				t.Fatal("a refused claim wrote a claim event")
			}
			stored, err := r.Backend.GetWorkOrder(r.Context, order.ID)
			requireOK(t, err)
			if stored.State != core.WorkOrderQueued || stored.SessionID != "" {
				t.Fatalf("a refused claim wrote the order: %+v", stored)
			}
			clears := r.clearsOf(t, order.TaskID)
			if len(clears) != 1 {
				t.Fatalf("the task was cleared %d times", len(clears))
			}
			requireCascadeClear(t, "the clear before the refused claim", clears[0], a.ID, a.Name, r.actor)
			// No reservation is left once both acts finished.
			if got := r.assigneeID(t, order.TaskID); got != "" {
				t.Fatalf("the task stays assigned to %q after both acts", got)
			}
			requireCascadeSequence(t, probe, cascadeSequence(r.sql, "locked"))
		})

		t.Run(trigger.name+"/CompanionClaimHoldsLocks", func(t *testing.T) {
			// The connection's claim is parked after its owner read, holding
			// its locks, when the trigger starts. The trigger signals its
			// discovery before any lock, then waits for the claim.
			r := newCascadeRace(t, factory)
			a := r.connection(t, "Race A")
			order := r.queuedOrder(t, core.StageImplement)
			r.assign(t, order.TaskID, "", a.ID)
			paused, resume := make(chan struct{}), make(chan struct{})
			var pause, resumeOnce sync.Once
			release := func() { resumeOnce.Do(func() { close(resume) }) }
			defer release()
			claimCtx := store.WithCompanionClaimTestHook(r.claimer, func(stage string) error {
				if stage == store.CompanionHookOwnerRead {
					pause.Do(func() {
						close(paused)
						select {
						case <-resume:
						case <-r.claimer.Done():
						}
					})
				}
				return nil
			})
			type claimResult struct {
				order core.WorkOrder
				err   error
			}
			claimDone := make(chan claimResult, 1)
			go func() {
				claimed, err := ClaimWorkOrder(claimCtx, r.Backend, order.ID, r.companionClaim(a, ""))
				claimDone <- claimResult{claimed, err}
			}()
			waitCascade(t, r.claimer, "the claim's owner read", paused, claimDone)
			probe := newCascadeProbe()
			discovered := probe.signal(store.CompanionHookCascadeDiscovered)
			done := r.startTrigger(r.trigger, trigger, probe, a.ID)
			waitCascade(t, r.trigger, "the trigger's discovery", discovered.reached, done)
			release()
			result := joinCascade(t, r.claimer, "the claim", claimDone)
			requireOK(t, result.err)
			requireOK(t, joinCascade(t, r.trigger, "the trigger", done))
			r.requireClaimThenClear(t, order, a, result.order, trigger)
			requireCascadeSequence(t, probe, cascadeSequence(r.sql, "locked"))
		})

		t.Run(trigger.name+"/MemberClaimFirst", func(t *testing.T) {
			r := newCascadeRace(t, factory)
			a := r.connection(t, "Race A", "implement")
			member := r.member(t, r.Workspace, "race-member", core.WorkspaceRoleExecutor)
			order := r.queuedOrder(t, core.StageSpec)
			r.assign(t, order.TaskID, "", a.ID)
			probe := newCascadeProbe()
			gate := probe.park(store.CompanionHookCascadeDiscovered)
			defer gate.open()
			done := r.startTrigger(r.trigger, trigger, probe, a.ID)
			waitCascade(t, r.trigger, "the trigger's discovery", gate.reached, done)
			claimed, err := ClaimWorkOrder(r.claimer, r.Backend, order.ID, r.memberClaim(member))
			requireOK(t, err)
			gate.open()
			requireOK(t, joinCascade(t, r.trigger, "the trigger", done))
			events := r.events(t, order.TaskID)
			claimAt := eventIndex(events, "work_order.claimed", claimedBy(order))
			clearAt := eventIndex(events, store.TaskAssigneeClearedEvent, nil)
			if claimAt < 0 || clearAt < 0 || claimAt > clearAt {
				t.Fatalf("events = %v, want the member's claim before the clear", eventKinds(events))
			}
			r.requireMemberLease(t, order, a, claimed)
			requireCascadeSequence(t, probe, cascadeSequence(r.sql, "locked"))
		})

		t.Run(trigger.name+"/MemberClaimSecond", func(t *testing.T) {
			r := newCascadeRace(t, factory)
			a := r.connection(t, "Race A", "implement")
			member := r.member(t, r.Workspace, "race-member", core.WorkspaceRoleExecutor)
			order := r.queuedOrder(t, core.StageSpec)
			r.assign(t, order.TaskID, "", a.ID)
			probe := newCascadeProbe()
			gate := probe.park(store.CompanionHookCascadeLocked)
			defer gate.open()
			done := r.startTrigger(r.trigger, trigger, probe, a.ID)
			waitCascade(t, r.trigger, "the trigger's locks", gate.reached, done)
			entry := newCascadeEntryBackend(r.Backend)
			type claimResult struct {
				order core.WorkOrder
				err   error
			}
			claimDone := make(chan claimResult, 1)
			go func() {
				claimed, err := taskops.New(entry).ClaimWorkOrder(r.claimer, order.TaskID, order.ID, r.memberClaim(member))
				claimDone <- claimResult{claimed, err}
			}()
			waitCascade(t, r.claimer, "the member claim's entry", entry.entered, claimDone)
			gate.open()
			requireOK(t, joinCascade(t, r.trigger, "the trigger", done))
			result := joinCascade(t, r.claimer, "the member claim", claimDone)
			requireOK(t, result.err)
			events := r.events(t, order.TaskID)
			claimAt := eventIndex(events, "work_order.claimed", claimedBy(order))
			clearAt := eventIndex(events, store.TaskAssigneeClearedEvent, nil)
			if claimAt < 0 || clearAt < 0 || clearAt > claimAt {
				t.Fatalf("events = %v, want the clear before the member's claim", eventKinds(events))
			}
			r.requireMemberLease(t, order, a, result.order)
			requireCascadeSequence(t, probe, cascadeSequence(r.sql, "locked"))
		})

		t.Run(trigger.name+"/RenewalFirst", func(t *testing.T) {
			r := newCascadeRace(t, factory)
			a := r.connection(t, "Race A")
			order := r.queuedOrder(t, core.StageImplement)
			r.assign(t, order.TaskID, "", a.ID)
			claimed, err := ClaimWorkOrder(r.Context, r.Backend, order.ID, r.companionClaim(a, ""))
			requireOK(t, err)
			probe := newCascadeProbe()
			gate := probe.park(store.CompanionHookCascadeDiscovered)
			defer gate.open()
			done := r.startTrigger(r.trigger, trigger, probe, a.ID)
			waitCascade(t, r.trigger, "the trigger's discovery", gate.reached, done)
			_, err = r.renew(r.claimer, r.Backend, order, claimed.SessionID)
			requireOK(t, err)
			gate.open()
			requireOK(t, joinCascade(t, r.trigger, "the trigger", done))
			r.requireClaimThenClear(t, order, a, claimed, trigger)
			requireCascadeSequence(t, probe, cascadeSequence(r.sql, "locked"))
		})

		t.Run(trigger.name+"/RenewalSecond", func(t *testing.T) {
			r := newCascadeRace(t, factory)
			a := r.connection(t, "Race A")
			order := r.queuedOrder(t, core.StageImplement)
			r.assign(t, order.TaskID, "", a.ID)
			claimed, err := ClaimWorkOrder(r.Context, r.Backend, order.ID, r.companionClaim(a, ""))
			requireOK(t, err)
			probe := newCascadeProbe()
			gate := probe.park(store.CompanionHookCascadeLocked)
			defer gate.open()
			done := r.startTrigger(r.trigger, trigger, probe, a.ID)
			waitCascade(t, r.trigger, "the trigger's locks", gate.reached, done)
			entry := newCascadeEntryBackend(r.Backend)
			renewed := make(chan error, 1)
			go func() {
				_, err := r.renew(r.claimer, entry, order, claimed.SessionID)
				renewed <- err
			}()
			waitCascade(t, r.claimer, "the renewal's entry", entry.entered, renewed)
			gate.open()
			requireOK(t, joinCascade(t, r.trigger, "the trigger", done))
			requireTriggerRefusal(t, "a renewal that entered under the trigger's locks", joinCascade(t, r.claimer, "the renewal", renewed), trigger)
			r.requireClaimThenClear(t, order, a, claimed, trigger)
			requireCascadeSequence(t, probe, cascadeSequence(r.sql, "locked"))
		})

		t.Run(trigger.name+"/Simultaneous", func(t *testing.T) {
			// Repeated simultaneous starts of a trigger, the connection's
			// claim, and a member's claim at an excluded stage. Each ends
			// within the deadline with an allowed answer, the member's claim
			// always succeeds, and no task stays assigned to the connection.
			r := newCascadeRace(t, factory)
			member := r.member(t, r.Workspace, "race-member", core.WorkspaceRoleExecutor)
			for attempt := range 4 {
				a := r.connection(t, fmt.Sprintf("Race A %d", attempt), "implement")
				own := r.queuedOrder(t, core.StageImplement)
				excluded := r.queuedOrder(t, core.StageSpec)
				r.assign(t, own.TaskID, "", a.ID)
				r.assign(t, excluded.TaskID, "", a.ID)
				start := make(chan struct{})
				triggered, ownDone, memberDone := make(chan error, 1), make(chan error, 1), make(chan error, 1)
				go func() {
					<-start
					triggered <- trigger.run(r.trigger, r.Backend, r.Workspace, a.ID)
				}()
				go func() {
					<-start
					_, err := ClaimWorkOrder(r.claimer, r.Backend, own.ID, r.companionClaim(a, ""))
					ownDone <- err
				}()
				memberSession := r.memberClaim(member)
				go func() {
					<-start
					_, err := ClaimWorkOrder(r.claimer, r.Backend, excluded.ID, memberSession)
					memberDone <- err
				}()
				close(start)
				requireOK(t, joinCascade(t, r.trigger, "the trigger", triggered))
				ownErr := joinCascade(t, r.claimer, "the connection's claim", ownDone)
				requireOK(t, joinCascade(t, r.claimer, "the member's claim", memberDone))
				events := r.events(t, own.TaskID)
				claimAt := eventIndex(events, "work_order.claimed", claimedBy(own))
				clearAt := eventIndex(events, store.TaskAssigneeClearedEvent, nil)
				switch {
				case ownErr == nil:
					if claimAt < 0 || clearAt < 0 || claimAt > clearAt {
						t.Fatalf("attempt %d: an accepted claim has events %v, want the claim before the clear", attempt, eventKinds(events))
					}
				case errors.Is(ownErr, store.ErrCompanionClaimRefused):
					requireTriggerRefusal(t, fmt.Sprintf("attempt %d: the connection's refused claim", attempt), ownErr, trigger)
					if claimAt >= 0 {
						t.Fatalf("attempt %d: a refused claim wrote a claim event", attempt)
					}
				default:
					t.Fatalf("attempt %d: the connection's claim err=%v", attempt, ownErr)
				}
				for _, taskID := range []string{own.TaskID, excluded.TaskID} {
					if clears := r.clearsOf(t, taskID); len(clears) != 1 {
						t.Fatalf("attempt %d: task %s was cleared %d times", attempt, taskID, len(clears))
					}
					if got := r.assigneeID(t, taskID); got != "" {
						t.Fatalf("attempt %d: task %s stays assigned to %q", attempt, taskID, got)
					}
				}
				if _, err := RenewWorkerClaim(r.Context, r.Backend, excluded.ID, "worker", memberSession.SessionID, 2*time.Minute); err != nil {
					t.Fatalf("attempt %d: the member's renewal: %v", attempt, err)
				}
			}
		})

		t.Run(trigger.name+"/Serial", func(t *testing.T) {
			// Serial controls: a claim after the trigger is refused, and a
			// claim before it keeps its lease but cannot renew after it.
			r := newCascadeRace(t, factory)
			a := r.connection(t, "Race A")
			before := r.queuedOrder(t, core.StageImplement)
			after := r.queuedOrder(t, core.StageImplement)
			r.assign(t, before.TaskID, "", a.ID)
			r.assign(t, after.TaskID, "", a.ID)
			claimed, err := ClaimWorkOrder(r.Context, r.Backend, before.ID, r.companionClaim(a, ""))
			requireOK(t, err)
			requireOK(t, trigger.run(r.trigger, r.Backend, r.Workspace, a.ID))
			_, err = ClaimWorkOrder(r.Context, r.Backend, after.ID, r.companionClaim(a, ""))
			requireTriggerRefusal(t, "a claim after the trigger", err, trigger)
			r.requireClaimThenClear(t, before, a, claimed, trigger)
		})
	}
}

// requireClaimThenClear proves that the connection's accepted claim came
// before the one clear of its task, that the claim keeps its lease, and
// that the connection cannot renew it after the clear.
func (c cascadeFixture) requireClaimThenClear(t *testing.T, order core.WorkOrder, connection store.IssuedCompanionConnection, claimed core.WorkOrder, trigger cascadeTrigger) {
	t.Helper()
	events := c.events(t, order.TaskID)
	claimAt := eventIndex(events, "work_order.claimed", claimedBy(order))
	clearAt := eventIndex(events, store.TaskAssigneeClearedEvent, nil)
	if claimAt < 0 || clearAt < 0 || claimAt > clearAt {
		t.Fatalf("events = %v, want the claim before the clear", eventKinds(events))
	}
	clears := c.clearsOf(t, order.TaskID)
	if len(clears) != 1 {
		t.Fatalf("the task was cleared %d times", len(clears))
	}
	requireCascadeClear(t, "the clear after the claim", clears[0], connection.ID, connection.Name, c.actor)
	stored, err := c.Backend.GetWorkOrder(c.Context, order.ID)
	requireOK(t, err)
	if stored.State != core.WorkOrderClaimed || stored.SessionID != claimed.SessionID || stored.CompanionID != connection.ID {
		t.Fatalf("the clear changed the accepted claim: %+v", stored)
	}
	_, err = RenewWorkerClaim(c.Context, c.Backend, order.ID, "worker", claimed.SessionID, 2*time.Minute)
	requireTriggerRefusal(t, "a renewal after the clear", err, trigger)
	if got := c.assigneeID(t, order.TaskID); got != "" {
		t.Fatalf("the task stays assigned to %q", got)
	}
}

// requireMemberLease proves that a member's claim at an excluded stage
// survived the clear with a valid lease, and that the clear named the
// connection.
func (c cascadeFixture) requireMemberLease(t *testing.T, order core.WorkOrder, connection store.IssuedCompanionConnection, claimed core.WorkOrder) {
	t.Helper()
	clears := c.clearsOf(t, order.TaskID)
	if len(clears) != 1 {
		t.Fatalf("the task was cleared %d times", len(clears))
	}
	requireCascadeClear(t, "the clear beside the member's claim", clears[0], connection.ID, connection.Name, c.actor)
	if claimed.State != core.WorkOrderClaimed || claimed.CompanionID != "" {
		t.Fatalf("the member's claim = %+v", claimed)
	}
	renewed, err := RenewWorkerClaim(c.Context, c.Backend, order.ID, "worker", claimed.SessionID, 2*time.Minute)
	requireOK(t, err)
	if renewed.SessionID != claimed.SessionID || renewed.State != core.WorkOrderClaimed {
		t.Fatalf("the member's renewal = %+v", renewed)
	}
	if got := c.assigneeID(t, order.TaskID); got != "" {
		t.Fatalf("the task stays assigned to %q", got)
	}
}
