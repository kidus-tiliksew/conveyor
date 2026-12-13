// Package forum is the Workspace Forum service: the reads, posts,
// moderation, links, graduation, and export of one workspace's Forum over
// store.ForumStore, with the post-commit Companion wakeup and the optional
// AfterForumPost hook (component-forum v2; req-forum v2 REQ-1 to REQ-4;
// DEC-170). REST and MCP call the same service with an authenticated
// Principal. The Forum is never authority: nothing here writes a lineage
// edge, a proposal, an Inbox item, or work-order context, and no work-order,
// triage, planning, review, gate, or lineage path reads the Forum
// (component-forum invariant 1; DEC-170(1)).
package forum

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// Principal is the authenticated caller of a Forum operation. A person has
// UserID. A Companion connection has CompanionID and OwnerUserID and never
// becomes its owner (component-forum invariant 4;
// req-accounts-and-membership AC-3.5). The caller derives it from the
// credential, never from a request field.
type Principal struct {
	UserID      string
	CompanionID string
	OwnerUserID string
}

// Person returns the principal of a person's credential.
func Person(userID string) Principal { return Principal{UserID: strings.TrimSpace(userID)} }

// Companion returns the principal of a Companion connection credential.
func Companion(connection store.CompanionConnection) Principal {
	return Principal{CompanionID: connection.ID, OwnerUserID: connection.OwnerUserID}
}

// IsCompanion reports whether the principal is a Companion connection.
func (p Principal) IsCompanion() bool { return p.CompanionID != "" }

// actor is the typed actor the store records for the principal. handle is
// set only after the service verified it.
func (p Principal) actor(handle string) core.Actor {
	if p.IsCompanion() {
		return core.CompanionActor(p.CompanionID, p.OwnerUserID, handle)
	}
	return core.Actor{ID: store.UserActorID(p.UserID), Role: core.ActorUser}
}

// Authorizer answers whether a person holds a workspace capability.
type Authorizer interface {
	AuthorizeWorkspace(ctx context.Context, userID, workspaceID string, capability core.Capability) (bool, error)
}

// CompanionReader reads the Companion connection state the service checks:
// the connection, its registered handles, and the active roster.
type CompanionReader interface {
	GetCompanionConnection(ctx context.Context, workspaceID, companionID string) (store.CompanionConnection, error)
	GetCompanionAgent(ctx context.Context, workspaceID, companionID, handle string) (store.CompanionAgent, error)
	ListCompanionAgents(ctx context.Context, workspaceID string) ([]store.CompanionAgent, error)
}

// WorkOrderReader reads one work order of the context workspace.
type WorkOrderReader interface {
	GetWorkOrder(ctx context.Context, id string) (core.WorkOrder, error)
}

// Emitter records one Companion wakeup event after a commit
// (companions.Emitter).
type Emitter interface {
	Emit(ctx context.Context, workspaceID string, input store.CompanionEventInput) bool
}

// Service is the Workspace Forum service. Store, Authorizer, and Companions
// are required; WorkOrders is required for a post that names a claim; Intake
// for graduation. Secrets, Emitter, AfterForumPost, Now, and Logf are
// optional.
type Service struct {
	Store      store.ForumStore
	Authorizer Authorizer
	Companions CompanionReader
	WorkOrders WorkOrderReader
	// Secrets is the stored-secret source of redaction. Nil redacts with
	// patterns and the live process secrets only.
	Secrets redact.SecretSource
	// Intake creates the task of a graduation through normal task intake.
	Intake TaskIntake
	// Emitter records the forum.thread_created and forum.comment_created
	// wakeups after a fresh post commits. Nil records none.
	Emitter Emitter
	// AfterForumPost runs once after a fresh post commits, independently
	// of the wakeup. Nil does nothing (component-operator-notifications).
	AfterForumPost func(ctx context.Context, post CommittedPost)
	Now            func() time.Time
	Logf           func(string, ...any)
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// FieldError names one refused request field.
type FieldError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

// Error is a typed Forum refusal: an HTTP status, the wire code a caller
// branches on, a fixed message, and for validation_failed the fields
// (component-forum, State and failure). No message carries a secret, post
// text, or store error text. An error that is not an *Error is an
// infrastructure failure that answers the generic 500.
type Error struct {
	Status  int
	Code    string
	Message string
	Fields  []FieldError
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// The wire codes of Forum refusals.
const (
	CodeValidationFailed      = "validation_failed"
	CodeNotFound              = "not_found"
	CodeForbidden             = "forbidden"
	CodeUnauthorized          = "unauthorized"
	CodeWorkspaceNotFound     = "workspace_not_found"
	CodeSubforumArchived      = "subforum_archived"
	CodeThreadArchived        = "thread_archived"
	CodeThreadHumansOnly      = "thread_humans_only"
	CodeClaimPostLimitReached = "claim_post_limit_reached"
	CodeSlugConflict          = "slug_conflict"
	CodeIdempotencyConflict   = "idempotency_conflict"
	CodeTaskIntakeRefused     = "task_intake_refused"
)

var messages = map[string]string{
	CodeValidationFailed:      "A request field is not valid.",
	CodeNotFound:              "The Forum record was not found.",
	CodeForbidden:             "The caller may not make this request.",
	CodeUnauthorized:          "The credential is missing, not valid, or not admitted on this route.",
	CodeWorkspaceNotFound:     "workspace not found",
	CodeSubforumArchived:      "The sub-forum is archived and takes no new threads.",
	CodeThreadArchived:        "The thread is archived.",
	CodeThreadHumansOnly:      "The thread accepts posts from people only.",
	CodeClaimPostLimitReached: "The work order has reached its limit of 3 Forum posts.",
	CodeSlugConflict:          "Another sub-forum in this workspace has this slug.",
	CodeIdempotencyConflict:   "The idempotency key is already used by a different task.",
}

func refusal(status int, code string) *Error {
	return &Error{Status: status, Code: code, Message: messages[code]}
}

// invalid is a 422 validation_failed refusal naming field.
func invalid(field, message string) *Error {
	return &Error{Status: http.StatusUnprocessableEntity, Code: CodeValidationFailed, Message: messages[CodeValidationFailed], Fields: []FieldError{{Field: field, Message: message}}}
}

func notFound() *Error  { return refusal(http.StatusNotFound, CodeNotFound) }
func forbidden() *Error { return refusal(http.StatusForbidden, CodeForbidden) }

// AsError returns the typed refusal of err, or nil for an infrastructure
// failure.
func AsError(err error) *Error {
	var typed *Error
	if errors.As(err, &typed) {
		return typed
	}
	return nil
}

// storeError maps a store refusal to its wire refusal and leaves any other
// failure as is, for the generic 500. field names the request field a
// validation refusal most likely concerns; the message is the store's fixed
// bound sentence after its sentinel prefix, which holds no post text and no
// driver text.
func storeError(err error, field string) error {
	switch {
	case err == nil:
		return nil
	case AsError(err) != nil:
		return err
	case errors.Is(err, store.ErrForumValidation):
		message := strings.TrimPrefix(err.Error(), store.ErrForumValidation.Error()+": ")
		if message == err.Error() {
			message = "The request does not meet a Forum bound."
		}
		return invalid(validationField(message, field), message)
	case errors.Is(err, store.ErrNotFound):
		return notFound()
	case errors.Is(err, store.ErrForumForbidden):
		return forbidden()
	case errors.Is(err, store.ErrForumSubforumArchived):
		return refusal(http.StatusConflict, CodeSubforumArchived)
	case errors.Is(err, store.ErrForumThreadArchived):
		return refusal(http.StatusConflict, CodeThreadArchived)
	case errors.Is(err, store.ErrForumThreadHumansOnly):
		return refusal(http.StatusConflict, CodeThreadHumansOnly)
	case errors.Is(err, store.ErrForumClaimPostLimit):
		return refusal(http.StatusTooManyRequests, CodeClaimPostLimitReached)
	case errors.Is(err, store.ErrForumSlugConflict):
		return refusal(http.StatusConflict, CodeSlugConflict)
	case errors.Is(err, store.ErrForumIdempotencyConflict):
		return refusal(http.StatusConflict, CodeIdempotencyConflict)
	}
	return err
}

// validationField names the field of a store bound sentence.
func validationField(message, fallback string) string {
	for _, field := range []string{"subforum_id", "parent_comment_id", "work_order_id", "session_id", "max_agent_rounds", "idempotency_key", "target_kind", "target_ref", "unread_only", "slug", "name", "description", "title", "body", "state", "humans_only", "q"} {
		if strings.HasPrefix(message, field+" ") {
			return field
		}
	}
	switch {
	case strings.Contains(message, "link"):
		return "links"
	case strings.Contains(message, "mention"):
		return "body"
	case strings.Contains(message, "reply"):
		return "parent_comment_id"
	}
	return fallback
}

// scope binds the workspace and the principal's actor to ctx.
func scope(ctx context.Context, workspaceID string, principal Principal, handle string) context.Context {
	return store.WithWorkspace(store.WithActor(ctx, principal.actor(handle)), workspaceID)
}

// authorize rechecks the principal's authority for an operation, so a direct
// caller cannot skip the route guard. A person needs every capability
// named; a missing one answers 404 workspace_not_found, as the human route
// guards do. A Companion is admitted only where companionAllowed is true,
// and its connection must be live in the workspace and hold
// forum_participate; a connection that lacks it answers 403 forbidden
// (component-forum, Public surfaces; component-companions invariant 1).
func (s *Service) authorize(ctx context.Context, workspaceID string, principal Principal, companionAllowed bool, capabilities ...core.Capability) error {
	if s == nil || s.Store == nil {
		return errors.New("forum service is not configured")
	}
	if strings.TrimSpace(workspaceID) == "" {
		return refusal(http.StatusNotFound, CodeWorkspaceNotFound)
	}
	if principal.IsCompanion() {
		if !companionAllowed || principal.UserID != "" || s.Companions == nil {
			return refusal(http.StatusUnauthorized, CodeUnauthorized)
		}
		connection, err := s.Companions.GetCompanionConnection(ctx, workspaceID, principal.CompanionID)
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrCompanionUnauthorized) {
			return refusal(http.StatusUnauthorized, CodeUnauthorized)
		}
		if err != nil {
			return fmt.Errorf("read companion connection: %w", err)
		}
		if !connection.Active() || connection.WorkspaceID != workspaceID || connection.OwnerUserID != principal.OwnerUserID {
			return refusal(http.StatusUnauthorized, CodeUnauthorized)
		}
		if !slices.Contains(connection.Capabilities, core.CapabilityForumParticipate) {
			return forbidden()
		}
		return nil
	}
	if principal.UserID == "" || s.Authorizer == nil {
		return refusal(http.StatusUnauthorized, CodeUnauthorized)
	}
	for _, capability := range capabilities {
		allowed, err := s.Authorizer.AuthorizeWorkspace(ctx, principal.UserID, workspaceID, capability)
		if err != nil {
			return fmt.Errorf("authorize forum capability: %w", err)
		}
		if !allowed {
			return refusal(http.StatusNotFound, CodeWorkspaceNotFound)
		}
	}
	return nil
}

// pathID checks an ID the path names: 1 to 128 bytes, or 404
// (component-forum invariant 9).
func pathID(id string) error {
	if _, err := store.ForumPathID("record", id); err != nil {
		return notFound()
	}
	return nil
}

// bodyID checks an ID a body names: 1 to 128 bytes of valid UTF-8.
func bodyID(field, id string) error {
	if id == "" || len(id) > store.ForumIDMaxBytes || !utf8.ValidString(id) || strings.ContainsRune(id, 0) {
		return invalid(field, fmt.Sprintf("%s must hold 1 to %d bytes", field, store.ForumIDMaxBytes))
	}
	return nil
}

// ---- Sub-forums ----

// ListSubforums lists the workspace's sub-forums in creation order, active
// only unless includeArchived. A nil page reads every row.
func (s *Service) ListSubforums(ctx context.Context, workspaceID string, principal Principal, includeArchived bool, page *store.PageQuery) (store.ForumSubforumPage, error) {
	if err := s.authorize(ctx, workspaceID, principal, true, core.CapabilityViewWorkspace); err != nil {
		return store.ForumSubforumPage{}, err
	}
	result, err := s.Store.ListForumSubforums(scope(ctx, workspaceID, principal, ""), store.ForumSubforumQuery{IncludeArchived: includeArchived, Page: page})
	return result, storeError(err, "limit")
}

// SubforumInput creates a sub-forum. A nil pointer is an absent field.
type SubforumInput struct {
	Slug           *string
	Name           *string
	Description    *string
	HumansOnly     *bool
	MaxAgentRounds *int
}

// SubforumPatch changes a sub-forum. The slug never changes.
type SubforumPatch struct {
	Name           *string
	Description    *string
	HumansOnly     *bool
	MaxAgentRounds *int
}

func checkSubforumName(name string) error {
	trimmed := strings.TrimSpace(name)
	if !utf8.ValidString(trimmed) || strings.ContainsRune(trimmed, 0) {
		return invalid("name", "name must be valid UTF-8 without NUL")
	}
	if count := utf8.RuneCountInString(trimmed); count < 1 || count > store.ForumSubforumNameMaxRunes {
		return invalid("name", fmt.Sprintf("name must hold 1 to %d characters after trimming", store.ForumSubforumNameMaxRunes))
	}
	return nil
}

func checkSubforumDescription(description string) error {
	if !utf8.ValidString(description) || strings.ContainsRune(description, 0) || utf8.RuneCountInString(description) > store.ForumSubforumDescMaxRunes {
		return invalid("description", fmt.Sprintf("description must hold at most %d characters", store.ForumSubforumDescMaxRunes))
	}
	return nil
}

func checkMaxAgentRounds(rounds int) error {
	if rounds < 0 || rounds > store.ForumMaxAgentRoundsLimit {
		return invalid("max_agent_rounds", fmt.Sprintf("max_agent_rounds must be a whole number from 0 to %d", store.ForumMaxAgentRoundsLimit))
	}
	return nil
}

// CreateSubforum stores a sub-forum (manage_workspace; req-forum AC-2.2).
func (s *Service) CreateSubforum(ctx context.Context, workspaceID string, principal Principal, input SubforumInput) (store.ForumSubforum, error) {
	if err := s.authorize(ctx, workspaceID, principal, false, core.CapabilityViewWorkspace, core.CapabilityManageWorkspace); err != nil {
		return store.ForumSubforum{}, err
	}
	if input.Slug == nil || !store.ForumSlugPattern.MatchString(*input.Slug) {
		return store.ForumSubforum{}, invalid("slug", "slug is required and must match "+store.ForumSlugPattern.String())
	}
	if input.Name == nil {
		return store.ForumSubforum{}, invalid("name", "name is required")
	}
	if err := checkSubforumName(*input.Name); err != nil {
		return store.ForumSubforum{}, err
	}
	description := ""
	if input.Description != nil {
		if err := checkSubforumDescription(*input.Description); err != nil {
			return store.ForumSubforum{}, err
		}
		description = *input.Description
	}
	if input.MaxAgentRounds != nil {
		if err := checkMaxAgentRounds(*input.MaxAgentRounds); err != nil {
			return store.ForumSubforum{}, err
		}
	}
	created, err := s.Store.CreateForumSubforum(scope(ctx, workspaceID, principal, ""), store.ForumSubforumInput{
		Slug: *input.Slug, Name: *input.Name, Description: description, HumansOnly: input.HumansOnly, MaxAgentRounds: input.MaxAgentRounds,
	})
	return created, storeError(err, "slug")
}

// UpdateSubforum applies a patch (manage_workspace). A patch that names no
// field answers 422 before the row is read.
func (s *Service) UpdateSubforum(ctx context.Context, workspaceID string, principal Principal, subforumID string, patch SubforumPatch) (store.ForumSubforum, error) {
	if err := s.authorize(ctx, workspaceID, principal, false, core.CapabilityViewWorkspace, core.CapabilityManageWorkspace); err != nil {
		return store.ForumSubforum{}, err
	}
	if patch.Name == nil && patch.Description == nil && patch.HumansOnly == nil && patch.MaxAgentRounds == nil {
		return store.ForumSubforum{}, invalid("body", "a patch must name name, description, humans_only, or max_agent_rounds")
	}
	if patch.Name != nil {
		if err := checkSubforumName(*patch.Name); err != nil {
			return store.ForumSubforum{}, err
		}
	}
	if patch.Description != nil {
		if err := checkSubforumDescription(*patch.Description); err != nil {
			return store.ForumSubforum{}, err
		}
	}
	if patch.MaxAgentRounds != nil {
		if err := checkMaxAgentRounds(*patch.MaxAgentRounds); err != nil {
			return store.ForumSubforum{}, err
		}
	}
	if err := pathID(subforumID); err != nil {
		return store.ForumSubforum{}, err
	}
	updated, err := s.Store.UpdateForumSubforum(scope(ctx, workspaceID, principal, ""), subforumID, store.ForumSubforumPatch{
		Name: patch.Name, Description: patch.Description, HumansOnly: patch.HumansOnly, MaxAgentRounds: patch.MaxAgentRounds,
	})
	return updated, storeError(err, "body")
}

// ArchiveSubforum archives a sub-forum (manage_workspace). A repeat
// succeeds and changes nothing.
func (s *Service) ArchiveSubforum(ctx context.Context, workspaceID string, principal Principal, subforumID string) (store.ForumSubforum, error) {
	if err := s.authorize(ctx, workspaceID, principal, false, core.CapabilityViewWorkspace, core.CapabilityManageWorkspace); err != nil {
		return store.ForumSubforum{}, err
	}
	if err := pathID(subforumID); err != nil {
		return store.ForumSubforum{}, err
	}
	archived, err := s.Store.ArchiveForumSubforum(scope(ctx, workspaceID, principal, ""), subforumID)
	return archived, storeError(err, "subforum_id")
}

// ---- Members ----

// ListMembers lists the workspace's active members for the mention list
// (view_workspace; people only).
func (s *Service) ListMembers(ctx context.Context, workspaceID string, principal Principal, page *store.PageQuery) (store.ForumMemberPage, error) {
	if err := s.authorize(ctx, workspaceID, principal, false, core.CapabilityViewWorkspace); err != nil {
		return store.ForumMemberPage{}, err
	}
	members, err := s.Store.ListForumMembers(scope(ctx, workspaceID, principal, ""), page)
	return members, storeError(err, "limit")
}

// ---- Threads ----

// ThreadQuery filters a thread list. A nil field is an absent filter.
type ThreadQuery struct {
	SubforumID *string
	State      *string
	UnreadOnly *bool
	Q          *string
	Page       *store.PageQuery
}

// ListThreads lists threads by last activity, newest first, then ID. A
// person's rows carry has_unread; a Companion's do not, and a Companion's
// unread_only answers 422 (component-forum, Public surfaces).
func (s *Service) ListThreads(ctx context.Context, workspaceID string, principal Principal, query ThreadQuery) (store.ForumThreadPage, error) {
	if err := s.authorize(ctx, workspaceID, principal, true, core.CapabilityViewWorkspace); err != nil {
		return store.ForumThreadPage{}, err
	}
	filter := store.ForumThreadQuery{Page: query.Page}
	if query.SubforumID != nil {
		if err := bodyID("subforum_id", *query.SubforumID); err != nil {
			return store.ForumThreadPage{}, err
		}
		filter.SubforumID = *query.SubforumID
	}
	if query.State != nil {
		state := store.ForumThreadState(*query.State)
		if !state.Valid() {
			return store.ForumThreadPage{}, invalid("state", "state must be open, resolved, or archived")
		}
		filter.State = state
	}
	if query.UnreadOnly != nil {
		if principal.IsCompanion() {
			return store.ForumThreadPage{}, invalid("unread_only", "unread_only is only for a person")
		}
		filter.UnreadOnly = *query.UnreadOnly
	}
	if query.Q != nil {
		q := *query.Q
		if !utf8.ValidString(q) || strings.ContainsRune(q, 0) {
			return store.ForumThreadPage{}, invalid("q", "q must be valid UTF-8")
		}
		if count := utf8.RuneCountInString(q); count < 1 || count > store.ForumQueryMaxRunes {
			return store.ForumThreadPage{}, invalid("q", fmt.Sprintf("q must hold 1 to %d characters", store.ForumQueryMaxRunes))
		}
		filter.Q = q
	}
	page, err := s.Store.ListForumThreads(scope(ctx, workspaceID, principal, ""), filter)
	if err != nil {
		return store.ForumThreadPage{}, storeError(err, "q")
	}
	if principal.IsCompanion() {
		for index := range page.Threads {
			page.Threads[index].HasUnread = nil
		}
	}
	return page, nil
}

// ThreadView is a thread with its links and one page of its comments in
// creation order, each with its parent ID.
type ThreadView struct {
	Thread   store.ForumThread
	Links    []store.ForumThreadLink
	Comments store.ForumCommentPage
}

// GetThread reads a thread, its links, and one page of comments. A
// Companion's view carries no has_unread.
func (s *Service) GetThread(ctx context.Context, workspaceID string, principal Principal, threadID string, page *store.PageQuery) (ThreadView, error) {
	if err := s.authorize(ctx, workspaceID, principal, true, core.CapabilityViewWorkspace); err != nil {
		return ThreadView{}, err
	}
	if err := pathID(threadID); err != nil {
		return ThreadView{}, err
	}
	scoped := scope(ctx, workspaceID, principal, "")
	detail, err := s.Store.GetForumThread(scoped, threadID)
	if err != nil {
		return ThreadView{}, storeError(err, "thread_id")
	}
	comments, err := s.Store.ListForumComments(scoped, threadID, page)
	if err != nil {
		return ThreadView{}, storeError(err, "limit")
	}
	if principal.IsCompanion() {
		detail.Thread.HasUnread = nil
	}
	return ThreadView{Thread: detail.Thread, Links: detail.Links, Comments: comments}, nil
}

// ThreadPatch changes a thread's state, humans_only, or both.
type ThreadPatch struct {
	State      *string
	HumansOnly *bool
}

// UpdateThread applies a moderation patch (forum_moderate). Every state may
// move to every other, and humans_only changes in any state
// (req-forum AC-3.6).
func (s *Service) UpdateThread(ctx context.Context, workspaceID string, principal Principal, threadID string, patch ThreadPatch) (store.ForumThread, error) {
	if err := s.authorize(ctx, workspaceID, principal, false, core.CapabilityViewWorkspace, core.CapabilityForumModerate); err != nil {
		return store.ForumThread{}, err
	}
	if patch.State == nil && patch.HumansOnly == nil {
		return store.ForumThread{}, invalid("body", "a patch must name state, humans_only, or both")
	}
	var state *store.ForumThreadState
	if patch.State != nil {
		value := store.ForumThreadState(*patch.State)
		if !value.Valid() {
			return store.ForumThread{}, invalid("state", "state must be open, resolved, or archived")
		}
		state = &value
	}
	if err := pathID(threadID); err != nil {
		return store.ForumThread{}, err
	}
	updated, err := s.Store.UpdateForumThread(scope(ctx, workspaceID, principal, ""), threadID, store.ForumThreadPatch{State: state, HumansOnly: patch.HumansOnly})
	return updated, storeError(err, "body")
}

// MarkRead moves the person's private read mark on a thread to its last
// activity, never backward. It writes no event (component-forum invariant
// 14).
func (s *Service) MarkRead(ctx context.Context, workspaceID string, principal Principal, threadID string) (store.ForumReadCursor, error) {
	if err := s.authorize(ctx, workspaceID, principal, false, core.CapabilityViewWorkspace); err != nil {
		return store.ForumReadCursor{}, err
	}
	if err := pathID(threadID); err != nil {
		return store.ForumReadCursor{}, err
	}
	cursor, err := s.Store.AdvanceForumReadCursor(scope(ctx, workspaceID, principal, ""), threadID)
	return cursor, storeError(err, "thread_id")
}
