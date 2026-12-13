package httpapi

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/forum"
	"github.com/kidus-tiliksew/conveyor/internal/notifications"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// maxForumSubscriptionBody bounds a Forum thread subscription PUT
// (component-operator-notifications v5, Public surfaces: "A body over 64
// KiB answers 413 body_too_large").
const maxForumSubscriptionBody = 64 << 10

// forumSubscriptionJSON is the GET and PUT
// /v1/workspaces/{id}/forum/threads/{threadID}/subscription response
// (component-operator-notifications v5, Public surfaces). A caller with no
// stored row reads unsubscribed.
type forumSubscriptionJSON struct {
	ThreadID string `json:"thread_id"`
	State    string `json:"state"`
}

// forumSubscriptionPerson returns the request's workspace and person. The
// route's guards admit a person's credential only; a request that reaches
// here without one answers 401 like every Forum route.
func forumSubscriptionPerson(w http.ResponseWriter, r *http.Request) (string, string, bool) {
	workspaceID, principal, ok := forumCallerOrFail(w, r)
	if !ok {
		return "", "", false
	}
	if principal.IsCompanion() || principal.UserID == "" {
		writeForumError(w, r, &forum.Error{Status: http.StatusUnauthorized, Code: forum.CodeUnauthorized, Message: "The credential is missing, not valid, or not admitted on this route."})
		return "", "", false
	}
	return workspaceID, principal.UserID, true
}

// requireForumSubscriptionStore answers 404 when the backend keeps no Forum
// thread subscriptions.
func (s *Server) requireForumSubscriptionStore(w http.ResponseWriter, r *http.Request) bool {
	if s.ForumSubscriptions == nil || s.Forum == nil || s.Forum.Store == nil {
		http.NotFound(w, r)
		return false
	}
	return true
}

// requireForumThreadInWorkspace answers 404 not_found unless threadID names
// a thread of the request's workspace in any state. The read is scoped to
// that workspace, so a thread of another workspace is not found on every
// backend, and a path ID over 128 bytes names no row (component-forum v2
// invariant 9). A failed read answers the generic 500.
func (s *Server) requireForumThreadInWorkspace(w http.ResponseWriter, r *http.Request, threadID string) bool {
	if _, err := s.Forum.Store.GetForumThread(r.Context(), threadID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeForumError(w, r, &forum.Error{Status: http.StatusNotFound, Code: forum.CodeNotFound, Message: "The Forum record was not found."})
			return false
		}
		writeForumError(w, r, err)
		return false
	}
	return true
}

// forumSubscriptionState reads a person's state on one thread: the stored
// row, or unsubscribed when the person holds none. A read failure is
// returned, never read as unsubscribed.
func (s *Server) forumSubscriptionState(ctx context.Context, workspaceID, threadID, userID string) (string, error) {
	subscription, held, err := s.ForumSubscriptions.GetForumThreadSubscription(ctx, workspaceID, threadID, userID)
	if err != nil {
		return "", err
	}
	if !held {
		return store.ForumSubscriptionUnsubscribed, nil
	}
	return subscription.State, nil
}

func writeForumSubscription(w http.ResponseWriter, threadID, state string) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, forumSubscriptionJSON{ThreadID: threadID, State: state})
}

// getForumThreadSubscription serves GET
// /v1/workspaces/{id}/forum/threads/{threadID}/subscription. It reads only
// the credential owner's row for the thread in the path's workspace, on a
// thread in any state, whether or not outbound mail is configured. No path,
// query, or body value names another person (req-operator-notifications
// AC-6.1; component-operator-notifications v5, Public surfaces, invariants
// 11 and 18).
func (s *Server) getForumThreadSubscription(w http.ResponseWriter, r *http.Request) {
	if !s.requireForumSubscriptionStore(w, r) {
		return
	}
	workspaceID, userID, ok := forumSubscriptionPerson(w, r)
	if !ok {
		return
	}
	threadID := chi.URLParam(r, "threadID")
	if !s.requireForumThreadInWorkspace(w, r, threadID) {
		return
	}
	state, err := s.forumSubscriptionState(r.Context(), workspaceID, threadID, userID)
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	writeForumSubscription(w, threadID, state)
}

// putForumThreadSubscription serves PUT
// /v1/workspaces/{id}/forum/threads/{threadID}/subscription. The body is
// the closed object {"state": "subscribed" | "unsubscribed"}. A body over
// 64 KiB answers 413 body_too_large and any other refused body answers 422
// validation_failed, both before the thread is read. A missing or foreign
// thread answers 404 not_found. A success records the caller's explicit
// state, replacing an earlier one, and answers the written row, with no
// second read (component-operator-notifications v5, Public surfaces and
// invariant 18; req-operator-notifications AC-6.1).
func (s *Server) putForumThreadSubscription(w http.ResponseWriter, r *http.Request) {
	if !s.requireForumSubscriptionStore(w, r) {
		return
	}
	workspaceID, userID, ok := forumSubscriptionPerson(w, r)
	if !ok {
		return
	}
	body, err := readBoundedBody(w, r, maxForumSubscriptionBody)
	if errors.Is(err, errBodyTooLarge) {
		writeForumError(w, r, &forum.Error{Status: http.StatusRequestEntityTooLarge, Code: "body_too_large", Message: "The Forum subscription body must be 64 KiB or less."})
		return
	}
	if err != nil {
		writeForumError(w, r, forumValidation("body", "the request body could not be read"))
		return
	}
	state, err := notifications.ParseTaskSubscriptionState(body)
	var refused *notifications.ValidationError
	if errors.As(err, &refused) {
		writeForumError(w, r, forumValidation(refused.Field, refused.Message))
		return
	}
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	threadID := chi.URLParam(r, "threadID")
	if !s.requireForumThreadInWorkspace(w, r, threadID) {
		return
	}
	written, err := s.ForumSubscriptions.SetForumThreadSubscription(r.Context(), workspaceID, threadID, userID, state, time.Now())
	if err != nil {
		writeForumError(w, r, err)
		return
	}
	writeForumSubscription(w, threadID, written.State)
}
