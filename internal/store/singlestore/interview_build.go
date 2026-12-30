package singlestore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

var _ store.InterviewBuildStore = (*Store)(nil)

const (
	interviewBuildSelect   = `SELECT revision, request_fingerprint, actor_id, result, created_at FROM interview_builds WHERE workspace_id=? AND interview_id=?`
	interviewBuildInsert   = `INSERT INTO interview_builds (workspace_id, interview_id, revision, request_fingerprint, actor_id, result, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`
	interviewBuildSettings = `SELECT config_version FROM workspaces WHERE id=? AND archived=FALSE FOR UPDATE`
	interviewBuildRole     = `SELECT b.role FROM workspace_role_bindings b JOIN users u ON u.id=b.user_id WHERE b.workspace_id=? AND b.user_id=? AND u.status='active'`
)

// interviewBuildRows is the SingleStore InterviewBuildRows of one transaction.
type interviewBuildRows struct {
	*decisionRows
	s             *Store
	interview     core.Interview
	configVersion int64
}

// BuildInterview implements store.InterviewBuildStore.
func (s *Store) BuildInterview(ctx context.Context, request store.InterviewBuildRequest) (result store.InterviewBuildResult, replayed bool, err error) {
	ctx = dbmetrics.WithReadLabel(ctx, "BuildInterview")
	ws, err := workspace(ctx)
	if err != nil {
		return store.InterviewBuildResult{}, false, err
	}
	if err = store.PrepareInterviewBuild(ctx, ws, request); err != nil {
		return store.InterviewBuildResult{}, false, err
	}
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		// This is the order of every other act: the mode locks, the claim that
		// shows the last role change, the document locks with the workspace row,
		// then the interview's row. A save holds no other lock.
		if err := s.lockDecisionPolicyChangeTx(ctx, tx); err != nil {
			return err
		}
		if _, err := claimWorkspaceAccess(ctx, tx, ws); err != nil {
			return err
		}
		if err := lockDecisionsTx(ctx, tx); err != nil {
			return err
		}
		rows := &interviewBuildRows{decisionRows: &decisionRows{ctx: ctx, tx: tx}, s: s, interview: core.Interview{ID: request.InterviewID, WorkspaceID: ws}}
		if err := tx.QueryRowContext(ctx, interviewBuildSettings, ws).Scan(&rows.configVersion); err != nil {
			return notFound(err, "workspace %s", ws)
		}
		var stored string
		if err := tx.QueryRowContext(ctx, interviewLock, ws, request.InterviewID).Scan(&rows.interview.Revision, &stored, &rows.interview.CreatedAt, &rows.interview.UpdatedAt); err != nil {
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
	ws, err := workspace(ctx)
	if err != nil {
		return store.InterviewBuildResult{}, err
	}
	receipt, err := scanInterviewBuild(backendRow(ctx, s.db, interviewBuildSelect, ws, interviewID), interviewID)
	if err != nil {
		return store.InterviewBuildResult{}, notFound(err, "build of interview %s", interviewID)
	}
	return receipt.Result, nil
}

func scanInterviewBuild(row documentScanner, interviewID string) (store.InterviewBuildReceipt, error) {
	receipt := store.InterviewBuildReceipt{InterviewID: interviewID}
	var result string
	if err := row.Scan(&receipt.Revision, &receipt.Fingerprint, &receipt.ActorID, &result, &receipt.CreatedAt); err != nil {
		return receipt, err
	}
	return receipt, json.Unmarshal([]byte(result), &receipt.Result)
}

func (r *interviewBuildRows) Interview() (core.Interview, error) { return r.interview, nil }

func (r *interviewBuildRows) Receipt() (*store.InterviewBuildReceipt, error) {
	receipt, err := scanInterviewBuild(r.tx.QueryRowContext(r.ctx, interviewBuildSelect, r.interview.WorkspaceID, r.interview.ID), r.interview.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &receipt, err
}

func (r *interviewBuildRows) Role(userID string) (core.WorkspaceRole, error) {
	var role core.WorkspaceRole
	err := r.tx.QueryRowContext(r.ctx, interviewBuildRole, r.interview.WorkspaceID, userID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return role, err
}

func (r *interviewBuildRows) Authority() (int64, core.DecisionMode, error) {
	target := store.DecisionModeTarget{Scope: store.DecisionModeWorkspace, ID: r.interview.WorkspaceID}
	modes, err := scanDecisionModes(r.tx.QueryRowContext(r.ctx, decisionModeSelects[target.Scope], r.interview.WorkspaceID, target.ID), target)
	return r.configVersion, modes.Workspace, err
}

func (r *interviewBuildRows) CreateRequirement(requirement core.Requirement, first core.RequirementVersion) (core.RequirementVersion, error) {
	create, err := prepareRequirementCreate(r.ctx, requirement, first)
	if err != nil {
		return core.RequirementVersion{}, err
	}
	err = create.insertTx(r.ctx, r.tx)
	return create.first, err
}

func (r *interviewBuildRows) ConfirmRequirement(id string, version int) error {
	var requirement core.Requirement
	var confirmed core.RequirementVersion
	return confirmRequirementVersionTx(r.ctx, r.tx, &requirement, &confirmed, id, version, 0)
}

func (r *interviewBuildRows) CreateCrate(input store.CrateInput) (store.Crate, error) {
	input, err := store.NormalizeCrateInput(input)
	if err != nil {
		return store.Crate{}, err
	}
	crate := newCrate(store.ActorFromContext(r.ctx), r.interview.WorkspaceID, input)
	err = createCrateTx(r.ctx, r.tx, input, &crate)
	return crate, err
}

func (r *interviewBuildRows) SetMode(target store.DecisionModeTarget, mode core.DecisionMode) error {
	return writeDecisionModeTx(r.ctx, r.tx, target, mode)
}

func (r *interviewBuildRows) CreateTask(ctx context.Context, task core.Task, attached store.TaskContextInput) error {
	// No other act can know the new ID, so this lock never waits.
	if err := r.s.lockTaskOperation(ctx, r.tx, r.interview.WorkspaceID, task.ID); err != nil {
		return err
	}
	return r.s.createTaskTx(ctx, r.tx, task, nil, attached, nil)
}

func (r *interviewBuildRows) SaveReceipt(receipt store.InterviewBuildReceipt) error {
	result, err := json.Marshal(receipt.Result)
	if err != nil {
		return err
	}
	_, err = r.tx.ExecContext(r.ctx, interviewBuildInsert, r.interview.WorkspaceID, receipt.InterviewID, receipt.Revision, receipt.Fingerprint, receipt.ActorID, string(result), receipt.CreatedAt)
	return err
}
