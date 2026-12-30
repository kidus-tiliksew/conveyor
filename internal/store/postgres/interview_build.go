package postgres

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

var _ store.InterviewBuildStore = (*Store)(nil)

const (
	interviewBuildSelect = `SELECT revision, request_fingerprint, actor_id, result::text, created_at FROM interview_builds WHERE workspace_id=$1 AND interview_id=$2`
	interviewBuildInsert = `INSERT INTO interview_builds (workspace_id, interview_id, revision, request_fingerprint, actor_id, result, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7)`
	// The shared lock keeps the settings, the archive state and the roles as the
	// Build reads them, because every writer of them locks this row first.
	interviewBuildSettings = `SELECT config_version FROM workspaces WHERE id=$1 AND NOT archived FOR SHARE`
)

// interviewBuildRows is the PostgreSQL InterviewBuildRows of one transaction.
type interviewBuildRows struct {
	*decisionRows
	interview     core.Interview
	configVersion int64
}

// BuildInterview implements store.InterviewBuildStore.
func (s *Store) BuildInterview(ctx context.Context, request store.InterviewBuildRequest) (result store.InterviewBuildResult, replayed bool, err error) {
	ctx = dbmetrics.WithReadLabel(ctx, "BuildInterview")
	workspaceID := workspace(ctx)
	if err = store.PrepareInterviewBuild(ctx, workspaceID, request); err != nil {
		return store.InterviewBuildResult{}, false, err
	}
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		// This is the order of every other act: the mode locks, the document
		// lock, then rows. The interview's row comes last, and a save holds no
		// other lock.
		if err := lockDecisionPolicyChangeTx(ctx, tx); err != nil {
			return err
		}
		if err := lockArchiveAndDecisionsTx(ctx, tx); err != nil {
			return err
		}
		rows := &interviewBuildRows{decisionRows: &decisionRows{s: s, ctx: ctx, tx: tx, q: q}, interview: core.Interview{ID: request.InterviewID, WorkspaceID: workspaceID}}
		if err := tx.QueryRow(ctx, interviewBuildSettings, workspaceID).Scan(&rows.configVersion); err != nil {
			return notFound(err, "workspace %s", workspaceID)
		}
		var stored string
		if err := tx.QueryRow(ctx, interviewLock, workspaceID, request.InterviewID).Scan(&rows.interview.Revision, &stored, &rows.interview.CreatedAt, &rows.interview.UpdatedAt); err != nil {
			return notFound(err, "interview %s", request.InterviewID)
		}
		if err := rows.interview.DecodeStoredInterview([]byte(stored)); err != nil {
			return err
		}
		var err error
		result, replayed, err = store.BuildInterview(ctx, rows, request)
		return err
	})
	if err != nil {
		return store.InterviewBuildResult{}, false, err
	}
	return result, replayed, nil
}

// GetInterviewBuild implements store.InterviewBuildStore.
func (s *Store) GetInterviewBuild(ctx context.Context, interviewID string) (store.InterviewBuildResult, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetInterviewBuild")
	workspaceID := workspace(ctx)
	if workspaceID == "" {
		return store.InterviewBuildResult{}, store.ErrWorkspaceRequired
	}
	receipt, err := scanInterviewBuild(s.boundary.QueryRow(ctx, interviewBuildSelect, workspaceID, interviewID), interviewID)
	if err != nil {
		return store.InterviewBuildResult{}, notFound(err, "build of interview %s", interviewID)
	}
	return receipt.Result, nil
}

func scanInterviewBuild(row pgx.Row, interviewID string) (store.InterviewBuildReceipt, error) {
	receipt := store.InterviewBuildReceipt{InterviewID: interviewID}
	var result string
	if err := row.Scan(&receipt.Revision, &receipt.Fingerprint, &receipt.ActorID, &result, &receipt.CreatedAt); err != nil {
		return receipt, err
	}
	return receipt, json.Unmarshal([]byte(result), &receipt.Result)
}

func (r *interviewBuildRows) Interview() (core.Interview, error) { return r.interview, nil }

func (r *interviewBuildRows) Receipt() (*store.InterviewBuildReceipt, error) {
	receipt, err := scanInterviewBuild(r.tx.QueryRow(r.ctx, interviewBuildSelect, r.interview.WorkspaceID, r.interview.ID), r.interview.ID)
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	return &receipt, err
}

func (r *interviewBuildRows) Role(userID string) (core.WorkspaceRole, error) {
	return storedWorkspaceRoleTx(r.ctx, r.tx, r.interview.WorkspaceID, userID)
}

func (r *interviewBuildRows) Authority() (int64, core.DecisionMode, error) {
	modes, err := decisionModesTx(r.ctx, r.tx, r.interview.WorkspaceID, store.DecisionModeTarget{Scope: store.DecisionModeWorkspace, ID: r.interview.WorkspaceID})
	return r.configVersion, modes.Workspace, err
}

func (r *interviewBuildRows) CreateRequirement(requirement core.Requirement, first core.RequirementVersion) (core.RequirementVersion, error) {
	create, err := prepareRequirementCreate(r.ctx, requirement, first)
	if err != nil {
		return core.RequirementVersion{}, err
	}
	err = create.insertTx(r.ctx, r.tx, r.q)
	return create.first, err
}

func (r *interviewBuildRows) ConfirmRequirement(id string, version int) error {
	var requirement core.Requirement
	var confirmed core.RequirementVersion
	return confirmRequirementVersionTx(r.ctx, r.tx, r.q, &requirement, &confirmed, id, version, 0)
}

func (r *interviewBuildRows) CreateCrate(input store.CrateInput) (store.Crate, error) {
	input, err := store.NormalizeCrateInput(input)
	if err != nil {
		return store.Crate{}, err
	}
	actor := store.ActorFromContext(r.ctx)
	crate := newCrate(actor, r.interview.WorkspaceID, input)
	err = createCrateTx(r.ctx, r.tx, r.q, actor, input, &crate)
	return crate, err
}

func (r *interviewBuildRows) SetMode(target store.DecisionModeTarget, mode core.DecisionMode) error {
	return r.s.writeDecisionModeTx(r.ctx, r.tx, r.q, target, mode)
}

func (r *interviewBuildRows) CreateTask(ctx context.Context, task core.Task, attached store.TaskContextInput) error {
	return r.s.createTaskTx(ctx, r.tx, r.q, task, nil, attached, nil)
}

func (r *interviewBuildRows) SaveReceipt(receipt store.InterviewBuildReceipt) error {
	result, err := json.Marshal(receipt.Result)
	if err != nil {
		return err
	}
	_, err = r.tx.Exec(r.ctx, interviewBuildInsert, r.interview.WorkspaceID, receipt.InterviewID, receipt.Revision, receipt.Fingerprint, receipt.ActorID, result, receipt.CreatedAt)
	return err
}
