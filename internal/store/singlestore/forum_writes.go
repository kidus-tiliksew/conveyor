package singlestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

var _ store.ForumStore = (*Store)(nil)

// Every Forum write runs in one transaction with its audit event, and a
// refusal or fault rolls the whole transaction back with no savepoint and no
// compensating write (component-forum; component-persistence invariant 8).
// Lock order follows the task transactions: the Companion owner rows, the
// claimed work_orders row, the active handle row, the sub-forum, the thread,
// then rows of the thread. Every Forum table shards by workspace like
// work_orders, so a claim-originated post locks the scoped work_orders row
// FOR UPDATE, then counts the committed threads and comments under it and
// inserts on the same partition; the row lock serializes the count and the
// insert of every post under one order, so a fourth is never stored
// (component-forum invariant 5). SingleStore ignores a session lock timeout
// inside a transaction, so a lock wait that the server refuses is
// ErrRetryable and the whole transaction runs again, at most three times.

const forumTxAttempts = 3

func (s *Store) forumTx(ctx context.Context, fn func(*sql.Tx) error) error {
	var err error
	for range forumTxAttempts {
		if err = s.withTx(ctx, fn); !errors.Is(err, store.ErrRetryable) {
			return err
		}
	}
	return err
}

func forumWriteScope(ctx context.Context) (string, core.Actor, error) {
	actor, err := store.RequireActor(ctx)
	if err != nil {
		return "", core.Actor{}, err
	}
	workspaceID, err := store.ForumWorkspace(ctx)
	if err != nil {
		return "", core.Actor{}, err
	}
	return workspaceID, actor, nil
}

func insertForumAudit(ctx context.Context, tx *sql.Tx, workspaceID, kind string, actor core.Actor, at time.Time, audit store.ForumEventAudit) error {
	return insertWorkspaceEvent(store.WithWorkspace(ctx, workspaceID), tx, store.ForumAuditEvent(kind, workspaceID, actor, at, audit))
}

func forumNullString(value string) sql.NullString {
	return sql.NullString{String: value, Valid: value != ""}
}

func forumNullTime(value *time.Time) sql.NullTime {
	if value == nil {
		return sql.NullTime{}
	}
	return sql.NullTime{Time: *value, Valid: true}
}

func lockedForumSubforumTx(ctx context.Context, tx *sql.Tx, workspaceID, subforumID string) (store.ForumSubforum, bool, error) {
	subforum, err := scanForumSubforum(backendRow(ctx, tx, `SELECT `+forumSubforumColumns+` FROM forum_subforums WHERE workspace_id=? AND id=? FOR UPDATE`, workspaceID, subforumID))
	if errors.Is(err, sql.ErrNoRows) {
		return store.ForumSubforum{}, false, nil
	}
	return subforum, err == nil, err
}

func lockedForumThreadTx(ctx context.Context, tx *sql.Tx, workspaceID, threadID string) (store.ForumThread, error) {
	thread, err := scanForumThread(backendRow(ctx, tx, `SELECT `+forumThreadColumns+` FROM forum_threads t WHERE t.workspace_id=? AND t.id=? FOR UPDATE`, workspaceID, threadID))
	if errors.Is(err, sql.ErrNoRows) {
		return store.ForumThread{}, fmt.Errorf("%w: forum thread", store.ErrNotFound)
	}
	return thread, err
}

// CreateForumSubforum implements store.ForumStore.
func (s *Store) CreateForumSubforum(ctx context.Context, input store.ForumSubforumInput) (store.ForumSubforum, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateForumSubforum")
	workspaceID, actor, err := forumWriteScope(ctx)
	if err != nil {
		return store.ForumSubforum{}, err
	}
	subforum, err := store.NormalizeForumSubforumInput(workspaceID, input, time.Now())
	if err != nil {
		return store.ForumSubforum{}, err
	}
	err = s.forumTx(ctx, func(tx *sql.Tx) error {
		// The slug rows of the workspace share its partition; locking them
		// serializes a concurrent create of the same slug before the
		// unique key, which then only backs the check up.
		var taken int
		if err := backendRow(ctx, tx, `SELECT COUNT(*) FROM forum_subforums WHERE workspace_id=? AND slug=? FOR UPDATE`, workspaceID, subforum.Slug).Scan(&taken); err != nil {
			return err
		}
		if taken > 0 {
			return store.ErrForumSlugConflict
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO forum_subforums (`+forumSubforumColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, NULL, ?, ?)`, workspaceID, subforum.ID, subforum.Slug,
			subforum.Name, subforum.Description, subforum.HumansOnly, subforum.MaxAgentRounds, subforum.CreatedAt, subforum.UpdatedAt); err != nil {
			if isDuplicateKey(err, "forum_subforums_workspace_slug_key") {
				return store.ErrForumSlugConflict
			}
			return err
		}
		return insertForumAudit(ctx, tx, workspaceID, store.ForumSubforumCreatedEvent, actor, subforum.CreatedAt, store.ForumEventAudit{SubforumID: subforum.ID})
	})
	if err != nil {
		return store.ForumSubforum{}, err
	}
	return subforum, nil
}

func (s *Store) changeForumSubforum(ctx context.Context, subforumID string, change func(store.ForumSubforum) (store.ForumSubforum, string, []string, error)) (store.ForumSubforum, error) {
	workspaceID, actor, err := forumWriteScope(ctx)
	if err != nil {
		return store.ForumSubforum{}, err
	}
	if subforumID, err = store.ForumPathID("sub-forum", subforumID); err != nil {
		return store.ForumSubforum{}, err
	}
	var out store.ForumSubforum
	err = s.forumTx(ctx, func(tx *sql.Tx) error {
		current, found, err := lockedForumSubforumTx(ctx, tx, workspaceID, subforumID)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: forum sub-forum", store.ErrNotFound)
		}
		next, kind, changed, err := change(current)
		if err != nil {
			return err
		}
		out = next
		if kind == "" {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE forum_subforums SET name=?, description=?, humans_only=?, max_agent_rounds=?, archived_at=?, updated_at=? WHERE workspace_id=? AND id=?`,
			next.Name, next.Description, next.HumansOnly, next.MaxAgentRounds, forumNullTime(next.ArchivedAt), next.UpdatedAt, workspaceID, next.ID); err != nil {
			return err
		}
		return insertForumAudit(ctx, tx, workspaceID, kind, actor, next.UpdatedAt, store.ForumEventAudit{SubforumID: next.ID, ChangedFields: changed})
	})
	if err != nil {
		return store.ForumSubforum{}, err
	}
	return out, nil
}

// UpdateForumSubforum implements store.ForumStore.
func (s *Store) UpdateForumSubforum(ctx context.Context, subforumID string, patch store.ForumSubforumPatch) (store.ForumSubforum, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "UpdateForumSubforum")
	return s.changeForumSubforum(ctx, subforumID, func(current store.ForumSubforum) (store.ForumSubforum, string, []string, error) {
		next, changed, err := store.ApplyForumSubforumPatch(current, patch, time.Now())
		if err != nil || len(changed) == 0 {
			return current, "", nil, err
		}
		return next, store.ForumSubforumUpdatedEvent, changed, nil
	})
}

// ArchiveForumSubforum implements store.ForumStore.
func (s *Store) ArchiveForumSubforum(ctx context.Context, subforumID string) (store.ForumSubforum, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ArchiveForumSubforum")
	return s.changeForumSubforum(ctx, subforumID, func(current store.ForumSubforum) (store.ForumSubforum, string, []string, error) {
		if current.Archived() {
			return current, "", nil, nil
		}
		now := store.ForumTime(time.Now())
		next := store.CloneForumSubforum(current)
		next.ArchivedAt, next.UpdatedAt = &now, now
		return next, store.ForumSubforumArchivedEvent, nil, nil
	})
}

// lockForumClaimTx locks the Companion owner rows when the actor is a
// Companion, then the scoped work_orders row a claim names, and returns the
// row or nil.
func lockForumClaimTx(ctx context.Context, tx *sql.Tx, workspaceID string, actor core.Actor, claim store.ForumClaim) (*store.ForumClaimRow, error) {
	if actor.Role == core.ActorCompanion {
		if err := lockCompanionOwnerRowsTx(ctx, tx, workspaceID, actor.OwnerUserID); err != nil {
			return nil, err
		}
	}
	var row store.ForumClaimRow
	var state string
	var lease, deadline sql.NullTime
	err := backendRow(ctx, tx, `SELECT id, task_id, state, COALESCE(session_id, ''), COALESCE(claimant_id, ''), COALESCE(companion_id, ''), lease_expires_at, execution_deadline
FROM work_orders WHERE workspace_id=? AND id=? FOR UPDATE`, workspaceID, claim.WorkOrderID).Scan(&row.WorkOrderID, &row.TaskID, &state, &row.SessionID, &row.ClaimantID, &row.CompanionID, &lease, &deadline)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	row.State = core.WorkOrderState(state)
	if lease.Valid {
		row.LeaseExpiresAt = lease.Time
	}
	if deadline.Valid {
		row.ExecutionDeadline = deadline.Time
	}
	return &row, nil
}

func forumHandleRegisteredTx(ctx context.Context, tx *sql.Tx, workspaceID string, actor core.Actor) (bool, error) {
	if actor.Role != core.ActorCompanion || actor.AgentHandle == "" {
		return false, nil
	}
	var holder string
	err := backendRow(ctx, tx, `SELECT companion_id FROM companion_active_handles WHERE workspace_id=? AND handle=? FOR UPDATE`, workspaceID, actor.AgentHandle).Scan(&holder)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && holder == actor.CompanionID, err
}

func forumClaimPostsTx(ctx context.Context, tx *sql.Tx, workspaceID, workOrderID string) (int, error) {
	var count int
	err := backendRow(ctx, tx, forumClaimPostsSQL, workspaceID, workOrderID, workspaceID, workOrderID).Scan(&count)
	return count, err
}

func forumTargetExistsTx(ctx context.Context, tx *sql.Tx, workspaceID string, link store.ForumThreadLink) (bool, error) {
	query, ref := "", link.TargetRef
	switch link.TargetKind {
	case store.ForumLinkTask:
		query = `SELECT COUNT(*) FROM tasks WHERE workspace_id=? AND id=?`
	case store.ForumLinkRequirement:
		query = `SELECT COUNT(*) FROM requirements WHERE workspace_id=? AND id=?`
	case store.ForumLinkSystemDesign:
		query = `SELECT COUNT(*) FROM system_designs WHERE workspace_id=? AND id=?`
	case store.ForumLinkDecision:
		query = `SELECT COUNT(*) FROM decisions WHERE workspace_id=? AND id=?`
	case store.ForumLinkFeedbackReport:
		query = `SELECT COUNT(*) FROM feedback_reports WHERE workspace_id=? AND id=?`
	case store.ForumLinkRepoPath:
		query, ref = `SELECT COUNT(*) FROM repos WHERE workspace_id=? AND name=?`, store.ForumRepoPathRepo(link.TargetRef)
	default:
		return false, nil
	}
	var count int
	err := backendRow(ctx, tx, query, workspaceID, ref).Scan(&count)
	return count > 0, err
}

func insertForumLinksTx(ctx context.Context, tx *sql.Tx, workspaceID string, links []store.ForumThreadLink) ([]string, error) {
	for _, link := range links {
		exists, err := forumTargetExistsTx(ctx, tx, workspaceID, link)
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, fmt.Errorf("%w: link target %s does not exist in the workspace", store.ErrForumValidation, link.TargetKind)
		}
	}
	ids := make([]string, 0, len(links))
	for _, link := range links {
		if _, err := tx.ExecContext(ctx, `INSERT INTO forum_thread_links (`+forumLinkColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, workspaceID, link.ID, link.ThreadID,
			link.TargetKind, link.TargetRef, link.Relation, link.CreatedBy, forumNullString(link.IdempotencyKey), link.CreatedAt); err != nil {
			return nil, err
		}
		ids = append(ids, link.ID)
	}
	return ids, nil
}

// upsertForumMarkTx stores the later of the prior mark and at.
func upsertForumMarkTx(ctx context.Context, tx *sql.Tx, workspaceID, threadID, userID string, at time.Time) (time.Time, error) {
	var prior sql.NullTime
	err := backendRow(ctx, tx, `SELECT last_read_at FROM forum_read_cursors WHERE workspace_id=? AND thread_id=? AND user_id=? FOR UPDATE`, workspaceID, threadID, userID).Scan(&prior)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, err
	}
	if prior.Valid && !prior.Time.Before(at) {
		return prior.Time.UTC(), nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO forum_read_cursors (workspace_id, thread_id, user_id, last_read_at) VALUES (?, ?, ?, ?)
ON DUPLICATE KEY UPDATE last_read_at=GREATEST(last_read_at, VALUES(last_read_at))`, workspaceID, threadID, userID, at); err != nil {
		return time.Time{}, err
	}
	return at.UTC(), nil
}

func forumAuthorValues(author store.ForumAuthor) []any {
	return []any{author.ActorID, string(author.ActorRole), forumNullString(author.CompanionID), forumNullString(author.OwnerUserID), forumNullString(author.AgentHandle)}
}

// CreateForumThread implements store.ForumStore.
func (s *Store) CreateForumThread(ctx context.Context, input store.ForumThreadInput, check store.ForumPostCheck) (store.ForumPostResult, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateForumThread")
	workspaceID, actor, err := forumWriteScope(ctx)
	if err != nil {
		return store.ForumPostResult{}, err
	}
	author, err := store.ForumAuthorOf(actor)
	if err != nil {
		return store.ForumPostResult{}, err
	}
	if input, err = store.NormalizeForumThreadInput(input); err != nil {
		return store.ForumPostResult{}, err
	}
	var result store.ForumPostResult
	err = s.forumTx(ctx, func(tx *sql.Tx) error {
		threadID, err := store.NewForumID(store.ForumThreadIDPrefix)
		if err != nil {
			return err
		}
		var row *store.ForumClaimRow
		if input.Claim != nil {
			if row, err = lockForumClaimTx(ctx, tx, workspaceID, actor, *input.Claim); err != nil {
				return err
			}
		}
		registered, err := forumHandleRegisteredTx(ctx, tx, workspaceID, actor)
		if err != nil {
			return err
		}
		subforum, found, err := lockedForumSubforumTx(ctx, tx, workspaceID, input.SubforumID)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: subforum_id names no sub-forum of the workspace", store.ErrForumValidation)
		}
		now := store.ForumTime(time.Now())
		state := store.ForumPostState{Kind: store.ForumPostThread, Actor: actor, Subforum: subforum}
		var claimErr error
		if input.Claim != nil {
			if claimErr = store.JudgeForumClaim(actor, *input.Claim, row, now); claimErr == nil {
				state.ClaimOriginated, state.ClaimTaskID = true, row.TaskID
			}
		}
		if err := store.JudgeForumPost(state, claimErr, store.JudgeForumHandle(actor, registered), check, func() (int, error) {
			return forumClaimPostsTx(ctx, tx, workspaceID, input.Claim.WorkOrderID)
		}); err != nil {
			return err
		}
		if err := store.CheckForumMentionCount(input.MentionedUserIDs, input.MentionedHandles); err != nil {
			return err
		}
		links, err := store.PlanForumLinks(workspaceID, threadID, actor.ID, nil, store.ForumPostLinkTuples(input.Links, state.ClaimTaskID), now)
		if err != nil {
			return err
		}
		// Every initial link shares one creation time, so the read order is
		// by ID; the result returns them in that order (component-forum,
		// Public surfaces).
		store.SortForumLinks(links)
		humansOnly := subforum.HumansOnly
		if input.HumansOnly != nil {
			humansOnly = *input.HumansOnly
		}
		thread := store.ForumThread{ID: threadID, WorkspaceID: workspaceID, SubforumID: subforum.ID, Title: input.Title, Body: input.Body, State: store.ForumThreadOpen,
			HumansOnly: humansOnly, Author: author, MentionedUsers: store.ForumMentionsOf(input.MentionedUserIDs, nil), MentionedHandles: slices.Clone(input.MentionedHandles),
			LastActivityAt: now, CreatedAt: now, UpdatedAt: now}
		if state.ClaimOriginated {
			thread.OriginWorkOrderID = input.Claim.WorkOrderID
		}
		values := append([]any{workspaceID, thread.ID, thread.SubforumID, thread.Title, thread.Body, string(thread.State), thread.HumansOnly}, forumAuthorValues(author)...)
		values = append(values, store.EncodeForumList(input.MentionedUserIDs), store.EncodeForumList(thread.MentionedHandles), forumNullString(thread.OriginWorkOrderID),
			thread.LastActivityAt, 0, thread.CreatedAt, thread.UpdatedAt)
		if _, err := tx.ExecContext(ctx, `INSERT INTO forum_threads (workspace_id, id, subforum_id, title, body, state, humans_only, author_id, author_role,
companion_id, owner_user_id, agent_handle, mentioned_user_ids, mentioned_handles, origin_work_order_id, last_activity_at, comment_count, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, values...); err != nil {
			return err
		}
		linkIDs, err := insertForumLinksTx(ctx, tx, workspaceID, links)
		if err != nil {
			return err
		}
		if userID, person := store.ForumPerson(actor); person {
			if _, err := upsertForumMarkTx(ctx, tx, workspaceID, thread.ID, userID, now); err != nil {
				return err
			}
			unread := false
			thread.HasUnread = &unread
		}
		if err := insertForumAudit(ctx, tx, workspaceID, store.ForumThreadCreatedEvent, actor, now, store.ForumEventAudit{SubforumID: subforum.ID, ThreadID: thread.ID,
			LinkIDs: linkIDs, TaskID: state.ClaimTaskID, OriginWorkOrderID: thread.OriginWorkOrderID}); err != nil {
			return err
		}
		threads := []store.ForumThread{thread}
		if err := resolveForumRecords(ctx, tx, workspaceID, threads, nil); err != nil {
			return err
		}
		if links == nil {
			links = []store.ForumThreadLink{}
		}
		result = store.ForumPostResult{Kind: store.ForumPostThread, WorkspaceID: workspaceID, Thread: threads[0], Links: links, MaxAgentRounds: subforum.MaxAgentRounds,
			MentionedUserIDs: slices.Clone(input.MentionedUserIDs)}
		return nil
	})
	if err != nil {
		return store.ForumPostResult{}, err
	}
	return result, nil
}

// forumReplyDepthTx walks the parent chain of a reply in the thread. A
// missing, foreign, or other-thread parent, or a reply deeper than 32, is
// ErrForumValidation (component-forum invariant 3).
func forumReplyDepthTx(ctx context.Context, tx *sql.Tx, workspaceID, threadID, parentID string) error {
	depth := 1
	for id := parentID; id != ""; {
		var parentThread string
		var next sql.NullString
		err := backendRow(ctx, tx, `SELECT thread_id, parent_comment_id FROM forum_comments WHERE workspace_id=? AND id=?`, workspaceID, id).Scan(&parentThread, &next)
		if errors.Is(err, sql.ErrNoRows) || err == nil && parentThread != threadID {
			return fmt.Errorf("%w: parent_comment_id names no comment of this thread", store.ErrForumValidation)
		}
		if err != nil {
			return err
		}
		depth++
		if depth > store.ForumMaxCommentDepth {
			return fmt.Errorf("%w: a reply may be at most %d levels deep", store.ErrForumValidation, store.ForumMaxCommentDepth)
		}
		id = next.String
	}
	return nil
}

// CreateForumComment implements store.ForumStore.
func (s *Store) CreateForumComment(ctx context.Context, input store.ForumCommentInput, check store.ForumPostCheck) (store.ForumPostResult, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateForumComment")
	workspaceID, actor, err := forumWriteScope(ctx)
	if err != nil {
		return store.ForumPostResult{}, err
	}
	author, err := store.ForumAuthorOf(actor)
	if err != nil {
		return store.ForumPostResult{}, err
	}
	if input.ThreadID, err = store.ForumPathID("thread", input.ThreadID); err != nil {
		return store.ForumPostResult{}, err
	}
	if input, err = store.NormalizeForumCommentInput(input); err != nil {
		return store.ForumPostResult{}, err
	}
	var result store.ForumPostResult
	err = s.forumTx(ctx, func(tx *sql.Tx) error {
		commentID, err := store.NewForumID(store.ForumCommentIDPrefix)
		if err != nil {
			return err
		}
		var row *store.ForumClaimRow
		if input.Claim != nil {
			if row, err = lockForumClaimTx(ctx, tx, workspaceID, actor, *input.Claim); err != nil {
				return err
			}
		}
		registered, err := forumHandleRegisteredTx(ctx, tx, workspaceID, actor)
		if err != nil {
			return err
		}
		var subforumID string
		err = backendRow(ctx, tx, `SELECT subforum_id FROM forum_threads WHERE workspace_id=? AND id=?`, workspaceID, input.ThreadID).Scan(&subforumID)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: forum thread", store.ErrNotFound)
		}
		if err != nil {
			return err
		}
		subforum, _, err := lockedForumSubforumTx(ctx, tx, workspaceID, subforumID)
		if err != nil {
			return err
		}
		thread, err := lockedForumThreadTx(ctx, tx, workspaceID, input.ThreadID)
		if err != nil {
			return err
		}
		now := store.ForumTime(time.Now())
		locked := store.CloneForumThread(thread)
		state := store.ForumPostState{Kind: store.ForumPostComment, Actor: actor, Subforum: subforum, Thread: &locked}
		var claimErr error
		if input.Claim != nil {
			if claimErr = store.JudgeForumClaim(actor, *input.Claim, row, now); claimErr == nil {
				state.ClaimOriginated, state.ClaimTaskID = true, row.TaskID
			}
		}
		if err := store.JudgeForumPost(state, claimErr, store.JudgeForumHandle(actor, registered), check, func() (int, error) {
			return forumClaimPostsTx(ctx, tx, workspaceID, input.Claim.WorkOrderID)
		}); err != nil {
			return err
		}
		if input.ParentCommentID != "" {
			if err := forumReplyDepthTx(ctx, tx, workspaceID, thread.ID, input.ParentCommentID); err != nil {
				return err
			}
		}
		if err := store.CheckForumMentionCount(input.MentionedUserIDs, input.MentionedHandles); err != nil {
			return err
		}
		var links []store.ForumThreadLink
		if state.ClaimOriginated {
			existing, err := forumLinksQ(ctx, tx, workspaceID, thread.ID)
			if err != nil {
				return err
			}
			if links, err = store.PlanForumLinks(workspaceID, thread.ID, actor.ID, existing, store.ForumPostLinkTuples(nil, state.ClaimTaskID), now); err != nil {
				return err
			}
		}
		at := store.ForumNextActivity(thread.LastActivityAt, now)
		comment := store.ForumComment{ID: commentID, WorkspaceID: workspaceID, ThreadID: thread.ID, ParentCommentID: input.ParentCommentID, Body: input.Body, Author: author,
			MentionedUsers: store.ForumMentionsOf(input.MentionedUserIDs, nil), MentionedHandles: slices.Clone(input.MentionedHandles), CreatedAt: at}
		if state.ClaimOriginated {
			comment.OriginWorkOrderID = input.Claim.WorkOrderID
		}
		values := append([]any{workspaceID, comment.ID, comment.ThreadID, forumNullString(comment.ParentCommentID), comment.Body}, forumAuthorValues(author)...)
		values = append(values, store.EncodeForumList(input.MentionedUserIDs), store.EncodeForumList(comment.MentionedHandles), forumNullString(comment.OriginWorkOrderID), comment.CreatedAt)
		if _, err := tx.ExecContext(ctx, `INSERT INTO forum_comments (`+forumCommentColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, values...); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE forum_threads SET comment_count=comment_count+1, last_activity_at=?, updated_at=? WHERE workspace_id=? AND id=?`, at, at, workspaceID, thread.ID); err != nil {
			return err
		}
		linkIDs, err := insertForumLinksTx(ctx, tx, workspaceID, links)
		if err != nil {
			return err
		}
		next := store.CloneForumThread(thread)
		next.CommentCount++
		next.LastActivityAt, next.UpdatedAt = at, at
		if userID, person := store.ForumPerson(actor); person {
			if _, err := upsertForumMarkTx(ctx, tx, workspaceID, thread.ID, userID, at); err != nil {
				return err
			}
		}
		if err := forumUnreadQ(ctx, tx, &next); err != nil {
			return err
		}
		if err := insertForumAudit(ctx, tx, workspaceID, store.ForumCommentCreatedEvent, actor, at, store.ForumEventAudit{SubforumID: thread.SubforumID, ThreadID: thread.ID,
			CommentID: comment.ID, ParentCommentID: comment.ParentCommentID, LinkIDs: linkIDs, TaskID: state.ClaimTaskID, OriginWorkOrderID: comment.OriginWorkOrderID}); err != nil {
			return err
		}
		threads, comments := []store.ForumThread{next}, []store.ForumComment{comment}
		if err := resolveForumRecords(ctx, tx, workspaceID, threads, comments); err != nil {
			return err
		}
		if links == nil {
			links = []store.ForumThreadLink{}
		}
		result = store.ForumPostResult{Kind: store.ForumPostComment, WorkspaceID: workspaceID, Thread: threads[0], Comment: &comments[0], Links: links,
			MaxAgentRounds: subforum.MaxAgentRounds, MentionedUserIDs: slices.Clone(input.MentionedUserIDs)}
		return nil
	})
	if err != nil {
		return store.ForumPostResult{}, err
	}
	return result, nil
}

// UpdateForumThread implements store.ForumStore.
func (s *Store) UpdateForumThread(ctx context.Context, threadID string, patch store.ForumThreadPatch) (store.ForumThread, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "UpdateForumThread")
	workspaceID, actor, err := forumWriteScope(ctx)
	if err != nil {
		return store.ForumThread{}, err
	}
	if threadID, err = store.ForumPathID("thread", threadID); err != nil {
		return store.ForumThread{}, err
	}
	var out store.ForumThread
	err = s.forumTx(ctx, func(tx *sql.Tx) error {
		current, err := lockedForumThreadTx(ctx, tx, workspaceID, threadID)
		if err != nil {
			return err
		}
		next, changed, err := store.ApplyForumThreadPatch(current, patch, time.Now())
		if err != nil {
			return err
		}
		if len(changed) > 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE forum_threads SET state=?, humans_only=?, updated_at=? WHERE workspace_id=? AND id=?`, string(next.State), next.HumansOnly, next.UpdatedAt, workspaceID, threadID); err != nil {
				return err
			}
			if err := insertForumAudit(ctx, tx, workspaceID, store.ForumThreadUpdatedEvent, actor, next.UpdatedAt, store.ForumEventAudit{SubforumID: next.SubforumID, ThreadID: threadID, ChangedFields: changed}); err != nil {
				return err
			}
		}
		if err := forumUnreadQ(ctx, tx, &next); err != nil {
			return err
		}
		threads := []store.ForumThread{next}
		if err := resolveForumRecords(ctx, tx, workspaceID, threads, nil); err != nil {
			return err
		}
		out = threads[0]
		return nil
	})
	if err != nil {
		return store.ForumThread{}, err
	}
	return out, nil
}

// AddForumThreadLink implements store.ForumStore.
func (s *Store) AddForumThreadLink(ctx context.Context, threadID string, input store.ForumLinkInput) (store.ForumThreadLink, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "AddForumThreadLink")
	workspaceID, actor, err := forumWriteScope(ctx)
	if err != nil {
		return store.ForumThreadLink{}, false, err
	}
	if threadID, err = store.ForumPathID("thread", threadID); err != nil {
		return store.ForumThreadLink{}, false, err
	}
	if input, err = store.NormalizeForumLinkInput(input); err != nil {
		return store.ForumThreadLink{}, false, err
	}
	var out store.ForumThreadLink
	created := false
	err = s.forumTx(ctx, func(tx *sql.Tx) error {
		created = false
		thread, err := lockedForumThreadTx(ctx, tx, workspaceID, threadID)
		if err != nil {
			return err
		}
		if thread.State == store.ForumThreadArchived {
			return store.ErrForumThreadArchived
		}
		existing, err := forumLinksQ(ctx, tx, workspaceID, threadID)
		if err != nil {
			return err
		}
		tuple := store.ForumLinkTuple{TargetKind: input.TargetKind, TargetRef: input.TargetRef, Relation: store.ForumRelationRelated}
		for _, link := range existing {
			if link.Tuple() == tuple {
				out = link
				return nil
			}
		}
		planned, err := store.PlanForumLinks(workspaceID, threadID, actor.ID, existing, []store.ForumLinkTuple{tuple}, time.Now())
		if err != nil {
			return err
		}
		if _, err := insertForumLinksTx(ctx, tx, workspaceID, planned); err != nil {
			return err
		}
		out, created = planned[0], true
		return insertForumAudit(ctx, tx, workspaceID, store.ForumLinkAddedEvent, actor, out.CreatedAt, store.ForumEventAudit{SubforumID: thread.SubforumID, ThreadID: threadID, LinkIDs: []string{out.ID}})
	})
	if err != nil {
		return store.ForumThreadLink{}, false, err
	}
	return out, created, nil
}

// RemoveForumThreadLink implements store.ForumStore.
func (s *Store) RemoveForumThreadLink(ctx context.Context, threadID, linkID string) error {
	ctx = dbmetrics.WithReadLabel(ctx, "RemoveForumThreadLink")
	workspaceID, actor, err := forumWriteScope(ctx)
	if err != nil {
		return err
	}
	if threadID, err = store.ForumPathID("thread", threadID); err != nil {
		return err
	}
	if linkID, err = store.ForumPathID("link", linkID); err != nil {
		return err
	}
	return s.forumTx(ctx, func(tx *sql.Tx) error {
		thread, err := lockedForumThreadTx(ctx, tx, workspaceID, threadID)
		if err != nil {
			return err
		}
		var count int
		if err := backendRow(ctx, tx, `SELECT COUNT(*) FROM forum_thread_links WHERE workspace_id=? AND thread_id=? AND id=?`, workspaceID, threadID, linkID).Scan(&count); err != nil {
			return err
		}
		if count == 0 {
			return fmt.Errorf("%w: forum link", store.ErrNotFound)
		}
		if thread.State == store.ForumThreadArchived {
			return store.ErrForumThreadArchived
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM forum_thread_links WHERE workspace_id=? AND thread_id=? AND id=?`, workspaceID, threadID, linkID); err != nil {
			return err
		}
		return insertForumAudit(ctx, tx, workspaceID, store.ForumLinkRemovedEvent, actor, time.Now(), store.ForumEventAudit{SubforumID: thread.SubforumID, ThreadID: threadID, LinkIDs: []string{linkID}})
	})
}

// RecordForumGraduation implements store.ForumStore. It is the second commit
// of a graduation: under the thread lock it rechecks the key, the thread
// state, the link capacity, and the task, then stores the graduated_task
// link with its key and forum.thread_graduated together (component-forum
// invariants 12 and 13).
func (s *Store) RecordForumGraduation(ctx context.Context, threadID string, input store.ForumGraduationInput) (store.ForumGraduationResult, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordForumGraduation")
	workspaceID, actor, err := forumWriteScope(ctx)
	if err != nil {
		return store.ForumGraduationResult{}, err
	}
	if threadID, err = store.ForumPathID("thread", threadID); err != nil {
		return store.ForumGraduationResult{}, err
	}
	if input, err = store.NormalizeForumGraduation(input); err != nil {
		return store.ForumGraduationResult{}, err
	}
	var out store.ForumGraduationResult
	err = s.forumTx(ctx, func(tx *sql.Tx) error {
		thread, err := lockedForumThreadTx(ctx, tx, workspaceID, threadID)
		if err != nil {
			return err
		}
		existing, err := forumLinksQ(ctx, tx, workspaceID, threadID)
		if err != nil {
			return err
		}
		for _, link := range existing {
			if link.Relation == store.ForumRelationGraduatedTask && link.IdempotencyKey == input.IdempotencyKey {
				if link.TargetRef != input.TaskID {
					return store.ErrForumIdempotencyConflict
				}
				detail, err := forumDetailQ(ctx, tx, workspaceID, threadID)
				out = store.ForumGraduationResult{Detail: detail, Link: link}
				return err
			}
		}
		if thread.State == store.ForumThreadArchived {
			return store.ErrForumThreadArchived
		}
		planned, err := store.PlanForumLinks(workspaceID, threadID, actor.ID, existing, []store.ForumLinkTuple{{TargetKind: store.ForumLinkTask, TargetRef: input.TaskID, Relation: store.ForumRelationGraduatedTask}}, time.Now())
		if err != nil {
			return err
		}
		if len(planned) == 0 {
			return store.ErrForumIdempotencyConflict
		}
		planned[0].IdempotencyKey = input.IdempotencyKey
		if _, err := insertForumLinksTx(ctx, tx, workspaceID, planned); err != nil {
			return err
		}
		if err := insertForumAudit(ctx, tx, workspaceID, store.ForumThreadGraduatedEvent, actor, planned[0].CreatedAt, store.ForumEventAudit{SubforumID: thread.SubforumID, ThreadID: threadID,
			LinkIDs: []string{planned[0].ID}, TaskID: input.TaskID}); err != nil {
			return err
		}
		detail, err := forumDetailQ(ctx, tx, workspaceID, threadID)
		out = store.ForumGraduationResult{Detail: detail, Link: planned[0], Created: true}
		return err
	})
	if err != nil {
		return store.ForumGraduationResult{}, err
	}
	return out, nil
}

// AdvanceForumReadCursor implements store.ForumStore.
func (s *Store) AdvanceForumReadCursor(ctx context.Context, threadID string) (store.ForumReadCursor, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "AdvanceForumReadCursor")
	workspaceID, actor, err := forumWriteScope(ctx)
	if err != nil {
		return store.ForumReadCursor{}, err
	}
	userID, person := store.ForumPerson(actor)
	if !person {
		return store.ForumReadCursor{}, fmt.Errorf("%w: only a person has a read mark", store.ErrForumValidation)
	}
	if threadID, err = store.ForumPathID("thread", threadID); err != nil {
		return store.ForumReadCursor{}, err
	}
	var out store.ForumReadCursor
	err = s.forumTx(ctx, func(tx *sql.Tx) error {
		thread, err := lockedForumThreadTx(ctx, tx, workspaceID, threadID)
		if err != nil {
			return err
		}
		at, err := upsertForumMarkTx(ctx, tx, workspaceID, threadID, userID, thread.LastActivityAt)
		out = store.ForumReadCursor{ThreadID: threadID, LastReadAt: at}
		return err
	})
	if err != nil {
		return store.ForumReadCursor{}, err
	}
	return out, nil
}
