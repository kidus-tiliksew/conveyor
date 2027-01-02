// Package core defines the shared domain types for Conveyor: tasks, jobs,
// pipeline stages, and their states. Postgres is the durable source of truth;
// the in-memory store remains an explicit test/development implementation.
package core

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"mime"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kidus-tiliksew/conveyor/internal/config"
)

const MaxWorkOrderOperatorDirectionRunes = 4096

func NormalizeWorkOrderOperatorDirection(value string) (string, error) {
	value = strings.TrimSpace(value)
	if utf8.RuneCountInString(value) > MaxWorkOrderOperatorDirectionRunes {
		return "", fmt.Errorf("operator direction must be at most %d characters", MaxWorkOrderOperatorDirectionRunes)
	}
	return value, nil
}

// TruncateUTF8Bytes shortens value to at most limit bytes without splitting a
// UTF-8 encoding. Callers that persist byte-limited user text share this helper
// so memory and durable stores cannot disagree at multibyte boundaries.
func TruncateUTF8Bytes(value string, limit int) string {
	if limit < 1 {
		return ""
	}
	value = strings.ToValidUTF8(value, "")
	if len(value) <= limit {
		return value
	}
	value = value[:limit]
	for !utf8.ValidString(value) {
		value = value[:len(value)-1]
	}
	return value
}

// Stage is a pipeline stage. Phase 1 exercises only Implement;
// the rest are declared so task records and routing config are stable
// from day one.
type Stage string

const (
	StageTriage    Stage = "triage"
	StageSpec      Stage = "spec"
	StageImplement Stage = "implement"
	StageReview    Stage = "review"
	StageVerify    Stage = "verify"
	// StageRisk is the risk order stage: a separate session rates a plan
	// version or a head (component-work-orders invariant 1;
	// req-risk-based-review REQ-12).
	StageRisk    Stage = "risk"
	StageGate    Stage = "gate"
	StageMerge   Stage = "merge"
	StageMonitor Stage = "monitor"
)

// ValidWorkOrderStage is the closed executor-stage vocabulary (DEC-43;
// component-work-orders invariant 1).
func ValidWorkOrderStage(stage Stage) bool {
	return stage == StageSpec || stage == StageImplement || stage == StageVerify || stage == StageReview || stage == StageRisk
}

func InitialStage(level EscalationLevel) Stage {
	if level == "" {
		return StageImplement
	}
	return StageTriage
}

// TaskMode is the retired auto/manual execution mode. It
// survives only to parse deprecated intake input and render historical
// records; no task carries a worker reservation (DEC-125(3)).
type TaskMode string

const (
	TaskModeAuto   TaskMode = "auto"
	TaskModeManual TaskMode = "manual"
)

func (m TaskMode) Valid() bool { return m == TaskModeAuto || m == TaskModeManual }

// LegacyPolicy preserves the accepted L0-L3 meaning for historical callers:
// the retired spec-approval value, which the plan state replaced, and the
// merge approval gate. No level implies a reservation; L3 maps both on
// exactly like L2 (DEC-125(1), DEC-125(3);
// component-task-lifecycle).
func LegacyPolicy(level EscalationLevel) (bool, bool) {
	switch level {
	case L0:
		return false, false
	case L1:
		return false, true
	default:
		return true, true
	}
}

// EscalationLevel is the degree of human involvement.
type EscalationLevel string

const (
	L0 EscalationLevel = "L0" // fully automatic
	L1 EscalationLevel = "L1" // one-click approve
	L2 EscalationLevel = "L2" // spec review + PR review
	L3 EscalationLevel = "L3" // interactive pairing
)

// TaskState is the denormalized current state of a task.
type TaskState string

const (
	TaskClaiming TaskState = "claiming"
	TaskQueued   TaskState = "queued"
	TaskRunning  TaskState = "running"
	TaskAwaiting TaskState = "awaiting_human"
	TaskApproved TaskState = "approved"
	TaskMerged   TaskState = "merged"
	TaskClosed   TaskState = "closed"
	TaskParked   TaskState = "parked"
)

type JobState string

const (
	JobPending JobState = "pending"
	JobRunning JobState = "running"
	JobDone    JobState = "done"
	JobFailed  JobState = "failed"
)

// Task is a unit of intended change. One task spans many jobs.
type Task struct {
	Supersedes              string `json:"supersedes,omitempty"`
	SupersededBy            string `json:"superseded_by,omitempty"`
	IntakeOperatorDirection string `json:"intake_operator_direction,omitempty"`

	RepositoryInstallAttempt int `json:"repository_install_attempt,omitempty"`

	ID        string          `json:"id"`
	Workspace string          `json:"workspace"`
	Source    string          `json:"source"` // provenance: github:<slug>#<n>, cli, cron, monitor
	IntakeKey string          `json:"-"`      // workspace-scoped MCP retry key
	Title     string          `json:"title"`
	Body      string          `json:"body"`  // free-form description; becomes part of the prompt
	Class     string          `json:"class"` // bug | feature | chore
	Level     EscalationLevel `json:"level"`
	Mode      TaskMode        `json:"-"`                  // legacy persistence only; never emitted or read for behavior
	Hold      bool            `json:"-"`                  // historical stored value only; read by no decision (DEC-125(3))
	Assignee  *TaskAssignee   `json:"assignee,omitempty"` // claim-eligibility identity; never an ordering field
	// Crate is the one crate the task belongs to, or nil. Stores carry its ID
	// and task row reads add its name. No dispatch, claim, gate, review, merge,
	// next-action, or lineage code reads it (component-crates invariants 1
	// and 2; req-crates REQ-4).
	Crate *TaskCrate `json:"crate,omitempty"`
	// SpecApproval is the retained tasks.spec_approval column. No decision
	// reads it as plan authority and no task read serves it; PlanState is the
	// task's plan state (component-plan-state invariant 1; DEC-125(5)).
	SpecApproval  bool      `json:"-"`
	PlanState     PlanState `json:"plan_state"`
	MergeApproval bool      `json:"merge_approval"`
	// IntakePlan is the plan filed with the task, recorded as plan version 1
	// in the creating transaction and never stored on the task row
	// (component-plan-state invariant 2).
	IntakePlan            *IntakePlan           `json:"-"`
	PolicyVersion         int                   `json:"policy_version"`
	SetupName             string                `json:"-"` // retired live selector; retained for legacy row decoding
	SetupContract         config.PolicyContract `json:"policy_contract"`
	ReviewedHeadSHA       string                `json:"reviewed_head_sha,omitempty"`
	ApprovedHeadSHA       string                `json:"approved_head_sha,omitempty"`
	ApprovalStale         bool                  `json:"approval_stale,omitempty"`
	RefreshBaselineSHA    string                `json:"refresh_baseline_sha,omitempty"`
	RefreshHeadSHA        string                `json:"refresh_head_sha,omitempty"`
	RefreshReviewScope    string                `json:"refresh_review_scope,omitempty"`
	PolishPending         bool                  `json:"polish_pending,omitempty"`
	PolishFastCloseActive bool                  `json:"polish_fast_close_active,omitempty"`
	PolishFallbackDelta   bool                  `json:"polish_fallback_delta,omitempty"`
	PolishBaselineSHA     string                `json:"polish_baseline_sha,omitempty"`
	PolishHeadSHA         string                `json:"polish_head_sha,omitempty"`
	PolishRound           int                   `json:"polish_round,omitempty"`
	PolishCitedPaths      []string              `json:"polish_cited_paths,omitempty"`
	Repo                  string                `json:"repo"` // repo name within the workspace; multi-repo sets are Phase 8
	BaseBranch            string                `json:"base_branch"`
	Branch                string                `json:"branch"` // current assigned branch; intake default is conveyor/task-<id>
	State                 TaskState             `json:"state"`
	GateKind              GateKind              `json:"gate_kind,omitempty"`
	// CheckStatusDeadline is when the recorded check-status wait of
	// CheckStatusDeadlineHead falls due (req-review-gates-evidence AC-1.5). A
	// head other than the task's approved head starts fresh.
	CheckStatusDeadline     *time.Time        `json:"check_status_deadline,omitempty"`
	CheckStatusDeadlineHead string            `json:"check_status_deadline_head,omitempty"`
	NextStage               Stage             `json:"next_stage,omitempty"`     // durable pipeline transition selected at the preceding gate
	RecoveryStage           Stage             `json:"recovery_stage,omitempty"` // explicit human redirect/pull target while the pipeline is halted
	ParentTaskID            string            `json:"parent_task_id,omitempty"` // blueprint parent
	OriginSpecVersion       int               `json:"origin_spec_version,omitempty"`
	OriginSubID             string            `json:"origin_sub_id,omitempty"`
	Dependencies            []TaskRelation    `json:"dependencies,omitempty"`
	BlockingTaskIDs         []string          `json:"blocking_task_ids,omitempty"`
	Children                []TaskRelation    `json:"children,omitempty"`
	Context                 TaskContext       `json:"context,omitempty"`
	PullRequestClose        *PullRequestClose `json:"pull_request_close,omitempty"`
	PullRequestCloseState   string            `json:"pull_request_close_state,omitempty"`
	GitHub                  *GitHubLifecycle  `json:"github,omitempty"` // durable forge projection
	CreatedAt               time.Time         `json:"created_at"`
}

// TaskCrate names the crate a task belongs to on a task row
// (component-crates, Public surfaces).
type TaskCrate struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// TaskCrateID returns the ID of the task's crate, or "" when it has none.
func (t Task) TaskCrateID() string {
	if t.Crate == nil {
		return ""
	}
	return t.Crate.ID
}

// TaskAssignee is the one assignee of a task: a workspace member or a
// Companion connection (component-task-lifecycle invariant 26; DEC-173(4)).
// A member carries user_id, email, and display_name; a connection carries
// companion_id and name, and never a user field or its owner. Persistence
// stores only the ID; display fields are projected from the membership or
// connection row at read time.
//
// CompanionStages and CompanionUnavailable are live read facts of an assigned
// connection that no JSON surface carries: the connection's allowed_stages,
// and, when component-companions invariant 3 or a missing claim_work refuses
// it now, the reason (empty while it is available; component-companions
// invariants 2, 3, and 10). They are copies, never aliases into a connection
// record.
type TaskAssignee struct {
	UserID               string   `json:"user_id,omitempty"`
	Email                string   `json:"email,omitempty"`
	DisplayName          string   `json:"display_name,omitempty"`
	CompanionID          string   `json:"companion_id,omitempty"`
	Name                 string   `json:"name,omitempty"`
	CompanionStages      []string `json:"-"`
	CompanionUnavailable string   `json:"-"`
}

// IsCompanion reports whether the assignee is a Companion connection.
func (a *TaskAssignee) IsCompanion() bool { return a != nil && a.CompanionID != "" }

// AssigneeID returns the assigned identity: the connection ID for a
// connection, the user ID for a member, and "" for no assignee.
func (a *TaskAssignee) AssigneeID() string {
	switch {
	case a == nil:
		return ""
	case a.CompanionID != "":
		return a.CompanionID
	default:
		return a.UserID
	}
}

// SameIdentity reports whether two assignees name the same kind and ID. It
// compares no display field.
func (a *TaskAssignee) SameIdentity(b *TaskAssignee) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.UserID == b.UserID && a.CompanionID == b.CompanionID
}

// Clone returns an independent copy of the assignee, or nil.
func (a *TaskAssignee) Clone() *TaskAssignee {
	if a == nil {
		return nil
	}
	clone := *a
	clone.CompanionStages = append([]string(nil), a.CompanionStages...)
	return &clone
}

// TaskContext is the operator-attached desired-state authority carried by a
// task independently of blueprint ancestry.
type TaskContext struct {
	Requirements []TaskRequirementContext `json:"requirements,omitempty"`
	Designs      []TaskDesignContext      `json:"designs,omitempty"`
	Proposals    []TaskContextProposal    `json:"proposals,omitempty"`
	// DecisionScope is set only on the task of a delivered work order. No
	// person attaches it, and no store keeps it.
	DecisionScope *DecisionScope `json:"decision_scope,omitempty"`
}

type TaskRequirementContext struct {
	ID           string   `json:"id"`
	Title        string   `json:"title"`
	Version      int      `json:"version"`
	Archived     bool     `json:"archived"`
	SupersededBy []string `json:"superseded_by,omitempty"`
}

type TaskDesignContext struct {
	ID           string   `json:"id"`
	Title        string   `json:"title"`
	Version      int      `json:"version"`
	Archived     bool     `json:"archived"`
	SupersededBy []string `json:"superseded_by,omitempty"`
}

// TaskRelation is the compact live reference used by dependency and blueprint
// read models. Blocking remains derived from relation state.
type TaskRelation struct {
	ID                string    `json:"id"`
	Title             string    `json:"title"`
	State             TaskState `json:"state"`
	OriginSpecVersion int       `json:"origin_spec_version,omitempty"`
	OriginSubID       string    `json:"origin_sub_id,omitempty"`
}

func TaskTerminal(state TaskState) bool {
	return state == TaskMerged || state == TaskClosed
}

type GitHubPublicationState string

const (
	GitHubPublicationQueued    GitHubPublicationState = "queued"
	GitHubPublicationRetrying  GitHubPublicationState = "retrying"
	GitHubPublicationPublished GitHubPublicationState = "published"
	GitHubPublicationFailed    GitHubPublicationState = "failed"
	// GitHubPublicationSkipped is terminal: issue publication was off when
	// the handler ran, so the row ended without a create or an edit and is
	// never published later (req-delivery-and-forge AC-8.4).
	GitHubPublicationSkipped GitHubPublicationState = "skipped"
)

// GitHubCreateState records whether a remote create may still be attempted.
// Once reconciling, retries may only look up the exact task marker; this closes
// the ambiguity window where GitHub accepted a create but its acknowledgement
// never reached Conveyor.
type GitHubCreateState string

const (
	GitHubCreateNotStarted  GitHubCreateState = "not_started"
	GitHubCreateReconciling GitHubCreateState = "reconciling"
	GitHubCreateConfirmed   GitHubCreateState = "confirmed"
)

// GitHubLifecycle is the durable task-to-issue projection created from the
// exact approved spec. TaskID is the idempotency key; SourceIssueNumber is
// retained separately so provenance remains reconstructible after publication.
type GitHubLifecycle struct {
	TaskID             string                 `json:"task_id"`
	Repository         string                 `json:"repository"`
	SpecVersion        int                    `json:"spec_version"`
	Source             string                 `json:"source"`
	SourceIssueNumber  int                    `json:"source_issue_number,omitempty"`
	IssueNumber        int                    `json:"issue_number,omitempty"`
	IssueURL           string                 `json:"issue_url,omitempty"`
	Outcome            string                 `json:"outcome,omitempty"` // created | reused
	State              GitHubPublicationState `json:"state"`
	CreateState        GitHubCreateState      `json:"create_state"`
	CreateAttempts     int                    `json:"create_attempts"`
	ReconcileMisses    int                    `json:"reconcile_misses"`
	Attempts           int                    `json:"attempts"`
	ForgeErrorCategory string                 `json:"forge_error_category,omitempty"`
	LastError          string                 `json:"last_error,omitempty"`
	ForgeAuthorClass   ForgeAuthorClass       `json:"forge_author_class,omitempty"`
	ForgeAuthorUserID  string                 `json:"forge_author_user_id,omitempty"`
	// AutomaticReenqueueAt records the bounded automatic re-enqueue of a failed
	// publication (AR-5). Zero means no automatic re-enqueue has happened.
	AutomaticReenqueueAt time.Time `json:"automatic_reenqueue_at,omitempty"`
	CreatedAt            time.Time `json:"created_at"`
	UpdatedAt            time.Time `json:"updated_at"`
}

// Workspace is a durable control-plane boundary. ID and Name are immutable in
// the v1.9 slice; ConfigVersion advances independently for each workspace.
type Workspace struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	ConfigVersion int64     `json:"config_version"`
	CreatedAt     time.Time `json:"created_at"`
}

// NewTaskID returns a short, human-typeable ID: date prefix for
// eyeballing, random suffix so concurrent submissions never collide.
func NewTaskID() string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return time.Now().UTC().Format("060102") + "-" + hex.EncodeToString(b)
}

// NewWorkOrderAttemptID returns an opaque identity for one successful claim.
// It is deliberately independent of the worker session, which may remain warm
// across several attempts.
func NewWorkOrderAttemptID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return "attempt-" + hex.EncodeToString(b)
}

// Job is one execution of one pipeline stage.
type Job struct {
	ID          string   `json:"id"`
	TaskID      string   `json:"task_id"`
	Stage       Stage    `json:"stage"`
	Harness     string   `json:"harness"`
	ModelTier   string   `json:"model_tier"`
	AuthMode    string   `json:"auth_mode,omitempty"`
	Runner      string   `json:"runner"`
	PackVersion string   `json:"pack_version,omitempty"`
	Confinement string   `json:"confinement"`
	CostUSD     *float64 `json:"cost_usd,omitempty"`
	TokensIn    int64    `json:"tokens_in"`
	TokensOut   int64    `json:"tokens_out"`
	// CacheReadTokens and CacheWriteTokens are the self-reported cumulative
	// prompt-cache counts (req-usage-telemetry AC-2.4).
	CacheReadTokens  int64     `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int64     `json:"cache_write_tokens,omitempty"`
	State            JobState  `json:"state"`
	StartedAt        time.Time `json:"started_at"`
	EndedAt          time.Time `json:"ended_at,omitempty"`
}

// MarshalJSON makes the wire contract honor ended_at's optionality. The
// standard encoder does not consider a zero time.Time empty, so relying on
// omitempty alone serializes year 1 and freezes running-job durations at 0s.
func (j Job) MarshalJSON() ([]byte, error) {
	type jobAlias Job
	wired := struct {
		jobAlias
		StartedAt *time.Time `json:"started_at,omitempty"`
		EndedAt   *time.Time `json:"ended_at,omitempty"`
	}{jobAlias: jobAlias(j)}
	if !j.StartedAt.IsZero() {
		wired.StartedAt = &j.StartedAt
	}
	if !j.EndedAt.IsZero() {
		wired.EndedAt = &j.EndedAt
	}
	return json.Marshal(wired)
}

// ActorRole is recorded on every append-only event and intervention from the
// beginning of Phase 2 so later RBAC adds enforcement to an existing audit
// identity model instead of retrofitting attribution.
type ActorRole string

const (
	ActorSystem ActorRole = "system"
	ActorHuman  ActorRole = "human"
	ActorAgent  ActorRole = "agent"
	ActorRunner ActorRole = "runner"
	// ActorCompanion is the typed actor of an act a Companion connection
	// credential authenticates. It names the connection and its owning
	// operator and is never recorded as a human user
	// (req-accounts-and-membership AC-3.5; component-companions invariant 5;
	// DEC-165(10)).
	ActorCompanion ActorRole = "companion"

	// User and worker are the credential-derived actor classes. The persisted
	// role labels remain compatible with append-only historical events.
	ActorUser   = ActorHuman
	ActorWorker = ActorRunner
)

type CredentialKind string

const (
	CredentialUser CredentialKind = "user"
)

type CredentialScope string

const (
	CredentialScopeOperator CredentialScope = "operator"
	CredentialScopeUser     CredentialScope = "user"
)

// AuthenticatedCredential is the non-secret identity resolved from a person's
// bearer credential or dashboard session (DEC-116(1)).
type AuthenticatedCredential struct {
	ID          string
	OwnerUserID string
	Kind        CredentialKind
	Scope       CredentialScope
	// Method distinguishes browser sessions from bearer credentials without
	// changing the user actor or live capability model.
	Method CredentialMethod
	// SessionExpiresAt and SessionEstablishedByLink are populated only for
	// browser sessions. They let the HTTP boundary refresh the opaque cookie and
	// enforce link-authorized password recovery without widening bearer access.
	SessionExpiresAt         time.Time
	SessionEstablishedByLink bool
}

type CredentialMethod string

const (
	CredentialMethodBearer  CredentialMethod = "bearer"
	CredentialMethodSession CredentialMethod = "session"
	// CredentialMethodOAuthMCP marks an OAuth access token, which admits only
	// `/mcp` (req-mcp-oauth AC-4.3; req-security-boundaries AC-1.4; DEC-147(1)).
	CredentialMethodOAuthMCP CredentialMethod = "oauth_mcp"
)

// TaskRunClaimantPrefix distinguishes an explicit user invocation from worker
// auto-dispatch without storing local execution configuration (REQ-5, AC-5.1).
const TaskRunClaimantPrefix = "run:"

func TaskRunClaimantID(userID string) string { return TaskRunClaimantPrefix + userID }

func IsTaskRunClaimantID(claimantID string) bool {
	return strings.HasPrefix(claimantID, TaskRunClaimantPrefix) && len(claimantID) > len(TaskRunClaimantPrefix)
}

func (action InterventionAction) Valid() bool {
	for _, valid := range InterventionActions() {
		if action == valid {
			return true
		}
	}
	return false
}

// Event is the append-only source of truth for task state. Tasks and jobs are
// transactional projections optimized for queries.
type Event struct {
	ID        int64     `json:"id"`
	TaskID    string    `json:"task_id"`
	JobID     string    `json:"job_id,omitempty"`
	Kind      string    `json:"kind"`
	ActorID   string    `json:"actor_id"`
	ActorRole ActorRole `json:"actor_role"`
	// ActorOwnerUserID is set only on a read, for an act recorded under a
	// retired agent credential: the user who owns that credential. It is never
	// stored, and the recorded ActorID stays as written
	// (req-security-boundaries AC-1.3; DEC-116(3)).
	ActorOwnerUserID string          `json:"actor_owner_user_id,omitempty"`
	Payload          json.RawMessage `json:"payload"`
	At               time.Time       `json:"at"`
}

type InterventionAction string

const (
	InterventionApprove  InterventionAction = "approve"
	InterventionReject   InterventionAction = "reject"
	InterventionRedirect InterventionAction = "redirect"
	InterventionPull     InterventionAction = "pull_to_local"
	InterventionCancel   InterventionAction = "cancel"
)

// InterventionActions is the canonical persisted action set shared by API
// validation and migration-alignment tests. Applied migrations stay immutable;
// adding an action requires a new forward migration.
func InterventionActions() []InterventionAction {
	return []InterventionAction{
		InterventionApprove,
		InterventionReject,
		InterventionRedirect,
		InterventionPull,
		InterventionCancel,
	}
}

// Intervention is a structured human decision from the review queue.
// ReasonCode is intentionally data rather than an enum so workspaces
// can add taxonomy without a deploy; the API validates the required baseline.
type Intervention struct {
	ID        int64     `json:"id"`
	TaskID    string    `json:"task_id"`
	JobID     string    `json:"job_id,omitempty"`
	ActorID   string    `json:"actor_id"`
	ActorRole ActorRole `json:"actor_role"`
	// ActorOwnerUserID is set only on a read; see Event.ActorOwnerUserID.
	ActorOwnerUserID string             `json:"actor_owner_user_id,omitempty"`
	Action           InterventionAction `json:"action"`
	ReasonCode       string             `json:"reason_code"`
	Comment          string             `json:"comment"`
	At               time.Time          `json:"at"`
}

type RedactionStats struct {
	Exact   int64 `json:"exact"`
	Encoded int64 `json:"encoded"`
	Pattern int64 `json:"pattern"`
	Entropy int64 `json:"entropy"`
}

func (s RedactionStats) Total() int64 { return s.Exact + s.Encoded + s.Pattern + s.Entropy }

func (s *RedactionStats) Add(other RedactionStats) {
	s.Exact += other.Exact
	s.Encoded += other.Encoded
	s.Pattern += other.Pattern
	s.Entropy += other.Entropy
}

type Transcript struct {
	JobID          string         `json:"job_id"`
	URI            string         `json:"uri"`
	RedactionStats RedactionStats `json:"redaction_stats"`
	CreatedAt      time.Time      `json:"created_at"`
}

type WorkOrderState string

const (
	WorkOrderQueued    WorkOrderState = "queued"
	WorkOrderClaimed   WorkOrderState = "claimed"
	WorkOrderSubmitted WorkOrderState = "submitted"
	WorkOrderCompleted WorkOrderState = "completed"
	WorkOrderCancelled WorkOrderState = "cancelled"
	WorkOrderStale     WorkOrderState = "stale"
	WorkOrderTimedOut  WorkOrderState = "timed_out"
)

// WorkOrderActiveForConflictDispatch is the single reason-coded admission
// definition for merge-conflict fix work. Holds reserve queued orders from the
// worker supervisor; they do not make the order inactive.
func WorkOrderActiveForConflictDispatch(order WorkOrder) bool {
	if order.State == WorkOrderClaimed {
		return true
	}
	// An expired or otherwise terminal child can be projected back to queued
	// while recovery is deliberately suppressed. It has no pending attempt and
	// must not block a new episode-local dispatch.
	return order.State == WorkOrderQueued && !order.RetrySuppressed
}

// WorkOrderHoldsStage is the creation-guard definition for a task stage.
// For non-review stages, orders are one task's stored orders sorted by
// (created_at, id), so the newest same-stage claimed order is selected first.
// A claimed order holds even when a newer stage is current. A dead claim must
// remain a hold until the order clock persists its expiry; projecting it first
// would turn it into queued or timed_out history and lose that distinction.
// Review rounds own their latest-round admission, so review delegates to
// WorkOrderBlocksStageMint rather than treating an older claimed seat as a
// cross-round hold (component-work-orders "Stages and order minting"; DEC-62).
func WorkOrderHoldsStage(orders []WorkOrder, stage Stage) (WorkOrder, bool) {
	if stage == StageReview {
		return WorkOrderBlocksStageMint(orders, stage)
	}
	for i := len(orders) - 1; i >= 0; i-- {
		order := orders[i]
		if order.Stage == stage && order.State == WorkOrderClaimed {
			return order, true
		}
	}
	return WorkOrderBlocksStageMint(orders, stage)
}

// WorkOrderBlocksStageMint is the single admission definition for minting a
// new <task>-<stage>-N order outside merge-conflict work. orders are one
// task's orders sorted by (created_at, id). The task's latest order blocks a
// successor at stage while it is queued, claimed, stale, or timed_out: those
// are recoverable stops that the order clock redispatches or recovers under
// the DEC-62 bound, and past the bound they wait for the operator
// (component-work-orders "Stages and order minting"; feature-bounded-automatic-recovery
// AR-3). The rule holds even when automatic recovery is disabled. An order at
// another stage created later means the task moved on and bounced back, so the
// older order no longer blocks. For review the latest order is one seat of
// the latest round, and any seat of that round in a holding state holds the
// stage, so a stale or timed-out seat is redispatched rather than re-rounded.
// A risk order is created beside the task's other orders and never counts as
// the latest order: it releases no hold and holds no stage of its own
// (component-work-orders invariants 2 and 62; DEC-135(10)).
// Stored and read-time projected states map onto the same set, so durable
// reconcile filters use the same predicate (component-durable-queue
// "Reconciliation between tasks and jobs").

func WorkOrderBlocksStageMint(orders []WorkOrder, stage Stage) (WorkOrder, bool) {
	latestIndex := -1
	for i := len(orders) - 1; i >= 0; i-- {
		if orders[i].Stage != StageRisk {
			latestIndex = i
			break
		}
	}
	if latestIndex < 0 {
		return WorkOrder{}, false
	}
	latest := orders[latestIndex]
	if latest.Stage != stage {
		return WorkOrder{}, false
	}
	if stage != StageReview {
		return latest, WorkOrderStateBlocksMint(latest.State)
	}
	for i := len(orders) - 1; i >= 0; i-- {
		seat := orders[i]
		if seat.Stage == StageReview && seat.ReviewRound == latest.ReviewRound && WorkOrderStateBlocksMint(seat.State) {
			return seat, true
		}
	}
	return WorkOrder{}, false
}

// WorkOrderStateBlocksMint lists the order states that hold a stage open:
// every state that is not submitted, completed, or cancelled.
func WorkOrderStateBlocksMint(state WorkOrderState) bool {
	switch state {
	case WorkOrderQueued, WorkOrderClaimed, WorkOrderStale, WorkOrderTimedOut:
		return true
	}
	return false
}

// HarnessSnapshot is legacy server-pinned execution metadata that older orders
// persisted. The control plane no longer creates, resolves, or refreshes
// one: queue re-entry clears it, and the claiming machine's local execution
// setup supplies harness, model, and effort (req-worker AC-2.2; DEC-56).
type HarnessSnapshot struct {
	Name                  string              `json:"name"`
	MCPTransport          string              `json:"mcp_transport"`
	MCPAttachment         string              `json:"mcp_attachment,omitempty"`
	Command               []string            `json:"command"`
	ModelArgs             []string            `json:"model_args,omitempty"`
	DefaultModelSentinels []string            `json:"default_model_sentinels,omitempty"`
	EffortArgs            map[string][]string `json:"effort_args,omitempty"`
	Effort                string              `json:"effort,omitempty"`
	EffortArgv            []string            `json:"effort_argv,omitempty"`
	ProbeCommand          []string            `json:"probe_command"`
	ProbeTimeoutText      string              `json:"probe_timeout"`
	StallTimeoutText      string              `json:"stall_timeout"`
}

// DefaultWorkOrderClaimLease is the renewable lease used whenever a claim
// omits an explicit duration. It is distinct from worker liveness.
const DefaultWorkOrderClaimLease = 5 * time.Minute

// RateLimitStatus is normalized provider telemetry reported by an agent.
// It is observational only and must never participate in dispatch decisions
type RateLimitStatus struct {
	Status    string     `json:"status"`
	Limit     *float64   `json:"limit,omitempty"`
	Remaining *float64   `json:"remaining,omitempty"`
	ResetAt   *time.Time `json:"reset_at,omitempty"`
}

// WorkOrder is the durable protocol boundary between Conveyor and an
// operator-owned spec, implementation, or review agent.
// DeclaredReviewSeats is an implement order's declared review seat count,
// nil when it declared none; only the submission path writes it
// (feature-review-seat-minimum RS-2, RS-4).
type WorkOrder struct {
	VerificationContextID string `json:"verification_context_id,omitempty"`
	// PolishFailureReviewEnabled is set on a verify order when it is created for
	// an active polish pass. Only such an order sends a failure to a review
	// round, so an order that was open at an upgrade keeps its old route.
	PolishFailureReviewEnabled bool `json:"polish_failure_review_enabled,omitempty"`
	// FailedPolishContextID names the sealed verification that a polished
	// commit failed. The verify order that sealed it and every seat of the
	// round it opened carry it, with the delivered text of the failure in
	// FailedPolishFeedback. No caller can set either value.
	FailedPolishContextID string         `json:"failed_polish_context_id,omitempty"`
	FailedPolishFeedback  string         `json:"failed_polish_feedback,omitempty"`
	ID                    string         `json:"id"`
	TaskID                string         `json:"task_id"`
	JobID                 string         `json:"job_id"`
	Stage                 Stage          `json:"stage"`
	State                 WorkOrderState `json:"state"`
	Claimable             bool           `json:"claimable"`
	ClaimRefusalReason    string         `json:"claim_refusal_reason,omitempty"`
	RecoveryRefusal       string         `json:"recovery_refusal,omitempty"`
	// StaleContext is the current difference of a task that no
	// implementation, verification, or review claim has taken yet, and
	// StaleContextAtClaim is the difference that the first such claim saw
	// under the warn policy. Reads set them. No store keeps them on the order.
	StaleContext         *StaleContext      `json:"stale_context,omitempty"`
	StaleContextAtClaim  *StaleContextClaim `json:"stale_context_at_claim,omitempty"`
	BlockingTaskIDs      []string           `json:"blocking_task_ids,omitempty"`
	Assignee             *TaskAssignee      `json:"assignee,omitempty"`
	UnsatisfiableTaskIDs []string           `json:"unsatisfiable_task_ids,omitempty"`
	ClaimantID           string             `json:"claimed_by,omitempty"`
	SessionID            string             `json:"session_id,omitempty"`
	AttemptID            string             `json:"attempt_id,omitempty"`
	ClientTokenHash      string             `json:"-"`
	Agent                string             `json:"agent,omitempty"`
	Model                string             `json:"model,omitempty"`
	// CompanionID, OwnerUserID, and AgentHandle are the claim attribution of
	// the current claim when a Companion connection made it. A claim by a
	// person leaves all three empty, so its order serializes exactly as
	// before they existed (component-companions; component-work-orders).
	CompanionID                      string               `json:"companion_id,omitempty"`
	OwnerUserID                      string               `json:"owner_user_id,omitempty"`
	AgentHandle                      string               `json:"agent_handle,omitempty"`
	WorkerID                         string               `json:"worker_id,omitempty"`
	ReviewRound                      int                  `json:"review_round,omitempty"`
	ReviewSeat                       int                  `json:"review_seat,omitempty"`
	DeclaredReviewSeats              *int                 `json:"declared_review_seats,omitempty"`
	ReasonCode                       string               `json:"reason_code,omitempty"`
	ReviewKind                       string               `json:"review_kind,omitempty"`
	ReviewScope                      string               `json:"review_scope,omitempty"`
	BaselineSHA                      string               `json:"baseline_sha,omitempty"`
	HeadSHA                          string               `json:"head_sha,omitempty"`
	RequiredModel                    string               `json:"required_model,omitempty"`
	RequiredHarness                  string               `json:"required_harness,omitempty"`
	RequiredEffort                   string               `json:"required_effort,omitempty"`
	RequiredHarnessConfig            *HarnessSnapshot     `json:"required_harness_config,omitempty"`
	ExecutionTimeoutText             string               `json:"execution_timeout,omitempty"`
	ModelEnforcement                 string               `json:"model_enforcement,omitempty"`
	LeaseExpiresAt                   time.Time            `json:"lease_expires_at,omitempty"`
	QueueEnteredAt                   time.Time            `json:"queue_entered_at"`
	QueueDeadline                    time.Time            `json:"queue_deadline"`
	QueueBlockedAt                   time.Time            `json:"queue_blocked_at,omitempty"`
	ExecutionStartedAt               time.Time            `json:"execution_started_at,omitempty"`
	ExecutionDeadline                time.Time            `json:"execution_deadline,omitempty"`
	LastAttemptID                    string               `json:"last_attempt_id,omitempty"`
	LastAttemptOutcome               string               `json:"last_attempt_outcome,omitempty"`
	LastFailureCategory              string               `json:"last_failure_category,omitempty"`
	LastFailureMessage               string               `json:"last_failure_message,omitempty"`
	LastFailureDetail                string               `json:"last_failure_detail,omitempty"`
	LastFailureExitStatus            *int                 `json:"last_failure_exit_status,omitempty"`
	LastFailureAt                    time.Time            `json:"last_failure_at,omitempty"`
	AutomaticRetryCount              int                  `json:"automatic_retry_count"`
	NextRetryAt                      time.Time            `json:"next_retry_at,omitempty"`
	AutomaticRecoveryCount           int                  `json:"automatic_recovery_count"`
	AutomaticRecoveryWindowStartedAt time.Time            `json:"automatic_recovery_window_started_at,omitempty"`
	NextAutomaticRecoveryAt          time.Time            `json:"next_automatic_recovery_at,omitempty"`
	BaseConflictCheckedAt            time.Time            `json:"base_conflict_checked_at,omitempty"`
	RetrySuppressed                  bool                 `json:"retry_suppressed"`
	RetrySuppressionReason           string               `json:"retry_suppression_reason,omitempty"`
	RedispatchCount                  int                  `json:"redispatch_count"`
	OperatorDirection                string               `json:"operator_direction,omitempty"`
	Checkpoint                       *WorkOrderCheckpoint `json:"checkpoint,omitempty"`
	Progress                         string               `json:"progress,omitempty"`
	CostUSD                          float64              `json:"cost_usd,omitempty"`
	TokensIn                         int64                `json:"tokens_in"`
	TokensOut                        int64                `json:"tokens_out"`
	// CostReported tells a reported zero cost from an unknown one, because
	// CostUSD is a plain number whose zero is also its unset value. A nonzero
	// CostUSD is known without it: historical rows predate the marker
	// (req-usage-telemetry AC-2.1, AC-2.4). Read cost through KnownCostUSD.
	CostReported bool `json:"cost_reported,omitempty"`
	// CacheReadTokens and CacheWriteTokens are the self-reported cumulative
	// prompt-cache counts (req-usage-telemetry AC-2.4).
	CacheReadTokens  int64 `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int64 `json:"cache_write_tokens,omitempty"`
	// ResolvedModel is the model a usage report names. It is telemetry only:
	// Model stays the claim's model, which review-seat distinctness and model
	// enforcement read (req-usage-telemetry AC-2.4;
	// req-review-gates-evidence AC-2.10).
	ResolvedModel          string           `json:"resolved_model,omitempty"`
	UsageReported          bool             `json:"usage_reported"`
	SelfReported           bool             `json:"self_reported"`
	RateLimit              *RateLimitStatus `json:"rate_limit,omitempty"`
	RateLimitObservedAt    time.Time        `json:"rate_limit_observed_at,omitempty"`
	LastAgentActivityAt    time.Time        `json:"last_agent_activity_at,omitempty"`
	LastAgentActivityLabel string           `json:"last_agent_activity_label,omitempty"`
	CreatedAt              time.Time        `json:"created_at"`
	UpdatedAt              time.Time        `json:"updated_at"`
	// ServedRequirementSnapshot is the citation authority rendered for this
	// review order. A non-nil empty slice means the task had no served
	// requirements; nil is reserved for pre-snapshot compatibility handling.
	ServedRequirementSnapshot []ServedRequirementContext `json:"served_requirement_snapshot,omitempty"`
	// GovernanceSnapshot is the exact design and decision authority plus the
	// separately non-authoritative task proposal evidence refreshed for this
	// review claim. Nil is reserved for legacy compatibility handling.
	GovernanceSnapshot *GovernanceSnapshot `json:"governance_snapshot,omitempty"`
	// GovernanceSnapshotDigest is the content-addressed identity of GovernanceSnapshot.
	// Claim events carry this instead of document bodies.
	GovernanceSnapshotDigest string `json:"governance_snapshot_digest,omitempty"`
	// RiskSubject names what a risk order rates on the work-order list. It
	// is a read projection from the risk order's stored subject and is never
	// persisted on the order row (req-risk-based-review AC-11.2;
	// component-work-orders, Public surfaces).
	RiskSubject *RiskOrderSubject `json:"risk_subject,omitempty"`

	// ClaimExpiryUnpersisted marks a read-time projection of a stored claim
	// whose lease or execution deadline has elapsed. The order clock has not
	// persisted the expiry, so the claim still holds its stage. It is never
	// stored or emitted (WorkOrderHoldsStage).
	ClaimExpiryUnpersisted bool `json:"-"`

	// PreparedDelivery is set only on the order that a successful claim
	// returns, so the claim response does not select a second time. It never
	// reaches the wire, the stored row, or an event.
	PreparedDelivery *PreparedClaimDelivery `json:"-"`
}

// ClearExecutionPins removes every harness, model, and effort pin, including a
// legacy server-pinned harness snapshot, from an order re-entering the queue. The
// local execution setup of the machine that claims it supplies them for the
// next attempt. Review round and seat are not execution pins and stay
// unchanged (req-worker AC-2.2, AC-2.3; DEC-56).
func (w *WorkOrder) ClearExecutionPins() {
	w.RequiredModel, w.RequiredHarness, w.RequiredEffort = "", "", ""
	w.RequiredHarnessConfig = nil
}

// MarshalJSON keeps the three work-order clocks distinct on the wire and
// omits clocks that have not started. A queued order must not look as though
// execution or a claim lease has begun. It writes cost_usd exactly when a cost
// is known, a reported zero included (req-usage-telemetry AC-2.1).
func (w WorkOrder) MarshalJSON() ([]byte, error) {
	type workOrderAlias WorkOrder
	wired := struct {
		workOrderAlias
		LeaseExpiresAt      *time.Time `json:"lease_expires_at,omitempty"`
		QueueBlockedAt      *time.Time `json:"queue_blocked_at,omitempty"`
		ExecutionStartedAt  *time.Time `json:"execution_started_at,omitempty"`
		ExecutionDeadline   *time.Time `json:"execution_deadline,omitempty"`
		LastFailureAt       *time.Time `json:"last_failure_at,omitempty"`
		NextRetryAt         *time.Time `json:"next_retry_at,omitempty"`
		RateLimitObservedAt *time.Time `json:"rate_limit_observed_at,omitempty"`
		LastAgentActivityAt *time.Time `json:"last_agent_activity_at,omitempty"`
		CostUSD             *float64   `json:"cost_usd,omitempty"`
	}{workOrderAlias: workOrderAlias(w), CostUSD: w.KnownCostUSD()}
	if !w.LeaseExpiresAt.IsZero() {
		wired.LeaseExpiresAt = &w.LeaseExpiresAt
	}
	if !w.QueueBlockedAt.IsZero() {
		wired.QueueBlockedAt = &w.QueueBlockedAt
	}
	if !w.ExecutionStartedAt.IsZero() {
		wired.ExecutionStartedAt = &w.ExecutionStartedAt
	}
	if !w.ExecutionDeadline.IsZero() {
		wired.ExecutionDeadline = &w.ExecutionDeadline
	}
	if !w.LastFailureAt.IsZero() {
		wired.LastFailureAt = &w.LastFailureAt
	}
	if !w.NextRetryAt.IsZero() {
		wired.NextRetryAt = &w.NextRetryAt
	}
	if !w.RateLimitObservedAt.IsZero() {
		wired.RateLimitObservedAt = &w.RateLimitObservedAt
	}
	if !w.LastAgentActivityAt.IsZero() {
		wired.LastAgentActivityAt = &w.LastAgentActivityAt
	}
	return json.Marshal(wired)
}

// KnownCostUSD returns the order's cost, or nil when none is known. A
// reported cost is known even at zero; without a report only a retained
// nonzero historical value is. An unknown cost is therefore omitted from the
// wire and never completes a job with an invented zero (req-usage-telemetry
// AC-2.1, AC-2.4; DEC-1).
func (w WorkOrder) KnownCostUSD() *float64 {
	if !w.CostReported && w.CostUSD == 0 {
		return nil
	}
	cost := w.CostUSD
	return &cost
}

func (w WorkOrder) ClaimableAt(at time.Time) bool {
	return w.State == WorkOrderQueued && !w.RetrySuppressed &&
		(w.NextRetryAt.IsZero() || !w.NextRetryAt.After(at))
}

type WorkOrderClaim struct {
	SessionID        string
	ClientToken      string
	ClaimantID       string
	Agent            string
	Model            string
	Lease            time.Duration
	ExecutionTimeout time.Duration
	OwnerUserID      string
	// CompanionID and AgentHandle are set only for a claim that a Companion
	// connection credential authenticates. With CompanionID set, OwnerUserID
	// is the connection's owning operator. A claim by a person leaves both
	// empty, and its stored claim attribution stays empty
	// (component-companions; component-work-orders).
	CompanionID  string
	AgentHandle  string
	Requirements []ServedRequirementContext
	Governance   *GovernanceSnapshot
	// Delivery is set by the work-order service only. A claim without it
	// saves no delivery record.
	Delivery *ClaimDeliveryInputs
}

// WorkOrderClaimIdentity names the authenticated owner of one active claim.
// Mutations compare all three fields. WorkerID is empty for every claim since
// DEC-97; an order claimed by a worker before then keeps its historical
// worker_id, which no current identity matches.
type WorkOrderClaimIdentity struct {
	WorkerID   string
	ClaimantID string
	SessionID  string
}

const (
	WorkOrderOutcomeChildFailure                    = "child_failure"
	WorkOrderOutcomeStalled                         = "stalled"
	WorkOrderOutcomeReleased                        = "released"
	WorkOrderOutcomeCancelled                       = "cancelled"
	WorkOrderOutcomeExpired                         = "expired"
	WorkOrderOutcomePreempted                       = "preempted"
	WorkOrderReleaseReasonOperatorCheckpointReached = "operator checkpoint reached"
	WorkOrderReleaseReasonPlanRevisionRequested     = "plan revision requested"
	WorkOrderReleaseCauseSessionExit                = "session_exit"
	WorkOrderReleaseCauseOperatorAction             = "operator_action"
	WorkOrderReleaseCauseLeaseLoss                  = "lease_loss"
	IdenticalFailureSuppressionReason               = "identical failure output on consecutive attempts"
	AttemptRetriesExhaustedReason                   = "attempt retries exhausted"
	AutomaticRecoveryExhaustedReason                = "automatic recovery exhausted"
	AutomaticRecoveryReason                         = "automatic recovery"
	WorkOrderFailureProviderUsageLimit              = "provider_usage_limit"
	WorkOrderFailureTransientConnectivity           = "transient_connectivity"
	WorkOrderFailureDetailLimit                     = 2 * 1024
	WorkOrderDecisionRequestLimit                   = 1024
	WorkOrderCheckpointClassAuthorityConflict       = "authority_conflict"
	TaskTerminalSuppressionReason                   = "task_terminal"
	// ReviewRoundSettledSuppressionReason retires an unfinished review seat
	// whose round a fail-fast changes-requested verdict already settled.
	ReviewRoundSettledSuppressionReason = "review_round_settled"
)

// WorkOrderCheckpoint is operator-facing context recorded by a deliberate
// checkpoint release. It is presentation and routing metadata, never
// lifecycle authority (req-260820-394cac REQ-1, REQ-2).
type WorkOrderCheckpoint struct {
	DecisionRequest string                               `json:"decision_request,omitempty"`
	Class           string                               `json:"class,omitempty"`
	Citations       []WorkOrderAuthorityConflictCitation `json:"citations,omitempty"`
	Verification    *WorkOrderVerificationCheckpoint     `json:"verification,omitempty"`
	// Answer records the person who answered this stop. Only the store writes
	// it, when a person recovers the order. A release never carries it.
	Answer *WorkOrderCheckpointAnswer `json:"answer,omitempty"`
}

// WorkOrderCheckpointAnswer names who answered a stop and when, in UTC. The
// two fields are written together, so a mark that lacks one is no answer.
type WorkOrderCheckpointAnswer struct {
	ActorID string    `json:"actor_id"`
	At      time.Time `json:"at"`
}

// UnmarshalJSON reads a stored mark. A field that is missing, of another type,
// or a time not in the form that the store writes stays empty instead of
// failing the read of the whole order. The stop then counts as unanswered, so
// a damaged mark never restarts work that waits for a person.
func (a *WorkOrderCheckpointAnswer) UnmarshalJSON(data []byte) error {
	*a = WorkOrderCheckpointAnswer{}
	var fields map[string]any
	if json.Unmarshal(data, &fields) != nil {
		return nil
	}
	a.ActorID, _ = fields["actor_id"].(string)
	text, _ := fields["at"].(string)
	if at, err := time.Parse(time.RFC3339Nano, text); err == nil && at.UTC().Format(time.RFC3339Nano) == text {
		a.At = at.UTC()
	}
	return nil
}

// Open reports whether the stop still waits for a person. An order without a
// checkpoint has no open stop. Every rule that holds an order for its question
// asks this one, so a question that a person answered stays readable and holds
// nothing.
func (c *WorkOrderCheckpoint) Open() bool {
	return c != nil && (c.Answer == nil || strings.TrimSpace(c.Answer.ActorID) == "" || c.Answer.At.IsZero())
}

// WorkOrderVerificationCheckpoint references the sealed operator checkpoint of
// component-verification-service. It never satisfies review admission.
type WorkOrderVerificationCheckpoint struct {
	ContextID      string                                  `json:"context_id"`
	HeadSHA        string                                  `json:"head_sha"`
	Reason         string                                  `json:"reason"`
	RequiredAction string                                  `json:"required_action"`
	Summary        string                                  `json:"summary,omitempty"`
	Grounds        []WorkOrderVerificationCheckpointGround `json:"grounds"`
	OperationIDs   []string                                `json:"operation_ids,omitempty"`
}

// WorkOrderVerificationCheckpointGround is the bounded authenticated view of
// one sealed ground (component-verification-service): declared permissions for an unstarted subject,
// and the attempt, evidence and operation identifiers an operator opens.
// Lists hold at most WorkOrderVerificationGroundListLimit entries; Truncated
// reports any omission.
type WorkOrderVerificationCheckpointGround struct {
	Kind           string                                      `json:"kind"`
	Subject        VerificationSubject                         `json:"subject"`
	AttemptID      string                                      `json:"attempt_id,omitempty"`
	Explanation    string                                      `json:"explanation,omitempty"`
	Permissions    []WorkOrderVerificationCheckpointPermission `json:"permissions,omitempty"`
	EvidenceIDs    []string                                    `json:"evidence_ids,omitempty"`
	OperationIDs   []string                                    `json:"operation_ids,omitempty"`
	Truncated      bool                                        `json:"truncated,omitempty"`
	ServerVerified bool                                        `json:"server_verified"`
}

type WorkOrderVerificationCheckpointPermission struct {
	Kind          string `json:"kind"`
	TargetBinding string `json:"target_binding,omitempty"`
	Path          string `json:"path,omitempty"`
}

const (
	WorkOrderVerificationGroundListLimit = 20
	WorkOrderVerificationGroundTextLimit = 512
)

// WorkOrderAuthorityConflictCitation is one cited clause. A requirement or
// System Design citation names the confirmed version in conflict. A decision
// has no versions, so its citation leaves CitedVersion at zero (DEC-199).
type WorkOrderAuthorityConflictCitation struct {
	DocumentID           string `json:"document_id"`
	CitedVersion         int    `json:"cited_version"`
	StatementOrSectionID string `json:"statement_or_section_id,omitempty"`
}

// MarshalJSON leaves out the version that a decision citation does not have.
// Every other citation keeps its recorded fields.
func (c WorkOrderAuthorityConflictCitation) MarshalJSON() ([]byte, error) {
	if c.CitedVersion == 0 && IsDecisionID(c.DocumentID) {
		return json.Marshal(struct {
			DocumentID           string `json:"document_id"`
			StatementOrSectionID string `json:"statement_or_section_id,omitempty"`
		}{c.DocumentID, c.StatementOrSectionID})
	}
	type recorded WorkOrderAuthorityConflictCitation
	return json.Marshal(recorded(c))
}

func WorkOrderOutcomeConsumesRetry(outcome string) bool {
	return outcome == WorkOrderOutcomeChildFailure || outcome == WorkOrderOutcomeStalled
}

// TransientConnectivityRetryDelay returns the fixed bounded worker pacing for
// one consecutive connectivity-failure streak.
func TransientConnectivityRetryDelay(consecutive int) time.Duration {
	switch consecutive {
	case 1:
		return 30 * time.Second
	case 2:
		return 2 * time.Minute
	default:
		return 8 * time.Minute
	}
}

// ConsecutiveTransientFailureCount advances or resets the connectivity-only
// streak without changing the separate bounded-attempt counter.
func ConsecutiveTransientFailureCount(category string, previous int, progressed, sameOutcome bool) int {
	if category != WorkOrderFailureTransientConnectivity {
		return 0
	}
	if progressed || !sameOutcome {
		return 1
	}
	return previous + 1
}

// TransientConnectivityFailureDetail keeps the redacted child tail and makes
// the derived wait visible without exceeding the existing detail bound.
func TransientConnectivityFailureDetail(detail string, consecutive int, nextRetryAt time.Time) string {
	nextAttempt := "none"
	if !nextRetryAt.IsZero() {
		nextAttempt = nextRetryAt.UTC().Format(time.RFC3339Nano)
	}
	context := fmt.Sprintf("retry pacing: category=%s consecutive_transient_failures=%d next_attempt_at=%s", WorkOrderFailureTransientConnectivity, consecutive, nextAttempt)
	if detail = strings.TrimSpace(detail); detail != "" {
		available := WorkOrderFailureDetailLimit - len(context) - 2
		if len(detail) > available {
			detail = strings.ToValidUTF8(detail[len(detail)-available:], "�")
		}
		return detail + "\n\n" + context
	}
	return context
}

func ValidWorkOrderReleaseCause(cause string) bool {
	return cause == WorkOrderReleaseCauseSessionExit ||
		cause == WorkOrderReleaseCauseOperatorAction || cause == WorkOrderReleaseCauseLeaseLoss
}

type WorkOrderRelease struct {
	SessionID           string
	Reason              string
	Checkpoint          *WorkOrderCheckpoint `json:"checkpoint,omitempty"`
	Cause               string               `json:"release_cause,omitempty"`
	Outcome             string
	FailureCategory     string
	ExitStatus          *int
	FailureDetail       string
	InitialRetryDelay   time.Duration
	MaximumRetryDelay   time.Duration
	AutomaticRetryLimit int
}

type ReviewPublicationState string

const (
	ReviewPublicationQueued    ReviewPublicationState = "queued"
	ReviewPublicationRetrying  ReviewPublicationState = "retrying"
	ReviewPublicationPublished ReviewPublicationState = "published"
	ReviewPublicationFailed    ReviewPublicationState = "failed"
)

// ReviewPublication is the durable, factory-owned GitHub publication for one
// completed review work order. The work-order ID is the idempotency key.
type ReviewPublication struct {
	ReviewWorkOrderID      string                 `json:"review_work_order_id"`
	TaskID                 string                 `json:"task_id"`
	JobID                  string                 `json:"job_id"`
	Verdict                string                 `json:"verdict"`
	ReasonCode             string                 `json:"reason_code"`
	Summary                string                 `json:"summary"`
	Feedback               string                 `json:"feedback"`
	ReviewedCommitSHA      string                 `json:"reviewed_commit_sha,omitempty"`
	ReviewerModel          string                 `json:"reviewer_model,omitempty"`
	ReviewerSession        string                 `json:"reviewer_session"`
	SameModelAsImplementer string                 `json:"same_model_as_implementer"`
	ReviewRound            int                    `json:"review_round,omitempty"`
	ReviewSeat             int                    `json:"review_seat,omitempty"`
	RequiredModel          string                 `json:"required_model,omitempty"`
	RequiredHarness        string                 `json:"required_harness,omitempty"`
	RequiredEffort         string                 `json:"required_effort,omitempty"`
	ModelEnforcement       string                 `json:"model_enforcement,omitempty"`
	State                  ReviewPublicationState `json:"state"`
	Attempts               int                    `json:"attempts"`
	// CheckRunID is retained for historical v1.22 publications. Portable v1.23
	// commit-status publications leave it zero.
	CheckRunID         int64            `json:"check_run_id,omitempty"`
	CommentID          int64            `json:"comment_id,omitempty"`
	ForgeErrorCategory string           `json:"forge_error_category,omitempty"`
	LastError          string           `json:"last_error,omitempty"`
	ForgeAuthorClass   ForgeAuthorClass `json:"forge_author_class,omitempty"`
	ForgeAuthorUserID  string           `json:"forge_author_user_id,omitempty"`
	CreatedAt          time.Time        `json:"created_at"`
	// AutomaticReenqueueAt records the bounded automatic re-enqueue of a failed
	// publication (AR-5). Zero means no automatic re-enqueue has happened.
	AutomaticReenqueueAt time.Time `json:"automatic_reenqueue_at,omitempty"`
	UpdatedAt            time.Time `json:"updated_at"`
}

// ReviewDecision is the atomic internal acceptance record for one completed
// review attempt. GitHub publication is queued in the same store transaction;
// the external GitHub side effects remain asynchronous.
type ReviewDecision struct {
	VerificationAssessment  *VerificationAssessment
	DocumentationAssessment *DocumentationAssessment
	TaskID                  string
	JobID                   string
	ReviewWorkOrderID       string
	Verdict                 string
	ReasonCode              string
	Summary                 string
	Feedback                string
	ReviewedCommitSHA       string
	EvidenceIDs             []string
	RequirementCitations    *RequirementCitationAssessment
	DoneCriteriaAssessment  *DoneCriteriaAssessment
	GovernanceAssessment    *GovernanceAssessment
	Reviewer                string
	ReviewerModel           string
	ReviewerSession         string
	ClaimSession            string
	SameModelAsImplementer  string
	ReviewRound             int
	ReviewSeat              int
	ReviewKind              string
	ReviewScope             string
	BaselineSHA             string
	HeadSHA                 string
	Findings                []ReviewFinding
	RequiredModel           string
	RequiredHarness         string
	RequiredEffort          string
	ModelEnforcement        string
	InterventionActorID     string
	AuthorityDrift          bool
	PublicationEligible     bool
	Level                   EscalationLevel
	PolicyVersion           int
	MergeApproval           bool
	MaxBounces              int
	CoveredPaths            []string
	// DecisionCoverage judges each pending decision that the task recorded.
	DecisionCoverage []DecisionCoverage
}

// DecisionJudgment is a reviewer's answer on one decision of the task.
type DecisionJudgment string

const (
	DecisionAccepted DecisionJudgment = "accepted"
	DecisionRejected DecisionJudgment = "rejected"
)

// DecisionCoverage is one reviewer's judgment of one decision that the task
// recorded. It is change material under review, never cited authority.
type DecisionCoverage struct {
	DecisionID string           `json:"decision_id"`
	Judgment   DecisionJudgment `json:"judgment"`
	Summary    string           `json:"summary"`
}

// SeatApprovalCoverage records the latest commit head and changed paths
// approved by a specific review seat for a task (AC-16.1, AC-16.2).
type SeatApprovalCoverage struct {
	WorkspaceID       string    `json:"workspace_id"`
	TaskID            string    `json:"task_id"`
	SeatIndex         int       `json:"seat_index"`
	ReviewRound       int       `json:"review_round"`
	ApprovedHeadSHA   string    `json:"approved_head_sha"`
	CoveredPaths      []string  `json:"covered_paths,omitempty"`
	ReviewWorkOrderID string    `json:"review_work_order_id"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// CarriedSeatApproval records a seat approval carried forward from an earlier
// review round without opening a new work order (AC-16.2).
type CarriedSeatApproval struct {
	SeatIndex         int      `json:"seat_index"`
	ApprovedHeadSHA   string   `json:"approved_head_sha"`
	CarriedFromRound  int      `json:"carried_from_round"`
	ReviewWorkOrderID string   `json:"review_work_order_id,omitempty"`
	CoveredPaths      []string `json:"covered_paths,omitempty"`
}

type ArtifactRole string

const (
	// ArtifactRoleTaskContext is durable user-supplied context that may be
	// attached to in-process model requests.
	ArtifactRoleTaskContext ArtifactRole = "task_context"
	// ArtifactRoleGeneratedAudit is Conveyor-generated evidence that remains
	// downloadable and task-owned, but must never become model input.
	ArtifactRoleGeneratedAudit ArtifactRole = "generated_audit"
	// ArtifactRoleGeneratedOutput reserves the same fail-closed input behavior
	// for future task-linked pipeline outputs that are not audit transcripts.
	ArtifactRoleGeneratedOutput ArtifactRole = "generated_output"
	// ArtifactRoleVerificationEvidence is implementer-supplied proof of an
	// exercised change. It is a review aid, never model input or CI authority
	ArtifactRoleVerificationEvidence ArtifactRole = "verification_evidence"
	// ArtifactRoleTypedVerificationEvidence stores typed evidence bytes (component-verification-evidence) without granting
	// model input eligibility or satisfying the legacy visual-only gate.
	ArtifactRoleTypedVerificationEvidence ArtifactRole = "typed_verification_evidence"
	// ArtifactRolePlanningContext is a planning file that a person attached to
	// an open task or crate before work started: a test suite, an HTML
	// mockup, a Markdown note, or an image. Workers read it as informative
	// background, so it is never model input and never review evidence.
	ArtifactRolePlanningContext ArtifactRole = "planning_context"
)

func (r ArtifactRole) Valid() bool {
	return r == ArtifactRoleTaskContext || r == ArtifactRoleGeneratedAudit ||
		r == ArtifactRoleGeneratedOutput || r == ArtifactRoleVerificationEvidence || r == ArtifactRoleTypedVerificationEvidence ||
		r == ArtifactRolePlanningContext
}

func (r ArtifactRole) ModelInputEligible() bool {
	// Empty is the compatibility value for artifacts created by an older
	// in-memory process. Persisted links are backfilled by migration 027.
	return r == "" || r == ArtifactRoleTaskContext
}

const (
	MaxVerificationScreenshotBytes int64 = 10 << 20
	MaxVerificationRecordingBytes  int64 = 25 << 20
)

var verificationEvidenceLimits = map[string]int64{
	"image/jpeg": MaxVerificationScreenshotBytes,
	"image/png":  MaxVerificationScreenshotBytes,
	"image/webp": MaxVerificationScreenshotBytes,
	"video/mp4":  MaxVerificationRecordingBytes,
	"video/webm": MaxVerificationRecordingBytes,
}

// NormalizeVerificationEvidenceContentType is the control-plane eligibility
// policy. Parameters and casing are normalized; filenames are never consulted.
func NormalizeVerificationEvidenceContentType(contentType string, sizeBytes int64) (string, error) {
	normalized, _, err := mime.ParseMediaType(strings.TrimSpace(contentType))
	if err != nil {
		return "", fmt.Errorf("verification evidence content type %q is invalid", contentType)
	}
	normalized = strings.ToLower(normalized)
	limit, ok := verificationEvidenceLimits[normalized]
	if !ok {
		return "", fmt.Errorf("verification evidence content type %q is unsupported; use image/png, image/jpeg, image/webp, video/mp4, or video/webm", normalized)
	}
	if sizeBytes <= 0 {
		return "", fmt.Errorf("verification evidence must not be empty")
	}
	if sizeBytes > limit {
		return "", fmt.Errorf("verification evidence %s exceeds the %d byte limit", normalized, limit)
	}
	return normalized, nil
}

func (a Artifact) EligibleVerificationEvidence() bool {
	if a.Role != ArtifactRoleVerificationEvidence || a.TaskID == "" {
		return false
	}
	_, err := NormalizeVerificationEvidenceContentType(a.ContentType, a.SizeBytes)
	return err == nil
}

type Artifact struct {
	ID          string       `json:"id"` // sha256 content address
	Workspace   string       `json:"workspace"`
	Name        string       `json:"name"`
	ContentType string       `json:"content_type"`
	SizeBytes   int64        `json:"size_bytes"`
	Role        ArtifactRole `json:"role"`
	TaskID      string       `json:"task_id,omitempty"`
	// RequirementID is how a finalized planning transcript attaches to the
	// requirement it produced. At most one of TaskID, RequirementID, and
	// PlanningSessionID may be set (component-artifacts).
	RequirementID string `json:"requirement_id,omitempty"`
	// PlanningSessionID owns files uploaded while a planning conversation is
	// still active, including sessions that do not yet have requirement context.
	PlanningSessionID string `json:"planning_session_id,omitempty"`
	// CrateID owns a planning file attached to a crate. Every member task's
	// work order lists it as background.
	CrateID     string    `json:"crate_id,omitempty"`
	DownloadURL string    `json:"download_url,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

// ValidateAttachmentTarget keeps the attachment owner exclusive, mirroring the
// artifact_links CHECK. An artifact may float unattached at workspace scope,
// but it never claims two owners. A planning file has exactly one owner, a
// task or a crate, and only a planning file attaches to a crate.
func (a Artifact) ValidateAttachmentTarget() error {
	targets := 0
	for _, id := range []string{a.TaskID, a.RequirementID, a.PlanningSessionID, a.CrateID} {
		if id != "" {
			targets++
		}
	}
	if targets > 1 && a.CrateID != "" {
		return fmt.Errorf("artifact attaches to one of a task, requirement, planning session, or crate, not %d of them", targets)
	}
	if targets > 1 {
		return fmt.Errorf("artifact attaches to one of a task, requirement, or planning session, not %d of them", targets)
	}
	if a.Role == ArtifactRolePlanningContext {
		if a.TaskID == "" && a.CrateID == "" {
			return fmt.Errorf("a planning file attaches to one task or one crate")
		}
		if a.RequirementID != "" || a.PlanningSessionID != "" {
			return fmt.Errorf("a planning file attaches to one task or one crate")
		}
	} else if a.CrateID != "" {
		return fmt.Errorf("only a planning file attaches to a crate")
	}
	return nil
}

// SpecVersion is an immutable spec-agent artifact. Approval is recorded on
// the exact version that becomes the implementation contract.
// ReviewSeats is the version's planned review seat count, nil when the plan
// stated none (feature-review-seat-minimum RS-2, RS-3).
type SpecVersion struct {
	TaskID               string          `json:"task_id"`
	Version              int             `json:"version"`
	Content              string          `json:"content"`
	AcceptanceCount      int             `json:"acceptance_count"`
	Acceptance           json.RawMessage `json:"acceptance"`
	Decomposition        json.RawMessage `json:"decomposition"`
	MaterializedChildren []TaskRelation  `json:"materialized_children,omitempty"`
	Agent                string          `json:"agent,omitempty"`
	Model                string          `json:"model,omitempty"`
	Approved             bool            `json:"approved"`
	ReviewSeats          *int            `json:"review_seats,omitempty"`
	// Origin names the act that recorded the version, and BaseCommit is the
	// full commit ID the plan was read against, empty when none was recorded
	// (component-plan-state; req-task-plan-state AC-2.5).
	Origin     PlanOrigin `json:"origin"`
	BaseCommit *string    `json:"base_commit"`
	// LegacyGate is true only for an unapproved pre-Phase-8.3 version captured
	// by migration 075. It grants approval-time compatibility, never creation.
	LegacyGate bool      `json:"legacy_gate,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	ApprovedAt time.Time `json:"approved_at,omitempty"`
}

// JSONPayload is the single fallback contract for JSON stored inside events.
// Domain payloads should always marshal; if a future caller supplies an
// unsupported value, preserve the event without panicking the control plane.
func JSONPayload(value any) json.RawMessage {
	data, err := json.Marshal(value)
	if err != nil {
		return json.RawMessage(`{"marshal_error":true}`)
	}
	return data
}

// VerificationDelivery is the mutable PR delivery projection (component-verification-publication); source publication rows remain immutable.
type VerificationDelivery struct {
	WorkspaceID, Repository, TaskID, ContextID, SourcePublicationID            string
	ID, IdempotencyKey, TargetHead, ObservedHead, TargetDigest, ObservedDigest string
	Generation                                                                 int
	SourceGeneration                                                           int
	PullRequestNumber                                                          int
	State                                                                      string
	CycleAttempts, Attempts                                                    int
	ErrorClass, ErrorMessage                                                   string
	// AppPermission marks an auth failure in which the workspace's GitHub App
	// gave no access to Repository. Other auth failures leave it false.
	AppPermission                bool `json:"app_permission,omitempty"`
	CreatedAt, UpdatedAt         time.Time
	LastAttemptAt, NextAttemptAt *time.Time
	// AutomaticReenqueueAt is when Conveyor started the row's last automatic
	// round. It opens the recovery window that round belongs to, and a
	// person's retry clears it. It is zero before the first automatic round.
	AutomaticReenqueueAt time.Time `json:",omitzero"`
	Summary              string
}

// FindingSeverity classifies review findings from blocking (p1, p2) to
// advisory-only (p3, p4).
type FindingSeverity string

const (
	FindingSeverityP1 FindingSeverity = "p1"
	FindingSeverityP2 FindingSeverity = "p2"
	FindingSeverityP3 FindingSeverity = "p3"
	FindingSeverityP4 FindingSeverity = "p4"
)

func (s FindingSeverity) Valid() bool {
	return s == FindingSeverityP1 || s == FindingSeverityP2 || s == FindingSeverityP3 || s == FindingSeverityP4
}

func (s FindingSeverity) IsBlocking() bool {
	return s == FindingSeverityP1 || s == FindingSeverityP2
}

// ReviewFinding is a structured finding emitted on a review verdict.
type ReviewFinding struct {
	ID               string          `json:"id,omitempty"`
	Severity         FindingSeverity `json:"severity"`
	Location         string          `json:"location,omitempty"`
	ACRef            string          `json:"ac_ref,omitempty"`
	Problem          string          `json:"problem"`
	RequestedFix     string          `json:"requested_fix"`
	ReopensFindingID string          `json:"reopens_finding_id,omitempty"`
	ReopenEvidence   string          `json:"reopen_evidence,omitempty"`
}

// NormalizeReviewFindings trims, validates, and normalizes structured review findings.
func NormalizeReviewFindings(findings []ReviewFinding) ([]ReviewFinding, error) {
	if len(findings) == 0 {
		return nil, nil
	}
	out := make([]ReviewFinding, len(findings))
	for i, f := range findings {
		sev := FindingSeverity(strings.ToLower(strings.TrimSpace(string(f.Severity))))
		if !sev.Valid() {
			return nil, refuseVerdictInput("finding_severity", "Set severity to p1, p2, p3, or p4.", "finding[%d]: severity %q must be p1, p2, p3, or p4", i, f.Severity)
		}
		problem := strings.TrimSpace(f.Problem)
		if problem == "" {
			return nil, refuseVerdictInput("finding_problem", "Describe the problem in the finding.", "finding[%d]: problem is required", i)
		}
		requestedFix := strings.TrimSpace(f.RequestedFix)
		if requestedFix == "" {
			return nil, refuseVerdictInput("finding_fix", "Describe the requested fix in the finding.", "finding[%d]: requested_fix is required", i)
		}
		reopensID := strings.TrimSpace(f.ReopensFindingID)
		reopenEvidence := strings.TrimSpace(f.ReopenEvidence)
		if reopensID != "" && reopenEvidence == "" {
			return nil, refuseVerdictInput("reopen_evidence", "Supply the evidence for reopening the finding.", "finding[%d]: reopen_evidence is required when reopens_finding_id is set", i)
		}
		if reopenEvidence != "" && reopensID == "" {
			return nil, refuseVerdictInput("reopen_id", "Name the finding to reopen.", "finding[%d]: reopens_finding_id is required when reopen_evidence is set", i)
		}
		out[i] = ReviewFinding{
			ID:               strings.TrimSpace(f.ID),
			Severity:         sev,
			Location:         strings.TrimSpace(f.Location),
			ACRef:            strings.TrimSpace(f.ACRef),
			Problem:          problem,
			RequestedFix:     requestedFix,
			ReopensFindingID: reopensID,
			ReopenEvidence:   reopenEvidence,
		}
	}
	return out, nil
}

const (
	// WorkOrderReasonAdvisoryPolish marks a bounded implementation pass
	// offered after an approved review round with only p3/p4 findings.
	WorkOrderReasonAdvisoryPolish = "advisory-polish"
)

// NormalizePolishPath extracts a clean repository-relative file path from a
// structured finding's location string (stripping line/column/fragment
// suffixes). It returns "" when no valid file path is present.
func NormalizePolishPath(location string) string {
	s := strings.TrimSpace(location)
	if s == "" {
		return ""
	}
	if idx := strings.IndexByte(s, '#'); idx >= 0 {
		s = s[:idx]
	}
	if idx := strings.LastIndexByte(s, ':'); idx > 0 {
		suffix := s[idx+1:]
		isLineRef := len(suffix) > 0
		for i := 0; i < len(suffix); i++ {
			c := suffix[i]
			if (c < '0' || c > '9') && c != '-' && c != ':' && c != ',' && c != 'L' {
				isLineRef = false
				break
			}
		}
		if isLineRef {
			s = s[:idx]
		}
	}
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "/")
	if s == "" {
		return ""
	}
	cleaned := path.Clean(s)
	if cleaned == "." || cleaned == "" || strings.HasPrefix(cleaned, "..") {
		return ""
	}
	return cleaned
}

// FindingDispositionStatus is the implementer's disposition for an open finding.
type FindingDispositionStatus string

const (
	FindingDispositionFixed            FindingDispositionStatus = "fixed"
	FindingDispositionWontFix          FindingDispositionStatus = "wont_fix"
	FindingDispositionDisputed         FindingDispositionStatus = "disputed"
	FindingDispositionAcceptedAdvisory FindingDispositionStatus = "accepted_advisory"
)

func (s FindingDispositionStatus) Valid() bool {
	return s == FindingDispositionFixed || s == FindingDispositionWontFix ||
		s == FindingDispositionDisputed || s == FindingDispositionAcceptedAdvisory
}

// FindingDisposition records an implementer's response to a ledger finding.
type FindingDisposition struct {
	FindingID string                   `json:"finding_id"`
	Status    FindingDispositionStatus `json:"status"`
	CommitSHA string                   `json:"commit_sha,omitempty"`
	Evidence  string                   `json:"evidence,omitempty"`
	Rationale string                   `json:"rationale,omitempty"`
}

// NormalizeFindingDispositions trims and validates implementer finding dispositions.
func NormalizeFindingDispositions(dispositions []FindingDisposition) ([]FindingDisposition, error) {
	if len(dispositions) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(dispositions))
	out := make([]FindingDisposition, 0, len(dispositions))
	for i, d := range dispositions {
		id := strings.TrimSpace(d.FindingID)
		if id == "" {
			return nil, refuseChangeInput("disposition_id", "Supply the finding ID.", "finding_dispositions[%d]: finding_id is required", i)
		}
		if _, dup := seen[id]; dup {
			return nil, refuseChangeInput("disposition_duplicate", "List each finding once.", "finding_dispositions[%d]: duplicate finding_id %q", i, id)
		}
		seen[id] = struct{}{}
		status := FindingDispositionStatus(strings.ToLower(strings.TrimSpace(string(d.Status))))
		if status == "skipped" {
			status = FindingDispositionAcceptedAdvisory
		}
		if !status.Valid() {
			return nil, refuseChangeInput("disposition_status", "Choose fixed, wont_fix, disputed, or accepted_advisory.", "finding_dispositions[%d]: invalid status %q (must be fixed, wont_fix, disputed, or accepted_advisory)", i, d.Status)
		}
		commitSHA := strings.TrimSpace(d.CommitSHA)
		evidence := strings.TrimSpace(d.Evidence)
		rationale := strings.TrimSpace(d.Rationale)
		switch status {
		case FindingDispositionFixed:
			if commitSHA == "" {
				return nil, refuseChangeInput("fixed_commit", "Cite the commit that fixes the finding.", "finding_dispositions[%d] (%s): commit_sha is required when status is fixed", i, id)
			}
			if evidence == "" {
				return nil, refuseChangeInput("fixed_evidence", "Include evidence for the fix.", "finding_dispositions[%d] (%s): evidence is required when status is fixed", i, id)
			}
		case FindingDispositionWontFix, FindingDispositionDisputed:
			if rationale == "" {
				return nil, refuseChangeInput("disposition_rationale", "Explain this disposition in the rationale.", "finding_dispositions[%d] (%s): rationale is required when status is %s", i, id, status)
			}
		}
		out = append(out, FindingDisposition{
			FindingID: id,
			Status:    status,
			CommitSHA: commitSHA,
			Evidence:  evidence,
			Rationale: rationale,
		})
	}
	return out, nil
}

// FindingLedgerStatus is the durable lifecycle state of a finding in the
// Finding and Decision Ledger.
type FindingLedgerStatus string

const (
	FindingLedgerOpen            FindingLedgerStatus = "open"
	FindingLedgerResolved        FindingLedgerStatus = "resolved"
	FindingLedgerWontFix         FindingLedgerStatus = "wont_fix"
	FindingLedgerDisputed        FindingLedgerStatus = "disputed"
	FindingLedgerOperatorDecided FindingLedgerStatus = "operator_decided"
)

func (s FindingLedgerStatus) RequiresReopenEvidence() bool {
	return s == FindingLedgerResolved || s == FindingLedgerWontFix || s == FindingLedgerOperatorDecided
}

// FindingLedgerEntry is one durable row in the task's Finding and Decision Ledger.
type FindingLedgerEntry struct {
	FindingID          string                   `json:"finding_id"`
	TaskID             string                   `json:"task_id"`
	ReviewWorkOrderID  string                   `json:"review_work_order_id"`
	ReviewRound        int                      `json:"review_round"`
	ReviewSeat         int                      `json:"review_seat"`
	Severity           FindingSeverity          `json:"severity"`
	Location           string                   `json:"location,omitempty"`
	ACRef              string                   `json:"ac_ref,omitempty"`
	Problem            string                   `json:"problem"`
	RequestedFix       string                   `json:"requested_fix"`
	ReopensFindingID   string                   `json:"reopens_finding_id,omitempty"`
	ReopenEvidence     string                   `json:"reopen_evidence,omitempty"`
	Status             FindingLedgerStatus      `json:"status"`
	DispositionStatus  FindingDispositionStatus `json:"disposition_status,omitempty"`
	FixCommitSHA       string                   `json:"fix_commit_sha,omitempty"`
	FixEvidence        string                   `json:"fix_evidence,omitempty"`
	DispositionReason  string                   `json:"disposition_reason,omitempty"`
	OperatorResolution string                   `json:"operator_resolution,omitempty"`
	OperatorRationale  string                   `json:"operator_rationale,omitempty"`
	OperatorActorID    string                   `json:"operator_actor_id,omitempty"`
	PathMatched        bool                     `json:"path_matched,omitempty"`
	CreatedAt          time.Time                `json:"created_at"`
	UpdatedAt          time.Time                `json:"updated_at"`
}

// FindingAdjudicationResolution is the operator's ruling on a disputed finding.
type FindingAdjudicationResolution string

const (
	AdjudicationUpheld    FindingAdjudicationResolution = "upheld"
	AdjudicationOverruled FindingAdjudicationResolution = "overruled"
	AdjudicationWontFix   FindingAdjudicationResolution = "wont_fix"
)

func (r FindingAdjudicationResolution) Valid() bool {
	return r == AdjudicationUpheld || r == AdjudicationOverruled || r == AdjudicationWontFix
}

// FindingAdjudication records an operator's decision for one ledger finding.
type FindingAdjudication struct {
	FindingID  string                        `json:"finding_id"`
	Resolution FindingAdjudicationResolution `json:"resolution"`
	Rationale  string                        `json:"rationale"`
}

// NormalizeFindingAdjudications trims and validates operator finding adjudications.
func NormalizeFindingAdjudications(items []FindingAdjudication) ([]FindingAdjudication, error) {
	if len(items) == 0 {
		return nil, fmt.Errorf("adjudications are required")
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]FindingAdjudication, 0, len(items))
	for i, item := range items {
		id := strings.TrimSpace(item.FindingID)
		if id == "" {
			return nil, fmt.Errorf("adjudications[%d]: finding_id is required", i)
		}
		if _, dup := seen[id]; dup {
			return nil, fmt.Errorf("adjudications[%d]: duplicate finding_id %q", i, id)
		}
		seen[id] = struct{}{}
		res := FindingAdjudicationResolution(strings.ToLower(strings.TrimSpace(string(item.Resolution))))
		if !res.Valid() {
			return nil, fmt.Errorf("adjudications[%d] (%s): invalid resolution %q (must be upheld, overruled, or wont_fix)", i, id, item.Resolution)
		}
		rationale := strings.TrimSpace(item.Rationale)
		if rationale == "" {
			return nil, fmt.Errorf("adjudications[%d] (%s): rationale is required for operator_decided", i, id)
		}
		out = append(out, FindingAdjudication{
			FindingID:  id,
			Resolution: res,
			Rationale:  rationale,
		})
	}
	return out, nil
}

// Refusal texts and constructors for plan and change submissions, review
// verdicts, and verification requests (req-refusal-next-step AC-1.1 to
// AC-1.3; DEC-184(1); feature-refusal-next-step change 3). Each refusal keeps
// the error it replaces as its cause, so every errors.Is and errors.As check
// keeps its result.
const (
	// RefusalUnchangedPlan is what a refused plan submission leaves.
	RefusalUnchangedPlan = "Conveyor did not record a plan version. Your claim stays in place."
	// RefusalUnchangedChange is what a refused change submission leaves.
	RefusalUnchangedChange = "Conveyor did not hand this change to review."
	// RefusalUnchangedPreview is what a refused submission preview leaves.
	RefusalUnchangedPreview = "Conveyor applied no design dispositions."
	// RefusalUnchangedVerdict is what a refused review verdict leaves.
	RefusalUnchangedVerdict = "Conveyor did not record this verdict. Any earlier decision stays as it is."
)

// RefusalStatusStep is a next step that reads the task status, with the real
// task ID in the tool call and the command (req-refusal-next-step AC-1.5).
func RefusalStatusStep(actor RefusalActor, text, taskID string) *RefusalStep {
	return &RefusalStep{
		Actor:   actor,
		Text:    text,
		Tool:    `get_task_status({"task_id":"` + taskID + `"})`,
		Command: "conveyor task status " + taskID,
	}
}

// RefuseInput is a refusal whose next step the calling agent takes: it
// corrects its input or its act as step states.
func RefuseInput(cause error, code, message, unchanged, step string) error {
	return NewRefusal(cause, code, message, unchanged, &RefusalStep{Actor: RefusalThisAgent, Text: step})
}

// RefuseActor is a refusal whose one next step actor takes.
func RefuseActor(cause error, code, message, unchanged string, actor RefusalActor, step string) error {
	return NewRefusal(cause, code, message, unchanged, &RefusalStep{Actor: actor, Text: step})
}

// RefuseWithoutStep is a refusal with no next step. Its unchanged text ends
// with the task status read for taskID (req-refusal-next-step AC-1.2).
func RefuseWithoutStep(cause error, code, message, unchanged, taskID string) error {
	return NewRefusal(cause, code, message, strings.TrimSpace(unchanged+" "+RefusalNoNextStep(taskID)), nil)
}

// refuseVerdictInput is a refused review verdict that the calling agent
// corrects. Its message is the text the error had before, so direct error
// readers see no change.
func refuseVerdictInput(code, step, format string, args ...any) error {
	err := fmt.Errorf(format, args...)
	return RefuseInput(err, code, err.Error(), RefusalUnchangedVerdict, step)
}

// refuseChangeInput is a refused change submission that the calling agent
// corrects, with the text the error had before as its message.
func refuseChangeInput(code, step, format string, args ...any) error {
	err := fmt.Errorf(format, args...)
	return RefuseInput(err, code, err.Error(), RefusalUnchangedChange, step)
}

// Blocking-finding verdict refusals. The pipeline and store verdict checks share them, so
// one cause has one code and one text (req-refusal-next-step AC-1.3).
const (
	// BlockingFindingRequiredCode refuses changes_requested without a p1 or
	// p2 finding.
	BlockingFindingRequiredCode = "blocking_finding_required"
	// ApprovalBlockedCode refuses an approval that carries a p1 or p2 finding.
	ApprovalBlockedCode = "approval_blocked"
)

// BlockingFindingRequired refuses a changes_requested verdict that holds no
// p1 or p2 finding. Its step names the finding the verdict needs.
func BlockingFindingRequired() error {
	err := fmt.Errorf("changes_requested verdict requires at least one p1 or p2 finding")
	return RefuseInput(err, BlockingFindingRequiredCode, err.Error(), RefusalUnchangedVerdict,
		"Cite at least one real p1 or p2 finding with its problem and requested fix.")
}

// ApprovalBlocked refuses an approve verdict that holds a p1 or p2 finding.
func ApprovalBlocked() error {
	err := fmt.Errorf("approve verdict cannot include p1 or p2 findings")
	return RefuseInput(err, ApprovalBlockedCode, err.Error(), RefusalUnchangedVerdict,
		"Request changes for the blocking findings.")
}
