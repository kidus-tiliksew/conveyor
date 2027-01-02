package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

var verificationTools = []string{"prepare_verification_operation", "reconcile_verification_operation", "submit_verification", "get_verification_context", "prepare_verification", "register_verification_obligation", "start_verification_attempt", "report_verification_outcome", "get_evidence_schemas", "submit_verification_evidence", "upload_verification_artifact", "read_verification_evidence", "get_verification_publication"}

// verificationClaimReadCredentials states the read-tool credential rule.
const verificationClaimReadCredentials = "A verify or review claim reads with its session_id and the client_token it passed to claim_work_order; both are required for a claim-bound read. A workspace member reads with neither."

// verificationCompanionCredentials states what a Companion connection sends.
const verificationCompanionCredentials = "A Companion connection sends the work_order_id, session_id, and client_token of its own live claim on every call, get_evidence_schemas included. A read needs a verify or review claim, and every other call needs a verify claim."

func verificationRead(operation string) bool {
	return operation == "get_verification_context" || operation == "get_evidence_schemas" || operation == "read_verification_evidence" || operation == "get_verification_publication"
}
func verificationMCPTools() []map[string]any {
	var result []map[string]any
	for _, name := range verificationTools {
		schema := core.VerificationJSONSchema(reflect.TypeOf(workorder.VerificationRequestType(name)))
		props := schema["properties"].(map[string]any)
		for _, field := range []string{"workspace_id", "work_order_id", "session_id", "client_token"} {
			props[field] = map[string]any{"type": "string"}
		}
		required := schema["required"].([]string)
		required = append(required, "workspace_id")
		if name != "get_evidence_schemas" {
			required = append(required, "work_order_id")
		}
		if !verificationRead(name) {
			required = append(required, "session_id", "client_token")
		}
		schema["required"] = required
		description := "Claim-bound verification evidence. Results support independent review and never confer acceptance or operator approval. " + verificationCompanionCredentials
		if verificationRead(name) && name != "get_evidence_schemas" {
			// component-verification-service: the fields stay optional because a
			// workspace member reads with neither; a claim read needs both.
			description += " " + verificationClaimReadCredentials
			props["session_id"] = map[string]any{"type": "string", "description": "Required for a claim-bound read: the verify or review claim's session_id. Omit for a workspace member read."}
			props["client_token"] = map[string]any{"type": "string", "description": "Required for a claim-bound read: the client_token passed to claim_work_order. Omit for a workspace member read."}
		}
		if name == "get_verification_context" {
			description += " A review claim reads the sealed context named by its review order's verification_context_id from get_work_order."
		}
		if name == "submit_verification" {
			// component-verification-service: one published mapping;
			// outcome validation stays in the shared service after scope checks.
			description += " " + store.VerificationOutcomeMapping
			props["outcome"] = map[string]any{"type": "string", "description": store.VerificationOutcomeMapping}
			props["required_action"] = map[string]any{"type": "string", "description": "Required with operator_action_required: the exact operator act that unblocks verification."}
			// req-readable-agent-text AC-1.2 to AC-1.4: feedback is the
			// verification summary on the task timeline.
			feedback := map[string]any{}
			if existing, ok := props["feedback"].(map[string]any); ok {
				for key, value := range existing {
					feedback[key] = value
				}
			}
			feedback["description"] = timelineTextFieldGuidance
			props["feedback"] = feedback
		}
		result = append(result, map[string]any{"name": name, "description": description, "inputSchema": schema})
	}
	return result
}

func (s *Server) callVerificationMCP(r *http.Request, name string, args map[string]any) (any, error) {
	get := func(key string) string { v, _ := args[key].(string); return v }
	if connection, ok := mcpCompanionFromContext(r.Context()); ok {
		return s.callCompanionVerificationMCP(r, connection, name, args)
	}
	// The REST route reaches this call without callMCPTool, so a work-order
	// token is judged here too. The sessionless personal read never applies
	// to a token, because admission requires the live attempt's session.
	admitted, err := s.admitWorkOrderTokenCall(r.Context(), name, args)
	if err != nil {
		if errors.Is(err, errWorkOrderTokenSession) {
			return nil, verificationRequestRefusal(store.ErrVerificationInvalid, "verification_session", "The request names no session_id.", "Send the session_id of the live claim.")
		}
		if errors.Is(err, errWorkOrderTokenEnded) {
			return nil, store.ErrWorkOrderTokenEnded
		}
		if errors.Is(err, errWorkOrderTokenStage) || errors.Is(err, errWorkOrderTokenScope) || errors.Is(err, errWorkOrderTokenToolRefused) || errors.Is(err, errWorkOrderTokenEnded) || errors.Is(err, errWorkspaceNotVisible) {
			return nil, store.ErrVerificationAccess
		}
		return nil, err
	}
	r = r.WithContext(admitted)
	if get("workspace_id") == "" {
		return nil, store.ErrVerificationAccess
	}
	ws, err := s.resolveMCPWorkspace(r.Context(), get("workspace_id"))
	if err != nil {
		return nil, store.ErrVerificationAccess
	}
	ctx := store.WithWorkspace(r.Context(), ws)
	if s.Workspaces != nil {
		credential, ok := store.CredentialFromContext(ctx)
		if !ok || s.Memberships == nil {
			return nil, store.ErrVerificationAccess
		}
		allowed, err := s.Memberships.AuthorizeWorkspace(ctx, credential.OwnerUserID, ws, mcpCapabilities[name])
		if err != nil || !allowed {
			return nil, store.ErrVerificationAccess
		}
	}

	return s.runVerificationMCP(ctx, name, args)
}

// callCompanionVerificationMCP admits a Companion connection's verification
// call. The connection's own workspace stands for an omitted workspace_id,
// and admission has refused any other. Every tool, the schema list included,
// needs the order, session, and client token of the connection's own live
// claim, checked here on every call before the service reads anything. The
// service then repeats the claim check with the token under the order lock.
// A person's membership is never read.
func (s *Server) callCompanionVerificationMCP(r *http.Request, connection store.CompanionConnection, name string, args map[string]any) (any, error) {
	get := func(key string) string { v, _ := args[key].(string); return v }
	if get("work_order_id") == "" || get("session_id") == "" || get("client_token") == "" {
		return nil, store.ErrVerificationAccess
	}
	ctx := store.WithWorkspace(r.Context(), connection.WorkspaceID)
	if _, err := s.mcpCompanionLiveClaim(ctx, connection, get("work_order_id"), get("session_id")); err != nil {
		if errors.Is(err, store.ErrBackendOperation) {
			return nil, err
		}
		return nil, store.ErrVerificationAccess
	}
	return s.runVerificationMCP(ctx, name, args)
}

// runVerificationMCP runs one admitted verification call in the service.
func (s *Server) runVerificationMCP(ctx context.Context, name string, args map[string]any) (any, error) {
	get := func(key string) string { v, _ := args[key].(string); return v }
	payload := map[string]any{}
	for k, v := range args {
		switch k {
		case "workspace_id", "work_order_id", "session_id", "client_token":
			if _, ok := v.(string); !ok {
				return nil, verificationRequestRefusal(store.ErrVerificationInvalid, "verification_invalid", "The verification request has a field of the wrong type.", "Check the request against the schema of the operation.")
			}
		default:
			payload[k] = v
		}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, verificationRequestRefusal(store.ErrVerificationInvalid, "verification_invalid", "Conveyor cannot encode the verification request.", "Check the request against the schema of the operation.")
	}
	if s.WorkOrders == nil {
		return nil, store.ErrVerificationAccess
	}
	result, err := s.WorkOrders.Verification(ctx, get("work_order_id"), get("session_id"), get("client_token"), name, raw)
	// Other validation errors stay hidden behind the general answer. This one
	// holds numbers only, and the caller needs them to send a smaller image.
	var limit *core.ArtifactImageLimitError
	if errors.As(err, &limit) {
		return nil, verificationRequestRefusal(store.ErrVerificationInvalid, "verification_invalid", "Conveyor cannot open this image: "+limit.Error()+".", "Send the evidence again with an image within the limit.")
	}
	if err != nil {
		return result, err
	}
	return s.presentVerificationResult(ctx, name, result), nil
}

func (s *Server) verificationOrder(w http.ResponseWriter, r *http.Request) {
	name := strings.ReplaceAll(chi.URLParam(r, "operation"), "-", "_")
	if workorder.VerificationRequestType(name) == nil {
		http.NotFound(w, r)
		return
	}
	var args map[string]any
	if r.Method == http.MethodGet {
		if !verificationRead(name) {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		args = map[string]any{}
		for k, v := range r.URL.Query() {
			if len(v) != 1 {
				// The message is fixed: a repeated key is caller text and
				// never enters the response (req-refusal-next-step AC-1.6).
				writeVerificationInputRefusal(w, "verification_query_once", "The query repeats a field.", "Send each query field once.")
				return
			}
			if k == "offset" {
				n, err := strconv.Atoi(v[0])
				if err != nil {
					writeVerificationInputRefusal(w, "verification_offset", "The offset is not an integer.", "Supply offset as an integer.")
					return
				}
				args[k] = n
			} else {
				args[k] = v[0]
			}
		}
	} else {
		raw, err := readBoundedBody(w, r, 8<<20)
		if errors.Is(err, errBodyTooLarge) {
			writeBodyTooLarge(w)
			return
		}
		if err != nil {
			writeVerificationInputRefusal(w, "verification_body", "Conveyor cannot read the request body, or it is larger than 8 MiB.", "Send a readable request body of 8 MiB or less.")
			return
		}
		if err = core.DecodeVerificationRequest(raw, &args); err != nil {
			writeVerificationInputRefusal(w, "verification_json", "The request body is not one valid verification request object.", "Send one valid JSON object for the verification request.")
			return
		}
	}
	if args == nil {
		args = map[string]any{}
	}
	if supplied, ok := args["work_order_id"]; ok && supplied != chi.URLParam(r, "id") {
		http.Error(w, "verification access refused", 404)
		return
	}
	args["work_order_id"] = chi.URLParam(r, "id")
	ws := r.Header.Get("X-Workspace-ID")
	if ws == "" {
		ws, _ = args["workspace_id"].(string)
	}
	if _, ok := args["client_token"]; !ok && r.Header.Get("X-Conveyor-Client-Token") != "" {
		args["client_token"] = r.Header.Get("X-Conveyor-Client-Token")
	}
	if supplied, ok := args["workspace_id"]; ok && supplied != ws {
		http.Error(w, "verification access refused", 404)
		return
	}
	args["workspace_id"] = ws
	result, err := s.callVerificationMCP(r, name, args)
	if err != nil {
		var failure *workOrderTokenStoreFailure
		if errors.As(err, &failure) {
			writeStoreFailure(w, r, failure.err)
			return
		}
		if errors.Is(err, store.ErrWorkOrderTokenEnded) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var refusal *store.VerificationRefusal
		if errors.As(err, &refusal) {
			// component-verification-service: a correctable refusal follows scope
			// authentication; its rule can name records in the caller's workspace.
			// It answers the shared refusal body under its own status 400 or 409,
			// with error holding its code and code, field, rule, and remedy kept
			// (feature-refusal-next-step change 1; DEC-184(2)).
			status := refusal.HTTPStatus()
			if typed, ok := refusalFromError(err); ok && typed.verification != nil {
				writeRefusal(w, status, typed)
				return
			}
			message := "invalid verification request"
			if status == http.StatusConflict {
				message = "verification transition or retry conflict"
			}
			writeJSON(w, status, map[string]string{"error": message, "code": refusal.Code, "field": refusal.Field, "rule": refusal.Rule, "remedy": refusal.Remedy})
			return
		}
		code := http.StatusBadRequest
		if errors.Is(err, store.ErrVerificationAccess) {
			code = http.StatusNotFound
		}
		if errors.Is(err, store.ErrVerificationConflict) || errors.Is(err, store.ErrVerificationState) {
			code = http.StatusConflict
		}
		// A refusal that its origin proved safe answers the shared body under
		// the same status. Foreign scope, masked answers, and underlying
		// database or forge errors never carry payloads (req-refusal-next-step
		// AC-1.6; DEC-19).
		if code != http.StatusNotFound && writeTypedRefusal(w, err, code) {
			return
		}
		message := "invalid verification request"
		if code == 404 {
			message = "verification access refused"
		}
		if code == 409 {
			message = "verification transition or retry conflict"
		}
		http.Error(w, message, code)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// verificationUnchanged is what a refused verification request leaves.
const verificationUnchanged = "Conveyor did not accept this verification request."

// verificationRequestRefusal is a refused verification request that the
// caller corrects. It is returned only after the workspace authorization, so
// it shows nothing beyond the caller's own request (req-refusal-next-step
// AC-1.1, AC-1.6).
func verificationRequestRefusal(class error, code, message, step string) error {
	return core.RefuseInput(class, code, message, verificationUnchanged, step)
}

// writeVerificationInputRefusal answers a request whose query or body cannot
// be read. The refusal concerns the caller's own input alone, so it keeps its
// 400 and carries the shared body (feature-refusal-next-step change 3).
func writeVerificationInputRefusal(w http.ResponseWriter, code, message, step string) {
	refusal, _ := refusalFromError(verificationRequestRefusal(store.ErrVerificationInvalid, code, message, step))
	writeRefusal(w, http.StatusBadRequest, refusal)
}
