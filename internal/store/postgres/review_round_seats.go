package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// ListReviewRoundSeats returns the selected workspace's review round seat
// records for a task, ordered by round (feature-review-seat-minimum RS-2).
func (s *Store) ListReviewRoundSeats(ctx context.Context, taskID string) ([]store.ReviewRoundSeats, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListReviewRoundSeats")
	return reviewRoundSeatsTx(ctx, s.boundary, workspace(ctx), taskID)
}

func reviewRoundSeatsTx(ctx context.Context, q boundaryQuerier, workspaceID, taskID string) ([]store.ReviewRoundSeats, error) {
	rows, err := q.Query(ctx, `SELECT task_id,review_round,seat_count,seat_count_source,minimum_seat_count,implementation_work_order_id,carried_seats,created_at
		FROM review_round_seats WHERE workspace_id=$1 AND task_id=$2 ORDER BY review_round`, workspaceID, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	records := []store.ReviewRoundSeats{}
	for rows.Next() {
		var record store.ReviewRoundSeats
		var carriedJSON []byte
		if err = rows.Scan(&record.TaskID, &record.ReviewRound, &record.SeatCount, &record.SeatCountSource, &record.MinimumSeatCount, &record.ImplementationWorkOrderID, &carriedJSON, &record.CreatedAt); err != nil {
			return nil, err
		}
		if len(carriedJSON) > 0 {
			if err = json.Unmarshal(carriedJSON, &record.CarriedSeats); err != nil {
				return nil, err
			}
		}
		record.CreatedAt = record.CreatedAt.UTC()
		records = append(records, record)
	}
	return records, rows.Err()
}

func reviewRoundSeatsExistTx(ctx context.Context, q boundaryQuerier, workspaceID, taskID string, round int) (bool, error) {
	var exists bool
	err := q.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM review_round_seats WHERE workspace_id=$1 AND task_id=$2 AND review_round=$3)`, workspaceID, taskID, round).Scan(&exists)
	return exists, err
}

// approvedPlannedSeatsTx mirrors GetApprovedSpecVersion: the newest approved
// plan version's review_seats.
func approvedPlannedSeatsTx(ctx context.Context, q boundaryQuerier, workspaceID, taskID string) (*int, error) {
	var planned *int
	err := q.QueryRow(ctx, `SELECT s.review_seats FROM task_specs s JOIN tasks t ON t.id=s.task_id
		WHERE s.task_id=$1 AND t.workspace_id=$2 AND s.approved ORDER BY s.version DESC LIMIT 1`, taskID, workspaceID).Scan(&planned)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return planned, err
}

// checkReviewRoundSeatsTx revalidates caller-resolved seats against the
// stored setup, approved plan count, and records read in the transaction.
func checkReviewRoundSeatsTx(ctx context.Context, q boundaryQuerier, workspaceID string, task core.Task, seats store.ReviewRoundSeatResolution, orders []core.WorkOrder) error {
	planned, err := approvedPlannedSeatsTx(ctx, q, workspaceID, task.ID)
	if err != nil {
		return err
	}
	records, err := reviewRoundSeatsTx(ctx, q, workspaceID, task.ID)
	if err != nil {
		return err
	}
	risk := 0
	if task.SetupContract.Risk.Enforcing() {
		ratings, err := listRiskRatings(ctx, q, task.ID)
		if err != nil {
			return err
		}
		risk = store.RiskSeatCount(task, ratings)
	}
	if err := store.CheckReviewRoundSeats(seats, task.SetupContract, planned, risk, records, len(orders)); err != nil {
		return err
	}
	if len(seats.CarriedSeats) > 0 {
		coverage, err := listSeatApprovalCoverageTx(ctx, q, workspaceID, task.ID)
		if err != nil {
			return err
		}
		if err := store.CheckReviewRoundCarriedSeats(seats, orders, coverage); err != nil {
			return err
		}
	}
	return nil
}

func insertReviewRoundSeatsTx(ctx context.Context, q boundaryQuerier, workspaceID string, record store.ReviewRoundSeats) error {
	if err := record.Validate(); err != nil {
		return err
	}
	carried := record.CarriedSeats
	if carried == nil {
		carried = []core.CarriedSeatApproval{}
	}
	_, err := q.Exec(ctx, `INSERT INTO review_round_seats (workspace_id,task_id,review_round,seat_count,seat_count_source,minimum_seat_count,implementation_work_order_id,carried_seats,created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`, workspaceID, record.TaskID, record.ReviewRound, record.SeatCount, record.SeatCountSource, record.MinimumSeatCount, record.ImplementationWorkOrderID, core.JSONPayload(carried), record.CreatedAt)
	return err
}

// ListSeatApprovalCoverage returns per-seat approval coverage rows for a task.
func (s *Store) ListSeatApprovalCoverage(ctx context.Context, taskID string) ([]core.SeatApprovalCoverage, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListSeatApprovalCoverage")
	return listSeatApprovalCoverageTx(ctx, s.boundary, workspace(ctx), taskID)
}

func listSeatApprovalCoverageTx(ctx context.Context, q boundaryQuerier, workspaceID, taskID string) ([]core.SeatApprovalCoverage, error) {
	rows, err := q.Query(ctx, `SELECT workspace_id,task_id,seat_index,review_round,approved_head_sha,covered_paths,review_work_order_id,updated_at
		FROM review_seat_coverage WHERE workspace_id=$1 AND task_id=$2 ORDER BY seat_index`, workspaceID, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []core.SeatApprovalCoverage{}
	for rows.Next() {
		var cov core.SeatApprovalCoverage
		var pathsJSON []byte
		if err = rows.Scan(&cov.WorkspaceID, &cov.TaskID, &cov.SeatIndex, &cov.ReviewRound, &cov.ApprovedHeadSHA, &pathsJSON, &cov.ReviewWorkOrderID, &cov.UpdatedAt); err != nil {
			return nil, err
		}
		if len(pathsJSON) > 0 {
			if err = json.Unmarshal(pathsJSON, &cov.CoveredPaths); err != nil {
				return nil, err
			}
		}
		cov.UpdatedAt = cov.UpdatedAt.UTC()
		out = append(out, cov)
	}
	return out, rows.Err()
}

func upsertSeatApprovalCoverageTx(ctx context.Context, q boundaryQuerier, workspaceID string, cov core.SeatApprovalCoverage, isDelta bool) error {
	var existingPaths []string
	if isDelta {
		var raw []byte
		err := q.QueryRow(ctx, `SELECT covered_paths FROM review_seat_coverage WHERE workspace_id=$1 AND task_id=$2 AND seat_index=$3`,
			workspaceID, cov.TaskID, cov.SeatIndex).Scan(&raw)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &existingPaths); err != nil {
				return err
			}
		}
	}
	merged := store.MergeCoveredPaths(existingPaths, cov.CoveredPaths)
	if merged == nil {
		merged = []string{}
	}
	_, err := q.Exec(ctx, `INSERT INTO review_seat_coverage (workspace_id,task_id,seat_index,review_round,approved_head_sha,covered_paths,review_work_order_id,updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
		ON CONFLICT (workspace_id,task_id,seat_index) DO UPDATE SET
			review_round=EXCLUDED.review_round,
			approved_head_sha=EXCLUDED.approved_head_sha,
			covered_paths=EXCLUDED.covered_paths,
			review_work_order_id=EXCLUDED.review_work_order_id,
			updated_at=EXCLUDED.updated_at`,
		workspaceID, cov.TaskID, cov.SeatIndex, cov.ReviewRound, cov.ApprovedHeadSHA, core.JSONPayload(merged), cov.ReviewWorkOrderID, cov.UpdatedAt.UTC())
	return err
}

func deleteSeatApprovalCoverageTx(ctx context.Context, q boundaryQuerier, workspaceID, taskID string, seatIndex int) error {
	_, err := q.Exec(ctx, `DELETE FROM review_seat_coverage WHERE workspace_id=$1 AND task_id=$2 AND seat_index=$3`, workspaceID, taskID, seatIndex)
	return err
}

func clearSeatApprovalCoverageTx(ctx context.Context, q boundaryQuerier, workspaceID, taskID string) error {
	_, err := q.Exec(ctx, `DELETE FROM review_seat_coverage WHERE workspace_id=$1 AND task_id=$2`, workspaceID, taskID)
	return err
}

// policyHandoffSeatInputsTx loads PlanTaskPolicyChange's seat inputs inside
// the policy-change transaction.
func policyHandoffSeatInputsTx(ctx context.Context, tx pgx.Tx, q *db.Queries, workspaceID string, task core.Task) (store.PolicyHandoffSeatInputs, error) {
	taskID := task.ID
	rows, err := q.ListEvents(ctx, db.ListEventsParams{TaskID: nullableText(taskID), WorkspaceID: workspaceID})
	if err != nil {
		return store.PolicyHandoffSeatInputs{}, err
	}
	events := make([]core.Event, len(rows))
	for i := range rows {
		events[i] = eventFromDB(rows[i])
	}
	records, err := reviewRoundSeatsTx(ctx, tx, workspaceID, taskID)
	if err != nil {
		return store.PolicyHandoffSeatInputs{}, err
	}
	planned, err := approvedPlannedSeatsTx(ctx, tx, workspaceID, taskID)
	if err != nil {
		return store.PolicyHandoffSeatInputs{}, err
	}
	ratings, err := listRiskRatings(ctx, tx, taskID)
	if err != nil {
		return store.PolicyHandoffSeatInputs{}, err
	}
	inputs := store.PolicyHandoffSeatInputs{Events: events, Records: records, PlannedSeatCount: planned, RiskRatings: ratings}
	// Risk orders are read only for an enforcing task (component-risk-review
	// invariant 13).
	if store.RiskRoundHoldApplies(task) {
		if inputs.RiskOrders, err = taskRiskOrdersTx(ctx, tx, workspaceID, taskID); err != nil {
			return store.PolicyHandoffSeatInputs{}, err
		}
	}
	return inputs, nil
}

// errReviewSeatAdditionCollision marks a duplicate ledger key: a concurrent
// request with the same workspace and request_id committed first.
var errReviewSeatAdditionCollision = errors.New("review seat addition request collided")

// AddReviewSeatsCommand adds operator seats to the latest open review round
// (feature-review-seat-minimum RS-5). The request advisory lock and the
// ledger read come first, then lockWorkOrderTaskTx, the lock
// AcceptReviewDecisionCommand takes first, so an addition and a final verdict
// serialize. Members, record, ledger row, and events commit together.
func (s *Store) AddReviewSeatsCommand(ctx context.Context, lease taskops.TaskLease, request store.ReviewSeatAdditionRequest) (store.ReviewSeatAdditionResult, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "AddReviewSeatsCommand")
	if err := request.Validate(); err != nil {
		return store.ReviewSeatAdditionResult{}, err
	}
	actor, err := store.RequireReviewSeatOperator(ctx)
	if err != nil {
		return store.ReviewSeatAdditionResult{}, err
	}
	if !lease.ValidForCommand(request.TaskID, string(core.WorkOrderCmdCreate)) {
		return store.ReviewSeatAdditionResult{}, fmt.Errorf("review seat addition requires a valid taskops lease")
	}
	workspaceID := workspace(ctx)
	var result store.ReviewSeatAdditionResult
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", "conveyor:review-seat-addition-request:"+workspaceID+":"+request.RequestID); err != nil {
			return err
		}
		prior, found, err := reviewSeatAdditionTx(ctx, tx, workspaceID, request.RequestID)
		if err != nil {
			return err
		}
		if found {
			result, err = store.ReviewSeatAdditionReplay(prior, request)
			return err
		}
		if err = lockWorkOrderTaskTx(ctx, tx, workspaceID, request.TaskID); err != nil {
			return err
		}
		taskRow, err := q.GetTask(ctx, db.GetTaskParams{ID: request.TaskID, WorkspaceID: workspaceID})
		if err != nil {
			return notFound(err, "task %s", request.TaskID)
		}
		orders, err := taskReviewOrdersTx(ctx, tx, workspaceID, request.TaskID)
		if err != nil {
			return err
		}
		rows, err := q.ListEvents(ctx, db.ListEventsParams{TaskID: nullableText(request.TaskID), WorkspaceID: workspaceID})
		if err != nil {
			return err
		}
		events := make([]core.Event, len(rows))
		for i := range rows {
			events[i] = eventFromDB(rows[i])
		}
		records, err := reviewRoundSeatsTx(ctx, tx, workspaceID, request.TaskID)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		plan, err := store.PlanReviewSeatAddition(store.ReviewSeatAdditionInputs{Workspace: workspaceID, Task: taskFromDB(taskRow), Orders: orders, Events: events,
			Records: records, Request: request, ActorID: actor.ID, Now: now})
		if err != nil {
			return err
		}
		if err = applyReviewSeatAdditionTx(ctx, tx, q, workspaceID, plan); err != nil {
			return err
		}
		result = plan.Result
		return nil
	})
	if !errors.Is(err, errReviewSeatAdditionCollision) {
		return result, err
	}
	// The colliding transaction rolled back with nothing written; the
	// committed row decides between replay and conflict.
	err = s.inTx(ctx, func(tx pgx.Tx, _ *db.Queries) error {
		prior, found, readErr := reviewSeatAdditionTx(ctx, tx, workspaceID, request.RequestID)
		if readErr != nil {
			return readErr
		}
		if !found {
			return fmt.Errorf("review seat addition request %s collided without a committed row", request.RequestID)
		}
		result, readErr = store.ReviewSeatAdditionReplay(prior, request)
		return readErr
	})
	return result, err
}

func reviewSeatAdditionTx(ctx context.Context, q boundaryQuerier, workspaceID, requestID string) (store.ReviewSeatAddition, bool, error) {
	var row store.ReviewSeatAddition
	err := q.QueryRow(ctx, `SELECT request_id,task_id,review_round,prior_seat_count,seat_count,reason,actor_id,created_at
		FROM review_seat_additions WHERE workspace_id=$1 AND request_id=$2`, workspaceID, requestID).
		Scan(&row.RequestID, &row.TaskID, &row.ReviewRound, &row.PriorSeatCount, &row.SeatCount, &row.Reason, &row.ActorID, &row.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.ReviewSeatAddition{}, false, nil
	}
	if err != nil {
		return store.ReviewSeatAddition{}, false, err
	}
	row.CreatedAt = row.CreatedAt.UTC()
	return row, true, nil
}

// insertReviewSeatAdditionTx inserts the ledger row; a duplicate key becomes
// errReviewSeatAdditionCollision so the caller can read the committed row.
func insertReviewSeatAdditionTx(ctx context.Context, q boundaryQuerier, workspaceID string, row store.ReviewSeatAddition) error {
	_, err := q.Exec(ctx, `INSERT INTO review_seat_additions (workspace_id,request_id,task_id,review_round,prior_seat_count,seat_count,reason,actor_id,created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`, workspaceID, row.RequestID, row.TaskID, row.ReviewRound, row.PriorSeatCount, row.SeatCount, row.Reason, row.ActorID, row.CreatedAt)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return errReviewSeatAdditionCollision
	}
	return err
}

func taskReviewOrdersTx(ctx context.Context, tx pgx.Tx, workspaceID, taskID string) ([]core.WorkOrder, error) {
	rows, err := tx.Query(ctx, "SELECT "+workOrderColumns+" FROM work_orders WHERE workspace_id=$1 AND task_id=$2 AND stage='review' ORDER BY review_round, review_seat", workspaceID, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []core.WorkOrder
	for rows.Next() {
		order, scanErr := scanWorkOrder(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		result = append(result, order)
	}
	return result, rows.Err()
}

// insertReviewSeatAdditionOrderTx inserts one queued, content-free seat order
// with the same column set CreateReviewRoundCommand writes.
func insertReviewSeatAdditionOrderTx(ctx context.Context, tx pgx.Tx, workspaceID string, order core.WorkOrder) error {
	digest, err := persistGovernanceSnapshot(ctx, tx, workspaceID, order.GovernanceSnapshot)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO work_orders (
		id, workspace_id, task_id, job_id, stage, state, claimant_id,
		session_id, client_token_hash, agent, model, worker_id, lease_expires_at,
		review_round, review_seat, required_model, required_harness, required_harness_config, execution_timeout, model_enforcement,
		reason_code, review_kind, review_scope, baseline_sha, head_sha, verification_context_id,
		queue_entered_at, queue_deadline, execution_started_at, execution_deadline,
		last_attempt_outcome, last_failure_message, last_failure_exit_status, last_failure_at,
		automatic_retry_count, next_retry_at, retry_suppressed,
		redispatch_count, progress, cost_usd, tokens_in, tokens_out,
		usage_reported, self_reported, created_at, updated_at, served_requirement_snapshot, governance_snapshot_digest
	) VALUES ($1,$2,$3,$4,$5,$6,'','','','','','',NULL,$7,$8,$9,$10,$11,$12,'',$13,$14,$15,$16,$17,$23,$18,$19,NULL,NULL,'','',NULL,NULL,0,NULL,false,0,'',0,0,0,false,false,$20,$20,$21,$22)`,
		order.ID, workspaceID, order.TaskID, order.JobID, core.StageReview, order.State,
		order.ReviewRound, order.ReviewSeat, order.RequiredModel, order.RequiredHarness,
		harnessSnapshotJSON(order.RequiredHarnessConfig), order.ExecutionTimeoutText,
		order.ReasonCode, order.ReviewKind, order.ReviewScope, order.BaselineSHA, order.HeadSHA,
		order.QueueEnteredAt, order.QueueDeadline, order.CreatedAt, servedRequirementSnapshotJSON(order.ServedRequirementSnapshot), digest, order.VerificationContextID)
	if err != nil {
		return err
	}
	return writeFailedPolishTx(ctx, tx, workspaceID, order)
}

// applyReviewSeatAdditionTx writes one planned addition in the caller's
// transaction, which holds the task lock: the ledger row, the added jobs and
// seat orders, the round record, and the review.seats_added event. The
// operator addition and the seats a raised enforcing tier adds share it.
func applyReviewSeatAdditionTx(ctx context.Context, tx pgx.Tx, q *db.Queries, workspaceID string, plan store.ReviewSeatAdditionPlan) error {
	taskID, now := plan.Ledger.TaskID, plan.Ledger.CreatedAt
	taskRow, err := q.GetTask(ctx, db.GetTaskParams{ID: taskID, WorkspaceID: workspaceID})
	if err != nil {
		return notFound(err, "task %s", taskID)
	}
	if err := refuseUnrecordedPolishFailureTx(ctx, tx, taskFromDB(taskRow), store.ErrReviewRoundNotOpen); err != nil {
		return err
	}
	if err := insertReviewSeatAdditionTx(ctx, tx, workspaceID, plan.Ledger); err != nil {
		return err
	}
	for i, job := range plan.Jobs {
		if err := insertJob(ctx, q, job); err != nil {
			return err
		}
		if err := insertEvent(ctx, q, core.Event{TaskID: taskID, JobID: job.ID, Kind: "job.created", Payload: core.JSONPayload(job), At: now}); err != nil {
			return err
		}
		order := plan.Orders[i]
		order.UpdatedAt = now
		if err := insertReviewSeatAdditionOrderTx(ctx, tx, workspaceID, order); err != nil {
			return err
		}
		if err := insertEvent(ctx, q, core.Event{TaskID: taskID, JobID: job.ID, Kind: "work_order.created", Payload: store.WorkOrderEventPayload(order), At: now}); err != nil {
			return err
		}
	}
	if plan.RecordExists {
		if err := plan.Record.Validate(); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE review_round_seats SET seat_count=$4,seat_count_source=$5 WHERE workspace_id=$1 AND task_id=$2 AND review_round=$3`, workspaceID, taskID, plan.Record.ReviewRound, plan.Record.SeatCount, plan.Record.SeatCountSource); err != nil {
			return err
		}
	} else if err := insertReviewRoundSeatsTx(ctx, tx, workspaceID, plan.Record); err != nil {
		return err
	}
	return insertEvent(ctx, q, core.Event{TaskID: taskID, Kind: "review.seats_added", Payload: core.JSONPayload(plan.Payload), At: now})
}

// addRiskSeatsTx adds the seats an enforcing task's raised tier requires to
// its open review round, inside the transaction of the act that raised the
// tier, which holds the task lock (req-risk-based-review AC-7.2;
// component-review invariant 42). ratings include the act's own rating. A
// replayed act finds its ledger row and adds nothing.
func addRiskSeatsTx(ctx context.Context, tx pgx.Tx, q *db.Queries, workspaceID string, task core.Task, ratings []core.RiskRating, trigger store.RiskSeatTrigger, seats store.RiskSeatSettings) error {
	if !task.SetupContract.Risk.Enforcing() {
		return nil
	}
	orders, err := taskReviewOrdersTx(ctx, tx, workspaceID, task.ID)
	if err != nil {
		return err
	}
	rows, err := q.ListEvents(ctx, db.ListEventsParams{TaskID: nullableText(task.ID), WorkspaceID: workspaceID})
	if err != nil {
		return err
	}
	events := make([]core.Event, len(rows))
	for i := range rows {
		events[i] = eventFromDB(rows[i])
	}
	records, err := reviewRoundSeatsTx(ctx, tx, workspaceID, task.ID)
	if err != nil {
		return err
	}
	plan, add, err := store.PlanRiskSeatAddition(store.RiskSeatAdditionInputs{
		Workspace: workspaceID, Task: task, Orders: orders, Events: events, Records: records, Ratings: ratings, Trigger: trigger,
		WorkspaceReviewSeats: seats.WorkspaceReviewSeats, QueueTimeout: seats.QueueTimeout, Now: time.Now().UTC(),
	})
	if err != nil || !add {
		return err
	}
	if _, found, err := reviewSeatAdditionTx(ctx, tx, workspaceID, plan.Ledger.RequestID); err != nil || found {
		return err
	}
	return applyReviewSeatAdditionTx(ctx, tx, q, workspaceID, plan)
}

// reviewRoundRiskHoldTx refuses a round of head with
// store.ErrReviewRoundHeldByRiskOrder while an enforcing task's risk order for
// that head is open. It reads no risk order unless the task enforces
// (component-risk-review invariant 13).
func reviewRoundRiskHoldTx(ctx context.Context, q boundaryQuerier, workspaceID string, task core.Task, head string) error {
	if !store.RiskRoundHoldApplies(task) {
		return nil
	}
	orders, err := taskRiskOrdersTx(ctx, q, workspaceID, task.ID)
	if err != nil {
		return err
	}
	if held, ok := store.ReviewRoundRiskHold(task, orders, head); ok {
		return store.ReviewRoundHeldError(held)
	}
	return nil
}
