package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// decisionWorld holds one fixture of the decision lifecycle cases.
type decisionWorld struct {
	t  *testing.T
	x  Fixture
	st store.Backend
	// ctx has no decision policy, person acts as one person, and allowed
	// carries a policy that permits every kind with nothing to stop it.
	ctx, person, allowed context.Context
	requirement          string
}

// runDecisionLifecycle proves on every backend who can write, own and replace a
// decision, and when a factory decision takes effect.
func runDecisionLifecycle(t *testing.T, x Fixture) {
	w := &decisionWorld{t: t, x: x, st: x.Backend, ctx: x.Context, requirement: "req-decision-scope"}
	w.person = store.WithActor(x.Context, store.Actor{ID: "user:adopter", Role: core.ActorUser})
	w.allowed = w.policy(core.DecisionPolicy{Modes: core.DecisionModes{Workspace: core.DecisionModeProductOnly}, SafetyAssessed: true})
	document, version, err := w.st.CreateRequirement(w.ctx, core.Requirement{ID: w.requirement, Title: "Decision scope"}, core.RequirementVersion{
		Content: "# Decision scope", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Keep scope."}}, Origin: core.RequirementOriginOperator})
	requireOK(t, err)
	_, _, err = w.st.ConfirmRequirementVersion(w.ctx, document.ID, version.Version)
	requireOK(t, err)
	for _, run := range []struct {
		name string
		run  func(*decisionWorld, *testing.T)
	}{
		{"Scope", (*decisionWorld).scope},
		{"RefusedScope", (*decisionWorld).refusedScope},
		{"DeniedAuthority", (*decisionWorld).deniedAuthority},
		{"DeniedClaims", (*decisionWorld).deniedClaims},
		{"PendingUntilMerge", (*decisionWorld).pendingUntilMerge},
		{"UnmergedCloses", (*decisionWorld).unmergedCloses},
		{"Adoption", (*decisionWorld).adoption},
		{"AdoptedTaskDecision", (*decisionWorld).adoptedTaskDecision},
		{"MergeRefusals", (*decisionWorld).mergeRefusals},
		{"Initial", (*decisionWorld).initial},
		{"AdoptionRace", (*decisionWorld).adoptionRace},
		{"AdoptionWaitsForMerge", (*decisionWorld).adoptionWaitsForMerge},
		{"ManyReplacements", (*decisionWorld).manyReplacements},
		{"ChangingPolicy", (*decisionWorld).changingPolicy},
		{"ScopeChange", (*decisionWorld).scopeChange},
		{"RefusedScopeChange", (*decisionWorld).refusedScopeChange},
		{"ScopeChangeRace", (*decisionWorld).scopeChangeRace},
		{"ScopeChangeOverlap", (*decisionWorld).scopeChangeOverlap},
	} {
		t.Run(run.name, func(t *testing.T) { run.run(w, t) })
	}
}

func (w *decisionWorld) policy(policy core.DecisionPolicy) context.Context {
	return store.WithDecisionPolicySource(w.ctx, func(context.Context, string, core.Decision) (core.DecisionPolicy, error) { return policy, nil })
}

func (w *decisionWorld) decision(statement string) core.Decision {
	return core.Decision{Statement: statement, Context: "Fixture.", AlternativesRejected: "None.", Summary: "Summary of " + statement, RequirementIDs: []string{w.requirement}}
}

func (w *decisionWorld) claim(t *testing.T, stage core.Stage) (core.WorkOrder, store.TaskDecisionRequest) {
	t.Helper()
	return w.claimFor(t, stage, time.Hour)
}

func (w *decisionWorld) claimFor(t *testing.T, stage core.Stage, lease time.Duration) (core.WorkOrder, store.TaskDecisionRequest) {
	t.Helper()
	order := newAggregateOrder(t, w.x, stage)
	session := order.ID + "-session"
	claimed, err := ClaimWorkOrder(w.ctx, w.st, order.ID, core.WorkOrderClaim{ClaimantID: "run:decider", OwnerUserID: "decider", SessionID: session,
		ClientToken: session + "-" + core.NewTaskID(), Lease: lease, ExecutionTimeout: 4 * time.Hour})
	requireOK(t, err)
	return claimed, store.TaskDecisionRequest{TaskID: claimed.TaskID, Claim: store.ClaimBinding{WorkOrderID: claimed.ID, SessionID: session, ClaimantID: "run:decider"}}
}

// record stores one pending decision for a new task and returns both.
func (w *decisionWorld) record(t *testing.T, decision core.Decision) (string, core.Decision) {
	t.Helper()
	_, request := w.claim(t, core.StageImplement)
	request.Decision = decision
	recorded, err := w.st.RecordTaskDecision(w.allowed, request)
	requireOK(t, err)
	return request.TaskID, recorded
}

func (w *decisionWorld) initialDecision(t *testing.T, statement string) core.Decision {
	t.Helper()
	decision := w.decision(statement)
	decision.Origin, decision.OriginSessionID = core.DecisionOriginPlanning, "planning-"+statement
	active, err := w.st.ActivateInitialDecision(w.allowed, decision)
	requireOK(t, err)
	return active
}

func (w *decisionWorld) read(t *testing.T, id string) core.Decision {
	t.Helper()
	decision, err := w.st.GetDecision(w.ctx, id)
	requireOK(t, err)
	return decision
}

func (w *decisionWorld) task(t *testing.T, id string) core.Task {
	t.Helper()
	task, err := w.st.GetTask(w.ctx, id)
	requireOK(t, err)
	return task
}

func (w *decisionWorld) perform(ctx context.Context, taskID string, kind core.TaskCommand) error {
	_, err := taskops.New(w.st).Perform(ctx, taskID, taskops.Command{Kind: kind, ProjectStages: true})
	return err
}

// approve runs a real review round in which each seat accepts every pending
// decision of the task.
func (w *decisionWorld) approve(t *testing.T, taskID string) {
	t.Helper()
	for _, order := range w.openRound(t, taskID, 1) {
		decision := ffDecision(order, "approve", ffClaim(t, w.x, order))
		decision.DecisionCoverage = w.coverage(t, taskID, core.DecisionAccepted)
		requireOK(t, ffAccept(w.x, decision))
	}
	if task := w.task(t, taskID); task.State != core.TaskApproved {
		t.Fatalf("task after its review is %s", task.State)
	}
}

func (w *decisionWorld) openRound(t *testing.T, taskID string, round int) []core.WorkOrder {
	t.Helper()
	resolution := resolveSeats(t, w.x, taskID, round)
	jobs, orders := seatMembers(taskID, round, resolution.SeatCount)
	requireOK(t, createSeatRound(w.x, taskID, resolution, jobs, orders))
	return orders
}

func (w *decisionWorld) coverage(t *testing.T, taskID string, judgment core.DecisionJudgment) []core.DecisionCoverage {
	t.Helper()
	pending, err := w.st.ListTaskPendingDecisions(w.ctx, taskID)
	requireOK(t, err)
	var coverage []core.DecisionCoverage
	for _, decision := range pending {
		coverage = append(coverage, core.DecisionCoverage{DecisionID: decision.ID, Judgment: judgment, Summary: "Judged beside the change."})
	}
	return coverage
}

// events counts the decision's events of one kind and returns the last actor.
func (w *decisionWorld) events(t *testing.T, id, kind string) (int, string) {
	t.Helper()
	events, err := w.x.WorkspaceEvents(w.ctx, "decision.")
	requireOK(t, err)
	count, actor := 0, ""
	for _, event := range events {
		var payload struct {
			ID string `json:"decision_id"`
		}
		if event.Kind == kind && json.Unmarshal(event.Payload, &payload) == nil && payload.ID == id {
			count, actor = count+1, event.ActorID
		}
	}
	return count, actor
}

func (w *decisionWorld) requireEvents(t *testing.T, id, kind string, want int) {
	t.Helper()
	if got, _ := w.events(t, id, kind); got != want {
		t.Fatalf("%s has %d %s events, want %d", id, got, kind, want)
	}
}

func requireDecisionError(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error=%v, want %v", err, want)
	}
}

func requireDecisionState(t *testing.T, d core.Decision, status core.DecisionStatus, lifecycle core.DecisionLifecycle, author, owner core.DecisionParty) {
	t.Helper()
	if d.Status != status || d.Lifecycle != lifecycle || d.AuthorKind != author || d.OwnerKind != owner {
		t.Fatalf("%s is %s/%s author=%s owner=%s, want %s/%s author=%s owner=%s", d.ID, d.Status, d.Lifecycle, d.AuthorKind, d.OwnerKind, status, lifecycle, author, owner)
	}
}

func (w *decisionWorld) scope(t *testing.T) {
	architecture := core.Decision{Statement: "Split the service.", Context: "Load.", AlternativesRejected: "One service.", Origin: core.DecisionOriginOperator,
		Kind: core.DecisionArchitecture, Summary: "  Two services.  ", RequirementIDs: []string{" " + w.requirement, w.requirement},
		Governs:     []core.GovernedScope{{Repository: "conveyor", Paths: []string{"web/**", "internal/**"}}, {Repository: " conveyor ", Paths: []string{"web/**"}}},
		TargetState: "Two services.", TransitionRules: "Move reads first.", RollbackPlan: "Route back."}
	proposed, err := w.st.ProposeDecision(w.ctx, architecture)
	requireOK(t, err)
	wantScope := []core.GovernedScope{{Repository: "conveyor", Paths: []string{"internal/**", "web/**"}}}
	for label, got := range map[string]core.Decision{"proposed": proposed, "read": w.read(t, proposed.ID)} {
		if got.Kind != core.DecisionArchitecture || got.Summary != "Two services." || !reflect.DeepEqual(got.RequirementIDs, []string{w.requirement}) ||
			!reflect.DeepEqual(got.Governs, wantScope) || got.TargetState != "Two services." || got.TransitionRules != "Move reads first." || got.RollbackPlan != "Route back." {
			t.Fatalf("%s decision=%+v", label, got)
		}
		requireDecisionState(t, got, core.DecisionProposed, core.DecisionPending, core.DecisionHuman, core.DecisionHuman)
	}
	headings := w.decision("Architecture in headings.")
	headings.Kind, headings.Origin = core.DecisionArchitecture, core.DecisionOriginOperator
	headings.Context = "## Target state\n\nTwo.\n\n## Transition rules\n\nFirst.\n\n## Rollback plan\n\nBack."
	written, err := w.st.ProposeDecision(w.ctx, headings)
	requireOK(t, err)
	if got := w.read(t, written.ID); got.Kind != core.DecisionArchitecture || got.Context != headings.Context {
		t.Fatalf("architecture in headings=%+v", got)
	}
	// A caller that changes what it read changes nothing stored.
	mutated := w.read(t, proposed.ID)
	mutated.RequirementIDs[0], mutated.Governs[0].Paths[0] = "changed", "changed"
	if got := w.read(t, proposed.ID); !reflect.DeepEqual(got.Governs, wantScope) || got.RequirementIDs[0] != w.requirement {
		t.Fatalf("a caller changed the stored links: %+v", got)
	}
	// An older client sends no scope field.
	legacy, err := w.st.ProposeDecision(w.ctx, core.Decision{Statement: "Keep it simple.", Context: "Old client.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator})
	requireOK(t, err)
	if got := w.read(t, legacy.ID); got.Kind != core.DecisionStandard || got.Summary != got.Statement || got.RequirementIDs != nil || got.Governs != nil {
		t.Fatalf("legacy decision=%+v", got)
	}
	confirmed, err := w.st.ConfirmDecision(w.ctx, legacy.ID)
	requireOK(t, err)
	requireDecisionState(t, confirmed, core.DecisionConfirmed, core.DecisionActive, core.DecisionHuman, core.DecisionHuman)
	dismissed, err := w.st.DismissDecision(w.ctx, proposed.ID)
	requireOK(t, err)
	requireDecisionState(t, dismissed, core.DecisionDismissed, core.DecisionLapsed, core.DecisionHuman, core.DecisionHuman)
	page, total, err := w.st.ListDecisionPage(w.ctx, store.PageQuery{Limit: 1, Offset: total(t, w) - 1}, store.DecisionPageFilter{})
	requireOK(t, err)
	if total == 0 || len(page) != 1 || page[0].Summary == "" || page[0].Lifecycle == "" {
		t.Fatalf("page=%+v total=%d", page, total)
	}
	_, err = w.st.AdoptDecision(w.person, legacy.ID)
	requireDecisionError(t, err, store.ErrDecisionAdoption)
}

func total(t *testing.T, w *decisionWorld) int {
	t.Helper()
	all, err := w.st.ListDecisions(w.ctx)
	requireOK(t, err)
	return len(all)
}

func (w *decisionWorld) refusedScope(t *testing.T) {
	draft, _, err := w.st.CreateRequirement(w.ctx, core.Requirement{ID: "req-decision-draft", Title: "Draft"}, core.RequirementVersion{
		Content: "# Draft", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Draft."}}, Origin: core.RequirementOriginOperator})
	requireOK(t, err)
	before := total(t, w)
	for name, edit := range map[string]func(*core.Decision){
		"invalid kind":            func(d *core.Decision) { d.Kind = "major" },
		"blank summary":           func(d *core.Decision) { d.Summary = "   " },
		"missing summary":         func(d *core.Decision) { d.Summary = "" },
		"no link":                 func(d *core.Decision) { d.RequirementIDs = nil },
		"malformed requirement":   func(d *core.Decision) { d.RequirementIDs = []string{"req/other"} },
		"unknown requirement":     func(d *core.Decision) { d.RequirementIDs = []string{"req-of-another-workspace"} },
		"unconfirmed requirement": func(d *core.Decision) { d.RequirementIDs = []string{draft.ID} },
		"unknown repository": func(d *core.Decision) {
			d.Governs = []core.GovernedScope{{Repository: "elsewhere", Paths: []string{"**"}}}
		},
		"absolute path": func(d *core.Decision) {
			d.Governs = []core.GovernedScope{{Repository: "conveyor", Paths: []string{"/etc/**"}}}
		},
		"escaping path": func(d *core.Decision) {
			d.Governs = []core.GovernedScope{{Repository: "conveyor", Paths: []string{"a/../../b"}}}
		},
		"no path":                   func(d *core.Decision) { d.Governs = []core.GovernedScope{{Repository: "conveyor", Paths: []string{}}} },
		"architecture without plan": func(d *core.Decision) { d.Kind = core.DecisionArchitecture },
		"empty architecture headings": func(d *core.Decision) {
			d.Kind, d.Context = core.DecisionArchitecture, "## Target state\n\n## Transition rules\n\n## Rollback plan\n"
		},
		"plan on a standard choice": func(d *core.Decision) { d.TargetState = "Later." },
	} {
		decision := w.decision("Refused: " + name)
		decision.Origin = core.DecisionOriginOperator
		edit(&decision)
		_, err := w.st.ProposeDecision(w.ctx, decision)
		if !errors.Is(err, store.ErrDecisionInvalid) {
			t.Errorf("%s: error=%v, want an invalid decision", name, err)
		}
	}
	if after := total(t, w); after != before {
		t.Fatalf("refused proposals stored %d decisions", after-before)
	}
}

func (w *decisionWorld) deniedAuthority(t *testing.T) {
	auto := core.DecisionModes{Workspace: core.DecisionModeAuto}
	_, request := w.claim(t, core.StageImplement)
	architecture := w.decision("Architecture under Auto.")
	architecture.Kind, architecture.TargetState, architecture.TransitionRules, architecture.RollbackPlan = core.DecisionArchitecture, "A.", "B.", "C."
	before := total(t, w)
	for name, test := range map[string]struct {
		ctx      context.Context
		decision core.Decision
	}{
		"no policy source":  {w.ctx, w.decision("No source.")},
		"no mode set":       {w.policy(core.DecisionPolicy{SafetyAssessed: true}), w.decision("No mode.")},
		"task asks":         {w.policy(core.DecisionPolicy{SafetyAssessed: true, Modes: core.DecisionModes{Task: core.DecisionModeAsk, Workspace: core.DecisionModeAuto}}), w.decision("Task asks.")},
		"crate asks":        {w.policy(core.DecisionPolicy{SafetyAssessed: true, Modes: core.DecisionModes{Crate: core.DecisionModeAsk, Workspace: core.DecisionModeAuto}}), w.decision("Crate asks.")},
		"unknown mode":      {w.policy(core.DecisionPolicy{SafetyAssessed: true, Modes: core.DecisionModes{Task: "free", Workspace: core.DecisionModeAuto}}), w.decision("Unknown mode.")},
		"auto architecture": {w.policy(core.DecisionPolicy{SafetyAssessed: true, Modes: auto}), architecture},
		"safety not judged": {w.policy(core.DecisionPolicy{Modes: auto}), w.decision("Not judged.")},
		"data access stop": {w.policy(core.DecisionPolicy{SafetyAssessed: true, Modes: core.DecisionModes{Workspace: core.DecisionModeProductOnly},
			Stops: []core.DecisionStop{core.DecisionStopDataAccess}}), w.decision("Opens data.")},
	} {
		request.Decision = test.decision
		if _, err := w.st.RecordTaskDecision(test.ctx, request); !errors.Is(err, store.ErrDecisionAuthority) {
			t.Errorf("%s: record error=%v", name, err)
		}
		initial := test.decision
		initial.Origin, initial.OriginSessionID = core.DecisionOriginPlanning, "planning-denied"
		if _, err := w.st.ActivateInitialDecision(test.ctx, initial); !errors.Is(err, store.ErrDecisionAuthority) {
			t.Errorf("%s: initial error=%v", name, err)
		}
	}
	if after := total(t, w); after != before {
		t.Fatalf("denied decisions stored %d rows", after-before)
	}
	request.Decision = w.decision("Routine under Auto.")
	routine, err := w.st.RecordTaskDecision(w.policy(core.DecisionPolicy{SafetyAssessed: true, Modes: auto}), request)
	requireOK(t, err)
	requireDecisionState(t, routine, core.DecisionProposed, core.DecisionPending, core.DecisionFactory, core.DecisionFactory)
	request.Decision = architecture
	_, err = w.st.RecordTaskDecision(w.allowed, request)
	requireOK(t, err)
}

func (w *decisionWorld) deniedClaims(t *testing.T) {
	before := total(t, w)
	try := func(name string, request store.TaskDecisionRequest, want error) {
		t.Helper()
		request.Decision = w.decision("Claim " + name)
		if _, err := w.st.RecordTaskDecision(w.allowed, request); !errors.Is(err, want) {
			t.Errorf("%s: error=%v, want %v", name, err, want)
		}
	}
	_, live := w.claim(t, core.StageImplement)
	_, other := w.claim(t, core.StageImplement)
	foreign := live
	foreign.Claim.SessionID = "someone-else"
	try("foreign session", foreign, store.ErrWorkOrderClaimUnauthorized)
	mixed := live
	mixed.TaskID = other.TaskID
	try("another task", mixed, store.ErrWorkOrderClaimUnauthorized)
	_, verify := w.claim(t, core.StageVerify)
	try("verify stage", verify, store.ErrWorkOrderClaimUnauthorized)
	expired, late := w.claimFor(t, core.StageImplement, time.Millisecond)
	time.Sleep(time.Until(expired.LeaseExpiresAt) + 10*time.Millisecond)
	try("expired claim", late, store.ErrWorkOrderClaimLost)
	queued := newAggregateOrder(t, w.x)
	try("no claim", store.TaskDecisionRequest{TaskID: queued.TaskID, Claim: store.ClaimBinding{WorkOrderID: queued.ID, SessionID: "none", ClaimantID: "run:decider"}}, store.ErrWorkOrderClaimUnauthorized)
	if after := total(t, w); after != before {
		t.Fatalf("denied claims stored %d rows", after-before)
	}
	_, plan := w.claim(t, core.StageSpec)
	plan.Decision = w.decision("Chosen while planning.")
	_, err := w.st.RecordTaskDecision(w.allowed, plan)
	requireOK(t, err)
}

func (w *decisionWorld) pendingUntilMerge(t *testing.T) {
	prior := w.initialDecision(t, "Cache in memory.")
	// Two open tasks rely on the prior decision: one cites it, and one only
	// serves the requirement it governs. A merged factory successor marks both
	// stale, and nothing before the merge does.
	citing, scoped := fixtureTaskID(), fixtureTaskID()
	for _, id := range []string{citing, scoped} {
		observer := core.Task{ID: id, Workspace: w.x.Workspace, Repo: "conveyor", Title: id, BaseBranch: "main", Branch: "conveyor/task-" + id,
			State: core.TaskQueued, NextStage: core.StageImplement, CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}
		if id == citing {
			observer.Body = "Follow " + prior.ID + "."
		}
		requireOK(t, w.st.CreateTask(w.ctx, observer))
	}
	_, err := w.st.UpdateTaskContext(w.ctx, scoped, store.TaskContextChange{Add: store.TaskContextInput{RequirementIDs: []string{w.requirement}}})
	requireOK(t, err)
	staleOn := func(label, id, successor string) bool {
		t.Helper()
		found, err := w.st.StaleContextForTasks(w.ctx, []string{id})
		requireOK(t, err)
		for _, change := range found[id].Changes {
			if change.ID == prior.ID && change.SupersededBy == successor && change.Reason == core.StaleContextReasonSuperseded {
				return true
			}
		}
		return false
	}
	replacement := w.decision("Cache on disk.")
	replacement.Supersedes = prior.ID
	_, request := w.claim(t, core.StageImplement)
	request.Decision = replacement
	recorded, err := w.st.RecordTaskDecision(w.allowed, request)
	requireOK(t, err)
	for _, id := range []string{citing, scoped} {
		if staleOn("before the merge", id, recorded.ID) {
			t.Fatalf("task %s is stale on a pending factory decision", id)
		}
	}
	retried, err := w.st.RecordTaskDecision(w.allowed, request)
	requireOK(t, err)
	if retried.ID != recorded.ID {
		t.Fatalf("a retry stored %s beside %s", retried.ID, recorded.ID)
	}
	w.requireEvents(t, recorded.ID, "decision.proposed", 1)
	request.Decision.Statement = "Cache remotely."
	_, err = w.st.RecordTaskDecision(w.allowed, request)
	requireDecisionError(t, err, store.ErrDecisionSupersessionConflict)
	if recorded.OriginTaskID != request.TaskID || recorded.OriginSessionID != "" {
		t.Fatalf("recorded origin=%+v", recorded)
	}

	// Review sees the record, but nothing treats it as authority or offers to
	// confirm it.
	requireDecisionState(t, w.read(t, recorded.ID), core.DecisionProposed, core.DecisionPending, core.DecisionFactory, core.DecisionFactory)
	_, err = w.st.ConfirmDecision(w.person, recorded.ID)
	requireDecisionError(t, err, store.ErrDecisionSupersessionConflict)
	proposals, err := w.st.ListPendingProposals(w.ctx)
	requireOK(t, err)
	for _, proposal := range proposals {
		if proposal.ID == recorded.ID {
			t.Fatal("the pending proposals offer a task's own decision")
		}
	}
	cited, err := w.st.ListCitedDecisions(w.ctx, []string{prior.ID})
	requireOK(t, err)
	if _, ok := cited[recorded.ID]; ok || !cited[prior.ID].IsActive() {
		t.Fatalf("cited decisions=%+v", cited)
	}
	snapshot, err := store.GovernanceForRepository(w.ctx, w.st, "conveyor")
	requireOK(t, err)
	for _, decision := range snapshot.Decisions {
		if decision.ID == recorded.ID {
			t.Fatal("a pending decision reached the governance snapshot")
		}
	}

	w.approve(t, request.TaskID)
	requireOK(t, store.CheckTaskDecisionsMerge(w.allowed, w.st, w.task(t, request.TaskID)))
	requireOK(t, w.perform(w.allowed, request.TaskID, core.TaskMergeConfirm))
	active := w.read(t, recorded.ID)
	requireDecisionState(t, active, core.DecisionConfirmed, core.DecisionActive, core.DecisionFactory, core.DecisionFactory)
	replaced := w.read(t, prior.ID)
	requireDecisionState(t, replaced, core.DecisionSuperseded, core.DecisionLapsed, core.DecisionFactory, core.DecisionFactory)
	if replaced.SupersededBy != active.ID || active.ConfirmedAt.IsZero() {
		t.Fatalf("replaced=%+v active=%+v", replaced, active)
	}
	w.requireEvents(t, active.ID, store.DecisionActivatedEvent, 1)
	for _, id := range []string{citing, scoped} {
		if !staleOn("after the merge", id, active.ID) {
			t.Fatalf("task %s is not stale after the factory successor merged", id)
		}
	}
	// A later agent plan and an unrelated attachment recompute the task's
	// decisions. The scope-only task keeps the replaced decision while the
	// requirement it governs stays attached, so the difference and a block
	// refusal stay until a person clears them.
	_, err = w.st.CreateSpecVersion(w.ctx, core.SpecVersion{TaskID: scoped, Content: "## Approach\nKeep going.", Acceptance: json.RawMessage(`[]`), Decomposition: json.RawMessage(`[]`), Origin: core.PlanOriginPlanOrder})
	requireOK(t, err)
	unrelated := claimPinDesign(t, w.x, "scope-unrelated")
	_, err = w.st.UpdateTaskContext(w.ctx, scoped, store.TaskContextChange{Add: store.TaskContextInput{DesignIDs: []string{unrelated}}})
	requireOK(t, err)
	if !staleOn("after an agent plan and an unrelated attachment", scoped, active.ID) {
		t.Fatal("the scope-only task lost the replaced decision")
	}
	job := core.Job{ID: scoped + "-implement-1", TaskID: scoped, Stage: core.StageImplement, State: core.JobPending}
	now := time.Now().UTC()
	order := core.WorkOrder{ID: job.ID, TaskID: scoped, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now}
	_, err = CreateStageWorkOrder(w.ctx, w.st, job, order)
	requireOK(t, err)
	_, err = w.st.SetStaleContextPolicy(w.ctx, core.StaleContextBlock)
	requireOK(t, err)
	_, claimErr := ClaimWorkOrder(w.ctx, w.st, order.ID, core.WorkOrderClaim{ClaimantID: "run:decider", SessionID: "scope-block-" + scoped, ClientToken: "scope-block-token-" + scoped, Lease: time.Hour, ExecutionTimeout: time.Hour})
	_, err = w.st.SetStaleContextPolicy(w.ctx, core.StaleContextWarn)
	requireOK(t, err)
	var refusal *core.Refusal
	if !errors.As(claimErr, &refusal) || refusal.Code != core.StaleContextRefusalCode {
		t.Fatalf("claim of the scope-only task under block = %v, want %s", claimErr, core.StaleContextRefusalCode)
	}
	if err = w.perform(w.allowed, request.TaskID, core.TaskMergeConfirm); err == nil {
		t.Fatal("a merged task merged again")
	}
	w.requireEvents(t, active.ID, store.DecisionActivatedEvent, 1)
}

func (w *decisionWorld) unmergedCloses(t *testing.T) {
	for name, end := range map[string]func(t *testing.T, taskID string) error{
		"cancel": func(_ *testing.T, taskID string) error {
			_, err := (Adapter{w.st}).CancelTask(w.person, core.Intervention{TaskID: taskID, Action: core.InterventionCancel, ReasonCode: "not needed"})
			return err
		},
		"start over": func(t *testing.T, taskID string) error {
			result, err := taskops.New(w.st).StartOver(w.person, core.TaskStartOverRequest{TaskID: taskID, RequestID: "decisions-" + taskID, Reason: "retry"})
			if err == nil {
				all, listErr := w.st.ListDecisions(w.ctx)
				requireOK(t, listErr)
				for _, decision := range all {
					if decision.OriginTaskID == result.Successor.ID {
						t.Error("the successor task took a decision over")
					}
				}
			}
			return err
		},
	} {
		prior := w.initialDecision(t, "Kept after "+name+".")
		pending := w.decision("Lapses on " + name + ".")
		pending.Supersedes = prior.ID
		taskID, recorded := w.record(t, pending)
		// A person's own proposal that came from the same task is no factory
		// decision, so the close leaves it.
		legacy, err := w.st.ProposeDecision(w.ctx, core.Decision{Statement: "Legacy " + name + ".", Context: "Fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginImplementation, OriginTaskID: taskID})
		requireOK(t, err)
		requireOK(t, end(t, taskID))
		lapsed := w.read(t, recorded.ID)
		requireDecisionState(t, lapsed, core.DecisionDismissed, core.DecisionLapsed, core.DecisionFactory, core.DecisionFactory)
		if count, actor := w.events(t, recorded.ID, store.DecisionLapsedEvent); count != 1 || actor != "user:adopter" || lapsed.DismissedBy != actor {
			t.Fatalf("%s: lapse events=%d actor=%q decision=%+v", name, count, actor, lapsed)
		}
		if !w.read(t, prior.ID).IsActive() || w.read(t, legacy.ID).Status != core.DecisionProposed {
			t.Fatalf("%s changed a decision that is not the task's own", name)
		}
		_, err = w.st.AdoptDecision(w.person, recorded.ID)
		requireDecisionError(t, err, store.ErrDecisionAdoption)
	}
}

func (w *decisionWorld) adoption(t *testing.T) {
	decision := w.initialDecision(t, "Adopt me.")
	for name, actor := range map[string]store.Actor{"system": store.SystemActor(), "agent": {ID: "agent:one", Role: core.ActorAgent}} {
		if _, err := w.st.AdoptDecision(store.WithActor(w.ctx, actor), decision.ID); !errors.Is(err, store.ErrDecisionAdoption) {
			t.Errorf("%s adopted: %v", name, err)
		}
	}
	_, err := w.st.AdoptDecision(w.person, "DEC-99999")
	requireDecisionError(t, err, store.ErrNotFound)
	_, err = w.st.AdoptDecision(store.WithWorkspace(w.person, "decision-elsewhere"), decision.ID)
	if err == nil || w.read(t, decision.ID).OwnerKind != core.DecisionFactory {
		t.Fatalf("another workspace adopted the decision: %v", err)
	}
	adopted, err := w.st.AdoptDecision(w.person, decision.ID)
	requireOK(t, err)
	requireDecisionState(t, adopted, core.DecisionConfirmed, core.DecisionActive, core.DecisionFactory, core.DecisionHuman)
	if adopted.AdoptedBy != "user:adopter" || adopted.AdoptedAt.IsZero() {
		t.Fatalf("adoption=%+v", adopted)
	}
	again, err := w.st.AdoptDecision(store.WithActor(w.ctx, store.Actor{ID: "user:second", Role: core.ActorUser}), decision.ID)
	requireOK(t, err)
	if again.AdoptedBy != "user:adopter" || !again.AdoptedAt.Equal(adopted.AdoptedAt) {
		t.Fatalf("a repeat rewrote the adoption: %+v", again)
	}
	w.requireEvents(t, decision.ID, store.DecisionAdoptedEvent, 1)
	w.requireEvents(t, decision.ID, "decision.proposed", 1)

	// The factory cannot replace it, and a person still can.
	_, request := w.claim(t, core.StageImplement)
	request.Decision = w.decision("Replace the adopted choice.")
	request.Decision.Supersedes = decision.ID
	_, err = w.st.RecordTaskDecision(w.allowed, request)
	requireDecisionError(t, err, store.ErrDecisionHumanOwned)
	human := w.decision("A person replaces it.")
	human.Origin, human.Supersedes = core.DecisionOriginOperator, decision.ID
	proposed, err := w.st.ProposeDecision(w.person, human)
	requireOK(t, err)
	_, err = w.st.ConfirmDecision(w.person, proposed.ID)
	requireOK(t, err)
	history := w.read(t, decision.ID)
	requireDecisionState(t, history, core.DecisionSuperseded, core.DecisionLapsed, core.DecisionFactory, core.DecisionHuman)
	if history.AdoptedBy != "user:adopter" {
		t.Fatalf("replacement lost the adoption: %+v", history)
	}
}

func (w *decisionWorld) adoptedTaskDecision(t *testing.T) {
	merged, kept := w.record(t, w.decision("Adopted before the merge."))
	adopted, err := w.st.AdoptDecision(w.person, kept.ID)
	requireOK(t, err)
	requireDecisionState(t, adopted, core.DecisionProposed, core.DecisionPending, core.DecisionFactory, core.DecisionHuman)
	w.approve(t, merged)
	// The person's adoption stands in for the mode, which permits nothing here.
	requireOK(t, w.perform(w.ctx, merged, core.TaskMergeConfirm))
	requireDecisionState(t, w.read(t, kept.ID), core.DecisionConfirmed, core.DecisionActive, core.DecisionFactory, core.DecisionHuman)

	closed, lost := w.record(t, w.decision("Adopted before the close."))
	_, err = w.st.AdoptDecision(w.person, lost.ID)
	requireOK(t, err)
	_, err = (Adapter{w.st}).CancelTask(w.person, core.Intervention{TaskID: closed, Action: core.InterventionCancel, ReasonCode: "not needed"})
	requireOK(t, err)
	requireDecisionState(t, w.read(t, lost.ID), core.DecisionDismissed, core.DecisionLapsed, core.DecisionFactory, core.DecisionHuman)
}

func (w *decisionWorld) mergeRefusals(t *testing.T) {
	refused := func(name string, ctx context.Context, taskID, decisionID string, command core.TaskCommand, want error) {
		t.Helper()
		before, err := w.st.GetTask(w.ctx, taskID)
		requireOK(t, err)
		if err = w.perform(ctx, taskID, command); !errors.Is(err, want) {
			t.Fatalf("%s: merge error=%v, want %v", name, err, want)
		}
		after, err := w.st.GetTask(w.ctx, taskID)
		requireOK(t, err)
		if after.State != before.State || w.read(t, decisionID).Status != core.DecisionProposed {
			t.Fatalf("%s: a refused merge changed the task or its decision", name)
		}
	}

	tightened, narrow := w.record(t, w.decision("Allowed, then tightened."))
	requireDecisionError(t, store.CheckTaskDecisionsMerge(w.allowed, w.st, w.task(t, tightened)), store.ErrDecisionReview)
	refused("no review", w.allowed, tightened, narrow.ID, core.TaskMergeRecover, store.ErrDecisionReview)
	w.approve(t, tightened)
	requireDecisionError(t, store.CheckTaskDecisionsMerge(w.ctx, w.st, w.task(t, tightened)), store.ErrDecisionAuthority)
	refused("tightened mode", w.ctx, tightened, narrow.ID, core.TaskMergeConfirm, store.ErrDecisionAuthority)
	_, err := w.st.DismissDecision(w.person, narrow.ID)
	requireOK(t, err)
	requireOK(t, w.perform(w.ctx, tightened, core.TaskMergeConfirm))
	requireDecisionState(t, w.read(t, narrow.ID), core.DecisionDismissed, core.DecisionLapsed, core.DecisionFactory, core.DecisionFactory)

	prior := w.initialDecision(t, "Contested choice.")
	replace := func(statement string) core.Decision {
		decision := w.decision(statement)
		decision.Supersedes = prior.ID
		return decision
	}
	firstTask, first := w.record(t, replace("First replacement."))
	secondTask, second := w.record(t, replace("Second replacement."))
	w.approve(t, firstTask)
	w.approve(t, secondTask)
	requireOK(t, w.perform(w.allowed, firstTask, core.TaskMergeConfirm))
	refused("competing replacement", w.allowed, secondTask, second.ID, core.TaskMergeConfirm, store.ErrDecisionSupersessionConflict)
	if got := w.read(t, prior.ID); got.SupersededBy != first.ID {
		t.Fatalf("contested choice=%+v", got)
	}

	lateTask, late := func() (string, core.Decision) {
		decision := w.decision("Replaces what a person adopts.")
		decision.Supersedes = first.ID
		return w.record(t, decision)
	}()
	_, err = w.st.AdoptDecision(w.person, first.ID)
	requireOK(t, err)
	w.approve(t, lateTask)
	requireDecisionError(t, store.CheckTaskDecisionsMerge(w.allowed, w.st, w.task(t, lateTask)), store.ErrDecisionHumanOwned)
	refused("adopted predecessor", w.allowed, lateTask, late.ID, core.TaskMergeConfirm, store.ErrDecisionHumanOwned)
}

func (w *decisionWorld) initial(t *testing.T) {
	active := w.initialDecision(t, "Start with one queue.")
	requireDecisionState(t, active, core.DecisionConfirmed, core.DecisionActive, core.DecisionFactory, core.DecisionFactory)
	if repeated := w.initialDecision(t, "Start with one queue."); repeated.ID != active.ID {
		t.Fatalf("a repeated start stored %s beside %s", repeated.ID, active.ID)
	}
	w.requireEvents(t, active.ID, "decision.proposed", 1)
	w.requireEvents(t, active.ID, store.DecisionActivatedEvent, 1)
	missing := w.decision("No summary.")
	missing.Summary, missing.Origin, missing.OriginSessionID = "", core.DecisionOriginPlanning, "planning-x"
	_, err := w.st.ActivateInitialDecision(w.allowed, missing)
	requireDecisionError(t, err, store.ErrDecisionInvalid)
	_, err = w.st.ActivateInitialDecision(store.WithActor(w.allowed, store.Actor{}), core.Decision{Statement: "S.", Context: "C.", AlternativesRejected: "A.", Summary: "S.", RequirementIDs: []string{w.requirement}, Origin: core.DecisionOriginPlanning, OriginSessionID: "p"})
	requireDecisionError(t, err, store.ErrMissingActor)
}

// adoptionWaitsForMerge holds a task's merge act open, as a forge call does, and
// starts the three acts that could take the replaced decision away. Neither
// finishes until the merge has settled, and neither then succeeds.
func (w *decisionWorld) adoptionWaitsForMerge(t *testing.T) {
	prior := w.initialDecision(t, "Replaced by an open merge.")
	decision := w.decision("Replacement of the open merge.")
	decision.Supersedes = prior.ID
	taskID, recorded := w.record(t, decision)
	human := w.decision("A person's replacement.")
	human.Origin, human.Supersedes = core.DecisionOriginOperator, prior.ID
	proposed, err := w.st.ProposeDecision(w.person, human)
	requireOK(t, err)
	build := w.decision("A Build's replacement.")
	build.Origin, build.OriginSessionID, build.Supersedes = core.DecisionOriginPlanning, "planning-open-merge", prior.ID
	w.approve(t, taskID)
	adopted, confirmed, started := make(chan error, 1), make(chan error, 1), make(chan error, 1)
	requireOK(t, w.st.WithTaskSideEffectLock(w.allowed, taskID, func(ctx context.Context) error {
		return store.WithTaskDecisionReplacements(ctx, w.st, taskID, func(ctx context.Context) error {
			if err := store.CheckTaskDecisionsMerge(ctx, w.st, w.task(t, taskID)); err != nil {
				return err
			}
			go func() { _, err := w.st.AdoptDecision(w.person, prior.ID); adopted <- err }()
			go func() { _, err := w.st.ConfirmDecision(w.person, proposed.ID); confirmed <- err }()
			go func() { _, err := w.st.ActivateInitialDecision(w.allowed, build); started <- err }()
			select {
			case err := <-adopted:
				return fmt.Errorf("the adoption did not wait for the merge: %v", err)
			case err := <-confirmed:
				return fmt.Errorf("the confirmation did not wait for the merge: %v", err)
			case err := <-started:
				return fmt.Errorf("the initial choice did not wait for the merge: %v", err)
			case <-time.After(300 * time.Millisecond):
			}
			return w.perform(ctx, taskID, core.TaskMergeConfirm)
		})
	}))
	requireDecisionError(t, <-adopted, store.ErrDecisionAdoption)
	requireDecisionError(t, <-confirmed, store.ErrDecisionSupersessionConflict)
	requireDecisionError(t, <-started, store.ErrDecisionSupersessionConflict)
	if got := w.read(t, prior.ID); got.SupersededBy != recorded.ID || !w.read(t, recorded.ID).IsActive() {
		t.Fatalf("the merge did not settle: %+v", got)
	}
}

// manyReplacements merges a task that replaces more decisions than a store has
// connections, and then adopts as many at once. A lock that held a connection of
// its own for each would never finish.
func (w *decisionWorld) manyReplacements(t *testing.T) {
	const count = 18
	_, request := w.claim(t, core.StageImplement)
	recorded := make([]core.Decision, count)
	for i := range recorded {
		prior := w.initialDecision(t, fmt.Sprintf("Replaced choice %d.", i))
		request.Decision = w.decision(fmt.Sprintf("Replacing choice %d.", i))
		request.Decision.Supersedes = prior.ID
		var err error
		recorded[i], err = w.st.RecordTaskDecision(w.allowed, request)
		requireOK(t, err)
	}
	w.approve(t, request.TaskID)
	ctx, cancel := context.WithTimeout(w.allowed, 45*time.Second)
	defer cancel()
	requireOK(t, w.st.WithTaskSideEffectLock(ctx, request.TaskID, func(ctx context.Context) error {
		return store.WithTaskDecisionReplacements(ctx, w.st, request.TaskID, func(ctx context.Context) error {
			if err := store.CheckTaskDecisionsMerge(ctx, w.st, w.task(t, request.TaskID)); err != nil {
				return err
			}
			return w.perform(ctx, request.TaskID, core.TaskMergeConfirm)
		})
	}))
	for _, decision := range recorded {
		if !w.read(t, decision.ID).IsActive() {
			t.Fatalf("%s did not take effect", decision.ID)
		}
	}
	// The acts that wait for the same locks must not use up the connections
	// either.
	ctx, cancel = context.WithTimeout(w.person, 45*time.Second)
	defer cancel()
	results := make(chan error, count)
	for _, decision := range recorded {
		go func() { _, err := w.st.AdoptDecision(ctx, decision.ID); results <- err }()
	}
	for range recorded {
		requireOK(t, <-results)
	}
}

// changingPolicy asks a source that permits only its first answer. A command
// either merges the task with its decision or changes nothing.
func (w *decisionWorld) changingPolicy(t *testing.T) {
	taskID, recorded := w.record(t, w.decision("Judged once."))
	w.approve(t, taskID)
	asked := 0
	ctx := store.WithDecisionPolicySource(w.ctx, func(context.Context, string, core.Decision) (core.DecisionPolicy, error) {
		if asked++; asked > 1 {
			return core.DecisionPolicy{}, errors.New("the policy changed")
		}
		return core.DecisionPolicy{Modes: core.DecisionModes{Task: core.DecisionModeAuto}, SafetyAssessed: true}, nil
	})
	err := w.perform(ctx, taskID, core.TaskMergeConfirm)
	task, readErr := w.st.GetTask(w.ctx, taskID)
	requireOK(t, readErr)
	if merged, active := task.State == core.TaskMerged, w.read(t, recorded.ID).IsActive(); merged != active || merged != (err == nil) {
		t.Fatalf("merged=%t active=%t err=%v", merged, active, err)
	}
}

// adoptionRace runs an adoption beside the merge of a task that replaces the
// same decision. Whichever commits first, a person's decision is never replaced
// by the factory and at most one of the two acts wins.
func (w *decisionWorld) adoptionRace(t *testing.T) {
	for range 4 {
		prior := w.initialDecision(t, "Raced "+core.NewTaskID())
		decision := w.decision("Race winner " + prior.ID)
		decision.Supersedes = prior.ID
		taskID, recorded := w.record(t, decision)
		w.approve(t, taskID)
		var group sync.WaitGroup
		var adoptErr, mergeErr error
		group.Add(2)
		go func() { defer group.Done(); _, adoptErr = w.st.AdoptDecision(w.person, prior.ID) }()
		go func() { defer group.Done(); mergeErr = w.perform(w.allowed, taskID, core.TaskMergeConfirm) }()
		group.Wait()
		after, next := w.read(t, prior.ID), w.read(t, recorded.ID)
		switch {
		case adoptErr == nil && mergeErr != nil:
			if !after.IsActive() || after.OwnerKind != core.DecisionHuman || next.Status != core.DecisionProposed {
				t.Fatalf("adoption won but prior=%+v next=%+v", after, next)
			}
		case adoptErr != nil && mergeErr == nil:
			if after.SupersededBy != recorded.ID || after.OwnerKind != core.DecisionFactory || !next.IsActive() {
				t.Fatalf("merge won but prior=%+v next=%+v", after, next)
			}
		default:
			t.Fatalf("adoption error=%v, merge error=%v", adoptErr, mergeErr)
		}
	}
}

// scopeEvents returns the link change events of one decision in order.
func (w *decisionWorld) scopeEvents(t *testing.T, id string) []scopeEvent {
	t.Helper()
	events, err := w.x.WorkspaceEvents(w.ctx, "decision.")
	requireOK(t, err)
	var out []scopeEvent
	for _, event := range events {
		var payload scopeEvent
		if event.Kind == store.DecisionScopeUpdatedEvent && json.Unmarshal(event.Payload, &payload) == nil && payload.ID == id {
			payload.Actor = event.ActorID
			out = append(out, payload)
		}
	}
	return out
}

type scopeEvent struct {
	ID        string             `json:"decision_id"`
	UpdatedBy string             `json:"updated_by"`
	Previous  core.DecisionLinks `json:"previous"`
	Current   core.DecisionLinks `json:"current"`
	Actor     string             `json:"-"`
}

// withoutLinks blanks the links and the fields a read derives, so two reads of
// one decision compare on everything a link change must keep.
func withoutLinks(d core.Decision) core.Decision {
	d = d.Clone()
	d.RequirementIDs, d.Governs = nil, nil
	return d
}

func requireLinks(t *testing.T, label string, got core.Decision, want core.DecisionLinks) {
	t.Helper()
	if !got.Links().Equal(want) {
		t.Fatalf("%s links=%+v, want %+v", label, got.Links(), want)
	}
}

// scopeChange proves that a person can replace the links of any decision in
// effect, whoever wrote it, and that nothing else about it changes.
func (w *decisionWorld) scopeChange(t *testing.T) {
	legacy, err := w.st.ProposeDecision(w.ctx, core.Decision{Statement: "Scope a legacy choice " + core.NewTaskID(), Context: "Old client.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator})
	requireOK(t, err)
	_, err = w.st.ConfirmDecision(w.ctx, legacy.ID)
	requireOK(t, err)
	factory := w.initialDecision(t, "Scope a factory choice "+core.NewTaskID())
	adopted := w.initialDecision(t, "Scope an adopted choice "+core.NewTaskID())
	_, err = w.st.AdoptDecision(w.person, adopted.ID)
	requireOK(t, err)

	both := core.DecisionLinks{RequirementIDs: []string{w.requirement}, Governs: []core.GovernedScope{{Repository: "conveyor", Paths: []string{"internal/queue/**", "web/**"}}}}
	pathsOnly := core.DecisionLinks{RequirementIDs: []string{}, Governs: []core.GovernedScope{{Repository: "conveyor", Paths: []string{"cmd/**"}}}}
	requirementsOnly := core.DecisionLinks{RequirementIDs: []string{w.requirement}, Governs: []core.GovernedScope{}}
	// The same set as both, as a careless caller writes it.
	messy := core.DecisionLinks{RequirementIDs: []string{" " + w.requirement, w.requirement},
		Governs: []core.GovernedScope{{Repository: " conveyor ", Paths: []string{"web/**"}}, {Repository: "conveyor", Paths: []string{"internal/queue/**", "web/**"}}}}

	for _, id := range []string{legacy.ID, factory.ID, adopted.ID} {
		before := w.read(t, id)
		sweep := before.Sweep
		steps := []struct {
			name    string
			links   core.DecisionLinks
			want    core.DecisionLinks
			changed bool
		}{
			{"link both", messy, both, true},
			{"repeat", both, both, false},
			{"equivalent repeat", messy, both, false},
			{"clear requirements", pathsOnly, pathsOnly, true},
			{"clear paths", requirementsOnly, requirementsOnly, true},
		}
		var want []scopeEvent
		previous := before.Links()
		for _, step := range steps {
			got, err := w.st.SetDecisionScope(w.person, id, step.links)
			requireOK(t, err)
			requireLinks(t, id+" "+step.name+" answer", got, step.want)
			requireLinks(t, id+" "+step.name+" read", w.read(t, id), step.want)
			if step.changed {
				want = append(want, scopeEvent{ID: id, UpdatedBy: "user:adopter", Previous: previous, Current: step.want, Actor: "user:adopter"})
				previous = step.want
			}
		}
		events := w.scopeEvents(t, id)
		if len(events) != len(want) {
			t.Fatalf("%s has %d link change events, want %d: %+v", id, len(events), len(want), events)
		}
		for i := range want {
			if events[i].UpdatedBy != want[i].UpdatedBy || events[i].Actor != want[i].Actor ||
				!events[i].Previous.Equal(want[i].Previous) || !events[i].Current.Equal(want[i].Current) ||
				events[i].Previous.RequirementIDs == nil || events[i].Previous.Governs == nil {
				t.Fatalf("%s event %d=%+v, want %+v", id, i, events[i], want[i])
			}
		}
		after := w.read(t, id)
		if !reflect.DeepEqual(withoutLinks(after), withoutLinks(before)) || !reflect.DeepEqual(after.Sweep, sweep) {
			t.Fatalf("a link change touched other fields:\nbefore=%+v\nafter=%+v", before, after)
		}
		// Every list read serves the new links too.
		all, err := w.st.ListDecisions(w.ctx)
		requireOK(t, err)
		listed := false
		for _, decision := range all {
			if decision.ID == id {
				listed = true
				requireLinks(t, id+" list", decision, requirementsOnly)
			}
		}
		if !listed {
			t.Fatalf("%s is missing from the list", id)
		}
	}
	requireDecisionState(t, w.read(t, legacy.ID), core.DecisionConfirmed, core.DecisionActive, core.DecisionHuman, core.DecisionHuman)
	requireDecisionState(t, w.read(t, factory.ID), core.DecisionConfirmed, core.DecisionActive, core.DecisionFactory, core.DecisionFactory)
	if got := w.read(t, adopted.ID); got.OwnerKind != core.DecisionHuman || got.AdoptedBy != "user:adopter" {
		t.Fatalf("a link change lost the adoption: %+v", got)
	}
	w.requireEvents(t, factory.ID, store.DecisionAdoptedEvent, 0)
	w.requireEvents(t, adopted.ID, store.DecisionAdoptedEvent, 1)
}

// refusedScopeChange proves that every refusal leaves the links and the
// history as they were.
func (w *decisionWorld) refusedScopeChange(t *testing.T) {
	decision := w.initialDecision(t, "Keep my links "+core.NewTaskID())
	kept := decision.Links()
	draft, _, err := w.st.CreateRequirement(w.ctx, core.Requirement{ID: "req-scope-draft", Title: "Scope draft"}, core.RequirementVersion{
		Content: "# Draft", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Draft."}}, Origin: core.RequirementOriginOperator})
	requireOK(t, err)
	archived, version, err := w.st.CreateRequirement(w.ctx, core.Requirement{ID: "req-scope-archived", Title: "Scope archived"}, core.RequirementVersion{
		Content: "# Archived", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Old."}}, Origin: core.RequirementOriginOperator})
	requireOK(t, err)
	_, _, err = w.st.ConfirmRequirementVersion(w.ctx, archived.ID, version.Version)
	requireOK(t, err)
	requireOK(t, w.st.ArchiveRequirement(w.ctx, archived.ID, "user:adopter", nil))
	path := func(paths ...string) []core.GovernedScope {
		return []core.GovernedScope{{Repository: "conveyor", Paths: paths}}
	}
	for name, links := range map[string]core.DecisionLinks{
		"empty":                   {RequirementIDs: []string{}, Governs: []core.GovernedScope{}},
		"missing requirement":     {RequirementIDs: []string{"req-scope-missing"}},
		"unconfirmed requirement": {RequirementIDs: []string{draft.ID}},
		"archived requirement":    {RequirementIDs: []string{archived.ID}},
		"malformed requirement":   {RequirementIDs: []string{"req/other"}},
		"unknown repository":      {Governs: []core.GovernedScope{{Repository: "elsewhere", Paths: []string{"**"}}}},
		"no path":                 {Governs: path()},
		"absolute path":           {Governs: path("/etc/**")},
		"escaping path":           {Governs: path("a/../../b")},
		"malformed glob":          {Governs: path("src/[ab]")},
		"valid and missing":       {RequirementIDs: []string{w.requirement, "req-scope-missing"}, Governs: path("web/**")},
		"valid and escaping":      {RequirementIDs: []string{w.requirement}, Governs: path("web/**", "../out")},
	} {
		if _, err := w.st.SetDecisionScope(w.person, decision.ID, links); !errors.Is(err, store.ErrDecisionInvalid) {
			t.Errorf("%s: error=%v, want an invalid decision", name, err)
		}
	}

	pending := w.decision("Pending scope " + core.NewTaskID())
	pending.Origin = core.DecisionOriginOperator
	pending, err = w.st.ProposeDecision(w.ctx, pending)
	requireOK(t, err)
	dismissed := w.decision("Dismissed scope " + core.NewTaskID())
	dismissed.Origin = core.DecisionOriginOperator
	dismissed, err = w.st.ProposeDecision(w.ctx, dismissed)
	requireOK(t, err)
	_, err = w.st.DismissDecision(w.ctx, dismissed.ID)
	requireOK(t, err)
	replaced := w.initialDecision(t, "Replaced scope "+core.NewTaskID())
	successor := w.decision("Replaces the scope " + core.NewTaskID())
	successor.Origin, successor.Supersedes = core.DecisionOriginOperator, replaced.ID
	successor, err = w.st.ProposeDecision(w.person, successor)
	requireOK(t, err)
	_, err = w.st.ConfirmDecision(w.person, successor.ID)
	requireOK(t, err)
	valid := core.DecisionLinks{Governs: path("web/**")}
	for _, inactive := range []core.Decision{pending, dismissed, replaced} {
		before := w.read(t, inactive.ID)
		if _, err := w.st.SetDecisionScope(w.person, inactive.ID, valid); !errors.Is(err, store.ErrDecisionScopeInactive) {
			t.Errorf("%s (%s): error=%v, want a decision not in effect", inactive.ID, before.Status, err)
		}
		if after := w.read(t, inactive.ID); !after.Links().Equal(before.Links()) || len(w.scopeEvents(t, inactive.ID)) != 0 {
			t.Errorf("a refused change of %s changed %+v", inactive.ID, after)
		}
	}

	for name, actor := range map[string]store.Actor{"system": store.SystemActor(), "agent": {ID: "agent:one", Role: core.ActorAgent}} {
		if _, err := w.st.SetDecisionScope(store.WithActor(w.ctx, actor), decision.ID, valid); !errors.Is(err, store.ErrDecisionAuthority) {
			t.Errorf("%s changed the links: %v", name, err)
		}
	}
	_, err = w.st.SetDecisionScope(w.person, "DEC-99999", valid)
	requireDecisionError(t, err, store.ErrNotFound)
	if _, err = w.st.SetDecisionScope(store.WithWorkspace(w.person, "decision-elsewhere"), decision.ID, valid); err == nil {
		t.Fatal("another workspace changed the links")
	}
	if got := w.read(t, decision.ID); !got.Links().Equal(kept) {
		t.Fatalf("refused changes left links %+v, want %+v", got.Links(), kept)
	}
	if events := w.scopeEvents(t, decision.ID); len(events) != 0 {
		t.Fatalf("refused changes recorded %+v", events)
	}
}

// scopeChangeRace runs a link change beside the confirmation that replaces the
// decision. Either the change lands first and the replaced record keeps it, or
// the replacement lands first and the change is refused. Neither act fails
// otherwise, and no change is lost half-way.
func (w *decisionWorld) scopeChangeRace(t *testing.T) {
	links := core.DecisionLinks{Governs: []core.GovernedScope{{Repository: "conveyor", Paths: []string{"internal/race/**"}}}}
	for range 4 {
		prior := w.initialDecision(t, "Raced scope "+core.NewTaskID())
		successor := w.decision("Replaces the raced scope " + prior.ID)
		successor.Origin, successor.Supersedes = core.DecisionOriginOperator, prior.ID
		successor, err := w.st.ProposeDecision(w.person, successor)
		requireOK(t, err)
		var group sync.WaitGroup
		var scopeErr, confirmErr error
		var answered core.Decision
		group.Add(2)
		go func() { defer group.Done(); answered, scopeErr = w.st.SetDecisionScope(w.person, prior.ID, links) }()
		go func() { defer group.Done(); _, confirmErr = w.st.ConfirmDecision(w.person, successor.ID) }()
		group.Wait()
		requireOK(t, confirmErr)
		after := w.read(t, prior.ID)
		if after.SupersededBy != successor.ID {
			t.Fatalf("the replacement did not land: %+v", after)
		}
		switch events := w.scopeEvents(t, prior.ID); {
		case scopeErr == nil:
			// The answer shows the decision as the change saved it, still in
			// effect, even when the replacement commits before it returns.
			if !after.Links().Equal(links) || len(events) != 1 || !answered.Links().Equal(links) || !answered.IsActive() {
				t.Fatalf("the change won but links=%+v answer=%+v events=%+v", after.Links(), answered, events)
			}
		case errors.Is(scopeErr, store.ErrDecisionScopeInactive):
			if !after.Links().Equal(prior.Links()) || len(events) != 0 {
				t.Fatalf("the change lost but links=%+v events=%+v", after.Links(), events)
			}
		default:
			t.Fatalf("link change error=%v", scopeErr)
		}
	}
}

// scopeChangeOverlap runs several link changes of one decision at once. Each
// answer must hold the links that its own request saved, as its own event
// records them, even when another change commits before the answer returns.
func (w *decisionWorld) scopeChangeOverlap(t *testing.T) {
	const writers = 6
	for round := range 3 {
		decision := w.initialDecision(t, fmt.Sprintf("Overlapping scope %d %s", round, core.NewTaskID()))
		requests := make([]core.DecisionLinks, writers)
		answers := make([]core.Decision, writers)
		errs := make([]error, writers)
		for i := range requests {
			requests[i] = core.DecisionLinks{Governs: []core.GovernedScope{{Repository: "conveyor", Paths: []string{fmt.Sprintf("internal/overlap%d/**", i)}}}}
		}
		start := make(chan struct{})
		var group sync.WaitGroup
		for i := range requests {
			group.Add(1)
			go func() {
				defer group.Done()
				<-start
				answers[i], errs[i] = w.st.SetDecisionScope(w.person, decision.ID, requests[i])
			}()
		}
		close(start)
		group.Wait()
		events := w.scopeEvents(t, decision.ID)
		if len(events) != writers {
			t.Fatalf("round %d: %d link change events, want %d", round, len(events), writers)
		}
		for i := range requests {
			requireOK(t, errs[i])
			if answers[i].ID != decision.ID || !answers[i].Links().Equal(requests[i]) {
				t.Fatalf("round %d: request %d saved %+v but answered %+v", round, i, requests[i], answers[i].Links())
			}
			own := 0
			for _, event := range events {
				if event.Current.Equal(requests[i]) {
					own++
				}
			}
			if own != 1 {
				t.Fatalf("round %d: request %d has %d events of its own", round, i, own)
			}
		}
		// The events form one chain, each starting from the links the one
		// before it saved, and the last one holds the stored links.
		previous := decision.Links()
		for i, event := range events {
			if !event.Previous.Equal(previous) {
				t.Fatalf("round %d: event %d starts from %+v, want %+v", round, i, event.Previous, previous)
			}
			previous = event.Current
		}
		requireLinks(t, "stored after the overlap", w.read(t, decision.ID), previous)
	}
}
