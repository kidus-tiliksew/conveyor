package httpapi

import (
	"context"
	"errors"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/companions"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// Companion connections on /mcp. A Companion connection token is verified on
// every request and becomes the typed Companion actor. It never becomes a
// person's credential, never reads its owner's workspace binding, and reaches
// only the tools of mcpCompanionToolPolicy whose capability its live
// connection holds, in its own workspace.

// mcpCompanionAccess is one row of the Companion tool set. The zero value
// is not a row: a tool whose row is missing or zero is refused.
type mcpCompanionAccess string

const (
	// mcpCompanionNever marks a tool that no Companion connection may call.
	mcpCompanionNever mcpCompanionAccess = "never"
	mcpCompanionForum mcpCompanionAccess = mcpCompanionAccess(core.CapabilityForumParticipate)
	mcpCompanionClaim mcpCompanionAccess = mcpCompanionAccess(core.CapabilityClaimWork)
	// mcpCompanionInterview opens the interview tools.
	mcpCompanionInterview mcpCompanionAccess = mcpCompanionAccess(core.CapabilityRunInterviews)
	// mcpCompanionScopedRead opens an active document or decision read on one
	// of two routes, and the call's arguments choose the route: interview_id
	// needs run_interviews, and the work_order_id and session_id of the
	// connection's own live claim need claim_work.
	mcpCompanionScopedRead mcpCompanionAccess = "scoped_read"
	// mcpCompanionVerification opens a verification tool to the connection's
	// own live verify or review claim, with claim_work.
	mcpCompanionVerification mcpCompanionAccess = "verification"
)

// mcpCompanionToolPolicy is the Companion tool set, with every other listed
// tool marked never. request_changes opens no tool.
var mcpCompanionToolPolicy = map[string]mcpCompanionAccess{
	"get_verification_context":         mcpCompanionVerification,
	"prepare_verification_operation":   mcpCompanionVerification,
	"reconcile_verification_operation": mcpCompanionVerification,
	"submit_verification":              mcpCompanionVerification,
	"prepare_verification":             mcpCompanionVerification,
	"register_verification_obligation": mcpCompanionVerification,
	"start_verification_attempt":       mcpCompanionVerification,
	"report_verification_outcome":      mcpCompanionVerification,
	"get_evidence_schemas":             mcpCompanionVerification,
	"submit_verification_evidence":     mcpCompanionVerification,
	"upload_verification_artifact":     mcpCompanionVerification,
	"read_verification_evidence":       mcpCompanionVerification,
	"get_verification_publication":     mcpCompanionVerification,

	"get_decision":          mcpCompanionScopedRead,
	"list_environments":     mcpCompanionNever,
	"list_feedback_reports": mcpCompanionNever,
	"list_crates":           mcpCompanionNever,
	"get_crate":             mcpCompanionNever,
	"get_lineage":           mcpCompanionNever,
	"list_decisions":        mcpCompanionScopedRead,
	"list_document_events":  mcpCompanionNever,
	"get_document":          mcpCompanionScopedRead,
	"search_documents":      mcpCompanionScopedRead,
	"list_documents":        mcpCompanionScopedRead,
	"get_task_context":      mcpCompanionNever,
	"list_task_events":      mcpCompanionNever,
	"get_task":              mcpCompanionNever,
	"get_task_status":       mcpCompanionNever,
	"list_operator_inbox":   mcpCompanionNever,
	"get_board":             mcpCompanionNever,
	"list_tasks":            mcpCompanionNever,
	"list_repositories":     mcpCompanionNever,
	"list_workspaces":       mcpCompanionNever,
	"create_task":           mcpCompanionNever,
	"add_task_dependency":   mcpCompanionNever,
	"set_assignee":          mcpCompanionNever,
	"attach_task_branch":    mcpCompanionNever,
	"edit_task":             mcpCompanionNever,
	"attach_task_plan":      mcpCompanionNever,
	"list_work_orders":      mcpCompanionNever,

	"claim_work_order":           mcpCompanionClaim,
	"renew_work_order":           mcpCompanionClaim,
	"release_work_order":         mcpCompanionClaim,
	"request_plan_revision":      mcpCompanionClaim,
	"get_work_order":             mcpCompanionClaim,
	"read_artifact":              mcpCompanionClaim,
	"read_review_material":       mcpCompanionClaim,
	"refresh_work_order_context": mcpCompanionClaim,
	"report_progress":            mcpCompanionClaim,
	"report_usage":               mcpCompanionClaim,
	"upload_transcript":          mcpCompanionClaim,
	"submit_plan":                mcpCompanionClaim,
	"submit_for_review":          mcpCompanionClaim,
	"await_review":               mcpCompanionClaim,
	"submit_review_verdict":      mcpCompanionClaim,
	"submit_risk_rating":         mcpCompanionClaim,
	// A claim tool, as upload_transcript is.
	uploadImplementerEvidenceTool: mcpCompanionClaim,

	"submit_review_summary": mcpCompanionNever,
	getStagePreferencesTool: mcpCompanionNever,
	setStagePreferenceTool:  mcpCompanionNever,

	mcpForumListSubforums: mcpCompanionForum,
	mcpForumListThreads:   mcpCompanionForum,
	mcpForumGetThread:     mcpCompanionForum,
	mcpForumCreateThread:  mcpCompanionForum,
	mcpForumCreateComment: mcpCompanionForum,

	mcpInterviewCreate: mcpCompanionInterview,
	mcpInterviewList:   mcpCompanionInterview,
	mcpInterviewGet:    mcpCompanionInterview,
	mcpInterviewSave:   mcpCompanionInterview,

	mcpProposeVerificationKit: mcpCompanionNever,

	mcpProposeEnvironmentChange: mcpCompanionNever,
	mcpListEnvironmentProposals: mcpCompanionNever,

	mcpPutReferenceDocument: mcpCompanionNever,
}

// errMCPCompanionToolRefused is the one in-band answer for a tool outside
// the connection's tool set.
var errMCPCompanionToolRefused = errors.New("not available to this Companion connection")

// errMCPCompanionReadScope is the answer for a Companion document or decision
// read that names no route, or both: the read never falls back to another
// route, so a mixed or incomplete call reads nothing.
var errMCPCompanionReadScope = errors.New("a Companion connection sends interview_id, or the work_order_id and session_id of its own live claim, and never both")

// mcpCompanionToolCapability returns the capability a Companion needs for
// the tool called with args. A tool outside the tool set answers
// errMCPCompanionToolRefused, and a scoped read that names no single route
// answers an argument error.
func mcpCompanionToolCapability(name string, args map[string]any) (core.Capability, error) {
	switch access := mcpCompanionToolPolicy[name]; access {
	case mcpCompanionForum, mcpCompanionClaim, mcpCompanionInterview:
		return core.Capability(access), nil
	case mcpCompanionVerification:
		return core.CapabilityClaimWork, nil
	case mcpCompanionScopedRead:
		_, interview := args["interview_id"]
		_, order := args["work_order_id"]
		_, session := args["session_id"]
		switch {
		case interview && !order && !session:
			return core.CapabilityRunInterviews, nil
		case !interview && order && session:
			return core.CapabilityClaimWork, nil
		}
		return "", invalidToolArgument(errMCPCompanionReadScope)
	}
	return "", errMCPCompanionToolRefused
}

// mcpCompanionClaimScopedRead reports whether a Companion read takes the
// claim route. Admission has already refused a read that names both routes.
func mcpCompanionClaimScopedRead(args map[string]any) bool {
	_, interview := args["interview_id"]
	return !interview
}

// errMCPCompanionClaimRefused is the one answer when a Companion's call names
// no live claim of its own that its connection may use. It is the same for a
// missing, foreign, ended, or ungranted claim, so it discloses nothing about
// an order.
var errMCPCompanionClaimRefused = errors.New("this call requires the work_order_id and session_id of this Companion connection's own live claim")

// mcpCompanionLiveClaim returns the caller's own live order, or
// errMCPCompanionClaimRefused. It runs on every call and every page, and it
// trusts nothing from an earlier call. The connection was verified by this
// request's authentication, which refuses a revoked or rotated token and an
// owner who is no longer an active operator. This check adds the rest: the
// connection still holds claim_work, the order is in the connection's
// workspace, the stored claim names this connection, its owner, and this
// session, the claim is live, and the connection may still work the order's
// stage. It never borrows the owner's permissions.
func (s *Server) mcpCompanionLiveClaim(ctx context.Context, connection store.CompanionConnection, workOrderID, sessionID string) (core.WorkOrder, error) {
	workspace, ok := store.WorkspaceFromContext(ctx)
	if !ok || workspace != connection.WorkspaceID || !connection.Active() || !slices.Contains(connection.Capabilities, core.CapabilityClaimWork) ||
		strings.TrimSpace(workOrderID) == "" || strings.TrimSpace(sessionID) == "" {
		return core.WorkOrder{}, errMCPCompanionClaimRefused
	}
	order, err := s.claimantSessionOrder(ctx, workOrderID, sessionID)
	if err != nil {
		if errors.Is(err, store.ErrBackendOperation) {
			return core.WorkOrder{}, err
		}
		return core.WorkOrder{}, errMCPCompanionClaimRefused
	}
	if order.CompanionID != connection.ID || order.ClaimantID != core.TaskRunClaimantID(connection.OwnerUserID) || order.SessionID != sessionID ||
		!liveWorkOrderClaim(order, time.Now()) || !store.CompanionStageAllows(connection.AllowedStages, order.Stage) {
		return core.WorkOrder{}, errMCPCompanionClaimRefused
	}
	return order, nil
}

// mcpCompanionFromContext returns the Companion connection that
// authenticated the /mcp request, when one did.
func mcpCompanionFromContext(ctx context.Context) (store.CompanionConnection, bool) {
	connection, ok := companionFromContext(ctx)
	if !ok || connection.ID == "" || connection.WorkspaceID == "" || connection.OwnerUserID == "" {
		return store.CompanionConnection{}, false
	}
	return connection, true
}

// authenticateMCPCompanion verifies a Companion connection token on /mcp.
// A refused token answers the endpoint's 401 challenge, and a verifier
// failure answers the plain-text 500, as for the other bearer classes
// (component-mcp-protocol invariant 4; component-companions invariant 3).
// The request gets the Companion actor and the connection, and no person's
// credential.
func (s *Server) authenticateMCPCompanion(w http.ResponseWriter, r *http.Request, token string, challenge func()) (*http.Request, bool) {
	if s.CompanionStore == nil {
		challenge()
		return r, false
	}
	connection, err := companions.Authenticate(r.Context(), s.CompanionStore, token)
	if errors.Is(err, store.ErrCompanionUnauthorized) || errors.Is(err, store.ErrNotFound) {
		challenge()
		return r, false
	}
	if err != nil {
		log.Printf("httpapi: mcp credential verification failed: request_id=%q error=%q", loggedRequestID(r), redactedErrorLogText(err))
		http.Error(w, "credential verification failed", http.StatusInternalServerError)
		return r, false
	}
	ctx := store.WithActor(r.Context(), core.CompanionActor(connection.ID, connection.OwnerUserID, ""))
	ctx = context.WithValue(ctx, companionConnectionKey{}, connection)
	return r.WithContext(ctx), true
}

// admitMCPCompanionTool runs the Companion check before the tool reads an
// argument, resolves an order, or writes: the call resolves to the
// connection's workspace, a different workspace_id answers
// workspace_not_found, and then the tool must be in the tool set with its
// capability held by the live connection. It returns the context bound to
// the connection's workspace.
func admitMCPCompanionTool(ctx context.Context, connection store.CompanionConnection, name string, args map[string]any) (context.Context, error) {
	if value, supplied := args["workspace_id"]; supplied {
		explicit, ok := value.(string)
		if !ok || strings.TrimSpace(explicit) != connection.WorkspaceID {
			return ctx, errWorkspaceNotVisible
		}
	}
	capability, err := mcpCompanionToolCapability(name, args)
	if err != nil {
		// A connection that holds neither route of a scoped read gets the
		// tool-set answer, as for any tool outside its set.
		if mcpCompanionToolPolicy[name] == mcpCompanionScopedRead && !slices.Contains(connection.Capabilities, core.CapabilityClaimWork) && !slices.Contains(connection.Capabilities, core.CapabilityRunInterviews) {
			return ctx, errMCPCompanionToolRefused
		}
		return ctx, err
	}
	if !slices.Contains(connection.Capabilities, capability) {
		return ctx, errMCPCompanionToolRefused
	}
	return store.WithWorkspace(ctx, connection.WorkspaceID), nil
}

// mcpCompanionWorkspaceRequired names the Companion tools whose schema
// requires workspace_id. The Forum tools judge it with their arguments.
func mcpCompanionWorkspaceRequired(name string) bool {
	for _, tool := range mcpTools() {
		if tool["name"] != name {
			continue
		}
		schema, _ := tool["inputSchema"].(map[string]any)
		required, _ := schema["required"].([]string)
		return slices.Contains(required, "workspace_id")
	}
	return false
}

// mcpClaimAttributionMatches applies the Companion part of
// component-mcp-protocol invariant 8: a person never satisfies the binding
// of an order that stores a Companion attribution, a Companion never
// satisfies the binding of an order that stores none, and one connection
// never satisfies another's, the same owner's included.
func mcpClaimAttributionMatches(ctx context.Context, order core.WorkOrder) bool {
	if connection, ok := mcpCompanionFromContext(ctx); ok {
		return order.CompanionID != "" && order.CompanionID == connection.ID && order.ClaimantID == core.TaskRunClaimantID(connection.OwnerUserID)
	}
	return order.CompanionID == ""
}
