package singlestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/s2log"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

// decisionRows is the SingleStore DecisionRows of one transaction. SingleStore
// has no CHECK constraint, so the shared rules above it are what keeps the
// ownership and link fields valid.
type decisionRows struct {
	ctx context.Context
	tx  *sql.Tx
}

func (r *decisionRows) LockDecision(id string) (core.Decision, error) {
	return scanDecision(documentRow(r.ctx, r.tx, decisionSelect+` WHERE workspace_id=? AND id=? FOR UPDATE`, documentWorkspace(r.ctx), id), id)
}

// factoryDecisions reads the matching factory decisions. lock is empty or a
// locking clause.
func factoryDecisions(ctx context.Context, db s2log.Executor, lock, where string, args ...any) ([]core.Decision, error) {
	rows, err := documentRows(ctx, db, decisionSelect+` WHERE workspace_id=? AND author_kind='factory' AND `+where+` ORDER BY CAST(SUBSTRING(id,5) AS SIGNED)`+lock, append([]any{documentWorkspace(ctx)}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Decision
	for rows.Next() {
		decision, err := scanDecision(rows, "")
		if err != nil {
			return nil, err
		}
		out = append(out, decision)
	}
	return out, rows.Err()
}

// taskPendingDecisionSQL narrows by the indexed part of the task ID and then
// compares all of it.
const taskPendingDecisionSQL = `origin_task_key=LEFT(?,191) AND lifecycle='pending' AND origin_task_id=?`

func (r *decisionRows) TaskPending(taskID string) ([]core.Decision, error) {
	return factoryDecisions(r.ctx, r.tx, ` FOR UPDATE`, taskPendingDecisionSQL, taskID, taskID)
}

func (r *decisionRows) Recorded(decision core.Decision) ([]core.Decision, error) {
	return factoryDecisions(r.ctx, r.tx, "", `origin=? AND statement=? AND COALESCE(origin_session_id,'')=? AND COALESCE(origin_task_id,'')=?`,
		string(decision.Origin), decision.Statement, decision.OriginSessionID, decision.OriginTaskID)
}

func (r *decisionRows) CheckRequirement(id string) error {
	var current sql.NullInt64
	var archivedAt *time.Time
	err := documentRow(r.ctx, r.tx, `SELECT current_version,archived_at FROM requirements WHERE workspace_id=? AND id=?`, documentWorkspace(r.ctx), id).Scan(&current, &archivedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return &store.TaskContextReferenceError{Kind: "requirement", ID: id, Reason: store.ContextReasonNotFound}
	}
	if err != nil {
		return err
	}
	return store.ValidateContextDocument("requirement", id, int(current.Int64), archivedAt != nil)
}

func (r *decisionRows) NextDecisionID() (string, error) { return nextDecisionIDTx(r.ctx, r.tx) }

func (r *decisionRows) InsertDecision(decision core.Decision) (core.Decision, error) {
	decision.Workspace = documentWorkspace(r.ctx)
	return decision, insertDecisionTx(r.ctx, r.tx, decision)
}

func (r *decisionRows) SaveDecision(d core.Decision) error {
	_, err := documentExec(r.ctx, r.tx, `UPDATE decisions SET status=?,confirmed_by=?,confirmed_at=?,dismissed_by=?,dismissed_at=?,superseded_by=?,owner_kind=?,adopted_by=?,adopted_at=? WHERE workspace_id=? AND id=?`,
		string(d.Status), nullString(d.ConfirmedBy), nullDecisionTime(d.ConfirmedAt), nullString(d.DismissedBy), nullDecisionTime(d.DismissedAt), nullString(d.SupersededBy), string(d.OwnerKind), nullString(d.AdoptedBy), nullDecisionTime(d.AdoptedAt), documentWorkspace(r.ctx), d.ID)
	return err
}

func (r *decisionRows) AppendDecisionEvent(kind string, payload any) error {
	return insertWorkspaceEvent(r.ctx, r.tx, core.Event{Kind: kind, Payload: core.JSONPayload(payload)})
}

func (r *decisionRows) RecomputeSweep(decision core.Decision) error {
	return recomputeDecisionSupersessionSweepTx(r.ctx, r.tx, decision)
}

func nullDecisionTime(at time.Time) any {
	if at.IsZero() {
		return nil
	}
	return at
}

// nextDecisionIDTx takes the workspace's next decision number. The sequence row
// orders every writer that asks for one.
func nextDecisionIDTx(ctx context.Context, tx *sql.Tx) (string, error) {
	if _, err := documentExec(ctx, tx, `INSERT INTO decision_sequences(workspace_id,high_water_mark) VALUES(?,1) ON DUPLICATE KEY UPDATE high_water_mark=high_water_mark+1`, documentWorkspace(ctx)); err != nil {
		return "", err
	}
	var high int
	err := documentRow(ctx, tx, `SELECT high_water_mark FROM decision_sequences WHERE workspace_id=?`, documentWorkspace(ctx)).Scan(&high)
	return "DEC-" + strconv.Itoa(high), err
}

func insertDecisionTx(ctx context.Context, tx *sql.Tx, d core.Decision) error {
	requirementIDs, governs := store.EncodeDecisionLinks(d)
	_, err := documentExec(ctx, tx, `INSERT INTO decisions(workspace_id,id,statement,context,alternatives_rejected,status,origin,origin_session_id,origin_task_id,supersedes,created_at,kind,summary,requirement_ids,governs,target_state,transition_rules,rollback_plan,author_kind,owner_kind) VALUES(?,?,?,?,?,'proposed',?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		documentWorkspace(ctx), d.ID, d.Statement, d.Context, d.AlternativesRejected, string(d.Origin), nullString(d.OriginSessionID), nullString(d.OriginTaskID), nullString(d.Supersedes), d.CreatedAt,
		string(d.Kind), d.Summary, string(requirementIDs), string(governs), d.TargetState, d.TransitionRules, d.RollbackPlan, string(d.AuthorKind), string(d.OwnerKind))
	return err
}

// decisionAct runs one decision act under the locks that a confirmation takes
// and returns the decision as a read serves it.
func (s *Store) decisionAct(ctx context.Context, tx func(func(*sql.Tx) error) error, act func(*decisionRows) (core.Decision, error)) (core.Decision, error) {
	var decision core.Decision
	err := tx(func(tx *sql.Tx) error {
		var err error
		decision, err = act(&decisionRows{ctx: ctx, tx: tx})
		return err
	})
	if err != nil {
		return core.Decision{}, decisionSupersessionConflict(err, decision)
	}
	return s.GetDecision(ctx, decision.ID)
}

func (s *Store) AdoptDecision(ctx context.Context, id string) (core.Decision, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "AdoptDecision")
	return s.decisionAct(ctx, func(fn func(*sql.Tx) error) error { return s.replacementTx(ctx, id, fn) }, func(rows *decisionRows) (core.Decision, error) {
		return store.AdoptDecision(ctx, rows, id)
	})
}

// replacementTx runs fn in one transaction that holds the replacement lock of
// replaced, when there is one, and then the document locks. A merge that holds
// the replacement lock asks for the document locks, so no act takes them first.
func (s *Store) replacementTx(ctx context.Context, replaced string, fn func(*sql.Tx) error) error {
	ws, err := workspace(ctx)
	if err != nil {
		return err
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if replaced != "" {
			if err := s.lockTaskOperation(ctx, tx, ws, store.DecisionReplaceLockKey(replaced)); err != nil {
				return err
			}
		}
		if err := lockDecisionsTx(ctx, tx); err != nil {
			return err
		}
		return fn(tx)
	})
}

// WithDecisionReplaceLocks takes every lock on the transaction that holds the
// task's lock. A connection for each one could use up the pool, and the merge
// would then wait for a connection that only it can free. The locks end with the
// task's lock.
func (s *Store) WithDecisionReplaceLocks(ctx context.Context, taskID string, decisionIDs []string, fn func(context.Context) error) error {
	for _, id := range decisionIDs {
		if err := s.lockOnTaskSession(ctx, documentWorkspace(ctx), taskID, store.DecisionReplaceLockKey(id)); err != nil {
			return err
		}
	}
	return fn(ctx)
}

func (s *Store) ListTaskPendingDecisions(ctx context.Context, taskID string) ([]core.Decision, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListTaskPendingDecisions")
	return factoryDecisions(ctx, s.db, "", taskPendingDecisionSQL, taskID, taskID)
}

// taskDecisionClaim names the claim row that holds the last decision recorded
// for a task. The task-operation lock alone does not prove that this decision is
// visible, because its row is on another partition. The claim row carries its
// ID across, so a task without one needs no document lock at its end.
func taskDecisionClaim(ctx context.Context, taskID string) string {
	return "task-decisions:" + documentWorkspace(ctx) + ":" + taskID
}

// claimTaskDecisions takes the task's claim and waits until the last recorded
// decision is visible. It returns that decision's ID, or "" for none.
func claimTaskDecisions(ctx context.Context, tx *sql.Tx, taskID string) (string, error) {
	last, err := claimKey(ctx, tx, taskDecisionClaim(ctx, taskID))
	if err != nil || last == "" {
		return "", err
	}
	visible, err := awaitClaimedVisibility(ctx, func() (bool, error) {
		var count int
		err := documentRow(ctx, tx, `SELECT COUNT(*) FROM decisions WHERE workspace_id=? AND id=?`, documentWorkspace(ctx), last).Scan(&count)
		return count == 1, err
	})
	if err == nil && !visible {
		err = fmt.Errorf("%w: decision %s of task %s is not visible", store.ErrRetryable, last, taskID)
	}
	return last, err
}

func (s *Store) RecordTaskDecision(ctx context.Context, request store.TaskDecisionRequest) (core.Decision, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordTaskDecision")
	decision, err := store.PrepareTaskDecision(request)
	if err != nil {
		return core.Decision{}, err
	}
	if err = store.CheckDecisionRepositories(ctx, s, decision); err != nil {
		return core.Decision{}, err
	}
	return s.decisionAct(ctx, func(fn func(*sql.Tx) error) error { return s.taskTx(ctx, request.TaskID, fn) }, func(rows *decisionRows) (core.Decision, error) {
		order, err := lockedOrderRow(ctx, rows.tx, request.Claim.WorkOrderID)
		if err != nil {
			return core.Decision{}, err
		}
		last, err := claimTaskDecisions(ctx, rows.tx, request.TaskID)
		if err != nil {
			return core.Decision{}, err
		}
		if err = lockDecisionsTx(ctx, rows.tx); err != nil {
			return core.Decision{}, err
		}
		recorded, err := store.RecordTaskDecision(ctx, rows, request, decision, order)
		if err != nil || recorded.ID == last {
			return recorded, err
		}
		return recorded, setClaim(ctx, rows.tx, taskDecisionClaim(ctx, request.TaskID), recorded.ID)
	})
}

func (s *Store) ActivateInitialDecision(ctx context.Context, decision core.Decision) (core.Decision, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ActivateInitialDecision")
	decision, err := store.PrepareInitialDecision(decision)
	if err != nil {
		return core.Decision{}, err
	}
	if err = store.CheckDecisionRepositories(ctx, s, decision); err != nil {
		return core.Decision{}, err
	}
	// The document locks also keep two starts from recording the same choice twice.
	return s.decisionAct(ctx, func(fn func(*sql.Tx) error) error { return s.replacementTx(ctx, decision.Supersedes, fn) }, func(rows *decisionRows) (core.Decision, error) {
		return store.ActivateInitialDecision(ctx, rows, decision)
	})
}

// lockDecisionsTx takes the document lock and then the workspace row, in the
// order of a confirmation, for a caller that already holds its task locks.
func lockDecisionsTx(ctx context.Context, tx *sql.Tx) error {
	if err := lockDocumentCorpusTx(ctx, tx, documentWorkspace(ctx)); err != nil {
		return err
	}
	return lockArchiveAndDecisionsTx(ctx, tx)
}

// settleTaskDecisionsTx ends the wait of the task's pending decisions. Only a
// merge replaces a decision and opens supersession records, so only a merge
// takes the document locks. A start-over holds document rows by now, and an
// archive takes those locks before the rows.
func settleTaskDecisionsTx(ctx context.Context, tx *sql.Tx, taskID string, state core.TaskState, reviewed bool) error {
	last, err := claimTaskDecisions(ctx, tx, taskID)
	if err != nil || last == "" {
		return err
	}
	if state == core.TaskMerged {
		if err = lockDecisionsTx(ctx, tx); err != nil {
			return err
		}
	}
	return store.SettleTaskDecisions(ctx, &decisionRows{ctx: ctx, tx: tx}, taskID, state, reviewed)
}
