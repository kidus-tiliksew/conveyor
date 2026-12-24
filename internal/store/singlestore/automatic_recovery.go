package singlestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func (s *Store) readClockPolicy(ctx context.Context) (config.RecoveryPolicy, time.Duration, error) {
	var raw string
	err := backendRow(ctx, s.db, `SELECT config_yaml FROM workspaces WHERE id=?`, documentWorkspace(ctx)).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) || raw == "" {
		return config.DefaultRecoveryPolicy(), config.DefaultWorkOrderQueueTimeout, nil
	}
	if err != nil {
		return config.RecoveryPolicy{}, 0, err
	}
	return config.ReadClockPolicy([]byte(raw))
}

func readClockPolicyTx(ctx context.Context, tx *sql.Tx) (config.RecoveryPolicy, time.Duration, error) {
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT config_yaml FROM workspaces WHERE id=?`, documentWorkspace(ctx)).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) || raw == "" {
		return config.DefaultRecoveryPolicy(), config.DefaultWorkOrderQueueTimeout, nil
	}
	if err != nil {
		return config.RecoveryPolicy{}, 0, err
	}
	return config.ReadClockPolicy([]byte(raw))
}

// automaticRecoveryElapsedSQL selects the orders of a queued or running task
// that the shared decision may act on. A stop holds its order until both parts
// of a person's answer are stored. A plain release mirrors
// store.PlainReleaseStop, and the anti-join on the task's own event shard
// leaves out an implement attempt that a plan revision request released
// (req-bounded-automatic-recovery AC-1.1, AC-2.4; DEC-185(1)). The per-task
// transaction decides again on locked rows.
const automaticRecoveryElapsedSQL = ` OR (
			EXISTS (SELECT 1 FROM tasks t WHERE t.workspace_id=work_orders.workspace_id AND t.id=work_orders.task_id AND t.state IN ('queued','running'))
			AND (retry_suppression_reason='' OR retry_suppression_reason='attempt retries exhausted')
			AND (JSON_LENGTH(checkpoint)=0 OR (COALESCE(JSON_EXTRACT_STRING(checkpoint,'answer','actor_id'),'')<>'' AND COALESCE(JSON_EXTRACT_STRING(checkpoint,'answer','at'),'')<>''))
			AND (
				state='timed_out'
				OR (state='queued' AND last_attempt_outcome='expired')
				OR (state='queued' AND retry_suppressed AND retry_suppression_reason='attempt retries exhausted')
				OR (state='queued' AND last_attempt_outcome='released' AND retry_suppressed AND retry_suppression_reason='' AND stage<>'review'
					AND (stage<>'implement' OR NOT EXISTS (SELECT 1 FROM events_columnstore e WHERE e.workspace_id=work_orders.workspace_id
						AND e.event_shard_key=work_orders.task_id AND e.task_id=work_orders.task_id AND e.kind='work_order.plan_revision_requested'
						AND JSON_EXTRACT_STRING(e.payload_json,'work_order_id')=work_orders.id
						AND JSON_EXTRACT_STRING(e.payload_json,'attempt_id')=work_orders.last_attempt_id)))
				OR (state='claimed' AND lease_expires_at IS NOT NULL AND lease_expires_at<=?)
			)
			AND (next_automatic_recovery_at IS NULL OR next_automatic_recovery_at<=?)
		)`

// planGateRiskElapsedSQL selects the tasks of workspace ? whose plan gate
// risk order the shared decision may act on: the risk order of the latest
// plan version of an awaiting_human task at the plan_approval gate whose
// frozen risk mode is enforce, in a recoverable stop (component-work-orders
// invariant 46). It repeats the stop conditions of
// automaticRecoveryElapsedSQL for the order w. The per-task transaction
// decides again on locked rows.
const planGateRiskElapsedSQL = `SELECT DISTINCT w.task_id FROM work_orders w
		JOIN tasks t ON t.workspace_id=w.workspace_id AND t.id=w.task_id
		JOIN risk_orders r ON r.workspace_id=w.workspace_id AND r.task_id=w.task_id AND r.work_order_id=w.id
		WHERE w.workspace_id=? AND w.stage='risk'
			AND t.state='awaiting_human' AND t.gate_kind='plan_approval'
			AND COALESCE(JSON_EXTRACT_STRING(t.setup_contract,'risk','mode'),'')='enforce'
			AND r.plan_version>0
			AND EXISTS (SELECT 1 FROM task_specs s WHERE s.workspace_id=r.workspace_id AND s.task_id=r.task_id AND s.version=r.plan_version)
			AND NOT EXISTS (SELECT 1 FROM task_specs later WHERE later.workspace_id=r.workspace_id AND later.task_id=r.task_id AND later.version>r.plan_version)
			AND (w.retry_suppression_reason='' OR w.retry_suppression_reason='attempt retries exhausted')
			AND (JSON_LENGTH(w.checkpoint)=0 OR (COALESCE(JSON_EXTRACT_STRING(w.checkpoint,'answer','actor_id'),'')<>'' AND COALESCE(JSON_EXTRACT_STRING(w.checkpoint,'answer','at'),'')<>''))
			AND (
				w.state='timed_out'
				OR (w.state='queued' AND w.last_attempt_outcome='expired')
				OR (w.state='queued' AND w.retry_suppressed AND w.retry_suppression_reason='attempt retries exhausted')
				OR (w.state='queued' AND w.last_attempt_outcome='released' AND w.retry_suppressed AND w.retry_suppression_reason='')
				OR (w.state='claimed' AND w.lease_expires_at IS NOT NULL AND w.lease_expires_at<=?)
			)
			AND (w.next_automatic_recovery_at IS NULL OR w.next_automatic_recovery_at<=?)`

// planRevisionAttemptsTx reads, inside the clock's task transaction, the
// released implement attempts of orders that plan revision requests made. It
// reads the task's own event shard, only the request events that name a
// candidate order's last attempt, and it returns a read error instead of a
// partial set (req-bounded-automatic-recovery AC-2.4).
func planRevisionAttemptsTx(ctx context.Context, tx *sql.Tx, taskID string, orders []core.WorkOrder) (store.PlanRevisionAttempts, error) {
	var attempts []string
	for _, order := range orders {
		if store.PlanRevisionReleaseCandidate(order) {
			attempts = append(attempts, order.LastAttemptID)
		}
	}
	if len(attempts) == 0 {
		return nil, nil
	}
	args := []any{documentWorkspace(ctx), taskID, store.PlanRevisionRequestedEventKind}
	for _, attempt := range padStrings(attempts) {
		args = append(args, attempt)
	}
	rows, err := documentRows(ctx, tx, `SELECT COALESCE(JSON_EXTRACT_STRING(payload_json,'work_order_id'),''),COALESCE(JSON_EXTRACT_STRING(payload_json,'attempt_id'),'')
		FROM events_columnstore WHERE workspace_id=? AND event_shard_key=? AND task_id=event_shard_key AND kind=?
		AND JSON_EXTRACT_STRING(payload_json,'attempt_id') IN (`+paddedPlaceholders(len(attempts))+`)`, args...)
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

// planGateRiskOrderIDTx resolves, inside the clock's task transaction, the
// risk order the decision may act for while the task waits at its plan
// approval gate: the open risk order of the task's latest plan version, which
// the gate holds (component-work-orders invariant 46).
func planGateRiskOrderIDTx(ctx context.Context, tx *sql.Tx, task core.Task) (string, error) {
	if !store.PlanGateRiskTask(task) {
		return "", nil
	}
	gate := 0
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(version),0) FROM task_specs WHERE workspace_id=? AND task_id=?`, documentWorkspace(ctx), task.ID).Scan(&gate); err != nil {
		return "", err
	}
	orders, err := taskRiskOrdersTx(ctx, tx, task.ID)
	if err != nil {
		return "", err
	}
	return store.PlanGateRiskOrderID(task, orders, gate), nil
}

// clockOrderRead names a point where the order clock has read a task's orders.
type clockOrderRead int

const (
	// clockOrderReadTransitions is the read behind the deadline transitions.
	clockOrderReadTransitions clockOrderRead = iota
	// clockOrderReadRecovery is the read behind the automatic recovery decision.
	clockOrderReadRecovery
	// clockOrderReadOperator is the read behind a person's recovery or
	// redispatch of an order, or an in-place recovery of a review round.
	clockOrderReadOperator
)

// clockOrderReadObserver is a test-only hook; production callers leave it
// unset. unlockedRead skips the row lock, which is the read the clock used
// before it, so a control test can show its barrier exposes the double append.
type clockOrderReadObserver struct {
	unlockedRead bool
	read         func(clockOrderRead)
}

type clockOrderReadKey struct{}

func observeClockOrderReads(ctx context.Context, obs *clockOrderReadObserver) context.Context {
	return context.WithValue(ctx, clockOrderReadKey{}, obs)
}

func noteClockOrderRead(ctx context.Context, point clockOrderRead) {
	if obs, ok := ctx.Value(clockOrderReadKey{}).(*clockOrderReadObserver); ok && obs.read != nil {
		obs.read(point)
	}
}

// clockOrderLockWait bounds the wait for a task's order rows. It stays below the
// driver's 30-second read timeout, which the server's 30-second lock wait can
// lose to, and which fails the tick with a generic error instead of a retryable
// one. Tests shorten it.
var clockOrderLockWait = 10 * time.Second

// lockClockOrderRowsTx locks the task's order rows before the clock, or a
// recovery that can answer a stop, reads them.
// Holding the task-operation lock doesn't prove the previous holder's order
// write is visible, because its commit spans partitions and can release the
// lock row first (component-persistence invariant 8). A tick that read the rows
// in that gap acted on the image the previous tick replaced, wrote it back, and
// appended the previous tick's events again (component-work-orders invariants
// 47 and 48). A locked read waits for that write, and the plain reads after it
// in this transaction see it.
//
// The order is task operation, order rows, documents (component-persistence
// invariant 7). A wait that runs out returns store.ErrRetryable, which rolls the
// tick's transaction back with nothing written for the deadline alarm's retry.
func lockClockOrderRowsTx(ctx context.Context, tx *sql.Tx, taskID string) error {
	if obs, ok := ctx.Value(clockOrderReadKey{}).(*clockOrderReadObserver); ok && obs.unlockedRead {
		return nil
	}
	lockCtx, cancel := context.WithTimeout(ctx, clockOrderLockWait)
	defer cancel()
	err := func() error {
		rows, err := documentRows(lockCtx, tx, `SELECT id FROM work_orders WHERE workspace_id=? AND task_id=? FOR UPDATE`, documentWorkspace(ctx), taskID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
		}
		return rows.Err()
	}()
	if err != nil && lockCtx.Err() != nil && ctx.Err() == nil {
		return fmt.Errorf("%w: order rows of task %s stayed locked", store.ErrRetryable, taskID)
	}
	return err
}

// recoveryOrderTx reads the order that a recovery or redispatch decides on. It
// locks the task's order rows first. Without that lock, the next recovery can
// still read the stop that the previous one answered, and write its own person
// and time over the first answer.
func recoveryOrderTx(ctx context.Context, tx *sql.Tx, taskID, id string) (core.WorkOrder, error) {
	if err := lockClockOrderRowsTx(ctx, tx, taskID); err != nil {
		return core.WorkOrder{}, err
	}
	o, err := getOrderRow(ctx, tx, id)
	noteClockOrderRead(ctx, clockOrderReadOperator)
	return o, err
}

func (s *Store) applyAutomaticRecoveryTx(ctx context.Context, tx *sql.Tx, taskID string, now time.Time) (int, error) {
	policy, queueTimeout, err := readClockPolicyTx(ctx, tx)
	if err != nil {
		return 0, err
	}
	task, err := scanTask(documentRow(ctx, tx, `SELECT `+taskColumns+` FROM tasks WHERE workspace_id=? AND id=?`, documentWorkspace(ctx), taskID))
	if err != nil {
		return 0, err
	}
	orders, err := s.listTaskOrdersInStatesTx(ctx, tx, taskID)
	if err != nil {
		return 0, err
	}
	noteClockOrderRead(ctx, clockOrderReadRecovery)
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
			recovered, recoverErr := s.recoverAnsweredAuthorityTx(ctx, tx, task, order, queueTimeout, now)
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
			order.UpdatedAt = now
			if err = orderLifecycleWrite(ctx, tx, order); err != nil {
				return acted, err
			}
		case store.AutomaticRecoveryExhausted:
			order.RetrySuppressed = true
			order.RetrySuppressionReason = core.AutomaticRecoveryExhaustedReason
			order.UpdatedAt = now
			if err = orderLifecycleWrite(ctx, tx, order); err != nil {
				return acted, err
			}
			eventCtx := store.WithActor(ctx, store.SystemActor("queue:"+order.JobID))
			if err = taskEvent(eventCtx, tx, core.Event{TaskID: order.TaskID, JobID: order.JobID, Kind: "work_order.recovery_exhausted", Payload: core.JSONPayload(map[string]any{
				"work_order_id": order.ID, "recovery_count": decision.Number, "window_started_at": decision.WindowStartedAt, "reason": core.AutomaticRecoveryExhaustedReason, "last_failure_message": order.LastFailureMessage,
			}), At: now}); err != nil {
				return acted, err
			}
		case store.AutomaticRecoveryRecover, store.AutomaticRecoveryRedispatch:
			updated, actErr := s.actAutomaticRecoveryTx(ctx, tx, order, decision, queueTimeout, now, policy)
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

func (s *Store) actAutomaticRecoveryTx(ctx context.Context, tx *sql.Tx, order core.WorkOrder, decision store.AutomaticRecoveryDecision, queueTimeout time.Duration, now time.Time, policy config.RecoveryPolicy) (core.WorkOrder, error) {
	requestID := store.AutomaticRecoveryRequestID(order.ID, order.RedispatchCount)
	var duplicate int
	if err := documentRow(ctx, tx, `SELECT COUNT(*) FROM work_order_recoveries WHERE workspace_id=? AND work_order_id=? AND request_id=?`, documentWorkspace(ctx), order.ID, requestID).Scan(&duplicate); err != nil {
		return core.WorkOrder{}, err
	}
	if duplicate > 0 {
		return order, nil
	}
	prior := order.State
	count, window := store.StampAutomaticRecovery(&order, policy, now)
	kind := "work_order.recovered"
	command := core.WorkOrderCmdRecover
	if decision.Kind == store.AutomaticRecoveryRedispatch {
		next, err := core.TransitionWorkOrder(order.State, core.WorkOrderCmdRedispatch)
		if err != nil {
			return core.WorkOrder{}, err
		}
		clearOrderClaim(&order)
		order.ClearExecutionPins()
		order.State = next
		order.QueueEnteredAt = now
		order.QueueDeadline = now.Add(queueTimeout)
		order.ExecutionStartedAt = time.Time{}
		order.ExecutionDeadline = time.Time{}
		order.RedispatchCount++
		order.Progress = ""
		order.UpdatedAt = now
		store.ClearAutomaticRecoveryExhaustion(&order)
		kind = "work_order.redispatched"
		command = core.WorkOrderCmdRedispatch
	} else {
		if order.State == core.WorkOrderQueued {
			command = ""
			kind = "work_order.redispatched"
		} else if _, err := core.TransitionWorkOrder(order.State, core.WorkOrderCmdRecover); err != nil {
			return core.WorkOrder{}, err
		}
		clearOrderClaim(&order)
		order.ClearExecutionPins()
		order.State = core.WorkOrderQueued
		order.ExecutionStartedAt = time.Time{}
		order.ExecutionDeadline = time.Time{}
		order.LastAttemptOutcome = ""
		order.RetrySuppressed = false
		order.RetrySuppressionReason = ""
		order.AutomaticRetryCount = 0
		order.NextRetryAt = time.Time{}
		order.QueueEnteredAt = now
		order.QueueDeadline = now.Add(queueTimeout)
		order.RedispatchCount++
		order.OperatorDirection = ""
		order.UpdatedAt = now
	}
	order.AutomaticRecoveryCount = count
	order.AutomaticRecoveryWindowStartedAt = window
	order.NextAutomaticRecoveryAt = time.Time{}
	if err := orderLifecycleWrite(ctx, tx, order); err != nil {
		return core.WorkOrder{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO work_order_recoveries (workspace_id,work_order_id,request_id,created_at) VALUES (?,?,?,?)`, documentWorkspace(ctx), order.ID, requestID, now); err != nil {
		return core.WorkOrder{}, err
	}
	if order.Stage == core.StageImplement {
		if err := repinTaskDesignContextTx(ctx, tx, documentWorkspace(ctx), order.TaskID, now); err != nil {
			return core.WorkOrder{}, err
		}
	}
	if err := resetOrderJob(ctx, tx, order, now); err != nil {
		return core.WorkOrder{}, err
	}
	eventCtx := store.WithActor(ctx, store.SystemActor("queue:"+order.JobID))
	if err := taskEvent(eventCtx, tx, core.Event{TaskID: order.TaskID, JobID: order.JobID, Kind: kind, Payload: core.JSONPayload(map[string]any{
		"work_order_id": order.ID, "prior_state": prior, "new_state": order.State, "command": command,
		"reason": core.AutomaticRecoveryReason, "request_id": requestID, "automatic": true, "recovery_number": count,
		"window_started_at": window, "next_automatic_recovery_at": store.NextAutomaticRecoveryRecord(policy, count, now),
	}), At: now}); err != nil {
		return core.WorkOrder{}, err
	}
	if decision.Kind == store.AutomaticRecoveryRedispatch {
		if err := s.retireOrderSiblingsTx(ctx, tx, order, "superseded by stale redispatch", now, false); err != nil {
			return core.WorkOrder{}, err
		}
	}
	return order, nil
}
