package singlestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/s2log"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

// Forum reads (component-forum; component-persistence). Every statement
// names the workspace. Statements run through backendRow and backendRows on
// the pool or a transaction, so every error crosses the translating
// boundary. The tables use binary collation, so ORDER BY and LOCATE compare
// bytes as Go does.

const forumSubforumColumns = `workspace_id, id, slug, name, description, humans_only, max_agent_rounds, archived_at, created_at, updated_at`

const forumThreadColumns = `t.workspace_id, t.id, t.subforum_id, t.title, t.body, t.state, t.humans_only, t.author_id, t.author_role,
t.companion_id, t.owner_user_id, t.agent_handle, t.mentioned_user_ids, t.mentioned_handles, t.origin_work_order_id,
t.last_activity_at, t.comment_count, t.created_at, t.updated_at`

const forumCommentColumns = `workspace_id, id, thread_id, parent_comment_id, body, author_id, author_role, companion_id, owner_user_id,
agent_handle, mentioned_user_ids, mentioned_handles, origin_work_order_id, created_at`

const forumLinkColumns = `workspace_id, id, thread_id, target_kind, target_ref, relation, created_by, idempotency_key, created_at`

type forumScanner interface{ Scan(...any) error }

func scanForumSubforum(row forumScanner) (store.ForumSubforum, error) {
	var subforum store.ForumSubforum
	var archivedAt sql.NullTime
	err := row.Scan(&subforum.WorkspaceID, &subforum.ID, &subforum.Slug, &subforum.Name, &subforum.Description, &subforum.HumansOnly,
		&subforum.MaxAgentRounds, &archivedAt, &subforum.CreatedAt, &subforum.UpdatedAt)
	if err != nil {
		return store.ForumSubforum{}, err
	}
	if archivedAt.Valid {
		at := archivedAt.Time.UTC()
		subforum.ArchivedAt = &at
	}
	subforum.CreatedAt, subforum.UpdatedAt = subforum.CreatedAt.UTC(), subforum.UpdatedAt.UTC()
	return subforum, nil
}

func forumAuthorOf(authorID, role string, companionID, ownerUserID, handle sql.NullString) store.ForumAuthor {
	author := store.ForumAuthor{ActorID: authorID, ActorRole: core.ActorRole(role)}
	if author.ActorRole == core.ActorCompanion {
		author.ActorType = store.ForumActorCompanion
		author.CompanionID, author.OwnerUserID, author.AgentHandle = companionID.String, ownerUserID.String, handle.String
		return author
	}
	author.ActorType = store.ForumActorUser
	author.UserID = strings.TrimPrefix(authorID, "user:")
	return author
}

func scanForumThread(row forumScanner, extra ...any) (store.ForumThread, error) {
	var thread store.ForumThread
	var state, role string
	var companionID, ownerUserID, handle, origin sql.NullString
	var users, handles []byte
	err := row.Scan(append([]any{&thread.WorkspaceID, &thread.ID, &thread.SubforumID, &thread.Title, &thread.Body, &state, &thread.HumansOnly,
		&thread.Author.ActorID, &role, &companionID, &ownerUserID, &handle, &users, &handles, &origin,
		&thread.LastActivityAt, &thread.CommentCount, &thread.CreatedAt, &thread.UpdatedAt}, extra...)...)
	if err != nil {
		return store.ForumThread{}, err
	}
	thread.State = store.ForumThreadState(state)
	thread.Author = forumAuthorOf(thread.Author.ActorID, role, companionID, ownerUserID, handle)
	ids, err := store.DecodeForumList(users)
	if err != nil {
		return store.ForumThread{}, err
	}
	thread.MentionedUsers = store.ForumMentionsOf(ids, nil)
	if thread.MentionedHandles, err = store.DecodeForumList(handles); err != nil {
		return store.ForumThread{}, err
	}
	thread.OriginWorkOrderID = origin.String
	thread.LastActivityAt, thread.CreatedAt, thread.UpdatedAt = thread.LastActivityAt.UTC(), thread.CreatedAt.UTC(), thread.UpdatedAt.UTC()
	return thread, nil
}

func scanForumComment(row forumScanner) (store.ForumComment, error) {
	var comment store.ForumComment
	var role string
	var parent, companionID, ownerUserID, handle, origin sql.NullString
	var users, handles []byte
	err := row.Scan(&comment.WorkspaceID, &comment.ID, &comment.ThreadID, &parent, &comment.Body, &comment.Author.ActorID, &role,
		&companionID, &ownerUserID, &handle, &users, &handles, &origin, &comment.CreatedAt)
	if err != nil {
		return store.ForumComment{}, err
	}
	comment.ParentCommentID = parent.String
	comment.Author = forumAuthorOf(comment.Author.ActorID, role, companionID, ownerUserID, handle)
	ids, err := store.DecodeForumList(users)
	if err != nil {
		return store.ForumComment{}, err
	}
	comment.MentionedUsers = store.ForumMentionsOf(ids, nil)
	if comment.MentionedHandles, err = store.DecodeForumList(handles); err != nil {
		return store.ForumComment{}, err
	}
	comment.OriginWorkOrderID = origin.String
	comment.CreatedAt = comment.CreatedAt.UTC()
	return comment, nil
}

func scanForumLink(row forumScanner) (store.ForumThreadLink, error) {
	var link store.ForumThreadLink
	var key sql.NullString
	err := row.Scan(&link.WorkspaceID, &link.ID, &link.ThreadID, &link.TargetKind, &link.TargetRef, &link.Relation, &link.CreatedBy, &key, &link.CreatedAt)
	link.IdempotencyKey = key.String
	link.CreatedAt = link.CreatedAt.UTC()
	return link, err
}

func forumLinksQ(ctx context.Context, exec s2log.Executor, workspaceID, threadID string) ([]store.ForumThreadLink, error) {
	rows, err := backendRows(ctx, exec, `SELECT `+forumLinkColumns+` FROM forum_thread_links WHERE workspace_id=? AND thread_id=? ORDER BY created_at, id`, workspaceID, threadID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	links := []store.ForumThreadLink{}
	for rows.Next() {
		link, err := scanForumLink(rows)
		if err != nil {
			return nil, err
		}
		links = append(links, link)
	}
	return links, rows.Err()
}

func forumPlaceholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func forumNamesQ(ctx context.Context, exec s2log.Executor, query string, args []any, into map[string]string) error {
	rows, err := backendRows(ctx, exec, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return err
		}
		into[id] = name
	}
	return rows.Err()
}

func uniqueForumIDs(ids []string) []any {
	seen := map[string]bool{}
	out := []any{}
	for _, id := range ids {
		if id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// resolveForumRecords reads the current names a batch of records shows in at
// most two statements and fills them in.
func resolveForumRecords(ctx context.Context, exec s2log.Executor, workspaceID string, threads []store.ForumThread, comments []store.ForumComment) error {
	var userIDs, companionIDs []string
	collect := func(author store.ForumAuthor, mentions []store.ForumMention) {
		switch author.ActorType {
		case store.ForumActorUser:
			userIDs = append(userIDs, author.UserID)
		case store.ForumActorCompanion:
			companionIDs = append(companionIDs, author.CompanionID)
		}
		for _, mention := range mentions {
			userIDs = append(userIDs, mention.UserID)
		}
	}
	for _, thread := range threads {
		collect(thread.Author, thread.MentionedUsers)
	}
	for _, comment := range comments {
		collect(comment.Author, comment.MentionedUsers)
	}
	users, companions := map[string]string{}, map[string]string{}
	if args := uniqueForumIDs(userIDs); len(args) > 0 {
		if err := forumNamesQ(ctx, exec, `SELECT id, display_name FROM users WHERE id IN (`+forumPlaceholders(len(args))+`)`, args, users); err != nil {
			return err
		}
	}
	if args := uniqueForumIDs(companionIDs); len(args) > 0 {
		if err := forumNamesQ(ctx, exec, `SELECT id, name FROM companion_connections WHERE workspace_id=? AND id IN (`+forumPlaceholders(len(args))+`)`, append([]any{workspaceID}, args...), companions); err != nil {
			return err
		}
	}
	resolve := func(author store.ForumAuthor) store.ForumAuthor {
		switch author.ActorType {
		case store.ForumActorUser:
			author.DisplayName = users[author.UserID]
		case store.ForumActorCompanion:
			author.CompanionName = companions[author.CompanionID]
		}
		return author
	}
	mentions := func(in []store.ForumMention) []store.ForumMention {
		out := make([]store.ForumMention, 0, len(in))
		for _, mention := range in {
			out = append(out, store.ForumMention{UserID: mention.UserID, DisplayName: users[mention.UserID]})
		}
		return out
	}
	for i := range threads {
		threads[i].Author, threads[i].MentionedUsers = resolve(threads[i].Author), mentions(threads[i].MentionedUsers)
	}
	for i := range comments {
		comments[i].Author, comments[i].MentionedUsers = resolve(comments[i].Author), mentions(comments[i].MentionedUsers)
	}
	return nil
}

func forumUnread(mark sql.NullTime, lastActivity time.Time) *bool {
	var at *time.Time
	if mark.Valid {
		value := mark.Time.UTC()
		at = &value
	}
	unread := store.ForumHasUnread(at, lastActivity)
	return &unread
}

// forumUnreadQ sets has_unread on thread for the context person.
func forumUnreadQ(ctx context.Context, exec s2log.Executor, thread *store.ForumThread) error {
	thread.HasUnread = nil
	userID, person := store.ForumPerson(store.ActorFromContext(ctx))
	if !person {
		return nil
	}
	var mark sql.NullTime
	err := backendRow(ctx, exec, `SELECT last_read_at FROM forum_read_cursors WHERE workspace_id=? AND thread_id=? AND user_id=?`, thread.WorkspaceID, thread.ID, userID).Scan(&mark)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	thread.HasUnread = forumUnread(mark, thread.LastActivityAt)
	return nil
}

// forumPageClause returns the LIMIT clause of an optional page.
func forumPageClause(page *store.PageQuery) (string, []any) {
	if page == nil {
		return "", nil
	}
	return ` LIMIT ? OFFSET ?`, []any{page.Limit, page.Offset}
}

// ListForumSubforums implements store.ForumStore.
func (s *Store) ListForumSubforums(ctx context.Context, query store.ForumSubforumQuery) (store.ForumSubforumPage, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListForumSubforums")
	workspaceID, err := store.ForumWorkspace(ctx)
	if err != nil {
		return store.ForumSubforumPage{}, err
	}
	if err := store.CheckForumPage(query.Page); err != nil {
		return store.ForumSubforumPage{}, err
	}
	filter := ` FROM forum_subforums WHERE workspace_id=? AND (? OR archived_at IS NULL)`
	page := store.ForumSubforumPage{Subforums: []store.ForumSubforum{}}
	if err := backendRow(ctx, s.db, `SELECT COUNT(*)`+filter, workspaceID, query.IncludeArchived).Scan(&page.Total); err != nil {
		return store.ForumSubforumPage{}, err
	}
	clause, args := forumPageClause(query.Page)
	rows, err := backendRows(ctx, s.db, `SELECT `+forumSubforumColumns+filter+` ORDER BY created_at, id`+clause, append([]any{workspaceID, query.IncludeArchived}, args...)...)
	if err != nil {
		return store.ForumSubforumPage{}, err
	}
	defer rows.Close()
	for rows.Next() {
		subforum, err := scanForumSubforum(rows)
		if err != nil {
			return store.ForumSubforumPage{}, err
		}
		page.Subforums = append(page.Subforums, subforum)
	}
	if err := rows.Err(); err != nil {
		return store.ForumSubforumPage{}, err
	}
	return page, nil
}

// GetForumSubforum implements store.ForumStore.
func (s *Store) GetForumSubforum(ctx context.Context, subforumID string) (store.ForumSubforum, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetForumSubforum")
	workspaceID, err := store.ForumWorkspace(ctx)
	if err != nil {
		return store.ForumSubforum{}, err
	}
	if subforumID, err = store.ForumPathID("sub-forum", subforumID); err != nil {
		return store.ForumSubforum{}, err
	}
	subforum, err := scanForumSubforum(backendRow(ctx, s.db, `SELECT `+forumSubforumColumns+` FROM forum_subforums WHERE workspace_id=? AND id=?`, workspaceID, subforumID))
	if errors.Is(err, sql.ErrNoRows) {
		return store.ForumSubforum{}, fmt.Errorf("%w: forum sub-forum", store.ErrNotFound)
	}
	return subforum, err
}

// ListForumThreads implements store.ForumStore. q is a literal,
// case-sensitive LOCATE over binary strings.
func (s *Store) ListForumThreads(ctx context.Context, query store.ForumThreadQuery) (store.ForumThreadPage, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListForumThreads")
	workspaceID, err := store.ForumWorkspace(ctx)
	if err != nil {
		return store.ForumThreadPage{}, err
	}
	actor := store.ActorFromContext(ctx)
	if query, err = store.NormalizeForumThreadQuery(actor, query); err != nil {
		return store.ForumThreadPage{}, err
	}
	userID, person := store.ForumPerson(actor)
	args := []any{userID, workspaceID}
	where := []string{"t.workspace_id=?"}
	if query.SubforumID != "" {
		where, args = append(where, "t.subforum_id=?"), append(args, query.SubforumID)
	}
	if query.State != "" {
		where, args = append(where, "t.state=?"), append(args, string(query.State))
	}
	if query.Q != "" {
		where = append(where, "(LOCATE(CAST(? AS BINARY), CAST(t.title AS BINARY)) > 0 OR LOCATE(CAST(? AS BINARY), CAST(t.body AS BINARY)) > 0)")
		args = append(args, query.Q, query.Q)
	}
	if query.UnreadOnly {
		where = append(where, "(rc.last_read_at IS NULL OR rc.last_read_at < t.last_activity_at)")
	}
	from := ` FROM forum_threads t LEFT JOIN forum_read_cursors rc ON rc.workspace_id=t.workspace_id AND rc.thread_id=t.id AND rc.user_id=? WHERE ` + strings.Join(where, " AND ")
	page := store.ForumThreadPage{Threads: []store.ForumThread{}}
	if err := backendRow(ctx, s.db, `SELECT COUNT(*)`+from, args...).Scan(&page.Total); err != nil {
		return store.ForumThreadPage{}, err
	}
	clause, pageArgs := forumPageClause(query.Page)
	// A list row carries no body (component-forum, Public surfaces), so the
	// projection reads none; the search predicate still reads t.body.
	listColumns := strings.Replace(forumThreadColumns, "t.body", "''", 1)
	rows, err := backendRows(ctx, s.db, `SELECT `+listColumns+`, rc.last_read_at`+from+` ORDER BY t.last_activity_at DESC, t.id`+clause, append(args, pageArgs...)...)
	if err != nil {
		return store.ForumThreadPage{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var mark sql.NullTime
		thread, err := scanForumThread(rows, &mark)
		if err != nil {
			return store.ForumThreadPage{}, err
		}
		thread.Body = ""
		if person {
			thread.HasUnread = forumUnread(mark, thread.LastActivityAt)
		}
		page.Threads = append(page.Threads, thread)
	}
	if err := rows.Err(); err != nil {
		return store.ForumThreadPage{}, err
	}
	if err := rows.Close(); err != nil {
		return store.ForumThreadPage{}, err
	}
	if err := resolveForumRecords(ctx, s.db, workspaceID, page.Threads, nil); err != nil {
		return store.ForumThreadPage{}, err
	}
	return page, nil
}

func forumDetailQ(ctx context.Context, exec s2log.Executor, workspaceID, threadID string) (store.ForumThreadDetail, error) {
	thread, err := scanForumThread(backendRow(ctx, exec, `SELECT `+forumThreadColumns+` FROM forum_threads t WHERE t.workspace_id=? AND t.id=?`, workspaceID, threadID))
	if errors.Is(err, sql.ErrNoRows) {
		return store.ForumThreadDetail{}, fmt.Errorf("%w: forum thread", store.ErrNotFound)
	}
	if err != nil {
		return store.ForumThreadDetail{}, err
	}
	if err := forumUnreadQ(ctx, exec, &thread); err != nil {
		return store.ForumThreadDetail{}, err
	}
	threads := []store.ForumThread{thread}
	if err := resolveForumRecords(ctx, exec, workspaceID, threads, nil); err != nil {
		return store.ForumThreadDetail{}, err
	}
	links, err := forumLinksQ(ctx, exec, workspaceID, threadID)
	if err != nil {
		return store.ForumThreadDetail{}, err
	}
	return store.ForumThreadDetail{Thread: threads[0], Links: links}, nil
}

// GetForumThread implements store.ForumStore.
func (s *Store) GetForumThread(ctx context.Context, threadID string) (store.ForumThreadDetail, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetForumThread")
	workspaceID, err := store.ForumWorkspace(ctx)
	if err != nil {
		return store.ForumThreadDetail{}, err
	}
	if threadID, err = store.ForumPathID("thread", threadID); err != nil {
		return store.ForumThreadDetail{}, err
	}
	return forumDetailQ(ctx, s.db, workspaceID, threadID)
}

func (s *Store) requireForumThread(ctx context.Context, workspaceID, threadID string) error {
	var count int
	if err := backendRow(ctx, s.db, `SELECT COUNT(*) FROM forum_threads WHERE workspace_id=? AND id=?`, workspaceID, threadID).Scan(&count); err != nil {
		return err
	}
	if count == 0 {
		return fmt.Errorf("%w: forum thread", store.ErrNotFound)
	}
	return nil
}

// ListForumComments implements store.ForumStore.
func (s *Store) ListForumComments(ctx context.Context, threadID string, page *store.PageQuery) (store.ForumCommentPage, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListForumComments")
	workspaceID, err := store.ForumWorkspace(ctx)
	if err != nil {
		return store.ForumCommentPage{}, err
	}
	if threadID, err = store.ForumPathID("thread", threadID); err != nil {
		return store.ForumCommentPage{}, err
	}
	if err := store.CheckForumPage(page); err != nil {
		return store.ForumCommentPage{}, err
	}
	if err := s.requireForumThread(ctx, workspaceID, threadID); err != nil {
		return store.ForumCommentPage{}, err
	}
	out := store.ForumCommentPage{Comments: []store.ForumComment{}}
	if err := backendRow(ctx, s.db, `SELECT COUNT(*) FROM forum_comments WHERE workspace_id=? AND thread_id=?`, workspaceID, threadID).Scan(&out.Total); err != nil {
		return store.ForumCommentPage{}, err
	}
	clause, args := forumPageClause(page)
	rows, err := backendRows(ctx, s.db, `SELECT `+forumCommentColumns+` FROM forum_comments WHERE workspace_id=? AND thread_id=? ORDER BY created_at, id`+clause, append([]any{workspaceID, threadID}, args...)...)
	if err != nil {
		return store.ForumCommentPage{}, err
	}
	defer rows.Close()
	for rows.Next() {
		comment, err := scanForumComment(rows)
		if err != nil {
			return store.ForumCommentPage{}, err
		}
		out.Comments = append(out.Comments, comment)
	}
	if err := rows.Err(); err != nil {
		return store.ForumCommentPage{}, err
	}
	if err := rows.Close(); err != nil {
		return store.ForumCommentPage{}, err
	}
	if err := resolveForumRecords(ctx, s.db, workspaceID, nil, out.Comments); err != nil {
		return store.ForumCommentPage{}, err
	}
	return out, nil
}

const forumClaimPostsSQL = `SELECT (SELECT COUNT(*) FROM forum_threads WHERE workspace_id=? AND origin_work_order_id=?)
+ (SELECT COUNT(*) FROM forum_comments WHERE workspace_id=? AND origin_work_order_id=?)`

// CountForumClaimPosts implements store.ForumStore.
func (s *Store) CountForumClaimPosts(ctx context.Context, workOrderID string) (int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CountForumClaimPosts")
	workspaceID, err := store.ForumWorkspace(ctx)
	if err != nil {
		return 0, err
	}
	if workOrderID == "" || len(workOrderID) > store.ForumIDMaxBytes {
		return 0, nil
	}
	var count int
	err = backendRow(ctx, s.db, forumClaimPostsSQL, workspaceID, workOrderID, workspaceID, workOrderID).Scan(&count)
	return count, err
}

// ListForumThreadLinks implements store.ForumStore.
func (s *Store) ListForumThreadLinks(ctx context.Context, threadID string) ([]store.ForumThreadLink, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListForumThreadLinks")
	workspaceID, err := store.ForumWorkspace(ctx)
	if err != nil {
		return nil, err
	}
	if threadID, err = store.ForumPathID("thread", threadID); err != nil {
		return nil, err
	}
	if err := s.requireForumThread(ctx, workspaceID, threadID); err != nil {
		return nil, err
	}
	return forumLinksQ(ctx, s.db, workspaceID, threadID)
}

// GetForumThreadLink implements store.ForumStore.
func (s *Store) GetForumThreadLink(ctx context.Context, threadID, linkID string) (store.ForumThreadLink, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetForumThreadLink")
	workspaceID, err := store.ForumWorkspace(ctx)
	if err != nil {
		return store.ForumThreadLink{}, err
	}
	if threadID, err = store.ForumPathID("thread", threadID); err != nil {
		return store.ForumThreadLink{}, err
	}
	if linkID, err = store.ForumPathID("link", linkID); err != nil {
		return store.ForumThreadLink{}, err
	}
	link, err := scanForumLink(backendRow(ctx, s.db, `SELECT `+forumLinkColumns+` FROM forum_thread_links WHERE workspace_id=? AND thread_id=? AND id=?`, workspaceID, threadID, linkID))
	if errors.Is(err, sql.ErrNoRows) {
		return store.ForumThreadLink{}, fmt.Errorf("%w: forum link", store.ErrNotFound)
	}
	return link, err
}

// GetForumGraduatedLink implements store.ForumStore. The key compares byte
// for byte under the binary collation.
func (s *Store) GetForumGraduatedLink(ctx context.Context, threadID, idempotencyKey string) (store.ForumThreadLink, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetForumGraduatedLink")
	workspaceID, err := store.ForumWorkspace(ctx)
	if err != nil {
		return store.ForumThreadLink{}, err
	}
	if threadID, err = store.ForumPathID("thread", threadID); err != nil {
		return store.ForumThreadLink{}, err
	}
	if idempotencyKey == "" || len(idempotencyKey) > store.ForumIdempotencyKeyMaxBytes {
		return store.ForumThreadLink{}, fmt.Errorf("%w: forum graduation", store.ErrNotFound)
	}
	links, err := forumLinksQ(ctx, s.db, workspaceID, threadID)
	if err != nil {
		return store.ForumThreadLink{}, err
	}
	for _, link := range links {
		if link.Relation == store.ForumRelationGraduatedTask && link.IdempotencyKey == idempotencyKey {
			return link, nil
		}
	}
	return store.ForumThreadLink{}, fmt.Errorf("%w: forum graduation", store.ErrNotFound)
}

// ListForumMembers implements store.ForumStore.
func (s *Store) ListForumMembers(ctx context.Context, page *store.PageQuery) (store.ForumMemberPage, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListForumMembers")
	workspaceID, err := store.ForumWorkspace(ctx)
	if err != nil {
		return store.ForumMemberPage{}, err
	}
	if err := store.CheckForumPage(page); err != nil {
		return store.ForumMemberPage{}, err
	}
	from := ` FROM workspace_role_bindings b JOIN users u ON u.id=b.user_id WHERE b.workspace_id=? AND u.status='active'`
	out := store.ForumMemberPage{Members: []store.ForumMember{}}
	if err := backendRow(ctx, s.db, `SELECT COUNT(*)`+from, workspaceID).Scan(&out.Total); err != nil {
		return store.ForumMemberPage{}, err
	}
	clause, args := forumPageClause(page)
	rows, err := backendRows(ctx, s.db, `SELECT u.id, u.display_name`+from+` ORDER BY CAST(u.display_name AS BINARY), CAST(u.id AS BINARY)`+clause, append([]any{workspaceID}, args...)...)
	if err != nil {
		return store.ForumMemberPage{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var member store.ForumMember
		if err := rows.Scan(&member.UserID, &member.DisplayName); err != nil {
			return store.ForumMemberPage{}, err
		}
		out.Members = append(out.Members, member)
	}
	if err := rows.Err(); err != nil {
		return store.ForumMemberPage{}, err
	}
	return out, nil
}
