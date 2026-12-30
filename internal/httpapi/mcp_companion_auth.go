package httpapi

import (
	"context"
	"errors"
	"log"
	"net/http"
	"slices"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/companions"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// Companion connections on /mcp (component-mcp-protocol v48 invariants 4, 5,
// 8, and 43; component-companions v4 invariants 1, 3, and 5;
// req-companion-connections AC-2.2 to AC-2.4; req-security-boundaries
// AC-1.7). A Companion connection token is verified on every request and
// becomes the typed Companion actor. It never becomes a person's
// credential, never reads its owner's workspace binding, and reaches only
// the tools of mcpCompanionToolPolicy whose capability its live connection
// holds, in its own workspace.

// mcpCompanionAccess is one row of the Companion tool set. The zero value
// is not a row: a tool whose row is missing or zero is refused.
type mcpCompanionAccess string

const (
	// mcpCompanionNever marks a tool that no Companion connection may call.
	mcpCompanionNever mcpCompanionAccess = "never"
	mcpCompanionForum mcpCompanionAccess = mcpCompanionAccess(core.CapabilityForumParticipate)
	mcpCompanionClaim mcpCompanionAccess = mcpCompanionAccess(core.CapabilityClaimWork)
	// mcpCompanionInterview opens the interview tools, and the reads that name an
	// interview of the workspace.
	mcpCompanionInterview mcpCompanionAccess = mcpCompanionAccess(core.CapabilityRunInterviews)
)

// mcpCompanionToolPolicy is the Companion tool set of
// component-mcp-protocol invariant 43, with every other listed tool marked
// never. request_changes opens no tool.
var mcpCompanionToolPolicy = map[string]mcpCompanionAccess{
	"get_verification_context":         mcpCompanionNever,
	"prepare_verification_operation":   mcpCompanionNever,
	"reconcile_verification_operation": mcpCompanionNever,
	"submit_verification":              mcpCompanionNever,
	"prepare_verification":             mcpCompanionNever,
	"register_verification_obligation": mcpCompanionNever,
	"start_verification_attempt":       mcpCompanionNever,
	"report_verification_outcome":      mcpCompanionNever,
	"get_evidence_schemas":             mcpCompanionNever,
	"submit_verification_evidence":     mcpCompanionNever,
	"upload_verification_artifact":     mcpCompanionNever,
	"read_verification_evidence":       mcpCompanionNever,
	"get_verification_publication":     mcpCompanionNever,

	"get_decision":          mcpCompanionInterview,
	"list_environments":     mcpCompanionNever,
	"list_feedback_reports": mcpCompanionNever,
	"list_crates":           mcpCompanionNever,
	"get_crate":             mcpCompanionNever,
	"get_lineage":           mcpCompanionNever,
	"list_decisions":        mcpCompanionInterview,
	"list_document_events":  mcpCompanionNever,
	"get_document":          mcpCompanionInterview,
	"search_documents":      mcpCompanionInterview,
	"list_documents":        mcpCompanionInterview,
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
}

// errMCPCompanionToolRefused is the one in-band answer for a tool outside
// the connection's tool set (component-mcp-protocol invariant 43).
var errMCPCompanionToolRefused = errors.New("not available to this Companion connection")

// mcpCompanionToolCapability returns the capability a Companion needs for
// the tool, or false when no Companion may call it.
func mcpCompanionToolCapability(name string) (core.Capability, bool) {
	switch access := mcpCompanionToolPolicy[name]; access {
	case mcpCompanionForum, mcpCompanionClaim, mcpCompanionInterview:
		return core.Capability(access), true
	}
	return "", false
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

// admitMCPCompanionTool runs the Companion check of
// component-mcp-protocol invariants 5 and 43 before the tool reads an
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
	capability, allowed := mcpCompanionToolCapability(name)
	if !allowed || !slices.Contains(connection.Capabilities, capability) {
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
