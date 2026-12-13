package postgres

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

// forumQuerier is a pool boundary or a transaction.
type forumQuerier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

func scanForumSubforum(row pgx.Row) (store.ForumSubforum, error) {
	var subforum store.ForumSubforum
	var archivedAt pgtype.Timestamptz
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

// forumAuthorOf rebuilds a stored author. A person's user ID comes from the
// recorded user:<id> actor.
func forumAuthorOf(authorID, role string, companionID, ownerUserID, handle pgtype.Text) store.ForumAuthor {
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

func forumMentions(raw []byte) ([]store.ForumMention, error) {
	ids, err := store.DecodeForumList(raw)
	if err != nil {
		return nil, err
	}
	return store.ForumMentionsOf(ids, nil), nil
}

func scanForumThread(row pgx.Row, extra ...any) (store.ForumThread, error) {
	var thread store.ForumThread
	var state, role string
	var companionID, ownerUserID, handle, origin pgtype.Text
	var users, handles []byte
	err := row.Scan(append([]any{&thread.WorkspaceID, &thread.ID, &thread.SubforumID, &thread.Title, &thread.Body, &state, &thread.HumansOnly,
		&thread.Author.ActorID, &role, &companionID, &ownerUserID, &handle, &users, &handles, &origin,
		&thread.LastActivityAt, &thread.CommentCount, &thread.CreatedAt, &thread.UpdatedAt}, extra...)...)
	if err != nil {
		return store.ForumThread{}, err
	}
	thread.State = store.ForumThreadState(state)
	thread.Author = forumAuthorOf(thread.Author.ActorID, role, companionID, ownerUserID, handle)
	if thread.MentionedUsers, err = forumMentions(users); err != nil {
		return store.ForumThread{}, err
	}
	if thread.MentionedHandles, err = store.DecodeForumList(handles); err != nil {
		return store.ForumThread{}, err
	}
	thread.OriginWorkOrderID = origin.String
	thread.LastActivityAt, thread.CreatedAt, thread.UpdatedAt = thread.LastActivityAt.UTC(), thread.CreatedAt.UTC(), thread.UpdatedAt.UTC()
	return thread, nil
}

func scanForumComment(row pgx.Row) (store.ForumComment, error) {
	var comment store.ForumComment
	var role string
	var parent, companionID, ownerUserID, handle, origin pgtype.Text
	var users, handles []byte
	err := row.Scan(&comment.WorkspaceID, &comment.ID, &comment.ThreadID, &parent, &comment.Body, &comment.Author.ActorID, &role,
		&companionID, &ownerUserID, &handle, &users, &handles, &origin, &comment.CreatedAt)
	if err != nil {
		return store.ForumComment{}, err
	}
	comment.ParentCommentID = parent.String
	comment.Author = forumAuthorOf(comment.Author.ActorID, role, companionID, ownerUserID, handle)
	if comment.MentionedUsers, err = forumMentions(users); err != nil {
		return store.ForumComment{}, err
	}
	if comment.MentionedHandles, err = store.DecodeForumList(handles); err != nil {
		return store.ForumComment{}, err
	}
	comment.OriginWorkOrderID = origin.String
	comment.CreatedAt = comment.CreatedAt.UTC()
	return comment, nil
}

func scanForumLink(row pgx.Row) (store.ForumThreadLink, error) {
	var link store.ForumThreadLink
	var key pgtype.Text
	err := row.Scan(&link.WorkspaceID, &link.ID, &link.ThreadID, &link.TargetKind, &link.TargetRef, &link.Relation, &link.CreatedBy, &key, &link.CreatedAt)
	link.IdempotencyKey = key.String
	link.CreatedAt = link.CreatedAt.UTC()
	return link, err
}

func forumLinksQ(ctx context.Context, q forumQuerier, workspaceID, threadID string) ([]store.ForumThreadLink, error) {
	rows, err := q.Query(ctx, db.ListForumLinks, workspaceID, threadID)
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

// forumNames reads the current display names of userIDs and the current
// names of the workspace's connections in companionIDs.
func forumNames(ctx context.Context, q forumQuerier, workspaceID string, userIDs, companionIDs []string) (map[string]string, map[string]string, error) {
	users, companions := map[string]string{}, map[string]string{}
	read := func(query string, into map[string]string, args ...any) error {
		rows, err := q.Query(ctx, query, args...)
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
	if len(userIDs) > 0 {
		if err := read(db.ForumUserNames, users, userIDs); err != nil {
			return nil, nil, err
		}
	}
	if len(companionIDs) > 0 {
		if err := read(db.ForumCompanionNames, companions, workspaceID, companionIDs); err != nil {
			return nil, nil, err
		}
	}
	return users, companions, nil
}

// forumResolver collects the names a batch of records shows, reads them in
// two statements, and fills them in.
type forumResolver struct {
	users, companions []string
}

func (r *forumResolver) author(author store.ForumAuthor) {
	switch author.ActorType {
	case store.ForumActorUser:
		r.users = append(r.users, author.UserID)
	case store.ForumActorCompanion:
		r.companions = append(r.companions, author.CompanionID)
	}
}

func (r *forumResolver) mentions(mentions []store.ForumMention) {
	for _, mention := range mentions {
		r.users = append(r.users, mention.UserID)
	}
}

func resolveForumAuthor(author store.ForumAuthor, users, companions map[string]string) store.ForumAuthor {
	switch author.ActorType {
	case store.ForumActorUser:
		author.DisplayName = users[author.UserID]
	case store.ForumActorCompanion:
		author.CompanionName = companions[author.CompanionID]
	}
	return author
}

func resolveForumMentions(mentions []store.ForumMention, users map[string]string) []store.ForumMention {
	out := make([]store.ForumMention, 0, len(mentions))
	for _, mention := range mentions {
		out = append(out, store.ForumMention{UserID: mention.UserID, DisplayName: users[mention.UserID]})
	}
	return out
}

func resolveForumRecords(ctx context.Context, q forumQuerier, workspaceID string, threads []store.ForumThread, comments []store.ForumComment) error {
	var r forumResolver
	for _, thread := range threads {
		r.author(thread.Author)
		r.mentions(thread.MentionedUsers)
	}
	for _, comment := range comments {
		r.author(comment.Author)
		r.mentions(comment.MentionedUsers)
	}
	users, companions, err := forumNames(ctx, q, workspaceID, r.users, r.companions)
	if err != nil {
		return err
	}
	for i := range threads {
		threads[i].Author = resolveForumAuthor(threads[i].Author, users, companions)
		threads[i].MentionedUsers = resolveForumMentions(threads[i].MentionedUsers, users)
	}
	for i := range comments {
		comments[i].Author = resolveForumAuthor(comments[i].Author, users, companions)
		comments[i].MentionedUsers = resolveForumMentions(comments[i].MentionedUsers, users)
	}
	return nil
}

// forumUnreadQ sets has_unread on thread for the context person.
func forumUnreadQ(ctx context.Context, q forumQuerier, thread *store.ForumThread) error {
	thread.HasUnread = nil
	userID, person := store.ForumPerson(store.ActorFromContext(ctx))
	if !person {
		return nil
	}
	var mark pgtype.Timestamptz
	err := q.QueryRow(ctx, db.ForumThreadReadMark, thread.WorkspaceID, thread.ID, userID).Scan(&mark)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	var at *time.Time
	if mark.Valid {
		value := mark.Time.UTC()
		at = &value
	}
	unread := store.ForumHasUnread(at, thread.LastActivityAt)
	thread.HasUnread = &unread
	return nil
}

func forumPageArgs(page *store.PageQuery) (any, int) {
	if page == nil {
		return nil, 0
	}
	return page.Limit, page.Offset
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
	page := store.ForumSubforumPage{Subforums: []store.ForumSubforum{}}
	if err := s.boundary.QueryRow(ctx, db.CountForumSubforums, workspaceID, query.IncludeArchived).Scan(&page.Total); err != nil {
		return store.ForumSubforumPage{}, err
	}
	limit, offset := forumPageArgs(query.Page)
	rows, err := s.boundary.Query(ctx, db.ListForumSubforums, workspaceID, query.IncludeArchived, limit, offset)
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
	subforum, err := scanForumSubforum(s.boundary.QueryRow(ctx, db.GetForumSubforum, workspaceID, subforumID))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.ForumSubforum{}, fmt.Errorf("%w: forum sub-forum", store.ErrNotFound)
	}
	return subforum, err
}

// ListForumThreads implements store.ForumStore. The filters, the unread
// predicate, the total, and the page run in SQL; q is a literal,
// case-sensitive strpos under the "C" collation.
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
	args := []any{workspaceID, userID}
	where := []string{"t.workspace_id=$1"}
	add := func(clause string, value any) {
		args = append(args, value)
		where = append(where, strings.ReplaceAll(clause, "?", "$"+strconv.Itoa(len(args))))
	}
	if query.SubforumID != "" {
		add("t.subforum_id=?", query.SubforumID)
	}
	if query.State != "" {
		add("t.state=?", string(query.State))
	}
	if query.Q != "" {
		add(`(strpos(t.title COLLATE "C", ?::text COLLATE "C") > 0 OR strpos(t.body COLLATE "C", ?::text COLLATE "C") > 0)`, query.Q)
	}
	if query.UnreadOnly {
		where = append(where, "(rc.last_read_at IS NULL OR rc.last_read_at < t.last_activity_at)")
	}
	from := ` FROM forum_threads t LEFT JOIN forum_read_cursors rc ON rc.workspace_id=t.workspace_id AND rc.thread_id=t.id AND rc.user_id=$2 WHERE ` + strings.Join(where, " AND ")
	page := store.ForumThreadPage{Threads: []store.ForumThread{}}
	if err := s.boundary.QueryRow(ctx, `SELECT count(*)`+from, args...).Scan(&page.Total); err != nil {
		return store.ForumThreadPage{}, err
	}
	limit, offset := forumPageArgs(query.Page)
	args = append(args, limit, offset)
	// A list row carries no body (component-forum, Public surfaces), so the
	// projection reads none; the search predicate still reads t.body.
	listColumns := strings.Replace(db.ForumThreadColumns, "t.body", "''::text", 1)
	rows, err := s.boundary.Query(ctx, `SELECT `+listColumns+`, rc.last_read_at`+from+
		fmt.Sprintf(` ORDER BY t.last_activity_at DESC, t.id COLLATE "C" LIMIT $%d OFFSET $%d`, len(args)-1, len(args)), args...)
	if err != nil {
		return store.ForumThreadPage{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var mark pgtype.Timestamptz
		thread, err := scanForumThread(rows, &mark)
		if err != nil {
			return store.ForumThreadPage{}, err
		}
		thread.Body = ""
		if person {
			var at *time.Time
			if mark.Valid {
				value := mark.Time.UTC()
				at = &value
			}
			unread := store.ForumHasUnread(at, thread.LastActivityAt)
			thread.HasUnread = &unread
		}
		page.Threads = append(page.Threads, thread)
	}
	if err := rows.Err(); err != nil {
		return store.ForumThreadPage{}, err
	}
	if err := resolveForumRecords(ctx, s.boundary, workspaceID, page.Threads, nil); err != nil {
		return store.ForumThreadPage{}, err
	}
	return page, nil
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
	return forumDetailQ(ctx, s.boundary, workspaceID, threadID)
}

func forumDetailQ(ctx context.Context, q forumQuerier, workspaceID, threadID string) (store.ForumThreadDetail, error) {
	thread, err := scanForumThread(q.QueryRow(ctx, db.GetForumThread, workspaceID, threadID))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.ForumThreadDetail{}, fmt.Errorf("%w: forum thread", store.ErrNotFound)
	}
	if err != nil {
		return store.ForumThreadDetail{}, err
	}
	if err := forumUnreadQ(ctx, q, &thread); err != nil {
		return store.ForumThreadDetail{}, err
	}
	threads := []store.ForumThread{thread}
	if err := resolveForumRecords(ctx, q, workspaceID, threads, nil); err != nil {
		return store.ForumThreadDetail{}, err
	}
	links, err := forumLinksQ(ctx, q, workspaceID, threadID)
	if err != nil {
		return store.ForumThreadDetail{}, err
	}
	return store.ForumThreadDetail{Thread: threads[0], Links: links}, nil
}

func (s *Store) requireForumThread(ctx context.Context, workspaceID, threadID string) error {
	var exists bool
	if err := s.boundary.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM forum_threads WHERE workspace_id=$1 AND id=$2)`, workspaceID, threadID).Scan(&exists); err != nil {
		return err
	}
	if !exists {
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
	if err := s.boundary.QueryRow(ctx, db.CountForumComments, workspaceID, threadID).Scan(&out.Total); err != nil {
		return store.ForumCommentPage{}, err
	}
	limit, offset := forumPageArgs(page)
	rows, err := s.boundary.Query(ctx, db.ListForumComments, workspaceID, threadID, limit, offset)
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
	if err := resolveForumRecords(ctx, s.boundary, workspaceID, nil, out.Comments); err != nil {
		return store.ForumCommentPage{}, err
	}
	return out, nil
}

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
	err = s.boundary.QueryRow(ctx, db.CountForumClaimPosts, workspaceID, workOrderID).Scan(&count)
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
	return forumLinksQ(ctx, s.boundary, workspaceID, threadID)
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
	link, err := scanForumLink(s.boundary.QueryRow(ctx, db.GetForumLink, workspaceID, threadID, linkID))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.ForumThreadLink{}, fmt.Errorf("%w: forum link", store.ErrNotFound)
	}
	return link, err
}

// GetForumGraduatedLink implements store.ForumStore.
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
	link, err := scanForumLink(s.boundary.QueryRow(ctx, db.GetForumGraduation, workspaceID, threadID, idempotencyKey))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.ForumThreadLink{}, fmt.Errorf("%w: forum graduation", store.ErrNotFound)
	}
	return link, err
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
	out := store.ForumMemberPage{Members: []store.ForumMember{}}
	if err := s.boundary.QueryRow(ctx, db.CountForumMembers, workspaceID).Scan(&out.Total); err != nil {
		return store.ForumMemberPage{}, err
	}
	limit, offset := forumPageArgs(page)
	rows, err := s.boundary.Query(ctx, db.ListForumMembers, workspaceID, limit, offset)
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
