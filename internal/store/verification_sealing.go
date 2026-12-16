package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

// req-verification-kits REQ-4; req-verification-evidence REQ-1; component-verification-service.

type VerificationCoverage struct {
	Sources       []VerificationCoverageSource `json:"sources"`
	ObligationIDs []string                     `json:"obligation_ids"`
	Justification string                       `json:"justification"`
}

type VerificationSubmission struct {
	Outcome        string               `json:"outcome"`
	Coverage       VerificationCoverage `json:"coverage"`
	Feedback       string               `json:"feedback,omitempty"`
	RequiredAction string               `json:"required_action,omitempty"`
	// Findings are sourced plan or requirement findings; only feedback accepts
	// them, and they execute nothing (component-verification-service).
	Findings []VerificationFinding `json:"findings,omitempty"`
}

type VerificationFinding struct {
	Source    VerificationCoverageReference `json:"source"`
	Statement string                        `json:"statement"`
}

type VerificationResult struct {
	Submission  VerificationSubmission
	Binding     core.VerificationBinding
	Disposition string
	Actor       string
	SealedAt    time.Time
	Checkpoint  *VerificationCheckpoint `json:"Checkpoint,omitempty"`
	// Feedback records a feedback seal's server-computed grounds, unstarted
	// subjects, and delivered text (component-verification-service).
	Feedback *VerificationFeedbackRecord `json:"Feedback,omitempty"`
}

// Feedback grounds (component-verification-service).
const (
	VerificationFeedbackAttemptFailed     = "attempt_failed"
	VerificationFeedbackDeclarationDefect = "declaration_defect"
	VerificationFeedbackPlanFinding       = "plan_finding"
)

type VerificationFeedbackGround struct {
	Kind       string                         `json:"kind"`
	Subject    *core.VerificationSubject      `json:"subject,omitempty"`
	AttemptID  string                         `json:"attempt_id,omitempty"`
	Repository string                         `json:"repository,omitempty"`
	Path       string                         `json:"path,omitempty"`
	Message    string                         `json:"message,omitempty"`
	Source     *VerificationCoverageReference `json:"source,omitempty"`
}

type VerificationFeedbackRecord struct {
	Grounds         []VerificationFeedbackGround `json:"grounds"`
	MissingSubjects []core.VerificationSubject   `json:"missing_subjects"`
	// Text is the changes-requested feedback delivered to the implement order.
	Text string `json:"text"`
}

// VerificationFeedbackDeliveryLimit bounds the delivered feedback text.
const VerificationFeedbackDeliveryLimit = 8 * 1024

// component-verification-service: server-computed grounds
// for an operator checkpoint. Only admission_refused carries an unverified cause.
const (
	VerificationGroundAttemptBlocked       = "attempt_blocked"
	VerificationGroundAttemptWaiting       = "attempt_waiting"
	VerificationGroundAttemptTimedOut      = "attempt_timed_out"
	VerificationGroundAttemptCancelled     = "attempt_cancelled"
	VerificationGroundAdmissionRefused     = "admission_refused"
	VerificationGroundOperationUnresolved  = "operation_unresolved"
	VerificationGroundDiscoveryUnavailable = "discovery_unavailable"
)

type VerificationCheckpointGround struct {
	Kind           string                    `json:"kind"`
	Subject        core.VerificationSubject  `json:"subject"`
	AttemptID      string                    `json:"attempt_id,omitempty"`
	Ordinal        int                       `json:"ordinal,omitempty"`
	Explanation    string                    `json:"explanation,omitempty"`
	EvidenceIDs    []string                  `json:"evidence_ids,omitempty"`
	Permissions    []verification.Permission `json:"permissions,omitempty"`
	OperationIDs   []string                  `json:"operation_ids,omitempty"`
	ServerVerified bool                      `json:"server_verified"`
}

type VerificationCheckpointSubject struct {
	Subject   core.VerificationSubject `json:"subject"`
	AttemptID string                   `json:"attempt_id,omitempty"`
	State     string                   `json:"state"`
}

type VerificationCheckpoint struct {
	Reason          string                          `json:"reason"`
	RequiredAction  string                          `json:"required_action"`
	Grounds         []VerificationCheckpointGround  `json:"grounds"`
	Subjects        []VerificationCheckpointSubject `json:"subjects"`
	MissingSubjects []core.VerificationSubject      `json:"missing_subjects"`
	OperationIDs    []string                        `json:"operation_ids"`
	EvidenceIDs     []string                        `json:"evidence_ids"`
	SessionID       string                          `json:"session_id"`
	Summary         string                          `json:"summary"`
	// AttemptGrounds lists, in ground order, the attempt IDs of the
	// attempt_* grounds: the latest attempt of each subject that stopped the
	// verification. Historical reads link exactly these attempts instead of
	// reclassifying superseded ones (component-verification-service; rendered by
	// component-web-task-surfaces).
	AttemptGrounds string `json:"attempt_grounds"`
	// HeadSHA is the submitted task-repository revision; WorkOrderAttemptID is
	// the releasing claim attempt (component-verification-service).
	HeadSHA            string `json:"head_sha"`
	WorkOrderAttemptID string `json:"work_order_attempt_id"`
	// Claim retains the exact releasing claim so an identical submission can be
	// authenticated after release (component-verification-service). Reads never return its hash.
	Claim VerificationRetainedClaim `json:"retained_claim"`
}

type VerificationRetainedClaim struct {
	WorkerID           string `json:"worker_id"`
	ClaimantID         string `json:"claimant_id"`
	SessionID          string `json:"session_id"`
	WorkOrderAttemptID string `json:"work_order_attempt_id"`
	ClientTokenHash    string `json:"client_token_hash,omitempty"`
}

// ValidateVerificationSeal reuses the attempt evaluator inside the backend's
// lifecycle transaction; no caller-supplied success callback is authoritative.
// Discovery and selection validity gate succeeded only; a failed discovery can
// still seal feedback or an operator checkpoint (component-verification-service v6).
func ValidateVerificationSeal(c VerificationCommand, rows []VerificationRow, now time.Time, actor string) (*VerificationResult, error) {
	if c.Submission == nil {
		return nil, ErrVerificationInvalid
	}
	if err := ValidateVerificationOutcome(*c.Submission); err != nil {
		return nil, err
	}
	s := *c.Submission
	snapshot, err := VerificationSnapshotFromRows(rows, c.ContextID)
	if err != nil {
		return nil, err
	}
	binding, err := verificationBinding(c, rows)
	if err != nil {
		return nil, err
	}
	if err := ValidateVerificationCoverage(s.Coverage, snapshot); err != nil {
		return nil, err
	}
	vc := snapshot.Contexts[0]
	if len(snapshot.Attempts) > 0 && (vc.Coverage == nil || !verificationEqual(*vc.Coverage, s.Coverage)) {
		return nil, verificationRefusal(ErrVerificationState, VerificationCodeCoverageChanged, "coverage", verificationRemedyCoverage, "once an attempt exists, the submitted coverage must equal the coverage registered by start_verification_attempt.")
	}
	if len(vc.Discovery) != len(vc.Revisions) || len(snapshot.Selections) != 1 {
		return nil, ErrVerificationState
	}
	selection := snapshot.Selections[0]
	type discovered struct{ repository, state string }
	failedDiscovery := []discovered{}
	seen := map[string]bool{}
	for _, raw := range vc.Discovery {
		var d struct {
			Repository string `json:"repository"`
			SHA        string `json:"revision"`
			State      string `json:"state"`
		}
		if json.Unmarshal(raw, &d) != nil || seen[d.Repository] {
			return nil, ErrVerificationState
		}
		found := false
		for _, revision := range vc.Revisions {
			if revision.Repository == d.Repository && revision.SHA == d.SHA {
				found = true
			}
		}
		if !found {
			return nil, ErrVerificationState
		}
		seen[d.Repository] = true
		if d.State != "no_manifest" && d.State != "present" {
			failedDiscovery = append(failedDiscovery, discovered{d.Repository, d.State})
		}
	}
	invalidKits := []string{}
	for _, kit := range selection.Receipt.Kits {
		if kit.Eligibility == "invalid" {
			invalidKits = append(invalidKits, kit.KitID)
		}
	}
	// Declaration defects return to implement; other discovery failures ground
	// an operator checkpoint.
	declaration := []VerificationFeedbackGround{}
	unavailable := []VerificationCheckpointGround{}
	for _, d := range failedDiscovery {
		copied := []verification.Diagnostic{}
		for _, diagnostic := range selection.Receipt.Diagnostics {
			if strings.HasPrefix(diagnostic.Path, "discovery."+d.repository+".") && diagnostic.Path != "discovery."+d.repository+".truncated" {
				copied = append(copied, diagnostic)
			}
		}
		if d.state == "malformed" && len(copied) > 0 {
			for _, diagnostic := range copied {
				declaration = append(declaration, VerificationFeedbackGround{Kind: VerificationFeedbackDeclarationDefect, Repository: d.repository, Path: diagnostic.Path, Message: diagnostic.Message})
			}
			continue
		}
		unavailable = append(unavailable, VerificationCheckpointGround{Kind: VerificationGroundDiscoveryUnavailable, Explanation: "repository " + d.repository + ": discovery " + d.state, ServerVerified: true})
	}
	for _, kit := range selection.Receipt.Kits {
		if kit.Eligibility != "invalid" {
			continue
		}
		for _, reason := range kit.Reasons {
			declaration = append(declaration, VerificationFeedbackGround{Kind: VerificationFeedbackDeclarationDefect, Path: reason.Path, Message: "kit " + kit.KitID + ": " + verificationReasonText(reason)})
		}
	}
	if s.Outcome == "succeeded" {
		if len(failedDiscovery) > 0 {
			d := failedDiscovery[0]
			return nil, verificationRefusal(ErrVerificationState, VerificationCodeDiscoveryNotValid, "outcome", verificationRemedyOutcome, "succeeded needs present or no_manifest discovery; repository %s has discovery %s. Submit feedback for a declaration defect or operator_action_required for unavailable discovery.", d.repository, d.state)
		}
		if len(invalidKits) > 0 || len(selection.Receipt.Diagnostics) > 0 {
			return nil, verificationRefusal(ErrVerificationState, VerificationCodeSelectionInvalid, "outcome", verificationRemedyOutcome, "succeeded needs a selection without diagnostics or invalid kits; invalid kits [%s], %d selection diagnostics. An invalid kit is never passed.", strings.Join(invalidKits, ", "), len(selection.Receipt.Diagnostics))
		}
	}
	if len(s.Coverage.ObligationIDs) != len(snapshot.Obligations) {
		return nil, ErrVerificationState
	}
	subjects := []core.VerificationSubject{}
	for _, subject := range selection.Subjects {
		subjects = append(subjects, subject.Subject)
	}
	for _, o := range snapshot.Obligations {
		subjects = append(subjects, core.VerificationSubject{Kind: "ordinary", ObligationID: o.ID, ContractDigest: o.Digest})
	}
	checkpoint := s.Outcome == "operator_action_required"
	record := &VerificationCheckpoint{Reason: s.Feedback, RequiredAction: s.RequiredAction, Grounds: []VerificationCheckpointGround{}, Subjects: []VerificationCheckpointSubject{}, MissingSubjects: []core.VerificationSubject{}, OperationIDs: []string{}, EvidenceIDs: []string{}, SessionID: c.Access.Claim.SessionID, WorkOrderAttemptID: c.Access.WorkOrderAttemptID}
	if checkpoint {
		// component-verification-service: the checkpoint retains the task repository's submitted head
		// from the locked order. Scope revisions are sorted by repository name,
		// so an additional repository can precede the task's own revision.
		for _, revision := range vc.Revisions {
			if c.SubmittedHeadSHA != "" && revision.SHA == c.SubmittedHeadSHA {
				record.HeadSHA = revision.SHA
			}
		}
		if record.HeadSHA == "" {
			return nil, ErrVerificationState
		}
		record.Grounds = append(record.Grounds, unavailable...)
	}
	record.Claim = VerificationRetainedClaim{WorkerID: c.Access.Claim.WorkerID, ClaimantID: c.Access.Claim.ClaimantID, SessionID: c.Access.Claim.SessionID, WorkOrderAttemptID: c.Access.WorkOrderAttemptID, ClientTokenHash: verificationHash([]byte(c.Access.ClientToken))}
	feedback := &VerificationFeedbackRecord{Grounds: []VerificationFeedbackGround{}, MissingSubjects: []core.VerificationSubject{}}
	blocked := len(record.Grounds) > 0
	for _, subject := range subjects {
		var latest *VerificationAttempt
		for i := range snapshot.Attempts {
			a := &snapshot.Attempts[i]
			if a.Subject == subject && (latest == nil || a.Ordinal > latest.Ordinal) {
				latest = a
			}
		}
		if latest != nil && latest.EndedAt == nil {
			return nil, verificationRefusal(ErrVerificationState, VerificationCodeAttemptRunning, "context_id", verificationRemedyAttempt, "the latest attempt %s of %s is still %s.", latest.ID, verificationSubjectName(subject), latest.State)
		}
		if latest == nil {
			switch s.Outcome {
			case "succeeded":
				return nil, verificationRefusal(ErrVerificationState, VerificationCodeSubjectUnstarted, "outcome", verificationRemedyOutcome, "%s has no attempt; run it, or submit operator_action_required when it cannot be admitted.", verificationSubjectName(subject))
			case "feedback":
				// component-verification-service: a finding executes nothing; an
				// unstarted subject is recorded as missing, never as executed.
				feedback.MissingSubjects = append(feedback.MissingSubjects, subject)
				continue
			}
			// component-verification-service invariant 40: an unstarted
			// subject is recorded as missing evidence, never as an executed
			// attempt. No server record proves why it did not start, so its
			// ground is the verifier-reported admission refusal (DEC-175(2)).
			ground := VerificationCheckpointGround{Kind: VerificationGroundAdmissionRefused, Subject: subject, Explanation: "verifier-reported admission refusal before start"}
			if contract, err := verificationContract(rows, vc.ID, subject); err == nil {
				ground.Permissions = contract.Permissions
			}
			record.Grounds = append(record.Grounds, ground)
			record.MissingSubjects = append(record.MissingSubjects, subject)
			blocked = true
			continue
		}
		record.Subjects = append(record.Subjects, VerificationCheckpointSubject{Subject: subject, AttemptID: latest.ID, State: latest.State})
		switch latest.State {
		case "succeeded":
			if err := ValidateVerificationSuccess(snapshot, latest.ID, latest.ExitCode); err != nil {
				return nil, err
			}
		case "failed":
			subject := subject
			feedback.Grounds = append(feedback.Grounds, VerificationFeedbackGround{Kind: VerificationFeedbackAttemptFailed, Subject: &subject, AttemptID: latest.ID})
			if s.Outcome == "succeeded" {
				return nil, verificationRefusal(ErrVerificationState, VerificationCodeSubjectNotSucceeded, "outcome", verificationRemedyOutcome, "the latest attempt %s of %s failed; submit feedback naming the failure.", latest.ID, verificationSubjectName(subject))
			}
		case "blocked", "waiting", "cancelled", "timed_out":
			if s.Outcome == "succeeded" {
				return nil, verificationRefusal(ErrVerificationState, VerificationCodeSubjectNotSucceeded, "outcome", verificationRemedyOutcome, "the latest attempt %s of %s ended %s; submit operator_action_required.", latest.ID, verificationSubjectName(subject), latest.State)
			}
			blocked = true
			record.Grounds = append(record.Grounds, VerificationCheckpointGround{Kind: "attempt_" + latest.State, Subject: subject, AttemptID: latest.ID, Ordinal: latest.Ordinal, Explanation: latest.Explanation, EvidenceIDs: verificationAttemptEvidence(snapshot, latest.ID), ServerVerified: true})
		default:
			return nil, ErrVerificationState
		}
	}
	unresolved := []string{}
	for _, row := range rows {
		if row.Table == "verification_operations" && row.TaskID == c.Access.TaskID && !verificationOperationResolved(row.State) {
			unresolved = append(unresolved, row.ID)
			op := verificationDecode[VerificationOperation](row)
			record.OperationIDs = append(record.OperationIDs, row.ID)
			record.Grounds = append(record.Grounds, VerificationCheckpointGround{Kind: VerificationGroundOperationUnresolved, Subject: verificationOperationSubject(snapshot, op), AttemptID: op.RunID, Explanation: row.State, OperationIDs: []string{row.ID}, ServerVerified: true})
		}
	}
	if len(unresolved) > 0 && s.Outcome != "operator_action_required" {
		return nil, verificationRefusal(ErrVerificationState, VerificationCodeOperationUnresolved, "outcome", verificationRemedyOperation, "operations [%s] of this task are unresolved.", strings.Join(unresolved, ", "))
	}
	feedback.Grounds = append(feedback.Grounds, declaration...)
	for _, f := range s.Findings {
		source := f.Source
		feedback.Grounds = append(feedback.Grounds, VerificationFeedbackGround{Kind: VerificationFeedbackPlanFinding, Source: &source, Message: f.Statement})
	}
	switch s.Outcome {
	case "succeeded":
	case "feedback":
		if strings.TrimSpace(s.Feedback) == "" {
			return nil, verificationRefusal(ErrVerificationInvalid, VerificationCodeFieldRequired, "feedback", verificationRemedyFeedback, "feedback is required with outcome feedback.")
		}
		if len(feedback.Grounds) == 0 {
			return nil, verificationRefusal(ErrVerificationState, VerificationCodeFeedbackUngrounded, "outcome", verificationRemedyFeedback, "this context has no failed latest attempt, no declaration defect, and the submission carries no finding.")
		}
	case "operator_action_required":
		if !blocked && len(unresolved) == 0 {
			return nil, verificationRefusal(ErrVerificationState, VerificationCodeCheckpointUngrounded, "outcome", verificationRemedyOutcome, "no checkpoint ground exists: no blocked, waiting, timed_out, or cancelled latest attempt, no unstarted subject, no unresolved operation, and no unavailable discovery.")
		}
	default:
		return nil, ErrVerificationInvalid
	}
	disposition := "selected_kits"
	if len(selection.Subjects) == 0 {
		disposition = "no_selected_kits"
	}
	for _, subject := range selection.Subjects {
		if subject.Subject.Kind == "fallback" {
			disposition = verificationFallbackDisposition(snapshot, subject.Subject)
		}
	}
	if len(failedDiscovery) > 0 {
		disposition = "discovery_failed"
	}
	result := &VerificationResult{Submission: s, Binding: binding, Disposition: disposition, Actor: actor, SealedAt: now}
	if checkpoint {
		for _, e := range snapshot.Evidence {
			record.EvidenceIDs = append(record.EvidenceIDs, e.Envelope.ID)
		}
		record.Summary = verificationCheckpointSummary(record.Grounds)
		record.AttemptGrounds = verificationCheckpointAttemptGrounds(record.Grounds)
		result.Checkpoint = record
	}
	if s.Outcome == "feedback" {
		feedback.Text = verificationFeedbackText(s, feedback.Grounds)
		result.Feedback = feedback
	}
	return result, nil
}

// verificationReasonText renders a selection reason with its manifest path.
func verificationReasonText(r verification.SelectionReason) string {
	text := r.Code
	if r.Message != "" {
		text = r.Message
	}
	if r.Path != "" {
		text = r.Path + ": " + text
	}
	return text
}

// verificationFeedbackText is the changes-requested feedback delivered to the
// implement order: the submitted feedback, then one line per finding, then
// one line per declaration diagnostic, bounded with a truncation marker
// (component-verification-service).
func verificationFeedbackText(s VerificationSubmission, grounds []VerificationFeedbackGround) string {
	lines := []string{s.Feedback}
	for _, f := range s.Findings {
		lines = append(lines, fmt.Sprintf("%s v%d %s: %s", f.Source.DocumentID, f.Source.Version, f.Source.SectionID, f.Statement))
	}
	for _, g := range grounds {
		if g.Kind != VerificationFeedbackDeclarationDefect {
			continue
		}
		line := "declaration defect"
		if g.Repository != "" {
			line += " in " + g.Repository
		}
		lines = append(lines, line+": "+g.Message+" ("+g.Path+")")
	}
	text := strings.Join(lines, "\n")
	const marker = "\n[feedback truncated]"
	if len(text) > VerificationFeedbackDeliveryLimit {
		cut := VerificationFeedbackDeliveryLimit - len(marker)
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut] + marker
	}
	return text
}

// ValidateVerificationOutcome publishes the stage outcome vocabulary
// (component-verification-service). It runs
// after scope authentication and before any staged write.
func ValidateVerificationOutcome(s VerificationSubmission) error {
	switch s.Outcome {
	case "succeeded":
		return nil
	case "feedback":
		if len(s.Feedback) > VerificationCheckpointTextLimit {
			return verificationRefusal(ErrVerificationInvalid, VerificationCodeFeedbackTooLong, "feedback", verificationRemedyFeedback, "feedback is at most %d bytes; put details in findings.", VerificationCheckpointTextLimit)
		}
		return nil
	case "operator_action_required":
		if strings.TrimSpace(s.Feedback) == "" || strings.TrimSpace(s.RequiredAction) == "" || len(s.Feedback) > VerificationCheckpointTextLimit || len(s.RequiredAction) > VerificationCheckpointTextLimit {
			return ErrVerificationCheckpointIncomplete
		}
		return nil
	}
	return ErrVerificationOutcomeUnsupported
}

func verificationAttemptEvidence(snapshot VerificationSnapshot, runID string) []string {
	ids := []string{}
	for _, e := range snapshot.Evidence {
		if e.Envelope.RunID == runID {
			ids = append(ids, e.Envelope.ID)
		}
	}
	return ids
}

func verificationOperationSubject(snapshot VerificationSnapshot, op VerificationOperation) core.VerificationSubject {
	for _, a := range snapshot.Attempts {
		if a.ID == op.RunID {
			return a.Subject
		}
	}
	return core.VerificationSubject{}
}

// verificationFallbackDisposition is fallback_skipped when the fallback's
// latest attempt succeeded with a recorded skip reason, and fallback otherwise
// (component-verification-service invariant 58).
func verificationFallbackDisposition(snapshot VerificationSnapshot, subject core.VerificationSubject) string {
	var latest *VerificationAttempt
	for i := range snapshot.Attempts {
		a := &snapshot.Attempts[i]
		if a.Subject == subject && (latest == nil || a.Ordinal > latest.Ordinal) {
			latest = a
		}
	}
	if latest == nil || latest.State != "succeeded" {
		return "fallback"
	}
	for _, record := range snapshot.Evidence {
		e := record.Envelope
		if e.RunID != latest.ID || e.Type != "state_observation" {
			continue
		}
		var p core.StateObservationPayload
		if json.Unmarshal(e.Payload, &p) != nil || p.Target != core.FallbackResultTarget || p.Method != core.FallbackResultMethod {
			continue
		}
		if result, err := core.ParseFallbackResult(p.Value); err == nil && result.SkipReason != nil {
			return "fallback_skipped"
		}
	}
	return "fallback"
}

func verificationCheckpointSummary(grounds []VerificationCheckpointGround) string {
	parts := []string{}
	for _, g := range grounds {
		name := g.Subject.Kind + ":" + g.Subject.ObligationID
		switch g.Subject.Kind {
		case "kit":
			name = verificationSubjectDisplay(g.Subject)
		case "fallback":
			name = "fallback"
		}
		part := g.Kind + " " + name
		switch {
		case g.Kind == VerificationGroundOperationUnresolved:
			part += " (operations " + strings.Join(g.OperationIDs, ",") + ")"
		case g.AttemptID != "":
			part += " (attempt " + g.AttemptID + ")"
		default:
			part += " (no attempt ran; evidence missing)"
		}
		if len(g.Permissions) > 0 {
			part += " requires " + strings.Join(verificationPermissionNames(g.Permissions), ",")
		}
		if len(g.EvidenceIDs) > 0 {
			part += fmt.Sprintf(" [%d evidence]", len(g.EvidenceIDs))
		}
		if !g.ServerVerified {
			part += " [verifier-reported]"
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, "; ")
}

func verificationCheckpointAttemptGrounds(grounds []VerificationCheckpointGround) string {
	ids := []string{}
	for _, g := range grounds {
		if strings.HasPrefix(g.Kind, "attempt_") && g.AttemptID != "" {
			ids = append(ids, g.AttemptID)
		}
	}
	return strings.Join(ids, ",")
}

// verificationPermissionNames renders declared permissions as kind:binding
// with an optional path, the form a contract slot takes (component-verification-runner).
func verificationPermissionNames(permissions []verification.Permission) []string {
	names := []string{}
	for _, p := range permissions {
		name := p.Kind
		if p.TargetBinding != "" {
			name += ":" + p.TargetBinding
		}
		if p.Path != "" {
			name += " " + p.Path
		}
		names = append(names, name)
	}
	return names
}

// VerificationSealedCommand supplies the sanitized immutable submission to the
// lifecycle adapter, so feedback cannot bypass the evidence redaction boundary.
func VerificationSealedCommand(c VerificationCommand, mutation VerificationMutation) VerificationCommand {
	for _, row := range mutation.Rows {
		if row.Table == "verification_contexts" && row.ID == c.ContextID {
			vc := verificationDecode[VerificationContext](row)
			if vc.Result != nil {
				c.Submission = &vc.Result.Submission
				c.SealedCheckpoint = vc.Result.Checkpoint
				c.SealedFeedback = vc.Result.Feedback
			}
		}
	}
	return c
}

// VerifyVerificationCheckpointReplay authenticates a seal from the exact claim
// retained by a checkpoint release (component-verification-service). The
// ordinary claim check runs against that retained identity in observing mode,
// so token, actor, head and stage rules are unchanged. The sealed-context
// branch of PrepareVerificationMutation then returns the original receipt for
// an identical submission and refuses a changed one without writing.
func VerifyVerificationCheckpointReplay(ctx context.Context, a VerificationAccess, task core.Task, o core.WorkOrder, rows []VerificationRow, contextID string, now time.Time) error {
	if a.UserID != "" || o.Stage != core.StageVerify || o.Checkpoint == nil || o.Checkpoint.Verification == nil || o.Checkpoint.Verification.ContextID != contextID || o.State != core.WorkOrderQueued || o.SessionID != "" || o.LastAttemptID == "" || o.LastAttemptID != a.WorkOrderAttemptID {
		return ErrVerificationAccess
	}
	r, ok := verificationFind(rows, "verification_contexts", contextID)
	if !ok || r.TaskID != a.TaskID {
		return ErrVerificationAccess
	}
	vc := verificationDecode[VerificationContext](r)
	if vc.Result == nil || vc.Result.Checkpoint == nil || vc.WorkOrderID != o.ID || vc.WorkOrderAttemptID != a.WorkOrderAttemptID {
		return ErrVerificationAccess
	}
	retained := vc.Result.Checkpoint.Claim
	if retained.ClientTokenHash == "" || retained.WorkOrderAttemptID != o.LastAttemptID {
		return ErrVerificationAccess
	}
	view := o
	view.State, view.AttemptID, view.SessionID = core.WorkOrderCompleted, retained.WorkOrderAttemptID, retained.SessionID
	view.WorkerID, view.ClaimantID, view.ClientTokenHash = retained.WorkerID, retained.ClaimantID, retained.ClientTokenHash
	return VerifyVerificationClaim(ctx, a, task, view, false, now)
}
