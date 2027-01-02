package httpapi

import (
	"bytes"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// workOrderTokenIssueBodyLimit bounds the issue body, which holds at most
// one small number.
const workOrderTokenIssueBodyLimit = 1024

// workOrderTokenIssueResponse is the only answer that ever holds a token's
// secret. No other route returns it again.
type workOrderTokenIssueResponse struct {
	TokenID     string    `json:"token_id"`
	WorkspaceID string    `json:"workspace_id"`
	WorkOrderID string    `json:"work_order_id"`
	ExpiresAt   time.Time `json:"expires_at"`
	Token       string    `json:"token"`
}

// personalWorkOrderTokenIssuer returns the person behind a request that may
// issue or revoke a token: a personal access token or a dashboard session.
// Every other credential class is refused.
func personalWorkOrderTokenIssuer(w http.ResponseWriter, r *http.Request) (core.AuthenticatedCredential, bool) {
	credential, ok := store.CredentialFromContext(r.Context())
	if !ok || credential.Kind != core.CredentialUser || strings.TrimSpace(credential.OwnerUserID) == "" ||
		(credential.Method != core.CredentialMethodBearer && credential.Method != core.CredentialMethodSession) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return core.AuthenticatedCredential{}, false
	}
	return credential, true
}

// issueWorkOrderToken serves POST
// /v1/workspaces/{workspace_id}/work-orders/{id}/tokens. The mount already
// checked the caller's live claim_work in the path's workspace. The body may
// name ttl_seconds, from 1 to 3600, and defaults to 1800. The answer is 201
// with the secret, once, and is never stored.
func (s *Server) issueWorkOrderToken(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	credential, ok := personalWorkOrderTokenIssuer(w, r)
	if !ok {
		return
	}
	if s.WorkOrderTokens == nil || s.Store == nil {
		http.Error(w, "work-order tokens are not available on this store", http.StatusNotImplemented)
		return
	}
	raw, err := readBoundedBody(w, r, workOrderTokenIssueBodyLimit)
	if errors.Is(err, errBodyTooLarge) {
		writeBodyTooLarge(w)
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_body", "message": "Conveyor cannot read the request body."})
		return
	}
	var body struct {
		TTLSeconds *int64 `json:"ttl_seconds"`
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := core.DecodeVerificationRequest(raw, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_body", "message": "The body must be one JSON object with at most an integer ttl_seconds."})
			return
		}
	}
	var ttl time.Duration
	if body.TTLSeconds != nil {
		if *body.TTLSeconds < 1 || *body.TTLSeconds > int64(store.MaxWorkOrderTokenTTL/time.Second) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_ttl", "message": "ttl_seconds must be between 1 and 3600."})
			return
		}
		ttl = time.Duration(*body.TTLSeconds) * time.Second
	}
	orderID := chi.URLParam(r, "id")
	// The order is read in the path's workspace before anything about it is
	// disclosed, and its assignee and claimability are judged as a claim
	// would judge them. The store judges the order's state again under the
	// order's lock.
	order, err := s.Store.GetWorkOrder(r.Context(), orderID)
	if err != nil {
		writeWorkOrderTokenError(w, r, err)
		return
	}
	if order.State == core.WorkOrderQueued {
		if !order.Claimable || store.MemberClaimRefusal(order.TaskID, order.Assignee, credential.OwnerUserID, order.Stage) != nil {
			writeWorkOrderTokenError(w, r, store.ErrWorkOrderTokenIneligible)
			return
		}
	}
	issued, err := s.WorkOrderTokens.IssueWorkOrderToken(r.Context(), store.WorkOrderTokenIssue{WorkOrderID: orderID, IssuerUserID: credential.OwnerUserID, TTL: ttl})
	if err != nil {
		writeWorkOrderTokenError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, workOrderTokenIssueResponse{
		TokenID: issued.Token.ID, WorkspaceID: issued.Token.WorkspaceID, WorkOrderID: issued.Token.WorkOrderID,
		ExpiresAt: issued.Token.ExpiresAt, Token: issued.Secret,
	})
}

// revokeWorkOrderToken serves DELETE
// /v1/workspaces/{workspace_id}/work-orders/{id}/tokens/{token_id}. A
// repeated revocation answers 204 too.
func (s *Server) revokeWorkOrderToken(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if _, ok := personalWorkOrderTokenIssuer(w, r); !ok {
		return
	}
	if s.WorkOrderTokens == nil {
		http.Error(w, "work-order tokens are not available on this store", http.StatusNotImplemented)
		return
	}
	if err := s.WorkOrderTokens.RevokeWorkOrderToken(r.Context(), chi.URLParam(r, "id"), chi.URLParam(r, "token_id")); err != nil {
		writeWorkOrderTokenError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// writeWorkOrderTokenError answers a refused issue or revocation. A missing
// order or token answers 404, an order that cannot take a token 409, and a
// store failure the generic 500 with its cause logged under the request ID.
func writeWorkOrderTokenError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found", "message": "No such work order or token in this workspace."})
	case errors.Is(err, store.ErrWorkOrderTokenIneligible):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "work_order_not_eligible", "message": "A token can be issued only for a claimable queued work order or your own live claim."})
	default:
		writeStoreFailure(w, r, err)
	}
}
