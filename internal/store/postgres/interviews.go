package postgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

var _ store.InterviewStore = (*Store)(nil)

const (
	interviewWorkspace = `SELECT id FROM workspaces WHERE id=$1`
	interviewInsert    = `INSERT INTO requirement_interviews (workspace_id, id, revision, project_kind, repository, state, created_at, updated_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`
	interviewSelect    = `SELECT revision, state::text, created_at, updated_at FROM requirement_interviews WHERE workspace_id=$1 AND id=$2`
	interviewCount     = `SELECT COUNT(*) FROM requirement_interviews WHERE workspace_id=$1`
	interviewPage      = `SELECT id, revision, project_kind, repository, created_at, updated_at FROM requirement_interviews WHERE workspace_id=$1 ORDER BY updated_at DESC, id LIMIT $2 OFFSET $3`
	interviewLock      = `SELECT revision, state::text, created_at, updated_at FROM requirement_interviews WHERE workspace_id=$1 AND id=$2 FOR UPDATE`
	interviewBuilt     = `SELECT EXISTS(SELECT 1 FROM interview_builds WHERE workspace_id=$1 AND interview_id=$2)`
	interviewUpdate    = `UPDATE requirement_interviews SET revision=revision+1, project_kind=$4, repository=$5, state=$6, updated_at=$7 WHERE workspace_id=$1 AND id=$2 AND revision=$3`
)

// CreateInterview implements store.InterviewStore.
func (s *Store) CreateInterview(ctx context.Context, state core.InterviewState) (core.Interview, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateInterview")
	write, err := store.PrepareInterviewWrite(ctx, workspace(ctx), state)
	if err != nil {
		return core.Interview{}, err
	}
	interview, err := write.NewInterview()
	if err != nil {
		return core.Interview{}, err
	}
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		var found string
		if err := tx.QueryRow(ctx, interviewWorkspace, write.Workspace).Scan(&found); err != nil {
			return notFound(err, "workspace %s", write.Workspace)
		}
		if _, err := tx.Exec(ctx, interviewInsert, write.Workspace, interview.ID, interview.Revision, string(write.State.ProjectKind), write.State.Repository, write.Stored, interview.CreatedAt, interview.UpdatedAt); err != nil {
			return err
		}
		return insertWorkspaceEvent(ctx, q, store.InterviewEvent(store.InterviewCreatedEvent, interview))
	})
	if err != nil {
		return core.Interview{}, err
	}
	return interview, nil
}

// ListInterviews implements store.InterviewStore.
func (s *Store) ListInterviews(ctx context.Context, query store.InterviewListQuery) (store.InterviewPage, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListInterviews")
	workspaceID := workspace(ctx)
	if workspaceID == "" {
		return store.InterviewPage{}, store.ErrWorkspaceRequired
	}
	query = query.Normalized()
	page := store.InterviewPage{Items: []core.InterviewSummary{}}
	if err := s.boundary.QueryRow(ctx, interviewCount, workspaceID).Scan(&page.Total); err != nil {
		return store.InterviewPage{}, err
	}
	rows, err := s.boundary.Query(ctx, interviewPage, workspaceID, query.Limit, query.Offset)
	if err != nil {
		return store.InterviewPage{}, err
	}
	defer rows.Close()
	for rows.Next() {
		item := core.InterviewSummary{WorkspaceID: workspaceID}
		if err := rows.Scan(&item.ID, &item.Revision, &item.ProjectKind, &item.Repository, &item.CreatedAt, &item.UpdatedAt); err != nil {
			return store.InterviewPage{}, err
		}
		item.CreatedAt, item.UpdatedAt = item.CreatedAt.UTC(), item.UpdatedAt.UTC()
		page.Items = append(page.Items, item)
	}
	return page, rows.Err()
}

// GetInterview implements store.InterviewStore.
func (s *Store) GetInterview(ctx context.Context, id string) (core.Interview, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetInterview")
	workspaceID := workspace(ctx)
	if workspaceID == "" {
		return core.Interview{}, store.ErrWorkspaceRequired
	}
	interview := core.Interview{ID: id, WorkspaceID: workspaceID}
	var stored string
	if err := s.boundary.QueryRow(ctx, interviewSelect, workspaceID, id).Scan(&interview.Revision, &stored, &interview.CreatedAt, &interview.UpdatedAt); err != nil {
		return core.Interview{}, notFound(err, "interview %s", id)
	}
	interview.CreatedAt, interview.UpdatedAt = interview.CreatedAt.UTC(), interview.UpdatedAt.UTC()
	err := interview.DecodeStoredInterview([]byte(stored))
	return interview, err
}

// SaveInterview implements store.InterviewStore. The row lock tells a missing
// interview from a stale revision, and the update names the revision again.
func (s *Store) SaveInterview(ctx context.Context, id string, expectedRevision int64, state core.InterviewState) (core.Interview, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "SaveInterview")
	write, err := store.PrepareInterviewWrite(ctx, workspace(ctx), state)
	if err != nil {
		return core.Interview{}, err
	}
	var interview core.Interview
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		var revision int64
		var stored string
		var createdAt, updatedAt time.Time
		if err := tx.QueryRow(ctx, interviewLock, write.Workspace, id).Scan(&revision, &stored, &createdAt, &updatedAt); err != nil {
			return notFound(err, "interview %s", id)
		}
		// A Build holds the same row lock until its receipt is stored.
		var built bool
		if err := tx.QueryRow(ctx, interviewBuilt, write.Workspace, id).Scan(&built); err != nil {
			return err
		}
		var err error
		if interview, err = write.Replace(id, []byte(stored), revision, expectedRevision, built, createdAt); err != nil {
			return err
		}
		changed, err := tx.Exec(ctx, interviewUpdate, write.Workspace, id, expectedRevision, string(write.State.ProjectKind), write.State.Repository, write.Stored, write.At)
		if err != nil {
			return err
		}
		if changed.RowsAffected() != 1 {
			return store.ErrInterviewConflict
		}
		return insertWorkspaceEvent(ctx, q, store.InterviewEvent(store.InterviewSavedEvent, interview))
	})
	if err != nil {
		return core.Interview{}, err
	}
	return interview, nil
}
