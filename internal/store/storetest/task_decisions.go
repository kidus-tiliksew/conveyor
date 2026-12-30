package storetest

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

const statedEffects = "Fixture reasons.\n\n## Effects\n\n- Requirements: None. No confirmed requirement changes for req-task-decisions.\n- Cost: None. No money is spent for req-task-decisions.\n- Data access: None. Nobody gains or loses access to data for req-task-decisions.\n- Irreversible acts: None. A later commit restores the present state without loss for req-task-decisions."

// taskDecisionWorld judges with the stored modes and the server's own safety
// assessment. No case binds a policy source.
type taskDecisionWorld struct {
	*decisionWorld
	human context.Context
}

// runTaskDecisions proves the whole path of a decision that a session records:
// the submission, the verdict, a narrowed mode, and the merge.
func runTaskDecisions(t *testing.T, x Fixture) {
	w := &taskDecisionWorld{decisionWorld: &decisionWorld{t: t, x: x, st: x.Backend, ctx: x.Context, requirement: "req-task-decisions"},
		human: store.WithActor(x.Context, store.Actor{ID: "user:mode", Role: core.ActorHuman})}
	w.person = store.WithActor(x.Context, store.Actor{ID: "user:adopter", Role: core.ActorUser})
	w.allowed = w.policy(core.DecisionPolicy{Modes: core.DecisionModes{Workspace: core.DecisionModeProductOnly}, SafetyAssessed: true})
	document, version, err := w.st.CreateRequirement(w.ctx, core.Requirement{ID: w.requirement, Title: "Task decisions"}, core.RequirementVersion{
		Content: "# Task decisions", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Keep choices."}}, Origin: core.RequirementOriginOperator})
	requireOK(t, err)
	_, _, err = w.st.ConfirmRequirementVersion(w.ctx, document.ID, version.Version)
	requireOK(t, err)
	for _, run := range []struct {
		name string
		run  func(*taskDecisionWorld, *testing.T)
	}{
		{"SubmissionModes", (*taskDecisionWorld).submissionModes},
		{"SubmissionIsAtomic", (*taskDecisionWorld).submissionIsAtomic},
		{"PlanSubmission", (*taskDecisionWorld).planSubmission},
		{"VerdictCoverage", (*taskDecisionWorld).verdictCoverage},
		{"EffectiveApprovals", (*taskDecisionWorld).effectiveApprovals},
		{"MergeChecksEffects", (*taskDecisionWorld).mergeChecksEffects},
		{"NarrowedModes", (*taskDecisionWorld).narrowedModes},
		{"NarrowedByCrateMove", (*taskDecisionWorld).narrowedByCrateMove},
		{"UnreviewedAdoption", (*taskDecisionWorld).unreviewedAdoption},
		{"ModeChangeWaitsForMerge", (*taskDecisionWorld).modeChangeWaitsForMerge},
		{"RecordRacesNarrowing", (*taskDecisionWorld).recordRacesNarrowing},
	} {
		t.Run(run.name, func(t *testing.T) { run.run(w, t) })
	}
}

func (w *taskDecisionWorld) choice(statement string) core.Decision {
	decision := w.decision(statement)
	decision.Context = statedEffects
	return decision
}

func (w *taskDecisionWorld) architecture(statement string) core.Decision {
	decision := w.choice(statement)
	decision.Kind, decision.TargetState, decision.TransitionRules, decision.RollbackPlan = core.DecisionArchitecture, "One module.", "Move callers first.", "Restore the old module."
	return decision
}

func (w *taskDecisionWorld) setMode(t *testing.T, scope store.DecisionModeScope, id string, mode core.DecisionMode) {
	t.Helper()
	_, err := w.st.SetDecisionMode(w.human, store.DecisionModeTarget{Scope: scope, ID: id}, mode)
	requireOK(t, err)
}

// submit hands the order to review with decisions, as the service does.
func (w *taskDecisionWorld) submit(ctx context.Context, order core.WorkOrder, claim store.ClaimBinding, decisions ...core.Decision) error {
	order.State, order.HeadSHA = core.WorkOrderSubmitted, seatFixtureHead
	_, err := taskops.ExecuteWorkOrder(ctx, w.st, order.TaskID, core.WorkOrderCmdSubmitForReview, func(lease taskops.TaskLease) (core.Job, error) {
		return w.st.SubmitImplementationCommand(ctx, lease, store.ImplementationSubmission{Order: order, EndedAt: time.Now().UTC(),
			Decisions: &taskops.DecisionBatch{WorkOrderID: claim.WorkOrderID, SessionID: claim.SessionID, ClaimantID: claim.ClaimantID, Decisions: decisions}})
	})
	return err
}

// submitted records decisions on a new task in mode and returns the task.
func (w *taskDecisionWorld) submitted(t *testing.T, mode core.DecisionMode, decisions ...core.Decision) (string, []core.Decision) {
	t.Helper()
	order, request := w.claim(t, core.StageImplement)
	w.setMode(t, store.DecisionModeTask, order.TaskID, mode)
	requireOK(t, w.submit(w.ctx, order, request.Claim, decisions...))
	return order.TaskID, w.pending(t, order.TaskID, len(decisions))
}

func (w *taskDecisionWorld) pending(t *testing.T, taskID string, want int) []core.Decision {
	t.Helper()
	pending, err := w.st.ListTaskPendingDecisions(w.ctx, taskID)
	requireOK(t, err)
	if len(pending) != want {
		t.Fatalf("task %s has %d pending decisions, want %d", taskID, len(pending), want)
	}
	return pending
}

func (w *taskDecisionWorld) needsPerson(t *testing.T, taskID string) []string {
	t.Helper()
	state, err := w.st.GetTaskDecisionState(w.ctx, taskID)
	requireOK(t, err)
	return state.ConfirmationRequired
}

func (w *taskDecisionWorld) submissionModes(t *testing.T) {
	taskID, recorded := w.submitted(t, core.DecisionModeAuto, w.choice("Keep one parser."), w.choice("Keep one cache."))
	requireDecisionState(t, recorded[0], core.DecisionProposed, core.DecisionPending, core.DecisionFactory, core.DecisionFactory)
	events, err := w.st.ListEvents(w.ctx, taskID)
	requireOK(t, err)
	if ids := store.SubmittedTaskDecisions(events, taskID+"-implement-1"); !slices.Equal(ids, []string{recorded[0].ID, recorded[1].ID}) {
		t.Fatalf("receipt=%v", ids)
	}
	w.submitted(t, core.DecisionModeProductOnly, w.architecture("Split the store."))

	unstated := w.choice("No effects stated.")
	unstated.Context = "Safe, trust me."
	bought := w.choice("Use the paid tier.")
	reached := w.choice("Stated reach.")
	reached.Context = "## Effects\n\n- Requirements: None. No confirmed requirement changes for req-task-decisions.\n- Cost: None. No money is spent for req-task-decisions.\n- Data access: Guests read the list.\n- Irreversible acts: None. A later commit restores the present state without loss for req-task-decisions."
	for name, test := range map[string]struct {
		mode     core.DecisionMode
		decision core.Decision
	}{
		"ask":               {core.DecisionModeAsk, w.choice("Asked.")},
		"unset":             {"", w.choice("Unset.")},
		"auto architecture": {core.DecisionModeAuto, w.architecture("Auto split.")},
		"no evidence":       {core.DecisionModeProductOnly, unstated},
		"cost in the text":  {core.DecisionModeProductOnly, bought},
		"stated effect":     {core.DecisionModeProductOnly, reached},
	} {
		order, request := w.claim(t, core.StageImplement)
		w.setMode(t, store.DecisionModeTask, order.TaskID, test.mode)
		if err := w.submit(w.ctx, order, request.Claim, test.decision); !errors.Is(err, store.ErrDecisionAuthority) {
			t.Errorf("%s: error=%v", name, err)
		}
		w.requireStillClaimed(t, order)
	}

	// Review, verification and an ended or foreign claim record nothing.
	order, request := w.claim(t, core.StageImplement)
	w.setMode(t, store.DecisionModeTask, order.TaskID, core.DecisionModeProductOnly)
	foreign := request.Claim
	foreign.SessionID = "another-session"
	if err := w.submit(w.ctx, order, foreign, w.choice("Foreign.")); !errors.Is(err, store.ErrWorkOrderClaimUnauthorized) {
		t.Fatalf("foreign claim: %v", err)
	}
	w.requireStillClaimed(t, order)
	requireOK(t, w.submit(w.ctx, order, request.Claim))
	request.Decision = w.choice("After the submission.")
	if _, err := w.st.RecordTaskDecision(w.ctx, request); err == nil {
		t.Fatal("a completed claim recorded a decision")
	}
	w.pending(t, order.TaskID, 0)
}

func (w *taskDecisionWorld) requireStillClaimed(t *testing.T, order core.WorkOrder) {
	t.Helper()
	stored, err := w.st.GetWorkOrder(w.ctx, order.ID)
	requireOK(t, err)
	if stored.State != core.WorkOrderClaimed {
		t.Fatalf("a refused submission left order %s %s", order.ID, stored.State)
	}
	w.pending(t, order.TaskID, 0)
}

// submissionIsAtomic sends a good decision with one that only the transaction
// can refuse.
func (w *taskDecisionWorld) submissionIsAtomic(t *testing.T) {
	owned := w.initialDecision(t, "A person takes this.")
	_, err := w.st.AdoptDecision(w.person, owned.ID)
	requireOK(t, err)
	missing := w.choice("Names no requirement.")
	missing.RequirementIDs = []string{"req-does-not-exist"}
	missing.Context = strings.ReplaceAll(statedEffects, w.requirement, "req-does-not-exist")
	human := w.choice("Replaces a person's choice.")
	human.Supersedes = owned.ID
	repeated := w.choice("Said twice.")
	for name, test := range map[string]struct {
		decisions []core.Decision
		want      error
	}{
		"missing requirement": {[]core.Decision{w.choice("Good one."), missing}, store.ErrDecisionInvalid},
		"human predecessor":   {[]core.Decision{w.choice("Good two."), human}, store.ErrDecisionHumanOwned},
		"repeated":            {[]core.Decision{repeated, repeated}, store.ErrDecisionInvalid},
		"too large": {[]core.Decision{func() core.Decision {
			d := w.choice("Large.")
			d.AlternativesRejected = strings.Repeat("x", store.MaxTaskDecisionText)
			return d
		}()}, store.ErrDecisionInvalid},
	} {
		order, request := w.claim(t, core.StageImplement)
		w.setMode(t, store.DecisionModeTask, order.TaskID, core.DecisionModeProductOnly)
		if err := w.submit(w.ctx, order, request.Claim, test.decisions...); !errors.Is(err, test.want) {
			t.Errorf("%s: error=%v, want %v", name, err, test.want)
		}
		w.requireStillClaimed(t, order)
	}

	// A failure after the decisions were written takes them back with the rest.
	late, lateRequest := w.claim(t, core.StageImplement)
	w.setMode(t, store.DecisionModeTask, late.TaskID, core.DecisionModeAuto)
	failing := late
	failing.State, failing.HeadSHA = core.WorkOrderSubmitted, seatFixtureHead
	_, err = taskops.ExecuteWorkOrder(w.ctx, w.st, late.TaskID, core.WorkOrderCmdSubmitForReview, func(lease taskops.TaskLease) (core.Job, error) {
		return w.st.SubmitImplementationCommand(w.ctx, lease, store.ImplementationSubmission{Order: failing, EndedAt: time.Now().UTC(),
			FindingDispositions: []core.FindingDisposition{{FindingID: "missing-finding", Status: core.FindingDispositionFixed, CommitSHA: seatFixtureHead, Evidence: "none"}},
			Decisions:           &taskops.DecisionBatch{WorkOrderID: late.ID, SessionID: lateRequest.Claim.SessionID, ClaimantID: lateRequest.Claim.ClaimantID, Decisions: []core.Decision{w.choice("Rolled back.")}}})
	})
	if err == nil {
		t.Fatal("a submission with an unknown finding succeeded")
	}
	w.requireStillClaimed(t, late)
	events, err := w.st.ListEvents(w.ctx, late.TaskID)
	requireOK(t, err)
	if ids := store.SubmittedTaskDecisions(events, late.ID); len(ids) != 0 {
		t.Fatalf("a failed submission kept its receipt: %v", ids)
	}

	// A decision that the task already holds is reused, and a valid factory
	// replacement is stored beside it.
	prior := w.initialDecision(t, "Factory choice to replace.")
	order, request := w.claim(t, core.StageImplement)
	w.setMode(t, store.DecisionModeTask, order.TaskID, core.DecisionModeAuto)
	request.Decision = w.choice("Recorded before.")
	first, err := w.st.RecordTaskDecision(w.ctx, request)
	requireOK(t, err)
	replacement := w.choice("The replacement.")
	replacement.Supersedes = prior.ID
	requireOK(t, w.submit(w.ctx, order, request.Claim, w.choice("Recorded before."), replacement))
	pending := w.pending(t, order.TaskID, 2)
	if pending[0].ID != first.ID || pending[1].Supersedes != prior.ID || !w.read(t, prior.ID).IsActive() {
		t.Fatalf("pending=%+v", pending)
	}

	// A reused choice counts once toward the size of the pending set.
	sized := func(statement string, size int) core.Decision {
		decision := w.choice(statement)
		decision.AlternativesRejected = strings.Repeat("x", size)
		return decision
	}
	large := sized("Large and recorded before.", store.MaxTaskDecisionText/2+1024)
	order, request = w.claim(t, core.StageImplement)
	w.setMode(t, store.DecisionModeTask, order.TaskID, core.DecisionModeAuto)
	request.Decision = large
	_, err = w.st.RecordTaskDecision(w.ctx, request)
	requireOK(t, err)
	if err = w.submit(w.ctx, order, request.Claim, large, sized("Too much beside it.", store.MaxTaskDecisionText/2)); !errors.Is(err, store.ErrDecisionInvalid) {
		t.Fatalf("a batch over the limit: %v", err)
	}
	w.pending(t, order.TaskID, 1)
	requireOK(t, w.submit(w.ctx, order, request.Claim, large, sized("Small beside it.", 1024)))
	w.pending(t, order.TaskID, 2)
}

func (w *taskDecisionWorld) planSubmission(t *testing.T) {
	submit := func(order core.WorkOrder, claim store.ClaimBinding, decision core.Decision) error {
		_, err := taskops.New(w.st).Perform(w.ctx, order.TaskID, taskops.Command{
			Kind: core.TaskGateSpec, RecoveryStage: core.StageImplement, ProjectStages: true,
			PlanState:   &taskops.PlanStateMove{To: core.PlanAwaitingApproval, Cause: core.PlanCausePlanSubmitted},
			PlanVersion: &core.SpecVersion{Content: planRiskPlan("", ""), Acceptance: []byte(`[]`), Decomposition: []byte(`[]`), Agent: "codex", Model: "planner"},
			Decisions:   &taskops.DecisionBatch{WorkOrderID: claim.WorkOrderID, SessionID: claim.SessionID, ClaimantID: claim.ClaimantID, Decisions: []core.Decision{decision}},
		})
		return err
	}
	order, request := w.claim(t, core.StageSpec)
	requireDecisionError(t, submit(order, request.Claim, w.choice("Planned under Ask.")), store.ErrDecisionAuthority)
	if _, exists, err := w.st.GetLatestSpecVersion(w.ctx, order.TaskID); err != nil || exists {
		t.Fatalf("a refused decision left a plan version: exists=%t err=%v", exists, err)
	}
	w.requireStillClaimed(t, order)
	w.setMode(t, store.DecisionModeTask, order.TaskID, core.DecisionModeAuto)
	requireOK(t, submit(order, request.Claim, w.choice("Planned under Auto.")))
	if _, exists, err := w.st.GetLatestSpecVersion(w.ctx, order.TaskID); err != nil || !exists {
		t.Fatalf("the plan version is missing: %v", err)
	}
	w.pending(t, order.TaskID, 1)
	// The task left the plan stage, so the transition refuses after the
	// decision of this command was judged and written.
	if err := submit(order, request.Claim, w.choice("Planned too late.")); err == nil {
		t.Fatal("a second plan was recorded at the approval gate")
	}
	w.pending(t, order.TaskID, 1)
}

func (w *taskDecisionWorld) verdictCoverage(t *testing.T) {
	taskID, recorded := w.submitted(t, core.DecisionModeAuto, w.choice("Judged one."), w.choice("Judged two."))
	order := w.openRound(t, taskID, 1)[0]
	session := ffClaim(t, w.x, order)
	accepted := w.coverage(t, taskID, core.DecisionAccepted)
	rejected := slices.Clone(accepted)
	rejected[1].Judgment = core.DecisionRejected
	silent := slices.Clone(accepted)
	silent[0].Summary = " "
	unknown := append(slices.Clone(accepted), core.DecisionCoverage{DecisionID: "DEC-9999", Judgment: core.DecisionAccepted, Summary: "Not here."})
	for name, coverage := range map[string][]core.DecisionCoverage{
		"none": nil, "one missing": accepted[:1], "unknown": unknown, "repeated": append(slices.Clone(accepted), accepted[0]),
		"rejected on approve": rejected, "no summary": silent,
	} {
		decision := ffDecision(order, "approve", session)
		decision.DecisionCoverage = coverage
		if err := ffAccept(w.x, decision); err == nil {
			t.Fatalf("%s: the verdict was accepted", name)
		}
		if stored := ffOrder(t, w.x, order.ID); stored.State != core.WorkOrderClaimed {
			t.Fatalf("%s: a refused verdict left the seat %s", name, stored.State)
		}
	}
	// A verdict that requests changes judges the choices but clears none.
	decision := ffDecision(order, "changes_requested", session)
	decision.DecisionCoverage = rejected
	requireOK(t, ffAccept(w.x, decision))
	state, err := w.st.GetTaskDecisionState(w.ctx, taskID)
	requireOK(t, err)
	if len(state.Reviewed) != 0 || len(state.Pending) != 2 {
		t.Fatalf("state after a request for changes=%+v", state)
	}
	// The dismissed choice leaves the set, and the next round judges the rest.
	_, err = w.st.DismissDecision(w.person, recorded[1].ID)
	requireOK(t, err)
	next := w.openRound(t, taskID, 2)[0]
	decision = ffDecision(next, "approve", ffClaim(t, w.x, next))
	decision.DecisionCoverage = accepted
	if err = ffAccept(w.x, decision); err == nil {
		t.Fatal("a verdict over the old set was accepted")
	}
	decision.DecisionCoverage = accepted[:1]
	requireOK(t, ffAccept(w.x, decision))
	requireOK(t, w.perform(w.ctx, taskID, core.TaskMergeConfirm))
	if !w.read(t, recorded[0].ID).IsActive() || w.read(t, recorded[1].ID).Status != core.DecisionDismissed {
		t.Fatal("the merge did not settle exactly the reviewed choice")
	}
}

// mergeChecksEffects records choices whose Effects lines describe an effect
// after "None", as an older check could have let them in. The merge judges them
// again and refuses until a person adopts the choice.
func (w *taskDecisionWorld) mergeChecksEffects(t *testing.T) {
	for name, line := range map[string][2]string{
		"spending":   {"No money is spent for req-task-decisions.", "The summary costs 500 USD annually."},
		"access":     {"Nobody gains or loses access to data for req-task-decisions.", "Guests can now read every summary."},
		"unfamiliar": {"No money is spent for req-task-decisions.", "The summary stays as it is today."},
	} {
		decision := w.choice("Let in with " + name + ".")
		decision.Context = strings.Replace(decision.Context, line[0], line[1], 1)
		if decision.Context == statedEffects {
			t.Fatalf("%s: the fixture has no line to replace", name)
		}
		taskID, recorded := w.record(t, decision)
		w.setMode(t, store.DecisionModeTask, taskID, core.DecisionModeProductOnly)
		w.approve(t, taskID)
		requireDecisionError(t, store.CheckTaskDecisionsMerge(w.ctx, w.st, w.task(t, taskID)), store.ErrDecisionAuthority)
		requireDecisionError(t, w.perform(w.ctx, taskID, core.TaskMergeConfirm), store.ErrDecisionAuthority)
		if w.task(t, taskID).State != core.TaskApproved || w.read(t, recorded.ID).Status != core.DecisionProposed {
			t.Fatalf("%s: a refused merge changed the task or its decision", name)
		}
		_, err := w.st.AdoptDecision(w.person, recorded.ID)
		requireOK(t, err)
		requireOK(t, w.perform(w.ctx, taskID, core.TaskMergeConfirm))
	}
}

// openSeats opens a round of two seats on the task. carried names a seat whose
// earlier approval the round keeps, so only the other seat gets an order.
func (w *taskDecisionWorld) openSeats(t *testing.T, taskID string, round int, carried ...core.CarriedSeatApproval) []core.WorkOrder {
	t.Helper()
	jobs, orders := seatMembers(taskID, round, 2)
	for _, seat := range carried {
		jobs = slices.DeleteFunc(jobs, func(job core.Job) bool { return job.ID == orders[seat.SeatIndex-1].ID })
		orders = slices.DeleteFunc(orders, func(order core.WorkOrder) bool { return order.ReviewSeat == seat.SeatIndex })
	}
	requireOK(t, createSeatRound(w.x, taskID, store.ReviewRoundSeatResolution{SeatCount: 2, Source: store.ReviewSeatSourceMinimum, MinimumSeatCount: 2, FloorSeatCount: 2, CarriedSeats: carried}, jobs, orders))
	return orders
}

func (w *taskDecisionWorld) answer(t *testing.T, order core.WorkOrder, verdict string, judgment core.DecisionJudgment) {
	t.Helper()
	decision := ffDecision(order, verdict, ffClaim(t, w.x, order))
	decision.DecisionCoverage = w.coverage(t, order.TaskID, judgment)
	requireOK(t, ffAccept(w.x, decision))
}

// effectiveApprovals shows that one approval of a failed round is no evidence
// for a merge, even when the task reaches the approved state, and that the same
// approval counts once a later round carries it.
func (w *taskDecisionWorld) effectiveApprovals(t *testing.T) {
	twoSeats := func() (core.WorkOrder, store.ClaimBinding) {
		task := newAggregateTask(t, w.x, core.StageImplement)
		task.ID = fixtureTaskID()
		task.Branch = "conveyor/task-" + task.ID
		task.SetupContract.Review.Seats = make([]config.ReviewSeat, 2)
		requireOK(t, w.st.CreateTask(w.ctx, task))
		job := core.Job{ID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
		_, err := CreateStageWorkOrder(w.ctx, w.st, job, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: job.Stage, State: core.WorkOrderQueued, QueueEnteredAt: task.CreatedAt, QueueDeadline: task.CreatedAt.Add(time.Hour), CreatedAt: task.CreatedAt})
		requireOK(t, err)
		claim := store.ClaimBinding{WorkOrderID: job.ID, SessionID: job.ID + "-session", ClaimantID: "run:decider"}
		order, err := ClaimWorkOrder(w.ctx, w.st, job.ID, core.WorkOrderClaim{ClaimantID: claim.ClaimantID, OwnerUserID: "decider", SessionID: claim.SessionID, ClientToken: claim.SessionID + "-token", Lease: time.Hour, ExecutionTimeout: time.Hour})
		requireOK(t, err)
		return order, claim
	}
	order, claim := twoSeats()
	taskID := order.TaskID
	w.setMode(t, store.DecisionModeTask, taskID, core.DecisionModeAuto)
	requireOK(t, w.submit(w.ctx, order, claim, w.choice("Judged by one seat.")))
	recorded := w.pending(t, taskID, 1)[0]
	first := w.openSeats(t, taskID, 1)
	w.answer(t, first[0], "approve", core.DecisionAccepted)
	w.answer(t, first[1], "changes_requested", core.DecisionRejected)

	requireUnreviewed := func(label string, command core.TaskCommand) {
		t.Helper()
		state, err := w.st.GetTaskDecisionState(w.ctx, taskID)
		requireOK(t, err)
		if len(state.Reviewed) != 0 {
			t.Fatalf("%s: one old approval counts as a review: %v", label, state.Reviewed)
		}
		requireDecisionError(t, store.CheckTaskDecisionsMerge(w.ctx, w.st, w.task(t, taskID)), store.ErrDecisionReview)
		requireDecisionError(t, w.perform(w.ctx, taskID, command), store.ErrDecisionReview)
		if w.task(t, taskID).State == core.TaskMerged || w.read(t, recorded.ID).Status != core.DecisionProposed {
			t.Fatalf("%s: a refused merge changed the task or its decision", label)
		}
	}
	requireUnreviewed("failed round", core.TaskMergeRecover)

	carried := core.CarriedSeatApproval{SeatIndex: 1, ApprovedHeadSHA: seatFixtureHead, CarriedFromRound: 1, ReviewWorkOrderID: first[0].ID}
	second := w.openSeats(t, taskID, 2, carried)
	requireUnreviewed("open round", core.TaskMergeRecover)
	// The task is approved without a verdict of the open seat, as a recovery
	// that trusts older evidence would leave it.
	recovered, recoveredClaim := twoSeats()
	w.setMode(t, store.DecisionModeTask, recovered.TaskID, core.DecisionModeAuto)
	requireOK(t, w.submit(w.ctx, recovered, recoveredClaim, w.choice("Recovered on old evidence.")))
	w.answer(t, w.openSeats(t, recovered.TaskID, 1)[0], "approve", core.DecisionAccepted)
	requireOK(t, w.perform(w.ctx, recovered.TaskID, core.TaskReviewAccept))
	requireDecisionError(t, store.CheckTaskDecisionsMerge(w.ctx, w.st, w.task(t, recovered.TaskID)), store.ErrDecisionReview)
	requireDecisionError(t, w.perform(w.ctx, recovered.TaskID, core.TaskMergeConfirm), store.ErrDecisionReview)

	w.answer(t, second[0], "approve", core.DecisionAccepted)
	state, err := w.st.GetTaskDecisionState(w.ctx, taskID)
	requireOK(t, err)
	if !slices.Equal(state.Reviewed, []string{recorded.ID}) {
		t.Fatalf("the carried approval does not count: %v", state.Reviewed)
	}
	requireOK(t, w.perform(w.ctx, taskID, core.TaskMergeConfirm))
	if !w.read(t, recorded.ID).IsActive() {
		t.Fatal("the reviewed choice did not take effect")
	}
}

// narrowedModes narrows each level in turn. Only a choice that the new mode of
// its own task refuses needs a person, and a later wider mode does not clear it.
func (w *taskDecisionWorld) narrowedModes(t *testing.T) {
	workspace := w.x.Workspace
	crate, err := w.st.CreateCrate(w.human, store.CrateInput{Name: "Narrowed"})
	requireOK(t, err)
	record := func(crateID string) (string, core.Decision, core.Decision) {
		order, request := w.claim(t, core.StageImplement)
		if crateID != "" {
			_, err := w.st.SetTaskCrate(w.human, order.TaskID, crateID, nil)
			requireOK(t, err)
		}
		requireOK(t, w.submit(w.ctx, order, request.Claim, w.choice("Routine of "+order.TaskID), w.architecture("Structure of "+order.TaskID)))
		pending := w.pending(t, order.TaskID, 2)
		return order.TaskID, pending[0], pending[1]
	}
	w.setMode(t, store.DecisionModeWorkspace, workspace, core.DecisionModeProductOnly)
	defer w.setMode(t, store.DecisionModeWorkspace, workspace, core.DecisionModeAsk)
	plain, routine, structure := record("")
	member, memberRoutine, memberStructure := record(crate.ID)
	kept, _, _ := record("")
	w.setMode(t, store.DecisionModeTask, kept, core.DecisionModeProductOnly)
	w.setMode(t, store.DecisionModeCrate, crate.ID, core.DecisionModeProductOnly)
	for _, taskID := range []string{plain, member, kept} {
		w.approve(t, taskID)
	}

	w.setMode(t, store.DecisionModeWorkspace, workspace, core.DecisionModeAuto)
	if got := w.needsPerson(t, plain); !slices.Equal(got, []string{structure.ID}) {
		t.Fatalf("workspace narrowing marked %v, want %s", got, structure.ID)
	}
	if a, b := w.needsPerson(t, member), w.needsPerson(t, kept); len(a)+len(b) != 0 {
		t.Fatalf("overridden tasks were marked: %v %v", a, b)
	}
	requireDecisionError(t, w.perform(w.ctx, plain, core.TaskMergeConfirm), store.ErrDecisionAuthority)
	w.setMode(t, store.DecisionModeWorkspace, workspace, core.DecisionModeProductOnly)
	err = store.CheckTaskDecisionsMerge(w.ctx, w.st, w.task(t, plain))
	requireDecisionError(t, err, store.ErrDecisionAuthority)
	var blocked *store.TaskDecisionsBlockedError
	if !errors.As(err, &blocked) || len(blocked.Blocked) != 1 || blocked.Blocked[0].ID != structure.ID || !blocked.Blocked[0].Adoptable {
		t.Fatalf("a wider mode cleared the demand: %v", err)
	}
	w.requireEvents(t, structure.ID, store.DecisionConfirmationEvent, 1)
	_, err = w.st.AdoptDecision(w.person, structure.ID)
	requireOK(t, err)
	if w.read(t, structure.ID).IsActive() {
		t.Fatal("an adoption put the choice into effect before the merge")
	}
	requireOK(t, w.perform(w.ctx, plain, core.TaskMergeConfirm))
	if !w.read(t, routine.ID).IsActive() || !w.read(t, structure.ID).IsActive() || w.read(t, structure.ID).AuthorKind != core.DecisionFactory {
		t.Fatal("the merge did not settle the adopted choice")
	}

	// The crate narrows, then the removed override of the crate widens again.
	w.setMode(t, store.DecisionModeCrate, crate.ID, core.DecisionModeAsk)
	if got := w.needsPerson(t, member); !slices.Equal(got, []string{memberRoutine.ID, memberStructure.ID}) {
		t.Fatalf("crate narrowing marked %v", got)
	}
	w.setMode(t, store.DecisionModeCrate, crate.ID, "")
	for _, id := range []string{memberRoutine.ID, memberStructure.ID} {
		requireDecisionError(t, w.perform(w.ctx, member, core.TaskMergeConfirm), store.ErrDecisionAuthority)
		_, err = w.st.DismissDecision(w.person, id)
		requireOK(t, err)
	}
	requireOK(t, w.perform(w.ctx, member, core.TaskMergeConfirm))
	requireDecisionState(t, w.read(t, memberRoutine.ID), core.DecisionDismissed, core.DecisionLapsed, core.DecisionFactory, core.DecisionFactory)

	// The removal of a task override can narrow too.
	w.setMode(t, store.DecisionModeWorkspace, workspace, core.DecisionModeAsk)
	if got := w.needsPerson(t, kept); len(got) != 0 {
		t.Fatalf("the task override did not hold: %v", got)
	}
	w.setMode(t, store.DecisionModeTask, kept, "")
	if got := w.needsPerson(t, kept); len(got) != 2 {
		t.Fatalf("the removed override marked %v", got)
	}
	_, err = (Adapter{w.st}).CancelTask(w.person, core.Intervention{TaskID: kept, Action: core.InterventionCancel, ReasonCode: "not needed"})
	requireOK(t, err)
	w.pending(t, kept, 0)
}

func (w *taskDecisionWorld) narrowedByCrateMove(t *testing.T) {
	crate, err := w.st.CreateCrate(w.human, store.CrateInput{Name: "Asks"})
	requireOK(t, err)
	w.setMode(t, store.DecisionModeWorkspace, w.x.Workspace, core.DecisionModeAuto)
	defer w.setMode(t, store.DecisionModeWorkspace, w.x.Workspace, core.DecisionModeAsk)
	w.setMode(t, store.DecisionModeCrate, crate.ID, core.DecisionModeAsk)
	order, request := w.claim(t, core.StageImplement)
	requireOK(t, w.submit(w.ctx, order, request.Claim, w.choice("Moved with its task.")))
	_, err = w.st.SetTaskCrate(w.human, order.TaskID, crate.ID, nil)
	requireOK(t, err)
	_, err = w.st.ClearTaskCrate(w.human, order.TaskID)
	requireOK(t, err)
	if got := w.needsPerson(t, order.TaskID); len(got) != 1 {
		t.Fatalf("the crate move marked %v", got)
	}
}

// unreviewedAdoption shows that a person's adoption never stands in for the
// review, and that a dismissal clears the merge.
func (w *taskDecisionWorld) unreviewedAdoption(t *testing.T) {
	taskID, recorded := w.submitted(t, core.DecisionModeAuto, w.choice("Adopted without a review."))
	_, err := w.st.AdoptDecision(w.person, recorded[0].ID)
	requireOK(t, err)
	requireDecisionError(t, w.perform(w.ctx, taskID, core.TaskMergeRecover), store.ErrDecisionReview)
	if w.task(t, taskID).State == core.TaskMerged || w.read(t, recorded[0].ID).Status != core.DecisionProposed {
		t.Fatal("a refused merge changed the task or its decision")
	}
	_, err = w.st.DismissDecision(w.person, recorded[0].ID)
	requireOK(t, err)
	requireOK(t, w.perform(w.ctx, taskID, core.TaskMergeRecover))
}

// modeChangeWaitsForMerge holds a merge act open, as a forge call does. Neither
// a mode change nor a crate move finishes until the merge has settled.
func (w *taskDecisionWorld) modeChangeWaitsForMerge(t *testing.T) {
	crate, err := w.st.CreateCrate(w.human, store.CrateInput{Name: "Waits"})
	requireOK(t, err)
	other, _ := w.claim(t, core.StageImplement)
	taskID, recorded := w.submitted(t, core.DecisionModeAuto, w.choice("Merged under Auto."))
	w.approve(t, taskID)
	narrowed, moved := make(chan error, 1), make(chan error, 1)
	requireOK(t, w.st.WithTaskSideEffectLock(w.ctx, taskID, func(ctx context.Context) error {
		return store.WithTaskDecisionReplacements(ctx, w.st, taskID, func(ctx context.Context) error {
			if err := store.CheckTaskDecisionsMerge(ctx, w.st, w.task(t, taskID)); err != nil {
				return err
			}
			go func() {
				_, err := w.st.SetDecisionMode(w.human, store.DecisionModeTarget{Scope: store.DecisionModeWorkspace, ID: w.x.Workspace}, core.DecisionModeAuto)
				narrowed <- err
			}()
			go func() { _, err := w.st.SetTaskCrate(w.human, other.TaskID, crate.ID, nil); moved <- err }()
			select {
			case err := <-narrowed:
				return fmt.Errorf("the mode change did not wait for the merge: %v", err)
			case err := <-moved:
				return fmt.Errorf("the crate move did not wait for the merge: %v", err)
			case <-time.After(300 * time.Millisecond):
			}
			return w.perform(ctx, taskID, core.TaskMergeConfirm)
		})
	}))
	requireOK(t, <-narrowed)
	requireOK(t, <-moved)
	if !w.read(t, recorded[0].ID).IsActive() {
		t.Fatal("the merge did not settle")
	}
	w.setMode(t, store.DecisionModeWorkspace, w.x.Workspace, core.DecisionModeAsk)
}

// recordRacesNarrowing runs a submission beside the mode change that forbids its
// choice. Either the submission is refused, or the choice needs a person.
func (w *taskDecisionWorld) recordRacesNarrowing(t *testing.T) {
	for range 4 {
		order, request := w.claim(t, core.StageImplement)
		w.setMode(t, store.DecisionModeWorkspace, w.x.Workspace, core.DecisionModeAuto)
		done := make(chan error, 1)
		go func() { done <- w.submit(w.ctx, order, request.Claim, w.choice("Raced "+order.TaskID)) }()
		w.setMode(t, store.DecisionModeWorkspace, w.x.Workspace, core.DecisionModeAsk)
		if err := <-done; err != nil {
			requireDecisionError(t, err, store.ErrDecisionAuthority)
			w.requireStillClaimed(t, order)
		} else if got := w.needsPerson(t, order.TaskID); len(got) != 1 {
			t.Fatalf("a choice recorded beside the narrowing needs no person: %v", got)
		}
	}
}
