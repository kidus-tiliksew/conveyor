package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

// VerificationStore is the verification transaction boundary
// (component-verification-service; req-verification-evidence
// REQ-1 and REQ-2; req-verification-kits REQ-7). The caller supplies authenticated access separately
// from submitted evidence. Each command commits its records, artifacts, audit
// event and publication queue intent together; a replay never repeats a write.
type VerificationStore interface {
	VerificationDeliveryStore
	ReconcileVerificationClaims(context.Context) (int, error)
	// ExpireVerificationChunks is internal to the daemon reconcile tick. It
	// admits only the verification-reconciler system actor in an explicit
	// workspace and deletes at most limit expired staging rows
	// (component-verification-evidence).
	ExpireVerificationChunks(ctx context.Context, limit int) (int, error)
	ApplyVerification(context.Context, VerificationCommand) (VerificationReceipt, error)
	ReadVerification(context.Context, VerificationAccess, string) (VerificationSnapshot, error)
	ReadVerificationArtifact(context.Context, VerificationAccess, string, string) (core.Artifact, []byte, error)
}

var (
	ErrVerificationAccess   = errors.New("verification access refused")
	ErrVerificationConflict = errors.New("verification idempotency conflict")
	ErrVerificationState    = errors.New("verification transition refused")
	ErrVerificationInvalid  = errors.New("invalid verification record")

	// component-verification-service: the outcome remedies. Remedies are fixed
	// text and never carry context or evidence data.
	ErrVerificationOutcomeUnsupported   = &VerificationRemedyError{Code: "verification_outcome_unsupported", Field: "outcome", Rule: "outcome must be succeeded, feedback or operator_action_required.", Remedy: VerificationOutcomeRemedy, Class: ErrVerificationInvalid}
	ErrVerificationCheckpointIncomplete = &VerificationRemedyError{Code: "verification_checkpoint_incomplete", Field: "feedback,required_action", Rule: "operator_action_required needs a non-blank feedback and required_action, each at most 4096 bytes.", Remedy: VerificationOutcomeRemedy, Class: ErrVerificationInvalid}
)

// VerificationCheckpointTextLimit bounds checkpoint reason and required action.
const VerificationCheckpointTextLimit = 4096

// VerificationOutcomeMapping is the canonical outcome mapping (component-verification-service) published by the
// service, MCP schema, REST remedies, the verify role and the kit-verify skill.
const VerificationOutcomeMapping = "submit_verification.outcome accepts succeeded, feedback or operator_action_required. " +
	"Exercise attempt states (blocked, waiting, failed, timed_out, cancelled) belong to report_verification_outcome.state. " +
	"Map them as follows: every required subject succeeded with complete coverage and no unresolved operation -> succeeded; " +
	"a failed attempt that needs a code correction, a declaration defect in the context, or a finding against the approved plan or a served requirement (sent in findings and cited in coverage.sources) -> feedback naming the failure; " +
	"a blocked or waiting attempt, a timed_out or cancelled attempt that cannot be replayed, a subject not admitted before start (including a missing local binding), unavailable discovery, or an unresolved external operation -> operator_action_required " +
	"with feedback stating the reason and required_action stating the exact operator act."

const VerificationOutcomeRemedy = VerificationOutcomeMapping + " Replacement call: submit_verification with the same context_id and coverage, " +
	`outcome "operator_action_required", feedback (the reason) and required_action (the operator act); for a failed attempt use outcome "feedback".`

// Access is not a wire payload. Users require durable workspace membership;
// executions require the exact claim identity, token and current attempt.
type VerificationAccess struct {
	TaskID, WorkOrderID, WorkOrderAttemptID string
	Claim                                   core.WorkOrderClaimIdentity
	ClientToken                             string
	UserID                                  string
}

type VerificationContext struct {
	Coverage    *VerificationCoverage `json:"Coverage,omitempty"`
	ReviewScope string                `json:"ReviewScope,omitempty"`
	BaselineSHA string                `json:"BaselineSHA,omitempty"`
	Result      *VerificationResult   `json:"Result,omitempty"`

	Discovery     []json.RawMessage
	RequestDigest string

	ID, WorkspaceID, TaskID, WorkOrderID, WorkOrderAttemptID string
	RequestKey, CreatedBy                                    string
	Revisions                                                []core.VerificationRevision
	GoverningPins                                            []core.VerificationPin
	CreatedAt                                                time.Time
	SealedAt                                                 *time.Time
}
type VerificationSelection struct {
	ID, ContextID string
	Receipt       verification.SelectionReceipt
	// Contracts are the selected, exact-revision subjects supplied by trusted
	// discovery. Selection freezes them before any attempt can start.
	Subjects []VerificationSubjectContract
	// FallbackNotFrozen names why a selected fallback was not frozen; only
	// no_baseline exists (component-verification-service invariant 56).
	FallbackNotFrozen string `json:"fallback_not_frozen,omitempty"`
}
type VerificationSubjectContract struct {
	Subject  core.VerificationSubject
	Contract verification.Exercise
	// Fallback is the frozen declaration of a fallback subject. Contract is
	// its Exercise projection.
	Fallback *verification.Fallback `json:"Fallback,omitempty"`
}

// VerificationFallbackNoBaseline is the only reason a selected fallback is
// not frozen (component-verification-service invariant 56).
const VerificationFallbackNoBaseline = "no_baseline"

// verificationFallbackAdmissible applies the selection rule for a fallback
// subject (component-verification-service invariant 56): the declaration is
// frozen, the contract is its projection, the digest matches both the
// declaration and the receipt, the receipt state is selected, no receipt kit
// is eligible, and the context has a baseline.
func verificationFallbackAdmissible(s VerificationSubjectContract, receipt verification.SelectionReceipt, baselineSHA string) bool {
	if s.Fallback == nil || receipt.Fallback == nil || baselineSHA == "" {
		return false
	}
	if receipt.Fallback.State != verification.FallbackSelected || !verificationEqual(s.Contract, s.Fallback.Exercise()) {
		return false
	}
	digest := verification.FallbackDigest(*s.Fallback)
	if s.Subject.ContractDigest != digest || receipt.Fallback.Digest != digest {
		return false
	}
	for _, k := range receipt.Kits {
		if k.Eligibility == "eligible" {
			return false
		}
	}
	return true
}

type VerificationCitation struct {
	DocumentID string
	Version    int
	SectionID  string
}
type VerificationObligation struct {
	ObservationProcedure                          string
	ID, ContextID, Description, Digest, CreatedBy string
	Sources                                       []VerificationCitation
	Contract                                      verification.Exercise
	CreatedAt                                     time.Time
}
type VerificationReplayAuthorization struct {
	Original                     core.VerificationBinding  `json:"Original,omitzero"`
	Successor                    *core.VerificationBinding `json:"Successor,omitempty"`
	RequestDigest                string                    `json:"RequestDigest,omitempty"`
	Disposition                  string                    `json:"Disposition,omitempty"`
	InputDigest                  string                    `json:"InputDigest,omitempty"`
	ID, ContextID, Actor, Reason string
	At                           time.Time
}

// VerificationPermissionGrant is the body of a historical
// verification_permission_grants row. No command writes one: a live verify
// claim is the server authority. An attempt started before that change keeps
// its GrantID and GrantSnapshot readable (DEC-175(2), (4)).
type VerificationPermissionGrant struct {
	ID, ContextID, WorkspaceID, TaskID, WorkOrderID, WorkOrderAttemptID string
	Key, Actor, ContractDigest                                          string
	Subject                                                             core.VerificationSubject
	Revisions                                                           []core.VerificationRevision
	Actions                                                             []core.VerificationPermission
	CreatedAt                                                           time.Time
}

type VerificationAttempt struct {
	LocalActions []core.VerificationPermission `json:"LocalActions,omitempty"`
	// GrantID and GrantSnapshot are historical: a new attempt writes neither
	// (DEC-175(4)).
	GrantID                                                string                        `json:"GrantID,omitempty"`
	GrantSnapshot                                          *VerificationPermissionGrant  `json:"GrantSnapshot,omitempty"`
	EffectiveActions                                       []core.VerificationPermission `json:"EffectiveActions,omitempty"`
	CoverageDigest                                         string                        `json:"CoverageDigest,omitempty"`
	Recovery                                               []VerificationReplayAuthorization
	ReplayAuthorizationID                                  string
	ID, ContextID, StartKey, WorkOrderAttemptID, CreatedBy string
	Subject                                                core.VerificationSubject
	Ordinal                                                int
	State, Explanation                                     string
	EffectivePermissions                                   []verification.Permission
	SafeInputs                                             map[string]json.RawMessage
	Environment                                            core.VerificationEnvironment
	StartedAt                                              time.Time
	EndedAt                                                *time.Time
	ExitCode                                               *int
}
type VerificationOperationAuthorization struct {
	ID, RequestID, Actor, Reason, Disposition, InputDigest string
	Original                                               core.VerificationBinding  `json:"Original,omitzero"`
	Successor                                              *core.VerificationBinding `json:"Successor,omitempty"`
	At                                                     time.Time
}

type VerificationOperationObservation struct {
	ContextID          string `json:"ContextID,omitempty"`
	WorkOrderAttemptID string `json:"WorkOrderAttemptID,omitempty"`
	RunID              string `json:"RunID,omitempty"`
	// PassedOverOperations records terminal owners passed over at registration.
	PassedOverOperations []VerificationPassedOverOperation `json:"passed_over_operations,omitempty"`

	State, Actor, Source, ProviderReference string
	CapturedAt                              time.Time
}

// VerificationPassedOverOperation is another task's unresolved operation that
// a command passed over because its owning task is merged or closed. The
// operation itself stays unchanged; its external outcome remains unknown.
type VerificationPassedOverOperation struct {
	OperationID    string         `json:"operation_id"`
	OwnerTaskID    string         `json:"owner_task_id"`
	OwnerTaskState core.TaskState `json:"owner_task_state"`
	OperationState string         `json:"operation_state"`
}
type VerificationOperation struct {
	TargetResources       []string                             `json:"TargetResources,omitempty"`
	IdempotencyScope      string                               `json:"IdempotencyScope,omitempty"`
	IdempotencyValidUntil time.Time                            `json:"IdempotencyValidUntil,omitzero"`
	Original              core.VerificationBinding             `json:"Original,omitzero"`
	Successors            []core.VerificationBinding           `json:"Successors,omitempty"`
	Recovery              []VerificationOperationAuthorization `json:"Recovery,omitempty"`

	ID, ContextID, RunID, Key, SubjectKey, StepID, Target, InputDigest, RetryPolicy string
	CreatedBy                                                                       string
	CreatedAt                                                                       time.Time
	History                                                                         []VerificationOperationObservation
}
type VerificationArtifactPolicy struct {
	ArtifactID, MediaType, SanitationRecord, MaskingAttestation string
}

type VerificationEvidenceRecord struct {
	ArtifactPolicies []VerificationArtifactPolicy
	Envelope         core.VerificationEvidence
	Digest           string
}
type VerificationEvidenceLink struct{ From, To string }
type VerificationPublication struct {
	Delivery                                          *core.VerificationDelivery `json:"Delivery,omitempty"`
	ID, ContextID, TaskID, State, BodyDigest, HeadSHA string
	Generation                                        int
	PullRequestNumber                                 int
	CreatedAt                                         time.Time
}
type VerificationUploadChunk struct {
	UploadID, ContextID, RunID string
	Index                      int
	Content                    []byte
	CreatedAt, ExpiresAt       time.Time
}
type VerificationArtifactInput struct {
	UploadID, Name, ContentType, SHA256 string
	SizeBytes                           int64
	// Binary sanitation remains a capture-time attestation, not a claim that
	// server text redaction detects sensitive pixels or speech (component-verification-evidence).
	SanitationRecord, MaskingAttestation string
}
type VerificationReceipt struct {
	LaunchAuthorized   bool
	DispatchAuthorized bool

	State         string
	ID, Digest    string
	EvidenceIDs   []string
	ArtifactIDs   []string
	PublicationID string
	// NextStage and Grounds are set only for an operator checkpoint seal
	// (component-verification-service).
	NextStage string                         `json:"next_stage,omitempty"`
	Grounds   []VerificationCheckpointGround `json:"grounds,omitempty"`
}

type VerificationCommand struct {
	OperatorObservation *VerificationOperatorObservation
	Coverage            *VerificationCoverage
	Submission          *VerificationSubmission

	Access                VerificationAccess
	Kind                  string
	ContextID, RunID, Key string
	Context               *VerificationContext
	Selection             *VerificationSelection
	Obligation            *VerificationObligation
	Attempt               *VerificationAttempt
	Operation             *VerificationOperation
	Observation           *VerificationOperationObservation
	Evidence              []json.RawMessage
	Links                 []VerificationEvidenceLink
	Chunk                 *VerificationUploadChunk
	Artifacts             []VerificationArtifactInput
	Publication           *VerificationPublication
	// Authority is derived by a trusted caller, never decoded from evidence.
	Authority core.VerificationEvidenceAuthority
	// SealedCheckpoint is copied from the sealed result for the lifecycle
	// adapter (component-verification-service); it is never decoded from a request.
	SealedCheckpoint *VerificationCheckpoint
	// SealedFeedback is copied from a feedback seal; its text is the delivered
	// changes-requested feedback (component-verification-service).
	SealedFeedback *VerificationFeedbackRecord
	// Authority is bound by the backend after claim authentication; citation
	// checks run against it only after the context is authenticated as the
	// order's own (component-verification-service "Correctable refusals").
	BoundAuthority *VerificationBoundAuthority `json:"-"`
	// SubmittedHeadSHA is the locked work order's task-repository head, bound
	// by the backend adapter inside its transaction (component-verification-service). It is never
	// decoded from a request.
	SubmittedHeadSHA string
}

const (
	VerificationReconcileClaimLoss = "attempt.reconcile_claim_loss"
	VerificationFinalizeArtifact   = "artifact.finalize"
	VerificationAuthorizeRetry     = "attempt.authorize_retry"
	VerificationCreateContext      = "context.create"
	VerificationRecordSelection    = "selection.record"
	VerificationRegisterObligation = "obligation.register"
	VerificationStartAttempt       = "attempt.start"
	VerificationTerminateAttempt   = "attempt.terminate"
	VerificationPrepareOperation   = "operation.prepare"
	VerificationObserveOperation   = "operation.observe"
	VerificationReconcileOperation = "operation.reconcile"
	VerificationWriteEvidence      = "evidence.write"
	VerificationStageChunk         = "chunk.stage"
	VerificationExpireChunks       = "chunk.expire"
	VerificationCreatePublication  = "publication.create"
	VerificationSeal               = "context.seal"
)

type VerificationSnapshot struct {
	Contexts     []VerificationContext
	Selections   []VerificationSelection
	Obligations  []VerificationObligation
	Attempts     []VerificationAttempt
	Operations   []VerificationOperation
	Evidence     []VerificationEvidenceRecord
	Links        []VerificationEvidenceLink
	Publications []VerificationPublication
}
