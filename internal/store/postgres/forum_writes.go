package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

var _ store.ForumStore = (*Store)(nil)

// Every Forum write runs in one READ COMMITTED transaction with its audit
// event, and a refusal or fault rolls the whole transaction back
// (component-forum; component-persistence). Lock order: the Companion
// owner rows, the claimed work order, the active handle claim, the
// sub-forum, the thread, then rows of the thread. A claim-originated post
// locks the scoped work_orders row FOR UPDATE before it counts, so the count
// and the insert of every post under one order serialize on that row and a
// fourth post is never stored (component-forum invariant 5). Each statement
// after a lock reads the committed state at that statement.

const forumTxAttempts = 3

// forumTx sets READ COMMITTED as the transaction's first statement, so a
// count after a row lock reads every post committed before the lock was
// granted whatever default_transaction_isolation the server sets.
func (s *Store) forumTx(ctx context.Context, fn func(pgx.Tx, *db.Queries) error) error {
	var err error
	for range forumTxAttempts {
		err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
			if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
				return err
			}
			return fn(tx, q)
		})
		if !errors.Is(err, store.ErrRetryable) {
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

func insertForumAudit(ctx context.Context, q *db.Queries, workspaceID, kind string, actor core.Actor, at time.Time, audit store.ForumEventAudit) error {
	event := store.ForumAuditEvent(kind, workspaceID, actor, at, audit)
	_, err := insertWorkspaceEventRow(ctx, q, db.InsertWorkspaceEventParams{
		WorkspaceID: workspaceID, Kind: event.Kind, ActorID: event.ActorID, ActorRole: string(event.ActorRole),
		PayloadJson: event.Payload, At: timestamp(event.At),
	})
	return err
}

func forumSlugConflict(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == db.ForumSubforumSlugKey {
		return store.ErrForumSlugConflict
	}
	return err
}

func forumNullableTime(value *time.Time) pgtype.Timestamptz {
	if value == nil {
		return pgtype.Timestamptz{}
	}
	return timestamp(*value)
}

func lockedForumSubforumTx(ctx context.Context, tx pgx.Tx, query, workspaceID, subforumID string) (store.ForumSubforum, bool, error) {
	subforum, err := scanForumSubforum(tx.QueryRow(ctx, query, workspaceID, subforumID))
	if errors.Is(err, pgx.ErrNoRows) {
		return store.ForumSubforum{}, false, nil
	}
	return subforum, err == nil, err
}

func lockedForumThreadTx(ctx context.Context, tx pgx.Tx, query, workspaceID, threadID string) (store.ForumThread, error) {
	thread, err := scanForumThread(tx.QueryRow(ctx, query, workspaceID, threadID))
	if errors.Is(err, pgx.ErrNoRows) {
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
	err = s.forumTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		// Sub-forum creates of one workspace serialize on this lock, so the
		// slug check sees every committed slug and the unique key is only a
		// backstop.
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", "conveyor:forum-subforum-slug:"+workspaceID); err != nil {
			return err
		}
		var taken bool
		if err := tx.QueryRow(ctx, db.ForumSlugTaken, workspaceID, subforum.Slug).Scan(&taken); err != nil {
			return err
		}
		if taken {
			return store.ErrForumSlugConflict
		}
		if _, err := tx.Exec(ctx, db.InsertForumSubforum, workspaceID, subforum.ID, subforum.Slug, subforum.Name, subforum.Description,
			subforum.HumansOnly, subforum.MaxAgentRounds, nil, subforum.CreatedAt, subforum.UpdatedAt); err != nil {
			return forumSlugConflict(err)
		}
		return insertForumAudit(ctx, q, workspaceID, store.ForumSubforumCreatedEvent, actor, subforum.CreatedAt, store.ForumEventAudit{SubforumID: subforum.ID})
	})
	if err != nil {
		return store.ForumSubforum{}, forumSlugConflict(err)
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
	err = s.forumTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		current, found, err := lockedForumSubforumTx(ctx, tx, db.GetForumSubforumForUpdate, workspaceID, subforumID)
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
		if _, err := tx.Exec(ctx, db.UpdateForumSubforum, workspaceID, next.ID, next.Name, next.Description, next.HumansOnly, next.MaxAgentRounds,
			forumNullableTime(next.ArchivedAt), next.UpdatedAt); err != nil {
			return err
		}
		return insertForumAudit(ctx, q, workspaceID, kind, actor, next.UpdatedAt, store.ForumEventAudit{SubforumID: next.ID, ChangedFields: changed})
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
// Companion, then the claimed work order, and returns the row or nil.
func lockForumClaimTx(ctx context.Context, tx pgx.Tx, workspaceID string, actor core.Actor, claim store.ForumClaim) (*store.ForumClaimRow, error) {
	if actor.Role == core.ActorCompanion {
		if err := lockCompanionOwnerRowsTx(ctx, tx, workspaceID, actor.OwnerUserID); err != nil {
			return nil, err
		}
	}
	var row store.ForumClaimRow
	var state string
	var lease, deadline pgtype.Timestamptz
	err := tx.QueryRow(ctx, db.LockForumClaimWorkOrder, workspaceID, claim.WorkOrderID).Scan(&row.WorkOrderID, &row.TaskID, &state, &row.SessionID, &row.ClaimantID, &row.CompanionID, &lease, &deadline)
	if errors.Is(err, pgx.ErrNoRows) {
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

func forumHandleRegisteredTx(ctx context.Context, tx pgx.Tx, workspaceID string, actor core.Actor) (bool, error) {
	if actor.Role != core.ActorCompanion || actor.AgentHandle == "" {
		return false, nil
	}
	var holder string
	err := tx.QueryRow(ctx, db.ShareForumActiveHandle, workspaceID, actor.AgentHandle).Scan(&holder)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil && holder == actor.CompanionID, err
}

func forumClaimPostsTx(ctx context.Context, tx pgx.Tx, workspaceID, workOrderID string) (int, error) {
	var count int
	err := tx.QueryRow(ctx, db.CountForumClaimPosts, workspaceID, workOrderID).Scan(&count)
	return count, err
}

func forumTargetExistsTx(ctx context.Context, tx pgx.Tx, workspaceID string, link store.ForumThreadLink) (bool, error) {
	query, ref := "", link.TargetRef
	switch link.TargetKind {
	case store.ForumLinkTask:
		query = db.ForumTaskExists
	case store.ForumLinkRequirement:
		query = db.ForumRequirementExists
	case store.ForumLinkSystemDesign:
		query = db.ForumSystemDesignExists
	case store.ForumLinkDecision:
		query = db.ForumDecisionExists
	case store.ForumLinkFeedbackReport:
		query = db.ForumFeedbackReportExists
	case store.ForumLinkRepoPath:
		query, ref = db.ForumRepositoryExists, store.ForumRepoPathRepo(link.TargetRef)
	default:
		return false, nil
	}
	var exists bool
	err := tx.QueryRow(ctx, query, workspaceID, ref).Scan(&exists)
	return exists, err
}

func insertForumLinksTx(ctx context.Context, tx pgx.Tx, workspaceID string, links []store.ForumThreadLink) ([]string, error) {
	ids := make([]string, 0, len(links))
	for _, link := range links {
		exists, err := forumTargetExistsTx(ctx, tx, workspaceID, link)
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, fmt.Errorf("%w: link target %s does not exist in the workspace", store.ErrForumValidation, link.TargetKind)
		}
	}
	for _, link := range links {
		if _, err := tx.Exec(ctx, db.InsertForumLink, workspaceID, link.ID, link.ThreadID, link.TargetKind, link.TargetRef, link.Relation, link.CreatedBy,
			nullableText(link.IdempotencyKey), link.CreatedAt); err != nil {
			return nil, err
		}
		ids = append(ids, link.ID)
	}
	return ids, nil
}

func upsertForumMarkTx(ctx context.Context, tx pgx.Tx, workspaceID, threadID, userID string, at time.Time) (time.Time, error) {
	var stored time.Time
	err := tx.QueryRow(ctx, db.UpsertForumReadCursor, workspaceID, threadID, userID, at).Scan(&stored)
	return stored.UTC(), err
}

func forumAuthorColumns(author store.ForumAuthor) (string, string, pgtype.Text, pgtype.Text, pgtype.Text) {
	return author.ActorID, string(author.ActorRole), nullableText(author.CompanionID), nullableText(author.OwnerUserID), nullableText(author.AgentHandle)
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
	err = s.forumTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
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
		subforum, found, err := lockedForumSubforumTx(ctx, tx, db.GetForumSubforumForShare, workspaceID, input.SubforumID)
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
		authorID, role, companionID, ownerUserID, handle := forumAuthorColumns(author)
		if _, err := tx.Exec(ctx, db.InsertForumThread, workspaceID, thread.ID, thread.SubforumID, thread.Title, thread.Body, string(thread.State), thread.HumansOnly,
			authorID, role, companionID, ownerUserID, handle, store.EncodeForumList(input.MentionedUserIDs), store.EncodeForumList(thread.MentionedHandles),
			nullableText(thread.OriginWorkOrderID), thread.LastActivityAt, 0, thread.CreatedAt, thread.UpdatedAt); err != nil {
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
		if err := insertForumAudit(ctx, q, workspaceID, store.ForumThreadCreatedEvent, actor, now, store.ForumEventAudit{SubforumID: subforum.ID, ThreadID: thread.ID,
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
func forumReplyDepthTx(ctx context.Context, tx pgx.Tx, workspaceID, threadID, parentID string) error {
	depth := 1
	for id := parentID; id != ""; {
		var parentThread string
		var next pgtype.Text
		err := tx.QueryRow(ctx, db.ForumCommentParent, workspaceID, id).Scan(&parentThread, &next)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && parentThread != threadID {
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
	err = s.forumTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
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
		if err := tx.QueryRow(ctx, db.ForumThreadSubforum, workspaceID, input.ThreadID).Scan(&subforumID); err != nil {
			return notFound(err, "forum thread")
		}
		subforum, _, err := lockedForumSubforumTx(ctx, tx, db.GetForumSubforumForShare, workspaceID, subforumID)
		if err != nil {
			return err
		}
		thread, err := lockedForumThreadTx(ctx, tx, db.GetForumThreadForUpdate, workspaceID, input.ThreadID)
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
		authorID, role, companionID, ownerUserID, handle := forumAuthorColumns(author)
		if _, err := tx.Exec(ctx, db.InsertForumComment, workspaceID, comment.ID, comment.ThreadID, nullableText(comment.ParentCommentID), comment.Body,
			authorID, role, companionID, ownerUserID, handle, store.EncodeForumList(input.MentionedUserIDs), store.EncodeForumList(comment.MentionedHandles),
			nullableText(comment.OriginWorkOrderID), comment.CreatedAt); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, db.AdvanceForumThreadActivity, workspaceID, thread.ID, at); err != nil {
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
		if err := insertForumAudit(ctx, q, workspaceID, store.ForumCommentCreatedEvent, actor, at, store.ForumEventAudit{SubforumID: thread.SubforumID, ThreadID: thread.ID,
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
	err = s.forumTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		current, err := lockedForumThreadTx(ctx, tx, db.GetForumThreadForUpdate, workspaceID, threadID)
		if err != nil {
			return err
		}
		next, changed, err := store.ApplyForumThreadPatch(current, patch, time.Now())
		if err != nil {
			return err
		}
		if len(changed) > 0 {
			if _, err := tx.Exec(ctx, db.UpdateForumThreadState, workspaceID, threadID, string(next.State), next.HumansOnly, next.UpdatedAt); err != nil {
				return err
			}
			if err := insertForumAudit(ctx, q, workspaceID, store.ForumThreadUpdatedEvent, actor, next.UpdatedAt, store.ForumEventAudit{SubforumID: next.SubforumID, ThreadID: threadID, ChangedFields: changed}); err != nil {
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
	err = s.forumTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		created = false
		thread, err := lockedForumThreadTx(ctx, tx, db.GetForumThreadForUpdate, workspaceID, threadID)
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
		return insertForumAudit(ctx, q, workspaceID, store.ForumLinkAddedEvent, actor, out.CreatedAt, store.ForumEventAudit{SubforumID: thread.SubforumID, ThreadID: threadID, LinkIDs: []string{out.ID}})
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
	return s.forumTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		thread, err := lockedForumThreadTx(ctx, tx, db.GetForumThreadForUpdate, workspaceID, threadID)
		if err != nil {
			return err
		}
		if _, err := scanForumLink(tx.QueryRow(ctx, db.GetForumLink, workspaceID, threadID, linkID)); err != nil {
			return notFound(err, "forum link")
		}
		if thread.State == store.ForumThreadArchived {
			return store.ErrForumThreadArchived
		}
		if _, err := tx.Exec(ctx, db.DeleteForumLink, workspaceID, threadID, linkID); err != nil {
			return err
		}
		return insertForumAudit(ctx, q, workspaceID, store.ForumLinkRemovedEvent, actor, time.Now(), store.ForumEventAudit{SubforumID: thread.SubforumID, ThreadID: threadID, LinkIDs: []string{linkID}})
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
	err = s.forumTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		thread, err := lockedForumThreadTx(ctx, tx, db.GetForumThreadForUpdate, workspaceID, threadID)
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
		if err := insertForumAudit(ctx, q, workspaceID, store.ForumThreadGraduatedEvent, actor, planned[0].CreatedAt, store.ForumEventAudit{SubforumID: thread.SubforumID, ThreadID: threadID,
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
	err = s.forumTx(ctx, func(tx pgx.Tx, _ *db.Queries) error {
		thread, err := lockedForumThreadTx(ctx, tx, db.GetForumThreadForShare, workspaceID, threadID)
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
