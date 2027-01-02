package postgres

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

// decisionRows is the PostgreSQL DecisionRows of one transaction.
type decisionRows struct {
	s   *Store
	ctx context.Context
	tx  pgx.Tx
	q   *db.Queries
}

func (r *decisionRows) LockDecision(id string) (core.Decision, error) {
	return scanDecision(r.tx.QueryRow(r.ctx, decisionSelect+` WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspace(r.ctx), id), id)
}

// factory reads the matching factory decisions. lock is empty or a locking clause.
func (r *decisionRows) factory(lock, where string, args ...any) ([]core.Decision, error) {
	rows, err := r.tx.Query(r.ctx, decisionSelect+` WHERE workspace_id=$1 AND author_kind='factory' AND `+where+` ORDER BY substring(id from 5)::integer`+lock, append([]any{workspace(r.ctx)}, args...)...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (core.Decision, error) { return scanDecision(row, "") })
}

func (r *decisionRows) TaskPending(taskID string) ([]core.Decision, error) {
	return r.factory(` FOR UPDATE`, `origin_task_id=$2 AND lifecycle='pending'`, taskID)
}

func (r *decisionRows) Recorded(decision core.Decision) ([]core.Decision, error) {
	return r.factory("", `origin=$2 AND statement=$3 AND coalesce(origin_session_id,'')=$4 AND coalesce(origin_task_id,'')=$5`,
		string(decision.Origin), decision.Statement, decision.OriginSessionID, decision.OriginTaskID)
}

func (r *decisionRows) CheckRequirement(id string) error {
	var current *int
	var archivedAt *time.Time
	err := r.tx.QueryRow(r.ctx, `SELECT current_version,archived_at FROM requirements WHERE workspace_id=$1 AND id=$2 FOR SHARE`, workspace(r.ctx), id).Scan(&current, &archivedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return &store.TaskContextReferenceError{Kind: "requirement", ID: id, Reason: store.ContextReasonNotFound}
	}
	if err != nil {
		return err
	}
	version := 0
	if current != nil {
		version = *current
	}
	return store.ValidateContextDocument("requirement", id, version, archivedAt != nil)
}

func (r *decisionRows) NextDecisionID() (string, error) { return nextDecisionIDTx(r.ctx, r.tx) }

func (r *decisionRows) InsertDecision(decision core.Decision) (core.Decision, error) {
	decision.Workspace = workspace(r.ctx)
	return decision, insertDecisionTx(r.ctx, r.tx, decision)
}

func (r *decisionRows) SaveDecision(d core.Decision) error {
	_, err := r.tx.Exec(r.ctx, `UPDATE decisions SET status=$3,confirmed_by=$4,confirmed_at=$5,dismissed_by=$6,dismissed_at=$7,superseded_by=$8,owner_kind=$9,adopted_by=$10,adopted_at=$11 WHERE workspace_id=$1 AND id=$2`,
		workspace(r.ctx), d.ID, string(d.Status), nullString(d.ConfirmedBy), nullDecisionTime(d.ConfirmedAt), nullString(d.DismissedBy), nullDecisionTime(d.DismissedAt), nullString(d.SupersededBy), string(d.OwnerKind), nullString(d.AdoptedBy), nullDecisionTime(d.AdoptedAt))
	return err
}

func (r *decisionRows) SaveDecisionLinks(d core.Decision) error {
	requirementIDs, governs := store.EncodeDecisionLinks(d)
	_, err := r.tx.Exec(r.ctx, `UPDATE decisions SET requirement_ids=$3,governs=$4 WHERE workspace_id=$1 AND id=$2`, workspace(r.ctx), d.ID, requirementIDs, governs)
	return err
}

func (r *decisionRows) AppendDecisionEvent(kind string, payload any) error {
	return insertWorkspaceEvent(r.ctx, r.q, core.Event{Kind: kind, Payload: core.JSONPayload(payload)})
}

func (r *decisionRows) RecomputeSweep(decision core.Decision) error {
	return recomputeDecisionSupersessionSweepTx(r.ctx, r.tx, r.q, decision)
}

func (r *decisionRows) DecisionState(taskID string) (store.TaskDecisionState, error) {
	return decisionStateTx(r.ctx, r.tx, taskID)
}

func (r *decisionRows) PendingFactoryOwned(taskID string) ([]core.Decision, error) {
	return r.factory(` FOR UPDATE`, `lifecycle='pending' AND owner_kind='factory' AND ($2='' OR origin_task_id=$2)`, taskID)
}

func (r *decisionRows) RequireConfirmation(decision core.Decision, requiredBy string, at time.Time) error {
	_, err := r.tx.Exec(r.ctx, `INSERT INTO decision_confirmations(workspace_id,task_id,decision_id,required_by,required_at) VALUES($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`, workspace(r.ctx), decision.OriginTaskID, decision.ID, requiredBy, at)
	return err
}

func (r *decisionRows) RecordDecisionReview(review store.DecisionReview) error {
	_, err := r.tx.Exec(r.ctx, `INSERT INTO decision_reviews(workspace_id,task_id,review_round,review_seat,head_sha,work_order_id,approved,decision_ids,recorded_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
		workspace(r.ctx), review.TaskID, review.Round, review.Seat, review.HeadSHA, review.WorkOrderID, review.Approved, core.JSONPayload(review.DecisionIDs), review.At)
	return err
}

func decisionStateTx(ctx context.Context, from boundaryQuerier, taskID string) (store.TaskDecisionState, error) {
	var state store.TaskDecisionState
	var err error
	if state.Modes, err = decisionModesTx(ctx, from, workspace(ctx), store.DecisionModeTarget{Scope: store.DecisionModeTask, ID: taskID}); err != nil {
		return state, err
	}
	if err = from.QueryRow(ctx, `SELECT repo_name FROM tasks WHERE workspace_id=$1 AND id=$2`, workspace(ctx), taskID).Scan(&state.Repository); err != nil {
		return state, notFound(err, "task %s", taskID)
	}
	ids := func(query string) ([]string, error) {
		rows, err := from.Query(ctx, query, workspace(ctx), taskID)
		if err != nil {
			return nil, err
		}
		return pgx.CollectRows(rows, pgx.RowTo[string])
	}
	if state.ConfirmationRequired, err = ids(`SELECT decision_id FROM decision_confirmations WHERE workspace_id=$1 AND task_id=$2 ORDER BY decision_id`); err != nil {
		return state, err
	}
	rows, err := from.Query(ctx, `SELECT review_round,review_seat,head_sha,work_order_id,approved,decision_ids FROM decision_reviews WHERE workspace_id=$1 AND task_id=$2`, workspace(ctx), taskID)
	if err != nil {
		return state, err
	}
	reviews, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (store.DecisionReview, error) {
		var review store.DecisionReview
		err := row.Scan(&review.Round, &review.Seat, &review.HeadSHA, &review.WorkOrderID, &review.Approved, &review.DecisionIDs)
		return review, err
	})
	if err != nil || len(reviews) == 0 {
		return state, err
	}
	rounds, err := reviewRoundSeatsTx(ctx, from, workspace(ctx), taskID)
	if err != nil {
		return state, err
	}
	state.Reviewed = store.EffectiveDecisionReviews(rounds, reviews)
	return state, nil
}

// lockDecisionPolicyTx locks the workspace's own mode row, which it creates when
// no person set a mode. Every writer that reads a mode to permit a decision, and
// every writer that changes one, holds it, so neither can miss the other.
func lockDecisionPolicyTx(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, decisionModeReserve, workspace(ctx), string(store.DecisionModeWorkspace), workspace(ctx)); err != nil {
		return err
	}
	var mode pgtype.Text
	return tx.QueryRow(ctx, decisionModeLock, workspace(ctx), string(store.DecisionModeWorkspace), workspace(ctx)).Scan(&mode)
}

// lockDecisionPolicyChangeTx also waits for each merge act that relies on the
// present modes. It comes before every row lock of the change.
func lockDecisionPolicyChangeTx(ctx context.Context, tx pgx.Tx) error {
	if err := lockTaskOperationTx(ctx, tx, workspace(ctx), store.DecisionPolicyLockKey); err != nil {
		return err
	}
	return lockDecisionPolicyTx(ctx, tx)
}

// recordSubmittedDecisionsTx stores the decisions of one submission with their
// receipt. order is the row as it was before the submission changed it.
func (s *Store) recordSubmittedDecisionsTx(ctx context.Context, tx pgx.Tx, q *db.Queries, taskID, headSHA string, prepared *store.PreparedTaskDecisions, order core.WorkOrder) error {
	if prepared == nil {
		return nil
	}
	if err := lockDecisionPolicyTx(ctx, tx); err != nil {
		return err
	}
	recorded, err := store.RecordTaskDecisions(ctx, &decisionRows{s: s, ctx: ctx, tx: tx, q: q}, taskID, prepared, order)
	if err != nil {
		return err
	}
	return insertEvent(ctx, q, store.TaskDecisionReceiptEvent(order, headSHA, recorded))
}

// reviewedDecisionRowsTx returns the rows for a verdict on the task, and nil when
// no decision waits for it.
func (s *Store) reviewedDecisionRowsTx(ctx context.Context, tx pgx.Tx, q *db.Queries, taskID string) (*decisionRows, []core.Decision, error) {
	rows := &decisionRows{s: s, ctx: ctx, tx: tx, q: q}
	pending, err := rows.TaskPending(taskID)
	return rows, pending, err
}

// GetTaskDecisionState implements store.DocumentStore.
func (s *Store) GetTaskDecisionState(ctx context.Context, taskID string) (store.TaskDecisionState, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetTaskDecisionState")
	state, err := decisionStateTx(ctx, s.boundary, taskID)
	if err != nil {
		return state, err
	}
	state.Pending, err = s.ListTaskPendingDecisions(ctx, taskID)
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
func nextDecisionIDTx(ctx context.Context, tx pgx.Tx) (string, error) {
	var high int
	err := tx.QueryRow(ctx, `INSERT INTO decision_sequences(workspace_id,high_water_mark) VALUES($1,1) ON CONFLICT(workspace_id) DO UPDATE SET high_water_mark=decision_sequences.high_water_mark+1 RETURNING high_water_mark`, workspace(ctx)).Scan(&high)
	return "DEC-" + strconv.Itoa(high), err
}

func insertDecisionTx(ctx context.Context, tx pgx.Tx, d core.Decision) error {
	requirementIDs, governs := store.EncodeDecisionLinks(d)
	_, err := tx.Exec(ctx, `INSERT INTO decisions(workspace_id,id,statement,context,alternatives_rejected,status,origin,origin_session_id,origin_task_id,supersedes,created_at,kind,summary,requirement_ids,governs,target_state,transition_rules,rollback_plan,author_kind,owner_kind) VALUES($1,$2,$3,$4,$5,'proposed',$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19)`,
		workspace(ctx), d.ID, d.Statement, d.Context, d.AlternativesRejected, string(d.Origin), nullString(d.OriginSessionID), nullString(d.OriginTaskID), nullString(d.Supersedes), d.CreatedAt,
		string(d.Kind), d.Summary, requirementIDs, governs, d.TargetState, d.TransitionRules, d.RollbackPlan, string(d.AuthorKind), string(d.OwnerKind))
	return err
}

// lockDecisionReplacementTx takes the replacement lock for the transaction. It
// comes before the archive lock, which a merge that holds the replacement lock
// asks for.
func lockDecisionReplacementTx(ctx context.Context, tx pgx.Tx, replaced string) error {
	if replaced == "" {
		return nil
	}
	return lockTaskOperationTx(ctx, tx, workspace(ctx), store.DecisionReplaceLockKey(replaced))
}

// decisionTx runs one decision act and returns the decision as a read serves it.
func (s *Store) decisionTx(ctx context.Context, act func(*decisionRows) (core.Decision, error)) (core.Decision, error) {
	var decision core.Decision
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		var err error
		decision, err = act(&decisionRows{s: s, ctx: ctx, tx: tx, q: q})
		return err
	})
	if err != nil {
		return core.Decision{}, err
	}
	return s.GetDecision(ctx, decision.ID)
}

func (s *Store) AdoptDecision(ctx context.Context, id string) (core.Decision, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "AdoptDecision")
	return s.decisionTx(ctx, func(rows *decisionRows) (core.Decision, error) {
		if err := lockDecisionReplacementTx(ctx, rows.tx, id); err != nil {
			return core.Decision{}, err
		}
		return store.AdoptDecision(ctx, rows, id)
	})
}

// SetDecisionScope takes the replacement lock first, as an adoption does, so a
// merge that replaces the decision and this change run one after the other.
// The archive lock follows it, as it does for an initial decision.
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
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := lockDecisionReplacementTx(ctx, tx, id); err != nil {
			return err
		}
		// An archive takes this lock before it changes a requirement, so the
		// requirement check below cannot pass for one that is being archived.
		if err := lockArchiveAndDecisionsTx(ctx, tx); err != nil {
			return err
		}
		decision, err := store.SetDecisionScope(ctx, &decisionRows{s: s, ctx: ctx, tx: tx, q: q}, id, links)
		if err != nil {
			return err
		}
		saved, err = readDecisionTx(ctx, tx, q, decision.ID)
		return err
	})
	if err != nil {
		return core.Decision{}, err
	}
	return saved, nil
}

// WithDecisionReplaceLocks nests session locks, which all sit on the one
// connection that holds the task's lock.
func (s *Store) WithDecisionReplaceLocks(ctx context.Context, _ string, decisionIDs []string, fn func(context.Context) error) error {
	return store.NestDecisionLocks(ctx, s.WithTaskSideEffectLock, store.DecisionMergeLockKeys(decisionIDs), fn)
}

func (s *Store) ListTaskPendingDecisions(ctx context.Context, taskID string) ([]core.Decision, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListTaskPendingDecisions")
	rows, err := s.boundary.Query(ctx, decisionSelect+` WHERE workspace_id=$1 AND author_kind='factory' AND origin_task_id=$2 AND lifecycle='pending' ORDER BY substring(id from 5)::integer`, workspace(ctx), taskID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (core.Decision, error) { return scanDecision(row, "") })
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
	return s.decisionTx(ctx, func(rows *decisionRows) (core.Decision, error) {
		order, err := lockedUploadOrderTx(ctx, rows.tx, request.TaskID, request.Claim.WorkOrderID)
		if err != nil {
			return core.Decision{}, err
		}
		if err = lockDecisionPolicyTx(ctx, rows.tx); err != nil {
			return core.Decision{}, err
		}
		return store.RecordTaskDecision(ctx, rows, request, decision, order)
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
	return s.decisionTx(ctx, func(rows *decisionRows) (core.Decision, error) {
		if err := lockDecisionReplacementTx(ctx, rows.tx, decision.Supersedes); err != nil {
			return core.Decision{}, err
		}
		// This lock also keeps two starts from recording the same choice twice.
		if err := lockArchiveAndDecisionsTx(ctx, rows.tx); err != nil {
			return core.Decision{}, err
		}
		return store.ActivateInitialDecision(ctx, rows, decision)
	})
}

// settleTaskDecisionsTx ends the wait of the task's pending decisions. The
// caller holds the task-operation lock, which every recording of one takes, so
// a task without any needs only the first read.
func (s *Store) settleTaskDecisionsTx(ctx context.Context, tx pgx.Tx, q *db.Queries, taskID string, state core.TaskState, reviewed bool) error {
	var waiting bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM decisions WHERE workspace_id=$1 AND origin_task_id=$2 AND lifecycle='pending' AND author_kind='factory')`, workspace(ctx), taskID).Scan(&waiting); err != nil || !waiting {
		return err
	}
	// Only a replacement opens supersession records, so only a merge needs this
	// lock. A start-over holds document rows by now, and an archive takes this
	// lock before those rows.
	if state == core.TaskMerged {
		if err := lockDecisionPolicyTx(ctx, tx); err != nil {
			return err
		}
		if err := lockArchiveAndDecisionsTx(ctx, tx); err != nil {
			return err
		}
	}
	return store.SettleTaskDecisions(ctx, &decisionRows{s: s, ctx: ctx, tx: tx, q: q}, taskID, state, reviewed)
}
