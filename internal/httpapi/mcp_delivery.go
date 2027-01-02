package httpapi

// Claim-bound delivery routes that serve the executing session under the MCP
// credential classes (component-mcp-protocol, Claim-bound delivery endpoints).

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// submitWorkOrderReview shares the MCP admission and submission contract, so
// the REST route enforces the same claimant, workspace, and session scope.
func (s *Server) submitWorkOrderReview(w http.ResponseWriter, r *http.Request) {
	var request struct {
		SessionID              string          `json:"session_id"`
		HeadSHA                string          `json:"head_sha"`
		WorkspaceID            string          `json:"workspace_id"`
		ReviewSeats            json.RawMessage `json:"review_seats"`
		GovernancePreview      json.RawMessage `json:"governance_preview"`
		GovernanceDispositions json.RawMessage `json:"governance_dispositions"`
		FindingDispositions    json.RawMessage `json:"finding_dispositions"`
		DisputeEscalation      json.RawMessage `json:"dispute_escalation"`
		DisputeRationale       string          `json:"dispute_rationale"`
		FactoryDecisions       json.RawMessage `json:"factory_decisions"`
		SubmissionNotes        json.RawMessage `json:"submission_notes"`
	}
	if err := decodeBoundedJSON(w, r, taskRouteBodyLimit, &request); err != nil {
		writeBodyDecodeError(w, err)
		return
	}
	if request.WorkspaceID == "" {
		request.WorkspaceID = r.Header.Get("X-Workspace-ID")
	}
	args := map[string]any{"work_order_id": chi.URLParam(r, "id"), "session_id": request.SessionID, "head_sha": request.HeadSHA, "workspace_id": request.WorkspaceID}
	// A present review_seats passes unchanged to the shared submit_for_review
	// parser, which validates it after admission (feature-review-seat-minimum
	// RS-4).
	if request.ReviewSeats != nil {
		value, err := submitReviewSeatsValue(request.ReviewSeats)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		args["review_seats"] = value
	}
	if request.GovernancePreview != nil {
		value, err := submitReviewSeatsValue(request.GovernancePreview)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		args["governance_preview"] = value
	}
	if request.GovernanceDispositions != nil {
		value, err := submitReviewSeatsValue(request.GovernanceDispositions)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		args["governance_dispositions"] = value
	}
	if request.FindingDispositions != nil {
		value, err := submitReviewSeatsValue(request.FindingDispositions)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		args["finding_dispositions"] = value
	}
	if request.DisputeEscalation != nil {
		value, err := submitReviewSeatsValue(request.DisputeEscalation)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		args["dispute_escalation"] = value
	}
	if request.FactoryDecisions != nil {
		value, err := submitReviewSeatsValue(request.FactoryDecisions)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		args[factoryDecisionsField] = value
	}
	if request.DisputeRationale != "" {
		args["dispute_rationale"] = request.DisputeRationale
	}
	// A present submission_notes passes unchanged to the shared parser, which
	// refuses a non-string value and oversized or malformed notes.
	if request.SubmissionNotes != nil {
		// The raw bytes are checked before decoding, which would turn
		// invalid UTF-8 into U+FFFD and hide it from the notes check.
		if err := submissionNotesLiteralRefusal(request.SubmissionNotes); err != nil {
			writeWorkOrderToolError(w, r, invalidToolArgument(err))
			return
		}
		value, err := submitReviewSeatsValue(request.SubmissionNotes)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		args["submission_notes"] = value
	}
	result, err := s.callMCPTool(r, "submit_for_review", args)
	if err != nil {
		writeWorkOrderToolError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// submitWorkOrderVerdict shares the MCP submit_review_verdict contract so REST
// and CLI callers enforce the same claimant, workspace, session, and finding
// validation rules.
func (s *Server) submitWorkOrderVerdict(w http.ResponseWriter, r *http.Request) {
	body, err := readBoundedBody(w, r, taskRouteBodyLimit)
	if err != nil {
		writeBodyDecodeError(w, err)
		return
	}
	var request map[string]any
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	if err := decoder.Decode(&request); err != nil {
		writeBodyDecodeError(w, fmt.Errorf("invalid JSON body: %w", err))
		return
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		writeBodyDecodeError(w, errors.New("invalid JSON body: expected one JSON value"))
		return
	}
	if request == nil {
		request = map[string]any{}
	}
	request["work_order_id"] = chi.URLParam(r, "id")
	if ws, _ := request["workspace_id"].(string); ws == "" {
		if hdr := r.Header.Get("X-Workspace-ID"); hdr != "" {
			request["workspace_id"] = hdr
		}
	}
	result, err := s.callMCPTool(r, "submit_review_verdict", request)
	if err != nil {
		writeVerdictError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// submitReviewSeatsValue decodes a present REST review_seats value with
// UseNumber, so JSON null stays a present nil the shared parser refuses and
// numbers are never rounded through float64 before validation.
func submitReviewSeatsValue(raw json.RawMessage) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return value, nil
}

func (s *Server) getSubmissionTemplate(w http.ResponseWriter, r *http.Request) {
	if s.WorkOrders == nil {
		http.Error(w, "work-order service unavailable", http.StatusServiceUnavailable)
		return
	}
	// Every visibility refusal below (no binding, no membership authority or
	// credential, no claim_work) answers the
	// canonical 404 a nonexistent workspace gets, never 403
	// (req-accounts-and-membership AC-4.2; DEC-19; component-http-api).
	requested := r.URL.Query().Get("workspace_id")
	if scope, scoped := workOrderTokenScopeFromContext(r.Context()); scoped {
		// A token names its workspace, so no default workspace is resolved.
		requested = scope.Token.WorkspaceID
	}
	workspace, err := s.resolveMCPWorkspace(r.Context(), requested)
	if err != nil {
		writeWorkOrderToolError(w, r, err)
		return
	}
	ctx := store.WithWorkspace(r.Context(), workspace)
	session := r.URL.Query().Get("session_id")
	// A work-order token reads only its own live attempt's template.
	if _, err := s.admitWorkOrderTokenCall(ctx, workOrderTokenTemplateCall, map[string]any{"workspace_id": workspace, "work_order_id": chi.URLParam(r, "id"), "session_id": session}); err != nil {
		writeWorkOrderToolError(w, r, err)
		return
	}
	if s.Workspaces != nil {
		credential, ok := store.CredentialFromContext(ctx)
		if !ok || s.Memberships == nil {
			writeWorkspaceNotFound(w)
			return
		}
		allowed, authErr := s.Memberships.AuthorizeWorkspace(ctx, credential.OwnerUserID, workspace, core.CapabilityClaimWork)
		if authErr != nil {
			// An authorization-store failure is not a refusal; it answers
			// the same opaque 500 as requireWorkspaceCapability.
			writeStoreFailure(w, r, authErr)
			return
		}
		if !allowed {
			writeWorkspaceNotFound(w)
			return
		}
	}
	if _, err = s.authorizeClaimantSession(ctx, chi.URLParam(r, "id"), session); err != nil {
		writeWorkOrderToolError(w, r, err)
		return
	}
	result, err := s.WorkOrders.PullRequestTemplate(ctx, chi.URLParam(r, "id"), session)
	if err != nil {
		writeWorkOrderToolError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// verdictValidationCodes are the verdict refusals that validation checks
// build. Only these keep the 500 their cause answered before. A refusal of
// another family on the verdict route, such as a claim refusal, answers as
// writeWorkOrderToolError does (feature-refusal-next-step changes 2 and 3).
var verdictValidationCodes = map[string]bool{
	"verdict_shape": true, "verdict_stage": true, "verdict_job_missing": true, "verdict_value": true,
	"verdict_reason": true, "verdict_feedback": true, "governance_flags": true,
	"governance_pair": true, "governance_legacy": true, "governance_duplicate": true,
	"documentation_duplicate": true, "finding_severity": true, "finding_problem": true,
	"finding_fix": true, "reopen_evidence": true, "reopen_id": true,
	"blocking_finding_required": true, "approval_blocked": true, "coverage_required": true,
	"coverage_applicability": true, "coverage_summary": true, "coverage_unexpected": true,
	"coverage_blank": true, "coverage_overlap": true, "coverage_blocks_approval": true,
	"review_requirements_unpinned": true, "review_governance_unpinned": true,
	"refresh_head_missing": true, "citations_required": true, "citations_applicability": true,
	"citations_unexpected": true, "citation_unknown": true, "citation_misplaced": true,
	"citations_overlap": true, "governance_required": true, "governance_applicable": true,
	"governance_citable": true, "governance_unexpected": true, "governance_citation": true,
	"governance_superseded": true, "governance_known": true, "governance_old": true,
	"docs_unexpected": true, "docs_unresolved": true, "docs_required": true, "docs_applicable": true,
	"docs_summary": true, "docs_blank": true, "docs_overlap": true, "docs_paths_mismatch": true,
	"docs_blocks_approval": true, "review_round_settled": true, "review_head_stale": true,
	"review_verification_unavailable": true, "review_verify_head": true, "review_verify_scope": true,
}

// writeVerdictError answers a refused review verdict with the status it had
// before the verdict refusals took the shared shape. A verdict validation
// refusal whose cause was no operation refusal answered the generic 500, so
// it keeps 500 and now carries the shared body. A store failure still answers
// the generic 500. Every other error answers as writeWorkOrderToolError does
// (req-refusal-next-step AC-1.1; DEC-105(1); feature-refusal-next-step
// change 3).
func writeVerdictError(w http.ResponseWriter, r *http.Request, err error) {
	var invalid *invalidToolArgumentError
	if !errors.As(err, &invalid) && !errors.Is(err, errWorkspaceNotVisible) {
		if refusal, ok := refusalFromError(err); ok && refusal.verification == nil && verdictValidationCodes[refusal.body.Error] && !refusalCauseIsOperationRefusal(err) {
			writeRefusal(w, http.StatusInternalServerError, refusal)
			return
		}
	}
	writeWorkOrderToolError(w, r, err)
}
