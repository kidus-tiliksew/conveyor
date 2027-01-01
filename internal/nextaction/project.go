package nextaction

import (
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

type built struct {
	actor, kind string
	judgment    bool
	reason      string
	stall       string
	release     string
	gate        string
	order       *core.WorkOrder
	deadline    *time.Time
	blocked     []BlockerRef
	proposals   []ProposalRef
	checkpoint  string
	class       string
	citations   []core.WorkOrderAuthorityConflictCitation
	variant     string
	// details states each citation, and direction is the suggested recovery
	// direction once every cited item is answered.
	details   []CitationRef
	direction string
}

type rule struct {
	match func(Input) bool
	build func(Input) built
}

// Project applies the precedence rows. The first match wins. Every later
// match is recorded in details.secondary so clients do not recompute it.
func Project(in Input) NextAction {
	if in.Now.IsZero() {
		in.Now = time.Now().UTC()
	}
	// Every row selects its order from the same view, so a record-mode risk
	// order never displaces another open order of the task
	// (component-next-action, The statement).
	in.Orders = SelectableOrders(in.Task, in.Orders)
	// Waiting is never a stop: a stored stale order reads as the queued order
	// the clock returns it to, so no row states a stall, health warning, or
	// operator choice for an order that only waited unclaimed
	// (req-task-lifecycle-and-queue AC-9.4, AC-9.5; component-work-orders
	// invariant 5).
	in.Orders = waitingOrders(in.Orders, in.Now)
	rows := rules()
	var winner *built
	var secondary []Secondary
	for i := range rows {
		if !rows[i].match(in) {
			continue
		}
		built := rows[i].build(in)
		if winner == nil {
			winner = &built
			continue
		}
		secondary = append(secondary, Secondary{Kind: built.kind, ReasonCode: built.reason})
	}
	if winner == nil {
		winner = &built{actor: ActorNone, kind: KindTerminal}
	}
	return finish(in, *winner, secondary)
}

func rules() []rule {
	return []rule{
		{match: terminalTask, build: func(Input) built { return built{actor: ActorNone, kind: KindTerminal} }},
		{match: parkedTriage, build: func(Input) built {
			return built{actor: ActorOperator, kind: KindParked, judgment: true, reason: "triage.park"}
		}},
		{match: parkedFailFinal, build: func(in Input) built {
			return built{actor: ActorOperator, kind: KindDispatchExhausted, reason: "dispatch.fail_final", order: currentOrder(in)}
		}},
		{match: planRiskWait, build: planRiskWaitBuild},
		{match: awaitingGate, build: gateBuild},
		{match: conflictExhausted, build: func(in Input) built {
			return built{actor: ActorOperator, kind: KindMergeConflict, reason: "merge_conflict_exhausted", order: currentOrder(in)}
		}},
		{match: conflictRetrying, build: func(in Input) built {
			return built{actor: ActorFactory, kind: KindRetrying, reason: "merge_conflict_retrying", deadline: timePtr(in.MergeConflict.NextRetryAt)}
		}},
		{match: kitChangeHeld, build: func(in Input) built {
			return built{actor: ActorOperator, kind: KindKitChange, judgment: true, reason: KindKitChange, order: currentOrder(in)}
		}},
		{match: gateOnApproved, build: func(in Input) built {
			return built{actor: ActorOperator, kind: KindMergeExecution, judgment: true, order: currentOrder(in)}
		}},
		{match: checkHold, build: checkHoldBuild},
		{match: gateOffApproved, build: mergingBuild},
		{match: agentQuestion, build: agentQuestionBuild},
		{match: verificationDisposition, build: dispositionBuild},
		{match: forgeFailure, build: forgeFailureBuild},
		{match: reviewRecovery, build: func(Input) built { return built{actor: ActorOperator, kind: KindReviewRecovery} }},
		{match: dependencyUnsatisfiable, build: func(in Input) built {
			hit := stallIn(in)
			return built{actor: ActorOperator, kind: KindDependencyUnsatisfiable, judgment: true, reason: KindDependencyUnsatisfiable, order: &hit.Order, blocked: blockersFor(in, hit.Order)}
		}},
		{match: stalled, build: func(in Input) built {
			hit := stallIn(in)
			return built{actor: ActorOperator, kind: KindStalled, stall: hit.Reason, reason: hit.Reason, order: &hit.Order}
		}},
		{match: blocked, build: func(in Input) built {
			order := latestBlocking(in.Orders)
			return built{actor: ActorDependency, kind: KindBlocked, order: order, blocked: blockersFor(in, *order)}
		}},
		{match: recoveryScheduled, build: func(in Input) built {
			order := scheduledOrder(in)
			return built{actor: ActorFactory, kind: KindRetrying, reason: "automatic_recovery", order: order, deadline: recoveryNext(in, order)}
		}},
		{match: claimedOrder, build: func(in Input) built {
			order := latestClaimed(in.Orders)
			return built{actor: ActorAgent, kind: KindWorking, order: order, deadline: executionDeadline(*order)}
		}},
		{match: queuedClaimable, build: func(in Input) built {
			order := latestClaimable(in.Orders)
			return built{actor: ActorAgent, kind: KindQueued, order: order}
		}},
		{match: factoryWorking, build: func(in Input) built {
			return built{actor: ActorFactory, kind: KindWorking, order: currentOrder(in)}
		}},
	}
}

func terminalTask(in Input) bool {
	return in.Task.State == core.TaskMerged || in.Task.State == core.TaskClosed
}

func parkedTriage(in Input) bool {
	return in.Task.State == core.TaskParked && in.Markers.ParkCommand != "dispatch.fail_final"
}

func parkedFailFinal(in Input) bool {
	return in.Task.State == core.TaskParked && in.Markers.ParkCommand == "dispatch.fail_final"
}

func awaitingGate(in Input) bool {
	return in.Task.State == core.TaskAwaiting
}

func gateBuild(in Input) built {
	kind := in.Task.GateKind
	if kind == "" {
		kind = core.GateKindJobFailure
	}
	judgment := kind != core.GateKindJobFailure
	return built{actor: ActorOperator, kind: string(kind), judgment: judgment, gate: string(kind), reason: string(kind), variant: GateVariant(kind, in.GateSource, in.Task.RecoveryStage)}
}

// mergeGateOn reports whether the task is behind the merge gate: its frozen
// merge_approval is on, or it enforces a risk policy that requires one or
// more human approvals, which turns the gate on whatever merge_approval says
// (DEC-124(2); req-risk-based-review AC-8.2). Rows 5 to 9 read the gate
// through it, so an enforcing task whose tier rose after its review approved
// waits for an operator's merge instead of a merge that never comes.
func mergeGateOn(in Input) bool {
	return in.Task.MergeApproval || in.RiskHumanApprovals >= 1
}

func conflictExhausted(in Input) bool {
	return in.Task.State == core.TaskApproved && mergeGateOn(in) && in.MergeConflict.Open && in.MergeConflict.Exhausted
}

func conflictRetrying(in Input) bool {
	if in.Task.State != core.TaskApproved || !mergeGateOn(in) || !in.MergeConflict.Open || in.MergeConflict.Exhausted {
		return false
	}
	return !liveConflictFix(in.Orders)
}

// kitChangeHeld does not read the merge gate: the gate setting never lets a
// change to approved checks merge without a person.
func kitChangeHeld(in Input) bool {
	return in.Task.State == core.TaskApproved && in.KitChange != nil
}

func gateOnApproved(in Input) bool {
	return in.Task.State == core.TaskApproved && mergeGateOn(in)
}

func gateOffApproved(in Input) bool {
	return in.Task.State == core.TaskApproved && !mergeGateOn(in)
}

// mergingBuild keeps the factory as the actor. A task whose last check-status
// read went unanswered says so instead of claiming a merge is under way
// (req-review-gates-evidence AC-1.7).
func mergingBuild(in Input) built {
	row := built{actor: ActorFactory, kind: KindMerging}
	switch {
	case in.CheckStatus.ReadFailure == "":
	case in.CheckStatus.RetriesExhausted:
		row.reason, row.variant = CheckReadRetriesExhausted, CheckReadRetriesExhausted
	default:
		row.reason, row.variant = CheckReadFailed, CheckReadFailed
	}
	return row
}

// checkHold matches an approved task with the merge gate off while a failed or
// stuck check, or a refused check-status read, holds its merge
// (req-operator-next-action AC-1.5; req-review-gates-evidence AC-1.6, AC-1.7).
func checkHold(in Input) bool {
	return gateOffApproved(in) && in.CheckStatus.Hold != nil
}

// checkHoldBuild names the operator. A refused read needs a grant, not a
// judgment about the change, and a stuck check reads differently from a failed
// one (component-next-action, row 8; req-review-gates-evidence AC-1.9).
func checkHoldBuild(in Input) built {
	hold := in.CheckStatus.Hold
	row := built{actor: ActorOperator, kind: KindCheckHold, judgment: true, reason: hold.Reason, order: currentOrder(in)}
	switch {
	case hold.Reason == CheckHoldPermission:
		row.judgment, row.variant = false, CheckHoldPermission
	case hold.Reason == CheckHoldStuck && hold.ReadFailure != "":
		row.variant = CheckHoldStuckRead
	case hold.Reason == CheckHoldStuck:
		row.variant = CheckHoldStuck
	}
	return row
}

// agentQuestion matches row 9 only while the latest queued order is still
// released at its checkpoint, so a resumed order never asks its answered
// question again (feature-operator-next-action NA-3 row 9;
// req-operator-next-action AC-1.6).
//
// A verify order released at its sealed verification checkpoint carries a
// decision request too. When its disposition set has at least one entry, row
// 11 takes the order and row 10 does not match, so the operator records the
// dispositions instead of an answer that recovers the order without them. An
// empty or refused set keeps row 10 (component-next-action invariant 3 row
// 10, invariant 15; DEC-133(1)).
func agentQuestion(in Input) bool {
	order := latestQueued(in.Orders)
	if !in.Markers.CheckpointDecision || order == nil || order.LastAttemptOutcome != core.WorkOrderOutcomeReleased {
		return false
	}
	if !DispositionDecidesRow(in) {
		return true
	}
	input, read := in.Dispositions[order.ID]
	if !read {
		// Not read yet: the assembler's first projection selects row 11, so
		// the assembler reads the set and projects again with it.
		return false
	}
	return len(input.Set) == 0 || input.Refusal != ""
}

// DispositionDecidesRow reports whether the disposition set decides between
// row 10 and row 11: the latest queued order is the verify order row 11
// selects, still released at its sealed verification checkpoint, and it
// carries the decision request row 10 would ask. Only then does the set
// change a compact field, so the assembler reads the set for this one order
// on a compact read too, and every other compact read still skips it
// (component-next-action invariant 15).
func DispositionDecidesRow(in Input) bool {
	// The assembler calls this on its unprojected input, so it reads the
	// same order view as Project.
	in.Orders = SelectableOrders(in.Task, in.Orders)
	order := latestQueued(in.Orders)
	if !in.Markers.CheckpointDecision || order == nil || !AtVerificationCheckpoint(*order) || !verificationDisposition(in) {
		return false
	}
	selected := dispositionOrder(in.Orders)
	return selected != nil && selected.ID == order.ID
}

// agentQuestionBuild presents the latest queued order's checkpoint. An
// authority_conflict class selects the catalogue variant by whether any cited
// item has a pending proposal and, when none has, by whether every cited item
// has a confirmed answer; other classes keep the base entry
// (req-operator-next-action AC-1.6; req-260820-394cac AC-3.2;
// feature-operator-next-action NA-4).
func agentQuestionBuild(in Input) built {
	row := built{
		actor: ActorOperator, kind: KindAgentQuestion, judgment: true, release: ReleaseCheckpoint,
		checkpoint: in.Markers.Checkpoint, class: in.Markers.CheckpointClass,
		citations: append([]core.WorkOrderAuthorityConflictCitation(nil), in.Markers.Citations...),
		order:     latestQueued(in.Orders),
	}
	if row.class != core.WorkOrderCheckpointClassAuthorityConflict {
		row.details = citationDetails(row.citations, CitedAuthorityFacts{})
		return row
	}
	return citedQuestion(row, in)
}

// verificationDisposition matches row 11 only when it can select a verify
// order for the record_dispositions choice. A disposition marker with no
// queued or claimed verify order behind it, such as a checkpoint kept for
// history on a verify order that has since been recovered and submitted,
// never selects row 11, so the operator is never asked for a disposition that
// every choice refuses with no order to recover; the task falls through to the
// row its current orders state (feature-operator-next-action NA-3 row 10;
// task 261030-54fbd3).
func verificationDisposition(in Input) bool {
	if !in.Markers.VerificationDisposition {
		return false
	}
	return dispositionOrder(in.Orders) != nil
}

// dispositionBuild states row 11 for the verify order dispositionOrder
// selects. When that order is released at its sealed verification checkpoint
// with a decision request, the statement carries the request in
// details.checkpoint, and the card shows it above the entries
// (component-next-action invariant 15).
func dispositionBuild(in Input) built {
	order := dispositionOrder(in.Orders)
	row := built{actor: ActorOperator, kind: KindVerificationDisposition, judgment: true, order: order}
	if order != nil && AtVerificationCheckpoint(*order) {
		row.checkpoint = order.Checkpoint.DecisionRequest
	}
	return row
}

func forgeFailure(in Input) bool { return in.Markers.ForgeFailure }

// forgeFailureBuild asks for a person's judgment only when the failure is a
// stopped verification summary: Conveyor will not try again by itself, and the
// person decides whether GitHub or the pull request is ready for a retry.
func forgeFailureBuild(in Input) built {
	row := built{actor: ActorOperator, kind: KindForgeFailure}
	if in.Markers.StoppedVerificationDelivery != nil {
		row.judgment, row.reason, row.variant = true, StoppedDelivery, StoppedDelivery
	} else if !reviewRecovery(in) {
		// Both round choices are withheld then, so the summary says why.
		row.variant = forgeFailureNoRound
	}
	return row
}

func reviewRecovery(in Input) bool {
	return in.Markers.ReviewRecovery || in.Markers.InterruptedReview
}

func dependencyUnsatisfiable(in Input) bool {
	hit := stallIn(in)
	return hit != nil && hit.DependencyUnsatisfiable
}

// MergeApprovalStaleSummary is the merge gate's summary when the cached
// readiness is STALE: it names the factory's own remedy, and it does not ask
// a person to merge commits no review saw.
const MergeApprovalStaleSummary = "New commits need review. Conveyor will review them and bring this card back when they pass."

func stalled(in Input) bool {
	hit := stallIn(in)
	return hit != nil && hit.Reason != ""
}

func blocked(in Input) bool { return latestBlocking(in.Orders) != nil }

func recoveryScheduled(in Input) bool { return scheduledOrder(in) != nil }

func claimedOrder(in Input) bool { return latestClaimed(in.Orders) != nil }

func queuedClaimable(in Input) bool { return latestClaimable(in.Orders) != nil }

func factoryWorking(in Input) bool {
	return in.Task.State == core.TaskClaiming || in.Task.State == core.TaskRunning || in.Task.State == core.TaskQueued
}

func finish(in Input, row built, secondary []Secondary) NextAction {
	entry, _ := LookupVariant(row.kind, row.stall, row.release, row.gate, row.variant)
	vars := varsFor(in, row)
	summary := render(entry.Summary, vars)
	if row.kind == KindRetrying {
		summary = summaryWithRetry(summary, vars)
	}
	if row.kind == KindMergeApproval && in.MergeReadiness != nil && in.MergeReadiness.State == "STALE" {
		// A moved head at the merge gate needs no person: the factory reviews
		// the new commits and the gate returns (req-review-gates-evidence
		// AC-4.7; DEC-185(3)).
		summary = MergeApprovalStaleSummary
	}
	specs := entry.Choices
	switch {
	case row.kind == KindAgentQuestion && row.class == core.WorkOrderCheckpointClassAuthorityConflict:
		specs = append(citedProposalChoices(row.proposals), authorityAnswerChoices(entry.Choices, row, in.CitedDocuments)...)
	}
	choices, refusals := selectChoices(in, specs, row.order)
	if in.Task.GateKind == core.GateKindPlanRevision {
		if text := core.NextActionPlainApproveRefusal(in.Task.GateKind); text != "" {
			refusals = append(refusals, Refusal{Choice: "approve", Text: text})
		}
	}
	na := NextAction{
		Label: entry.Label, Actor: row.actor, Kind: row.kind, Judgment: row.judgment,
		Summary: summary, Question: render(entry.Question, vars), Choices: choices,
		IfIgnored: render(entry.IfIgnored, vars), Deadline: row.deadline, BlockedBy: row.blocked,
		CurrentOrder: orderView(row.order), Attempt: attemptView(in, row.order),
		Details: Details{
			GateKind: row.gate, ReasonCode: row.reason, StallReason: row.stall, ReleaseOutcome: row.release,
			OrderIDs: orderIDs(row.order), Checkpoint: row.checkpoint, CheckpointClass: row.class,
			Citations: row.details, PendingProposals: row.proposals,
			Secondary: secondary, Refusals: refusals,
		},
	}
	if row.kind == KindReviewBounceLimit {
		na.Details.BounceFeedback = in.BounceFeedback
		na.Details.FrozenReviewPolicy = in.FrozenReviewPolicy
	}
	if row.kind == KindFindingDispute {
		na.Details.FindingDispute = in.FindingDispute
		na.Details.FrozenReviewPolicy = in.FrozenReviewPolicy
	}
	if in.MergeReadiness != nil && in.MergeReadiness.Summary != "" {
		na.Details.MergeReadiness = in.MergeReadiness.Summary
	}
	na.Blocks = append([]BlockerRef{}, in.Blocks...)
	na.Details.Dispositions = dispositionsFor(in, row)

	if recoveryStop(row.stall) && row.order != nil {
		count, failure := vars.Recoveries, vars.LastFailure
		na.Details.RecoveryCount, na.Details.LastFailure = &count, &failure
	}
	if row.stall == StallClaimFailing && row.order != nil {
		if failure, ok := in.ClaimFailures[row.order.ID]; ok {
			na.Details.ClaimFailure = &failure
		}
	}
	switch row.kind {
	case KindCheckHold:
		hold := in.CheckStatus.Hold
		na.Details.Checks = hold.Checks
		na.Details.CheckHoldReason, na.Details.CheckReadFailure, na.Details.CheckRemedy = hold.Reason, hold.ReadFailure, hold.Remedy
	case KindKitChange:
		change := *in.KitChange
		change.Kits = append([]string{}, change.Kits...)
		na.Details.KitChange = &change
	case KindForgeFailure:
		if stopped := in.Markers.StoppedVerificationDelivery; stopped != nil {
			delivery := *stopped
			na.Details.VerificationDelivery = &delivery
		}
	case KindMerging:
		na.Details.Checks, na.Details.CheckReadFailure = in.CheckStatus.Waiting, in.CheckStatus.ReadFailure
	}
	if na.Choices == nil {
		na.Choices = []Choice{}
	}
	if na.Label == "" {
		na.Label = row.kind
	}
	return na
}

// recoveryStop reports whether a stall reason is one of the two stops that
// state the recovery count and the last failure.
func recoveryStop(reason string) bool {
	return reason == StallAutomaticRecoveryExhausted || reason == StallIdenticalFailure
}

func varsFor(in Input, row built) Vars {
	vars := Vars{Title: in.Task.Title, PR: in.PullRequest, Stage: string(in.Task.NextStage), Branch: in.Task.Branch, Base: in.Task.BaseBranch, State: string(in.Task.State), Next: string(in.Task.NextStage)}
	if in.LatestSpec != nil {
		vars.Version = in.LatestSpec.Version
	}
	if row.order != nil {
		vars.OrderID = row.order.ID
		vars.Stage = string(row.order.Stage)
		vars.Attempts = row.order.AutomaticRetryCount
		if recoveryStop(row.stall) {
			vars.Recoveries, vars.LastFailure = in.Recovery[row.order.ID].Count, failureText(*row.order)
		}
		// Only the stated order's own stage names an agent's work; the
		// task's next stage never does, and factory rows keep it empty.
		if row.actor == ActorAgent {
			vars.AgentStage = string(row.order.Stage)
		}
	}
	if in.MergeConflict.NextRetryAt.After(in.Now) {
		vars.RetryScheduled = true
	}
	if row.order != nil {
		if next := recoveryNext(in, row.order); next != nil {
			vars.RetryScheduled = true
			if attempt := in.Recovery[row.order.ID].Attempt; attempt > 0 {
				vars.Attempts = attempt
			}
		}
	}
	if row.kind == KindReviewBounceLimit {
		vars.Attempts = in.BounceCount
		vars.AgentApprovalNeeded = in.AgentReviews.Short()
	}
	for i, blocker := range in.Blockers {
		if i > 0 {
			vars.Blockers += ", "
		}
		vars.Blockers += blocker.Title
	}
	vars.Dependents = dependentList(in.Blocks)
	vars.Approvals = in.RiskApprovals
	switch row.kind {
	case KindCheckHold:
		vars.Checks, vars.ReadFailure = checkList(in.CheckStatus.Hold.Checks), in.CheckStatus.Hold.ReadFailure
	case KindKitChange:
		vars.Kits = strings.Join(in.KitChange.Kits, ", ")
	case KindForgeFailure:
		if stopped := in.Markers.StoppedVerificationDelivery; stopped != nil {
			vars.DeliveryError, vars.DeliveryRounds = stopped.ErrorMessage, stopped.AutomaticRounds
		}
	case KindMerging:
		vars.ReadFailure = in.CheckStatus.ReadFailure
	}
	return vars
}

// checkList names a hold's checks in the order the hold recorded them.
func checkList(checks []CheckRef) string {
	names := make([]string, 0, len(checks))
	for _, check := range checks {
		names = append(names, check.Name+" ("+check.State+")")
	}
	return strings.Join(names, ", ")
}

// dependentList joins the dependents' titles, in blocks order, as a readable
// list; a dependent without a title is named by its task ID.
func dependentList(blocks []BlockerRef) string {
	names := make([]string, 0, len(blocks))
	for _, ref := range blocks {
		name := ref.Title
		if name == "" {
			name = ref.TaskID
		}
		names = append(names, name)
	}
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	case 2:
		return names[0] + " and " + names[1]
	}
	out := ""
	for i, name := range names {
		switch {
		case i == 0:
			out = name
		case i == len(names)-1:
			out += ", and " + name
		default:
			out += ", " + name
		}
	}
	return out
}

// dispositionsFor copies the selected verify order's disposition set onto
// row 11 only; every other row leaves details.dispositions absent
// (component-next-action invariant 15).
func dispositionsFor(in Input, row built) []Disposition {
	if row.kind != KindVerificationDisposition || row.order == nil {
		return nil
	}
	set := in.Dispositions[row.order.ID].Set
	if len(set) == 0 {
		return nil
	}
	out := make([]Disposition, 0, len(set))
	for _, entry := range set {
		entry.OperationIDs = append([]string{}, entry.OperationIDs...)
		out = append(out, entry)
	}
	return out
}

func orderView(order *core.WorkOrder) *OrderView {
	if order == nil {
		return nil
	}
	return &OrderView{
		ID: order.ID, Stage: string(order.Stage), State: string(order.State),
		QueueDeadline: timePtr(order.QueueDeadline), ExecutionDeadline: timePtr(order.ExecutionDeadline),
		LeaseExpiresAt: timePtr(order.LeaseExpiresAt), RecoveryRefusal: order.RecoveryRefusal,
	}
}

func attemptView(in Input, order *core.WorkOrder) *AttemptView {
	if order == nil || order.State != core.WorkOrderClaimed {
		return nil
	}
	// The attempt's user is the person who claimed it: the user of a
	// run:<user id> claimant, and empty for any other claimant
	// (req-operator-next-action AC-7.6).
	user := ""
	if core.IsTaskRunClaimantID(order.ClaimantID) {
		user = strings.TrimPrefix(order.ClaimantID, core.TaskRunClaimantPrefix)
	}
	elapsed := int64(0)
	if !order.ExecutionStartedAt.IsZero() {
		elapsed = int64(in.Now.Sub(order.ExecutionStartedAt).Seconds())
		if elapsed < 0 {
			elapsed = 0
		}
	}
	return &AttemptView{
		Harness: order.Agent, Model: order.Model, User: user, ClaimedBy: order.ClaimantID,
		SessionID: order.SessionID, AttemptID: order.AttemptID,
		ClaimedAt: timePtr(order.ExecutionStartedAt), LastCheckIn: timePtr(order.LastAgentActivityAt),
		LeaseExpiresAt: timePtr(order.LeaseExpiresAt), Progress: order.Progress, ElapsedSeconds: elapsed,
	}
}

func orderIDs(order *core.WorkOrder) []string {
	if order == nil {
		return nil
	}
	return []string{order.ID}
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	utc := t.UTC()
	return &utc
}

// waitingOrders returns orders with every stored stale order read as queued,
// copying the slice only when one is found.
func waitingOrders(orders []core.WorkOrder, now time.Time) []core.WorkOrder {
	var out []core.WorkOrder
	for i, order := range orders {
		if order.State != core.WorkOrderStale {
			continue
		}
		if out == nil {
			out = append([]core.WorkOrder(nil), orders...)
		}
		out[i] = core.NormalizeLegacyStaleWorkOrder(order, now)
	}
	if out == nil {
		return orders
	}
	return out
}

func executionDeadline(order core.WorkOrder) *time.Time { return timePtr(order.ExecutionDeadline) }

func liveConflictFix(orders []core.WorkOrder) bool {
	for _, order := range orders {
		if order.ReasonCode != ConflictFixReason {
			continue
		}
		if order.State == core.WorkOrderQueued || order.State == core.WorkOrderClaimed {
			return true
		}
	}
	return false
}

// LatestQueued is the task's latest queued order, the order whose
// blocking_task_ids describe the task's current dependency edges
// (feature-operator-next-action NA-3, Dependents).
func LatestQueued(orders []core.WorkOrder) *core.WorkOrder { return latestQueued(orders) }

func latestQueued(orders []core.WorkOrder) *core.WorkOrder {
	for i := len(orders) - 1; i >= 0; i-- {
		if orders[i].State == core.WorkOrderQueued {
			order := orders[i]
			return &order
		}
	}
	return nil
}

func latestClaimed(orders []core.WorkOrder) *core.WorkOrder {
	for i := len(orders) - 1; i >= 0; i-- {
		if orders[i].State == core.WorkOrderClaimed {
			order := orders[i]
			return &order
		}
	}
	return nil
}

func latestClaimable(orders []core.WorkOrder) *core.WorkOrder {
	for i := len(orders) - 1; i >= 0; i-- {
		order := orders[i]
		if order.State == core.WorkOrderQueued && order.Claimable && order.RecoveryRefusal == "" && len(order.BlockingTaskIDs) == 0 {
			return &order
		}
	}
	return nil
}

func latestBlocking(orders []core.WorkOrder) *core.WorkOrder {
	for i := len(orders) - 1; i >= 0; i-- {
		if orders[i].State == core.WorkOrderQueued && len(orders[i].BlockingTaskIDs) > 0 {
			order := orders[i]
			return &order
		}
	}
	return nil
}

func verifyOrder(orders []core.WorkOrder) *core.WorkOrder {
	for i := len(orders) - 1; i >= 0; i-- {
		if orders[i].Stage == core.StageVerify && (orders[i].State == core.WorkOrderQueued || orders[i].State == core.WorkOrderClaimed) {
			order := orders[i]
			return &order
		}
	}
	return nil
}

// dispositionOrder selects row 11's order: the latest queued verify order
// still released at a verification checkpoint, the order whose sealed
// checkpoint the disposition set reads, and otherwise the latest queued
// or claimed verify order (component-next-action invariant 15).
func dispositionOrder(orders []core.WorkOrder) *core.WorkOrder {
	for i := len(orders) - 1; i >= 0; i-- {
		if AtVerificationCheckpoint(orders[i]) {
			order := orders[i]
			return &order
		}
	}
	return verifyOrder(orders)
}

// AtVerificationCheckpoint reports whether a verify order is queued and still
// released at its unanswered sealed verification checkpoint. An operator
// recovery clears the released outcome and marks the checkpoint answered, and a later
// claim, submission, or retirement moves the order out of the queue, so none
// of those shapes asks for a disposition (feature-operator-next-action NA-3
// row 10; component-work-orders, Recovery).
func AtVerificationCheckpoint(order core.WorkOrder) bool {
	return order.Stage == core.StageVerify && order.State == core.WorkOrderQueued &&
		order.LastAttemptOutcome == core.WorkOrderOutcomeReleased &&
		order.Checkpoint.Open() && order.Checkpoint.Verification != nil
}

func currentOrder(in Input) *core.WorkOrder {
	if order := latestClaimed(in.Orders); order != nil {
		return order
	}
	return latestQueued(in.Orders)
}

func scheduledOrder(in Input) *core.WorkOrder {
	for i := len(in.Orders) - 1; i >= 0; i-- {
		order := in.Orders[i]
		rec := in.Recovery[order.ID]
		if rec.NextAt != nil && rec.NextAt.After(in.Now) {
			return &order
		}
	}
	return nil
}

func recoveryNext(in Input, order *core.WorkOrder) *time.Time {
	if order == nil {
		return nil
	}
	rec := in.Recovery[order.ID]
	if rec.NextAt == nil {
		return nil
	}
	return rec.NextAt
}

func blockersFor(in Input, order core.WorkOrder) []BlockerRef {
	if len(in.Blockers) > 0 {
		return append([]BlockerRef(nil), in.Blockers...)
	}
	var out []BlockerRef
	for _, id := range order.BlockingTaskIDs {
		out = append(out, BlockerRef{TaskID: id})
	}
	for _, id := range order.UnsatisfiableTaskIDs {
		out = append(out, BlockerRef{TaskID: id, State: "closed"})
	}
	return out
}
