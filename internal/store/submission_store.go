package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// ExecutionDocumentReader lets acceptance resolve the canonical approved plan
// using reads held within the same transaction as the decision.
type ExecutionDocumentReader interface {
	GetApprovedSpecVersion(context.Context, string) (core.SpecVersion, bool, error)
	GetSpecVersion(context.Context, string, int) (core.SpecVersion, bool, error)
}

// ExecutionDocumentLookup reads the newest approved version when version is
// zero, and the exact version otherwise. Backends supply transaction-bound reads.
type ExecutionDocumentLookup func(context.Context, string, int) (core.SpecVersion, bool, error)

func (lookup ExecutionDocumentLookup) GetApprovedSpecVersion(ctx context.Context, id string) (core.SpecVersion, bool, error) {
	return lookup(ctx, id, 0)
}

func (lookup ExecutionDocumentLookup) GetSpecVersion(ctx context.Context, id string, version int) (core.SpecVersion, bool, error) {
	return lookup(ctx, id, version)
}

// ValidateReviewAcceptance enforces plan coverage before any review acceptance
// side effect (REQ-4, req-task-centric-delivery; component-work-orders).
func ValidateReviewAcceptance(ctx context.Context, reader ExecutionDocumentReader, task core.Task, decision *core.ReviewDecision, verification ...VerificationReviewState) error {
	normalizedFindings, err := core.NormalizeReviewFindings(decision.Findings)
	if err != nil {
		return Refuse(err)
	}
	decision.Findings = normalizedFindings
	hasBlocking := false
	for _, f := range decision.Findings {
		if f.Severity.IsBlocking() {
			hasBlocking = true
			break
		}
	}
	if decision.Verdict == "changes_requested" && !hasBlocking {
		return Refuse(core.BlockingFindingRequired())
	}
	if decision.Verdict == "approve" && hasBlocking {
		return Refuse(core.ApprovalBlocked())
	}
	if decision.VerificationAssessment != nil {
		decision.VerificationAssessment.Actor = ActorFromContext(ctx).ID
	}
	if task.SetupContract.VerifyStage {
		if len(verification) != 1 {
			return core.RefuseWithoutStep(ErrVerificationState, "review_verification_unavailable",
				"Conveyor cannot read the sealed verification for this review.", core.RefusalUnchangedVerdict, task.ID)
		}
		if err := ValidateSealedVerificationReview(task, decision, verification[0]); err != nil {
			return err
		}
	}
	approved, exists, err := ApprovedExecutionDocument(ctx, reader, task)
	if err != nil {
		return err
	}
	// Match pack.HasExecutionPlan: legacy blueprint documents remain no-plan
	// cases, while approved markdown execution plans require coverage.
	_, hasDone := pipeline.PlanDoneCriteria(approved.Content)
	_, planErr := pipeline.ParseStoredPlan(approved.Content)
	return ValidateDoneCriteriaCoverage(&decision.DoneCriteriaAssessment, decision.Verdict, exists && hasDone && planErr == nil)
}

// ValidateDoneCriteriaCoverage preserves assessment-shape diagnostics and rejects
// an approval that reports unresolved plan criteria. It never changes findings
// or a verdict; only the supported missing no-plan assessment is normalized.
func ValidateDoneCriteriaCoverage(coverage **core.DoneCriteriaAssessment, verdict string, hasPlan bool) error {
	assessment := *coverage
	if assessment == nil {
		if hasPlan {
			return refuseCoverage("coverage_required", "Assess the done criteria of the plan in done_criteria_coverage.", "review done_criteria_coverage assessment is required when an execution plan is present")
		}
		*coverage = &core.DoneCriteriaAssessment{Summary: "No execution plan is available", Satisfied: []string{}, Unsatisfied: []string{}, Unverified: []string{}, Conflicts: []string{}}
		return nil
	}
	if assessment.Applicable != hasPlan {
		return refuseCoverage("coverage_applicability", fmt.Sprintf("Set applicable to %t to match whether the task has a plan.", hasPlan), "review done_criteria_coverage applicable=%t does not match execution plan present=%t", assessment.Applicable, hasPlan)
	}
	if strings.TrimSpace(assessment.Summary) == "" {
		return refuseCoverage("coverage_summary", "Summarize the done criteria coverage.", "review done_criteria_coverage summary is required")
	}
	lists := []struct {
		name  string
		items []string
	}{{"satisfied", assessment.Satisfied}, {"unsatisfied", assessment.Unsatisfied}, {"unverified", assessment.Unverified}, {"conflicts", assessment.Conflicts}}
	if !hasPlan {
		for _, list := range lists {
			if len(list.items) != 0 {
				return refuseCoverage("coverage_unexpected", fmt.Sprintf("Empty the %s list, because the task has no plan.", list.name), "review done_criteria_coverage %s must be empty when no execution plan exists", list.name)
			}
		}
		return nil
	}
	seen := map[string]string{}
	for _, list := range lists {
		for _, item := range list.items {
			key := strings.TrimSpace(item)
			if key == "" {
				return refuseCoverage("coverage_blank", fmt.Sprintf("Fill in or remove the empty finding in the %s list.", list.name), "review done_criteria_coverage %s contains an empty finding", list.name)
			}
			if prior, exists := seen[key]; exists {
				return refuseCoverage("coverage_overlap", "Put each criterion in one list.", "review done_criteria_coverage finding %q appears in both %s and %s; the finding lists are disjoint", key, prior, list.name)
			}
			seen[key] = list.name
		}
	}
	if verdict == "approve" {
		var blocking []string
		for _, list := range lists[1:] {
			if len(list.items) > 0 {
				blocking = append(blocking, list.name)
			}
		}
		if len(blocking) > 0 {
			return refuseCoverage("coverage_blocks_approval", "Resolve the reported coverage gaps before you approve.", "review done_criteria_coverage blocks approve: unresolved criteria in %s; correct the assessment or submit changes_requested", strings.Join(blocking, ", "))
		}
	}
	return nil
}

// ApprovedExecutionDocument resolves the immutable approved document that
// governs implementation and review. Legacy materialized children inherit the
// exact parent blueprint version that created them; new task-centric work uses
// the task's own approved plan.
func ApprovedExecutionDocument(ctx context.Context, st ExecutionDocumentReader, task core.Task) (core.SpecVersion, bool, error) {
	approved, ok, err := st.GetApprovedSpecVersion(ctx, task.ID)
	if err != nil || ok || task.ParentTaskID == "" || task.OriginSpecVersion < 1 {
		return approved, ok, err
	}
	approved, ok, err = st.GetSpecVersion(ctx, task.ParentTaskID, task.OriginSpecVersion)
	if err != nil {
		return approved, false, err
	}
	if !ok || !approved.Approved {
		return core.SpecVersion{}, false, fmt.Errorf("approved blueprint %s version %d not found for child task %s", task.ParentTaskID, task.OriginSpecVersion, task.ID)
	}
	return approved, true, nil
}

// RefreshReasonCleanRebase is the reason_code of the two events that rest on a
// proven clean rebase. approval.stale records it when the new head still needs
// verification, and review.refresh_skipped records it when the approval moves
// to the new head. Only this reason carries the approving round's reviews, so
// nothing else may use it (req-review-gates-evidence AC-4.4;
// req-risk-based-review AC-8.9).
const RefreshReasonCleanRebase = "clean-rebase"

// RefreshSkippedEvent is the event that records an approval rebound from
// approvedHead to newHead without a review round. A direct skip and a
// verified skip write the same payload.
func RefreshSkippedEvent(workspace, taskID, reason, approvedHead, newHead string) core.Event {
	return core.Event{TaskID: taskID, Kind: "review.refresh_skipped", Payload: core.JSONPayload(map[string]any{
		"workspace": workspace, "task_id": taskID, "reason_code": reason, "approved_head": approvedHead, "new_head": newHead})}
}

// CleanRebaseRecorded reports whether the task's current refresh began with a
// proven clean rebase: the newest approval.stale event names that reason and
// the task's own baseline and refresh head. The none scope alone does not say
// so, because a task filed under a legacy frozen none stores it without proof.
func CleanRebaseRecorded(task core.Task, events []core.Event) bool {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind != "approval.stale" {
			continue
		}
		var stale struct {
			Reason       string `json:"reason_code"`
			ApprovedHead string `json:"approved_head"`
			NewHead      string `json:"new_head"`
		}
		return json.Unmarshal(events[i].Payload, &stale) == nil && stale.Reason == RefreshReasonCleanRebase &&
			stale.ApprovedHead != "" && stale.ApprovedHead == task.RefreshBaselineSHA && stale.NewHead == task.RefreshHeadSHA
	}
	return false
}

// ClearedRefreshExemption is the refresh scope that a stale approval keeps
// when its verification fails or an implementation order submits again. The
// none scope is proof about one recorded head, so it becomes full and the next
// head gets a full review. Every other scope stays (req-review-gates-evidence
// AC-4.4).
func ClearedRefreshExemption(scope string) string {
	if scope == config.RefreshReviewNone {
		return config.RefreshReviewFull
	}
	return scope
}

// WorkOrderRefreshScope is the review scope that a work order of a refresh
// stores for the task's refresh scope. A work order names only a scope of
// review: delta, full, or empty for none. The exemption itself stays on the
// task, where verification completion reads it.
func WorkOrderRefreshScope(scope string) string {
	if scope == config.RefreshReviewNone {
		return ""
	}
	return scope
}

type ConflictFixRequest struct {
	TaskID       string
	Job          core.Job
	WorkOrder    core.WorkOrder
	Intervention core.Intervention
	ApprovedHead string
	NewHead      string
}

// ImplementationSubmission is the exact claimed implement order, carrying its
// submitted state and head, whose job SubmitImplementationCommand completes.
// The command rechecks the live claim and session and completes only the job
// named by Order.JobID, never the task's latest job.
type ImplementationSubmission struct {
	Order                 core.WorkOrder
	EndedAt               time.Time
	DocumentationChecked  bool
	DocumentationEvidence *core.DocumentationGateEvidence
	ReviewSeats           SubmissionReviewSeats
	// Governance is the receipt this successful submission returned. It is
	// written into the submission's work_order.updated payload so a later
	// replay returns that receipt, not events from a failed attempt. Nil
	// omits the field; a non-nil empty receipt is recorded as empty.
	Governance *core.SubmissionGovernanceResult
	// HeadRisk asks for the submitted head's risk order. When it is set, the
	// command cancels open risk orders of earlier heads and creates the
	// head's risk order when it needs one, in the same transaction as the
	// order and job completion (component-submission-merge invariant 68;
	// req-risk-based-review AC-5.8, AC-5.9, AC-5.11).
	HeadRisk *HeadRiskOrderRequest
	// DisputeEscalation atomically parks the task in awaiting_human at the
	// finding_dispute gate instead of advancing to review.
	DisputeEscalation *DisputeEscalation
	// FindingDispositions atomically updates the task's finding ledger rows in
	// the same transaction as the accepted submission or escalation.
	FindingDispositions []core.FindingDisposition
	// ResetSeatCoverage clears stored per-seat approval coverage when a
	// non-fast-forward submission (BehindBy > 0 or unknown ancestry) reopens
	// the full review panel (AC-16.3).
	ResetSeatCoverage bool
	// Decisions are the pending decisions that the submitting session records.
	// They commit with the submission or not at all.
	Decisions *taskops.DecisionBatch
	// SubmissionNotes is the implementer's optional review handoff text. It
	// is written into the submission's work_order.updated payload, so it
	// commits with the submission or not at all, and reviewers of the
	// submitted head read it back from that event. Empty records no notes.
	SubmissionNotes string
}

// SubmissionReviewSeats is a submission's admitted review seat declaration
// (feature-review-seat-minimum RS-4; DEC-135). Declared is written to the
// implement order's declared_review_seats; Unused, for a submission that
// completes an already dispatched refresh, is recorded only in the
// submission's work_order.updated payload and never becomes a declaration.
type SubmissionReviewSeats struct {
	Declared *int
	Unused   *int
}

// normalize copies both counts and refuses a count below 1 or both set.
func (s SubmissionReviewSeats) normalize() (SubmissionReviewSeats, error) {
	if s.Declared != nil && s.Unused != nil {
		return SubmissionReviewSeats{}, core.RefuseInput(errors.New("implementation submission review seats are either declared or unused, not both"), "seats_conflict", "implementation submission review seats are either declared or unused, not both", core.RefusalUnchangedChange, "Declare the review seat count only once.")
	}
	for _, count := range []*int{s.Declared, s.Unused} {
		if count != nil && *count < 1 {
			return SubmissionReviewSeats{}, core.RefuseInput(errors.New("implementation submission review_seats must be at least 1"), "submission_seats", "implementation submission review_seats must be at least 1", core.RefusalUnchangedChange, "Supply an integer review_seats of 1 or more.")
		}
	}
	return SubmissionReviewSeats{Declared: copySeatCount(s.Declared), Unused: copySeatCount(s.Unused)}, nil
}

// SubmissionWorkOrderEventPayload is the submission's authority-free
// work_order.updated payload, with "review_seats" and "review_seats_applied":
// false appended when the submission records an unused count
// (feature-review-seat-minimum RS-4). A non-nil governance receipt is
// appended as "governance", including when both lists are empty.
//
// Non-empty submission notes are appended as "submission_notes". Empty notes
// add no key, so a submission without notes writes the same payload as before
// notes existed.
func SubmissionWorkOrderEventPayload(order core.WorkOrder, seats SubmissionReviewSeats, governance *core.SubmissionGovernanceResult, notes string) json.RawMessage {
	payload := WorkOrderEventPayload(order)
	if governance != nil {
		encoded, err := json.Marshal(normalizeSubmissionGovernanceReceipt(*governance))
		if err != nil {
			return payload
		}
		payload = core.AppendJSONObjectField(payload, `"governance":`+string(encoded))
	}
	if notes != "" {
		encoded, err := json.Marshal(notes)
		if err == nil {
			payload = core.AppendJSONObjectField(payload, `"submission_notes":`+string(encoded))
		}
	}
	if seats.Unused == nil {
		return payload
	}
	return core.AppendJSONObjectField(payload, fmt.Sprintf(`"review_seats":%d,"review_seats_applied":false`, *seats.Unused))
}

func normalizeSubmissionGovernanceReceipt(result core.SubmissionGovernanceResult) core.SubmissionGovernanceResult {
	if result.Attached == nil {
		result.Attached = []core.SubmissionGovernanceCandidate{}
	}
	if result.Skipped == nil {
		result.Skipped = []core.SubmissionGovernanceCandidate{}
	}
	return result
}

// NormalizeImplementationSubmission validates the exact head and documentation
// admission before the command atomically replaces evidence and completes its job.
func NormalizeImplementationSubmission(ctx context.Context, request ImplementationSubmission) (ImplementationSubmission, error) {
	order := request.Order
	if order.ID == "" || order.TaskID == "" || order.JobID == "" {
		return request, fmt.Errorf("implementation submission requires work order, task, and job identifiers")
	}
	if order.Stage != core.StageImplement || order.State != core.WorkOrderSubmitted || strings.TrimSpace(order.HeadSHA) == "" || order.SessionID == "" {
		return request, fmt.Errorf("implementation submission for %s requires a submitted implement order with session and head", order.ID)
	}
	if len(request.FindingDispositions) > 0 {
		normalizedDispositions, err := core.NormalizeFindingDispositions(request.FindingDispositions)
		if err != nil {
			return request, Refuse(err)
		}
		request.FindingDispositions = normalizedDispositions
	}
	if request.DocumentationEvidence != nil {
		if !request.DocumentationChecked || request.DocumentationEvidence.TaskID != order.TaskID || request.DocumentationEvidence.HeadSHA != order.HeadSHA {
			return request, fmt.Errorf("documentation evidence must belong to the checked submission task and head")
		}
		evidence, err := NormalizeDocumentationGateEvidence(ctx, *request.DocumentationEvidence)
		if err != nil {
			return request, err
		}
		request.DocumentationEvidence = &evidence
	}
	seats, err := request.ReviewSeats.normalize()
	if err != nil {
		return request, err
	}
	request.ReviewSeats = seats
	notes, err := NormalizeSubmissionNotes(request.SubmissionNotes)
	if err != nil {
		return request, err
	}
	request.SubmissionNotes = notes
	if request.HeadRisk != nil {
		headRisk := *request.HeadRisk
		if headRisk.TaskID != order.TaskID || headRisk.Subject.HeadSHA != order.HeadSHA {
			return request, fmt.Errorf("head risk order request must name the submitted task and head")
		}
		if err = headRisk.Validate(); err != nil {
			return request, err
		}
		request.HeadRisk = &headRisk
	}
	return request, ctx.Err()
}

// ValidateSubmissionJob refuses completion of a missing, foreign, or
// non-running job before any submission write.
func ValidateSubmissionJob(order core.WorkOrder, job core.Job, found bool) error {
	if !found || job.TaskID != order.TaskID {
		cause := Refusef("work order %s job %s not found for task %s", order.ID, order.JobID, order.TaskID)
		return core.RefuseWithoutStep(cause, "submission_job_missing", cause.Error(), core.RefusalUnchangedChange, order.TaskID)
	}
	if job.State != core.JobRunning {
		cause := Refusef("work order %s job %s is %s; submission requires a running job", order.ID, job.ID, job.State)
		return core.RefuseWithoutStep(cause, "submission_job_not_running", cause.Error(), core.RefusalUnchangedChange, order.TaskID)
	}
	return ValidateJobTransition(job.State, core.JobDone)
}

type ConflictFixResult struct {
	WorkOrder core.WorkOrder
	Created   bool
}

func (m *memory) approvedExecutionDocumentLocked(task core.Task) (core.SpecVersion, bool) {
	versions := m.specs[task.ID]
	for index := len(versions) - 1; index >= 0; index-- {
		if versions[index].Approved {
			return versions[index], true
		}
	}
	if task.ParentTaskID == "" || task.OriginSpecVersion < 1 {
		return core.SpecVersion{}, false
	}
	for _, plan := range m.specs[task.ParentTaskID] {
		if plan.Version == task.OriginSpecVersion && plan.Approved {
			return plan, true
		}
	}
	return core.SpecVersion{}, false
}

// NonAdvancingRefreshBinding detects an approved refresh verdict that still
// binds the baseline instead of the distinct head carried by the review order.
// Settlement leaves the stale episode intact so readiness polling cannot
// silently create another review round for the same baseline/head/scope.
func NonAdvancingRefreshBinding(decision core.ReviewDecision, approvedHeadSHA string) bool {
	return decision.ReviewKind == "refresh" && decision.BaselineSHA != "" && decision.HeadSHA != "" &&
		decision.BaselineSHA != decision.HeadSHA && approvedHeadSHA == decision.BaselineSHA
}

func (m *memory) CreateConflictFixCommand(ctx context.Context, lease taskops.TaskLease, request ConflictFixRequest) (ConflictFixResult, error) {
	if _, err := RequireActor(ctx); err != nil {
		return ConflictFixResult{}, err
	}
	if !lease.ValidForCommand(request.TaskID, string(core.WorkOrderCmdCreate)) {
		return ConflictFixResult{}, fmt.Errorf("conflict-fix create requires a valid taskops lease")
	}
	if request.TaskID == "" || request.Job.TaskID != request.TaskID || request.Job.Stage != core.StageImplement ||
		request.WorkOrder.ID != request.Job.ID || request.WorkOrder.JobID != request.Job.ID ||
		request.WorkOrder.TaskID != request.TaskID || request.WorkOrder.Stage != core.StageImplement ||
		request.WorkOrder.ReasonCode != "merge-conflict" || request.Intervention.TaskID != request.TaskID ||
		request.Intervention.Action != core.InterventionRedirect || request.Intervention.ReasonCode != "merge-conflict" {
		return ConflictFixResult{}, fmt.Errorf("invalid conflict-fix command for task %s", request.TaskID)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks[request.TaskID]
	if !ok {
		return ConflictFixResult{}, fmt.Errorf("task %s not found", request.TaskID)
	}
	if selected, present := WorkspaceFromContext(ctx); present && selected != "" && task.Workspace != selected {
		return ConflictFixResult{}, fmt.Errorf("task %s belongs to workspace %s, not %s", request.TaskID, task.Workspace, selected)
	}
	var taskOrders []core.WorkOrder
	for _, existing := range m.workOrders {
		if existing.TaskID != request.TaskID {
			continue
		}
		taskOrders = append(taskOrders, existing)
		if existing.Stage == core.StageImplement && existing.ReasonCode == "merge-conflict" && core.WorkOrderActiveForConflictDispatch(existing) {
			return ConflictFixResult{WorkOrder: existing}, nil
		}
	}
	if InterruptedReviewRecoveryNeeded(task, CurrentReviewOrders(taskOrders, m.events[request.TaskID]), m.events[request.TaskID]) != nil {
		return ConflictFixResult{}, ErrConflictReviewRecovery
	}
	state, transitionCommand, err := core.TransitionConflictDispatch(task.State)
	if err != nil {
		return ConflictFixResult{}, err
	}
	if _, exists := m.workOrders[request.WorkOrder.ID]; exists {
		return ConflictFixResult{}, fmt.Errorf("work order %s already exists", request.WorkOrder.ID)
	}
	if _, _, exists := m.findJobLocked(request.Job.ID); exists {
		return ConflictFixResult{}, fmt.Errorf("%w: job %s already exists", ErrDispatchJobConflict, request.Job.ID)
	}
	now := time.Now().UTC()
	intervention := request.Intervention
	actor := ActorFromContext(ctx)
	if intervention.ActorID == "" {
		intervention.ActorID = actor.ID
	}
	if intervention.ActorRole == "" {
		intervention.ActorRole = actor.Role
	}
	if intervention.At.IsZero() {
		intervention.At = now
	}
	order := request.WorkOrder
	if order.CreatedAt.IsZero() {
		order.CreatedAt = now
	}
	if order.QueueEnteredAt.IsZero() {
		order.QueueEnteredAt = order.CreatedAt
	}
	if order.QueueDeadline.IsZero() {
		order.QueueDeadline = order.QueueEnteredAt.Add(config.DefaultWorkOrderQueueTimeout)
	}
	order.State, order.Claimable, order.UpdatedAt = core.WorkOrderQueued, true, now
	if m.taskBlockedLocked(order.TaskID) {
		order.QueueBlockedAt, order.Claimable = order.QueueEnteredAt, false
	}

	fromState, fromStage := task.State, task.NextStage
	task.State, task.NextStage, task.RecoveryStage = state, core.StageImplement, ""
	task.GateKind = core.GateKindFor(state, transitionCommand)
	m.tasks[task.ID] = task
	m.nextReviewID++
	intervention.ID = m.nextReviewID
	m.interventions[task.ID] = append(m.interventions[task.ID], intervention)
	m.appendEventLocked(ctx, core.Event{TaskID: task.ID, Kind: "intervention.redirect", ActorID: intervention.ActorID, ActorRole: intervention.ActorRole, Payload: core.JSONPayload(map[string]any{"reason_code": intervention.ReasonCode, "comment": intervention.Comment}), At: intervention.At})
	m.appendEventLocked(ctx, core.Event{TaskID: task.ID, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": fromState, "to": state, "command": transitionCommand})})
	m.appendEventLocked(ctx, core.Event{TaskID: task.ID, Kind: "pipeline.transition_decided", Payload: core.JSONPayload(map[string]any{"from_stage": fromStage, "next_stage": core.StageImplement, "recovery_stage": "", "state": state})})
	m.jobs[task.ID] = append(m.jobs[task.ID], request.Job)
	m.appendEventLocked(ctx, core.Event{TaskID: task.ID, JobID: request.Job.ID, Kind: "job.created", Payload: core.JSONPayload(request.Job)})
	m.workOrders[order.ID] = order
	m.appendEventLocked(ctx, core.Event{TaskID: task.ID, JobID: request.Job.ID, Kind: "work_order.created", Payload: WorkOrderEventPayload(order)})
	m.appendEventLocked(ctx, core.Event{TaskID: task.ID, JobID: request.Job.ID, Kind: "pipeline.awaiting_work_order", Payload: core.JSONPayload(map[string]any{"stage": core.StageImplement, "execution": "mcp", "reason_code": "merge-conflict"})})
	m.appendEventLocked(ctx, core.Event{TaskID: task.ID, JobID: request.Job.ID, Kind: "merge.conflict_fix_dispatched", Payload: core.JSONPayload(map[string]any{"workspace": task.Workspace, "task_id": task.ID, "reason_code": "merge-conflict", "approved_head": request.ApprovedHead, "new_head": request.NewHead, "work_order_id": order.ID})})
	return ConflictFixResult{WorkOrder: order, Created: true}, nil
}

// ClaimBaseConflictCheck is a compare-and-set on base_conflict_checked_at. A
// missing, foreign-workspace, or already-stamped order is not claimed.
func (m *memory) ClaimBaseConflictCheck(ctx context.Context, workOrderID string, at time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	order, ok := m.workOrders[workOrderID]
	if !ok || !order.BaseConflictCheckedAt.IsZero() {
		return false, nil
	}
	if selected, present := WorkspaceFromContext(ctx); present && selected != "" && m.tasks[order.TaskID].Workspace != selected {
		return false, nil
	}
	order.BaseConflictCheckedAt = at.UTC()
	m.workOrders[workOrderID] = order
	return true, nil
}

// SubmitImplementationCommand validates the exact job before any write, so
// the memory backend's single mutation lock gives the same all-or-nothing
// result as the SQL transactions.
func (m *memory) SubmitImplementationCommand(ctx context.Context, lease taskops.TaskLease, request ImplementationSubmission) (core.Job, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Job{}, err
	}
	request, err := NormalizeImplementationSubmission(ctx, request)
	if err != nil {
		return core.Job{}, err
	}
	decisions, err := PrepareTaskDecisions(ctx, nil, request.Order.TaskID, request.Decisions)
	if err != nil {
		return core.Job{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.checkWorkOrderTokenLocked(ctx); err != nil {
		return core.Job{}, err
	}
	order := request.Order
	job, index, found := m.findJobLocked(order.JobID)
	if err := ValidateSubmissionJob(order, job, found); err != nil {
		return core.Job{}, err
	}
	if current, ok := m.workOrders[order.ID]; !ok || current.TaskID != order.TaskID || current.JobID != order.JobID || current.Stage != core.StageImplement {
		return core.Job{}, fmt.Errorf("work order %s does not match its submission", order.ID)
	}
	if request.HeadRisk != nil {
		task, ok := m.tasks[order.TaskID]
		if !ok {
			return core.Job{}, fmt.Errorf("task %s: %w", order.TaskID, ErrNotFound)
		}
		if _, err := m.planHeadRiskOrderLocked(ctx, task, *request.HeadRisk); err != nil {
			return core.Job{}, err
		}
	}
	if request.DisputeEscalation != nil {
		task, ok := m.tasks[order.TaskID]
		if !ok {
			return core.Job{}, fmt.Errorf("task %s: %w", order.TaskID, ErrNotFound)
		}
		if _, err := core.TransitionTask(task.State, core.TaskGateFindingDispute); err != nil {
			return core.Job{}, err
		}
	}
	if len(request.FindingDispositions) > 0 {
		if err := ValidateFindingDispositionsAgainstLedger(request.FindingDispositions, m.taskFindings[order.TaskID]); err != nil {
			return core.Job{}, err
		}
	}
	recordDecisions, err := planTaskDecisions(ctx, m.decisionRowsLocked(ctx), order.TaskID, decisions, m.workOrders[order.ID])
	if err != nil {
		return core.Job{}, err
	}
	if err := m.updateWorkOrderSubmissionLocked(ctx, lease, order, request.ReviewSeats, request.Governance, request.SubmissionNotes, core.WorkOrderCmdSubmitForReview); err != nil {
		return core.Job{}, err
	}
	if err := m.recordSubmittedDecisionsLocked(ctx, order, order.HeadSHA, recordDecisions); err != nil {
		return core.Job{}, err
	}
	if len(request.FindingDispositions) > 0 {
		m.applyFindingDispositionsLocked(order.TaskID, request.FindingDispositions, time.Now().UTC())
	}
	if request.ResetSeatCoverage {
		workspace, _ := WorkspaceFromContext(ctx)
		if task, ok := m.tasks[order.TaskID]; ok && task.Workspace != "" {
			workspace = task.Workspace
		}
		m.clearSeatApprovalCoverageLocked(workspace, order.TaskID)
	}
	if request.DocumentationChecked {
		workspace, _ := WorkspaceFromContext(ctx)
		key := memoryScopedKey{workspace: workspace, id: order.TaskID}
		if request.DocumentationEvidence == nil {
			delete(m.documentationEvidence[key], order.HeadSHA)
		} else {
			if m.documentationEvidence == nil {
				m.documentationEvidence = map[memoryScopedKey]map[string]core.DocumentationGateEvidence{}
			}
			if m.documentationEvidence[key] == nil {
				m.documentationEvidence[key] = map[string]core.DocumentationGateEvidence{}
			}
			m.documentationEvidence[key][order.HeadSHA] = cloneDocumentationEvidence(*request.DocumentationEvidence)
		}
	}
	ended := request.EndedAt.UTC()
	if ended.IsZero() {
		ended = time.Now().UTC()
	}
	job.State, job.EndedAt = core.JobDone, ended
	m.jobs[job.TaskID][index] = job
	m.appendEventLocked(ctx, core.Event{TaskID: job.TaskID, JobID: job.ID, Kind: "job.updated", Payload: core.JSONPayload(job)})
	if request.HeadRisk != nil {
		if _, err := m.applyHeadRiskOrderLocked(ctx, m.tasks[order.TaskID], *request.HeadRisk); err != nil {
			return core.Job{}, err
		}
	}
	if request.DisputeEscalation != nil {
		task := m.tasks[order.TaskID]
		fromState := task.State
		fromStage := task.NextStage
		nextState, err := core.TransitionTask(fromState, core.TaskGateFindingDispute)
		if err != nil {
			return core.Job{}, err
		}
		task.State = nextState
		task.GateKind = core.GateKindFor(nextState, core.TaskGateFindingDispute)
		task.NextStage = ""
		task.RecoveryStage = core.StageImplement
		m.tasks[task.ID] = task
		m.appendEventLocked(ctx, core.Event{
			TaskID:  task.ID,
			JobID:   order.JobID,
			Kind:    FindingDisputeEscalatedEventKind,
			Payload: core.JSONPayload(map[string]any{"work_order_id": order.ID, "head_sha": request.DisputeEscalation.HeadSHA, "rationale": request.DisputeEscalation.Rationale, "review_round": request.DisputeEscalation.ReviewRound}),
		})
		m.appendEventLocked(ctx, core.Event{
			TaskID:  task.ID,
			JobID:   order.JobID,
			Kind:    "task.state_changed",
			Payload: core.JSONPayload(map[string]any{"from": fromState, "to": nextState, "command": core.TaskGateFindingDispute, "recovery_stage": core.StageImplement}),
		})
		m.appendEventLocked(ctx, core.Event{
			TaskID:  task.ID,
			JobID:   order.JobID,
			Kind:    "pipeline.transition_decided",
			Payload: core.JSONPayload(map[string]any{"from_stage": fromStage, "next_stage": "", "recovery_stage": core.StageImplement, "state": nextState}),
		})
	}
	return job, nil
}

func (m *memory) AttachSubmissionGovernance(ctx context.Context, taskID, repository string, changedPaths []string, attribution SubmissionGovernanceAttribution) (core.SubmissionGovernanceResult, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.SubmissionGovernanceResult{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks[taskID]
	workspace := workspaceOrDefault(ctx, "")
	contextWorkspace, workspaceScoped := WorkspaceFromContext(ctx)
	if !ok || (workspaceScoped && task.Workspace != contextWorkspace) {
		return core.SubmissionGovernanceResult{}, fmt.Errorf("task %s: %w", taskID, ErrNotFound)
	}
	if core.TaskTerminal(task.State) {
		return core.SubmissionGovernanceResult{}, ErrTaskTerminal
	}
	designs := make([]core.GovernanceDesignContext, 0)
	for key, document := range m.systemDesigns {
		if key.workspace != workspace || document.CurrentVersion < 1 || document.Archived {
			continue
		}
		versions := m.systemDesignVersions[key]
		if document.CurrentVersion > len(versions) {
			return core.SubmissionGovernanceResult{}, fmt.Errorf("system design %s current version %d is unavailable", document.ID, document.CurrentVersion)
		}
		version := versions[document.CurrentVersion-1]
		designs = append(designs, core.GovernanceDesignContext{ID: document.ID, Title: document.Title, Category: document.Category, Version: version.Version, Content: version.Content, Governs: append([]core.GovernedScope(nil), version.Governs...)})
	}
	_, active := ActiveTaskContextReferences(m.events[taskID])
	result, events, err := PlanSubmissionGovernance(core.ResolveGovernedDesigns(designs, repository, changedPaths), active, attribution)
	if err != nil {
		return core.SubmissionGovernanceResult{}, err
	}
	now := time.Now().UTC()
	for _, event := range events {
		event.TaskID = taskID
		event.At = now
		m.appendEventLocked(ctx, event)
	}
	return result, nil
}

func (m *memory) BindTaskApproval(ctx context.Context, id, headSHA string) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks[id]
	if !ok {
		return fmt.Errorf("task %s not found", id)
	}
	headSHA = strings.TrimSpace(headSHA)
	if headSHA == "" {
		return fmt.Errorf("approved head SHA is required")
	}
	task.ReviewedHeadSHA, task.ApprovedHeadSHA, task.ApprovalStale = headSHA, headSHA, false
	task.RefreshBaselineSHA, task.RefreshHeadSHA, task.RefreshReviewScope = "", "", ""
	m.tasks[id] = task
	m.appendEventLocked(ctx, core.Event{TaskID: id, Kind: "approval.bound", Payload: core.JSONPayload(map[string]any{"workspace": task.Workspace, "task_id": id, "approved_head": headSHA})})
	return nil
}

func (m *memory) MarkTaskApprovalStale(ctx context.Context, id, approvedHeadSHA, newHeadSHA, scope, reason string) (bool, error) {
	if _, err := RequireActor(ctx); err != nil {
		return false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks[id]
	if !ok {
		return false, fmt.Errorf("task %s not found", id)
	}
	if approvedHeadSHA == "" || newHeadSHA == "" || approvedHeadSHA == newHeadSHA {
		return false, fmt.Errorf("distinct approved and new head SHAs are required")
	}
	if task.ApprovalStale && task.RefreshBaselineSHA == approvedHeadSHA && task.RefreshHeadSHA == newHeadSHA {
		return false, nil
	}
	task.ApprovedHeadSHA, task.ApprovalStale = approvedHeadSHA, true
	task.RefreshBaselineSHA, task.RefreshHeadSHA, task.RefreshReviewScope = approvedHeadSHA, newHeadSHA, scope
	task.ReviewedHeadSHA = newHeadSHA
	m.supersedeVerificationLocked(ctx, id, newHeadSHA)
	m.tasks[id] = task
	m.appendEventLocked(ctx, core.Event{TaskID: id, Kind: "approval.stale", Payload: core.JSONPayload(map[string]any{"workspace": task.Workspace, "task_id": id, "reason_code": reason, "approved_head": approvedHeadSHA, "new_head": newHeadSHA, "review_scope": scope})})
	return true, nil
}

func (m *memory) AdvanceTaskRefreshHead(ctx context.Context, id, newHeadSHA string) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks[id]
	if !ok {
		return fmt.Errorf("task %s not found", id)
	}
	newHeadSHA = strings.TrimSpace(newHeadSHA)
	if newHeadSHA == "" {
		return fmt.Errorf("new head SHA is required")
	}
	if !task.ApprovalStale {
		return fmt.Errorf("task %s has no stale approval to refresh", id)
	}
	scope := ClearedRefreshExemption(task.RefreshReviewScope)
	if task.RefreshHeadSHA == newHeadSHA && task.RefreshReviewScope == scope {
		return nil
	}
	prior := task.RefreshHeadSHA
	task.RefreshHeadSHA, task.ReviewedHeadSHA, task.RefreshReviewScope = newHeadSHA, newHeadSHA, scope
	m.supersedeVerificationLocked(ctx, id, newHeadSHA)
	m.tasks[id] = task
	m.appendEventLocked(ctx, core.Event{TaskID: id, Kind: "review.refresh_head_advanced", Payload: core.JSONPayload(map[string]any{"workspace": task.Workspace, "task_id": id, "approved_head": task.RefreshBaselineSHA, "prior_head": prior, "new_head": newHeadSHA, "review_scope": task.RefreshReviewScope})})
	return nil
}

func (m *memory) SkipTaskRefresh(ctx context.Context, id, newHeadSHA, reason string) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks[id]
	if !ok {
		return fmt.Errorf("task %s not found", id)
	}
	if task.SetupContract.VerifyStage {
		return fmt.Errorf("verify-stage tasks cannot skip refresh verification")
	}
	if AtMergeApprovalGate(task) {
		// At the merge approval gate the skip moves the reviewed head only
		// (req-review-gates-evidence AC-4.7).
		if !GateRefreshSkipDue(task, newHeadSHA) {
			return nil
		}
		baseline := task.ReviewedHeadSHA
		task = ReturnToGateAfterRefresh(task, newHeadSHA)
		m.supersedeVerificationLocked(ctx, id, newHeadSHA)
		m.tasks[id] = task
		m.appendEventLocked(ctx, RefreshSkippedEvent(task.Workspace, id, reason, baseline, newHeadSHA))
		return nil
	}
	baseline := task.ApprovedHeadSHA
	task.ReviewedHeadSHA, task.ApprovedHeadSHA, task.ApprovalStale = newHeadSHA, newHeadSHA, false
	task.RefreshBaselineSHA, task.RefreshHeadSHA, task.RefreshReviewScope = "", "", ""
	m.tasks[id] = task
	m.appendEventLocked(ctx, RefreshSkippedEvent(task.Workspace, id, reason, baseline, newHeadSHA))
	return nil
}

func (m *memory) CompleteAdvisoryPolishSubmissionCommand(ctx context.Context, lease taskops.TaskLease, taskID, jobID, headSHA string, verifyStage bool) (core.Task, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Task{}, err
	}
	if !lease.ValidFor(taskID) {
		return core.Task{}, fmt.Errorf("advisory polish completion requires a valid taskops lease")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks[taskID]
	if !ok {
		return core.Task{}, fmt.Errorf("task %s: %w", taskID, ErrNotFound)
	}
	if verifyStage {
		fromState, fromStage := task.State, task.NextStage
		state, err := core.TransitionTask(fromState, core.TaskStageAdvance)
		if err != nil {
			return core.Task{}, err
		}
		task.PolishPending = false
		task.PolishFastCloseActive = true
		task.PolishFallbackDelta = false
		task.PolishHeadSHA = headSHA
		task.ReviewedHeadSHA = headSHA
		task.State, task.NextStage, task.RecoveryStage = state, core.StageVerify, ""
		task.GateKind = core.GateKindFor(state, core.TaskStageAdvance)
		m.tasks[taskID] = task
		m.appendEventLocked(ctx, core.Event{TaskID: taskID, JobID: jobID, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": fromState, "to": state, "command": core.TaskStageAdvance})})
		m.appendEventLocked(ctx, core.Event{TaskID: taskID, JobID: jobID, Kind: "pipeline.transition_decided", Payload: core.JSONPayload(map[string]any{"from_stage": fromStage, "next_stage": core.StageVerify, "recovery_stage": "", "state": state})})
		return task, nil
	}
	_, riskHold, err := RiskAcceptanceHold(task, m.riskRatingsLocked(ctx, task), m.riskAcceptanceReadsLocked(task))
	if err != nil {
		return core.Task{}, err
	}
	command, next, recovery := AdvisoryPolishFastCloseTransition(task, riskHold)
	fromState, fromStage := task.State, task.NextStage
	state, err := core.TransitionTask(fromState, command)
	if err != nil {
		return core.Task{}, err
	}
	baseline := task.PolishBaselineSHA
	round := task.PolishRound
	task.ReviewedHeadSHA = headSHA
	if command == core.TaskReviewAccept {
		task.ApprovedHeadSHA = headSHA
		task.ApprovalStale = false
	}
	task.PolishPending = false
	task.PolishFastCloseActive = false
	task.PolishFallbackDelta = false
	task.PolishBaselineSHA = ""
	task.PolishHeadSHA = ""
	task.PolishRound = 0
	task.PolishCitedPaths = nil
	task.State, task.NextStage, task.RecoveryStage = state, next, recovery
	task.GateKind = core.GateKindFor(state, command)
	m.tasks[taskID] = task
	m.appendEventLocked(ctx, AdvisoryPolishFastClosedEvent(task, jobID, round, baseline, headSHA, false))
	m.appendEventLocked(ctx, core.Event{TaskID: taskID, JobID: jobID, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": fromState, "to": state, "command": command})})
	m.appendEventLocked(ctx, core.Event{TaskID: taskID, JobID: jobID, Kind: "pipeline.transition_decided", Payload: core.JSONPayload(map[string]any{"from_stage": fromStage, "next_stage": next, "recovery_stage": recovery, "state": state})})
	return task, nil
}

func (m *memory) ClearAdvisoryPolishExemptionCommand(ctx context.Context, lease taskops.TaskLease, taskID, jobID, headSHA, reason string, nextStage core.Stage) (core.Task, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.Task{}, err
	}
	if !lease.ValidFor(taskID) {
		return core.Task{}, fmt.Errorf("advisory polish exemption clear requires a valid taskops lease")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	task, ok := m.tasks[taskID]
	if !ok {
		return core.Task{}, fmt.Errorf("task %s: %w", taskID, ErrNotFound)
	}
	baseline := task.PolishBaselineSHA
	round := task.PolishRound
	if nextStage != "" {
		fromState, fromStage := task.State, task.NextStage
		state, err := core.TransitionTask(fromState, core.TaskStageAdvance)
		if err != nil {
			return core.Task{}, err
		}
		task.State, task.NextStage, task.RecoveryStage = state, nextStage, ""
		task.GateKind = core.GateKindFor(state, core.TaskStageAdvance)
		m.appendEventLocked(ctx, core.Event{TaskID: taskID, JobID: jobID, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": fromState, "to": state, "command": core.TaskStageAdvance})})
		m.appendEventLocked(ctx, core.Event{TaskID: taskID, JobID: jobID, Kind: "pipeline.transition_decided", Payload: core.JSONPayload(map[string]any{"from_stage": fromStage, "next_stage": nextStage, "recovery_stage": "", "state": state})})
	}
	task.PolishPending = false
	task.PolishFastCloseActive = false
	task.PolishFallbackDelta = true
	if headSHA != "" {
		task.PolishHeadSHA = headSHA
	}
	m.tasks[taskID] = task
	if reason != "" {
		m.appendEventLocked(ctx, AdvisoryPolishExemptionClearedEvent(task, jobID, round, baseline, headSHA, reason))
	}
	return task, nil
}

// refuseCoverage is a refused review verdict whose done criteria coverage the
// calling agent corrects. Its message is the text the error had before
// (req-refusal-next-step AC-1.1, AC-1.3).
func refuseCoverage(code, step, format string, args ...any) error {
	err := fmt.Errorf(format, args...)
	return core.RefuseInput(err, code, err.Error(), core.RefusalUnchangedVerdict, step)
}

// MaxSubmissionNotesBytes bounds an implementer's submission notes in UTF-8
// bytes. The notes reach every review and head-risk order of the submitted
// head next to the inline diff and pull request description, so the bound
// keeps that delivery small enough to read in one response.
const MaxSubmissionNotesBytes = 32 << 10

// NormalizeSubmissionNotes trims surrounding whitespace and refuses notes
// that are not valid UTF-8, hold a control character other than tab, line
// feed, or carriage return, or exceed MaxSubmissionNotesBytes after trimming.
// Control characters are refused because PostgreSQL cannot store a NUL in a
// JSON payload, and every backend must accept or refuse the same notes.
func NormalizeSubmissionNotes(notes string) (string, error) {
	notes = strings.TrimSpace(notes)
	if notes == "" {
		return "", nil
	}
	if !utf8.ValidString(notes) {
		cause := errors.New("submission_notes must be valid UTF-8 text")
		return "", core.RefuseInput(cause, "submission_notes_invalid", cause.Error(), core.RefusalUnchangedChange, "Send submission_notes as plain UTF-8 text.")
	}
	for _, r := range notes {
		if unicode.IsControl(r) && r != '\t' && r != '\n' && r != '\r' {
			cause := errors.New("submission_notes must not contain control characters other than tab and line breaks")
			return "", core.RefuseInput(cause, "submission_notes_invalid", cause.Error(), core.RefusalUnchangedChange, "Remove control characters from submission_notes.")
		}
	}
	if len(notes) > MaxSubmissionNotesBytes {
		cause := fmt.Errorf("submission_notes is %d bytes; the limit is %d bytes", len(notes), MaxSubmissionNotesBytes)
		return "", core.RefuseInput(cause, "submission_notes_too_long", cause.Error(), core.RefusalUnchangedChange, fmt.Sprintf("Shorten submission_notes to at most %d bytes.", MaxSubmissionNotesBytes))
	}
	return notes, nil
}

// LatestSubmissionNotes returns the notes of the latest accepted
// implementation submission at headSHA, read from the task's events in
// order. An order's submission is its first work_order.updated event in the
// submitted state. Later events of the same order, such as a usage report
// after submission, are not submissions and never replace its notes. Only
// the latest submission at that head counts, so a later submission without
// notes at the same head delivers none, and notes never carry over from
// another head. With an empty headSHA the latest submission of any head
// counts. It returns empty when no such submission exists or the submission
// recorded no notes.
func LatestSubmissionNotes(events []core.Event, headSHA string) string {
	headSHA = strings.TrimSpace(headSHA)
	submitted := map[string]bool{}
	notes := ""
	for _, event := range events {
		if event.Kind != "work_order.updated" {
			continue
		}
		var recorded struct {
			ID              string              `json:"id"`
			Stage           core.Stage          `json:"stage"`
			State           core.WorkOrderState `json:"state"`
			HeadSHA         string              `json:"head_sha"`
			SubmissionNotes string              `json:"submission_notes"`
		}
		if json.Unmarshal(event.Payload, &recorded) != nil || recorded.ID == "" || recorded.Stage != core.StageImplement || recorded.State != core.WorkOrderSubmitted || recorded.HeadSHA == "" {
			continue
		}
		if submitted[recorded.ID] {
			continue
		}
		submitted[recorded.ID] = true
		if headSHA != "" && recorded.HeadSHA != headSHA {
			continue
		}
		notes = recorded.SubmissionNotes
	}
	return notes
}
