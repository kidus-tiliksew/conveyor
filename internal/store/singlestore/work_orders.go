package singlestore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/s2log"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

const governanceSnapshotContentSQL = `(SELECT gs.content FROM governance_snapshots gs WHERE gs.workspace_id = work_orders.workspace_id AND gs.digest = work_orders.governance_snapshot_digest)`

const workOrderColumns = `id, task_id, job_id, stage, state, claimant_id,
session_id, attempt_id, client_token_hash, agent, model, worker_id, lease_expires_at,
				review_round, review_seat, required_model, required_harness, required_effort, required_harness_config, execution_timeout, model_enforcement,
				reason_code, review_kind, review_scope, baseline_sha, head_sha, verification_context_id,
COALESCE(polish_failure_review_enabled, 0), COALESCE(failed_polish_context_id, ''), COALESCE(failed_polish_feedback, ''),
queue_entered_at, queue_deadline, queue_blocked_at, execution_started_at, execution_deadline,
last_attempt_id, last_attempt_outcome, last_failure_category, last_failure_message, last_failure_detail, last_failure_exit_status, last_failure_at,
automatic_retry_count, next_retry_at, retry_suppressed, retry_suppression_reason,
COALESCE(automatic_recovery_count, 0), automatic_recovery_window_started_at, next_automatic_recovery_at, base_conflict_checked_at,
redispatch_count, operator_direction, checkpoint, progress, cost_usd, tokens_in, tokens_out, cost_reported, cache_read_tokens, cache_write_tokens, resolved_model, usage_reported, self_reported,
rate_limit, rate_limit_observed_at, created_at, updated_at, served_requirement_snapshot, governance_snapshot_digest, ` + governanceSnapshotContentSQL + ` AS governance_snapshot, declared_review_seats,
companion_id, owner_user_id, agent_handle`

func servedRequirementSnapshotJSON(snapshot []core.ServedRequirementContext) any {
	if snapshot == nil {
		return nil
	}
	return core.JSONPayload(snapshot)
}

func persistGovernanceSnapshot(ctx context.Context, db s2log.Executor, snapshot *core.GovernanceSnapshot) (string, error) {
	digest, content := store.EncodeGovernanceSnapshot(snapshot)
	if digest == "" {
		return "", nil
	}
	_, err := backendExec(ctx, db, `INSERT IGNORE INTO governance_snapshots (workspace_id, digest, content) VALUES (?, ?, ?)`, documentWorkspace(ctx), digest, content)
	return digest, err
}

func governanceSnapshotDigestValue(snapshot *core.GovernanceSnapshot) any {
	digest, _ := store.EncodeGovernanceSnapshot(snapshot)
	if digest == "" {
		return nil
	}
	return digest
}

func checkpointJSON(checkpoint *core.WorkOrderCheckpoint) any {
	if checkpoint == nil {
		return json.RawMessage(`{}`)
	}
	return core.JSONPayload(checkpoint)
}

func scanWorkOrder(row interface{ Scan(...any) error }) (core.WorkOrder, error) {
	var order core.WorkOrder
	var stage, state string
	var harnessConfig, checkpoint, rateLimit, servedRequirementSnapshot, governanceSnapshot []byte
	var digest sql.NullString
	// The claim attribution is NULL for every claim by a person and for every
	// row written before it existed (component-companions).
	var companionID, ownerUserID, agentHandle sql.NullString
	// resolved_model is NULL until a usage report names a model.
	var resolvedModel sql.NullString
	var lease, queueEntered, queueDeadline, queueBlockedAt, executionStarted, executionDeadline, lastFailureAt, nextRetryAt, recoveryWindow, nextAutomaticRecovery, baseConflictChecked, rateLimitObservedAt sql.NullTime
	err := row.Scan(&order.ID, &order.TaskID, &order.JobID, &stage, &state, &order.ClaimantID,
		&order.SessionID, &order.AttemptID, &order.ClientTokenHash, &order.Agent, &order.Model, &order.WorkerID, &lease,
		&order.ReviewRound, &order.ReviewSeat, &order.RequiredModel, &order.RequiredHarness, &order.RequiredEffort, &harnessConfig, &order.ExecutionTimeoutText, &order.ModelEnforcement,
		&order.ReasonCode, &order.ReviewKind, &order.ReviewScope, &order.BaselineSHA, &order.HeadSHA, &order.VerificationContextID,
		&order.PolishFailureReviewEnabled, &order.FailedPolishContextID, &order.FailedPolishFeedback,
		&queueEntered, &queueDeadline, &queueBlockedAt, &executionStarted, &executionDeadline,
		&order.LastAttemptID, &order.LastAttemptOutcome, &order.LastFailureCategory, &order.LastFailureMessage, &order.LastFailureDetail, &order.LastFailureExitStatus, &lastFailureAt,
		&order.AutomaticRetryCount, &nextRetryAt, &order.RetrySuppressed, &order.RetrySuppressionReason,
		&order.AutomaticRecoveryCount, &recoveryWindow, &nextAutomaticRecovery, &baseConflictChecked,
		&order.RedispatchCount, &order.OperatorDirection, &checkpoint, &order.Progress, &order.CostUSD, &order.TokensIn,
		&order.TokensOut, &order.CostReported, &order.CacheReadTokens, &order.CacheWriteTokens, &resolvedModel, &order.UsageReported, &order.SelfReported, &rateLimit, &rateLimitObservedAt, &order.CreatedAt, &order.UpdatedAt, &servedRequirementSnapshot, &digest, &governanceSnapshot,
		&order.DeclaredReviewSeats, &companionID, &ownerUserID, &agentHandle)
	order.CompanionID, order.OwnerUserID, order.AgentHandle = companionID.String, ownerUserID.String, agentHandle.String
	order.ResolvedModel = resolvedModel.String

	order.Stage, order.State = core.Stage(stage), core.WorkOrderState(state)
	if len(checkpoint) > 0 && string(checkpoint) != "{}" {
		var value core.WorkOrderCheckpoint
		if err == nil {
			err = json.Unmarshal(checkpoint, &value)
		}
		if err == nil {
			order.Checkpoint = &value
		}
	}
	if len(harnessConfig) > 0 && string(harnessConfig) != "{}" {
		var snapshot core.HarnessSnapshot
		if err == nil {
			err = json.Unmarshal(harnessConfig, &snapshot)
		}
		if err == nil && snapshot.Name != "" {
			order.RequiredHarnessConfig = &snapshot
			order.RequiredEffort = snapshot.Effort
		}
	}
	if lease.Valid {
		order.LeaseExpiresAt = lease.Time
	}
	if queueEntered.Valid {
		order.QueueEnteredAt = queueEntered.Time
	}
	if queueDeadline.Valid {
		order.QueueDeadline = queueDeadline.Time
	}
	if queueBlockedAt.Valid {
		order.QueueBlockedAt = queueBlockedAt.Time
	}
	if executionStarted.Valid {
		order.ExecutionStartedAt = executionStarted.Time
	}
	if executionDeadline.Valid {
		order.ExecutionDeadline = executionDeadline.Time
	}
	if lastFailureAt.Valid {
		order.LastFailureAt = lastFailureAt.Time
	}
	if nextRetryAt.Valid {
		order.NextRetryAt = nextRetryAt.Time
	}
	if recoveryWindow.Valid {
		order.AutomaticRecoveryWindowStartedAt = recoveryWindow.Time
	}
	if nextAutomaticRecovery.Valid {
		order.NextAutomaticRecoveryAt = nextAutomaticRecovery.Time
	}
	if baseConflictChecked.Valid {
		order.BaseConflictCheckedAt = baseConflictChecked.Time
	}
	if len(rateLimit) > 0 && string(rateLimit) != "{}" {
		var status core.RateLimitStatus
		if err == nil {
			err = json.Unmarshal(rateLimit, &status)
		}
		if err == nil && status.Status != "" {
			order.RateLimit = &status
		}
	}
	if rateLimitObservedAt.Valid {
		order.RateLimitObservedAt = rateLimitObservedAt.Time
	}
	if servedRequirementSnapshot != nil && err == nil {
		err = json.Unmarshal(servedRequirementSnapshot, &order.ServedRequirementSnapshot)
	}

	if digest.Valid {
		order.GovernanceSnapshotDigest = digest.String
	}
	if governanceSnapshot != nil && err == nil {
		var snapshot core.GovernanceSnapshot
		err = json.Unmarshal(governanceSnapshot, &snapshot)
		order.GovernanceSnapshot = &snapshot
	}

	order.Claimable = order.ClaimableAt(time.Now().UTC())
	return order, err
}

func harnessSnapshotJSON(snapshot *core.HarnessSnapshot) []byte {
	if snapshot == nil {
		return []byte("{}")
	}
	data, err := json.Marshal(snapshot)
	if err != nil {
		return []byte("{}")
	}
	return data
}

func rateLimitJSON(status *core.RateLimitStatus) []byte {
	if status == nil {
		return nil
	}
	data, err := json.Marshal(status)
	if err != nil {
		return nil
	}
	return data
}

func orderValues(o core.WorkOrder) map[string]any {
	return map[string]any{
		"id":                                   o.ID,
		"task_id":                              o.TaskID,
		"job_id":                               o.JobID,
		"stage":                                o.Stage,
		"state":                                o.State,
		"claimant_id":                          o.ClaimantID,
		"companion_id":                         nullableText(o.CompanionID),
		"owner_user_id":                        nullableText(o.OwnerUserID),
		"agent_handle":                         nullableText(o.AgentHandle),
		"session_id":                           o.SessionID,
		"attempt_id":                           o.AttemptID,
		"client_token_hash":                    o.ClientTokenHash,
		"agent":                                o.Agent,
		"model":                                o.Model,
		"worker_id":                            o.WorkerID,
		"lease_expires_at":                     nullableTimeValue(o.LeaseExpiresAt),
		"review_round":                         o.ReviewRound,
		"review_seat":                          o.ReviewSeat,
		"required_model":                       o.RequiredModel,
		"required_harness":                     o.RequiredHarness,
		"required_effort":                      o.RequiredEffort,
		"required_harness_config":              harnessSnapshotJSON(o.RequiredHarnessConfig),
		"execution_timeout":                    o.ExecutionTimeoutText,
		"model_enforcement":                    o.ModelEnforcement,
		"reason_code":                          o.ReasonCode,
		"review_kind":                          o.ReviewKind,
		"review_scope":                         o.ReviewScope,
		"baseline_sha":                         o.BaselineSHA,
		"head_sha":                             o.HeadSHA,
		"verification_context_id":              o.VerificationContextID,
		"polish_failure_review_enabled":        nullableTrue(o.PolishFailureReviewEnabled),
		"failed_polish_context_id":             nullableText(o.FailedPolishContextID),
		"failed_polish_feedback":               nullableText(o.FailedPolishFeedback),
		"queue_entered_at":                     nullableTimeValue(o.QueueEnteredAt),
		"queue_deadline":                       nullableTimeValue(o.QueueDeadline),
		"queue_blocked_at":                     nullableTimeValue(o.QueueBlockedAt),
		"execution_started_at":                 nullableTimeValue(o.ExecutionStartedAt),
		"execution_deadline":                   nullableTimeValue(o.ExecutionDeadline),
		"last_attempt_id":                      o.LastAttemptID,
		"last_attempt_outcome":                 o.LastAttemptOutcome,
		"last_failure_category":                o.LastFailureCategory,
		"last_failure_message":                 o.LastFailureMessage,
		"last_failure_detail":                  o.LastFailureDetail,
		"last_failure_exit_status":             o.LastFailureExitStatus,
		"last_failure_at":                      nullableTimeValue(o.LastFailureAt),
		"automatic_retry_count":                o.AutomaticRetryCount,
		"next_retry_at":                        nullableTimeValue(o.NextRetryAt),
		"retry_suppressed":                     o.RetrySuppressed,
		"retry_suppression_reason":             o.RetrySuppressionReason,
		"automatic_recovery_count":             o.AutomaticRecoveryCount,
		"automatic_recovery_window_started_at": nullableTimeValue(o.AutomaticRecoveryWindowStartedAt),
		"next_automatic_recovery_at":           nullableTimeValue(o.NextAutomaticRecoveryAt),
		"redispatch_count":                     o.RedispatchCount,
		"operator_direction":                   o.OperatorDirection,
		"checkpoint":                           checkpointJSON(o.Checkpoint),
		"progress":                             o.Progress,
		"cost_usd":                             o.CostUSD,
		"tokens_in":                            o.TokensIn,
		"tokens_out":                           o.TokensOut,
		"cost_reported":                        o.CostReported,
		"cache_read_tokens":                    o.CacheReadTokens,
		"cache_write_tokens":                   o.CacheWriteTokens,
		"resolved_model":                       nullableText(o.ResolvedModel),
		"usage_reported":                       o.UsageReported,
		"self_reported":                        o.SelfReported,
		"rate_limit":                           rateLimitJSON(o.RateLimit),
		"rate_limit_observed_at":               nullableTimeValue(o.RateLimitObservedAt),
		"created_at":                           o.CreatedAt,
		"updated_at":                           o.UpdatedAt,
		"served_requirement_snapshot":          servedRequirementSnapshotJSON(o.ServedRequirementSnapshot),
		"governance_snapshot_digest":           governanceSnapshotDigestValue(o.GovernanceSnapshot),
	}
}

// nullableTrue stores false as NULL, the value of every order written before
// the column existed.
func nullableTrue(value bool) any {
	if !value {
		return nil
	}
	return true
}

func getOrderRow(ctx context.Context, db s2log.Executor, id string) (core.WorkOrder, error) {
	return getOrderRowColumns(ctx, db, workOrderColumns, id)
}

// getOrderRowColumns reads one stored order of the bound workspace with the
// given column list; activityWorkOrderColumns leaves both snapshots unread.
func getOrderRowColumns(ctx context.Context, db s2log.Executor, columns, id string) (core.WorkOrder, error) {
	o, err := scanWorkOrder(documentRow(ctx, db, `SELECT `+columns+` FROM work_orders WHERE workspace_id=? AND id=?`, documentWorkspace(ctx), id))
	return o, notFound(err, "work order %s", id)
}
func orderWrite(ctx context.Context, tx *sql.Tx, o core.WorkOrder) error {
	digest, err := persistGovernanceSnapshot(ctx, tx, o.GovernanceSnapshot)
	if err != nil {
		return err
	}
	values := orderValues(o)
	delete(values, "id")
	delete(values, "task_id")
	delete(values, "job_id")
	delete(values, "created_at")
	// Every caller is a lifecycle transition of an order it read before this
	// write, so none of them writes reported usage. A recovery clears progress,
	// so that column stays.
	dropUsageColumns(values)
	if digest == "" {
		delete(values, "governance_snapshot_digest")
	}
	_, err = writeRow(ctx, tx, rowWrite{table: "work_orders", operation: "UPDATE", values: values, where: map[string]any{"workspace_id": documentWorkspace(ctx), "id": o.ID}})
	return err
}
func (s *Store) orderTx(ctx context.Context, id string, fn func(*sql.Tx, core.WorkOrder) error) error {
	return s.orderTxColumns(ctx, id, workOrderColumns, fn)
}

// orderTxColumns is orderTx reading the stored order with the given column
// list. A caller that passes activityWorkOrderColumns receives the order
// without its snapshots and must read the full row before it writes one.
func (s *Store) orderTxColumns(ctx context.Context, id, columns string, fn func(*sql.Tx, core.WorkOrder) error) error {
	var task string
	if err := documentRow(ctx, s.db, `SELECT task_id FROM work_orders WHERE workspace_id=? AND id=?`, documentWorkspace(ctx), id).Scan(&task); err != nil {
		return notFound(err, "work order %s", id)
	}
	return s.taskTx(ctx, task, func(tx *sql.Tx) error {
		o, err := getOrderRowColumns(ctx, tx, columns, id)
		if err != nil {
			return err
		}
		return fn(tx, o)
	})
}
func (s *Store) GetWorkOrder(ctx context.Context, id string) (core.WorkOrder, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetWorkOrder")
	o, err := getOrderRow(ctx, s.db, id)
	if err != nil {
		return core.WorkOrder{}, err
	}
	o = store.ProjectWorkOrderAt(o, time.Now().UTC())
	orders := []core.WorkOrder{o}
	if err = s.hydrateWorkOrderAssignees(ctx, orders); err != nil {
		return core.WorkOrder{}, err
	}
	return orders[0], nil
}

// activityWorkOrderColumns preserves scanWorkOrder's shape while omitting the
// served-requirement and governance snapshots, which list projections never
// read; the PostgreSQL batch read omits them the same way.
var activityWorkOrderColumns = strings.Replace(workOrderColumns, "served_requirement_snapshot, governance_snapshot_digest, "+governanceSnapshotContentSQL+" AS governance_snapshot", "NULL, NULL, NULL", 1)

func (s *Store) listOrders(ctx context.Context, db s2log.Executor, ids []string) ([]core.WorkOrder, error) {
	return s.listOrderColumns(ctx, db, workOrderColumns, ids)
}

func (s *Store) listOrderColumns(ctx context.Context, db s2log.Executor, columns string, ids []string) ([]core.WorkOrder, error) {
	query := `SELECT ` + columns + ` FROM work_orders WHERE workspace_id=?`
	args := []any{documentWorkspace(ctx)}
	if ids != nil {
		if len(ids) == 0 {
			return []core.WorkOrder{}, nil
		}
		query += ` AND task_id IN (` + paddedPlaceholders(len(ids)) + `)`
		for _, id := range padStrings(ids) {
			args = append(args, id)
		}
	}
	raw, err := documentRows(ctx, db, query+` ORDER BY created_at,id`, args...)
	if err != nil {
		return nil, err
	}
	rows := ssBatchFailureRows(ctx, "ListWorkOrdersForTasks", "orders", raw)
	defer rows.Close()
	out := []core.WorkOrder{}
	for rows.Next() {
		o, err := scanWorkOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
func (s *Store) ListWorkOrders(ctx context.Context) ([]core.WorkOrder, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListWorkOrders")
	return s.listWorkspaceOrders(ctx, workOrderColumns, time.Now().UTC())
}

// listWorkspaceOrders reads every order of the bound workspace with the given
// column list, projects it at now, and hydrates assignees. ListWorkOrders
// passes workOrderColumns; the whole-workspace activity read passes
// activityWorkOrderColumns, so it returns the same orders without either
// snapshot (component-web-task-surfaces invariant 19).
func (s *Store) listWorkspaceOrders(ctx context.Context, columns string, now time.Time) ([]core.WorkOrder, error) {
	orders, err := s.listOrderColumns(ctx, s.db, columns, nil)
	if err != nil {
		return orders, err
	}
	for i := range orders {
		orders[i] = store.ProjectWorkOrderAt(orders[i], now)
	}
	return orders, s.hydrateWorkOrderAssignees(ctx, orders)
}

// GetWorkOrderWithoutSnapshots is GetWorkOrder over activityWorkOrderColumns
// without assignee hydration, so neither authority snapshot leaves the
// database (component-work-orders invariant 23).
func (s *Store) GetWorkOrderWithoutSnapshots(ctx context.Context, id string) (core.WorkOrder, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetWorkOrderWithoutSnapshots")
	o, err := scanWorkOrder(documentRow(ctx, s.db, `SELECT `+activityWorkOrderColumns+` FROM work_orders WHERE workspace_id=? AND id=?`, documentWorkspace(ctx), id))
	if err != nil {
		return core.WorkOrder{}, notFound(err, "work order %s", id)
	}
	return store.ProjectWorkOrderAt(o, time.Now().UTC()), nil
}

// OtherWorkOrderHoldsSession evaluates the claim session check's predicate in
// one statement that returns one boolean. A claimed order whose lease or
// execution deadline has passed holds no session, because
// store.ProjectWorkOrderAt clears it (component-work-orders invariant 23).
func (s *Store) OtherWorkOrderHoldsSession(ctx context.Context, workOrderID, sessionID string) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "OtherWorkOrderHoldsSession")
	return otherWorkOrderHoldsSession(ctx, s.db, workOrderID, sessionID, time.Now().UTC())
}

// otherWorkOrderHoldsSession is the predicate of OtherWorkOrderHoldsSession
// at now. The refused renewal passes its own transaction.
func otherWorkOrderHoldsSession(ctx context.Context, db s2log.Executor, workOrderID, sessionID string, now time.Time) (bool, error) {
	if sessionID == "" {
		return false, nil
	}
	var held bool
	err := documentRow(ctx, db, `SELECT EXISTS (
		SELECT 1 FROM work_orders WHERE workspace_id=? AND session_id=? AND id<>?
		AND NOT (state='claimed' AND ((execution_deadline IS NOT NULL AND execution_deadline<=?) OR (lease_expires_at IS NOT NULL AND lease_expires_at<=?)))
	)`, documentWorkspace(ctx), sessionID, workOrderID, now, now).Scan(&held)
	return held, err
}

// ListLiveWorkOrders applies the live-state predicate in SQL, so completed,
// cancelled, and submitted history is never read, and selects
// activityWorkOrderColumns, so no authority snapshot leaves the database
// (component-work-orders, Listing).
func (s *Store) ListLiveWorkOrders(ctx context.Context) ([]core.WorkOrder, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListLiveWorkOrders")
	now := time.Now().UTC().Truncate(time.Microsecond)
	args := []any{documentWorkspace(ctx)}
	for _, state := range store.LiveWorkOrderStates {
		args = append(args, string(state))
	}
	sortBy, args := store.LiveWorkOrderSort(args, now, false)
	query := `SELECT ` + activityWorkOrderColumns + ` FROM work_orders WHERE workspace_id=? AND state IN (` + strings.TrimSuffix(strings.Repeat("?,", len(store.LiveWorkOrderStates)), ",") + `) ORDER BY ` + sortBy
	rows, err := documentRows(ctx, s.db, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	orders := []core.WorkOrder{}
	for rows.Next() {
		o, err := scanWorkOrder(rows)
		if err != nil {
			return nil, err
		}
		orders = append(orders, store.ProjectWorkOrderAt(o, now))
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return orders, s.hydrateWorkOrderAssignees(ctx, orders)
}

func (s *Store) ListLiveWorkOrderPage(ctx context.Context, q store.LiveWorkOrderQuery) ([]core.WorkOrder, int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListLiveWorkOrderPage")
	q.Now = q.Now.UTC().Truncate(time.Microsecond)
	where, args := store.LiveWorkOrderPredicate(documentWorkspace(ctx), q, false)
	total := 0
	if !q.Candidates {
		if err := documentRow(ctx, s.db, "SELECT count(*) FROM work_orders WHERE "+where, args...).Scan(&total); err != nil {
			return nil, 0, err
		}
	}
	sortBy, args := store.LiveWorkOrderSort(args, q.Now, false)
	args = append(args, q.Limit, q.Offset)
	rows, err := documentRows(ctx, s.db, "SELECT "+activityWorkOrderColumns+" FROM work_orders WHERE "+where+" ORDER BY "+sortBy+" LIMIT ? OFFSET ?", args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	orders := []core.WorkOrder{}
	for rows.Next() {
		order, err := scanWorkOrder(rows)
		if err != nil {
			return nil, 0, err
		}
		orders = append(orders, store.ProjectWorkOrderAt(order, q.Now))
	}
	if err = rows.Err(); err != nil {
		return nil, 0, err
	}
	if err = s.hydrateWorkOrderAssignees(ctx, orders); err != nil {
		return nil, 0, err
	}
	return orders, total, nil
}

// ListWorkOrdersForTasks is the batch projection read of activity, markers,
// and next actions. Like PostgreSQL's, it omits the authority snapshots.
func (s *Store) ListWorkOrdersForTasks(ctx context.Context, ids []string) ([]core.WorkOrder, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListWorkOrdersForTasks")
	if len(ids) == 0 {
		return []core.WorkOrder{}, nil
	}
	orders, err := s.listOrderColumns(ctx, s.db, activityWorkOrderColumns, ids)
	projectOrders(orders)
	return orders, err
}

// ListTaskWorkOrders is the projected per-task read of detail and
// next-action folds. It selects clockWorkOrderColumns, so neither pin body
// leaves the database; readers that render or recheck a pin use
// ListTaskWorkOrdersSnapshot (component-work-orders invariant 23).
func (s *Store) ListTaskWorkOrders(ctx context.Context, id string) ([]core.WorkOrder, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListTaskWorkOrders")
	orders, err := s.listTaskOrdersInStatesTx(ctx, s.db, id)
	projectOrders(orders)
	return orders, err
}

// ListTaskWorkOrdersStored backs the dispatcher's stage-hold fold, which reads
// no authority snapshot, so it selects activityWorkOrderColumns
// (component-work-orders invariant 23).
func (s *Store) ListTaskWorkOrdersStored(ctx context.Context, id string) ([]core.WorkOrder, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListTaskWorkOrdersStored")
	return s.listOrderColumns(ctx, s.db, activityWorkOrderColumns, []string{id})
}

// ListTaskWorkOrderAuditPins reports which pin bodies the task's orders hold
// in one statement that returns no body: an array length and a join to the
// governance_snapshots row whose content the snapshot read selects; the
// unique (workspace_id, digest) key admits at most one such row
// (component-web-task-surfaces invariant 22).
func (s *Store) ListTaskWorkOrderAuditPins(ctx context.Context, id string) (map[string]store.WorkOrderAuditPins, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListTaskWorkOrderAuditPins")
	rows, err := documentRows(ctx, s.db, `SELECT w.id, COALESCE(JSON_LENGTH(w.served_requirement_snapshot),0)>0, gs.digest IS NOT NULL
		FROM work_orders w LEFT JOIN governance_snapshots gs ON gs.workspace_id=w.workspace_id AND gs.digest=w.governance_snapshot_digest
		WHERE w.workspace_id=? AND w.task_id=? AND (COALESCE(JSON_LENGTH(w.served_requirement_snapshot),0)>0 OR gs.digest IS NOT NULL)`, documentWorkspace(ctx), id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]store.WorkOrderAuditPins{}
	for rows.Next() {
		var orderID string
		var pins store.WorkOrderAuditPins
		if err := rows.Scan(&orderID, &pins.ServedRequirements, &pins.Governance); err != nil {
			return nil, err
		}
		out[orderID] = pins
	}
	return out, rows.Err()
}

func (s *Store) ListTaskWorkOrdersSnapshot(ctx context.Context, id string) ([]core.WorkOrder, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListTaskWorkOrdersSnapshot")
	orders, err := s.listOrders(ctx, s.db, []string{id})
	projectOrders(orders)
	return orders, err
}

// hydrateWorkOrderAssignees reads the assignees of the orders' distinct tasks
// with one workspace-scoped read (per hydrationChunk tasks) and gives each
// order its own copy; an order whose task has no bound assignee keeps a nil
// assignee (req-task-lifecycle-and-queue AC-2.6; component-work-orders).
func (s *Store) hydrateWorkOrderAssignees(ctx context.Context, orders []core.WorkOrder) error {
	taskIDs := []string{}
	byTask := make(map[string][]int, len(orders))
	for i := range orders {
		if _, ok := byTask[orders[i].TaskID]; !ok {
			taskIDs = append(taskIDs, orders[i].TaskID)
		}
		byTask[orders[i].TaskID] = append(byTask[orders[i].TaskID], i)
	}
	assigned := []*core.Task{}
	err := eachIDChunk(taskIDs, func(marks string, args []any) error {
		rows, err := documentRows(ctx, s.db, `SELECT t.id,COALESCE(t.assignee_user_id,''),COALESCE(t.assignee_companion_id,''),u.id IS NOT NULL,COALESCE(u.email,''),COALESCE(u.display_name,'') FROM tasks t LEFT JOIN workspace_role_bindings b ON b.workspace_id=t.workspace_id AND b.user_id=t.assignee_user_id LEFT JOIN users u ON u.id=b.user_id WHERE t.workspace_id=? AND t.id IN (`+marks+`) AND (t.assignee_user_id IS NOT NULL OR t.assignee_companion_id IS NOT NULL)`, append([]any{documentWorkspace(ctx)}, args...)...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var taskID string
			var row store.AssigneeRow
			if err = rows.Scan(&taskID, &row.UserID, &row.CompanionID, &row.MemberFound, &row.Email, &row.DisplayName); err != nil {
				rows.Close()
				return err
			}
			// A member whose binding is gone reads as no assignee; a
			// connection keeps its ID for the read below.
			task := &core.Task{ID: taskID}
			if row.CompanionID != "" {
				task.Assignee = &core.TaskAssignee{CompanionID: row.CompanionID}
			} else if row.MemberFound {
				task.Assignee = &core.TaskAssignee{UserID: row.UserID, Email: row.Email, DisplayName: row.DisplayName}
			}
			if task.Assignee != nil {
				assigned = append(assigned, task)
			}
		}
		return closeRows(rows)
	})
	if err != nil {
		return err
	}
	if err := hydrateCompanionAssignees(ctx, s.db, assigned); err != nil {
		return err
	}
	for _, task := range assigned {
		for _, i := range byTask[task.ID] {
			orders[i].Assignee = task.Assignee.Clone()
		}
	}
	return nil
}
func orderDefaults(o core.WorkOrder) core.WorkOrder {
	if o.CreatedAt.IsZero() {
		o.CreatedAt = time.Now().UTC()
	}
	o.UpdatedAt = o.CreatedAt
	if o.QueueEnteredAt.IsZero() {
		o.QueueEnteredAt = o.CreatedAt
	}
	if o.QueueDeadline.IsZero() {
		o.QueueDeadline = o.QueueEnteredAt.Add(config.DefaultWorkOrderQueueTimeout)
	}
	if o.State == "" {
		o.State = core.WorkOrderQueued
	}
	return o
}
func taskBlockedTx(ctx context.Context, tx *sql.Tx, id string) (bool, error) {
	var blocked bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_dependencies e JOIN tasks d ON d.workspace_id=e.workspace_id AND d.id=e.depends_on_task_id WHERE e.workspace_id=? AND e.task_id=? AND d.state<>'merged')`, documentWorkspace(ctx), id).Scan(&blocked)
	return blocked, err
}
func (s *Store) insertOrderTx(ctx context.Context, tx *sql.Tx, o core.WorkOrder, repin bool) error {
	if !core.ValidWorkOrderStage(o.Stage) {
		return fmt.Errorf("invalid work-order stage %s", o.Stage)
	}
	if _, err := getTaskRow(ctx, tx, o.TaskID); err != nil {
		return err
	}
	var linked bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE workspace_id=? AND id=? AND task_id=? AND stage=?)`, documentWorkspace(ctx), o.JobID, o.TaskID, o.Stage).Scan(&linked); err != nil {
		return err
	}
	if !linked {
		return fmt.Errorf("work order task %s and job %s are not linked in workspace %s", o.TaskID, o.JobID, documentWorkspace(ctx))
	}
	if o.Stage == core.StageImplement || o.Stage == core.StageVerify {
		blocked, err := taskBlockedTx(ctx, tx, o.TaskID)
		if err != nil {
			return err
		}
		if blocked {
			o.QueueBlockedAt = o.QueueEnteredAt
			o.Claimable = false
		}
		if repin {
			if err = repinTaskDesignContextTx(ctx, tx, documentWorkspace(ctx), o.TaskID, o.QueueEnteredAt); err != nil {
				return err
			}
		}
	}
	if err := lockKey(ctx, tx, "work-order-id:"+o.ID); err != nil {
		return err
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM work_orders WHERE id=?`, o.ID).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return fmt.Errorf("work order %s already exists", o.ID)
	}
	var previous int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM work_orders WHERE workspace_id=? AND task_id=?`, documentWorkspace(ctx), o.TaskID).Scan(&previous); err != nil {
		return err
	}
	if previous == 0 {
		task, err := getTaskRow(ctx, tx, o.TaskID)
		if err != nil {
			return err
		}
		if task.IntakeOperatorDirection != "" {
			o.OperatorDirection = task.IntakeOperatorDirection
		}
	}
	if _, err := persistGovernanceSnapshot(ctx, tx, o.GovernanceSnapshot); err != nil {
		return err
	}
	values := orderValues(o)
	values["workspace_id"] = documentWorkspace(ctx)
	for _, column := range []string{"polish_failure_review_enabled", "failed_polish_context_id", "failed_polish_feedback"} {
		// Only an order of a failed polish pass names these columns, so every
		// other insert keeps them NULL.
		if values[column] == nil {
			delete(values, column)
		}
	}
	usage := takeUsageTelemetry(values, "cost_reported", "cache_read_tokens", "cache_write_tokens", "resolved_model")
	if _, err := writeRow(ctx, tx, rowWrite{table: "work_orders", operation: "INSERT", values: values}); err != nil {
		return err
	}
	if o.CostReported || o.CacheReadTokens != 0 || o.CacheWriteTokens != 0 || o.ResolvedModel != "" {
		if _, err := writeRow(ctx, tx, rowWrite{table: "work_orders", operation: "UPDATE", values: usage, where: map[string]any{"workspace_id": documentWorkspace(ctx), "id": o.ID}}); err != nil {
			return err
		}
	}
	o.Claimable = o.ClaimableAt(time.Now().UTC())
	return taskEvent(ctx, tx, core.Event{TaskID: o.TaskID, JobID: o.JobID, Kind: "work_order.created", Payload: store.WorkOrderEventPayload(o)})
}
func (s *Store) CreateWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, o core.WorkOrder) error {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateWorkOrderCommand")
	if !lease.ValidForCommand(o.TaskID, string(core.WorkOrderCmdCreate)) {
		return fmt.Errorf("work-order create requires a valid taskops lease")
	}
	if o.State != "" && o.State != core.WorkOrderQueued {
		return &core.ErrInvalidTransition{Space: core.WorkOrderLifecycle, From: "", Command: string(core.WorkOrderCmdCreate), Allowed: []core.TransitionAlternative{{Command: string(core.WorkOrderCmdCreate), To: string(core.WorkOrderQueued)}}}
	}
	o = orderDefaults(o)
	return s.taskTx(ctx, o.TaskID, func(tx *sql.Tx) error {
		if o.Stage != core.StageReview {
			var active string
			err := tx.QueryRowContext(ctx, `SELECT id FROM work_orders WHERE workspace_id=? AND task_id=? AND stage=? AND state='claimed' ORDER BY created_at,id LIMIT 1`, documentWorkspace(ctx), o.TaskID, o.Stage).Scan(&active)
			if err == nil {
				return fmt.Errorf("work order %s cannot be created while same-stage order %s is actively claimed", o.ID, active)
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		task, err := getTaskRow(ctx, tx, o.TaskID)
		if err != nil {
			return err
		}
		store.FreezePolishFailureReview(task, &o)
		if err := s.insertOrderTx(ctx, tx, o, true); err != nil {
			return err
		}
		return s.retireOrderSiblingsTx(ctx, tx, o, "superseded by successor creation", time.Now().UTC(), true)
	})
}
func (s *Store) CreateStageWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, j core.Job, o core.WorkOrder) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateStageWorkOrderCommand")
	if !lease.ValidForCommand(j.TaskID, string(core.WorkOrderCmdCreate)) {
		return false, fmt.Errorf("stage work-order create requires a valid taskops lease")
	}
	if !core.ValidWorkOrderStage(o.Stage) || j.Stage == core.StageReview || o.Stage != j.Stage || o.TaskID != j.TaskID || o.JobID != j.ID || o.ID != j.ID {
		return false, fmt.Errorf("invalid stage work order %s", o.ID)
	}
	created := false
	err := s.taskTx(ctx, j.TaskID, func(tx *sql.Tx) error {
		task, err := getTaskRow(ctx, tx, j.TaskID)
		if err != nil {
			return err
		}
		if err := core.ValidateVerifyDispatch(task, o); err != nil {
			return err
		}
		// Creation agrees with core.WorkOrderHoldsStage: for non-review stages,
		// a stored same-stage claim refuses creation for executor exclusivity
		// even behind a newer stage. Without a claim, the latest-order holding
		// predicate governs admission; review rounds use their own latest-round
		// predicate (component-work-orders "Stages and order minting"; DEC-62).
		// A risk order never counts as the later order, so it releases no
		// hold (component-work-orders invariant 2; DEC-135(10)).
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM work_orders wo WHERE wo.workspace_id=? AND wo.task_id=? AND wo.stage=? AND (wo.state='claimed' OR (wo.state IN ('queued','stale','timed_out') AND NOT EXISTS (SELECT 1 FROM work_orders later WHERE later.workspace_id=wo.workspace_id AND later.task_id=wo.task_id AND later.stage<>'risk' AND (later.created_at > wo.created_at OR (later.created_at = wo.created_at AND later.id > wo.id))))))`, documentWorkspace(ctx), j.TaskID, o.Stage).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return nil
		}
		if err := insertJobRow(ctx, tx, j); err != nil {
			return err
		}
		if err := taskEvent(ctx, tx, core.Event{TaskID: j.TaskID, JobID: j.ID, Kind: "job.created", Payload: core.JSONPayload(j)}); err != nil {
			return err
		}
		o = orderDefaults(o)
		o.State = core.WorkOrderQueued
		store.FreezePolishFailureReview(task, &o)
		if err := s.insertOrderTx(ctx, tx, o, false); err != nil {
			return err
		}
		created = true
		return s.retireOrderSiblingsTx(ctx, tx, o, "superseded by stage re-entry", time.Now().UTC(), true)
	})
	return created, err
}
func (s *Store) retireOrderSiblingsTx(ctx context.Context, tx *sql.Tx, authoritative core.WorkOrder, reason string, now time.Time, olderOnly bool) error {
	if authoritative.Stage == core.StageReview {
		return nil
	}
	orders, err := s.listOrders(ctx, tx, []string{authoritative.TaskID})
	if err != nil {
		return err
	}
	for _, o := range orders {
		if o.Stage != authoritative.Stage || o.ID == authoritative.ID || (o.State != core.WorkOrderQueued && o.State != core.WorkOrderStale && o.State != core.WorkOrderTimedOut) {
			continue
		}
		if olderOnly && (!o.CreatedAt.Before(authoritative.CreatedAt) && (!o.CreatedAt.Equal(authoritative.CreatedAt) || o.ID >= authoritative.ID)) {
			continue
		}
		prior := o.State
		o.State = core.WorkOrderCancelled
		o.ClaimantID = ""
		o.SessionID = ""
		o.AttemptID = ""
		o.ClientTokenHash = ""
		o.Agent = ""
		o.Model = ""
		o.WorkerID = ""
		o.LeaseExpiresAt = time.Time{}
		o.ModelEnforcement = ""
		o.LastAttemptOutcome = core.WorkOrderOutcomeCancelled
		o.NextRetryAt = time.Time{}
		o.RetrySuppressed = true
		o.RetrySuppressionReason = "superseded"
		o.UpdatedAt = now
		if err = orderWrite(ctx, tx, o); err != nil {
			return err
		}
		if _, err = activityExec(ctx, tx, documentWorkspace(ctx), `UPDATE jobs SET state='failed',ended_at=COALESCE(ended_at,?),updated_at=? WHERE workspace_id=? AND id=?`, now, now, documentWorkspace(ctx), o.JobID); err != nil {
			return err
		}
		if err = taskEvent(ctx, tx, core.Event{TaskID: o.TaskID, JobID: o.JobID, Kind: "work_order.retired", At: now, Payload: core.JSONPayload(map[string]any{"work_order_id": o.ID, "authoritative_work_order_id": authoritative.ID, "stage": o.Stage, "prior_state": prior, "new_state": core.WorkOrderCancelled, "reason": reason})}); err != nil {
			return err
		}
	}
	return nil
}
func clearOrderClaim(o *core.WorkOrder) {
	o.ClaimantID = ""
	o.SessionID = ""
	o.AttemptID = ""
	o.ClientTokenHash = ""
	o.Agent = ""
	o.Model = ""
	o.WorkerID = ""
	o.LeaseExpiresAt = time.Time{}
	o.ModelEnforcement = ""
}
func resetOrderJob(ctx context.Context, tx *sql.Tx, o core.WorkOrder, now time.Time) error {
	if _, err := activityExec(ctx, tx, documentWorkspace(ctx), `UPDATE jobs SET state='pending',started_at=NULL,ended_at=NULL,updated_at=? WHERE workspace_id=? AND id=?`, now, documentWorkspace(ctx), o.JobID); err != nil {
		return err
	}
	return refreshTaskActivityColumns(ctx, tx, o.TaskID)
}
func (s *Store) expireWorkOrderClaimTx(ctx context.Context, tx *sql.Tx, o core.WorkOrder, now time.Time) (core.WorkOrder, error) {
	state, err := core.TransitionWorkOrder(o.State, core.WorkOrderCmdExpire)
	if err != nil {
		return core.WorkOrder{}, err
	}
	attempt := o.AttemptID
	run := core.IsTaskRunClaimantID(o.ClaimantID)
	// The order rejoins the queue at its lease expiry, the time the projection
	// already shows (DEC-247).
	o.QueueEnteredAt, o.QueueDeadline = store.QueueEntryAtLeaseExpiry(o)
	clearOrderClaim(&o)
	o.ClearExecutionPins()
	o.State = state
	o.LastAttemptID = attempt
	o.ExecutionStartedAt = time.Time{}
	o.ExecutionDeadline = time.Time{}
	o.LastAttemptOutcome = core.WorkOrderOutcomeExpired
	o.NextRetryAt = time.Time{}
	o.RetrySuppressed = !run
	o.UpdatedAt = now
	if err = orderLifecycleWrite(ctx, tx, o); err != nil {
		return core.WorkOrder{}, err
	}
	if err = resetOrderJob(ctx, tx, o, now); err != nil {
		return core.WorkOrder{}, err
	}
	err = taskEvent(ctx, tx, core.Event{TaskID: o.TaskID, JobID: o.JobID, Kind: "work_order.expired", At: now, Payload: core.JSONPayload(map[string]any{"attempt_id": attempt, "outcome": o.LastAttemptOutcome, "release_cause": core.WorkOrderReleaseCauseLeaseLoss, "retry_suppressed": o.RetrySuppressed})})
	return o, err
}

// normalizeLegacyStaleTx returns a stored order that still holds the retired
// stale value to queued under the caller's task lock and locked order rows:
// the queue position, checkpoint, pins, and attempt history stay, one
// work_order.redispatched is recorded, and no recovery is counted. The state
// guard makes a repeated or concurrent tick change nothing
// (component-work-orders invariant 5).
//
// It returns the caller's order with only the repaired fields changed, never
// a reread row, so a value the caller set earlier in the same command, such as
// a claim's model enforcement label, stays for the caller's own write
// (component-work-orders invariant 11; component-review invariant 15).
func (s *Store) normalizeLegacyStaleTx(ctx context.Context, tx *sql.Tx, o core.WorkOrder, now time.Time) (core.WorkOrder, error) {
	if _, err := core.TransitionWorkOrder(o.State, core.WorkOrderCmdRedispatch); err != nil {
		return core.WorkOrder{}, err
	}
	normalized := store.NormalizeLegacyStaleWorkOrder(o, now)
	normalized.UpdatedAt = now
	result, err := activityExec(ctx, tx, documentWorkspace(ctx), `UPDATE work_orders SET state='queued',retry_suppressed=?,retry_suppression_reason=?,next_automatic_recovery_at=?,updated_at=? WHERE workspace_id=? AND id=? AND state='stale'`,
		normalized.RetrySuppressed, normalized.RetrySuppressionReason, nullableTimeValue(normalized.NextAutomaticRecoveryAt), now, documentWorkspace(ctx), o.ID)
	if err != nil {
		return core.WorkOrder{}, err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return core.WorkOrder{}, err
	}
	if changed == 0 {
		return normalized, nil
	}
	if err = taskEvent(ctx, tx, store.LegacyStaleNormalizedEvent(normalized, now)); err != nil {
		return core.WorkOrder{}, err
	}
	return normalized, nil
}

func (s *Store) transitionWorkOrderTx(ctx context.Context, tx *sql.Tx, o core.WorkOrder, command core.WorkOrderCommand, kind string, now time.Time) (core.WorkOrder, error) {
	state, err := core.TransitionWorkOrder(o.State, command)
	if err != nil {
		return core.WorkOrder{}, err
	}
	attempt := ""
	if state == core.WorkOrderTimedOut && o.State == core.WorkOrderClaimed {
		attempt = o.AttemptID
		clearOrderClaim(&o)
		o.LastAttemptID = attempt
	}
	o.State = state
	o.LeaseExpiresAt = time.Time{}
	o.UpdatedAt = now
	if err = orderLifecycleWrite(ctx, tx, o); err != nil {
		return core.WorkOrder{}, err
	}
	if state == core.WorkOrderTimedOut {
		ended := now
		if !o.ExecutionDeadline.IsZero() && !o.ExecutionDeadline.After(now) {
			ended = o.ExecutionDeadline
		}
		if _, err = activityExec(ctx, tx, documentWorkspace(ctx), `UPDATE jobs SET state='failed',ended_at=COALESCE(ended_at,?),updated_at=? WHERE workspace_id=? AND id=?`, ended, now, documentWorkspace(ctx), o.JobID); err != nil {
			return core.WorkOrder{}, err
		}
	}
	eventOrder := o
	eventOrder.AttemptID = attempt
	err = taskEvent(ctx, tx, core.Event{TaskID: o.TaskID, JobID: o.JobID, Kind: kind, At: now, Payload: store.WorkOrderEventPayload(eventOrder)})
	return o, err
}
func reviewSeatAcceptedTx(ctx context.Context, tx *sql.Tx, ws, task, id string) (bool, error) {
	var accepted bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events_columnstore WHERE workspace_id=? AND event_shard_key=? AND task_id=event_shard_key AND kind='review.accepted' AND JSON_EXTRACT_STRING(payload_json,'review_work_order_id')=?)`, ws, task, id).Scan(&accepted)
	return accepted, err
}
func (s *Store) ListElapsedWorkOrderTaskIDs(ctx context.Context, now time.Time) ([]string, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListElapsedWorkOrderTaskIDs")
	bound := 0
	if policy, _, policyErr := s.readClockPolicy(ctx); policyErr != nil {
		return nil, policyErr
	} else {
		bound = policy.AutomaticRecoveries
	}
	query := `SELECT DISTINCT task_id FROM work_orders WHERE workspace_id=? AND ((state IN ('queued','claimed') AND execution_deadline IS NOT NULL AND execution_deadline<=?) OR (state='claimed' AND lease_expires_at IS NOT NULL AND lease_expires_at<=?) OR state='stale'`
	args := []any{documentWorkspace(ctx), now, now}
	if bound != 0 {
		query += automaticRecoveryElapsedSQL
		args = append(args, now, now)
	}
	query += answeredAuthorityElapsedSQL
	query += `) ORDER BY task_id`
	seen := map[string]struct{}{}
	collect := func(query string, args ...any) error {
		rows, err := documentRows(ctx, s.db, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				return err
			}
			seen[id] = struct{}{}
		}
		return rows.Err()
	}
	if err := collect(query, args...); err != nil {
		return nil, err
	}
	// The risk order of an enforcing task's plan gate is decided while the
	// task is awaiting_human (component-work-orders invariant 46).
	if bound != 0 {
		if err := collect(planGateRiskElapsedSQL, documentWorkspace(ctx), now, now); err != nil {
			return nil, err
		}
	}
	// Merged or closed tasks that still hold a non-terminal order are visited
	// without a due transition, bounded per tick, so the order clock retires
	// them (component-work-orders "Three clocks").
	if err := collect(`SELECT t.id FROM tasks t WHERE t.workspace_id=? AND t.state IN ('merged','closed')
		AND EXISTS (SELECT 1 FROM work_orders o WHERE o.workspace_id=t.workspace_id AND o.task_id=t.id AND o.state NOT IN ('completed','cancelled'))
		ORDER BY t.id LIMIT ?`, documentWorkspace(ctx), store.TerminalOrphanTaskBatch); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}
func (s *Store) ApplyWorkOrderClock(ctx context.Context, lease taskops.TaskLease, id string, now time.Time) (int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ApplyWorkOrderClock")
	if !lease.ValidFor(id) {
		return 0, fmt.Errorf("work-order lifecycle mutation requires a valid taskops lease")
	}
	count := 0
	err := s.taskTx(ctx, id, func(tx *sql.Tx) error {
		if err := lockClockOrderRowsTx(ctx, tx, id); err != nil {
			return err
		}
		// An order of a terminal task has no clock: retire what history left
		// open instead of marking it stale or timed_out (component-work-orders
		// "Three clocks").
		var taskState core.TaskState
		if err := documentRow(ctx, tx, `SELECT state FROM tasks WHERE workspace_id=? AND id=?`, documentWorkspace(ctx), id).Scan(&taskState); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if core.TaskTerminal(taskState) {
			actor := store.ActorFromContext(ctx)
			retired, err := cancelTaskWorkOrdersTx(ctx, tx, id, "", actor.ID, actor.Role, now)
			count = len(retired)
			return err
		}
		orders, err := s.listTaskOrdersInStatesTx(ctx, tx, id, core.WorkOrderQueued, core.WorkOrderClaimed, core.WorkOrderStale)
		if err != nil {
			return err
		}
		noteClockOrderRead(ctx, clockOrderReadTransitions)
		blocked, err := taskBlockedTx(ctx, tx, id)
		if err != nil {
			return err
		}
		for _, o := range orders {
			if o.State == core.WorkOrderStale {
				if _, err = s.normalizeLegacyStaleTx(ctx, tx, o, now); err != nil {
					return err
				}
				count++
				continue
			}
			if o.State != core.WorkOrderQueued && o.State != core.WorkOrderClaimed {
				continue
			}
			if (o.Stage == core.StageImplement || o.Stage == core.StageVerify) && o.State == core.WorkOrderQueued {
				if blocked {
					if o.QueueBlockedAt.IsZero() {
						o.QueueBlockedAt = now
						o.UpdatedAt = now
						if err = orderLifecycleWrite(ctx, tx, o); err != nil {
							return err
						}
					}
					continue
				}
				if !o.QueueBlockedAt.IsZero() {
					o.QueueDeadline = o.QueueDeadline.Add(now.Sub(o.QueueBlockedAt))
					o.QueueBlockedAt = time.Time{}
					o.UpdatedAt = now
					if err = orderLifecycleWrite(ctx, tx, o); err != nil {
						return err
					}
				}
			}
			if !o.ExecutionDeadline.IsZero() && !o.ExecutionDeadline.After(now) {
				// The timed_out event lists the pinned documents by reference,
				// so this one transition loads the governance content.
				if err = hydrateGovernanceSnapshotTx(ctx, tx, &o); err != nil {
					return err
				}
				_, err = s.transitionWorkOrderTx(ctx, tx, o, core.WorkOrderCmdTimeout, "work_order.timed_out", now)
			} else if o.State == core.WorkOrderClaimed && !o.LeaseExpiresAt.After(now) {
				_, err = s.expireWorkOrderClaimTx(ctx, tx, o, now)
			} else {
				continue
			}
			if err != nil {
				return err
			}
			count++
		}
		acted, recoveryErr := s.applyAutomaticRecoveryTx(ctx, tx, id, now)
		count += acted
		return recoveryErr
	})
	return count, err
}

func (s *Store) UpdateWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, order core.WorkOrder, commands ...core.WorkOrderCommand) error {
	ctx = dbmetrics.WithReadLabel(ctx, "UpdateWorkOrderCommand")
	var lifecycleErr error
	err := s.orderTx(ctx, order.ID, func(tx *sql.Tx, current core.WorkOrder) error {
		var err error
		lifecycleErr, err = s.updateWorkOrderCommandTx(ctx, tx, current, lease, order, commands...)
		return err
	})
	if err != nil {
		return err
	}
	return lifecycleErr
}

// reportedUsageColumns hold the usage that a session reports on its order.
// Only a report or a metadata update writes them.
var reportedUsageColumns = []string{"tokens_in", "tokens_out", "cost_usd", "cost_reported", "cache_read_tokens", "cache_write_tokens", "resolved_model", "usage_reported", "self_reported", "rate_limit", "rate_limit_observed_at"}

// dropUsageColumns keeps a lifecycle write from naming a usage column.
func dropUsageColumns(values map[string]any) {
	for _, column := range reportedUsageColumns {
		delete(values, column)
	}
}

// lockedOrderRow locks the order row and then reads the order, so the read
// returns the latest committed row. The task lock alone does not promise that
// (component-persistence invariants 7 and 8).
func lockedOrderRow(ctx context.Context, tx *sql.Tx, id string) (core.WorkOrder, error) {
	var locked string
	if err := documentRow(ctx, tx, `SELECT id FROM work_orders WHERE workspace_id=? AND id=? FOR UPDATE`, documentWorkspace(ctx), id).Scan(&locked); err != nil {
		return core.WorkOrder{}, notFound(err, "work order %s", id)
	}
	return getOrderRow(ctx, tx, id)
}

// ReportWorkOrderCommand locks the order row before it reads the order, and
// the job row before it reads the job, so the report changes only its own
// fields of the current rows. The task lock alone does not show a
// predecessor's rows, because a commit across partitions can release it first,
// but a row's own lock does (component-persistence invariants 5, 7, and 8).
func (s *Store) ReportWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, report store.WorkOrderReport) (core.WorkOrder, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ReportWorkOrderCommand")
	var updated core.WorkOrder
	var lifecycleErr error
	var taskID string
	if err := documentRow(ctx, s.db, `SELECT task_id FROM work_orders WHERE workspace_id=? AND id=?`, documentWorkspace(ctx), report.WorkOrderID).Scan(&taskID); err != nil {
		return core.WorkOrder{}, notFound(err, "work order %s", report.WorkOrderID)
	}
	err := s.taskTx(ctx, taskID, func(tx *sql.Tx) error {
		current, err := lockedOrderRow(ctx, tx, report.WorkOrderID)
		if err != nil {
			return err
		}
		if err = report.Refusal(ctx, current); err != nil {
			return err
		}
		updated = report.ApplyOrder(current)
		if lifecycleErr, err = s.updateWorkOrderCommandTx(ctx, tx, current, lease, updated); err != nil || lifecycleErr != nil {
			return err
		}
		if report.Usage != nil {
			job, err := scanJob(documentRow(ctx, tx, `SELECT `+jobColumns+` FROM jobs WHERE workspace_id=? AND id=? FOR UPDATE`, documentWorkspace(ctx), updated.JobID))
			if err != nil {
				return notFound(err, "job %s", updated.JobID)
			}
			job = report.ApplyJob(job)
			values := jobValues(job)
			values["updated_at"] = time.Now().UTC()
			if _, err = writeRow(ctx, tx, rowWrite{table: "jobs", operation: "UPDATE", values: values, where: map[string]any{"workspace_id": documentWorkspace(ctx), "id": job.ID}}); err != nil {
				return err
			}
			if err = taskEvent(ctx, tx, core.Event{TaskID: job.TaskID, JobID: job.ID, Kind: "job.updated", Payload: core.JSONPayload(job)}); err != nil {
				return err
			}
		}
		return taskEvent(ctx, tx, report.OrderEvent(updated))
	})
	if err != nil {
		return core.WorkOrder{}, err
	}
	return updated, lifecycleErr
}

// SubmitImplementationCommand records the submitted implement order and
// completes the job named by the order in one task transaction. A refused
// order update, missing job, or non-running job rolls back every write
// (component-work-orders).
func (s *Store) SubmitImplementationCommand(ctx context.Context, lease taskops.TaskLease, request store.ImplementationSubmission) (core.Job, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "SubmitImplementationCommand")
	request, err := store.NormalizeImplementationSubmission(ctx, request)
	if err != nil {
		return core.Job{}, err
	}
	order := request.Order
	decisions, err := store.PrepareTaskDecisions(ctx, s, order.TaskID, request.Decisions)
	if err != nil {
		return core.Job{}, err
	}
	var lifecycleErr error
	var completed core.Job
	err = s.orderTx(ctx, order.ID, func(tx *sql.Tx, current core.WorkOrder) error {
		if current.TaskID != order.TaskID || current.JobID != order.JobID || current.Stage != core.StageImplement {
			return fmt.Errorf("work order %s does not match its submission", order.ID)
		}
		var err error
		lifecycleErr, err = s.updateWorkOrderSubmissionTx(ctx, tx, current, lease, order, request.ReviewSeats, request.Governance, core.WorkOrderCmdSubmitForReview)
		if err != nil || lifecycleErr != nil {
			return err
		}
		if err = recordSubmittedDecisionsTx(ctx, tx, order.TaskID, order.HeadSHA, decisions, current); err != nil {
			return err
		}
		job, err := scanJob(documentRow(ctx, tx, `SELECT `+jobColumns+` FROM jobs WHERE workspace_id=? AND id=? FOR UPDATE`, documentWorkspace(ctx), order.JobID))
		found := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err = store.ValidateSubmissionJob(order, job, found); err != nil {
			return err
		}
		if len(request.FindingDispositions) > 0 {
			if err = recordFindingDispositionsTx(ctx, tx, documentWorkspace(ctx), order.TaskID, request.FindingDispositions); err != nil {
				return err
			}
		}
		if request.ResetSeatCoverage {
			if err = clearSeatApprovalCoverageTx(ctx, tx, order.TaskID); err != nil {
				return err
			}
		}
		ended := request.EndedAt.UTC()
		if ended.IsZero() {
			ended = time.Now().UTC()
		}
		job.State, job.EndedAt = core.JobDone, ended
		if _, err = activityExec(ctx, tx, documentWorkspace(ctx), `UPDATE jobs SET state='done',ended_at=?,updated_at=? WHERE workspace_id=? AND id=?`, ended, time.Now().UTC(), documentWorkspace(ctx), job.ID); err != nil {
			return err
		}
		if request.DocumentationChecked {
			if request.DocumentationEvidence == nil {
				_, err = documentExec(ctx, tx, `DELETE FROM documentation_gate_evidence WHERE workspace_id=? AND task_id=? AND head_sha=?`, documentWorkspace(ctx), order.TaskID, order.HeadSHA)
			} else {
				_, err = documentExec(ctx, tx, `INSERT INTO documentation_gate_evidence(workspace_id,task_id,head_sha,payload_json) VALUES(?,?,?,?) ON DUPLICATE KEY UPDATE payload_json=VALUES(payload_json)`, documentWorkspace(ctx), order.TaskID, order.HeadSHA, core.JSONPayload(request.DocumentationEvidence))
			}
			if err != nil {
				return err
			}
		}
		completed = job
		if err = taskEvent(ctx, tx, core.Event{TaskID: job.TaskID, JobID: job.ID, Kind: "job.updated", Payload: core.JSONPayload(job)}); err != nil {
			return err
		}
		// The head's risk order is created, and earlier heads' open risk
		// orders cancelled, in the act that completes the implement order
		// (component-submission-merge invariant 68).
		if request.HeadRisk != nil {
			if _, err = s.applyHeadRiskOrderTx(ctx, tx, order.TaskID, *request.HeadRisk); err != nil {
				return err
			}
		}
		if request.DisputeEscalation != nil {
			t, scanErr := scanTask(documentRow(ctx, tx, `SELECT `+taskColumns+` FROM tasks WHERE workspace_id=? AND id=? FOR UPDATE`, documentWorkspace(ctx), order.TaskID))
			if scanErr != nil {
				return notFound(scanErr, "task %s", order.TaskID)
			}
			nextState, transErr := core.TransitionTask(t.State, core.TaskGateFindingDispute)
			if transErr != nil {
				return transErr
			}
			if err = taskWrite(ctx, tx, order.TaskID, map[string]any{
				"state":          nextState,
				"gate_kind":      string(core.GateKindFor(nextState, core.TaskGateFindingDispute)),
				"next_stage":     "",
				"recovery_stage": string(core.StageImplement),
			}); err != nil {
				return err
			}
			for _, ev := range []core.Event{
				{
					TaskID:  order.TaskID,
					JobID:   order.JobID,
					Kind:    store.FindingDisputeEscalatedEventKind,
					Payload: core.JSONPayload(map[string]any{"work_order_id": order.ID, "head_sha": request.DisputeEscalation.HeadSHA, "rationale": request.DisputeEscalation.Rationale, "review_round": request.DisputeEscalation.ReviewRound}),
				},
				{
					TaskID:  order.TaskID,
					JobID:   order.JobID,
					Kind:    "task.state_changed",
					Payload: core.JSONPayload(map[string]any{"from": t.State, "to": nextState, "command": core.TaskGateFindingDispute, "recovery_stage": core.StageImplement}),
				},
				{
					TaskID:  order.TaskID,
					JobID:   order.JobID,
					Kind:    "pipeline.transition_decided",
					Payload: core.JSONPayload(map[string]any{"from_stage": t.NextStage, "next_stage": "", "recovery_stage": core.StageImplement, "state": nextState}),
				},
			} {
				if err = taskEvent(ctx, tx, ev); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return core.Job{}, err
	}
	if lifecycleErr != nil {
		return core.Job{}, lifecycleErr
	}
	return completed, nil
}

// HasFreshVerificationAttempt reports whether task has a succeeded verification
// attempt on headSHA under order's governing authority pins since the given time.
func (s *Store) HasFreshVerificationAttempt(ctx context.Context, task core.Task, order core.WorkOrder, headSHA string, since time.Time) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "HasFreshVerificationAttempt")
	var rows []store.VerificationRow
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var listErr error
		rows, listErr = verificationRowsTx(ctx, tx, documentWorkspace(ctx), task.ID, store.VerificationTableSet{"verification_contexts", "verification_attempts"})
		return listErr
	})
	if err != nil {
		return false, err
	}
	return store.HasFreshVerificationAttempt(task, order, headSHA, since, rows), nil
}

func (s *Store) updateWorkOrderCommandTx(ctx context.Context, tx *sql.Tx, current core.WorkOrder, lease taskops.TaskLease, order core.WorkOrder, commands ...core.WorkOrderCommand) (lifecycleErr error, err error) {
	return s.updateWorkOrderSubmissionTx(ctx, tx, current, lease, order, store.SubmissionReviewSeats{}, nil, commands...)
}

// updateWorkOrderSubmissionTx is the work-order update; only
// SubmitImplementationCommand passes review seats (feature-review-seat-minimum
// RS-4), and every other caller passes none.
func (s *Store) updateWorkOrderSubmissionTx(ctx context.Context, tx *sql.Tx, current core.WorkOrder, lease taskops.TaskLease, order core.WorkOrder, seats store.SubmissionReviewSeats, governance *core.SubmissionGovernanceResult, commands ...core.WorkOrderCommand) (lifecycleErr error, err error) {
	err = func() error {
		var err error
		now := time.Now().UTC()
		if (current.State == core.WorkOrderQueued || current.State == core.WorkOrderClaimed) &&
			!current.ExecutionDeadline.IsZero() && !current.ExecutionDeadline.After(now) {
			if _, err = s.transitionWorkOrderTx(ctx, tx, current, core.WorkOrderCmdTimeout, "work_order.timed_out", now); err != nil {
				return err
			}
			lifecycleErr = fmt.Errorf("%w: %s", store.ErrWorkOrderTimedOut, order.ID)
			return nil
		}
		if current.State == core.WorkOrderTimedOut {
			lifecycleErr = fmt.Errorf("%w: %s", store.ErrWorkOrderTimedOut, order.ID)
			return nil
		}
		if current.State == core.WorkOrderStale {
			lifecycleErr = fmt.Errorf("%w: %s", store.ErrWorkOrderStale, order.ID)
			return nil
		}
		if current.State == core.WorkOrderCancelled {
			lifecycleErr = fmt.Errorf("%w: %s", store.ErrWorkOrderCancelled, order.ID)
			return nil
		}
		if current.State == core.WorkOrderClaimed && !current.LeaseExpiresAt.After(now) {
			if _, err = s.expireWorkOrderClaimTx(ctx, tx, current, now); err != nil {
				return err
			}
			lifecycleErr = fmt.Errorf("work order lease expired")
			return nil
		}
		if updateRequiresClaim(order.State, current.State) &&
			(current.State != core.WorkOrderClaimed || current.SessionID == "" || current.SessionID != order.SessionID) {
			return fmt.Errorf("work order %s is not claimed by this session", order.ID)
		}
		// A progress report, usage report, or submission is judged against the
		// order locked here, so a call admitted for a claim that was released and
		// reclaimed under the same owner and session before this lock never writes
		// the replacement claim (component-mcp-protocol v48 invariant 8).
		// A bound claim act (progress, usage) is judged in every state, the
		// submitted state included, where updateRequiresClaim is false.
		if binding, bound := store.ClaimBindingFromContext(ctx); bound {
			if err := store.ClaimBindingRefusal(ctx, binding, current); err != nil {
				return err
			}
		} else if updateRequiresClaim(order.State, current.State) {
			if err := store.ClaimCallerRefusal(ctx, current); err != nil {
				return err
			}
		}
		command := taskops.WorkOrderMetadataCommand
		if len(commands) == 1 {
			command = commands[0]
		} else if current.State != order.State {
			if inferred, inferredOK := store.InferWorkOrderUpdateCommand(current, order); inferredOK {
				command = inferred
			}
		}
		if !lease.ValidForCommand(order.TaskID, string(command)) {
			return fmt.Errorf("work-order update requires a valid taskops lease")
		}
		if current.State != order.State {
			if len(commands) == 0 {
				if inferred, ok := store.InferWorkOrderUpdateCommand(current, order); ok {
					commands = []core.WorkOrderCommand{inferred}
				}
			}
			if len(commands) != 1 {
				return fmt.Errorf("work order %s state change requires exactly one lifecycle command", order.ID)
			}
			to, transitionErr := core.TransitionWorkOrder(current.State, commands[0])
			if transitionErr != nil {
				return transitionErr
			}
			if to != order.State {
				return &core.ErrInvalidTransition{Space: core.WorkOrderLifecycle, From: string(current.State), Command: string(commands[0]), Allowed: core.WorkOrderTransitionAlternatives(current.State)}
			}
		}
		if order.State == core.WorkOrderCompleted {
			order.OperatorDirection = ""
		}
		if command == core.WorkOrderCmdSubmitForReview && order.Stage == core.StageImplement && order.HeadSHA != "" {
			if err := s.supersedeVerificationTx(ctx, tx, order.TaskID, order.HeadSHA); err != nil {
				return err
			}
			if err := taskWrite(ctx, tx, order.TaskID, map[string]any{"reviewed_head_sha": order.HeadSHA}); err != nil {
				return err
			}
			if _, err := writeRow(ctx, tx, rowWrite{table: "work_orders", operation: "UPDATE", values: map[string]any{"head_sha": order.HeadSHA}, where: map[string]any{"workspace_id": documentWorkspace(ctx), "id": order.ID}}); err != nil {
				return err
			}
		}
		order = store.KeepReportedFields(command, order, current)
		values := orderValues(order)
		allowed := map[string]bool{"state": true, "claimant_id": true, "session_id": true, "attempt_id": true, "client_token_hash": true, "agent": true, "model": true, "lease_expires_at": true, "model_enforcement": true, "queue_entered_at": true, "queue_deadline": true, "execution_started_at": true, "execution_deadline": true, "last_attempt_id": true, "last_attempt_outcome": true, "last_failure_category": true, "last_failure_message": true, "last_failure_detail": true, "last_failure_exit_status": true, "last_failure_at": true, "automatic_retry_count": true, "next_retry_at": true, "retry_suppressed": true, "retry_suppression_reason": true, "redispatch_count": true, "progress": true, "cost_usd": true, "tokens_in": true, "tokens_out": true, "cost_reported": true, "cache_read_tokens": true, "cache_write_tokens": true, "resolved_model": true, "usage_reported": true, "self_reported": true, "operator_direction": true, "rate_limit": true, "rate_limit_observed_at": true, "updated_at": true}
		for key := range values {
			if !allowed[key] {
				delete(values, key)
			}
		}
		if command != taskops.WorkOrderMetadataCommand {
			// current is not read under the row lock, so it can predate a
			// report that has just committed. A transition therefore leaves
			// the reported columns out of its update
			// (component-persistence invariant 8).
			dropUsageColumns(values)
			delete(values, "progress")
		}
		values["updated_at"] = now
		if store.KeepsWorkOrderUpdatedAt(command, current.State) {
			delete(values, "updated_at")
		}
		if _, err = writeRow(ctx, tx, rowWrite{table: "work_orders", operation: "UPDATE", values: values, where: map[string]any{"workspace_id": documentWorkspace(ctx), "id": current.ID}}); err != nil {
			return err
		}
		// The ordinary update never writes declared_review_seats, so the event
		// carries the stored value; only the implementation submission writes
		// an admitted declaration in this transaction
		// (feature-review-seat-minimum RS-4).
		order.DeclaredReviewSeats = current.DeclaredReviewSeats
		if seats.Declared != nil {
			if _, err = writeRow(ctx, tx, rowWrite{table: "work_orders", operation: "UPDATE", values: map[string]any{"declared_review_seats": *seats.Declared}, where: map[string]any{"workspace_id": documentWorkspace(ctx), "id": current.ID}}); err != nil {
				return err
			}
			declared := *seats.Declared
			order.DeclaredReviewSeats = &declared
		}
		if err = taskEvent(ctx, tx, core.Event{TaskID: order.TaskID, JobID: order.JobID, Kind: "work_order.updated", Payload: store.SubmissionWorkOrderEventPayload(order, seats, governance)}); err != nil {
			return err
		}
		if current.State != core.WorkOrderCompleted && order.State == core.WorkOrderCompleted {
			return s.retireOrderSiblingsTx(ctx, tx, order, "stage completed", now, false)
		}
		return nil
	}()
	return lifecycleErr, err
}

func updateRequiresClaim(next, current core.WorkOrderState) bool {
	if next == core.WorkOrderClaimed {
		return true
	}
	return current != next && (next == core.WorkOrderSubmitted || next == core.WorkOrderCompleted)
}

// claimOwnerTx decides the claim's caller against the task's assignee read
// at claim entry. The decisive check runs again in
// lockedClaimAssigneeTx under the task row lock right before the claim
// writes (component-companions invariant 2; component-work-orders
// invariant 10).
func (s *Store) claimOwnerTx(ctx context.Context, tx *sql.Tx, claim *core.WorkOrderClaim, task core.Task, order core.WorkOrder) error {
	if strings.TrimSpace(claim.CompanionID) != "" {
		// A Companion claim is decided from the connection, its owner, and
		// the task's assignee read in this transaction, never from the
		// owner's capabilities (component-companions invariants 2 and 3).
		return companionClaimCheckTx(ctx, tx, store.CompanionClaimSubjectFor(documentWorkspace(ctx), *claim, order, task.Assignee))
	}
	if claim.OwnerUserID == "" {
		if c, ok := store.CredentialFromContext(ctx); ok {
			claim.OwnerUserID = c.OwnerUserID
		}
	}
	if task.Assignee.IsCompanion() {
		// The connection's stages are read under its lock in
		// lockedClaimAssigneeTx.
		return nil
	}
	return store.MemberClaimRefusal(task.ID, task.Assignee, claim.OwnerUserID, order.Stage)
}

// lockedClaimAssigneeTx is the decisive assignee check of a claim. It reads
// the assignee pair under the task row lock, after the task-operation lock,
// the order lookup, and every check that can wait, and before the claim's
// first write, so the claim waits for an assignment that wrote the row
// rather than trusting cross-partition visibility, and no wait runs while it
// holds the row (component-persistence invariants 7 and 8). A Companion
// claim takes it after its connection and owner locks: a membership
// revocation locks the binding row before the task rows it clears, so the
// claim locks the same rows in the same order. A member's claim on a task
// reserved to a connection then reads the connection's allowed_stages under
// the Companion workspace lock and the connection row lock, the order an
// assignment takes (component-companions invariant 2; component-work-orders
// invariant 10).
func lockedClaimAssigneeTx(ctx context.Context, tx *sql.Tx, claim core.WorkOrderClaim, order core.WorkOrder) error {
	if strings.TrimSpace(claim.CompanionID) != "" {
		return lockedCompanionAssigneeRecheckTx(ctx, tx, order.TaskID, claim.CompanionID)
	}
	locked, err := lockedTaskRow(ctx, tx, order.TaskID)
	if err != nil {
		return err
	}
	assignee := locked.Assignee.Clone()
	if assignee.IsCompanion() {
		if _, err := lockCompanionWorkspaceTx(ctx, tx, documentWorkspace(ctx)); err != nil {
			return err
		}
		record, err := lockedCompanionRecordTx(ctx, tx, documentWorkspace(ctx), assignee.CompanionID)
		switch {
		case errors.Is(err, store.ErrNotFound):
			assignee.CompanionStages = nil
		case err != nil:
			return err
		default:
			assignee.CompanionStages = append([]string(nil), record.AllowedStages...)
		}
	}
	return store.MemberClaimRefusal(order.TaskID, assignee, claim.OwnerUserID, order.Stage)
}

// lockedCompanionAssigneeRecheckTx reads the task's assignee pair under the
// task row lock and refuses a Companion claim or renewal of companionID when
// the task is assigned to a member or to another connection
// (component-companions invariant 2). The caller has already locked the
// connection and owner rows and decided the rest of the rule.
func lockedCompanionAssigneeRecheckTx(ctx context.Context, tx *sql.Tx, taskID, companionID string) error {
	assignee, err := taskAssigneePairTx(ctx, tx, taskID, true)
	if err != nil {
		return err
	}
	if assignee != nil && assignee.CompanionID != strings.TrimSpace(companionID) {
		return store.CompanionAssignedRefusal(assignee)
	}
	return nil
}

func (s *Store) reviewClaimGuardTx(ctx context.Context, tx *sql.Tx, o core.WorkOrder, claim core.WorkOrderClaim, hash string) error {
	if o.Stage == core.StageVerify {
		return nil
	}
	accepted, err := reviewSeatAcceptedTx(ctx, tx, documentWorkspace(ctx), o.TaskID, o.ID)
	if err != nil {
		return err
	}
	if accepted {
		return store.ReviewVerdictRecordedRefusal(store.OpClaim, o, fmt.Errorf("accepted review seat %s is terminal and cannot be claimed", o.ID))
	}
	orders, err := s.listOrders(ctx, tx, []string{o.TaskID})
	if err != nil {
		return err
	}
	independent := func(candidate core.WorkOrder) bool {
		return candidate.ID != o.ID && (candidate.Stage == core.StageImplement || (candidate.Stage == core.StageReview && candidate.ReviewRound == o.ReviewRound))
	}
	for _, candidate := range orders {
		if independent(candidate) && ((claim.SessionID != "" && candidate.SessionID == claim.SessionID) || (hash != "" && candidate.ClientTokenHash == hash)) {
			return store.ReviewNotIndependentRefusal(o, fmt.Errorf("self-review forbidden: review session independence requires a fresh session and client token"))
		}
	}
	events, err := documentTaskEvents(ctx, tx, o.TaskID)
	if err != nil {
		return err
	}
	for _, e := range events {
		if e.Kind != "work_order.claimed" {
			continue
		}
		var candidate core.WorkOrder
		if err = json.Unmarshal(e.Payload, &candidate); err != nil {
			return err
		}
		if independent(candidate) && claim.SessionID != "" && candidate.SessionID == claim.SessionID {
			return store.ReviewNotIndependentRefusal(o, fmt.Errorf("self-review forbidden: review session independence requires a fresh session and client token"))
		}
	}
	return nil
}

// verifiedReviewSeatPinsTx reads, in the claim transaction, the sealed
// context a review seat names and the verify order that sealed it, and returns
// that order's snapshots for the seat's first claim. It reads only the task's
// verification_contexts rows. A read error or a refused source rolls back the
// claim before any claim write (DEC-185(4); feature-stops-clear-themselves
// change 4).
func verifiedReviewSeatPinsTx(ctx context.Context, tx *sql.Tx, task core.Task, seat core.WorkOrder) ([]core.ServedRequirementContext, *core.GovernanceSnapshot, error) {
	rows, err := verificationRowsTx(ctx, tx, documentWorkspace(ctx), seat.TaskID, store.VerificationReviewPinTables)
	if err != nil {
		return nil, nil, err
	}
	vc, err := store.VerifiedReviewSeatContext(task, seat, rows)
	if err != nil {
		return nil, nil, err
	}
	source, err := getOrderRow(ctx, tx, vc.WorkOrderID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, store.VerifiedReviewSeatSourceMissing(seat)
	}
	if err != nil {
		return nil, nil, err
	}
	return store.VerifiedReviewSeatPins(task, seat, vc, source)
}

func (s *Store) ClaimWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, id string, claim core.WorkOrderClaim) (core.WorkOrder, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ClaimWorkOrderCommand")
	// The stale-context check and the claim event share one comparison.
	ctx = store.WithStaleClaimResult(ctx)
	var result core.WorkOrder
	var lifecycleErr error
	err := s.orderTx(ctx, id, func(tx *sql.Tx, o core.WorkOrder) error {
		if !lease.ValidForCommand(o.TaskID, string(core.WorkOrderCmdClaim)) {
			return fmt.Errorf("work-order claim requires a valid taskops lease")
		}
		if !core.ValidWorkOrderStage(o.Stage) {
			return store.InvalidOrderStageRefusal(o, fmt.Errorf("invalid work-order stage %s", o.Stage))
		}
		task, err := getTaskRow(ctx, tx, o.TaskID)
		if err != nil {
			return err
		}
		siblings, err := s.listOrders(ctx, tx, []string{o.TaskID})
		if err != nil {
			return err
		}
		// A stored stale order is a queued order the clock has not yet
		// returned (component-work-orders invariant 5), so it meets the same
		// refusals.
		if o.State == core.WorkOrderQueued || o.State == core.WorkOrderStale {
			if err := store.ClaimRecoveryRefusal(task, o, siblings); err != nil {
				return err
			}
			events, err := documentTaskEvents(ctx, tx, o.TaskID)
			if err != nil {
				return err
			}
			if err = store.ClaimPlanRevisionRefusal(task, events, o); err != nil {
				return err
			}
		}
		for _, other := range siblings {
			if core.ConflictingExecutorClaims(o, other) {
				return store.ActiveClaimConflictRefusal(o, other.Stage, fmt.Errorf("conflicting claimed order %s", other.ID))
			}
		}
		// Review seats and risk orders run beside their peers
		// (component-task-lifecycle invariant 2).
		if o.Stage != core.StageReview && o.Stage != core.StageRisk {
			var active string
			err := tx.QueryRowContext(ctx, `SELECT id FROM work_orders WHERE workspace_id=? AND task_id=? AND stage=? AND id<>? AND state='claimed' ORDER BY created_at,id LIMIT 1`, documentWorkspace(ctx), o.TaskID, o.Stage, id).Scan(&active)
			if err == nil {
				return store.ActiveClaimConflictRefusal(o, o.Stage, fmt.Errorf("work order %s cannot be claimed while same-stage order %s is actively claimed", id, active))
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		task, err = getTaskRow(ctx, tx, o.TaskID)
		if err != nil {
			return err
		}
		if err = s.claimOwnerTx(ctx, tx, &claim, task, o); err != nil {
			return store.CompanionRefusal(store.OpClaim, o, store.AssignedElsewhereClaim(o, err))
		}
		hash := ""
		if claim.ClientToken != "" {
			hash = fmt.Sprintf("%x", sha256.Sum256([]byte(claim.ClientToken)))
		}
		if o.Stage == core.StageReview || o.Stage == core.StageVerify {
			if err = s.reviewClaimGuardTx(ctx, tx, o, claim, hash); err != nil {
				return err
			}
			if store.ReviewSeatModelsCompared(task, o) {
				if siblings, err = s.reviewSeatSiblingsTx(ctx, tx, o); err != nil {
					return err
				}
			}
			if err = store.ReviewSeatModelRefusal(task, o, claim.Model, siblings, time.Now().UTC()); err != nil {
				return store.ReviewSeatModelClaimRefusal(o, claim.Model, err)
			}
			o.ModelEnforcement = "self-reported"
		}
		// A risk order is claimable only by a session independent of the
		// task's planning, implementation, and review (req-risk-based-review
		// AC-12.1). The refusal returns before any write.
		tokenHistoryGaps, err := riskClaimCheckTx(ctx, tx, o, claim.SessionID, hash, siblings)
		if err != nil {
			return store.RiskNotIndependentRefusal(o, err)
		}
		if err = lockedClaimAssigneeTx(ctx, tx, claim, o); err != nil {
			return store.CompanionRefusal(store.OpClaim, o, store.AssignedElsewhereClaim(o, err))
		}
		now := time.Now().UTC()
		if o.Stage == core.StageImplement || o.Stage == core.StageVerify {
			blocked, err := taskBlockedTx(ctx, tx, o.TaskID)
			if err != nil {
				return err
			}
			if blocked {
				return store.DependenciesUnmergedRefusal(o, fmt.Errorf("task %s is blocked by unmerged dependencies", o.TaskID))
			}
			if !o.QueueBlockedAt.IsZero() {
				o.QueueDeadline = o.QueueDeadline.Add(now.Sub(o.QueueBlockedAt))
				o.QueueBlockedAt = time.Time{}
				o.UpdatedAt = now
				if err = orderWrite(ctx, tx, o); err != nil {
					return err
				}
			}
		}
		// Under the block policy a stale task takes no first delivery claim.
		// The refusal rolls back every write above, so the order keeps its
		// attempt.
		if err = staleContextClaimRefusalTx(ctx, tx, documentWorkspace(ctx), o); err != nil {
			return err
		}
		if (o.State == core.WorkOrderQueued || o.State == core.WorkOrderClaimed) && !o.ExecutionDeadline.IsZero() && !o.ExecutionDeadline.After(now) {
			if _, err = s.transitionWorkOrderTx(ctx, tx, o, core.WorkOrderCmdTimeout, "work_order.timed_out", now); err != nil {
				return err
			}
			lifecycleErr = store.ExecutionDeadlineRefusal(store.OpClaim, o, fmt.Errorf("%w: %s", store.ErrWorkOrderTimedOut, id))
			return nil
		}
		// No queue deadline refuses a claim. A stored stale order returns to
		// queued in the claim's transaction and is then claimed in its queue
		// position; a refused claim leaves that return to the next clock fire
		// (component-work-orders invariant 5; req-task-lifecycle-and-queue
		// AC-9.5).
		if o.State == core.WorkOrderStale {
			if o, err = s.normalizeLegacyStaleTx(ctx, tx, o, now); err != nil {
				return err
			}
		}
		if o.State == core.WorkOrderTimedOut {
			return store.ExecutionDeadlineRefusal(store.OpClaim, o, fmt.Errorf("%w: %s", store.ErrWorkOrderTimedOut, id))
		}
		if o.State == core.WorkOrderClaimed {
			if o.LeaseExpiresAt.After(now) {
				return store.WorkOrderAlreadyClaimed(o)
			}
			if _, err = s.expireWorkOrderClaimTx(ctx, tx, o, now); err != nil {
				return err
			}
			lifecycleErr = store.ClaimExpiredLeaseRefusal(o, now, fmt.Errorf("work order %s lease expired; operator recovery is required", id))
			return nil
		}
		if o.State != core.WorkOrderQueued {
			return store.OrderNotClaimableRefusal(o, fmt.Errorf("work order %s is not claimable", id))
		}
		if !o.ClaimableAt(now) {
			if o.RetrySuppressed {
				return store.ClaimStopRefusal(o, fmt.Errorf("work order %s automatic retry is suppressed; operator recovery is required", id))
			}
			return store.RetryBackoffRefusal(o, fmt.Errorf("work order %s is in retry backoff until %s", id, o.NextRetryAt.Format(time.RFC3339Nano)))
		}
		if !o.ExecutionStartedAt.IsZero() && o.ExecutionDeadline.IsZero() && claim.ExecutionTimeout > 0 {
			o.ExecutionDeadline = o.ExecutionStartedAt.Add(claim.ExecutionTimeout)
			if !o.ExecutionDeadline.After(now) {
				if _, err = s.transitionWorkOrderTx(ctx, tx, o, core.WorkOrderCmdTimeout, "work_order.timed_out", now); err != nil {
					return err
				}
				lifecycleErr = store.ExecutionDeadlineRefusal(store.OpClaim, o, fmt.Errorf("%w: %s", store.ErrWorkOrderTimedOut, id))
				return nil
			}
		}
		duration := claim.Lease
		if duration <= 0 {
			duration = core.DefaultWorkOrderClaimLease
		}
		next, err := core.TransitionWorkOrder(o.State, core.WorkOrderCmdClaim)
		if err != nil {
			return err
		}
		// A review seat of a task whose verify stage is on takes the pins of
		// the sealed context its round names at its first claim, and keeps
		// them after; the claim's own snapshots are never read. The seat's
		// first claim is decided before the claim fields change
		// (DEC-185(4); feature-stops-clear-themselves change 4).
		verifiedSeat := store.ReviewSeatTakesVerifiedPins(task, o)
		var verifiedRequirements []core.ServedRequirementContext
		var verifiedGovernance *core.GovernanceSnapshot
		if verifiedSeat && store.ReviewSeatFirstPin(o) {
			if verifiedRequirements, verifiedGovernance, err = verifiedReviewSeatPinsTx(ctx, tx, task, o); err != nil {
				return err
			}
		}
		recordSeatClaim := store.ReviewSeatModelsCompared(task, o)
		var replacedAt time.Time
		if recordSeatClaim {
			if replacedAt, err = lockReviewSeatRowTx(ctx, tx, documentWorkspace(ctx), o.ID); err != nil {
				return err
			}
		}
		if o.ExecutionStartedAt.IsZero() {
			o.ExecutionStartedAt = now
			if claim.ExecutionTimeout > 0 {
				o.ExecutionDeadline = now.Add(claim.ExecutionTimeout)
			}
		}
		o.State = next
		o.ClaimantID = claim.ClaimantID
		o.SessionID = claim.SessionID
		o.AttemptID = core.NewWorkOrderAttemptID()
		o.ClientTokenHash = hash
		o.Agent = claim.Agent
		o.Model = claim.Model
		// Only a Companion claim sets the claim attribution; a claim by a
		// person clears it (component-companions; component-work-orders).
		store.ApplyCompanionClaimAttribution(&o, claim)
		o.WorkerID = ""
		o.LeaseExpiresAt = now.Add(duration)
		o.UpdatedAt = now
		repin := false
		if o.Stage == core.StageVerify {
			verificationRows, rowsErr := verificationRowsTx(ctx, tx, documentWorkspace(ctx), o.TaskID, store.VerificationRepinTables)
			if rowsErr != nil {
				return rowsErr
			}
			repin = store.VerifyClaimRepinsAuthority(o, verificationRows)
		}
		if verifiedSeat {
			if verifiedRequirements != nil {
				o.ServedRequirementSnapshot = verifiedRequirements
			}
			store.PinClaimGovernance(&o, verifiedGovernance, false)
		} else {
			if o.ServedRequirementSnapshot == nil || (repin && claim.Requirements != nil) {
				o.ServedRequirementSnapshot = claim.Requirements
			}
			if claim.Governance != nil {
				store.PinClaimGovernance(&o, claim.Governance, repin)
			}
		}
		prepared, err := store.PrepareClaimDelivery(o, claim.Delivery)
		if err != nil {
			return err
		}
		if err = orderWrite(ctx, tx, o); err != nil {
			return err
		}
		o, err = getOrderRow(ctx, tx, id)
		if err != nil {
			return err
		}
		if _, err = activityExec(ctx, tx, documentWorkspace(ctx), `UPDATE jobs SET state='running',model_tier=?,started_at=COALESCE(started_at,?),updated_at=? WHERE workspace_id=? AND id=?`, claim.Model, o.ExecutionStartedAt, o.ExecutionStartedAt, documentWorkspace(ctx), o.JobID); err != nil {
			return err
		}
		if err = refreshTaskActivityColumns(ctx, tx, o.TaskID); err != nil {
			return err
		}
		if err = recordClaimIdentityTx(ctx, tx, o, hash, now); err != nil {
			return err
		}
		// A risk order stands beside the serial stage, so its claim leaves
		// the task state as it is (component-work-orders invariant 62).
		if task.State == core.TaskQueued && o.Stage != core.StageRisk {
			state, err := core.TransitionTask(task.State, core.TaskOrderClaim)
			if err != nil {
				return err
			}
			if err = taskWrite(ctx, tx, task.ID, map[string]any{"state": state, "gate_kind": string(core.GateKindFor(state, core.TaskOrderClaim))}); err != nil {
				return err
			}
			if err = taskEvent(ctx, tx, core.Event{TaskID: task.ID, JobID: o.JobID, Kind: "task.state_changed", At: now, Payload: core.JSONPayload(map[string]any{"from": task.State, "to": state, "command": core.TaskOrderClaim})}); err != nil {
				return err
			}
		}
		// An implement claim advances each attached design to its current
		// confirmed version in the claim's transaction, before the session
		// reads the order. repinTaskDesignContextTx reads current_version
		// with a plain SELECT that requests no design lock, and a failed read
		// or append rolls back the whole claim (DEC-185(2);
		// feature-stops-clear-themselves).
		if o.Stage == core.StageImplement {
			if err = repinTaskDesignContextTx(ctx, tx, documentWorkspace(ctx), o.TaskID, now); err != nil {
				return err
			}
		}
		// A successful claim clears the order's claim-failure record in the
		// claim transaction (component-work-orders, Claim admission).
		if _, err = documentExec(ctx, tx, `DELETE FROM work_order_claim_failures WHERE workspace_id=? AND work_order_id=?`, documentWorkspace(ctx), o.ID); err != nil {
			return err
		}
		if err = taskEvent(ctx, tx, core.Event{TaskID: o.TaskID, JobID: o.JobID, Kind: "work_order.claimed", Payload: store.WorkOrderEventPayload(o)}); err != nil {
			return err
		}
		// An admitted risk claim records any earlier token history it could
		// not verify on the risk order's activity (req-risk-based-review
		// AC-12.1).
		if event, incomplete := store.RiskTokenHistoryIncomplete(o, tokenHistoryGaps, now); incomplete {
			if err = taskEvent(ctx, tx, event); err != nil {
				return err
			}
		}
		if recordSeatClaim {
			if err = recordReviewSeatClaimTx(ctx, tx, o, replacedAt); err != nil {
				return err
			}
		}
		if prepared != nil {
			if err = insertClaimDeliveryTx(ctx, tx, o.ID, o.AttemptID, prepared.ClaimDelivery); err != nil {
				return err
			}
		}
		result = o
		result.PreparedDelivery = prepared
		result.Claimable = result.ClaimableAt(now)
		return nil
	})
	if err != nil {
		return core.WorkOrder{}, err
	}
	return result, lifecycleErr
}
func (s *Store) orderSupersessionGuardTx(ctx context.Context, tx *sql.Tx, o core.WorkOrder, op core.RecoveryOperation) error {
	t, err := getTaskRow(ctx, tx, o.TaskID)
	if err != nil {
		return err
	}
	orders, err := s.listOrders(ctx, tx, []string{o.TaskID})
	if err != nil {
		return err
	}
	if err = store.WorkOrderRecoveryRefusalFor(op, t, o, orders); err != nil {
		return err
	}
	events, err := documentTaskEvents(ctx, tx, o.TaskID)
	if err != nil {
		return err
	}
	return store.WorkOrderPlanRevisionRefusalFor(op, t, events, o.ID)
}
func (s *Store) RedispatchWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, id string, timeout time.Duration) (core.WorkOrder, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RedispatchWorkOrderCommand")
	if timeout <= 0 {
		return core.WorkOrder{}, fmt.Errorf("work-order queue timeout must be positive")
	}
	var result core.WorkOrder
	err := s.orderTx(ctx, id, func(tx *sql.Tx, o core.WorkOrder) error {
		if !lease.ValidForCommand(o.TaskID, string(core.WorkOrderCmdRedispatch)) {
			return fmt.Errorf("work-order redispatch requires a valid taskops lease")
		}
		var err error
		if o, err = recoveryOrderTx(ctx, tx, o.TaskID, id); err != nil {
			return err
		}
		now := time.Now().UTC()
		if o.State == core.WorkOrderClaimed && o.LeaseExpiresAt.After(now) {
			return core.OrderClaimActive(o)
		}
		projected := store.ProjectWorkOrderAt(o, now)
		if projected.State != core.WorkOrderStale {
			return core.OrderNotStale(projected)
		}
		if !projected.ExecutionStartedAt.IsZero() {
			return core.OrderPreviouslyClaimed(projected)
		}
		if err = s.orderSupersessionGuardTx(ctx, tx, projected, core.RecoveryOpRedispatch); err != nil {
			return err
		}
		if o.State != core.WorkOrderStale {
			return core.OrderNotStale(o)
		}
		state, err := core.TransitionWorkOrder(o.State, core.WorkOrderCmdRedispatch)
		if err != nil {
			return err
		}
		clearOrderClaim(&o)
		o.ClearExecutionPins()
		o.State = state
		o.QueueEnteredAt = now
		o.QueueDeadline = now.Add(timeout)
		o.ExecutionStartedAt = time.Time{}
		o.ExecutionDeadline = time.Time{}
		o.RedispatchCount++
		o.Checkpoint = store.AnswerCheckpoint(ctx, o.Checkpoint, now)
		store.ResetAutomaticRecoveryLedger(&o)
		store.ClearAutomaticRecoveryExhaustion(&o)
		o.Progress = ""
		o.UpdatedAt = now
		if err = orderWrite(ctx, tx, o); err != nil {
			return err
		}
		if err = resetOrderJob(ctx, tx, o, now); err != nil {
			return err
		}
		if o.Stage == core.StageImplement {
			if err = repinTaskDesignContextTx(ctx, tx, documentWorkspace(ctx), o.TaskID, now); err != nil {
				return err
			}
		}
		if err = taskEvent(ctx, tx, core.Event{TaskID: o.TaskID, JobID: o.JobID, Kind: "work_order.redispatched", At: now, Payload: core.JSONPayload(map[string]any{"work_order_id": id, "prior_state": core.WorkOrderStale, "new_state": o.State, "command": core.WorkOrderCmdRedispatch, "reason": "stale never-claimed queue redispatch"})}); err != nil {
			return err
		}
		if err = s.retireOrderSiblingsTx(ctx, tx, o, "superseded by stale redispatch", now, false); err != nil {
			return err
		}
		result, err = getOrderRow(ctx, tx, id)
		return err
	})
	return result, err
}
func (s *Store) RecoverWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, id, requestID, direction string, timeout time.Duration, refreeze ...*store.RecoveryRefreeze) (core.WorkOrder, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RecoverWorkOrderCommand")
	clean, sanitationErr := store.SanitizeVerificationRecovery(ctx, s)
	if sanitationErr != nil {
		return core.WorkOrder{}, sanitationErr
	}
	ctx = clean
	if err := store.AuthorizeVerificationRecovery(ctx, s); err != nil {
		return core.WorkOrder{}, err
	}
	direction, err := core.NormalizeWorkOrderOperatorDirection(direction)
	if err != nil {
		return core.WorkOrder{}, err
	}
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return core.WorkOrder{}, store.RecoveryRequestIDMissing()
	}
	if timeout <= 0 {
		return core.WorkOrder{}, fmt.Errorf("work-order queue timeout must be positive")
	}
	wait, err := store.PrepareRecoveryWait(ctx, requestID, direction)
	if err != nil {
		return core.WorkOrder{}, err
	}
	if wait != nil {
		return s.recoverWaiting(ctx, lease, id, *wait, timeout, refreeze...)
	}
	return s.recoverWorkOrder(ctx, lease, id, requestID, direction, timeout, nil, refreeze...)
}

// recoveryWaitAttempts bounds the transactions of one recovery that waits for
// a task.
const recoveryWaitAttempts = 3

// errRecoveryWaitRace marks a transaction that met a receipt or an edge which
// its own reads did not show, or only one of the request's two receipts. A
// commit can release the locks before every row it wrote is visible, so a
// fresh transaction reads both receipts again.
var errRecoveryWaitRace = errors.New("the dependency and recovery receipts are not both visible")

// recoverWaiting adds the dependency and recovers the order in one
// transaction, with the locks that each act takes today.
func (s *Store) recoverWaiting(ctx context.Context, lease taskops.TaskLease, id string, wait store.RecoveryWait, timeout time.Duration, refreeze ...*store.RecoveryRefreeze) (core.WorkOrder, error) {
	if err := recoveryWaitAllowed(ctx, s.db, wait); err != nil {
		return core.WorkOrder{}, err
	}
	var result core.WorkOrder
	var err error
	for range recoveryWaitAttempts {
		result, err = s.recoverWorkOrder(ctx, lease, id, wait.RequestID, wait.Reason, timeout, &wait, refreeze...)
		if !errors.Is(err, errRecoveryWaitRace) {
			break
		}
	}
	switch {
	case errors.Is(err, errRecoveryWaitRace):
		var refusal *core.Refusal
		if errors.As(err, &refusal) {
			return core.WorkOrder{}, store.Refuse(refusal)
		}
		return core.WorkOrder{}, fmt.Errorf("%w: the wait recovery of work order %s", store.ErrRetryable, id)
	case errors.Is(err, store.ErrNotFound) && !isRefusal(err):
		return core.WorkOrder{}, store.RecoveryWaitRefusal(store.RecoveryWaitOrderNotFoundCode, "", err)
	case err != nil:
		return core.WorkOrder{}, err
	}
	return result, nil
}

func isRefusal(err error) bool {
	var refusal *core.Refusal
	return errors.As(err, &refusal)
}

// recoveryWaitAllowed refuses a person without an active account whose
// workspace role holds both rights.
func recoveryWaitAllowed(ctx context.Context, db s2log.Executor, wait store.RecoveryWait) error {
	var role core.WorkspaceRole
	err := documentRow(ctx, db, `SELECT b.role FROM workspace_role_bindings b JOIN users u ON u.id=b.user_id`+liveWorkspaceJoin+`
		WHERE b.workspace_id=? AND b.user_id=? AND u.status='active'`, documentWorkspace(ctx), wait.UserID()).Scan(&role)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if !store.RecoveryWaitRoleAllows(ctx, role) {
		return store.RecoveryWaitRefusal(store.RecoveryWaitForbiddenCode, "", nil)
	}
	return nil
}

// recoveryWaitTx runs after the task-operation lock. It locks the person's
// account and role rows and reads the role under them, takes the workspace's
// edge lock and the two task rows in ID order, and then locks the order rows
// and reads the order again. The merge of the target task holds that task's
// row when it resumes the orders that wait for it, so this recovery takes the
// order rows after the task rows too. It reports true when both receipts show
// that the request already happened.
func recoveryWaitTx(ctx context.Context, tx *sql.Tx, id, taskID string, wait store.RecoveryWait) (core.WorkOrder, bool, error) {
	if err := lockCompanionOwnerRowsTx(ctx, tx, documentWorkspace(ctx), wait.UserID()); err != nil {
		return core.WorkOrder{}, false, err
	}
	if err := recoveryWaitAllowed(ctx, tx, wait); err != nil {
		return core.WorkOrder{}, false, err
	}
	if err := lockDependencyEdgesTx(ctx, tx, documentWorkspace(ctx)); err != nil {
		return core.WorkOrder{}, false, err
	}
	states, err := lockDependencyTasksTx(ctx, tx, taskID, wait.TargetID)
	if err != nil {
		return core.WorkOrder{}, false, err
	}
	o, err := recoveryOrderTx(ctx, tx, taskID, id)
	if err != nil {
		return core.WorkOrder{}, false, err
	}
	var receipts store.RecoveryWaitReceipts
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM work_order_recoveries WHERE workspace_id=? AND work_order_id=? AND request_id=?)`,
		documentWorkspace(ctx), id, wait.RequestID).Scan(&receipts.Recovered); err != nil {
		return core.WorkOrder{}, false, err
	}
	if receipts.Addition, receipts.Actor, _, err = dependencyAdditionTx(ctx, tx, wait.RequestID); err != nil {
		return core.WorkOrder{}, false, err
	}
	replay, err := wait.Replay(o.TaskID, receipts)
	if err != nil && receipts.Half() {
		return core.WorkOrder{}, false, errors.Join(errRecoveryWaitRace, err)
	}
	if err != nil || replay {
		return o, replay, err
	}
	return o, false, wait.Refusal(ctx, o, states)
}

// recoveryWaitRace turns a duplicate row of a waiting recovery into the race
// that a fresh transaction settles. Every other error keeps its class.
func recoveryWaitRace(wait *store.RecoveryWait, err error) error {
	var driverErr *mysql.MySQLError
	if wait != nil && errors.As(err, &driverErr) && driverErr.Number == duplicateEntryError {
		return errRecoveryWaitRace
	}
	return err
}

func (s *Store) recoverWorkOrder(ctx context.Context, lease taskops.TaskLease, id, requestID, direction string, timeout time.Duration, wait *store.RecoveryWait, refreeze ...*store.RecoveryRefreeze) (core.WorkOrder, error) {
	var result core.WorkOrder
	replayed := false
	err := s.orderTx(ctx, id, func(tx *sql.Tx, o core.WorkOrder) error {
		if !lease.ValidForCommand(o.TaskID, string(core.WorkOrderCmdRecover)) {
			return fmt.Errorf("work-order recovery requires a valid taskops lease")
		}
		if wait != nil {
			current, replay, err := recoveryWaitTx(ctx, tx, id, o.TaskID, *wait)
			if err != nil {
				return err
			}
			if o, replayed = current, replay; replay {
				result = store.ProjectWorkOrderAt(o, time.Now().UTC())
				return nil
			}
		} else {
			var err error
			if o, err = recoveryOrderTx(ctx, tx, o.TaskID, id); err != nil {
				return err
			}
		}
		if store.VerificationRecoveryFromContext(ctx) != nil {
			if err := s.orderSupersessionGuardTx(ctx, tx, store.ProjectWorkOrderAt(o, time.Now().UTC()), core.RecoveryOpRecover); err != nil {
				return err
			}
			rows, e := verificationRowsTx(ctx, tx, documentWorkspace(ctx), o.TaskID, store.VerificationRecoveryTables)
			if e != nil {
				return e
			}
			task, e := getTaskRow(ctx, tx, o.TaskID)
			if e != nil {
				return e
			}
			changes, events, e := store.PrepareVerificationRecovery(ctx, task, o, rows, requestID, time.Now().UTC())
			if e != nil {
				return e
			}
			for _, row := range changes {
				if e = verificationPutTx(ctx, tx, documentWorkspace(ctx), row); e != nil {
					return e
				}
			}
			for _, event := range events {
				if e = taskEvent(ctx, tx, event); e != nil {
					return e
				}
			}
			if e = store.VerificationFault(ctx, "recovery"); e != nil {
				return e
			}
		}
		var duplicate bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM work_order_recoveries WHERE workspace_id=? AND work_order_id=? AND request_id=?)`, documentWorkspace(ctx), id, requestID).Scan(&duplicate); err != nil {
			return err
		}
		if duplicate {
			result = o
			return nil
		}
		now := time.Now().UTC()
		var err error
		projected := store.ProjectWorkOrderAt(o, now)
		if err = s.orderSupersessionGuardTx(ctx, tx, projected, core.RecoveryOpRecover); err != nil {
			return err
		}
		if refusal := core.WorkOrderRecoverStateRefusalError(projected); refusal != nil {
			return store.Refuse(refusal)
		}
		if wait != nil {
			if _, err = addTaskDependencyTx(ctx, tx, wait.Dependency(o.TaskID), wait.Actor, now); err != nil {
				return recoveryWaitRace(wait, store.RecoveryWaitDependencyRefusal(o.TaskID, err))
			}
			if err = store.VerificationFault(ctx, "wait_recovery"); err != nil {
				return err
			}
			// The order row is written whole below, so it carries the pause that
			// the add gave the task's queued orders.
			if o.QueueBlockedAt.IsZero() {
				o.QueueBlockedAt = now
			}
		}
		prior := o
		transient := 0
		if prior.LastFailureCategory == core.WorkOrderFailureTransientConnectivity {
			err = tx.QueryRowContext(ctx, `SELECT COALESCE(JSON_EXTRACT_BIGINT(payload_json,'consecutive_transient_failures'),0) FROM events_columnstore WHERE workspace_id=? AND event_shard_key=? AND task_id=event_shard_key AND job_id=? AND kind IN ('work_order.child_failed','work_order.stalled') ORDER BY at DESC,id DESC LIMIT 1`, documentWorkspace(ctx), o.TaskID, o.JobID).Scan(&transient)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		command := core.WorkOrderCmdRecover
		kind := "work_order.recovered"
		if o.State == core.WorkOrderQueued {
			command = ""
			kind = "work_order.redispatched"
		} else if _, err = core.TransitionWorkOrder(o.State, command); err != nil {
			return err
		}
		if len(refreeze) > 0 && refreeze[0] != nil {
			o.ExecutionTimeoutText = refreeze[0].ExecutionTimeoutText
		}
		clearOrderClaim(&o)
		o.ClearExecutionPins()
		o.State = core.WorkOrderQueued
		o.ExecutionStartedAt = time.Time{}
		o.ExecutionDeadline = time.Time{}
		o.LastAttemptOutcome = store.RecoveredAttemptOutcome(ctx, prior)
		o.RetrySuppressed = false
		o.RetrySuppressionReason = ""
		o.AutomaticRetryCount = 0
		o.NextRetryAt = time.Time{}
		o.QueueEnteredAt = now
		o.QueueDeadline = now.Add(timeout)
		o.RedispatchCount++
		o.Checkpoint = store.AnswerCheckpoint(ctx, o.Checkpoint, now)
		store.ResetAutomaticRecoveryLedger(&o)
		o.OperatorDirection = direction
		o.UpdatedAt = now
		if err = orderWrite(ctx, tx, o); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO work_order_recoveries (workspace_id,work_order_id,request_id,created_at) VALUES (?,?,?,?)`, documentWorkspace(ctx), id, requestID, now); err != nil {
			return recoveryWaitRace(wait, err)
		}
		if o.Stage == core.StageImplement {
			if err = repinTaskDesignContextTx(ctx, tx, documentWorkspace(ctx), o.TaskID, now); err != nil {
				return err
			}
		}
		if err = resetOrderJob(ctx, tx, o, now); err != nil {
			return err
		}
		if err = taskEvent(ctx, tx, core.Event{TaskID: o.TaskID, JobID: o.JobID, Kind: kind, At: now, Payload: core.JSONPayload(map[string]any{"attempt_id": prior.LastAttemptID, "workspace_id": documentWorkspace(ctx), "work_order_id": id, "request_id": requestID, "prior_state": prior.State, "prior_outcome": prior.LastAttemptOutcome, "new_state": o.State, "command": command, "reason": "operator recovery", "direction": direction, "failure_category": prior.LastFailureCategory, "consecutive_transient_failures": transient, "next_retry_at": prior.NextRetryAt})}); err != nil {
			return err
		}
		if result, err = getOrderRow(ctx, tx, id); err == nil && wait != nil {
			result.Claimable = false
		}
		return err
	})
	if err == nil && wait != nil && !replayed {
		store.NoteMutationCommitted(ctx)
	}
	return result, err
}

func (s *Store) RequestPlanRevisionCommand(ctx context.Context, lease taskops.TaskLease, id string, claim core.WorkOrderClaimIdentity, rationale string) (store.PlanRevisionRequestResult, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RequestPlanRevisionCommand")
	var result store.PlanRevisionRequestResult
	rationale = strings.TrimSpace(rationale)
	if rationale == "" {
		return result, fmt.Errorf("rationale is required")
	}
	err := s.orderTx(ctx, id, func(tx *sql.Tx, o core.WorkOrder) error {
		if !lease.ValidForCommand(o.TaskID, string(core.WorkOrderCmdRequestPlanRevision)) {
			return fmt.Errorf("plan revision request requires a valid taskops lease")
		}
		now := time.Now().UTC()
		if o.SessionID == "" || o.SessionID != claim.SessionID || (o.State != core.WorkOrderClaimed || !o.LeaseExpiresAt.After(now) || (!o.ExecutionDeadline.IsZero() && !o.ExecutionDeadline.After(now))) {
			return store.ErrWorkOrderClaimLost
		}
		if o.WorkerID != claim.WorkerID || o.ClaimantID != claim.ClaimantID {
			return store.ErrWorkOrderClaimUnauthorized
		}
		// The caller is judged against the order read in this transaction
		// (component-mcp-protocol v48 invariant 8).
		if err := store.ClaimCommandRefusal(ctx, o); err != nil {
			return err
		}
		if o.Stage != core.StageImplement {
			return fmt.Errorf("request_plan_revision requires an implement-stage work order")
		}
		t, err := getTaskRow(ctx, tx, o.TaskID)
		if err != nil {
			return err
		}
		// Planning completed contests the approved plan; no plan required
		// asks for planning and contests no version (component-work-orders
		// invariant 57; req-task-plan-state AC-3.3).
		if err = store.PlanRevisionRequestable(t.PlanState); err != nil {
			return err
		}
		version := 0
		if t.PlanState == core.PlanCompleted {
			err = tx.QueryRowContext(ctx, `SELECT version FROM task_specs WHERE workspace_id=? AND task_id=? AND approved=true ORDER BY version DESC LIMIT 1`, documentWorkspace(ctx), t.ID).Scan(&version)
			if errors.Is(err, sql.ErrNoRows) && t.ParentTaskID != "" && t.OriginSpecVersion > 0 {
				err = tx.QueryRowContext(ctx, `SELECT version FROM task_specs WHERE workspace_id=? AND task_id=? AND version=? AND approved=true`, documentWorkspace(ctx), t.ParentTaskID, t.OriginSpecVersion).Scan(&version)
			}
			if errors.Is(err, sql.ErrNoRows) {
				return store.ErrPlanRevisionNoApprovedPlan
			}
			if err != nil {
				return err
			}
		}
		nextOrder, err := core.TransitionWorkOrder(o.State, core.WorkOrderCmdRequestPlanRevision)
		if err != nil {
			return err
		}
		nextTask, err := core.TransitionTask(t.State, core.TaskGatePlanRevision)
		if err != nil {
			return err
		}
		timeout := o.QueueDeadline.Sub(o.QueueEnteredAt)
		if timeout <= 0 {
			timeout = config.DefaultWorkOrderQueueTimeout
		}
		attempt := o.AttemptID
		clearOrderClaim(&o)
		o.ClearExecutionPins()
		o.State = nextOrder
		o.LastAttemptID = attempt
		o.ExecutionStartedAt = time.Time{}
		o.ExecutionDeadline = time.Time{}
		o.LastAttemptOutcome = core.WorkOrderOutcomeReleased
		o.LastFailureCategory = ""
		o.LastFailureMessage = core.WorkOrderReleaseReasonPlanRevisionRequested
		o.LastFailureDetail = ""
		o.LastFailureExitStatus = nil
		o.LastFailureAt = now
		o.NextRetryAt = time.Time{}
		o.RetrySuppressed = true
		o.RetrySuppressionReason = ""
		o.QueueEnteredAt = now
		o.QueueDeadline = now.Add(timeout)
		o.OperatorDirection = ""
		o.UpdatedAt = now
		if err = orderWrite(ctx, tx, o); err != nil {
			return err
		}
		if err = resetOrderJob(ctx, tx, o, now); err != nil {
			return err
		}
		if err = taskWrite(ctx, tx, t.ID, map[string]any{"state": nextTask, "gate_kind": string(core.GateKindFor(nextTask, core.TaskGatePlanRevision))}); err != nil {
			return err
		}
		eventCtx := ctx
		for _, e := range []core.Event{{TaskID: t.ID, JobID: o.JobID, Kind: "work_order.plan_revision_requested", Payload: store.PlanRevisionRequestedPayload(id, attempt, claim.SessionID, rationale, version), At: now}, {TaskID: t.ID, JobID: o.JobID, Kind: "work_order.released", Payload: core.JSONPayload(map[string]any{"attempt_id": attempt, "session_id": claim.SessionID, "reason": core.WorkOrderReleaseReasonPlanRevisionRequested, "release_cause": core.WorkOrderReleaseCauseOperatorAction, "outcome": core.WorkOrderOutcomeReleased, "automatic_retry_count": o.AutomaticRetryCount, "retry_suppressed": true}), At: now}, {TaskID: t.ID, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": t.State, "to": nextTask, "command": core.TaskGatePlanRevision}), At: now}} {
			if err = taskEvent(eventCtx, tx, e); err != nil {
				return err
			}
		}
		t.State = nextTask
		t.GateKind = core.GateKindFor(nextTask, core.TaskGatePlanRevision)
		o, err = getOrderRow(ctx, tx, id)
		result = store.PlanRevisionRequestResult{WorkOrder: o, Task: t, PlanVersion: version, Rationale: rationale}
		return err
	})
	return result, err
}
func (s *Store) CancelPlanRevisionWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, id, attempt string) (core.WorkOrder, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CancelPlanRevisionWorkOrderCommand")
	var result core.WorkOrder
	err := s.orderTx(ctx, id, func(tx *sql.Tx, o core.WorkOrder) error {
		if !lease.ValidForCommand(o.TaskID, string(core.WorkOrderCmdCancel)) {
			return fmt.Errorf("plan-revision cancellation requires a valid taskops lease")
		}
		if o.Stage != core.StageImplement || o.LastAttemptID != attempt || o.LastFailureMessage != core.WorkOrderReleaseReasonPlanRevisionRequested {
			return fmt.Errorf("work order %s is not the contested plan-revision attempt", id)
		}
		if o.State == core.WorkOrderCancelled {
			result = o
			return nil
		}
		prior := o.State
		next, err := core.TransitionWorkOrder(prior, core.WorkOrderCmdCancel)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		o.State = next
		o.UpdatedAt = now
		o.Claimable = false
		if err = orderWrite(ctx, tx, o); err != nil {
			return err
		}
		j, err := scanJob(documentRow(ctx, tx, `SELECT `+jobColumns+` FROM jobs WHERE workspace_id=? AND id=?`, documentWorkspace(ctx), o.JobID))
		if err != nil {
			return err
		}
		if j.State != core.JobDone {
			if _, err = writeRow(ctx, tx, rowWrite{table: "jobs", operation: "UPDATE", values: map[string]any{"state": core.JobFailed, "ended_at": now, "updated_at": now}, where: map[string]any{"workspace_id": documentWorkspace(ctx), "id": o.JobID}}); err != nil {
				return err
			}
		}
		result = o
		return taskEvent(ctx, tx, core.Event{TaskID: o.TaskID, JobID: o.JobID, Kind: "work_order.cancelled", Payload: core.JSONPayload(map[string]any{"work_order_id": id, "attempt_id": attempt, "prior_state": prior, "state": next, "command": core.WorkOrderCmdCancel, "reason": "plan revision approved"}), At: now})
	})
	return result, err
}
func equalJSON(a, b []byte) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}
func (s *Store) PreemptWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, raw store.WorkOrderPreemptRequest) (store.WorkOrderPreemptResult, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "PreemptWorkOrderCommand")
	var result store.WorkOrderPreemptResult
	r, err := store.PrepareWorkOrderPreemptRequest(raw)
	if err != nil {
		return result, err
	}
	var lifecycleErr error
	err = s.orderTx(ctx, r.WorkOrderID, func(tx *sql.Tx, o core.WorkOrder) error {
		ws := documentWorkspace(ctx)
		if err := lockKey(ctx, tx, "work-order-preempt:"+r.RequestID); err != nil {
			return err
		}
		identity := core.JSONPayload(r)
		var sw string
		var requestData, resultData []byte
		err := tx.QueryRowContext(ctx, `SELECT workspace_id,request_json,result_json FROM work_order_preemptions WHERE request_id=?`, r.RequestID).Scan(&sw, &requestData, &resultData)
		if err == nil {
			if sw != ws || !equalJSON(identity, requestData) {
				return fmt.Errorf("%w: request_id was already used for different inputs", store.ErrWorkOrderPreemptConflict)
			}
			return json.Unmarshal(resultData, &result)
		}
		if err != sql.ErrNoRows {
			return err
		}
		if !lease.ValidForCommand(o.TaskID, string(core.WorkOrderCmdPreempt)) {
			return fmt.Errorf("work-order preempt requires a valid taskops lease")
		}
		if err := store.RefuseReviewSeatRetirement(o); err != nil {
			return err
		}
		// A risk order's retirement reads the owning task's frozen risk mode
		// in this transaction, before any write (component-work-orders
		// invariant 43).
		if o.Stage == core.StageRisk {
			task, err := getTaskRow(ctx, tx, o.TaskID)
			if err != nil {
				return err
			}
			if err := store.RefuseRiskOrderRetirement(task, o); err != nil {
				return err
			}
		}
		now := time.Now().UTC()
		conflict := fmt.Errorf("%w: work order %s does not have an active claimed attempt", store.ErrWorkOrderPreemptConflict, o.ID)
		if o.State == core.WorkOrderClaimed && !o.ExecutionDeadline.IsZero() && !o.ExecutionDeadline.After(now) {
			if _, err = s.transitionWorkOrderTx(ctx, tx, o, core.WorkOrderCmdTimeout, "work_order.timed_out", now); err != nil {
				return err
			}
			lifecycleErr = conflict
			return nil
		}
		if o.State == core.WorkOrderClaimed && !o.LeaseExpiresAt.After(now) {
			if _, err = s.expireWorkOrderClaimTx(ctx, tx, o, now); err != nil {
				return err
			}
			lifecycleErr = conflict
			return nil
		}
		retired := o.State == core.WorkOrderQueued || o.State == core.WorkOrderStale
		if !retired && (o.State != core.WorkOrderClaimed || o.SessionID == "" || o.AttemptID == "") {
			return conflict
		}
		if _, err = core.TransitionWorkOrder(o.State, core.WorkOrderCmdPreempt); err != nil {
			return err
		}
		prior := o.State
		last := o.AttemptID
		if last == "" {
			last = o.LastAttemptID
		}
		result.RequestID = r.RequestID
		if !retired {
			result.RevokedAttemptID = o.AttemptID
			result.RevokedSessionID = o.SessionID
			result.RevokedWorkerID = o.WorkerID
			result.GraceBound = "one renewal interval"
		}
		clearOrderClaim(&o)
		if !retired {
			o.ClearExecutionPins()
		}
		o.State = core.WorkOrderQueued
		o.LastAttemptID = last
		o.LastAttemptOutcome = core.WorkOrderOutcomePreempted
		o.RetrySuppressed = false
		o.RetrySuppressionReason = ""
		if retired {
			o.State = core.WorkOrderCancelled
			o.LastAttemptOutcome = core.WorkOrderOutcomeCancelled
			o.RetrySuppressed = true
			o.RetrySuppressionReason = "operator retirement"
		}
		o.ExecutionStartedAt = time.Time{}
		o.ExecutionDeadline = time.Time{}
		o.LastFailureCategory = ""
		o.LastFailureMessage = ""
		o.LastFailureDetail = ""
		o.LastFailureExitStatus = nil
		o.LastFailureAt = time.Time{}
		o.NextRetryAt = time.Time{}
		o.UpdatedAt = now
		if err = orderWrite(ctx, tx, o); err != nil {
			return err
		}
		o, err = getOrderRow(ctx, tx, o.ID)
		if err != nil {
			return err
		}
		o.Claimable = o.ClaimableAt(now)
		result.WorkOrder = o
		values := map[string]any{"state": core.JobPending, "started_at": nil, "ended_at": nil, "updated_at": now}
		if retired {
			values["state"] = core.JobFailed
			values["ended_at"] = now
			delete(values, "started_at")
		}
		if _, err = writeRow(ctx, tx, rowWrite{table: "jobs", operation: "UPDATE", values: values, where: map[string]any{"workspace_id": ws, "id": o.JobID}}); err != nil {
			return err
		}
		if err = refreshTaskActivityColumns(ctx, tx, o.TaskID); err != nil {
			return err
		}
		kind := "work_order.preempted"
		if retired {
			kind = "work_order.retired"
		}
		actor := store.ActorFromContext(ctx)
		if err = taskEvent(ctx, tx, core.Event{TaskID: o.TaskID, JobID: o.JobID, Kind: kind, At: now, Payload: core.JSONPayload(map[string]any{"work_order_id": o.ID, "request_id": r.RequestID, "reason": r.Reason, "attempt_id": result.RevokedAttemptID, "session_id": result.RevokedSessionID, "worker_id": result.RevokedWorkerID, "prior_state": prior, "new_state": o.State, "command": core.WorkOrderCmdPreempt, "queue_entered_at": o.QueueEnteredAt, "queue_deadline": o.QueueDeadline, "grace_bound": result.GraceBound})}); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO work_order_preemptions(workspace_id,request_id,work_order_id,request_json,result_json,revoked_attempt_id,revoked_session_id,revoked_worker_id,actor_id,created_at) VALUES(?,?,?,?,?,?,?,?,?,?)`, ws, r.RequestID, o.ID, identity, core.JSONPayload(result), result.RevokedAttemptID, result.RevokedSessionID, result.RevokedWorkerID, actor.ID, now)
		return err
	})
	if err == nil {
		err = lifecycleErr
	}
	return result, err
}

// ClaimBaseConflictCheck is a single conditional UPDATE, so concurrent
// dispatchers race on the row and exactly one sees one affected row.
func (s *Store) ClaimBaseConflictCheck(ctx context.Context, workOrderID string, at time.Time) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ClaimBaseConflictCheck")
	ws, err := workspace(ctx)
	if err != nil {
		return false, err
	}
	result, err := backendExec(ctx, s.db, `UPDATE work_orders SET base_conflict_checked_at=?
		WHERE workspace_id=? AND id=? AND base_conflict_checked_at IS NULL`, at.UTC(), ws, workOrderID)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected == 1, err
}

func (s *Store) CreateConflictFixCommand(ctx context.Context, lease taskops.TaskLease, request store.ConflictFixRequest) (store.ConflictFixResult, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateConflictFixCommand")
	if !lease.ValidForCommand(request.TaskID, string(core.WorkOrderCmdCreate)) {
		return store.ConflictFixResult{}, fmt.Errorf("conflict-fix create requires a valid taskops lease")
	}
	if request.TaskID == "" || request.Job.TaskID != request.TaskID || request.Job.Stage != core.StageImplement ||
		request.WorkOrder.ID != request.Job.ID || request.WorkOrder.JobID != request.Job.ID ||
		request.WorkOrder.TaskID != request.TaskID || request.WorkOrder.Stage != core.StageImplement ||
		request.WorkOrder.ReasonCode != "merge-conflict" || request.Intervention.TaskID != request.TaskID ||
		request.Intervention.Action != core.InterventionRedirect || request.Intervention.ReasonCode != "merge-conflict" {
		return store.ConflictFixResult{}, fmt.Errorf("invalid conflict-fix command for task %s", request.TaskID)
	}
	var result store.ConflictFixResult
	err := s.taskTx(ctx, request.TaskID, func(tx *sql.Tx) error {
		workspaceID := documentWorkspace(ctx)
		before, err := getTaskRow(ctx, tx, request.TaskID)
		if err != nil {
			return err
		}
		orders, err := s.listOrders(ctx, tx, []string{request.TaskID})
		if err != nil {
			return err
		}
		for _, o := range orders {
			if o.Stage == core.StageImplement && o.ReasonCode == "merge-conflict" && core.WorkOrderActiveForConflictDispatch(o) {
				result.WorkOrder = o
			}
		}

		if result.WorkOrder.ID != "" {
			return nil
		}
		events, err := documentTaskEvents(ctx, tx, request.TaskID)
		if err != nil {
			return err
		}

		if store.InterruptedReviewRecoveryNeeded(before, store.CurrentReviewOrders(orders, events), events) != nil {
			return store.ErrConflictReviewRecovery
		}
		state, transitionCommand, err := core.TransitionConflictDispatch(core.TaskState(before.State))
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		intervention := request.Intervention
		actor := store.ActorFromContext(ctx)
		if intervention.ActorID == "" {
			intervention.ActorID = actor.ID
		}
		if intervention.ActorRole == "" {
			intervention.ActorRole = actor.Role
		}
		if intervention.At.IsZero() {
			intervention.At = now
		}
		if err = insertInterventionTx(ctx, tx, intervention); err != nil {
			return err
		}
		if err = taskEvent(ctx, tx, core.Event{TaskID: request.TaskID, Kind: "intervention.redirect", ActorID: intervention.ActorID, ActorRole: intervention.ActorRole, Payload: core.JSONPayload(map[string]any{"reason_code": intervention.ReasonCode, "comment": intervention.Comment}), At: intervention.At}); err != nil {
			return err
		}
		if err = taskWrite(ctx, tx, request.TaskID, map[string]any{"state": state, "gate_kind": string(core.GateKindFor(state, transitionCommand)), "next_stage": core.StageImplement, "recovery_stage": ""}); err != nil {
			return err
		}
		if err = taskEvent(ctx, tx, core.Event{TaskID: request.TaskID, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": before.State, "to": state, "command": transitionCommand})}); err != nil {
			return err
		}
		if err = taskEvent(ctx, tx, core.Event{TaskID: request.TaskID, Kind: "pipeline.transition_decided", Payload: core.JSONPayload(map[string]any{"from_stage": before.NextStage, "next_stage": core.StageImplement, "recovery_stage": "", "state": state})}); err != nil {
			return err
		}
		if err = insertJobRow(ctx, tx, request.Job); err != nil {
			return err
		}
		if err = taskEvent(ctx, tx, core.Event{TaskID: request.TaskID, JobID: request.Job.ID, Kind: "job.created", Payload: core.JSONPayload(request.Job)}); err != nil {
			return err
		}
		order := orderDefaults(request.WorkOrder)
		order.State = core.WorkOrderQueued
		if err = s.insertOrderTx(ctx, tx, order, false); err != nil {
			return err
		}

		if err = taskEvent(ctx, tx, core.Event{TaskID: request.TaskID, JobID: request.Job.ID, Kind: "pipeline.awaiting_work_order", Payload: core.JSONPayload(map[string]any{"stage": core.StageImplement, "execution": "mcp", "reason_code": "merge-conflict"})}); err != nil {
			return err
		}
		if err = taskEvent(ctx, tx, core.Event{TaskID: request.TaskID, JobID: request.Job.ID, Kind: "merge.conflict_fix_dispatched", Payload: core.JSONPayload(map[string]any{"workspace": workspaceID, "task_id": request.TaskID, "reason_code": "merge-conflict", "approved_head": request.ApprovedHead, "new_head": request.NewHead, "work_order_id": order.ID})}); err != nil {
			return err
		}
		if _, err = s.enqueueTaskTx(ctx, tx, request.TaskID, workspaceID); err != nil {
			return err
		}
		result = store.ConflictFixResult{WorkOrder: order, Created: true}
		return nil
	})
	return result, err
}

func projectOrders(orders []core.WorkOrder) {
	now := time.Now().UTC()
	for i := range orders {
		orders[i] = store.ProjectWorkOrderAt(orders[i], now)
	}
}

// RecordWorkOrderClaimFailure upserts the order's claim-failure record
// outside the failed claim transaction. Go checks the arguments that
// PostgreSQL's CHECK constraints enforce (component-work-orders, Claim
// admission; component-persistence, Schema domains).
func (s *Store) RecordWorkOrderClaimFailure(ctx context.Context, workOrderID, errorClass string, at time.Time) (core.WorkOrderClaimFailure, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordWorkOrderClaimFailure")
	if err := store.ValidateWorkOrderClaimFailure(workOrderID, errorClass, at); err != nil {
		return core.WorkOrderClaimFailure{}, err
	}
	at = at.UTC().Truncate(time.Microsecond)
	record := core.WorkOrderClaimFailure{WorkOrderID: workOrderID}
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var exists int
		if err := documentRow(ctx, tx, `SELECT COUNT(*) FROM work_orders WHERE workspace_id=? AND id=?`, documentWorkspace(ctx), workOrderID).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			return fmt.Errorf("%w: work order %s", store.ErrNotFound, workOrderID)
		}
		if _, err := documentExec(ctx, tx, `INSERT INTO work_order_claim_failures(workspace_id,work_order_id,consecutive_failures,first_failed_at,last_failed_at,error_class) VALUES(?,?,1,?,?,?)
			ON DUPLICATE KEY UPDATE consecutive_failures=LEAST(consecutive_failures+1,?),last_failed_at=VALUES(last_failed_at),error_class=VALUES(error_class)`,
			documentWorkspace(ctx), workOrderID, at, at, errorClass, core.WorkOrderClaimFailureCountCap); err != nil {
			return err
		}
		return documentRow(ctx, tx, `SELECT consecutive_failures,first_failed_at,last_failed_at,error_class FROM work_order_claim_failures WHERE workspace_id=? AND work_order_id=?`, documentWorkspace(ctx), workOrderID).
			Scan(&record.ConsecutiveFailures, &record.FirstFailedAt, &record.LastFailedAt, &record.ErrorClass)
	})
	if err != nil {
		return core.WorkOrderClaimFailure{}, err
	}
	record.FirstFailedAt, record.LastFailedAt = record.FirstFailedAt.UTC(), record.LastFailedAt.UTC()
	return record, nil
}

// ListWorkOrderClaimFailures reads the given orders' records in one
// workspace-scoped query through the primary key.
func (s *Store) ListWorkOrderClaimFailures(ctx context.Context, workOrderIDs []string) ([]core.WorkOrderClaimFailure, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListWorkOrderClaimFailures")
	out := []core.WorkOrderClaimFailure{}
	if len(workOrderIDs) == 0 {
		return out, nil
	}
	args := []any{documentWorkspace(ctx)}
	for _, id := range padStrings(workOrderIDs) {
		args = append(args, id)
	}
	raw, err := documentRows(ctx, s.db, `SELECT work_order_id,consecutive_failures,first_failed_at,last_failed_at,error_class FROM work_order_claim_failures
		WHERE workspace_id=? AND work_order_id IN (`+paddedPlaceholders(len(workOrderIDs))+`) ORDER BY work_order_id`, args...)
	if err != nil {
		return nil, err
	}
	rows := ssBatchFailureRows(ctx, "ListWorkOrderClaimFailures", "failures", raw)
	defer rows.Close()
	for rows.Next() {
		var record core.WorkOrderClaimFailure
		if err = rows.Scan(&record.WorkOrderID, &record.ConsecutiveFailures, &record.FirstFailedAt, &record.LastFailedAt, &record.ErrorClass); err != nil {
			return nil, err
		}
		record.FirstFailedAt, record.LastFailedAt = record.FirstFailedAt.UTC(), record.LastFailedAt.UTC()
		out = append(out, record)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// companionClaimCheckTx reads the live Companion claim state inside the claim
// or renewal transaction and decides it. It takes the workspace Companion
// lock that revocation, rotation, roster writes, VerifyCompanionToken, and
// ListCompanionWebhookTargets take, after the claim's own task and order
// locks, and then the owner's users and binding rows. No Companion path
// takes a task or order lock under the Companion lock, and no membership or
// identity write takes the task-operation or Companion lock, so the order
// task, then Companion, then owner rows has no inverse
// (component-companions invariants 2 and 3; component-work-orders, Claim
// admission).
func companionClaimCheckTx(ctx context.Context, tx *sql.Tx, subject store.CompanionClaimSubject) error {
	if _, err := lockCompanionWorkspaceTx(ctx, tx, subject.WorkspaceID); err != nil {
		return err
	}
	state := store.CompanionClaimState{}
	record, err := lockedCompanionRecordTx(ctx, tx, subject.WorkspaceID, strings.TrimSpace(subject.CompanionID))
	switch {
	case errors.Is(err, store.ErrNotFound):
	case err != nil:
		return err
	default:
		summary, summaryErr := companionSummaryTx(ctx, tx, record)
		if summaryErr != nil {
			return summaryErr
		}
		// The owner's account and binding rows are locked before their
		// state is read, so a demotion, role revocation, or deactivation
		// commits before the read or waits for the claim or renewal.
		if err := lockCompanionOwnerRowsTx(ctx, tx, subject.WorkspaceID, record.OwnerUserID); err != nil {
			return err
		}
		eligible, ownerErr := companionOwnerEligibleTx(ctx, tx, subject.WorkspaceID, record.OwnerUserID)
		if ownerErr != nil {
			return ownerErr
		}
		if err := store.RunCompanionClaimTestHook(ctx, store.CompanionHookOwnerRead); err != nil {
			return err
		}
		state = store.CompanionClaimState{Connection: summary, Found: true, OwnerEligible: eligible}
	}
	return store.CompanionClaimRefusal(state, subject)
}

// lockCompanionOwnerRowsTx locks the owner's users row and workspace role
// binding row FOR UPDATE inside the claim or renewal transaction. A role
// grant, a role revocation, and a deactivation write one of those rows, so
// each commits before the owner read or waits until the claim or renewal
// commits (component-companions invariant 3). A missing row locks nothing
// and the owner read then refuses. The rows are taken last: after the
// task-operation lock and the Companion workspace lock, and those writes
// take neither of those locks, so no inverse order exists.
func lockCompanionOwnerRowsTx(ctx context.Context, tx *sql.Tx, workspaceID, ownerUserID string) error {
	ownerUserID = strings.TrimSpace(ownerUserID)
	var held string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM users WHERE id=? FOR UPDATE`, ownerUserID).Scan(&held); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err := tx.QueryRowContext(ctx, `SELECT user_id FROM workspace_role_bindings WHERE workspace_id=? AND user_id=? FOR UPDATE`, workspaceID, ownerUserID).Scan(&held); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return nil
}

func (s *Store) CompleteAdvisoryPolishSubmissionCommand(ctx context.Context, lease taskops.TaskLease, taskID, jobID, headSHA string, verifyStage bool) (core.Task, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CompleteAdvisoryPolishSubmissionCommand")
	if _, err := store.RequireActor(ctx); err != nil {
		return core.Task{}, err
	}
	if !lease.ValidFor(taskID) {
		return core.Task{}, fmt.Errorf("advisory polish completion requires a valid taskops lease")
	}
	var updated core.Task
	err := s.taskTx(ctx, taskID, func(tx *sql.Tx) error {
		task, err := lockedTaskRow(ctx, tx, taskID)
		if err != nil {
			return err
		}
		fromState, fromStage := task.State, task.NextStage
		if verifyStage {
			state, transErr := core.TransitionTask(fromState, core.TaskStageAdvance)
			if transErr != nil {
				return transErr
			}
			values := map[string]any{
				"state":                    state,
				"gate_kind":                string(core.GateKindFor(state, core.TaskStageAdvance)),
				"next_stage":               core.StageVerify,
				"recovery_stage":           "",
				"polish_pending":           false,
				"polish_fast_close_active": true,
				"polish_fallback_delta":    false,
				"polish_head_sha":          headSHA,
				"reviewed_head_sha":        headSHA,
			}
			if err = taskWrite(ctx, tx, taskID, values); err != nil {
				return err
			}
			if err = taskEvent(ctx, tx, core.Event{TaskID: taskID, JobID: jobID, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": fromState, "to": state, "command": core.TaskStageAdvance})}); err != nil {
				return err
			}
			if err = taskEvent(ctx, tx, core.Event{TaskID: taskID, JobID: jobID, Kind: "pipeline.transition_decided", Payload: core.JSONPayload(map[string]any{"from_stage": fromStage, "next_stage": core.StageVerify, "recovery_stage": "", "state": state})}); err != nil {
				return err
			}
			if state == core.TaskQueued {
				if _, err = s.enqueueTaskTx(ctx, tx, taskID, documentWorkspace(ctx)); err != nil {
					return err
				}
			}
			updated, err = getTaskRow(ctx, tx, taskID)
			return err
		}
		var ratings []core.RiskRating
		if task.SetupContract.Risk.Enforcing() {
			if ratings, err = lockRiskRatingsTx(ctx, tx, taskID); err != nil {
				return err
			}
		}
		riskHold, err := riskAcceptanceHoldTx(ctx, tx, task, ratings)
		if err != nil {
			return err
		}
		command, next, recovery := store.AdvisoryPolishFastCloseTransition(task, riskHold)
		state, transErr := core.TransitionTask(fromState, command)
		if transErr != nil {
			return transErr
		}
		values := map[string]any{
			"state":                    state,
			"gate_kind":                string(core.GateKindFor(state, command)),
			"next_stage":               next,
			"recovery_stage":           recovery,
			"reviewed_head_sha":        headSHA,
			"polish_pending":           false,
			"polish_fast_close_active": false,
			"polish_fallback_delta":    false,
			"polish_baseline_sha":      "",
			"polish_head_sha":          "",
			"polish_round":             0,
			"polish_cited_paths":       "[]",
		}
		if command == core.TaskReviewAccept {
			values["approved_head_sha"] = headSHA
			values["approval_stale"] = false
		}
		if err = taskWrite(ctx, tx, taskID, values); err != nil {
			return err
		}
		if err = taskEvent(ctx, tx, store.AdvisoryPolishFastClosedEvent(task, jobID, task.PolishRound, task.PolishBaselineSHA, headSHA, false)); err != nil {
			return err
		}
		if err = taskEvent(ctx, tx, core.Event{TaskID: taskID, JobID: jobID, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": fromState, "to": state, "command": command})}); err != nil {
			return err
		}
		if err = taskEvent(ctx, tx, core.Event{TaskID: taskID, JobID: jobID, Kind: "pipeline.transition_decided", Payload: core.JSONPayload(map[string]any{"from_stage": fromStage, "next_stage": next, "recovery_stage": recovery, "state": state})}); err != nil {
			return err
		}
		if state == core.TaskQueued {
			if _, err = s.enqueueTaskTx(ctx, tx, taskID, documentWorkspace(ctx)); err != nil {
				return err
			}
		}
		updated, err = getTaskRow(ctx, tx, taskID)
		return err
	})
	return updated, err
}

func (s *Store) ClearAdvisoryPolishExemptionCommand(ctx context.Context, lease taskops.TaskLease, taskID, jobID, headSHA, reason string, nextStage core.Stage) (core.Task, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ClearAdvisoryPolishExemptionCommand")
	if _, err := store.RequireActor(ctx); err != nil {
		return core.Task{}, err
	}
	if !lease.ValidFor(taskID) {
		return core.Task{}, fmt.Errorf("advisory polish exemption clear requires a valid taskops lease")
	}
	var updated core.Task
	err := s.taskTx(ctx, taskID, func(tx *sql.Tx) error {
		task, err := lockedTaskRow(ctx, tx, taskID)
		if err != nil {
			return err
		}
		values := map[string]any{
			"polish_pending":           false,
			"polish_fast_close_active": false,
			"polish_fallback_delta":    true,
		}
		if headSHA != "" {
			values["polish_head_sha"] = headSHA
		}
		var state core.TaskState
		if nextStage != "" {
			fromState, fromStage := task.State, task.NextStage
			var transErr error
			state, transErr = core.TransitionTask(fromState, core.TaskStageAdvance)
			if transErr != nil {
				return transErr
			}
			values["state"] = state
			values["gate_kind"] = string(core.GateKindFor(state, core.TaskStageAdvance))
			values["next_stage"] = nextStage
			values["recovery_stage"] = ""
			if err = taskEvent(ctx, tx, core.Event{TaskID: taskID, JobID: jobID, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": fromState, "to": state, "command": core.TaskStageAdvance})}); err != nil {
				return err
			}
			if err = taskEvent(ctx, tx, core.Event{TaskID: taskID, JobID: jobID, Kind: "pipeline.transition_decided", Payload: core.JSONPayload(map[string]any{"from_stage": fromStage, "next_stage": nextStage, "recovery_stage": "", "state": state})}); err != nil {
				return err
			}
		}
		if err = taskWrite(ctx, tx, taskID, values); err != nil {
			return err
		}
		if reason != "" {
			if err = taskEvent(ctx, tx, store.AdvisoryPolishExemptionClearedEvent(task, jobID, task.PolishRound, task.PolishBaselineSHA, headSHA, reason)); err != nil {
				return err
			}
		}
		if nextStage != "" && state == core.TaskQueued {
			if _, err = s.enqueueTaskTx(ctx, tx, taskID, documentWorkspace(ctx)); err != nil {
				return err
			}
		}
		updated, err = getTaskRow(ctx, tx, taskID)
		return err
	})
	return updated, err
}
