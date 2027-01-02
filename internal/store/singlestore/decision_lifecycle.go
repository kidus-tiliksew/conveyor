package singlestore

import (
	"context"
	"database/sql"
	"encoding/json"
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

func (r *decisionRows) SaveDecisionLinks(d core.Decision) error {
	requirementIDs, governs := store.EncodeDecisionLinks(d)
	_, err := documentExec(r.ctx, r.tx, `UPDATE decisions SET requirement_ids=?,governs=? WHERE workspace_id=? AND id=?`,
		string(requirementIDs), string(governs), documentWorkspace(r.ctx), d.ID)
	return err
}

func (r *decisionRows) AppendDecisionEvent(kind string, payload any) error {
	return insertWorkspaceEvent(r.ctx, r.tx, core.Event{Kind: kind, Payload: core.JSONPayload(payload)})
}

func (r *decisionRows) RecomputeSweep(decision core.Decision) error {
	return recomputeDecisionSupersessionSweepTx(r.ctx, r.tx, decision)
}

func (r *decisionRows) DecisionState(taskID string) (store.TaskDecisionState, error) {
	ws := documentWorkspace(r.ctx)
	var state store.TaskDecisionState
	var err error
	target := store.DecisionModeTarget{Scope: store.DecisionModeTask, ID: taskID}
	if state.Modes, err = scanDecisionModes(documentRow(r.ctx, r.tx, decisionModeSelects[target.Scope], ws, taskID), target); err != nil {
		return state, err
	}
	if err = documentRow(r.ctx, r.tx, `SELECT repo_name FROM tasks WHERE workspace_id=? AND id=?`, ws, taskID).Scan(&state.Repository); err != nil {
		return state, notFound(err, "task %s", taskID)
	}
	texts := func(query string) ([]string, error) {
		rows, err := documentRows(r.ctx, r.tx, query, ws, taskID)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var text string
			if err = rows.Scan(&text); err != nil {
				return nil, err
			}
			out = append(out, text)
		}
		return out, rows.Err()
	}
	if state.ConfirmationRequired, err = texts(`SELECT decision_id FROM decision_confirmations WHERE workspace_id=? AND task_id=? ORDER BY decision_id`); err != nil {
		return state, err
	}
	reviews, err := decisionReviewsTx(r.ctx, r.tx, taskID)
	if err != nil || len(reviews) == 0 {
		return state, err
	}
	rounds, err := reviewRoundSeatsTx(r.ctx, r.tx, taskID)
	if err != nil {
		return state, err
	}
	state.Reviewed = store.EffectiveDecisionReviews(rounds, reviews)
	return state, nil
}

func decisionReviewsTx(ctx context.Context, tx *sql.Tx, taskID string) ([]store.DecisionReview, error) {
	rows, err := documentRows(ctx, tx, `SELECT review_round,review_seat,head_sha,work_order_id,approved,decision_ids FROM decision_reviews WHERE workspace_id=? AND task_id=?`, documentWorkspace(ctx), taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var reviews []store.DecisionReview
	for rows.Next() {
		var review store.DecisionReview
		var ids string
		if err = rows.Scan(&review.Round, &review.Seat, &review.HeadSHA, &review.WorkOrderID, &review.Approved, &ids); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(ids), &review.DecisionIDs); err != nil {
			return nil, fmt.Errorf("decode the decisions that a review of task %s judged: %w", taskID, err)
		}
		reviews = append(reviews, review)
	}
	return reviews, rows.Err()
}

func (r *decisionRows) PendingFactoryOwned(taskID string) ([]core.Decision, error) {
	if taskID == "" {
		return factoryDecisions(r.ctx, r.tx, ` FOR UPDATE`, `lifecycle='pending' AND owner_kind='factory'`)
	}
	return factoryDecisions(r.ctx, r.tx, ` FOR UPDATE`, taskPendingDecisionSQL+` AND owner_kind='factory'`, taskID, taskID)
}

func (r *decisionRows) RequireConfirmation(decision core.Decision, requiredBy string, at time.Time) error {
	_, err := documentExec(r.ctx, r.tx, `INSERT IGNORE INTO decision_confirmations(workspace_id,task_id,decision_id,required_by,required_at) VALUES(?,?,?,?,?)`, documentWorkspace(r.ctx), decision.OriginTaskID, decision.ID, requiredBy, at)
	return err
}

func (r *decisionRows) RecordDecisionReview(review store.DecisionReview) error {
	_, err := documentExec(r.ctx, r.tx, `INSERT INTO decision_reviews(workspace_id,task_id,review_round,review_seat,head_sha,work_order_id,approved,decision_ids,recorded_at) VALUES(?,?,?,?,?,?,?,?,?)`,
		documentWorkspace(r.ctx), review.TaskID, review.Round, review.Seat, review.HeadSHA, review.WorkOrderID, review.Approved, string(core.JSONPayload(review.DecisionIDs)), review.At)
	return err
}

// lockDecisionPolicyTx locks the workspace's own mode row, which it creates when
// no person set a mode. The modes, the decisions, their confirmations and their
// reviews share the row's partition. Every writer of one of them holds the row,
// so the next holder sees what an earlier one committed, which a lock row on
// another partition does not prove.
func lockDecisionPolicyTx(ctx context.Context, tx *sql.Tx) error {
	ws := documentWorkspace(ctx)
	if _, err := documentExec(ctx, tx, decisionModeReserve, ws, string(store.DecisionModeWorkspace), ws); err != nil {
		return err
	}
	var mode sql.NullString
	return documentRow(ctx, tx, decisionModeLock, ws, string(store.DecisionModeWorkspace), ws).Scan(&mode)
}

// lockDecisionPolicyChangeTx also waits for each merge act that relies on the
// present modes. The caller holds its task lock, when it needs one.
func (s *Store) lockDecisionPolicyChangeTx(ctx context.Context, tx *sql.Tx) error {
	if err := s.lockTaskOperation(ctx, tx, documentWorkspace(ctx), store.DecisionPolicyLockKey); err != nil {
		return err
	}
	return lockDecisionPolicyTx(ctx, tx)
}

// recordSubmittedDecisionsTx stores the decisions of one submission with their
// receipt. order is the row as it was before the submission changed it.
func recordSubmittedDecisionsTx(ctx context.Context, tx *sql.Tx, taskID, headSHA string, prepared *store.PreparedTaskDecisions, order core.WorkOrder) error {
	if prepared == nil {
		return nil
	}
	last, err := claimTaskDecisions(ctx, tx, taskID)
	if err != nil {
		return err
	}
	if err = lockDecisionPolicyTx(ctx, tx); err != nil {
		return err
	}
	if err = lockDecisionsTx(ctx, tx); err != nil {
		return err
	}
	recorded, err := store.RecordTaskDecisions(ctx, &decisionRows{ctx: ctx, tx: tx}, taskID, prepared, order)
	if err != nil {
		return err
	}
	if newest := recorded[len(recorded)-1].ID; newest != last {
		if err = setClaim(ctx, tx, taskDecisionClaim(ctx, taskID), newest); err != nil {
			return err
		}
	}
	return taskEvent(ctx, tx, store.TaskDecisionReceiptEvent(order, headSHA, recorded))
}

// reviewedDecisionRowsTx returns the rows for a verdict on the task and the
// decisions that wait for it. A task that never recorded one takes no lock.
func reviewedDecisionRowsTx(ctx context.Context, tx *sql.Tx, taskID string) (*decisionRows, []core.Decision, error) {
	rows := &decisionRows{ctx: ctx, tx: tx}
	last, err := claimTaskDecisions(ctx, tx, taskID)
	if err != nil || last == "" {
		return rows, nil, err
	}
	if err = lockDecisionPolicyTx(ctx, tx); err != nil {
		return rows, nil, err
	}
	pending, err := rows.TaskPending(taskID)
	return rows, pending, err
}

// GetTaskDecisionState implements store.DocumentStore. It holds the policy row
// while it reads, because a merge asks the forge on this answer.
func (s *Store) GetTaskDecisionState(ctx context.Context, taskID string) (store.TaskDecisionState, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetTaskDecisionState")
	var state store.TaskDecisionState
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if err := lockDecisionPolicyTx(ctx, tx); err != nil {
			return err
		}
		rows := &decisionRows{ctx: ctx, tx: tx}
		var err error
		if state, err = rows.DecisionState(taskID); err != nil {
			return err
		}
		state.Pending, err = factoryDecisions(ctx, tx, "", taskPendingDecisionSQL, taskID, taskID)
		return err
	})
	return state, err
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

// SetDecisionScope runs under the same locks as an adoption, so a merge that
// replaces the decision and this change run one after the other.
func (s *Store) SetDecisionScope(ctx context.Context, id string, links core.DecisionLinks) (core.Decision, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "SetDecisionScope")
	links, err := store.PrepareDecisionScope(links)
	if err != nil {
		return core.Decision{}, err
	}
	if err = store.CheckDecisionRepositories(ctx, s, core.Decision{Governs: links.Governs}); err != nil {
		return core.Decision{}, err
	}
	// The answer is read inside the transaction. A read after the commit could
	// show the links of another change that committed in between.
	var saved core.Decision
	err = s.replacementTx(ctx, id, func(tx *sql.Tx) error {
		decision, err := store.SetDecisionScope(ctx, &decisionRows{ctx: ctx, tx: tx}, id, links)
		if err != nil {
			return err
		}
		saved, err = readDecisionTx(ctx, tx, decision.ID)
		return err
	})
	if err != nil {
		return core.Decision{}, err
	}
	return saved, nil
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
	for _, key := range store.DecisionMergeLockKeys(decisionIDs) {
		if err := s.lockOnTaskSession(ctx, documentWorkspace(ctx), taskID, key); err != nil {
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
		if err = lockDecisionPolicyTx(ctx, rows.tx); err != nil {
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
		if err = lockDecisionPolicyTx(ctx, tx); err != nil {
			return err
		}
		if err = lockDecisionsTx(ctx, tx); err != nil {
			return err
		}
	}
	return store.SettleTaskDecisions(ctx, &decisionRows{ctx: ctx, tx: tx}, taskID, state, reviewed)
}
