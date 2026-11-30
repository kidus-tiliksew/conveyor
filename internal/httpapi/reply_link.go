package httpapi

import (
	"context"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// The routes for people of component-reply-links v1 (Public surfaces;
// invariants 2 to 4; req-production-feedback AC-9.1, AC-9.6). Both are
// mounted in the workspace group with requireMutationCapability(create_tasks)
// beside the crate routes. No MCP tool creates or revokes a link
// (invariant 2), and no route takes a link value in a path, a query, or a
// header (invariant 6). These routes take no value at all.

// replyLinkCreatedResponse is the 201 answer of POST
// /v1/crates/{id}/reply-link. It is the one answer that carries the value
// (invariant 3).
type replyLinkCreatedResponse struct {
	ID        string    `json:"id"`
	Value     string    `json:"value"`
	CreatedBy string    `json:"created_by"`
	CreatedAt time.Time `json:"created_at"`
}

func (s *Server) replyLinkStore(w http.ResponseWriter) (store.ReplyLinkStore, bool) {
	links, ok := s.Store.(store.ReplyLinkStore)
	if !ok {
		http.Error(w, "reply links are not available on this store", http.StatusNotImplemented)
		return nil, false
	}
	return links, true
}

// createReplyLink serves POST /v1/crates/{id}/reply-link: it creates the
// crate's link, revokes the earlier one, and answers 201 with the value once,
// under Cache-Control: no-store. A closed crate answers 409 crate_closed, and
// a missing or foreign crate answers 404 crate_not_found.
func (s *Server) createReplyLink(w http.ResponseWriter, r *http.Request) {
	links, ok := s.replyLinkStore(w)
	if !ok {
		return
	}
	issued, err := links.CreateReplyLink(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeReplyLinkError(w, r, err)
		return
	}
	logReplyLink(r.Context(), issued.CrateID, issued.ID, "created")
	if issued.Revoked != "" {
		logReplyLink(r.Context(), issued.CrateID, issued.Revoked, "revoked")
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, replyLinkCreatedResponse{ID: issued.ID, Value: issued.Value, CreatedBy: issued.CreatedBy, CreatedAt: issued.CreatedAt.UTC()})
}

// revokeReplyLink serves DELETE /v1/crates/{id}/reply-link: it revokes the
// crate's link and answers 204, also when the crate has none. A missing or
// foreign crate answers 404 crate_not_found.
func (s *Server) revokeReplyLink(w http.ResponseWriter, r *http.Request) {
	links, ok := s.replyLinkStore(w)
	if !ok {
		return
	}
	crateID := chi.URLParam(r, "id")
	revoked, err := links.RevokeReplyLink(r.Context(), crateID)
	if err != nil {
		writeReplyLinkError(w, r, err)
		return
	}
	if revoked != "" {
		logReplyLink(r.Context(), crateID, revoked, "revoked")
	}
	w.WriteHeader(http.StatusNoContent)
}

// writeReplyLinkError maps the store's answers: 503 retryable with
// Retry-After when the store asks the caller to send again
// (component-persistence invariant 8), 409 crate_closed for a closed crate,
// and the crate route answers for every other refusal. Any other failure
// answers 500 through writeStoreFailure (DEC-105).
func writeReplyLinkError(w http.ResponseWriter, r *http.Request, err error) {
	var closed *store.CrateClosedError
	switch {
	case errors.Is(err, store.ErrRetryable):
		w.Header().Set("Retry-After", "1")
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "retryable", "message": storeRetryableMessage})
	case errors.As(err, &closed):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "crate_closed", "crate_id": closed.ID, "message": "The crate is closed, so it can have no reply link."})
	default:
		writeCrateError(w, r, err)
	}
}

// logReplyLink writes one line with the workspace, the crate's ID, the
// link's ID, and the outcome. It never holds a link value
// (component-reply-links invariant 17).
func logReplyLink(ctx context.Context, crateID, linkID, outcome string) {
	workspace, _ := store.WorkspaceFromContext(ctx)
	log.Printf("httpapi: reply link: workspace=%q crate=%q link=%q outcome=%s", workspace, crateID, linkID, outcome)
}

// crateReplyLink returns the metadata of the crate's unrevoked link for the
// crate read and MCP get_crate, or nil when the crate has none or the store
// keeps no reply links (component-reply-links, Public surfaces).
func (s *Server) crateReplyLink(ctx context.Context, crateID string) (*store.ReplyLink, error) {
	links, ok := s.Store.(store.ReplyLinkStore)
	if !ok {
		return nil, nil
	}
	link, err := links.ActiveReplyLink(ctx, crateID)
	if err != nil || link == nil {
		return nil, err
	}
	served := *link
	served.CreatedAt = served.CreatedAt.UTC()
	return &served, nil
}
