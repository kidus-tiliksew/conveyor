package workorder

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

type VerificationScopeRevision struct {
	Repository string `json:"repository"`
	SHA        string `json:"sha"`
}
type VerificationPrepareRequest struct {
	RequestKey          string                      `json:"request_key"`
	AdditionalRevisions []VerificationScopeRevision `json:"additional_revisions,omitempty"`
}
type VerificationContextRequest struct {
	ContextID string `json:"context_id"`
}
type VerificationSource struct {
	DocumentID string `json:"document_id"`
	Version    int    `json:"version"`
	SectionID  string `json:"section_id"`
}
type VerificationLink struct {
	From string `json:"from"`
	To   string `json:"to"`
}
type VerificationObligationRequest struct {
	ObservationProcedure string                `json:"observation_procedure,omitempty"`
	ContextID            string                `json:"context_id"`
	ObligationID         string                `json:"obligation_id"`
	Description          string                `json:"description"`
	Sources              []VerificationSource  `json:"sources"`
	Contract             verification.Exercise `json:"contract"`
}
type VerificationStartRequest struct {
	LocalActions         []core.VerificationPermission `json:"local_actions,omitempty"`
	EffectiveActions     []core.VerificationPermission `json:"effective_actions"`
	Coverage             store.VerificationCoverage    `json:"coverage"`
	ContextID            string                        `json:"context_id"`
	StartKey             string                        `json:"start_key"`
	Subject              core.VerificationSubject      `json:"subject"`
	Environment          core.VerificationEnvironment  `json:"environment"`
	EffectivePermissions []verification.Permission     `json:"effective_permissions"`
	SafeInputs           map[string]json.RawMessage    `json:"safe_inputs"`
}
type VerificationOutcomeRequest struct {
	ContextID   string `json:"context_id"`
	RunID       string `json:"run_id"`
	State       string `json:"state"`
	Explanation string `json:"explanation"`
	ExitCode    *int   `json:"exit_code,omitempty"`
}
type VerificationEvidenceRequest struct {
	ContextID     string             `json:"context_id"`
	RunID         string             `json:"run_id"`
	SubmissionKey string             `json:"submission_key"`
	Evidence      []json.RawMessage  `json:"evidence"`
	Links         []VerificationLink `json:"links,omitempty"`
}
type VerificationArtifactFinalize struct {
	Name               string `json:"name"`
	ContentType        string `json:"content_type"`
	SizeBytes          int64  `json:"size_bytes"`
	SHA256             string `json:"sha256"`
	SanitationRecord   string `json:"sanitation_record,omitempty"`
	MaskingAttestation string `json:"masking_attestation,omitempty"`
}
type VerificationArtifactRequest struct {
	ContextID string                        `json:"context_id"`
	RunID     string                        `json:"run_id"`
	UploadID  string                        `json:"upload_id"`
	Index     *int                          `json:"index,omitempty"`
	Content   []byte                        `json:"content,omitempty"`
	Finalize  *VerificationArtifactFinalize `json:"finalize,omitempty"`
}
type VerificationReadRequest struct {
	ContextID  string `json:"context_id"`
	EvidenceID string `json:"evidence_id"`
	ArtifactID string `json:"artifact_id,omitempty"`
	Offset     int    `json:"offset,omitempty"`
}

type VerificationOperationRequest struct {
	IdempotencyScope      string    `json:"idempotency_scope,omitempty"`
	IdempotencyValidUntil time.Time `json:"idempotency_valid_until,omitempty"`
	ContextID             string    `json:"context_id"`
	RunID                 string    `json:"run_id"`
	Action                string    `json:"action"`
	OperationID           string    `json:"operation_id,omitempty"`
	Key                   string    `json:"key,omitempty"`
	StepID                string    `json:"step_id,omitempty"`
	Target                string    `json:"target,omitempty"`
	InputDigest           string    `json:"input_digest,omitempty"`
	Source                string    `json:"source,omitempty"`
	CapturedAt            time.Time `json:"captured_at,omitempty"`
	ProviderReference     string    `json:"provider_reference,omitempty"`
}

type VerificationReconcileRequest struct {
	ContextID         string    `json:"context_id"`
	OperationID       string    `json:"operation_id"`
	Outcome           string    `json:"outcome"`
	Source            string    `json:"source"`
	CapturedAt        time.Time `json:"captured_at"`
	ProviderReference string    `json:"provider_reference,omitempty"`
}

type VerificationSubmitRequest struct {
	ContextID      string                     `json:"context_id"`
	Outcome        string                     `json:"outcome"`
	Coverage       store.VerificationCoverage `json:"coverage"`
	Feedback       string                     `json:"feedback,omitempty"`
	RequiredAction string                     `json:"required_action,omitempty"`
	// Findings are sourced plan or requirement findings for outcome feedback
	// (component-verification-service).
	Findings []store.VerificationFinding `json:"findings,omitempty"`
}

// VerificationRequestType is the shared wire contract for REST, MCP and worker
// compatibility handlers. Authority and store commands are never wire payloads.
func VerificationRequestType(operation string) any {
	switch operation {
	case "prepare_verification_operation":
		return &VerificationOperationRequest{}
	case "reconcile_verification_operation":
		return &VerificationReconcileRequest{}
	case "submit_verification":
		return &VerificationSubmitRequest{}
	case "prepare_verification":
		return &VerificationPrepareRequest{}
	case "get_verification_context", "get_verification_publication":
		return &VerificationContextRequest{}
	case "register_verification_obligation":
		return &VerificationObligationRequest{}
	case "start_verification_attempt":
		return &VerificationStartRequest{}
	case "report_verification_outcome":
		return &VerificationOutcomeRequest{}
	case "submit_verification_evidence":
		return &VerificationEvidenceRequest{}
	case "upload_verification_artifact":
		return &VerificationArtifactRequest{}
	case "read_verification_evidence":
		return &VerificationReadRequest{}
	case "get_evidence_schemas":
		return &struct{}{}
	}
	return nil
}

func (s *Service) verificationAccess(ctx context.Context, id, session, token string, write bool) (store.VerificationStore, store.VerificationAccess, core.WorkOrder, error) {
	backend, ok := s.Store.(store.VerificationStore)
	if !ok {
		return nil, store.VerificationAccess{}, core.WorkOrder{}, fmt.Errorf("verification store unavailable")
	}
	refuse := func() (store.VerificationStore, store.VerificationAccess, core.WorkOrder, error) {
		return nil, store.VerificationAccess{}, core.WorkOrder{}, store.ErrVerificationAccess
	}
	ws, ok := store.WorkspaceFromContext(ctx)
	if !ok {
		return refuse()
	}
	o, err := s.Store.GetWorkOrder(ctx, id)
	if err != nil {
		return refuse()
	}
	task, err := s.Store.GetTask(ctx, o.TaskID)
	if err != nil || task.Workspace != ws {
		return refuse()
	}
	a := store.VerificationAccess{TaskID: task.ID, WorkOrderID: o.ID, WorkOrderAttemptID: o.AttemptID, ClientToken: token, Claim: core.WorkOrderClaimIdentity{ClaimantID: o.ClaimantID, SessionID: session}}
	actor := store.ActorFromContext(ctx)
	if !write && session == "" && actor.Role == core.ActorUser {
		a.UserID = strings.TrimPrefix(actor.ID, "user:")
		membership, ok := s.Store.(store.MembershipStore)
		if !ok {
			return refuse()
		}
		if store.AuthorizeVerificationUserRead(ctx, membership, a) != nil {
			return refuse()
		}
	} else if store.VerifyVerificationClaim(ctx, a, task, o, write, time.Now().UTC()) != nil {
		// The shared check matches the caller to the stored attribution, so a
		// person never uses a Companion connection's claim and a connection
		// uses only its own.
		return refuse()
	}
	return backend, a, o, nil
}

// CompanionVerificationStageAllows reports whether a Companion connection's
// claim at stage may run operation. The four reads need a verify or review
// claim, and every other verification tool needs a verify claim.
func CompanionVerificationStageAllows(operation string, stage core.Stage) bool {
	switch operation {
	case "get_verification_context", "get_verification_publication", "read_verification_evidence", "get_evidence_schemas":
		return stage == core.StageVerify || stage == core.StageReview
	}
	return VerificationRequestType(operation) != nil && stage == core.StageVerify
}

// verificationCheckpointReplayAccess names the exact claim retained by a
// checkpoint release (component-verification-service). The immutable claim
// event supplies its identity; the store authenticates token, actor and head.
func (s *Service) verificationCheckpointReplayAccess(ctx context.Context, id, session, token string) (store.VerificationStore, store.VerificationAccess, core.WorkOrder, error) {
	refuse := func() (store.VerificationStore, store.VerificationAccess, core.WorkOrder, error) {
		return nil, store.VerificationAccess{}, core.WorkOrder{}, store.ErrVerificationAccess
	}
	backend, ok := s.Store.(store.VerificationStore)
	ws, wsOK := store.WorkspaceFromContext(ctx)
	// A Companion connection's claim ends at its release: it never replays a
	// retained checkpoint.
	if !ok || !wsOK || session == "" || token == "" || store.ActorFromContext(ctx).Role == core.ActorCompanion {
		return refuse()
	}
	o, err := s.Store.GetWorkOrder(ctx, id)
	if err != nil || o.Stage != core.StageVerify || o.State != core.WorkOrderQueued || o.SessionID != "" || o.LastAttemptID == "" || o.Checkpoint == nil || o.Checkpoint.Verification == nil {
		return refuse()
	}
	task, err := s.Store.GetTask(ctx, o.TaskID)
	if err != nil || task.Workspace != ws {
		return refuse()
	}
	events, err := s.Store.ListCompactEvents(ctx, o.TaskID)
	if err != nil {
		return refuse()
	}
	for i := len(events) - 1; i >= 0; i-- {
		var claimed core.WorkOrder
		if events[i].Kind != "work_order.claimed" || events[i].JobID != o.JobID || json.Unmarshal(events[i].Payload, &claimed) != nil || claimed.ID != o.ID || claimed.AttemptID != o.LastAttemptID || claimed.SessionID != session {
			continue
		}
		// A person never replays a Companion connection's claim.
		if claimed.CompanionID != "" || o.CompanionID != "" {
			return refuse()
		}
		a := store.VerificationAccess{TaskID: task.ID, WorkOrderID: o.ID, WorkOrderAttemptID: o.LastAttemptID, ClientToken: token, Claim: core.WorkOrderClaimIdentity{ClaimantID: claimed.ClaimantID, SessionID: session}}
		return backend, a, o, nil
	}
	return refuse()
}

// Verification runs no repository code and makes no acceptance decision (component-verification-service).
func (s *Service) Verification(ctx context.Context, id, session, token, operation string, raw []byte) (any, error) {
	request := VerificationRequestType(operation)
	if request == nil {
		return nil, store.ErrVerificationInvalid
	}
	if len(raw) > 8<<20 {
		return nil, store.ErrVerificationInvalid
	}
	write := operation != "get_verification_context" && operation != "get_verification_publication" && operation != "read_verification_evidence"
	var backend store.VerificationStore
	var a store.VerificationAccess
	var o core.WorkOrder
	var err error
	// A Companion connection reaches every tool, the schema list included,
	// only through its own live claim.
	companion := store.ActorFromContext(ctx).Role == core.ActorCompanion
	// authenticated is set only when VerifyVerificationClaim or a member read
	// succeeded; the retained-checkpoint replay authenticates its token later
	// in the store.
	authenticated := false
	if operation != "get_evidence_schemas" || companion {
		backend, a, o, err = s.verificationAccess(ctx, id, session, token, write && operation != "submit_verification" && operation != "get_evidence_schemas")
		authenticated = err == nil
		if err != nil && operation == "submit_verification" && !companion {
			backend, a, o, err = s.verificationCheckpointReplayAccess(ctx, id, session, token)
		}
		if err != nil {
			return nil, err
		}
		// The claim check admits a submission as a read, so that a person can
		// retry one. A Companion connection runs every act that is not a read
		// only on a verify order, and reads only on a verify or review order.
		if companion && !CompanionVerificationStageAllows(operation, o.Stage) {
			return nil, store.ErrVerificationAccess
		}
	}
	if err := core.ValidateVerificationWire(raw, reflect.TypeOf(request)); err != nil {
		return nil, s.verificationShapeRefusal(ctx, authenticated && s.verificationShapeContext(ctx, backend, a, operation, write, raw), token, err, verificationRuleJSON)
	}
	if err := core.DecodeVerificationRequest(raw, request); err != nil {
		return nil, s.verificationShapeRefusal(ctx, authenticated && s.verificationShapeContext(ctx, backend, a, operation, write, raw), token, err, verificationRuleDecode)
	}
	if operation == "get_evidence_schemas" {
		return core.VerificationEvidenceSchemas(), nil
	}
	command := store.VerificationCommand{Access: a}
	switch r := request.(type) {
	case *VerificationOperationRequest:
		command.ContextID, command.RunID, command.Key = r.ContextID, r.RunID, r.Key
		command.Operation = &store.VerificationOperation{ID: r.OperationID, StepID: r.StepID, Target: r.Target, InputDigest: r.InputDigest, IdempotencyScope: r.IdempotencyScope, IdempotencyValidUntil: r.IdempotencyValidUntil}
		switch r.Action {
		case "prepare":
			command.Kind = store.VerificationPrepareOperation
		case "dispatching", "completed":
			command.Kind = store.VerificationObserveOperation
			command.Observation = &store.VerificationOperationObservation{State: r.Action, Source: r.Source, CapturedAt: r.CapturedAt, ProviderReference: r.ProviderReference}
		default:
			return nil, store.ErrVerificationInvalid
		}
	case *VerificationReconcileRequest:
		command.Kind, command.ContextID = store.VerificationReconcileOperation, r.ContextID
		command.Operation = &store.VerificationOperation{ID: r.OperationID}
		command.Observation = &store.VerificationOperationObservation{State: r.Outcome, Source: r.Source, CapturedAt: r.CapturedAt, ProviderReference: r.ProviderReference}
	case *VerificationSubmitRequest:
		command.Kind, command.ContextID = store.VerificationSeal, r.ContextID
		command.Submission = &store.VerificationSubmission{Outcome: r.Outcome, Coverage: r.Coverage, Feedback: r.Feedback, RequiredAction: r.RequiredAction, Findings: r.Findings}
		// component-verification-service: the store validates the outcome after it
		// authenticates the claim and the context, before any staged write.

	case *VerificationPrepareRequest:
		return s.prepareVerification(ctx, backend, a, o, *r)
	case *VerificationContextRequest:
		snapshot, err := backend.ReadVerification(ctx, a, r.ContextID)
		if err != nil {
			return nil, err
		}
		if operation == "get_verification_publication" {
			return snapshot.Publications, nil
		}
		return snapshot, nil
	case *VerificationObligationRequest:
		command.Kind, command.ContextID = store.VerificationRegisterObligation, r.ContextID
		command.Obligation = &store.VerificationObligation{ID: r.ObligationID, Description: r.Description, Contract: r.Contract, ObservationProcedure: r.ObservationProcedure}
		for _, source := range r.Sources {
			command.Obligation.Sources = append(command.Obligation.Sources, store.VerificationCitation{DocumentID: source.DocumentID, Version: source.Version, SectionID: source.SectionID})
		}
	case *VerificationStartRequest:
		command.Coverage = &r.Coverage
		command.Kind, command.ContextID, command.Key = store.VerificationStartAttempt, r.ContextID, r.StartKey
		if !validVerificationSubject(r.Subject) {
			if !s.verificationShapeContext(ctx, backend, a, operation, write, raw) {
				return nil, store.ErrVerificationInvalid
			}
			return nil, store.VerificationRequestShapeRefusal("subject", verificationRuleSubject)
		}
		command.Attempt = &store.VerificationAttempt{LocalActions: r.LocalActions, EffectiveActions: r.EffectiveActions, Subject: r.Subject, Environment: r.Environment, SafeInputs: r.SafeInputs, EffectivePermissions: r.EffectivePermissions}
	case *VerificationOutcomeRequest:
		command.Kind, command.ContextID, command.RunID = store.VerificationTerminateAttempt, r.ContextID, r.RunID
		command.Attempt = &store.VerificationAttempt{State: r.State, Explanation: r.Explanation, ExitCode: r.ExitCode}

	case *VerificationEvidenceRequest:
		command.Kind, command.ContextID, command.RunID, command.Key = store.VerificationWriteEvidence, r.ContextID, r.RunID, r.SubmissionKey
		for index, item := range r.Evidence {
			var fields map[string]json.RawMessage
			if err := core.DecodeVerificationRequest(item, &fields); err != nil {
				return nil, store.ErrVerificationInvalid
			}
			actor := store.ActorFromContext(ctx).ID
			if supplied, ok := fields["submitted_by"]; ok {
				var name string
				if json.Unmarshal(supplied, &name) != nil || name != "" && name != actor {
					// component-verification-service invariants 9 and 27: the field
					// is named only once the request's context is proven to be the
					// claim's own; any other context keeps the generic refusal.
					if authenticated && s.verificationShapeContext(ctx, backend, a, operation, write, raw) {
						return nil, store.VerificationSubmittedByRefusal(index)
					}
					return nil, store.ErrVerificationAccess
				}
			}
			fields["submitted_by"] = core.JSONPayload(actor)
			fields["received_at"] = core.JSONPayload(time.Now().UTC().Format(time.RFC3339Nano))
			encoded, err := json.Marshal(fields)
			if err != nil {
				return nil, store.ErrVerificationInvalid
			}
			command.Evidence = append(command.Evidence, encoded)
		}
		for _, link := range r.Links {
			command.Links = append(command.Links, store.VerificationEvidenceLink{From: link.From, To: link.To})
		}
	case *VerificationArtifactRequest:
		command.ContextID, command.RunID = r.ContextID, r.RunID
		if r.Finalize != nil {
			if r.Index != nil || len(r.Content) != 0 {
				return nil, store.ErrVerificationInvalid
			}
			command.Kind, command.Key, command.Artifacts = store.VerificationFinalizeArtifact, r.UploadID, []store.VerificationArtifactInput{{UploadID: r.UploadID, Name: r.Finalize.Name, ContentType: r.Finalize.ContentType, SizeBytes: r.Finalize.SizeBytes, SHA256: r.Finalize.SHA256, SanitationRecord: r.Finalize.SanitationRecord, MaskingAttestation: r.Finalize.MaskingAttestation}}
		} else {
			if r.Index == nil {
				return nil, store.ErrVerificationInvalid
			}
			command.Kind = store.VerificationStageChunk
			command.Chunk = &store.VerificationUploadChunk{UploadID: r.UploadID, Index: *r.Index, Content: r.Content}
		}
	case *VerificationReadRequest:
		snapshot, err := backend.ReadVerification(ctx, a, r.ContextID)
		if err != nil {
			return nil, err
		}
		for _, e := range snapshot.Evidence {
			if e.Envelope.ID == r.EvidenceID {
				if r.ArtifactID == "" {
					return e, nil
				}
				artifact, data, err := backend.ReadVerificationArtifact(ctx, a, r.EvidenceID, r.ArtifactID)
				if err != nil {
					return nil, err
				}
				if r.Offset < 0 || r.Offset > len(data) {
					return nil, store.ErrVerificationInvalid
				}
				end := min(len(data), r.Offset+(512<<10))
				return struct {
					Artifact   core.Artifact `json:"artifact"`
					Content    []byte        `json:"content"`
					NextOffset int           `json:"next_offset"`
					Complete   bool          `json:"complete"`
				}{artifact, data[r.Offset:end], end, end == len(data)}, nil
			}
		}
		return nil, store.ErrVerificationAccess
	}
	if command.Kind == store.VerificationSeal {
		// A seal that asks for a disposition opens
		// verification_disposition (component-operator-notifications
		// invariant 13). A replayed seal appends nothing and opens nothing.
		watched, done := s.watchTasks(ctx, a.TaskID)
		result, err := backend.ApplyVerification(watched, command)
		done(err)
		if err == nil && command.Submission.Outcome == "succeeded" && s.Dispatcher != nil {
			// The seal can rebind an approval to a clean rebase, and then no
			// review verdict follows to publish the policy status and merge
			// (req-review-gates-evidence AC-4.4; req-risk-based-review AC-8.9).
			s.Dispatcher.MergeVerifiedRefresh(ctx, a.TaskID)
		}
		return result, err
	}
	return backend.ApplyVerification(ctx, command)
}

func (s *Service) prepareVerification(ctx context.Context, b store.VerificationStore, a store.VerificationAccess, o core.WorkOrder, r VerificationPrepareRequest) (any, error) {
	if r.RequestKey == "" {
		return nil, verificationPrepareInputRefusal("verification_request_key",
			"The verification request has no request_key.", "Supply a nonblank request_key.")
	}
	scopeBytes, _ := json.Marshal(r)
	scopeHash := fmt.Sprintf("%x", sha256.Sum256(scopeBytes))
	if snapshot, err := b.ReadVerification(ctx, a, "request:"+r.RequestKey); err == nil {
		if snapshot.Contexts[0].WorkOrderAttemptID != a.WorkOrderAttemptID || snapshot.Contexts[0].RequestDigest != scopeHash {
			return nil, verificationRetryConflict()
		}
		return snapshot, nil
	} else if !errors.Is(err, store.ErrVerificationAccess) {
		return nil, err
	}
	task, err := s.Store.GetTask(ctx, o.TaskID)
	if err != nil {
		return nil, store.ErrVerificationAccess
	}
	cfg, err := s.config(ctx)
	if err != nil {
		return nil, err
	}
	pins := []core.VerificationPin{}
	for _, p := range o.ServedRequirementSnapshot {
		pins = append(pins, core.VerificationPin{Kind: "requirement", DocumentID: p.ID, Version: p.Version})
	}
	if o.GovernanceSnapshot != nil {
		for _, p := range o.GovernanceSnapshot.Designs {
			pins = append(pins, core.VerificationPin{Kind: "system_design", DocumentID: p.ID, Version: p.Version})
		}
	}
	apps := s.GitHubApps
	if apps == nil {
		apps = github.DefaultAppClient
	}
	scope := append([]VerificationScopeRevision{{Repository: task.Repo, SHA: o.HeadSHA}}, r.AdditionalRevisions...)
	if len(scope) > 100 {
		return nil, verificationPrepareInputRefusal("verification_revision_limit",
			"The verification request names more than 100 revisions, counting the task head.",
			"Send at most 99 additional revisions.")
	}
	sort.Slice(scope, func(i, j int) bool { return scope[i].Repository < scope[j].Repository })
	selectionPins := make([]verification.Pin, len(pins))
	for i, p := range pins {
		selectionPins[i] = verification.Pin{Kind: p.Kind, DocumentID: p.DocumentID, Version: p.Version}
	}
	criteria := verificationCriteria(o.ServedRequirementSnapshot)
	selection := store.VerificationSelection{Receipt: verification.SelectionReceipt{SchemaVersion: 1, ContextPins: selectionPins, Stage: "verify", ManifestRevision: o.HeadSHA, SourceRevision: o.HeadSHA, Kits: []verification.KitReceipt{}, Diagnostics: []verification.Diagnostic{}}, Subjects: []store.VerificationSubjectContract{}}
	vc := store.VerificationContext{ReviewScope: o.ReviewScope, BaselineSHA: o.BaselineSHA, RequestDigest: scopeHash, GoverningPins: pins, Discovery: []json.RawMessage{}}
	seenRepos, seenKits := map[string]bool{}, map[string]string{}
	// Only the task repository's fallback can freeze, and only when no
	// receipt of the context holds an eligible kit
	// (component-verification-service invariant 56).
	var taskReceipt verification.SelectionReceipt
	var taskManifest *verification.Manifest
	taskDiscovery, anyEligible := "", false
	for _, source := range scope {
		repo, ok := cfg.Repo(source.Repository)
		if !ok || seenRepos[source.Repository] {
			return nil, store.ErrVerificationInvalid
		}
		seenRepos[source.Repository] = true
		d := apps.DiscoverVerification(ctx, s.WorkspaceGitHubApps, task.Workspace, repo.GitHub, source.SHA)
		manifest := d.Manifest
		if d.State == "no_manifest" {
			manifest = &verification.Manifest{SchemaVersion: 1, Kits: []verification.Kit{}}
		}
		receipt := verification.Evaluate(manifest, verification.SelectionContext{Pins: selectionPins, Criteria: criteria, Stage: "verify", ManifestRevision: source.SHA, SourceRevision: source.SHA}, d.Trees)
		kitDefectsOnly := verificationKitDefectsOnly(d, receipt)
		if d.State != "present" && d.State != "no_manifest" {
			summary := "discovery." + source.Repository
			if kitDefectsOnly {
				// The runner needs to tell this state from a manifest that
				// failed as a whole. A path is a value, so older readers
				// still decode the receipt, and they still refuse to run.
				summary = "kit_entries." + source.Repository
			}
			receipt.Diagnostics = append(receipt.Diagnostics, verification.Diagnostic{Path: summary, Message: d.State})
			if d.State == "malformed" && d.Manifest != nil {
				receipt.Diagnostics = append(receipt.Diagnostics, verificationDeclarationDiagnostics(source.Repository, d.Manifest)...)
			}
		}
		if source.Repository == task.Repo {
			taskReceipt, taskManifest, taskDiscovery = receipt, d.Manifest, d.State
		}
		for _, selected := range receipt.Kits {
			anyEligible = anyEligible || selected.Eligibility == "eligible"
			// A subject names its kit without a repository, so one ID in two
			// repositories is ambiguous. Copies inside one manifest are
			// already invalid and freeze nothing, and an entry without an ID
			// names no kit.
			if owner, seen := seenKits[selected.KitID]; seen && owner != source.Repository {
				return nil, fmt.Errorf("%w: duplicate scoped kit identity", store.ErrVerificationInvalid)
			}
			if selected.KitID != "" {
				seenKits[selected.KitID] = source.Repository
			}
			if selected.Eligibility == "eligible" && (d.State == "present" || kitDefectsOnly) {
				for _, kit := range d.Manifest.Kits {
					if kit.ID == selected.KitID {
						for _, exercise := range kit.Exercises {
							stageMatch := false
							for _, stage := range exercise.Stages {
								if stage == "verify" {
									stageMatch = true
								}
							}
							if !stageMatch {
								continue
							}
							selection.Subjects = append(selection.Subjects, store.VerificationSubjectContract{Subject: core.VerificationSubject{Kind: "kit", KitID: kit.ID, KitVersion: kit.Version, ContentDigest: selected.Digest, ExerciseID: exercise.ID}, Contract: exercise})
						}
					}
				}
			}
		}
		selection.Receipt.Kits = append(selection.Receipt.Kits, receipt.Kits...)
		for _, pin := range receipt.ContextCriteria {
			if !slices.Contains(selection.Receipt.ContextCriteria, pin) {
				selection.Receipt.ContextCriteria = append(selection.Receipt.ContextCriteria, pin)
			}
		}
		selection.Receipt.Diagnostics = append(selection.Receipt.Diagnostics, receipt.Diagnostics...)
		discovery, _ := json.Marshal(struct {
			Repository string `json:"repository"`
			github.VerificationDiscovery
		}{source.Repository, d})
		vc.Discovery = append(vc.Discovery, discovery)
		vc.Revisions = append(vc.Revisions, core.VerificationRevision{Repository: source.Repository, RemoteIdentity: repo.URL, SHA: source.SHA})
	}
	subject, fallbackReceipt, notFrozen := verificationFallback(taskReceipt, taskManifest, taskDiscovery, anyEligible, o.BaselineSHA)
	selection.Receipt.Fallback = fallbackReceipt
	selection.FallbackNotFrozen = notFrozen
	if subject != nil {
		selection.Subjects = append(selection.Subjects, *subject)
	}
	result, err := b.ApplyVerification(ctx, store.VerificationCommand{Access: a, Kind: store.VerificationCreateContext, Key: r.RequestKey, Context: &vc, Selection: &selection})
	if errors.Is(err, store.ErrVerificationConflict) {
		snapshot, readErr := b.ReadVerification(ctx, a, "request:"+r.RequestKey)
		if readErr != nil {
			return nil, readErr
		}
		if snapshot.Contexts[0].RequestDigest != scopeHash {
			return nil, verificationRetryConflict()
		}
		return snapshot, nil
	}
	if err != nil {
		return nil, err
	}
	return b.ReadVerification(ctx, a, result.ID)
}

// verificationCriteria lists the acceptance criteria that the order's frozen
// requirement versions hold. It reads no live document, so a later confirmation
// cannot change a frozen selection. An entry that an older snapshot stored
// without a usable identity is left out, because no kit can pin it.
func verificationCriteria(served []core.ServedRequirementContext) []verification.Pin {
	pins, seen := []verification.Pin{}, map[verification.Pin]bool{}
	for _, requirement := range served {
		for _, statement := range requirement.Statements {
			for _, criterion := range statement.AcceptanceCriteria {
				pin := verification.Pin{Kind: verification.PinAcceptanceCriterion, DocumentID: requirement.ID, Version: requirement.Version, AcceptanceCriterionID: criterion.ID}
				if !verification.ValidCriterionID(criterion.ID) || seen[pin] {
					continue
				}
				seen[pin] = true
				pins = append(pins, pin)
			}
		}
	}
	return pins
}

// verificationKitDefectsOnly reports whether a malformed discovery is explained
// in full by problems inside single kit entries, so that the other kits can
// still freeze. It asks for that proof instead of trusting that no manifest
// diagnostic exists, because a broken fallback leaves none either. The receipt
// is the one that Evaluate returned, before any discovery diagnostic joins it.
func verificationKitDefectsOnly(d github.VerificationDiscovery, receipt verification.SelectionReceipt) bool {
	if d.State != "malformed" || d.Manifest == nil || len(d.Manifest.Diagnostics) > 0 || len(receipt.Diagnostics) > 0 {
		return false
	}
	if d.Manifest.Fallback != nil && len(d.Manifest.Fallback.Diagnostics) > 0 || receipt.Fallback != nil && receipt.Fallback.State == verification.FallbackInvalid {
		return false
	}
	defects := false
	for _, kit := range d.Manifest.Kits {
		defects = defects || len(kit.Diagnostics) > 0
	}
	return defects && receipt.OnlyInvalidEntries()
}

// verificationFallback decides the task repository's fallback for one
// preparation (component-verification-service invariant 56). It returns no
// receipt field when the repository declares none, so the aggregated receipt
// keeps its bytes (AC-11.8). A selected fallback becomes standby when any
// receipt of the context holds an eligible kit. It freezes only when discovery
// is present, the state is selected, and the context has a baseline; a
// selected fallback without a baseline returns the no_baseline reason.
func verificationFallback(receipt verification.SelectionReceipt, manifest *verification.Manifest, discoveryState string, anyEligible bool, baselineSHA string) (*store.VerificationSubjectContract, *verification.FallbackReceipt, string) {
	if receipt.Fallback == nil {
		return nil, nil, ""
	}
	fr := *receipt.Fallback
	fr.Reasons = append([]verification.SelectionReason{}, fr.Reasons...)
	if fr.State == verification.FallbackSelected && anyEligible {
		fr.State = verification.FallbackStandby
	}
	if fr.State != verification.FallbackSelected || discoveryState != "present" || manifest == nil || manifest.Fallback == nil {
		return nil, &fr, ""
	}
	if baselineSHA == "" {
		return nil, &fr, store.VerificationFallbackNoBaseline
	}
	declaration := *manifest.Fallback
	declaration.Diagnostics = nil
	return &store.VerificationSubjectContract{
		Subject:  core.VerificationSubject{Kind: "fallback", ContractDigest: fr.Digest},
		Contract: declaration.Exercise(),
		Fallback: &declaration,
	}, &fr, ""
}

// Request-shape rule sentences (component-verification-service "Correctable
// refusals"). They are server constants and quote no caller value.
const (
	verificationRuleJSON     = "the request must be one JSON object with unique property names and no trailing value."
	verificationRuleDecode   = "the request does not decode into the tool's input type; check number ranges and base64 content."
	verificationRuleWithheld = "an object at this path carries a property the tool's input schema does not define; its name is withheld because it holds characters other than letters, digits, '_' and '-'."
	verificationRuleSubject  = "subject must be a kit subject with kit_id, kit_version, exercise_id and a 64-character content_digest, an ordinary subject with obligation_id and a 64-character contract_digest, or a fallback subject with only a 64-character contract_digest, with no field of another kind."
)

// verificationPropertyName admits an unknown property's name into a refusal
// field; any other name is withheld.
var verificationPropertyName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// verificationShapeContext reports whether request-shape detail may be
// returned for the context the request names. A tool without a context_id
// field needs only the authenticated claim or member read. Otherwise the
// caller's own ReadVerification must return that context, and a claim write
// also needs the claim's order and work-order attempt, as the store requires
// before a mutation. A missing, non-string, unknown, or foreign context keeps
// the generic refusal, so an unknown context stays indistinguishable from a
// foreign one (component-verification-service "Correctable refusals").
func (s *Service) verificationShapeContext(ctx context.Context, backend store.VerificationStore, a store.VerificationAccess, operation string, write bool, raw []byte) bool {
	if !verificationNamesContext(operation) {
		return true
	}
	var fields map[string]json.RawMessage
	if backend == nil || json.Unmarshal(raw, &fields) != nil {
		return false
	}
	var id string
	if json.Unmarshal(fields["context_id"], &id) != nil || id == "" {
		return false
	}
	snapshot, err := backend.ReadVerification(ctx, a, id)
	if err != nil || len(snapshot.Contexts) != 1 || snapshot.Contexts[0].TaskID != a.TaskID {
		return false
	}
	vc := snapshot.Contexts[0]
	return !write || vc.WorkOrderID == a.WorkOrderID && vc.WorkOrderAttemptID == a.WorkOrderAttemptID
}

// verificationNamesContext reports whether the tool's request type carries a
// context_id field.
func verificationNamesContext(operation string) bool {
	t := reflect.TypeOf(VerificationRequestType(operation)).Elem()
	for i := 0; i < t.NumField(); i++ {
		if strings.Split(t.Field(i).Tag.Get("json"), ",")[0] == "context_id" {
			return true
		}
	}
	return false
}

// verificationShapeRefusal turns a structural or decoding failure into the
// verification_request_shape refusal for an authenticated caller. Everyone
// else keeps the generic invalid refusal. The field and rule pass the
// configured redaction policy and the caller's own client token; without a
// redactor the refusal stays generic (component-verification-service).
func (s *Service) verificationShapeRefusal(ctx context.Context, authenticated bool, token string, err error, rule string) error {
	if !authenticated {
		return store.ErrVerificationInvalid
	}
	field := "request"
	var shape *core.VerificationSchemaError
	if errors.As(err, &shape) {
		rule = shape.Rule()
		if shape.Path != "" {
			field = shape.Path
		}
		if shape.Keyword == "additionalProperties" {
			if verificationPropertyName.MatchString(shape.Property) {
				field = shape.Property
				if shape.Path != "" {
					field = shape.Path + "." + shape.Property
				}
			} else {
				rule = verificationRuleWithheld
			}
		}
	}
	redactor, rerr := redact.WithSecrets(ctx, s.RedactionSecrets, []string{token})
	if rerr != nil {
		return store.ErrVerificationInvalid
	}
	field, _ = redactor.Redact(field)
	rule, _ = redactor.Redact(rule)
	return store.VerificationRequestShapeRefusal(field, rule)
}

func validVerificationSubject(s core.VerificationSubject) bool {
	if s.Kind == "ordinary" {
		return s.ObligationID != "" && len(s.ContractDigest) == 64 && s.KitID == "" && s.KitVersion == "" && s.ContentDigest == "" && s.ExerciseID == ""
	}
	if s.Kind == "fallback" {
		return len(s.ContractDigest) == 64 && s.ObligationID == "" && s.KitID == "" && s.KitVersion == "" && s.ContentDigest == "" && s.ExerciseID == ""
	}
	return s.Kind == "kit" && s.KitID != "" && s.KitVersion != "" && len(s.ContentDigest) == 64 && s.ExerciseID != "" && s.ObligationID == "" && s.ContractDigest == ""
}

// ValidateVerificationSuccess evaluates only evidence from the frozen subject
// and attempt. The sealing task also calls this evaluator inside its transaction
// (component-verification-service; req-verification-kits REQ-4).
func ValidateVerificationSuccess(snapshot store.VerificationSnapshot, runID string, exit *int) error {
	return store.ValidateVerificationSuccess(snapshot, runID, exit)
}

// Bounds for copied declaration diagnostics (component-verification-service).
const (
	verificationDeclarationDiagnosticLimit = 100
	verificationDeclarationMessageLimit    = 512
)

var verificationDiagnosticIndex = regexp.MustCompile(`^manifest\.kits\[(\d+)\](?:\.exercises\[(\d+)\])?`)

// verificationDeclarationDiagnostics copies a malformed manifest's parser
// diagnostics with repository, manifest path, kit, exercise, and field path, so
// a verifier can report what is wrong and where (component-verification-service;
// req-verification-kits AC-1.3).
func verificationDeclarationDiagnostics(repository string, m *verification.Manifest) []verification.Diagnostic {
	all := append([]verification.Diagnostic{}, m.Diagnostics...)
	for _, kit := range m.Kits {
		all = append(all, kit.Diagnostics...)
	}
	if m.Fallback != nil {
		all = append(all, m.Fallback.Diagnostics...)
	}
	out := []verification.Diagnostic{}
	seen := map[verification.Diagnostic]bool{}
	for _, d := range all {
		if seen[d] {
			continue
		}
		seen[d] = true
		if len(out) == verificationDeclarationDiagnosticLimit {
			omitted := 0
			for _, rest := range all {
				if !seen[rest] {
					omitted++
					seen[rest] = true
				}
			}
			out = append(out, verification.Diagnostic{Path: "discovery." + repository + ".truncated", Message: strconv.Itoa(omitted+1) + " further diagnostics omitted"})
			break
		}
		identity := ""
		if match := verificationDiagnosticIndex.FindStringSubmatch(d.Path); match != nil {
			if k, err := strconv.Atoi(match[1]); err == nil && k < len(m.Kits) && m.Kits[k].ID != "" {
				identity = "kit " + m.Kits[k].ID
				if match[2] != "" {
					if e, err := strconv.Atoi(match[2]); err == nil && e < len(m.Kits[k].Exercises) && m.Kits[k].Exercises[e].ID != "" {
						identity += ", exercise " + m.Kits[k].Exercises[e].ID
					}
				}
				identity += ": "
			}
		}
		message := ".conveyor/kits/manifest.yaml: " + identity + d.Message
		if len(message) > verificationDeclarationMessageLimit {
			cut := verificationDeclarationMessageLimit - 3
			for cut > 0 && !utf8.RuneStart(message[cut]) {
				cut--
			}
			message = message[:cut] + "..."
		}
		out = append(out, verification.Diagnostic{Path: "discovery." + repository + "." + d.Path, Message: message})
	}
	return out
}

// verificationRetryConflict refuses a prepare request whose key names an
// earlier request of the caller's own order with another scope. The check runs
// after the claim is authenticated, so the refusal shows nothing beyond the
// caller's own order (req-refusal-next-step AC-1.1, AC-1.6;
// component-verification-service).
func verificationRetryConflict() error {
	return core.RefuseInput(store.ErrVerificationConflict, "verification_retry_conflict",
		"This request key already names a verification request with another scope.",
		"Conveyor did not accept this verification request.", "Check the existing attempt before you retry.")
}

// verificationPrepareInputRefusal refuses a prepare request whose own input
// the caller corrects. The check runs after the claim is authenticated, so
// the refusal shows nothing beyond the caller's own request. It keeps
// ErrVerificationInvalid as its cause, so the request still answers 400
// (req-refusal-next-step AC-1.1, AC-1.3, AC-1.6; component-verification-service).
func verificationPrepareInputRefusal(code, message, step string) error {
	return core.RefuseInput(store.ErrVerificationInvalid, code, message,
		"Conveyor did not accept this verification request.", step)
}
