package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

func (m *volatileMemory) forumReadScope(ctx context.Context) (string, error) {
	return ForumWorkspace(ctx)
}

func (m *volatileMemory) forumUserNameLocked(userID string) string {
	return m.users[userID].DisplayName
}

// forumResolveAuthorLocked reads the names an author shows now: a person's
// display name, or a connection's current name, a revoked one's included.
func (m *volatileMemory) forumResolveAuthorLocked(workspaceID string, author ForumAuthor) ForumAuthor {
	switch author.ActorType {
	case ForumActorUser:
		author.DisplayName = m.forumUserNameLocked(author.UserID)
	case ForumActorCompanion:
		author.CompanionName = m.companions.connections[memoryScopedKey{workspace: workspaceID, id: author.CompanionID}].Name
	}
	return author
}

func (m *volatileMemory) forumResolveMentionsLocked(mentions []ForumMention) []ForumMention {
	out := make([]ForumMention, 0, len(mentions))
	for _, mention := range mentions {
		out = append(out, ForumMention{UserID: mention.UserID, DisplayName: m.forumUserNameLocked(mention.UserID)})
	}
	return out
}

func (m *volatileMemory) forumResolveThreadLocked(workspaceID string, thread ForumThread) ForumThread {
	thread = CloneForumThread(thread)
	thread.Author = m.forumResolveAuthorLocked(workspaceID, thread.Author)
	thread.MentionedUsers = m.forumResolveMentionsLocked(thread.MentionedUsers)
	return thread
}

func (m *volatileMemory) forumResolveCommentLocked(workspaceID string, comment ForumComment) ForumComment {
	comment = CloneForumComment(comment)
	comment.Author = m.forumResolveAuthorLocked(workspaceID, comment.Author)
	comment.MentionedUsers = m.forumResolveMentionsLocked(comment.MentionedUsers)
	return comment
}

// forumWithUnreadLocked sets has_unread for a person and clears it for any
// other reader (component-forum invariant 14).
func (m *volatileMemory) forumWithUnreadLocked(ctx context.Context, workspaceID string, thread ForumThread) ForumThread {
	thread = CloneForumThread(thread)
	thread.HasUnread = nil
	if userID, person := ForumPerson(ActorFromContext(ctx)); person {
		var mark *time.Time
		if at, ok := m.forum.cursors[forumCursorKey{workspaceID, thread.ID, userID}]; ok {
			mark = &at
		}
		unread := ForumHasUnread(mark, thread.LastActivityAt)
		thread.HasUnread = &unread
	}
	return thread
}

// ListForumSubforums implements ForumStore.
func (m *volatileMemory) ListForumSubforums(ctx context.Context, query ForumSubforumQuery) (ForumSubforumPage, error) {
	workspaceID, err := m.forumReadScope(ctx)
	if err != nil {
		return ForumSubforumPage{}, err
	}
	if err := CheckForumPage(query.Page); err != nil {
		return ForumSubforumPage{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var rows []ForumSubforum
	for key, subforum := range m.forum.subforums {
		if key.workspace == workspaceID && (query.IncludeArchived || !subforum.Archived()) {
			rows = append(rows, CloneForumSubforum(subforum))
		}
	}
	slices.SortFunc(rows, func(a, b ForumSubforum) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	start, end := ForumPageBounds(len(rows), query.Page)
	return ForumSubforumPage{Subforums: append([]ForumSubforum{}, rows[start:end]...), Total: len(rows)}, nil
}

// GetForumSubforum implements ForumStore.
func (m *volatileMemory) GetForumSubforum(ctx context.Context, subforumID string) (ForumSubforum, error) {
	workspaceID, err := m.forumReadScope(ctx)
	if err != nil {
		return ForumSubforum{}, err
	}
	if subforumID, err = ForumPathID("sub-forum", subforumID); err != nil {
		return ForumSubforum{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	subforum, ok := m.forum.subforums[memoryScopedKey{workspace: workspaceID, id: subforumID}]
	if !ok {
		return ForumSubforum{}, fmt.Errorf("%w: forum sub-forum", ErrNotFound)
	}
	return CloneForumSubforum(subforum), nil
}

// ListForumThreads implements ForumStore.
func (m *volatileMemory) ListForumThreads(ctx context.Context, query ForumThreadQuery) (ForumThreadPage, error) {
	workspaceID, err := m.forumReadScope(ctx)
	if err != nil {
		return ForumThreadPage{}, err
	}
	query, err = NormalizeForumThreadQuery(ActorFromContext(ctx), query)
	if err != nil {
		return ForumThreadPage{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var rows []ForumThread
	for key, thread := range m.forum.threads {
		if key.workspace != workspaceID || !ForumThreadMatches(thread, query) {
			continue
		}
		thread = m.forumWithUnreadLocked(ctx, workspaceID, thread)
		if query.UnreadOnly && (thread.HasUnread == nil || !*thread.HasUnread) {
			continue
		}
		rows = append(rows, thread)
	}
	slices.SortFunc(rows, func(a, b ForumThread) int {
		if c := b.LastActivityAt.Compare(a.LastActivityAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	start, end := ForumPageBounds(len(rows), query.Page)
	out := make([]ForumThread, 0, end-start)
	for _, thread := range rows[start:end] {
		thread.Body = ""
		out = append(out, m.forumResolveThreadLocked(workspaceID, thread))
	}
	return ForumThreadPage{Threads: out, Total: len(rows)}, nil
}

// GetForumThread implements ForumStore.
func (m *volatileMemory) GetForumThread(ctx context.Context, threadID string) (ForumThreadDetail, error) {
	workspaceID, err := m.forumReadScope(ctx)
	if err != nil {
		return ForumThreadDetail{}, err
	}
	if threadID, err = ForumPathID("thread", threadID); err != nil {
		return ForumThreadDetail{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	thread, ok := m.forum.threads[memoryScopedKey{workspace: workspaceID, id: threadID}]
	if !ok {
		return ForumThreadDetail{}, fmt.Errorf("%w: forum thread", ErrNotFound)
	}
	return ForumThreadDetail{Thread: m.forumResolveThreadLocked(workspaceID, m.forumWithUnreadLocked(ctx, workspaceID, thread)), Links: m.forumThreadLinksLocked(workspaceID, threadID)}, nil
}

// ListForumComments implements ForumStore.
func (m *volatileMemory) ListForumComments(ctx context.Context, threadID string, page *PageQuery) (ForumCommentPage, error) {
	workspaceID, err := m.forumReadScope(ctx)
	if err != nil {
		return ForumCommentPage{}, err
	}
	if threadID, err = ForumPathID("thread", threadID); err != nil {
		return ForumCommentPage{}, err
	}
	if err := CheckForumPage(page); err != nil {
		return ForumCommentPage{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if _, ok := m.forum.threads[memoryScopedKey{workspace: workspaceID, id: threadID}]; !ok {
		return ForumCommentPage{}, fmt.Errorf("%w: forum thread", ErrNotFound)
	}
	var rows []ForumComment
	for key, comment := range m.forum.comments {
		if key.workspace == workspaceID && comment.ThreadID == threadID {
			rows = append(rows, comment)
		}
	}
	slices.SortFunc(rows, func(a, b ForumComment) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	start, end := ForumPageBounds(len(rows), page)
	out := make([]ForumComment, 0, end-start)
	for _, comment := range rows[start:end] {
		out = append(out, m.forumResolveCommentLocked(workspaceID, comment))
	}
	return ForumCommentPage{Comments: out, Total: len(rows)}, nil
}

// CountForumClaimPosts implements ForumStore.
func (m *volatileMemory) CountForumClaimPosts(ctx context.Context, workOrderID string) (int, error) {
	workspaceID, err := m.forumReadScope(ctx)
	if err != nil {
		return 0, err
	}
	if workOrderID == "" || len(workOrderID) > ForumIDMaxBytes {
		return 0, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.forumClaimPostsLocked(workspaceID, workOrderID), nil
}

// ListForumThreadLinks implements ForumStore.
func (m *volatileMemory) ListForumThreadLinks(ctx context.Context, threadID string) ([]ForumThreadLink, error) {
	workspaceID, err := m.forumReadScope(ctx)
	if err != nil {
		return nil, err
	}
	if threadID, err = ForumPathID("thread", threadID); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if _, ok := m.forum.threads[memoryScopedKey{workspace: workspaceID, id: threadID}]; !ok {
		return nil, fmt.Errorf("%w: forum thread", ErrNotFound)
	}
	return m.forumThreadLinksLocked(workspaceID, threadID), nil
}

// GetForumThreadLink implements ForumStore.
func (m *volatileMemory) GetForumThreadLink(ctx context.Context, threadID, linkID string) (ForumThreadLink, error) {
	workspaceID, err := m.forumReadScope(ctx)
	if err != nil {
		return ForumThreadLink{}, err
	}
	if threadID, err = ForumPathID("thread", threadID); err != nil {
		return ForumThreadLink{}, err
	}
	if linkID, err = ForumPathID("link", linkID); err != nil {
		return ForumThreadLink{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	link, ok := m.forum.links[memoryScopedKey{workspace: workspaceID, id: linkID}]
	if !ok || link.ThreadID != threadID {
		return ForumThreadLink{}, fmt.Errorf("%w: forum link", ErrNotFound)
	}
	return link, nil
}

// GetForumGraduatedLink implements ForumStore.
func (m *volatileMemory) GetForumGraduatedLink(ctx context.Context, threadID, idempotencyKey string) (ForumThreadLink, error) {
	workspaceID, err := m.forumReadScope(ctx)
	if err != nil {
		return ForumThreadLink{}, err
	}
	if threadID, err = ForumPathID("thread", threadID); err != nil {
		return ForumThreadLink{}, err
	}
	if idempotencyKey == "" {
		return ForumThreadLink{}, fmt.Errorf("%w: forum graduation", ErrNotFound)
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for key, link := range m.forum.links {
		if key.workspace == workspaceID && link.ThreadID == threadID && link.Relation == ForumRelationGraduatedTask && link.IdempotencyKey == idempotencyKey {
			return link, nil
		}
	}
	return ForumThreadLink{}, fmt.Errorf("%w: forum graduation", ErrNotFound)
}

// ListForumMembers implements ForumStore.
func (m *volatileMemory) ListForumMembers(ctx context.Context, page *PageQuery) (ForumMemberPage, error) {
	workspaceID, err := m.forumReadScope(ctx)
	if err != nil {
		return ForumMemberPage{}, err
	}
	if err := CheckForumPage(page); err != nil {
		return ForumMemberPage{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var rows []ForumMember
	for key := range m.memberships {
		user, ok := m.users[key.id]
		if key.workspace != workspaceID || !ok || user.Status != "active" {
			continue
		}
		rows = append(rows, ForumMember{UserID: user.ID, DisplayName: user.DisplayName})
	}
	SortForumMembers(rows)
	start, end := ForumPageBounds(len(rows), page)
	return ForumMemberPage{Members: append([]ForumMember{}, rows[start:end]...), Total: len(rows)}, nil
}
