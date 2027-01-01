package nextaction

import (
	"encoding/json"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
)

const (
	ActorNone       = "none"
	ActorOperator   = "operator"
	ActorFactory    = "factory"
	ActorAgent      = "agent"
	ActorDependency = "dependency"
)

const (
	KindTerminal          = "terminal"
	KindParked            = "parked"
	KindDispatchExhausted = "dispatch_exhausted"
	KindPlanApproval      = "plan_approval"
	KindPlanRevision      = "plan_revision"
	KindMergeApproval     = "merge_approval"
	KindReviewBounceLimit = "review_bounce_limit"
	KindFindingDispute    = "finding_dispute"
	KindJobFailure        = "job_failure"
	KindMergeConflict     = "merge_conflict"
	KindMergeExecution    = "merge_execution"
	KindKitChange         = "kit_change"
	KindCheckHold         = "check_hold"
	KindMerging           = "merging"

	KindAgentQuestion           = "agent_question"
	KindVerificationDisposition = "verification_disposition"
	KindForgeFailure            = "forge_failure"
	KindReviewRecovery          = "review_recovery"
	KindDependencyUnsatisfiable = "dependency_unsatisfiable"
	KindStalled                 = "stalled"
	KindBlocked                 = "blocked"
	KindWorking                 = "working"
	KindQueued                  = "queued"
	KindRetrying                = "retrying"
)

const (
	StallRetrySuppressed            = "retry_suppressed"
	StallTimedOut                   = "timed_out"
	StallUnclaimable                = "unclaimable"
	StallDispatchFailing            = "dispatch_failing"
	StallAutomaticRecoveryExhausted = "automatic_recovery_exhausted"
	// StallIdenticalFailure is an order whose retries stopped because the same
	// failure came back. Conveyor never recovers it: a person retries it once,
	// makes the task wait for another, or closes the task
	// (req-bounded-automatic-recovery REQ-2; DEC-207).
	StallIdenticalFailure = "identical_failure"
	// StallClaimFailing is an observed reason: the order's consecutive claims
	// failed in the backend at least ClaimFailureStallThreshold times
	// (feature-operator-next-action NA-3, Claim-failure stall).
	StallClaimFailing = "claim_failing"
)

// ClaimFailureStallThreshold is the consecutive backend-failed claim count
// at which a queued order states the claim_failing stall.
const ClaimFailureStallThreshold = 3

const (
	ReleaseCheckpoint = "checkpoint"
	ReleaseExpired    = "expired"
	ReleaseReleased   = "released"
)

const ConflictFixReason = "merge-conflict"

// Input is everything Project needs. The store assembler fills it; Project
// does not read the store.
type Input struct {
	Task            core.Task
	Orders          []core.WorkOrder
	LatestSpec      *SpecRef
	GateSpecVersion int
	Markers         Markers
	// PendingProposals is the workspace's pending document proposals, read
	// for agent-question presentation only. It never selects a row or changes
	// claim eligibility (req-260810-23b69f REQ-3; DEC-102(6);
	// req-operator-next-action AC-1.6, AC-2.3).
	PendingProposals []ProposalRef
	// CitedDocuments is filled for an authority_conflict checkpoint only:
	// each cited document's current confirmed version and, for a System
	// Design attached to the task, its pinned version. A missing, archived,
	// or unconfirmed document is absent (feature-operator-next-action NA-3,
	// Agent-question presentation).
	CitedDocuments map[string]CitedDocument
	// CitedDecisions holds, by ID, each cited decision the store has, the
	// decisions that replaced it in turn, and those proposed to replace it. A
	// decision the workspace does not have is absent (DEC-199).
	CitedDecisions map[string]core.Decision

	Blockers []BlockerRef
	// Blocks is the task's open dependents: the tasks whose latest queued
	// order names this task in blocking_task_ids, ordered by task ID. The
	// assembler reads them from the same dependency read that fills
	// Blockers on the dependent side (feature-operator-next-action NA-3,
	// Dependents).
	Blocks []BlockerRef
	// Dispositions is row 11's disposition set of a verify order released at
	// a sealed verification checkpoint, keyed by that order's ID
	// (component-next-action invariant 15).
	Dispositions   map[string]DispositionInput
	MergeConflict  MergeConflict
	MergeReadiness *MergeReadiness
	// CheckStatus is the recorded check status of the approved head of an
	// approved task with the merge gate off, read only for such a task
	// (component-submission-merge, Check status).
	CheckStatus CheckStatus
	// KitChange is the recorded change to approved verification kits that waits
	// for a person, and nil when none waits. It names the approved head of an
	// approved task, under either merge gate setting.
	KitChange *KitChange
	// RiskHumanApprovals is the number of human approvals an enforcing task
	// requires, read from its recorded ratings for an approved task or a task
	// at the merge gate, and 0 for every other task. A count of one or more
	// puts the task behind the merge gate whatever its frozen merge_approval
	// says (DEC-124(2); req-risk-based-review REQ-8, AC-8.2).
	RiskHumanApprovals int
	// RiskApprovals is the approval evaluation of an enforcing task that is
	// approved or at the merge gate and requires one or more approvals, and
	// nil for every other task (req-risk-based-review AC-11.1).
	RiskApprovals *RiskApprovals
	// PlanRiskOrder is the risk order of the plan version that waits at an
	// enforcing task's plan approval gate, read fresh by the assembler, and
	// nil for every other task. An open order of the version the gate holds,
	// one neither completed nor cancelled, selects the plan risk wait row
	// (req-risk-based-review AC-11.3; component-next-action, The statement,
	// row 3a).
	PlanRiskOrder  *PlanRiskOrderRef
	Recommendation string
	Assignee       *core.TaskAssignee
	Capabilities   map[core.Capability]bool
	LiveClaimants  *ClaimantView
	Recovery       map[string]AutomaticRecovery
	// ClaimFailures is the batch's claim-failure records, keyed by order ID.
	// An absent entry means the order's last claim did not fail in the
	// backend (component-work-orders, Claim admission).
	ClaimFailures map[string]core.WorkOrderClaimFailure
	Now           time.Time
	// PullRequest is the recorded pull-request number, zero when none is
	// recorded.
	PullRequest int
	// BounceCount is the recorded bounce count that produced a
	// review_bounce_limit gate, zero when none is recorded.
	BounceCount        int
	BounceFeedback     string
	FrozenReviewPolicy *FrozenReviewPolicySummary
	FindingDispute     *FindingDisputeDetails
	// GateSource is the source recorded by the event that produced the
	// current review_bounce_limit or job_failure gate, such as
	// "spec.output_invalid", and empty when that event records none. It
	// selects the gate's catalogue wording and is never interpolated into it
	// (component-next-action invariant 18).
	GateSource string
	// AgentReviews counts the agent approvals of an enforcing task at a
	// review-sourced review_bounce_limit gate, and is zero for every other
	// task. A short count withholds Approve there.
	AgentReviews core.AgentReviewCount
}

// Disposition is one entry of a verify order's disposition set. A client
// copies context_id, run_id, operation_ids, and input_digest into one entry of
// the verification object it sends to POST /v1/work-orders/{id}/recover, with
// the operator's disposition. subject and state describe the attempt and are
// never sent (component-next-action invariant 15;
// component-verification-service invariant 45).
type Disposition struct {
	ContextID    string   `json:"context_id"`
	RunID        string   `json:"run_id"`
	OperationIDs []string `json:"operation_ids"`
	InputDigest  string   `json:"input_digest"`
	// Subject is kit:<kit-id>/<exercise-id> or ordinary:<obligation-id>.
	Subject string `json:"subject"`
	// State is the attempt's state.
	State string `json:"state"`
}

// DispositionInput is the assembler's reading of one verify order's
// disposition set: the whole set, ordered by attempt start time and then run
// ID, which the recovery validator accepts, or the refusal that explains why
// it cannot be stated.
type DispositionInput struct {
	Set     []Disposition
	Refusal string
}

// Markers are the activity facts the assembler already folded.
type Markers struct {
	ForgeFailure bool
	// StoppedVerificationDelivery is set when the forge failure is a
	// verification summary that Conveyor stopped retrying.
	StoppedVerificationDelivery *StoppedVerificationDelivery
	ReviewRecovery              bool
	InterruptedReview           bool
	UserChangesRequested        bool
	ParkCommand                 string
	VerificationDisposition     bool
	CheckpointDecision          bool
	Checkpoint                  string
	CheckpointClass             string
	Citations                   []core.WorkOrderAuthorityConflictCitation
	ReleaseOutcome              string
}

// StoppedVerificationDelivery is a verification summary that did not reach the
// pull request and that Conveyor no longer retries. ErrorMessage is the fixed
// text of the class, never GitHub's own.
type StoppedVerificationDelivery struct {
	ErrorClass   string `json:"error_class"`
	ErrorMessage string `json:"error_message"`
	// AutomaticRounds is how many automatic rounds the delivery had in its
	// recovery window before it stopped: none or one.
	AutomaticRounds int `json:"automatic_rounds"`
}

// StoppedDelivery is the reason code and catalogue variant of a forge failure
// that is a stopped verification summary.
const StoppedDelivery = "verification_delivery_stopped"

// Reason codes and catalogue variants of a merging task whose last check-status
// read went unanswered.
const (
	CheckReadFailed           = "check_read_failed"
	CheckReadRetriesExhausted = "check_read_retries_exhausted"
)

// Reasons a check-status hold names the operator.
const (
	CheckHoldFailed     = "failed"
	CheckHoldStuck      = "stuck"
	CheckHoldPermission = "permission"
)

// CheckHoldStuckRead is the catalogue variant of a stuck hold whose deadline
// read failed: it names the failure, not a check GitHub reported at that read.
const CheckHoldStuckRead = "stuck_read_failed"

// CheckRef is one check as a hold or a wait names it. URL is the check's page
// on GitHub, which is how the operator reruns it.
type CheckRef struct {
	Name  string `json:"name"`
	State string `json:"state"`
	URL   string `json:"url,omitempty"`
}

// CheckHold is a standing hold, folded from merge.check_hold events. AfterStuck
// marks a permission hold that replaced a stuck hold, so the next read GitHub
// answers decides as if the stuck hold stood (req-review-gates-evidence AC-1.11;
// component-submission-merge invariant 62).
type CheckHold struct {
	Reason      string
	Checks      []CheckRef
	ReadFailure string
	Remedy      string
	AfterStuck  bool
}

// CheckStatus is the recorded check status of one head, already folded from
// events. Waiting names what the task waits on while a recorded deadline
// stands, ReadFailure names a failed read in that wait, and RetriesExhausted
// says the job's bounded retries for that failure ended.
type CheckStatus struct {
	Hold             *CheckHold
	Waiting          []CheckRef
	ReadFailure      string
	RetriesExhausted bool
}

// StuckStands reports a stuck hold, or a permission hold that took its place.
// Either way no new deadline is recorded, and a read that finds a check pending
// keeps or restores the stuck hold (component-submission-merge invariants 61, 62).
func (s CheckStatus) StuckStands() bool {
	return s.Hold != nil && (s.Hold.Reason == CheckHoldStuck || s.Hold.AfterStuck)
}

// KitChange is a change to approved verification kits that a person must
// decide. The commits and the digest are what the decision routes take, so a
// person decides exactly the change that the statement names.
type KitChange struct {
	Kits         []string `json:"kits"`
	BaseSHA      string   `json:"base_sha"`
	HeadSHA      string   `json:"head_sha"`
	ChangeDigest string   `json:"change_digest"`
}

// MergeConflict is the open conflict episode, already folded from events.
type MergeConflict struct {
	Open        bool
	Exhausted   bool
	NextRetryAt time.Time
}

// AutomaticRecovery is the AR-6 hook, keyed by work-order ID. An absent entry
// means the order has no scheduled or exhausted automatic recovery and did not
// stop at an identical failure. Attempt is the window-local number of the
// scheduled recovery. Count is the number of recoveries that the window has
// had, which the two recovery stops state
// (req-bounded-automatic-recovery REQ-5).
type AutomaticRecovery struct {
	NextAt    *time.Time
	Exhausted bool
	Attempt   int
	Count     int
}

// CitedDocument is one cited document's authority as the assembler read it.
// PinnedVersion is zero unless the document is a System Design attached to
// the task.
type CitedDocument struct {
	CurrentVersion int
	PinnedVersion  int
}

// citedFacts gathers what the input read for the cited items.
func (in Input) citedFacts() CitedAuthorityFacts {
	return CitedAuthorityFacts{Documents: in.CitedDocuments, Pending: in.PendingProposals, Decisions: in.CitedDecisions}
}

type SpecRef struct {
	Version int
}

// PlanRiskOrderRef is the risk order that rates one plan version: the
// version its subject names and the order as the task's order read states it.
type PlanRiskOrderRef struct {
	PlanVersion int
	Order       core.WorkOrder
}

// ProposalRef names one pending proposal. A document version carries Version.
// A decision proposal has no version: it names the decision it would replace
// and whether that replacement can still be confirmed, with the reason when it
// cannot (DEC-199).
type ProposalRef struct {
	Tier                  string `json:"tier"`
	ID                    string `json:"id"`
	Version               int    `json:"version,omitempty"`
	Supersedes            string `json:"supersedes,omitempty"`
	CanConfirm            *bool  `json:"can_confirm,omitempty"`
	ConfirmWithheldReason string `json:"confirm_withheld_reason,omitempty"`
}

// citedID is the cited item the proposal would change: the decision a
// decision proposal replaces, or the document itself.
func (ref ProposalRef) citedID() string {
	if ref.Tier == decisionTier {
		return ref.Supersedes
	}
	return ref.ID
}

// CitationRef is one checkpoint citation as details state it. A document
// citation carries the cited version and clause unchanged. A decision has no
// version, so its citation carries its title and its confirmed replacement
// instead (req-260820-394cac AC-4.1; DEC-199).
type CitationRef struct {
	DocumentID           string `json:"document_id"`
	CitedVersion         int    `json:"cited_version"`
	StatementOrSectionID string `json:"statement_or_section_id,omitempty"`
	DocumentKind         string `json:"document_kind,omitempty"`
	DocumentTitle        string `json:"document_title,omitempty"`
	ConfirmedSuccessorID string `json:"confirmed_successor_id,omitempty"`
	NewerConfirmed       bool   `json:"newer_confirmed,omitempty"`
}

// MarshalJSON leaves cited_version out of a decision citation and always
// states newer_confirmed there; a document citation keeps its recorded fields.
func (ref CitationRef) MarshalJSON() ([]byte, error) {
	if ref.DocumentKind != decisionTier {
		return json.Marshal(core.WorkOrderAuthorityConflictCitation{DocumentID: ref.DocumentID, CitedVersion: ref.CitedVersion, StatementOrSectionID: ref.StatementOrSectionID})
	}
	return json.Marshal(struct {
		DocumentKind         string `json:"document_kind"`
		DocumentID           string `json:"document_id"`
		DocumentTitle        string `json:"document_title"`
		StatementOrSectionID string `json:"statement_or_section_id,omitempty"`
		ConfirmedSuccessorID string `json:"confirmed_successor_id,omitempty"`
		NewerConfirmed       bool   `json:"newer_confirmed"`
	}{ref.DocumentKind, ref.DocumentID, ref.DocumentTitle, ref.StatementOrSectionID, ref.ConfirmedSuccessorID, ref.NewerConfirmed})
}

type BlockerRef struct {
	TaskID string `json:"task_id"`
	Title  string `json:"title"`
	State  string `json:"state"`
}

type MergeReadiness struct {
	State   string `json:"state,omitempty"`
	HeadSHA string `json:"head_sha,omitempty"`
	Number  int    `json:"number,omitempty"`
	Summary string `json:"summary,omitempty"`
}

// ClaimantView is nil when workers are not configured. A non-nil empty set
// means no harness is live.
type ClaimantView struct {
	UserIDs []string
}

type NextAction struct {
	Label        string       `json:"label"`
	Actor        string       `json:"actor"`
	Kind         string       `json:"kind"`
	Judgment     bool         `json:"judgment"`
	Summary      string       `json:"summary"`
	Question     string       `json:"question,omitempty"`
	Choices      []Choice     `json:"choices"`
	IfIgnored    string       `json:"if_ignored,omitempty"`
	Deadline     *time.Time   `json:"deadline"`
	BlockedBy    []BlockerRef `json:"blocked_by,omitempty"`
	Blocks       []BlockerRef `json:"blocks"`
	CurrentOrder *OrderView   `json:"current_order,omitempty"`
	Attempt      *AttemptView `json:"attempt,omitempty"`
	Details      Details      `json:"details"`
}

type Choice struct {
	ID         string `json:"id"`
	Label      string `json:"label"`
	Effect     string `json:"effect"`
	Method     string `json:"method"`
	Path       string `json:"path"`
	Capability string `json:"capability"`
	Allowed    bool   `json:"allowed"`
	// Direction is the suggested recovery direction a client may offer as
	// the editable default. Only the answer choice of a checkpoint whose
	// cited items all have a confirmed answer carries it (req-260820-394cac AC-2.4;
	// feature-operator-next-action NA-4).
	Direction string `json:"direction,omitempty"`
}

type OrderView struct {
	ID                string     `json:"id"`
	Stage             string     `json:"stage"`
	State             string     `json:"state"`
	QueueDeadline     *time.Time `json:"queue_deadline"`
	ExecutionDeadline *time.Time `json:"execution_deadline"`
	LeaseExpiresAt    *time.Time `json:"lease_expires_at"`
	RecoveryRefusal   string     `json:"recovery_refusal,omitempty"`
}

type AttemptView struct {
	Harness        string     `json:"harness,omitempty"`
	Model          string     `json:"model,omitempty"`
	User           string     `json:"user,omitempty"`
	ClaimedBy      string     `json:"claimed_by,omitempty"`
	SessionID      string     `json:"session_id,omitempty"`
	AttemptID      string     `json:"attempt_id,omitempty"`
	ClaimedAt      *time.Time `json:"claimed_at"`
	LastCheckIn    *time.Time `json:"last_check_in"`
	LeaseExpiresAt *time.Time `json:"lease_expires_at"`
	Progress       string     `json:"progress,omitempty"`
	ElapsedSeconds int64      `json:"elapsed_seconds"`
}

type Secondary struct {
	Kind       string `json:"kind"`
	ReasonCode string `json:"reason_code,omitempty"`
}

type Refusal struct {
	Choice string `json:"choice"`
	Text   string `json:"text"`
	// Code is the route's refusal code when the route answers one, such as
	// core.ApproveWithoutReviewCode. Text never carries it
	// (component-next-action invariant 18).
	Code string `json:"code,omitempty"`
}

// FrozenReviewPolicySummary summarizes a task's effective frozen review policy
// for operator escalation surfaces.
type FrozenReviewPolicySummary struct {
	LaterRoundReview string `json:"later_round_review,omitempty"`
	RefreshReview    string `json:"refresh_review,omitempty"`
	FailFast         bool   `json:"fail_fast,omitempty"`
	MaxBounces       int    `json:"max_bounces,omitempty"`
	DistinctModels   bool   `json:"distinct_models,omitempty"`
	ReviewSeatMin    int    `json:"review_seat_min,omitempty"`
}

// FindingDisputeDetails carries the escalated head, rationale, and review round
// for a finding_dispute human gate.
type FindingDisputeDetails struct {
	HeadSHA     string `json:"head_sha,omitempty"`
	Rationale   string `json:"rationale,omitempty"`
	ReviewRound int    `json:"review_round,omitempty"`
}

type Details struct {
	GateKind           string                     `json:"gate_kind,omitempty"`
	ReasonCode         string                     `json:"reason_code,omitempty"`
	StallReason        string                     `json:"stall_reason,omitempty"`
	ReleaseOutcome     string                     `json:"release_outcome,omitempty"`
	OrderIDs           []string                   `json:"order_ids,omitempty"`
	Checkpoint         string                     `json:"checkpoint,omitempty"`
	CheckpointClass    string                     `json:"checkpoint_class,omitempty"`
	BounceFeedback     string                     `json:"bounce_feedback,omitempty"`
	FrozenReviewPolicy *FrozenReviewPolicySummary `json:"frozen_review_policy,omitempty"`
	FindingDispute     *FindingDisputeDetails     `json:"finding_dispute,omitempty"`
	// Citations are the checkpoint's citations with the cited version and
	// statement or section unchanged (req-260820-394cac AC-4.1).
	Citations        []CitationRef `json:"citations,omitempty"`
	PendingProposals []ProposalRef `json:"pending_proposals,omitempty"`
	Secondary        []Secondary   `json:"secondary,omitempty"`
	Refusals         []Refusal     `json:"refusals,omitempty"`
	MergeReadiness   string        `json:"merge_readiness,omitempty"`
	// Dispositions is present only on verification_disposition, and only on a
	// full read: a compact read skips it (component-next-action invariant 15).
	Dispositions []Disposition `json:"dispositions,omitempty"`

	// RecoveryCount and LastFailure are present only on the two recovery stops,
	// automatic_recovery_exhausted and identical_failure, a zero count and an
	// empty text included, so no surface reads them out of the summary
	// (req-bounded-automatic-recovery REQ-5).
	RecoveryCount *int    `json:"recovery_count,omitempty"`
	LastFailure   *string `json:"last_failure,omitempty"`

	// ClaimFailure is present only on the claim_failing stall. It carries
	// the record's count, times, and class, never driver text.
	ClaimFailure *core.WorkOrderClaimFailure `json:"claim_failure,omitempty"`
	// Checks lists each check a check_hold names, or what a merging task waits
	// on, with its name, state, and GitHub URL (component-next-action, The
	// statement). CheckHoldReason, CheckReadFailure, and CheckRemedy say why:
	// the remedy appears only when GitHub refused the read.
	Checks           []CheckRef `json:"checks,omitempty"`
	CheckHoldReason  string     `json:"check_hold_reason,omitempty"`
	CheckReadFailure string     `json:"check_read_failure,omitempty"`
	CheckRemedy      string     `json:"check_remedy,omitempty"`
	// KitChange is present only on a kit_change.
	KitChange *KitChange `json:"kit_change,omitempty"`
	// VerificationDelivery is present only on a forge failure that is a stopped
	// verification summary.
	VerificationDelivery *StoppedVerificationDelivery `json:"verification_delivery,omitempty"`
}

// Compact is the list-item shape. Label is the same catalogue entry as the full shape.
type Compact struct {
	Label     string       `json:"label"`
	Actor     string       `json:"actor"`
	Kind      string       `json:"kind"`
	Judgment  bool         `json:"judgment"`
	Summary   string       `json:"summary"`
	Deadline  *time.Time   `json:"deadline"`
	BlockedBy []BlockerRef `json:"blocked_by,omitempty"`
	Blocks    []BlockerRef `json:"blocks"`
}

// Act is one entry the inbox acts log shows: a factory recovery, with
// Automatic true, or a recorded merge bypass, with Automatic false
// (component-next-action invariant 21).
type Act struct {
	ID        int64     `json:"id"`
	TaskID    string    `json:"task_id"`
	Kind      string    `json:"kind"`
	At        time.Time `json:"at"`
	Automatic bool      `json:"automatic"`
	Summary   string    `json:"summary,omitempty"`
}

// RiskApprovals is what an enforcing task's approvals of its reviewed head
// still need: the required number, the approvals that count, the approvals
// that remain, and each author condition (req-risk-based-review REQ-8, REQ-9,
// AC-11.1).
type RiskApprovals struct {
	Required            int
	Recorded            int
	Remaining           int
	TrustedAuthorNeeded bool
	NonAuthorNeeded     bool
	// WaiverNeeded is true when only a non-author's waiver of the trusted
	// author's approval can meet the author condition.
	WaiverNeeded bool
	Satisfied    bool
	// Caller is the evaluation of the caller's own approval, or nil when the
	// next action is stated for no person.
	Caller *RiskCaller
}

// RiskCaller is what the caller's own approval of the reviewed head would do
// (req-risk-based-review AC-8.3, AC-8.7, REQ-9).
type RiskCaller struct {
	// Eligible is true when the caller's approval counts and is not already
	// recorded.
	Eligible bool
	// Reason names why the caller's approval does not count, from
	// riskpolicy's approval reasons.
	Reason string
	// Completes is true when the caller's approval meets every requirement,
	// so the caller's merge act lands the head.
	Completes bool
	// After is what is still needed after the caller's approval.
	After RiskShortfall
}

// RiskShortfall is what an approval count still needs.
type RiskShortfall struct {
	Remaining           int
	TrustedAuthorNeeded bool
	NonAuthorNeeded     bool
	WaiverNeeded        bool
}

// RiskApprovalsFrom maps the evaluation of the recorded approvals, and the
// evaluation with the caller's approval when caller is not nil, to the
// next-action input.
func RiskApprovalsFrom(base riskpolicy.ApprovalStatus, caller *riskpolicy.ApprovalStatus) RiskApprovals {
	out := RiskApprovals{
		Required: base.Required, Recorded: base.Recorded, Remaining: base.Remaining,
		TrustedAuthorNeeded: base.TrustedAuthorApprovalNeeded, NonAuthorNeeded: base.NonAuthorApprovalNeeded,
		WaiverNeeded: base.AuthorWaiverNeeded, Satisfied: base.Satisfied,
	}
	if caller != nil {
		out.Caller = &RiskCaller{
			Eligible: caller.ProspectiveEligible, Reason: caller.ProspectiveReason, Completes: caller.Satisfied,
			After: RiskShortfall{
				Remaining: caller.Remaining, TrustedAuthorNeeded: caller.TrustedAuthorApprovalNeeded,
				NonAuthorNeeded: caller.NonAuthorApprovalNeeded, WaiverNeeded: caller.AuthorWaiverNeeded,
			},
		}
	}
	return out
}
