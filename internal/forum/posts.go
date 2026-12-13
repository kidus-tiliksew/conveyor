package forum

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// ClaimInput names a work-order claim a post is made under. Both fields come
// together or neither does (component-forum invariant 5).
type ClaimInput struct {
	WorkOrderID *string
	SessionID   *string
}

func (c ClaimInput) named() bool { return c.WorkOrderID != nil || c.SessionID != nil }

// ThreadInput creates a thread. A nil pointer is an absent field.
type ThreadInput struct {
	SubforumID  *string
	Title       *string
	Body        *string
	HumansOnly  *bool
	Links       []store.ForumLinkInput
	AgentHandle *string
	Claim       ClaimInput
}

// CommentInput creates a comment on a thread.
type CommentInput struct {
	Body            *string
	ParentCommentID *string
	AgentHandle     *string
	Claim           ClaimInput
}

// checkClaim validates the claim pair's shape: both or neither, an order ID
// of 1 to 128 bytes, and a session ID of 1 to 256 bytes.
func checkClaim(claim ClaimInput) (*store.ForumClaim, error) {
	if !claim.named() {
		return nil, nil
	}
	if claim.WorkOrderID == nil {
		return nil, invalid("work_order_id", "work_order_id and session_id come together")
	}
	if claim.SessionID == nil {
		return nil, invalid("session_id", "work_order_id and session_id come together")
	}
	if err := bodyID("work_order_id", *claim.WorkOrderID); err != nil {
		return nil, err
	}
	session := *claim.SessionID
	if session == "" || len(session) > store.ForumSessionIDMaxBytes || !utf8.ValidString(session) || strings.ContainsRune(session, 0) {
		return nil, invalid("session_id", fmt.Sprintf("session_id must hold 1 to %d bytes", store.ForumSessionIDMaxBytes))
	}
	return &store.ForumClaim{WorkOrderID: *claim.WorkOrderID, SessionID: session}, nil
}

// checkText applies the size caps to the text as submitted, before
// redaction (component-forum invariant 6).
func checkText(kind string, title, body *string) error {
	if kind == store.ForumPostThread {
		if title == nil {
			return invalid("title", "title is required")
		}
		if err := store.CheckForumSubmittedText(kind, *title, "x"); err != nil {
			return invalid("title", fmt.Sprintf("title must hold 1 to %d characters after trimming", store.ForumTitleMaxRunes))
		}
	}
	if body == nil {
		return invalid("body", "body is required")
	}
	limit := store.ForumCommentBodyMaxBytes
	if kind == store.ForumPostThread {
		limit = store.ForumThreadBodyMaxBytes
	}
	if err := store.CheckForumSubmittedText(kind, "x", *body); err != nil {
		return invalid("body", fmt.Sprintf("body must be nonblank and at most %d bytes", limit))
	}
	return nil
}

// verifyHandle checks agent_handle (component-forum invariant 4): only a
// Companion connection that currently registers the handle in the
// workspace may name it. A person, OAuth, or another connection naming any
// handle, a malformed one included, is 403 forbidden. The store rechecks the
// roster under its lock.
func (s *Service) verifyHandle(ctx context.Context, workspaceID string, principal Principal, handle *string) (string, error) {
	if handle == nil {
		return "", nil
	}
	if !principal.IsCompanion() || s.Companions == nil || !store.CompanionHandlePattern.MatchString(*handle) {
		return "", forbidden()
	}
	agent, err := s.Companions.GetCompanionAgent(ctx, workspaceID, principal.CompanionID, *handle)
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrCompanionUnauthorized) || errors.Is(err, store.ErrCompanionValidation) {
		return "", forbidden()
	}
	if err != nil {
		return "", fmt.Errorf("read companion agent: %w", err)
	}
	if agent.CompanionID != principal.CompanionID || agent.Handle != *handle {
		return "", forbidden()
	}
	return *handle, nil
}

// verifyClaim checks that the principal holds the live claim it names, with
// the binding of component-mcp-protocol invariant 8, before the post is
// attempted. The store judges the same rule again under the work-order row
// lock, which is the check that counts.
func (s *Service) verifyClaim(ctx context.Context, workspaceID string, principal Principal, handle string, claim *store.ForumClaim) error {
	if claim == nil {
		return nil
	}
	if s.WorkOrders == nil {
		return forbidden()
	}
	scoped := scope(ctx, workspaceID, principal, handle)
	order, err := s.WorkOrders.GetWorkOrder(scoped, claim.WorkOrderID)
	if errors.Is(err, store.ErrNotFound) {
		return forbidden()
	}
	if err != nil {
		return fmt.Errorf("read claimed work order: %w", err)
	}
	row := &store.ForumClaimRow{WorkOrderID: order.ID, TaskID: order.TaskID, State: order.State, SessionID: order.SessionID, ClaimantID: order.ClaimantID,
		CompanionID: order.CompanionID, LeaseExpiresAt: order.LeaseExpiresAt, ExecutionDeadline: order.ExecutionDeadline}
	if err := store.JudgeForumClaim(principal.actor(handle), *claim, row, s.now()); err != nil {
		return forbidden()
	}
	return nil
}

// humansOnlyCheck is the store's locked post check of agent pacing
// (component-forum invariant 11; DEC-170(4)): an agent request, which is a
// Companion's or one that names a claim, may not post a thread into a
// humans_only sub-forum or a comment onto a humans_only thread.
func humansOnlyCheck(claimNamed bool) store.ForumPostCheck {
	return func(state store.ForumPostState) error {
		agent := state.Actor.Role == core.ActorCompanion || claimNamed || state.ClaimOriginated
		if !agent {
			return nil
		}
		switch state.Kind {
		case store.ForumPostThread:
			if state.Subforum.HumansOnly {
				return store.ErrForumThreadHumansOnly
			}
		case store.ForumPostComment:
			if state.Thread != nil && state.Thread.HumansOnly {
				return store.ErrForumThreadHumansOnly
			}
		}
		return nil
	}
}

// redactPost removes secrets from a title and body before storage and
// before mentions are read (component-forum invariant 6;
// req-security-boundaries REQ-3). Only the counts reach a log line.
func (s *Service) redactPost(ctx context.Context, title, body string) (string, string, error) {
	redactor, err := redact.WithSecrets(ctx, s.Secrets, nil)
	if err != nil {
		return "", "", fmt.Errorf("forum redaction unavailable: %w", err)
	}
	cleanTitle, titleStats := redactor.Redact(title)
	cleanBody, bodyStats := redactor.Redact(body)
	titleStats.Add(bodyStats)
	if titleStats.Total() > 0 {
		s.logf("forum post redacted: exact=%d encoded=%d pattern=%d entropy=%d", titleStats.Exact, titleStats.Encoded, titleStats.Pattern, titleStats.Entropy)
	}
	return cleanTitle, cleanBody, nil
}

// PostResult is a committed post: the store result the response is built
// from.
type PostResult = store.ForumPostResult

// CreateThread stores a thread (member or Companion forum_participate;
// req-forum AC-3.1 to AC-3.5). It judges the request in the order of
// component-forum State and failure, redacts the text, resolves mentions,
// commits the thread, and then, outside the commit, emits the wakeup and runs
// AfterForumPost.
func (s *Service) CreateThread(ctx context.Context, workspaceID string, principal Principal, input ThreadInput) (PostResult, error) {
	if err := s.authorize(ctx, workspaceID, principal, true, core.CapabilityViewWorkspace, core.CapabilityForumParticipate); err != nil {
		return PostResult{}, err
	}
	if input.SubforumID == nil {
		return PostResult{}, invalid("subforum_id", "subforum_id is required")
	}
	if err := bodyID("subforum_id", *input.SubforumID); err != nil {
		return PostResult{}, err
	}
	if err := checkText(store.ForumPostThread, input.Title, input.Body); err != nil {
		return PostResult{}, err
	}
	if len(input.Links) > store.ForumMaxInitialLinks {
		return PostResult{}, invalid("links", fmt.Sprintf("a thread starts with at most %d links", store.ForumMaxInitialLinks))
	}
	links := make([]store.ForumLinkInput, 0, len(input.Links))
	for _, link := range input.Links {
		normalized, err := store.NormalizeForumLinkInput(link)
		if err != nil {
			return PostResult{}, storeError(err, "links")
		}
		links = append(links, normalized)
	}
	claim, err := checkClaim(input.Claim)
	if err != nil {
		return PostResult{}, err
	}
	agentRequest := principal.IsCompanion() || claim != nil
	if agentRequest && input.HumansOnly != nil {
		return PostResult{}, invalid("humans_only", "an agent request may not set humans_only")
	}
	handle, err := s.verifyHandle(ctx, workspaceID, principal, input.AgentHandle)
	if err != nil {
		return PostResult{}, err
	}
	if err := s.verifyClaim(ctx, workspaceID, principal, handle, claim); err != nil {
		return PostResult{}, err
	}
	title, body, err := s.redactPost(ctx, *input.Title, *input.Body)
	if err != nil {
		return PostResult{}, err
	}
	scoped := scope(ctx, workspaceID, principal, handle)
	users, handles, err := s.resolveMentions(scoped, workspaceID, body)
	if err != nil {
		return PostResult{}, err
	}
	result, err := s.Store.CreateForumThread(scoped, store.ForumThreadInput{
		SubforumID: *input.SubforumID, Title: title, Body: body, HumansOnly: input.HumansOnly, Links: links,
		MentionedUserIDs: users, MentionedHandles: handles, Claim: claim,
	}, humansOnlyCheck(claim != nil))
	if err != nil {
		return PostResult{}, storeError(err, "subforum_id")
	}
	s.afterPost(ctx, principal, handle, result)
	return result, nil
}

// CreateComment stores a comment on a thread (member or Companion
// forum_participate; req-forum AC-3.2 to AC-3.6).
func (s *Service) CreateComment(ctx context.Context, workspaceID string, principal Principal, threadID string, input CommentInput) (PostResult, error) {
	if err := s.authorize(ctx, workspaceID, principal, true, core.CapabilityViewWorkspace, core.CapabilityForumParticipate); err != nil {
		return PostResult{}, err
	}
	if err := checkText(store.ForumPostComment, nil, input.Body); err != nil {
		return PostResult{}, err
	}
	parent := ""
	if input.ParentCommentID != nil {
		if err := bodyID("parent_comment_id", *input.ParentCommentID); err != nil {
			return PostResult{}, err
		}
		parent = *input.ParentCommentID
	}
	claim, err := checkClaim(input.Claim)
	if err != nil {
		return PostResult{}, err
	}
	if err := pathID(threadID); err != nil {
		return PostResult{}, err
	}
	if _, err := s.Store.GetForumThread(scope(ctx, workspaceID, principal, ""), threadID); err != nil {
		return PostResult{}, storeError(err, "thread_id")
	}
	handle, err := s.verifyHandle(ctx, workspaceID, principal, input.AgentHandle)
	if err != nil {
		return PostResult{}, err
	}
	if err := s.verifyClaim(ctx, workspaceID, principal, handle, claim); err != nil {
		return PostResult{}, err
	}
	_, body, err := s.redactPost(ctx, "", *input.Body)
	if err != nil {
		return PostResult{}, err
	}
	scoped := scope(ctx, workspaceID, principal, handle)
	users, handles, err := s.resolveMentions(scoped, workspaceID, body)
	if err != nil {
		return PostResult{}, err
	}
	result, err := s.Store.CreateForumComment(scoped, store.ForumCommentInput{
		ThreadID: threadID, ParentCommentID: parent, Body: body, MentionedUserIDs: users, MentionedHandles: handles, Claim: claim,
	}, humansOnlyCheck(claim != nil))
	if err != nil {
		return PostResult{}, storeError(err, "parent_comment_id")
	}
	s.afterPost(ctx, principal, handle, result)
	return result, nil
}
