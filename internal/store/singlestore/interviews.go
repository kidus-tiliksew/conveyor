package singlestore

import (
	"context"
	"database/sql"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

var _ store.InterviewStore = (*Store)(nil)

const (
	interviewWorkspace = `SELECT id FROM workspaces WHERE id=?`
	interviewInsert    = `INSERT INTO requirement_interviews (workspace_id, id, revision, project_kind, repository, state, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`
	interviewSelect    = `SELECT revision, state, created_at, updated_at FROM requirement_interviews WHERE workspace_id=? AND id=?`
	interviewCount     = `SELECT COUNT(*) FROM requirement_interviews WHERE workspace_id=?`
	interviewPage      = `SELECT id, revision, project_kind, repository, created_at, updated_at FROM requirement_interviews WHERE workspace_id=? ORDER BY updated_at DESC, id LIMIT ? OFFSET ?`
	// The lock, the revision and the state share one row, so the next holder
	// reads the revision that the previous holder committed.
	interviewLock   = `SELECT revision, state, created_at, updated_at FROM requirement_interviews WHERE workspace_id=? AND id=? FOR UPDATE`
	interviewBuilt  = `SELECT COUNT(*) FROM interview_builds WHERE workspace_id=? AND interview_id=?`
	interviewUpdate = `UPDATE requirement_interviews SET revision=revision+1, project_kind=?, repository=?, state=?, updated_at=? WHERE workspace_id=? AND id=? AND revision=?`
)

// CreateInterview implements store.InterviewStore.
func (s *Store) CreateInterview(ctx context.Context, state core.InterviewState) (core.Interview, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateInterview")
	ws, err := workspace(ctx)
	if err != nil {
		return core.Interview{}, err
	}
	write, err := store.PrepareInterviewWrite(ctx, ws, state)
	if err != nil {
		return core.Interview{}, err
	}
	interview, err := write.NewInterview()
	if err != nil {
		return core.Interview{}, err
	}
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		var found string
		if err := tx.QueryRowContext(ctx, interviewWorkspace, ws).Scan(&found); err != nil {
			return notFound(err, "workspace %s", ws)
		}
		if _, err := tx.ExecContext(ctx, interviewInsert, ws, interview.ID, interview.Revision, string(write.State.ProjectKind), write.State.Repository, string(write.Stored), interview.CreatedAt, interview.UpdatedAt); err != nil {
			return err
		}
		return insertWorkspaceEvent(ctx, tx, store.InterviewEvent(store.InterviewCreatedEvent, interview))
	})
	if err != nil {
		return core.Interview{}, err
	}
	return interview, nil
}

// ListInterviews implements store.InterviewStore.
func (s *Store) ListInterviews(ctx context.Context, query store.InterviewListQuery) (store.InterviewPage, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListInterviews")
	ws, err := workspace(ctx)
	if err != nil {
		return store.InterviewPage{}, err
	}
	query = query.Normalized()
	page := store.InterviewPage{Items: []core.InterviewSummary{}}
	if err := backendRow(ctx, s.db, interviewCount, ws).Scan(&page.Total); err != nil {
		return store.InterviewPage{}, err
	}
	rows, err := backendRows(ctx, s.db, interviewPage, ws, query.Limit, query.Offset)
	if err != nil {
		return store.InterviewPage{}, err
	}
	defer rows.Close()
	for rows.Next() {
		item := core.InterviewSummary{WorkspaceID: ws}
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
	ws, err := workspace(ctx)
	if err != nil {
		return core.Interview{}, err
	}
	interview := core.Interview{ID: id, WorkspaceID: ws}
	var stored string
	if err := backendRow(ctx, s.db, interviewSelect, ws, id).Scan(&interview.Revision, &stored, &interview.CreatedAt, &interview.UpdatedAt); err != nil {
		return core.Interview{}, notFound(err, "interview %s", id)
	}
	interview.CreatedAt, interview.UpdatedAt = interview.CreatedAt.UTC(), interview.UpdatedAt.UTC()
	err = interview.DecodeStoredInterview([]byte(stored))
	return interview, err
}

// SaveInterview implements store.InterviewStore. The row lock tells a missing
// interview from a stale revision, and the update names the revision again.
func (s *Store) SaveInterview(ctx context.Context, id string, expectedRevision int64, state core.InterviewState) (core.Interview, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "SaveInterview")
	ws, err := workspace(ctx)
	if err != nil {
		return core.Interview{}, err
	}
	write, err := store.PrepareInterviewWrite(ctx, ws, state)
	if err != nil {
		return core.Interview{}, err
	}
	var interview core.Interview
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		var revision int64
		var stored string
		var createdAt, updatedAt time.Time
		if err := tx.QueryRowContext(ctx, interviewLock, ws, id).Scan(&revision, &stored, &createdAt, &updatedAt); err != nil {
			return notFound(err, "interview %s", id)
		}
		// A Build holds the same row lock until its receipt is stored. The two
		// rows share one partition, so the lock shows the receipt too.
		var built int
		if err := tx.QueryRowContext(ctx, interviewBuilt, ws, id).Scan(&built); err != nil {
			return err
		}
		var err error
		if interview, err = write.Replace(id, []byte(stored), revision, expectedRevision, built > 0, createdAt); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, interviewUpdate, string(write.State.ProjectKind), write.State.Repository, string(write.Stored), write.At, ws, id, expectedRevision)
		if err != nil {
			return err
		}
		if changed, err := result.RowsAffected(); err != nil {
			return err
		} else if changed != 1 {
			return store.ErrInterviewConflict
		}
		return insertWorkspaceEvent(ctx, tx, store.InterviewEvent(store.InterviewSavedEvent, interview))
	})
	if err != nil {
		return core.Interview{}, err
	}
	return interview, nil
}
