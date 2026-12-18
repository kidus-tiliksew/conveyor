package store

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// VerificationRefusal names the field, rule, and remedy of a refused
// verification call so a verifier can correct it (component-verification-service
// "Correctable refusals"). It is returned only after scope authentication; an
// unknown or foreign scope keeps the generic ErrVerificationAccess. Rule text
// interpolates only identifiers and other allowed values from the caller's workspace.
type VerificationRefusal struct {
	Code   string
	Field  string
	Rule   string
	Remedy string
	// Class is the sentinel the refusal unwraps to: ErrVerificationInvalid,
	// ErrVerificationState, ErrVerificationConflict, or ErrVerificationAccess.
	Class error
	// Step is the one next step of a refusal whose remedy names several
	// actors, chosen from the state the refusing check holds. It is nil when
	// the remedy is the step and the code names its actor
	// (req-refusal-next-step AC-1.1; feature-refusal-next-step change 3).
	Step *core.RefusalStep
}

// VerificationRemedyError is the original name of the outcome remedies.
type VerificationRemedyError = VerificationRefusal

// verificationRuleLimit bounds a rule sentence (component-verification-service).
const verificationRuleLimit = 1024

func (e *VerificationRefusal) Error() string {
	s := e.Code
	if e.Field != "" {
		s += " at " + e.Field
	}
	if e.Rule != "" {
		s += ": " + e.Rule
	}
	if e.Remedy != "" {
		if e.Rule == "" {
			s += ":"
		}
		s += " " + e.Remedy
	}
	return s
}

func (e *VerificationRefusal) Unwrap() error {
	if e.Class == nil {
		return ErrVerificationInvalid
	}
	return e.Class
}

// HTTPStatus maps the refusal class to its REST status. An action-coverage
// refusal is computed after scope authentication, so it answers 409 rather
// than 404.
func (e *VerificationRefusal) HTTPStatus() int {
	if errors.Is(e.Unwrap(), ErrVerificationInvalid) {
		return http.StatusBadRequest
	}
	return http.StatusConflict
}

func verificationRefusal(class error, code, field, remedy, rule string, args ...any) error {
	if len(args) > 0 {
		rule = fmt.Sprintf(rule, args...)
	}
	if len(rule) > verificationRuleLimit {
		rule = rule[:verificationRuleLimit-3] + "..."
	}
	return &VerificationRefusal{Code: code, Field: field, Rule: rule, Remedy: remedy, Class: class}
}

// Stable refusal codes (component-verification-service "Correctable refusals").
const (
	VerificationCodeFieldRequired              = "verification_field_required"
	VerificationCodeDispositionInvalid         = "verification_coverage_disposition_invalid"
	VerificationCodeSourceDuplicate            = "verification_coverage_source_duplicate"
	VerificationCodeSubjectUnknown             = "verification_coverage_subject_unknown"
	VerificationCodeObligationIDInvalid        = "verification_obligation_id_invalid"
	VerificationCodeObligationsMismatch        = "verification_coverage_obligations_mismatch"
	VerificationCodeSubjectUnmapped            = "verification_coverage_subject_unmapped"
	VerificationCodePinUnmapped                = "verification_coverage_pin_unmapped"
	VerificationCodeCoverageChanged            = "verification_coverage_changed"
	VerificationCodeCitationUnresolved         = "verification_citation_unresolved"
	VerificationCodePlanMissing                = "verification_coverage_plan_missing"
	VerificationCodeFindingInvalid             = "verification_finding_invalid"
	VerificationCodeSubjectUnregistered        = "verification_subject_unregistered"
	VerificationCodeActionsUncovered           = "verification_actions_uncovered"
	VerificationCodeDiscoveryNotValid          = "verification_discovery_not_valid"
	VerificationCodeSelectionInvalid           = "verification_selection_invalid"
	VerificationCodeAttemptRunning             = "verification_attempt_running"
	VerificationCodeSubjectUnstarted           = "verification_subject_unstarted"
	VerificationCodeSubjectNotSucceeded        = "verification_subject_not_succeeded"
	VerificationCodeRetryAuthorizationRequired = "verification_retry_authorization_required"
	VerificationCodeOperationUnresolved        = "verification_operation_unresolved"
	VerificationCodeOperationKeyChanged        = "verification_operation_key_changed"
	VerificationCodeOperationResourcesChanged  = "verification_operation_resources_changed"
	VerificationCodeOperationHeldByAnotherTask = "verification_operation_held_by_another_task"
	VerificationCodeFeedbackTooLong            = "verification_feedback_too_long"
	VerificationCodeFeedbackUngrounded         = "verification_feedback_ungrounded"
	VerificationCodeCheckpointUngrounded       = "verification_checkpoint_ungrounded"
	VerificationCodeSubmissionConflict         = "verification_submission_conflict"
	VerificationCodeRequestShape               = "verification_request_shape"
	VerificationCodeEvidenceBindingMismatch    = "verification_evidence_binding_mismatch"
	VerificationCodeEvidenceRunUnknown         = "verification_evidence_run_unknown"
	VerificationCodeEvidenceTooLarge           = "verification_evidence_too_large"
)

const (
	VerificationCodeOperationAttemptInputMismatch      = "verification_operation_attempt_input_mismatch"
	VerificationCodeOperationIdentityMismatch          = "verification_operation_identity_mismatch"
	VerificationCodeOperationPolicyMismatch            = "verification_operation_policy_mismatch"
	VerificationCodeOperationBindingMissing            = "verification_operation_binding_missing"
	VerificationCodeOperationAuthorityChanged          = "verification_operation_authority_changed"
	VerificationCodeOperationInputsChanged             = "verification_operation_inputs_changed"
	VerificationCodeOperationAuthorityAndInputsChanged = "verification_operation_authority_and_inputs_changed"
	VerificationCodeOperationOutcomeUnresolved         = "verification_operation_outcome_unresolved"
)

// Fixed remedies. They carry no record data.
const (
	verificationRemedyList               = "Send every required list, using [] for an empty list, and a non-blank text for every required text."
	verificationRemedyCoverage           = "Rebuild coverage from get_verification_context: map every selected kit subject and registered obligation, cite every governing pin, and keep registered sources."
	verificationRemedyCitation           = "Cite approved_plan at its approved version with a section ID its content holds. Cite a statement ID or an acceptance criterion ID of the served requirement. For a design, copy section_id from the outline of the served version. A full heading of that version also resolves. Do not copy a truncated heading. Do not use a phrase from the body."
	verificationRemedySubject            = "Copy the subject, including its digest, from get_verification_context."
	verificationRemedyAttempt            = "Finish or report the latest attempt with report_verification_outcome before starting another attempt or sealing."
	verificationRemedyOutcome            = VerificationOutcomeMapping
	verificationRemedyFeedback           = "Submit feedback only with a failed latest attempt, a declaration defect in the context, or at least one finding that cites the approved plan or a served requirement and appears in coverage.sources."
	verificationRemedyConflict           = "Resubmit the original request unchanged, or read the sealed context with get_verification_context."
	verificationRemedyAction             = "Send effective_actions that fill every slot of the subject's frozen contract and no other slot. Cover each network, container_use, database, and credential action with a matching local_actions entry from operator-selected kit_permissions outside the checkout."
	verificationRemedyOperation          = "Reconcile each unresolved operation with reconcile_verification_operation, or submit operator_action_required."
	verificationRemedyOperationKey       = "Resend the operation's original key. The runner derives the key from the task, subject, step, target, and revisions; a changed key means revisions or inputs changed."
	verificationRemedyOperationResources = "The successor attempt resolved this binding to different local resources. Run it under the original resources or let the operation's key change through new revisions."
	verificationRemedyForeignOperation   = "If the holder order is claimed and its retry policy is safe_to_replay or reconciliation_required, its verifier reconciles the operation with reconcile_verification_operation as applied or not_applied. An unknown outcome stays unresolved. If its policy is operator_action_required and the order is claimed, its verifier ends the attempt and submits operator_action_required. If the order is not claimed, a person with operate_gates recovers it with conveyor order recover <order-id> --disposition applied|not_applied --reason <text>, covering every unresolved operation. The next verifier claims the order and reconciles the operation; operator_action_required requires the matching authorization. Report this attempt blocked and submit operator_action_required, then recover this order after the holder's operation is resolved."
	verificationRemedyRetry              = "The latest attempt's retry policy is operator_action_required: submit operator_action_required. The operator authorizes one retry with conveyor order recover <order-id> --disposition applied|not_applied. The next run uses that authorization and needs no flag."
	verificationRemedyShape              = "Compare the call with the tool's input schema from tools/list: send every required property, use the listed JSON types and values, and omit properties the schema does not define."
	verificationRemedyBinding            = "Copy each binding field exactly: workspace_id, task_id, work_order_id, work_order_attempt_id, context_id, revisions, and governing_pins from get_verification_context, and run_id and subject from the attempt that start_verification_attempt returned. Omit submitted_by; the service derives it from the authenticated caller."
	verificationRemedyRun                = "Send the run_id that start_verification_attempt returned for this context, not the work-order attempt ID."
)

// Evidence binding refusals (component-verification-service invariant 29).
// They keep the access class, so REST answers 409, and their rule names only
// the request field, never a submitted or expected value. They are returned
// only after the store authenticated the claim's own context.

// verificationEvidenceBindingRefusal names the first envelope field of item
// index that differs from its context or attempt.
func verificationEvidenceBindingRefusal(index int, field string) error {
	path := fmt.Sprintf("evidence[%d].%s", index, field)
	return verificationRefusal(ErrVerificationAccess, VerificationCodeEvidenceBindingMismatch, path, verificationRemedyBinding, "%s must repeat the value the verification context or attempt holds; a different value is refused so a later run cannot relabel earlier provenance.", path)
}

// VerificationSubmittedByRefusal names an evidence item whose supplied
// submitted_by differs from the authenticated caller (invariant 27). The
// caller returns it only after the request's context is proven to belong to
// the claim's order and attempt; otherwise the refusal stays generic.
func VerificationSubmittedByRefusal(index int) error {
	path := fmt.Sprintf("evidence[%d].submitted_by", index)
	return verificationRefusal(ErrVerificationAccess, VerificationCodeEvidenceBindingMismatch, path, verificationRemedyBinding, "%s, when supplied, must name the authenticated caller.", path)
}

// verificationEvidenceRunUnknownRefusal answers an evidence write whose run_id
// names no attempt of the authenticated context. An absent run and a run of
// another context get this identical answer.
func verificationEvidenceRunUnknownRefusal() error {
	return verificationRefusal(ErrVerificationAccess, VerificationCodeEvidenceRunUnknown, "run_id", verificationRemedyRun, "run_id must name an attempt of the verification context the request names.")
}

// VerificationRequestShapeRefusal is the request-shape refusal of an
// authenticated caller: field is the JSON path and rule a server sentence
// naming the violated keyword. Both are bounded to 1024 bytes
// (component-verification-service "Correctable refusals").
func VerificationRequestShapeRefusal(field, rule string) error {
	if len(field) > verificationRuleLimit {
		field = field[:verificationRuleLimit-3] + "..."
	}
	return verificationRefusal(ErrVerificationInvalid, VerificationCodeRequestShape, field, verificationRemedyShape, rule)
}

// withVerificationStep sets the one next step of the verification refusal err
// and returns err.
func withVerificationStep(err error, actor core.RefusalActor, text string) error {
	var refusal *VerificationRefusal
	if errors.As(err, &refusal) {
		refusal.Step = &core.RefusalStep{Actor: actor, Text: text}
	}
	return err
}
