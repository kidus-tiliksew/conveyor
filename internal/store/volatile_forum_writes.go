package store

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

var _ ForumStore = (*volatileMemory)(nil)

// forumState holds the Forum tables under the memory mutex
// (component-forum; component-persistence). Every map is keyed by workspace
// and row ID, as each table's primary key is, so an ID from another
// workspace names no row. One mutex covers every judgment, count, staged
// change, audit, and read mark of a write, and a write publishes its rows
// only after its last fallible step.
type forumState struct {
	subforums map[memoryScopedKey]ForumSubforum
	threads   map[memoryScopedKey]ForumThread
	comments  map[memoryScopedKey]ForumComment
	links     map[memoryScopedKey]ForumThreadLink
	cursors   map[forumCursorKey]time.Time
}

type forumCursorKey struct {
	workspace, threadID, userID string
}

func newForumState() forumState {
	return forumState{
		subforums: map[memoryScopedKey]ForumSubforum{},
		threads:   map[memoryScopedKey]ForumThread{},
		comments:  map[memoryScopedKey]ForumComment{},
		links:     map[memoryScopedKey]ForumThreadLink{},
		cursors:   map[forumCursorKey]time.Time{},
	}
}

// seedForumSubforumsLocked inserts each default slug the workspace does not
// hold yet. It never resets a renamed, reconfigured, or archived default
// (req-forum AC-2.1; component-forum invariant 2).
func (m *volatileMemory) seedForumSubforumsLocked(workspaceID string, now time.Time) {
	held := map[string]bool{}
	for key, subforum := range m.forum.subforums {
		if key.workspace == workspaceID {
			held[subforum.Slug] = true
		}
	}
	for _, subforum := range ForumDefaultSubforums(workspaceID, now) {
		key := memoryScopedKey{workspace: workspaceID, id: subforum.ID}
		if _, taken := m.forum.subforums[key]; held[subforum.Slug] || taken {
			continue
		}
		m.forum.subforums[key] = subforum
	}
}

func (m *volatileMemory) forumAuditLocked(ctx context.Context, workspaceID, kind string, actor core.Actor, at time.Time, audit ForumEventAudit) {
	m.workspaceEventLocked(ctx, workspaceID, ForumAuditEvent(kind, workspaceID, actor, at, audit))
}

func (m *volatileMemory) forumSlugTakenLocked(workspaceID, slug string) bool {
	for key, subforum := range m.forum.subforums {
		if key.workspace == workspaceID && subforum.Slug == slug {
			return true
		}
	}
	return false
}

// CreateForumSubforum implements ForumStore.
func (m *volatileMemory) CreateForumSubforum(ctx context.Context, input ForumSubforumInput) (ForumSubforum, error) {
	actor, err := RequireActor(ctx)
	if err != nil {
		return ForumSubforum{}, err
	}
	workspaceID, err := ForumWorkspace(ctx)
	if err != nil {
		return ForumSubforum{}, err
	}
	subforum, err := NormalizeForumSubforumInput(workspaceID, input, time.Now())
	if err != nil {
		return ForumSubforum{}, err
	}
	m.lock()
	defer m.unlock()
	if m.forumSlugTakenLocked(workspaceID, subforum.Slug) {
		return ForumSubforum{}, ErrForumSlugConflict
	}
	m.forum.subforums[memoryScopedKey{workspace: workspaceID, id: subforum.ID}] = subforum
	m.forumAuditLocked(ctx, workspaceID, ForumSubforumCreatedEvent, actor, subforum.CreatedAt, ForumEventAudit{SubforumID: subforum.ID})
	return CloneForumSubforum(subforum), nil
}

// UpdateForumSubforum implements ForumStore.
func (m *volatileMemory) UpdateForumSubforum(ctx context.Context, subforumID string, patch ForumSubforumPatch) (ForumSubforum, error) {
	actor, err := RequireActor(ctx)
	if err != nil {
		return ForumSubforum{}, err
	}
	workspaceID, err := ForumWorkspace(ctx)
	if err != nil {
		return ForumSubforum{}, err
	}
	if subforumID, err = ForumPathID("sub-forum", subforumID); err != nil {
		return ForumSubforum{}, err
	}
	m.lock()
	defer m.unlock()
	key := memoryScopedKey{workspace: workspaceID, id: subforumID}
	current, ok := m.forum.subforums[key]
	if !ok {
		return ForumSubforum{}, fmt.Errorf("%w: forum sub-forum", ErrNotFound)
	}
	next, changed, err := ApplyForumSubforumPatch(current, patch, time.Now())
	if err != nil {
		return ForumSubforum{}, err
	}
	if len(changed) == 0 {
		return CloneForumSubforum(current), nil
	}
	m.forum.subforums[key] = next
	m.forumAuditLocked(ctx, workspaceID, ForumSubforumUpdatedEvent, actor, next.UpdatedAt, ForumEventAudit{SubforumID: next.ID, ChangedFields: changed})
	return CloneForumSubforum(next), nil
}

// ArchiveForumSubforum implements ForumStore.
func (m *volatileMemory) ArchiveForumSubforum(ctx context.Context, subforumID string) (ForumSubforum, error) {
	actor, err := RequireActor(ctx)
	if err != nil {
		return ForumSubforum{}, err
	}
	workspaceID, err := ForumWorkspace(ctx)
	if err != nil {
		return ForumSubforum{}, err
	}
	if subforumID, err = ForumPathID("sub-forum", subforumID); err != nil {
		return ForumSubforum{}, err
	}
	m.lock()
	defer m.unlock()
	key := memoryScopedKey{workspace: workspaceID, id: subforumID}
	current, ok := m.forum.subforums[key]
	if !ok {
		return ForumSubforum{}, fmt.Errorf("%w: forum sub-forum", ErrNotFound)
	}
	if current.Archived() {
		return CloneForumSubforum(current), nil
	}
	now := ForumTime(time.Now())
	next := CloneForumSubforum(current)
	next.ArchivedAt, next.UpdatedAt = &now, now
	m.forum.subforums[key] = next
	m.forumAuditLocked(ctx, workspaceID, ForumSubforumArchivedEvent, actor, now, ForumEventAudit{SubforumID: next.ID})
	return CloneForumSubforum(next), nil
}

// forumClaimLocked reads the work order a claim names in the workspace.
func (m *volatileMemory) forumClaimLocked(workspaceID, workOrderID string) *ForumClaimRow {
	order, ok := m.workOrders[workOrderID]
	if !ok || m.tasks[order.TaskID].Workspace != workspaceID {
		return nil
	}
	return &ForumClaimRow{WorkOrderID: order.ID, TaskID: order.TaskID, State: order.State, SessionID: order.SessionID, ClaimantID: order.ClaimantID,
		CompanionID: order.CompanionID, LeaseExpiresAt: order.LeaseExpiresAt, ExecutionDeadline: order.ExecutionDeadline}
}

func (m *volatileMemory) forumClaimPostsLocked(workspaceID, workOrderID string) int {
	count := 0
	for key, thread := range m.forum.threads {
		if key.workspace == workspaceID && thread.OriginWorkOrderID == workOrderID {
			count++
		}
	}
	for key, comment := range m.forum.comments {
		if key.workspace == workspaceID && comment.OriginWorkOrderID == workOrderID {
			count++
		}
	}
	return count
}

func (m *volatileMemory) forumThreadLinksLocked(workspaceID, threadID string) []ForumThreadLink {
	var out []ForumThreadLink
	for key, link := range m.forum.links {
		if key.workspace == workspaceID && link.ThreadID == threadID {
			out = append(out, link)
		}
	}
	SortForumLinks(out)
	if out == nil {
		out = []ForumThreadLink{}
	}
	return out
}

// forumTargetExistsLocked checks a link target in the workspace: an entity
// row of the kind, or the repository of a repo_path. The path itself is not
// checked (component-forum invariant 12).
func (m *volatileMemory) forumTargetExistsLocked(workspaceID string, link ForumLinkTuple) bool {
	key := memoryScopedKey{workspace: workspaceID, id: link.TargetRef}
	switch link.TargetKind {
	case ForumLinkTask:
		task, ok := m.tasks[link.TargetRef]
		return ok && task.Workspace == workspaceID
	case ForumLinkRequirement:
		_, ok := m.requirements[key]
		return ok
	case ForumLinkSystemDesign:
		_, ok := m.systemDesigns[key]
		return ok
	case ForumLinkDecision:
		_, ok := m.decisions[key]
		return ok
	case ForumLinkFeedbackReport:
		_, ok := m.feedbackReportState.byID[key]
		return ok
	case ForumLinkRepoPath:
		_, ok := m.repositories[workspaceID][ForumRepoPathRepo(link.TargetRef)]
		return ok
	}
	return false
}

func (m *volatileMemory) forumCheckTargetsLocked(workspaceID string, links []ForumThreadLink) error {
	for _, link := range links {
		if !m.forumTargetExistsLocked(workspaceID, link.Tuple()) {
			return forumInvalid("link target %s does not exist in the workspace", link.TargetKind)
		}
	}
	return nil
}

func (m *volatileMemory) forumHandleRegisteredLocked(workspaceID string, actor core.Actor) bool {
	if actor.Role != core.ActorCompanion || actor.AgentHandle == "" {
		return false
	}
	holder, ok := m.companions.activeHandles[memoryScopedKey{workspace: workspaceID, id: actor.AgentHandle}]
	return ok && holder == actor.CompanionID
}

// advanceForumCursorLocked moves a person's read mark to at, never back.
func (m *volatileMemory) advanceForumCursorLocked(workspaceID, threadID, userID string, at time.Time) time.Time {
	key := forumCursorKey{workspaceID, threadID, userID}
	if prior, ok := m.forum.cursors[key]; ok && !prior.Before(at) {
		return prior
	}
	m.forum.cursors[key] = at
	return at
}

// CreateForumThread implements ForumStore.
func (m *volatileMemory) CreateForumThread(ctx context.Context, input ForumThreadInput, check ForumPostCheck) (ForumPostResult, error) {
	actor, err := RequireActor(ctx)
	if err != nil {
		return ForumPostResult{}, err
	}
	workspaceID, err := ForumWorkspace(ctx)
	if err != nil {
		return ForumPostResult{}, err
	}
	author, err := ForumAuthorOf(actor)
	if err != nil {
		return ForumPostResult{}, err
	}
	input, err = NormalizeForumThreadInput(input)
	if err != nil {
		return ForumPostResult{}, err
	}
	threadID, err := NewForumID(ForumThreadIDPrefix)
	if err != nil {
		return ForumPostResult{}, err
	}
	m.lock()
	defer m.unlock()
	now := ForumTime(time.Now())
	subforum, ok := m.forum.subforums[memoryScopedKey{workspace: workspaceID, id: input.SubforumID}]
	if !ok {
		return ForumPostResult{}, forumInvalid("subforum_id names no sub-forum of the workspace")
	}
	state := ForumPostState{Kind: ForumPostThread, Actor: actor, Subforum: subforum}
	var claimErr error
	if input.Claim != nil {
		row := m.forumClaimLocked(workspaceID, input.Claim.WorkOrderID)
		claimErr = JudgeForumClaim(actor, *input.Claim, row, now)
		if claimErr == nil {
			state.ClaimOriginated, state.ClaimTaskID = true, row.TaskID
		}
	}
	handleErr := JudgeForumHandle(actor, m.forumHandleRegisteredLocked(workspaceID, actor))
	if err := JudgeForumPost(state, claimErr, handleErr, check, func() (int, error) {
		return m.forumClaimPostsLocked(workspaceID, input.Claim.WorkOrderID), nil
	}); err != nil {
		return ForumPostResult{}, err
	}
	if err := CheckForumMentionCount(input.MentionedUserIDs, input.MentionedHandles); err != nil {
		return ForumPostResult{}, err
	}
	links, err := PlanForumLinks(workspaceID, threadID, actor.ID, nil, ForumPostLinkTuples(input.Links, state.ClaimTaskID), now)
	if err != nil {
		return ForumPostResult{}, err
	}
	// Every initial link shares one creation time, so the read order is by
	// ID; the result returns them in that order (component-forum, Public
	// surfaces).
	SortForumLinks(links)
	if err := m.forumCheckTargetsLocked(workspaceID, links); err != nil {
		return ForumPostResult{}, err
	}
	humansOnly := subforum.HumansOnly
	if input.HumansOnly != nil {
		humansOnly = *input.HumansOnly
	}
	thread := ForumThread{ID: threadID, WorkspaceID: workspaceID, SubforumID: subforum.ID, Title: input.Title, Body: input.Body, State: ForumThreadOpen,
		HumansOnly: humansOnly, Author: author, MentionedUsers: ForumMentionsOf(input.MentionedUserIDs, nil), MentionedHandles: slices.Clone(input.MentionedHandles),
		LastActivityAt: now, CreatedAt: now, UpdatedAt: now}
	if state.ClaimOriginated {
		thread.OriginWorkOrderID = input.Claim.WorkOrderID
	}
	m.forum.threads[memoryScopedKey{workspace: workspaceID, id: thread.ID}] = CloneForumThread(thread)
	linkIDs := make([]string, 0, len(links))
	for _, link := range links {
		m.forum.links[memoryScopedKey{workspace: workspaceID, id: link.ID}] = link
		linkIDs = append(linkIDs, link.ID)
	}
	if userID, person := ForumPerson(actor); person {
		m.advanceForumCursorLocked(workspaceID, thread.ID, userID, now)
		unread := false
		thread.HasUnread = &unread
	}
	m.forumAuditLocked(ctx, workspaceID, ForumThreadCreatedEvent, actor, now, ForumEventAudit{SubforumID: subforum.ID, ThreadID: thread.ID, LinkIDs: linkIDs, TaskID: state.ClaimTaskID, OriginWorkOrderID: thread.OriginWorkOrderID})
	result := ForumPostResult{Kind: ForumPostThread, WorkspaceID: workspaceID, Thread: m.forumResolveThreadLocked(workspaceID, thread), Links: CloneForumLinks(links), MaxAgentRounds: subforum.MaxAgentRounds, MentionedUserIDs: slices.Clone(input.MentionedUserIDs)}
	if result.Links == nil {
		result.Links = []ForumThreadLink{}
	}
	return result, nil
}

// forumParentDepthLocked walks a parent chain in the thread and returns the
// depth the new reply would have. A missing, foreign, or wrong-thread parent,
// or a reply deeper than 32, is ErrForumValidation (component-forum
// invariant 3).
func forumReplyDepth(parentID, threadID string, lookup func(string) (ForumComment, bool)) error {
	if parentID == "" {
		return nil
	}
	depth := 1
	for id := parentID; id != ""; {
		parent, ok := lookup(id)
		if !ok || parent.ThreadID != threadID {
			return forumInvalid("parent_comment_id names no comment of this thread")
		}
		depth++
		if depth > ForumMaxCommentDepth {
			return forumInvalid("a reply may be at most %d levels deep", ForumMaxCommentDepth)
		}
		id = parent.ParentCommentID
	}
	return nil
}

// CreateForumComment implements ForumStore.
func (m *volatileMemory) CreateForumComment(ctx context.Context, input ForumCommentInput, check ForumPostCheck) (ForumPostResult, error) {
	actor, err := RequireActor(ctx)
	if err != nil {
		return ForumPostResult{}, err
	}
	workspaceID, err := ForumWorkspace(ctx)
	if err != nil {
		return ForumPostResult{}, err
	}
	author, err := ForumAuthorOf(actor)
	if err != nil {
		return ForumPostResult{}, err
	}
	if input.ThreadID, err = ForumPathID("thread", input.ThreadID); err != nil {
		return ForumPostResult{}, err
	}
	input, err = NormalizeForumCommentInput(input)
	if err != nil {
		return ForumPostResult{}, err
	}
	commentID, err := NewForumID(ForumCommentIDPrefix)
	if err != nil {
		return ForumPostResult{}, err
	}
	m.lock()
	defer m.unlock()
	threadKey := memoryScopedKey{workspace: workspaceID, id: input.ThreadID}
	thread, ok := m.forum.threads[threadKey]
	if !ok {
		return ForumPostResult{}, fmt.Errorf("%w: forum thread", ErrNotFound)
	}
	subforum := m.forum.subforums[memoryScopedKey{workspace: workspaceID, id: thread.SubforumID}]
	now := ForumTime(time.Now())
	locked := CloneForumThread(thread)
	state := ForumPostState{Kind: ForumPostComment, Actor: actor, Subforum: subforum, Thread: &locked}
	var claimErr error
	if input.Claim != nil {
		row := m.forumClaimLocked(workspaceID, input.Claim.WorkOrderID)
		claimErr = JudgeForumClaim(actor, *input.Claim, row, now)
		if claimErr == nil {
			state.ClaimOriginated, state.ClaimTaskID = true, row.TaskID
		}
	}
	handleErr := JudgeForumHandle(actor, m.forumHandleRegisteredLocked(workspaceID, actor))
	if err := JudgeForumPost(state, claimErr, handleErr, check, func() (int, error) {
		return m.forumClaimPostsLocked(workspaceID, input.Claim.WorkOrderID), nil
	}); err != nil {
		return ForumPostResult{}, err
	}
	if err := forumReplyDepth(input.ParentCommentID, thread.ID, func(id string) (ForumComment, bool) {
		comment, ok := m.forum.comments[memoryScopedKey{workspace: workspaceID, id: id}]
		return comment, ok
	}); err != nil {
		return ForumPostResult{}, err
	}
	if err := CheckForumMentionCount(input.MentionedUserIDs, input.MentionedHandles); err != nil {
		return ForumPostResult{}, err
	}
	links, err := PlanForumLinks(workspaceID, thread.ID, actor.ID, m.forumThreadLinksLocked(workspaceID, thread.ID), ForumPostLinkTuples(nil, state.ClaimTaskID), now)
	if err != nil {
		return ForumPostResult{}, err
	}
	if err := m.forumCheckTargetsLocked(workspaceID, links); err != nil {
		return ForumPostResult{}, err
	}
	at := ForumNextActivity(thread.LastActivityAt, now)
	comment := ForumComment{ID: commentID, WorkspaceID: workspaceID, ThreadID: thread.ID, ParentCommentID: input.ParentCommentID, Body: input.Body, Author: author,
		MentionedUsers: ForumMentionsOf(input.MentionedUserIDs, nil), MentionedHandles: slices.Clone(input.MentionedHandles), CreatedAt: at}
	if state.ClaimOriginated {
		comment.OriginWorkOrderID = input.Claim.WorkOrderID
	}
	next := CloneForumThread(thread)
	next.CommentCount++
	next.LastActivityAt, next.UpdatedAt = at, at
	m.forum.comments[memoryScopedKey{workspace: workspaceID, id: comment.ID}] = CloneForumComment(comment)
	m.forum.threads[threadKey] = next
	linkIDs := make([]string, 0, len(links))
	for _, link := range links {
		m.forum.links[memoryScopedKey{workspace: workspaceID, id: link.ID}] = link
		linkIDs = append(linkIDs, link.ID)
	}
	if userID, person := ForumPerson(actor); person {
		m.advanceForumCursorLocked(workspaceID, thread.ID, userID, at)
	}
	m.forumAuditLocked(ctx, workspaceID, ForumCommentCreatedEvent, actor, at, ForumEventAudit{SubforumID: thread.SubforumID, ThreadID: thread.ID, CommentID: comment.ID, ParentCommentID: comment.ParentCommentID, LinkIDs: linkIDs, TaskID: state.ClaimTaskID, OriginWorkOrderID: comment.OriginWorkOrderID})
	resolvedComment := m.forumResolveCommentLocked(workspaceID, comment)
	result := ForumPostResult{Kind: ForumPostComment, WorkspaceID: workspaceID, Thread: m.forumResolveThreadLocked(workspaceID, m.forumWithUnreadLocked(ctx, workspaceID, next)), Comment: &resolvedComment,
		Links: CloneForumLinks(links), MaxAgentRounds: subforum.MaxAgentRounds, MentionedUserIDs: slices.Clone(input.MentionedUserIDs)}
	if result.Links == nil {
		result.Links = []ForumThreadLink{}
	}
	return result, nil
}

// UpdateForumThread implements ForumStore.
func (m *volatileMemory) UpdateForumThread(ctx context.Context, threadID string, patch ForumThreadPatch) (ForumThread, error) {
	actor, err := RequireActor(ctx)
	if err != nil {
		return ForumThread{}, err
	}
	workspaceID, err := ForumWorkspace(ctx)
	if err != nil {
		return ForumThread{}, err
	}
	if threadID, err = ForumPathID("thread", threadID); err != nil {
		return ForumThread{}, err
	}
	m.lock()
	defer m.unlock()
	key := memoryScopedKey{workspace: workspaceID, id: threadID}
	current, ok := m.forum.threads[key]
	if !ok {
		return ForumThread{}, fmt.Errorf("%w: forum thread", ErrNotFound)
	}
	next, changed, err := ApplyForumThreadPatch(current, patch, time.Now())
	if err != nil {
		return ForumThread{}, err
	}
	if len(changed) > 0 {
		m.forum.threads[key] = next
		m.forumAuditLocked(ctx, workspaceID, ForumThreadUpdatedEvent, actor, next.UpdatedAt, ForumEventAudit{SubforumID: next.SubforumID, ThreadID: next.ID, ChangedFields: changed})
	}
	return m.forumResolveThreadLocked(workspaceID, m.forumWithUnreadLocked(ctx, workspaceID, next)), nil
}

// AddForumThreadLink implements ForumStore.
func (m *volatileMemory) AddForumThreadLink(ctx context.Context, threadID string, input ForumLinkInput) (ForumThreadLink, bool, error) {
	actor, err := RequireActor(ctx)
	if err != nil {
		return ForumThreadLink{}, false, err
	}
	workspaceID, err := ForumWorkspace(ctx)
	if err != nil {
		return ForumThreadLink{}, false, err
	}
	if threadID, err = ForumPathID("thread", threadID); err != nil {
		return ForumThreadLink{}, false, err
	}
	if input, err = NormalizeForumLinkInput(input); err != nil {
		return ForumThreadLink{}, false, err
	}
	m.lock()
	defer m.unlock()
	thread, ok := m.forum.threads[memoryScopedKey{workspace: workspaceID, id: threadID}]
	if !ok {
		return ForumThreadLink{}, false, fmt.Errorf("%w: forum thread", ErrNotFound)
	}
	if thread.State == ForumThreadArchived {
		return ForumThreadLink{}, false, ErrForumThreadArchived
	}
	tuple := ForumLinkTuple{input.TargetKind, input.TargetRef, ForumRelationRelated}
	existing := m.forumThreadLinksLocked(workspaceID, threadID)
	for _, link := range existing {
		if link.Tuple() == tuple {
			return link, false, nil
		}
	}
	planned, err := PlanForumLinks(workspaceID, threadID, actor.ID, existing, []ForumLinkTuple{tuple}, time.Now())
	if err != nil {
		return ForumThreadLink{}, false, err
	}
	if err := m.forumCheckTargetsLocked(workspaceID, planned); err != nil {
		return ForumThreadLink{}, false, err
	}
	link := planned[0]
	m.forum.links[memoryScopedKey{workspace: workspaceID, id: link.ID}] = link
	m.forumAuditLocked(ctx, workspaceID, ForumLinkAddedEvent, actor, link.CreatedAt, ForumEventAudit{SubforumID: thread.SubforumID, ThreadID: threadID, LinkIDs: []string{link.ID}})
	return link, true, nil
}

// RemoveForumThreadLink implements ForumStore.
func (m *volatileMemory) RemoveForumThreadLink(ctx context.Context, threadID, linkID string) error {
	actor, err := RequireActor(ctx)
	if err != nil {
		return err
	}
	workspaceID, err := ForumWorkspace(ctx)
	if err != nil {
		return err
	}
	if threadID, err = ForumPathID("thread", threadID); err != nil {
		return err
	}
	if linkID, err = ForumPathID("link", linkID); err != nil {
		return err
	}
	m.lock()
	defer m.unlock()
	thread, ok := m.forum.threads[memoryScopedKey{workspace: workspaceID, id: threadID}]
	if !ok {
		return fmt.Errorf("%w: forum thread", ErrNotFound)
	}
	key := memoryScopedKey{workspace: workspaceID, id: linkID}
	link, ok := m.forum.links[key]
	if !ok || link.ThreadID != threadID {
		return fmt.Errorf("%w: forum link", ErrNotFound)
	}
	if thread.State == ForumThreadArchived {
		return ErrForumThreadArchived
	}
	delete(m.forum.links, key)
	m.forumAuditLocked(ctx, workspaceID, ForumLinkRemovedEvent, actor, time.Now(), ForumEventAudit{SubforumID: thread.SubforumID, ThreadID: threadID, LinkIDs: []string{linkID}})
	return nil
}

// RecordForumGraduation implements ForumStore.
func (m *volatileMemory) RecordForumGraduation(ctx context.Context, threadID string, input ForumGraduationInput) (ForumGraduationResult, error) {
	actor, err := RequireActor(ctx)
	if err != nil {
		return ForumGraduationResult{}, err
	}
	workspaceID, err := ForumWorkspace(ctx)
	if err != nil {
		return ForumGraduationResult{}, err
	}
	if threadID, err = ForumPathID("thread", threadID); err != nil {
		return ForumGraduationResult{}, err
	}
	if input, err = NormalizeForumGraduation(input); err != nil {
		return ForumGraduationResult{}, err
	}
	m.lock()
	defer m.unlock()
	thread, ok := m.forum.threads[memoryScopedKey{workspace: workspaceID, id: threadID}]
	if !ok {
		return ForumGraduationResult{}, fmt.Errorf("%w: forum thread", ErrNotFound)
	}
	existing := m.forumThreadLinksLocked(workspaceID, threadID)
	detail := func() ForumThreadDetail {
		return ForumThreadDetail{Thread: m.forumResolveThreadLocked(workspaceID, m.forumWithUnreadLocked(ctx, workspaceID, thread)), Links: m.forumThreadLinksLocked(workspaceID, threadID)}
	}
	for _, link := range existing {
		if link.Relation == ForumRelationGraduatedTask && link.IdempotencyKey == input.IdempotencyKey {
			if link.TargetRef != input.TaskID {
				return ForumGraduationResult{}, ErrForumIdempotencyConflict
			}
			return ForumGraduationResult{Detail: detail(), Link: link, Created: false}, nil
		}
	}
	if thread.State == ForumThreadArchived {
		return ForumGraduationResult{}, ErrForumThreadArchived
	}
	planned, err := PlanForumLinks(workspaceID, threadID, actor.ID, existing, []ForumLinkTuple{{ForumLinkTask, input.TaskID, ForumRelationGraduatedTask}}, time.Now())
	if err != nil {
		return ForumGraduationResult{}, err
	}
	if len(planned) == 0 {
		// The thread already holds this task's graduated_task link under
		// another key; a graduation under a new key may not repeat it.
		return ForumGraduationResult{}, ErrForumIdempotencyConflict
	}
	if err := m.forumCheckTargetsLocked(workspaceID, planned); err != nil {
		return ForumGraduationResult{}, err
	}
	link := planned[0]
	link.IdempotencyKey = input.IdempotencyKey
	m.forum.links[memoryScopedKey{workspace: workspaceID, id: link.ID}] = link
	m.forumAuditLocked(ctx, workspaceID, ForumThreadGraduatedEvent, actor, link.CreatedAt, ForumEventAudit{SubforumID: thread.SubforumID, ThreadID: threadID, LinkIDs: []string{link.ID}, TaskID: input.TaskID})
	return ForumGraduationResult{Detail: detail(), Link: link, Created: true}, nil
}

// AdvanceForumReadCursor implements ForumStore.
func (m *volatileMemory) AdvanceForumReadCursor(ctx context.Context, threadID string) (ForumReadCursor, error) {
	actor, err := RequireActor(ctx)
	if err != nil {
		return ForumReadCursor{}, err
	}
	workspaceID, err := ForumWorkspace(ctx)
	if err != nil {
		return ForumReadCursor{}, err
	}
	userID, person := ForumPerson(actor)
	if !person {
		return ForumReadCursor{}, forumInvalid("only a person has a read mark")
	}
	if threadID, err = ForumPathID("thread", threadID); err != nil {
		return ForumReadCursor{}, err
	}
	m.lock()
	defer m.unlock()
	thread, ok := m.forum.threads[memoryScopedKey{workspace: workspaceID, id: threadID}]
	if !ok {
		return ForumReadCursor{}, fmt.Errorf("%w: forum thread", ErrNotFound)
	}
	at := m.advanceForumCursorLocked(workspaceID, threadID, userID, thread.LastActivityAt)
	return ForumReadCursor{ThreadID: threadID, LastReadAt: at}, nil
}
