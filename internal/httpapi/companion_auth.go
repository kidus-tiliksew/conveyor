package httpapi

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/kidus-tiliksew/conveyor/internal/companions"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// Companion bearer authentication (component-companions v2 invariants 1, 3,
// and 5; req-companion-connections AC-2.1, AC-2.2, AC-2.5;
// req-security-boundaries AC-1.7; req-accounts-and-membership AC-3.5). It is
// a distinct path, admitted only on the REST routes that name it and on
// /mcp, where requireMCPEndpointAuth sends the token to the Companion
// verifier (mcp_companion_auth.go; component-mcp-protocol v48 invariant 4):
// the human workspace, self-service, and mutation guards keep refusing a
// cv_cmp_ token because the human credential verifier never accepts one. A
// Companion request never carries a person's credential, never becomes a user
// actor, and never borrows its owner's capabilities.

type companionConnectionKey struct{}

// companionFromContext returns the Companion connection that authenticated
// the request.
func companionFromContext(ctx context.Context) (store.CompanionConnection, bool) {
	connection, ok := ctx.Value(companionConnectionKey{}).(store.CompanionConnection)
	return connection, ok
}

// companionBearer returns the presented bearer value when it has the
// Companion token form.
func companionBearer(r *http.Request) (string, bool) {
	// The authentication scheme is case-insensitive (RFC 9110 section
	// 11.1); the token bytes are kept as sent.
	// One or more spaces separate the scheme from the token (RFC 6750
	// section 2.1); the token bytes are kept as sent.
	scheme, provided, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	provided = strings.TrimLeft(provided, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || !companions.IsToken(provided) {
		return "", false
	}
	return provided, true
}

// companionRefusalMessages holds the fixed sentence each JSON refusal of the
// Companion routes carries beside its code (approved plan v5, Wire
// contract; component-http-api invariant 15). A client branches on error
// only. No message carries a token, a secret, store error text, or SQL.
var companionRefusalMessages = map[string]string{
	"unauthorized":        "The credential is missing, not valid, or not admitted on this route.",
	"invalid_request":     "The request body is not one JSON object.",
	"invalid_cursor":      "The cursor is not valid for this feed.",
	"companion_not_found": "The companion connection was not found.",
	"companion_revoked":   "The companion connection is revoked.",
	"name_conflict":       "Another companion connection in this workspace has this name.",
	"handle_conflict":     "Another active companion agent in this workspace has this handle.",
	"body_too_large":      "The request body exceeds the size limit.",
	"internal_error":      "An internal error occurred.",
	"validation_failed":   "A request field is not valid.",
	"workspace_conflict":  "Workspace context conflicts.",
}

func writeCompanionError(w http.ResponseWriter, status int, code string) {
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	writeJSON(w, status, map[string]string{"error": code, "message": companionRefusalMessages[code]})
}

// writeCompanionInternal logs a backend failure redacted with the request ID
// and answers the generic 500 (DEC-105(1)).
func writeCompanionInternal(w http.ResponseWriter, r *http.Request, what string, err error) {
	log.Printf("httpapi: companion %s failed: request_id=%q method=%s path=%q error=%q", what, middleware.GetReqID(r.Context()), r.Method, r.URL.Path, redactedErrorLogText(err))
	writeCompanionError(w, http.StatusInternalServerError, "internal_error")
}

// authenticateCompanion verifies a Companion bearer token on every request
// and binds the request to the connection's own workspace, which must be
// the workspace the path names. A refused token answers 401 and a foreign
// workspace 404, and neither runs the handler.
func (s *Server) authenticateCompanion(w http.ResponseWriter, r *http.Request, token string) (*http.Request, bool) {
	if s.CompanionStore == nil {
		writeCompanionError(w, http.StatusUnauthorized, "unauthorized")
		return r, false
	}
	connection, err := companions.Authenticate(r.Context(), s.CompanionStore, token)
	if errors.Is(err, store.ErrCompanionUnauthorized) || errors.Is(err, store.ErrNotFound) {
		writeCompanionError(w, http.StatusUnauthorized, "unauthorized")
		return r, false
	}
	if err != nil {
		// A store failure while the token is verified answers as the
		// existing credential guards do: the redacted cause is logged with
		// the request ID, and the answer is the plain-text 500 (approved plan
		// v5; component-http-api invariant 4).
		logCredentialVerificationFailure(r, err)
		http.Error(w, "credential verification failed", http.StatusInternalServerError)
		return r, false
	}
	pathID := strings.TrimSpace(chi.URLParam(r, "workspace_id"))
	// Workspace sources must agree, as on every route that resolves a
	// workspace (component-http-api invariant 10): a query and header that
	// disagree, or either disagreeing with the path, answer 400
	// workspace_conflict with resolveWorkspaceContext's body. The check
	// admits nothing: the token still authorizes only its own workspace,
	// which must be the path's.
	if !companionWorkspaceSourcesAgree(w, r, pathID) {
		return r, false
	}
	if pathID == "" || pathID != connection.WorkspaceID {
		writeWorkspaceNotFound(w)
		return r, false
	}
	ctx := store.WithWorkspace(r.Context(), connection.WorkspaceID)
	ctx = store.WithActor(ctx, core.CompanionActor(connection.ID, connection.OwnerUserID, ""))
	ctx = context.WithValue(ctx, companionConnectionKey{}, connection)
	return r.WithContext(ctx), true
}

// requireCompanion admits only an active Companion bearer token for the
// named workspace. A person's credential, or no credential, is 401.
func (s *Server) requireCompanion(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := companionBearer(r)
		if !ok {
			writeCompanionError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		authenticated, ok := s.authenticateCompanion(w, r, token)
		if !ok {
			return
		}
		next.ServeHTTP(w, authenticated)
	})
}

// requireCompanionOrMember admits an active Companion bearer token for the
// named workspace, or a person who holds view_workspace there through the
// unchanged human guards.
func (s *Server) requireCompanionOrMember(next http.Handler) http.Handler {
	human := s.requireWorkspaceAuth(s.resolveWorkspaceContext(s.requireWorkspaceCapability(core.CapabilityViewWorkspace)(next)))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := companionBearer(r)
		if !ok {
			human.ServeHTTP(w, r)
			return
		}
		authenticated, ok := s.authenticateCompanion(w, r, token)
		if !ok {
			return
		}
		next.ServeHTTP(w, authenticated)
	})
}

// companionWorkspaceSourcesAgree applies the workspace source rule of
// resolveWorkspaceContext to a Companion request and writes the same 400
// workspace_conflict answers. It reports whether the sources agree.
func companionWorkspaceSourcesAgree(w http.ResponseWriter, r *http.Request, pathID string) bool {
	queryID := strings.TrimSpace(r.URL.Query().Get("workspace_id"))
	headerID := strings.TrimSpace(r.Header.Get("X-Workspace-ID"))
	if queryID != "" && headerID != "" && queryID != headerID {
		writeCompanionError(w, http.StatusBadRequest, "workspace_conflict")
		return false
	}
	if pathID != "" && ((queryID != "" && queryID != pathID) || (headerID != "" && headerID != pathID)) {
		writeCompanionError(w, http.StatusBadRequest, "workspace_conflict")
		return false
	}
	return true
}
