package postgres

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

func (s *Store) readClockPolicy(ctx context.Context) (config.RecoveryPolicy, time.Duration, error) {
	var raw string
	err := s.boundary.QueryRow(ctx, `SELECT config_yaml FROM workspaces WHERE id=$1`, workspace(ctx)).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) || raw == "" {
		return config.DefaultRecoveryPolicy(), config.DefaultWorkOrderQueueTimeout, nil
	}
	if err != nil {
		return config.RecoveryPolicy{}, 0, err
	}
	return config.ReadClockPolicy([]byte(raw))
}

func readClockPolicyTx(ctx context.Context, tx pgx.Tx) (config.RecoveryPolicy, time.Duration, error) {
	var raw string
	err := tx.QueryRow(ctx, `SELECT config_yaml FROM workspaces WHERE id=$1`, workspace(ctx)).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) || raw == "" {
		return config.DefaultRecoveryPolicy(), config.DefaultWorkOrderQueueTimeout, nil
	}
	if err != nil {
		return config.RecoveryPolicy{}, 0, err
	}
	return config.ReadClockPolicy([]byte(raw))
}

// automaticRecoveryElapsedSQL selects the orders the shared decision may act
// on. A task must be queued or running, except for the risk order of the
// plan version at the plan approval gate of an enforcing task, which the
// clock decides while the task is awaiting_human (component-work-orders
// invariant 46). A stop holds its order until both parts of a person's answer
// are stored. A plain release mirrors store.PlainReleaseStop, and the
// anti-join leaves out an implement attempt that a plan revision request
// released (req-bounded-automatic-recovery AC-1.1, AC-2.4; DEC-185(1)). The
// per-task transaction decides again on locked rows.
const automaticRecoveryElapsedSQL = ` OR (
			EXISTS (SELECT 1 FROM tasks t WHERE t.workspace_id=work_orders.workspace_id AND t.id=work_orders.task_id AND (
				t.state IN ('queued','running')
				OR (t.state='awaiting_human' AND t.gate_kind='plan_approval' AND COALESCE(t.setup_contract #>> '{risk,mode}','')='enforce'
					AND work_orders.stage='risk'
					AND EXISTS (SELECT 1 FROM risk_orders r WHERE r.workspace_id=work_orders.workspace_id AND r.work_order_id=work_orders.id
						AND r.plan_version>0 AND r.plan_version=(SELECT MAX(s.version) FROM task_specs s WHERE s.task_id=t.id)))))
			AND (retry_suppression_reason='' OR retry_suppression_reason='attempt retries exhausted')
			AND (checkpoint='{}'::jsonb OR (COALESCE(checkpoint #>> '{answer,actor_id}','')<>'' AND COALESCE(checkpoint #>> '{answer,at}','')<>''))
			AND (
				state='timed_out'
				OR (state='queued' AND last_attempt_outcome='expired')
				OR (state='queued' AND retry_suppressed AND retry_suppression_reason='attempt retries exhausted')
				OR (state='queued' AND last_attempt_outcome='released' AND retry_suppressed AND retry_suppression_reason='' AND stage<>'review'
					AND (stage<>'implement' OR NOT EXISTS (SELECT 1 FROM events e WHERE e.workspace_id=work_orders.workspace_id AND e.task_id=work_orders.task_id
						AND e.kind='work_order.plan_revision_requested' AND e.payload_json->>'work_order_id'=work_orders.id
						AND e.payload_json->>'attempt_id'=work_orders.last_attempt_id)))
				OR (state='claimed' AND lease_expires_at IS NOT NULL AND lease_expires_at<=$2)
			)
			AND (next_automatic_recovery_at IS NULL OR next_automatic_recovery_at<=$2)
		)`

// planRevisionAttemptsTx reads, inside the clock's per-task transaction, the
// released implement attempts of orders that plan revision requests made. It
// reads only the request events that name a candidate order's own last
// attempt, and it returns a read error instead of a partial set
// (req-bounded-automatic-recovery AC-2.4).
func planRevisionAttemptsTx(ctx context.Context, tx pgx.Tx, taskID string, orders []core.WorkOrder) (store.PlanRevisionAttempts, error) {
	var ids, attempts []string
	for _, order := range orders {
		if store.PlanRevisionReleaseCandidate(order) {
			ids = append(ids, order.ID)
			attempts = append(attempts, order.LastAttemptID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `SELECT COALESCE(payload_json->>'work_order_id',''),COALESCE(payload_json->>'attempt_id','') FROM events
		WHERE workspace_id=$1 AND task_id=$2 AND kind=$3 AND payload_json->>'work_order_id'=ANY($4) AND payload_json->>'attempt_id'=ANY($5)`,
		workspace(ctx), taskID, store.PlanRevisionRequestedEventKind, ids, attempts)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	requested := store.PlanRevisionAttempts{}
	for rows.Next() {
		var attempt store.PlanRevisionAttempt
		if err = rows.Scan(&attempt.WorkOrderID, &attempt.AttemptID); err != nil {
			return nil, err
		}
		requested[attempt] = struct{}{}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return requested, nil
}

// writeRecoveredWorkOrder requeues a stopped order. outcome is the attempt
// outcome that stays on it: empty for every recovery but a person's one retry
// after an identical failure (store.RecoveredAttemptOutcome). checkpoint is the
// stop that stays on the order: marked answered by a person's recovery, and
// unchanged by a mechanical one.
func writeRecoveredWorkOrder(ctx context.Context, tx pgx.Tx, id string, now time.Time, queueTimeout time.Duration, direction, timeoutText, outcome string, count int, window time.Time, checkpoint *core.WorkOrderCheckpoint) (core.WorkOrder, error) {
	var windowValue any
	if !window.IsZero() {
		windowValue = window
	}
	return scanWorkOrder(tx.QueryRow(ctx, `UPDATE work_orders SET state='queued',claimant_id='',session_id='',attempt_id='',client_token_hash='',agent='',model='',worker_id='',lease_expires_at=NULL,model_enforcement='',execution_started_at=NULL,execution_deadline=NULL,last_attempt_outcome=$9,retry_suppressed=false,retry_suppression_reason='',automatic_retry_count=0,next_retry_at=NULL,queue_entered_at=$1,queue_deadline=$2,redispatch_count=redispatch_count+1,operator_direction=$3,`+clearExecutionPinsSQL+`,execution_timeout=$4,automatic_recovery_count=$7,automatic_recovery_window_started_at=$8,next_automatic_recovery_at=NULL,checkpoint=$10,updated_at=$1 WHERE workspace_id=$5 AND id=$6 AND state IN ('queued','stale','timed_out') RETURNING `+workOrderColumns,
		now, now.Add(queueTimeout), direction, timeoutText, workspace(ctx), id, count, windowValue, outcome, checkpointJSON(checkpoint)))
}

func writeRedispatchedWorkOrder(ctx context.Context, tx pgx.Tx, id string, now time.Time, queueTimeout time.Duration, count int, window time.Time, clearExhaustion bool, checkpoint *core.WorkOrderCheckpoint) (core.WorkOrder, error) {
	var windowValue any
	if !window.IsZero() {
		windowValue = window
	}
	clear := "retry_suppression_reason"
	suppressed := "retry_suppressed"
	if clearExhaustion {
		clear = `CASE WHEN retry_suppression_reason='automatic recovery exhausted' THEN '' ELSE retry_suppression_reason END`
		suppressed = `CASE WHEN retry_suppression_reason='automatic recovery exhausted' THEN false ELSE retry_suppressed END`
	}
	return scanWorkOrder(tx.QueryRow(ctx, `UPDATE work_orders SET state='queued', claimant_id='',
		session_id='', client_token_hash='', agent='', model='', worker_id='', lease_expires_at=NULL, model_enforcement='',
		`+clearExecutionPinsSQL+`,
		queue_entered_at=$1, queue_deadline=$2, execution_started_at=NULL,
		execution_deadline=NULL, redispatch_count=redispatch_count+1, progress='',
		automatic_recovery_count=$5, automatic_recovery_window_started_at=$6, next_automatic_recovery_at=NULL,
		retry_suppression_reason=`+clear+`, retry_suppressed=`+suppressed+`, checkpoint=$7, updated_at=$1
		WHERE workspace_id=$3 AND id=$4 RETURNING `+workOrderColumns,
		now, now.Add(queueTimeout), workspace(ctx), id, count, windowValue, checkpointJSON(checkpoint)))
}

func (s *Store) applyAutomaticRecoveryTx(ctx context.Context, tx pgx.Tx, taskID string, now time.Time) (int, error) {
	policy, queueTimeout, err := readClockPolicyTx(ctx, tx)
	if err != nil {
		return 0, err
	}
	q := s.queries.WithTx(tx)
	taskRow, err := q.GetTask(ctx, db.GetTaskParams{ID: taskID, WorkspaceID: workspace(ctx)})
	if err != nil {
		return 0, err
	}
	task := taskFromDB(taskRow)
	rows, err := tx.Query(ctx, "SELECT "+clockWorkOrderColumns+" FROM work_orders WHERE workspace_id=$1 AND task_id=$2 FOR UPDATE", workspace(ctx), taskID)
	if err != nil {
		return 0, err
	}
	var orders []core.WorkOrder
	for rows.Next() {
		order, scanErr := scanWorkOrder(rows)
		if scanErr != nil {
			rows.Close()
			return 0, scanErr
		}
		orders = append(orders, order)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	rows.Close()
	planGateRiskOrderID, err := planGateRiskOrderIDTx(ctx, tx, task)
	if err != nil {
		return 0, err
	}
	requested, err := planRevisionAttemptsTx(ctx, tx, taskID, orders)
	if err != nil {
		return 0, err
	}
	sort.Slice(orders, func(i, j int) bool {
		if !orders[i].QueueEnteredAt.Equal(orders[j].QueueEnteredAt) {
			return orders[i].QueueEnteredAt.Before(orders[j].QueueEnteredAt)
		}
		return orders[i].ID < orders[j].ID
	})
	acted := 0
	for _, order := range orders {
		order.RecoveryRefusal = ""
		if refusal := store.WorkOrderRecoveryRefusal(task, order, orders); refusal != nil {
			order.RecoveryRefusal = refusal.Error()
		}
		if store.AnsweredAuthorityCandidate(task, order) {
			recovered, recoverErr := s.recoverAnsweredAuthorityTx(ctx, tx, q, task, order, queueTimeout, now)
			if recoverErr != nil {
				return acted, recoverErr
			}
			if recovered {
				acted++
			}
			continue
		}
		decision := store.DecideAutomaticRecoveryAtPlanGate(policy, task, store.AutomaticRecoveryDecisionOrder(order, requested), planGateRiskOrderID, now)
		switch decision.Kind {
		case store.AutomaticRecoverySchedule:
			store.ScheduleAutomaticRecovery(&order, decision)
			var window any
			if !order.AutomaticRecoveryWindowStartedAt.IsZero() {
				window = order.AutomaticRecoveryWindowStartedAt
			}
			if _, err = tx.Exec(ctx, `UPDATE work_orders SET next_automatic_recovery_at=$1,automatic_recovery_count=$2,automatic_recovery_window_started_at=$3,updated_at=$4 WHERE workspace_id=$5 AND id=$6`, order.NextAutomaticRecoveryAt, order.AutomaticRecoveryCount, window, now, workspace(ctx), order.ID); err != nil {
				return acted, err
			}
		case store.AutomaticRecoveryExhausted:
			if _, err = tx.Exec(ctx, `UPDATE work_orders SET retry_suppressed=true,retry_suppression_reason=$1,updated_at=$2 WHERE workspace_id=$3 AND id=$4`, core.AutomaticRecoveryExhaustedReason, now, workspace(ctx), order.ID); err != nil {
				return acted, err
			}
			eventCtx := store.WithActor(ctx, store.SystemActor("queue:"+order.JobID))
			if err = insertEvent(eventCtx, q, core.Event{TaskID: order.TaskID, JobID: order.JobID, Kind: "work_order.recovery_exhausted", Payload: core.JSONPayload(map[string]any{
				"work_order_id": order.ID, "recovery_count": decision.Number, "window_started_at": decision.WindowStartedAt, "reason": core.AutomaticRecoveryExhaustedReason, "last_failure_message": order.LastFailureMessage,
			}), At: now}); err != nil {
				return acted, err
			}
		case store.AutomaticRecoveryRecover, store.AutomaticRecoveryRedispatch:
			updated, actErr := s.actAutomaticRecoveryTx(ctx, tx, q, order, decision, queueTimeout, now, policy)
			if actErr != nil {
				return acted, actErr
			}
			if updated.State == core.WorkOrderQueued {
				acted++
			}
		}
	}
	return acted, nil
}

// planGateRiskOrderIDTx resolves, inside the clock's per-task transaction,
// the risk order the decision may act for while the task waits at its plan
// approval gate: the open risk order of the task's latest plan version, which
// the gate holds (component-work-orders invariant 46).
func planGateRiskOrderIDTx(ctx context.Context, tx pgx.Tx, task core.Task) (string, error) {
	if !store.PlanGateRiskTask(task) {
		return "", nil
	}
	gate := 0
	if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(s.version),0) FROM task_specs s JOIN tasks t ON t.id=s.task_id
		WHERE s.task_id=$1 AND t.workspace_id=$2`, task.ID, workspace(ctx)).Scan(&gate); err != nil {
		return "", err
	}
	orders, err := taskRiskOrdersTx(ctx, tx, workspace(ctx), task.ID)
	if err != nil {
		return "", err
	}
	return store.PlanGateRiskOrderID(task, orders, gate), nil
}

func (s *Store) actAutomaticRecoveryTx(ctx context.Context, tx pgx.Tx, q *db.Queries, order core.WorkOrder, decision store.AutomaticRecoveryDecision, queueTimeout time.Duration, now time.Time, policy config.RecoveryPolicy) (core.WorkOrder, error) {
	requestID := store.AutomaticRecoveryRequestID(order.ID, order.RedispatchCount)
	var duplicate bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM work_order_recoveries WHERE workspace_id=$1 AND work_order_id=$2 AND request_id=$3)`, workspace(ctx), order.ID, requestID).Scan(&duplicate); err != nil {
		return core.WorkOrder{}, err
	}
	if duplicate {
		return order, nil
	}
	count, window := store.StampAutomaticRecovery(&order, policy, now)
	var updated core.WorkOrder
	var err error
	kind := "work_order.recovered"
	command := core.WorkOrderCmdRecover
	reason := core.AutomaticRecoveryReason
	if decision.Kind == store.AutomaticRecoveryRedispatch {
		updated, err = writeRedispatchedWorkOrder(ctx, tx, order.ID, now, queueTimeout, count, window, true, order.Checkpoint)
		kind = "work_order.redispatched"
		command = core.WorkOrderCmdRedispatch
	} else {
		if order.State == core.WorkOrderQueued {
			command = ""
			kind = "work_order.redispatched"
		}
		updated, err = writeRecoveredWorkOrder(ctx, tx, order.ID, now, queueTimeout, "", order.ExecutionTimeoutText, "", count, window, order.Checkpoint)
	}
	if err != nil {
		return core.WorkOrder{}, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO work_order_recoveries (workspace_id,work_order_id,request_id,created_at) VALUES ($1,$2,$3,$4)`, workspace(ctx), order.ID, requestID, now); err != nil {
		return core.WorkOrder{}, err
	}
	if updated.Stage == core.StageImplement {
		if err = repinTaskDesignContextTx(ctx, tx, q, workspace(ctx), updated.TaskID, now); err != nil {
			return core.WorkOrder{}, err
		}
	}
	if _, err = tx.Exec(ctx, `UPDATE jobs SET state='pending',started_at=NULL,ended_at=NULL,updated_at=$1 WHERE id=$2`, now, updated.JobID); err != nil {
		return core.WorkOrder{}, err
	}
	if err = refreshTaskActivityColumns(ctx, tx, updated.TaskID); err != nil {
		return core.WorkOrder{}, err
	}
	eventCtx := store.WithActor(ctx, store.SystemActor("queue:"+updated.JobID))
	payload := map[string]any{
		"work_order_id": updated.ID, "prior_state": order.State, "new_state": updated.State, "command": command,
		"reason": reason, "request_id": requestID, "automatic": true, "recovery_number": count,
		"window_started_at": window, "next_automatic_recovery_at": store.NextAutomaticRecoveryRecord(policy, count, now),
	}
	if err = insertEvent(eventCtx, q, core.Event{TaskID: updated.TaskID, JobID: updated.JobID, Kind: kind, Payload: core.JSONPayload(payload), At: now}); err != nil {
		return core.WorkOrder{}, err
	}
	if decision.Kind == store.AutomaticRecoveryRedispatch {
		if err = retireWorkOrderSiblingsTx(ctx, tx, q, workspace(ctx), updated, "superseded by stale redispatch", now, false); err != nil {
			return core.WorkOrder{}, err
		}
	}
	return updated, nil
}

func clockPolicyBound(ctx context.Context, s *Store) (int, error) {
	policy, _, err := s.readClockPolicy(ctx)
	if err != nil {
		return 0, fmt.Errorf("read recovery policy: %w", err)
	}
	return policy.AutomaticRecoveries, nil
}
