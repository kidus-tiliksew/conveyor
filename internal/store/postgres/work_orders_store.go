package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func (s *Store) CreateSpecVersion(ctx context.Context, spec core.SpecVersion) (core.SpecVersion, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateSpecVersion")
	if err := store.PrepareSpecVersionOrigin(&spec); err != nil {
		return core.SpecVersion{}, err
	}
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		var err error
		spec, err = insertSpecVersionTx(ctx, q, spec)
		return err
	})
	if err != nil {
		return core.SpecVersion{}, err
	}
	return spec, nil
}

func (s *Store) GetLatestSpecVersion(ctx context.Context, taskID string) (core.SpecVersion, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetLatestSpecVersion")
	row, err := s.queries.GetLatestSpecVersion(ctx, db.GetLatestSpecVersionParams{TaskID: taskID, WorkspaceID: workspace(ctx)})
	if errors.Is(err, pgx.ErrNoRows) {
		return core.SpecVersion{}, false, nil
	}
	if err != nil {
		return core.SpecVersion{}, false, err
	}
	spec := specFromDB(row)
	spec.LegacyGate, err = s.legacySpecGateVersion(ctx, taskID, spec.Version)
	return spec, true, err
}

func (s *Store) GetSpecVersion(ctx context.Context, taskID string, version int) (core.SpecVersion, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetSpecVersion")
	var row db.TaskSpec
	err := s.boundary.QueryRow(ctx, `SELECT s.task_id,s.version,s.content,s.acceptance_count,
	s.acceptance,s.decomposition,s.approved,s.created_at,s.approved_at,s.agent,s.model,s.review_seats,s.origin,s.base_commit
FROM task_specs s
JOIN tasks t ON t.id = s.task_id
WHERE s.task_id = $1 AND s.version = $2 AND t.workspace_id = $3`, taskID, version, workspace(ctx)).Scan(
		&row.TaskID, &row.Version, &row.Content, &row.AcceptanceCount, &row.Acceptance,
		&row.Decomposition, &row.Approved, &row.CreatedAt, &row.ApprovedAt, &row.Agent, &row.Model, &row.ReviewSeats,
		&row.Origin, &row.BaseCommit,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return core.SpecVersion{}, false, nil
	}
	if err != nil {
		return core.SpecVersion{}, false, err
	}
	spec := specFromDB(row)
	spec.LegacyGate, err = s.legacySpecGateVersion(ctx, taskID, spec.Version)
	return spec, true, err
}

// GetApprovedSpecVersion returns the newest approved spec version, which is
// the one that governs: approval only ever lands on the newest
// version, so a later unapproved draft is a proposal that has materialized
// nothing and must not displace the blueprint currently in delivery. The
// query is hand-written rather than generated because sqlc cannot parse this
// schema's migration set.
func (s *Store) GetApprovedSpecVersion(ctx context.Context, taskID string) (core.SpecVersion, bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetApprovedSpecVersion")
	var row db.TaskSpec
	err := s.boundary.QueryRow(ctx, `SELECT s.task_id,s.version,s.content,s.acceptance_count,
	s.acceptance,s.decomposition,s.approved,s.created_at,s.approved_at,s.agent,s.model,s.review_seats,s.origin,s.base_commit
FROM task_specs s
JOIN tasks t ON t.id = s.task_id
WHERE s.task_id = $1 AND t.workspace_id = $2 AND s.approved
ORDER BY s.version DESC
LIMIT 1`, taskID, workspace(ctx)).Scan(&row.TaskID, &row.Version, &row.Content,
		&row.AcceptanceCount, &row.Acceptance, &row.Decomposition, &row.Approved,
		&row.CreatedAt, &row.ApprovedAt, &row.Agent, &row.Model, &row.ReviewSeats, &row.Origin, &row.BaseCommit)
	if errors.Is(err, pgx.ErrNoRows) {
		return core.SpecVersion{}, false, nil
	}
	if err != nil {
		return core.SpecVersion{}, false, err
	}
	spec := specFromDB(row)
	spec.LegacyGate, err = s.legacySpecGateVersion(ctx, taskID, spec.Version)
	return spec, true, err
}

func (s *Store) legacySpecGateVersion(ctx context.Context, taskID string, version int) (bool, error) {
	var exists bool
	err := s.boundary.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM legacy_spec_gate_versions
		WHERE workspace_id=$1 AND task_id=$2 AND spec_version=$3
	)`, workspace(ctx), taskID, version).Scan(&exists)
	return exists, err
}

func (s *Store) ApproveSpecVersion(ctx context.Context, taskID string, version int) error {
	ctx = dbmetrics.WithReadLabel(ctx, "ApproveSpecVersion")
	return s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		// The task's operation lock comes first, as every rating write takes
		// it, so the approval's plan rating serializes with the task's other
		// ratings (component-risk-review invariant 17; component-persistence).
		if err := lockWorkOrderTaskTx(ctx, tx, workspace(ctx), taskID); err != nil {
			return err
		}
		return approveSpecVersionTx(ctx, tx, q, taskID, version)
	})
}

func (s *Store) AutoApproveSpecVersionIfUnapproved(ctx context.Context, taskID string, version int, payload map[string]any) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "AutoApproveSpecVersionIfUnapproved")
	var committed bool
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := lockWorkOrderTaskTx(ctx, tx, workspace(ctx), taskID); err != nil {
			return err
		}
		taskRow, err := q.GetTask(ctx, db.GetTaskParams{ID: taskID, WorkspaceID: workspace(ctx)})
		if err != nil {
			return notFound(err, "task %s", taskID)
		}
		task := taskFromDB(taskRow)
		if task.State != core.TaskAwaiting || task.GateKind != core.GateKindPlanApproval {
			return nil
		}
		specRow, err := q.GetLatestSpecVersion(ctx, db.GetLatestSpecVersionParams{TaskID: taskID, WorkspaceID: workspace(ctx)})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		if int(specRow.Version) != version || specRow.Approved {
			return nil
		}
		if err := planApprovalRiskRefusalTx(ctx, tx, q, taskID, version); err != nil {
			return err
		}
		ratings, err := listRiskRatings(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if !store.PlanAutoApproveAllowed(task, version, ratings) {
			return nil
		}
		if _, err := q.ApproveLatestSpecVersion(ctx, db.ApproveLatestSpecVersionParams{
			TaskID: taskID, Version: int32(version), WorkspaceID: workspace(ctx),
		}); err != nil {
			return err
		}
		if err := insertEvent(ctx, q, core.Event{TaskID: taskID, Kind: "spec.version_approved", Payload: core.JSONPayload(map[string]int{"version": version})}); err != nil {
			return err
		}
		if err := insertEvent(ctx, q, core.Event{TaskID: taskID, Kind: "plan.auto_approved", Payload: core.JSONPayload(payload)}); err != nil {
			return err
		}
		if err := finishSpecApprovalTx(ctx, tx, q, taskID); err != nil {
			return err
		}
		committed = true
		return nil
	})
	return committed, err
}

// approveSpecVersionTx approves the latest plan version in a transaction that
// holds the task's operation lock.
func approveSpecVersionTx(ctx context.Context, tx pgx.Tx, q *db.Queries, taskID string, version int) error {
	// Under enforce the approval waits for the version's open risk order
	// and changes nothing; no plan text is read (req-risk-based-review
	// AC-4.8; component-plan-state invariant 10).
	if err := planApprovalRiskRefusalTx(ctx, tx, q, taskID, version); err != nil {
		return err
	}
	if _, err := q.ApproveLatestSpecVersion(ctx, db.ApproveLatestSpecVersionParams{
		TaskID: taskID, Version: int32(version), WorkspaceID: workspace(ctx),
	}); err != nil {
		return err
	}
	if err := insertEvent(ctx, q, core.Event{TaskID: taskID, Kind: "spec.version_approved", Payload: core.JSONPayload(map[string]int{"version": version})}); err != nil {
		return err
	}
	return finishSpecApprovalTx(ctx, tx, q, taskID)
}

// finishSpecApprovalTx applies what every plan approval does after its version
// is approved, in the approving transaction.
func finishSpecApprovalTx(ctx context.Context, tx pgx.Tx, q *db.Queries, taskID string) error {
	if err := approvePlanStateTx(ctx, tx, q, taskID); err != nil {
		return err
	}
	// An approval can make a risk agent rating of this version count, so
	// a tier that reaches high cancels the open risk orders in the same
	// transaction (req-risk-based-review AC-4.3, AC-12.3).
	return cancelRiskOrdersIfHighTx(ctx, tx, q, taskID, time.Now().UTC())
}

func (s *Store) ListWorkOrdersForTasks(ctx context.Context, taskIDs []string) ([]core.WorkOrder, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListWorkOrdersForTasks")
	if len(taskIDs) == 0 {
		return []core.WorkOrder{}, nil
	}
	return s.listWorkOrdersForTasks(ctx, taskIDs)
}

const governanceSnapshotContentSQL = `(SELECT gs.content FROM governance_snapshots gs WHERE gs.workspace_id = work_orders.workspace_id AND gs.digest = work_orders.governance_snapshot_digest)`

// clockWorkOrderColumns is workOrderColumns without the served-requirement
// and governance snapshot bodies. It keeps governance_snapshot_digest, so a
// lifecycle read or event carries the pin identity without its body.
var clockWorkOrderColumns = strings.Replace(workOrderColumns, "served_requirement_snapshot, governance_snapshot_digest, "+governanceSnapshotContentSQL+" AS governance_snapshot", "NULL::jsonb, governance_snapshot_digest, NULL::jsonb", 1)

const workOrderColumns = `id, task_id, job_id, stage, state, claimant_id,
session_id, attempt_id, client_token_hash, agent, model, worker_id, lease_expires_at,
				review_round, review_seat, required_model, required_harness, required_effort, required_harness_config, execution_timeout, model_enforcement,
				reason_code, review_kind, review_scope, baseline_sha, head_sha, verification_context_id,
COALESCE(polish_failure_review_enabled, false), COALESCE(failed_polish_context_id, ''), COALESCE(failed_polish_feedback, ''),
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

func persistGovernanceSnapshot(ctx context.Context, tx pgx.Tx, workspaceID string, snapshot *core.GovernanceSnapshot) (any, error) {
	digest, content := store.EncodeGovernanceSnapshot(snapshot)
	if digest == "" {
		return nil, nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO governance_snapshots (workspace_id, digest, content) VALUES ($1, $2, $3::jsonb) ON CONFLICT (workspace_id, digest) DO NOTHING`, workspaceID, digest, content)
	if err != nil {
		return nil, err
	}
	return digest, nil
}

func checkpointJSON(checkpoint *core.WorkOrderCheckpoint) any {
	if checkpoint == nil {
		return json.RawMessage(`{}`)
	}
	return core.JSONPayload(checkpoint)
}

// writeOrderUsageTelemetryTx writes the migration 199 usage columns beside a
// created order's insert, and only when one is set. A new order normally
// carries none, so the insert names no column newer than the oldest schema a
// migration fixture creates an order in (component-persistence).
func writeOrderUsageTelemetryTx(ctx context.Context, tx pgx.Tx, order core.WorkOrder) error {
	if !order.CostReported && order.CacheReadTokens == 0 && order.CacheWriteTokens == 0 && order.ResolvedModel == "" {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE work_orders SET cost_reported=$3, cache_read_tokens=$4, cache_write_tokens=$5, resolved_model=$6 WHERE workspace_id=$1 AND id=$2`,
		workspace(ctx), order.ID, order.CostReported, order.CacheReadTokens, order.CacheWriteTokens, order.ResolvedModel)
	return err
}

// writeFailedPolishTx stores the failed polish values of an order this
// transaction wrote, with the context the order cites. Every other order keeps
// NULL in the three columns, so its insert does not name them.
func writeFailedPolishTx(ctx context.Context, tx pgx.Tx, workspaceID string, order core.WorkOrder) error {
	if !order.PolishFailureReviewEnabled && order.FailedPolishContextID == "" {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE work_orders SET polish_failure_review_enabled=NULLIF($3::boolean,false), failed_polish_context_id=NULLIF($4,''), failed_polish_feedback=NULLIF($5,''), verification_context_id=$6 WHERE workspace_id=$1 AND id=$2`,
		workspaceID, order.ID, order.PolishFailureReviewEnabled, order.FailedPolishContextID, order.FailedPolishFeedback, order.VerificationContextID)
	return err
}

func (s *Store) CreateWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, order core.WorkOrder) error {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateWorkOrderCommand")
	if !lease.ValidForCommand(order.TaskID, string(core.WorkOrderCmdCreate)) {
		return fmt.Errorf("work-order create requires a valid taskops lease")
	}
	if order.CreatedAt.IsZero() {
		order.CreatedAt = time.Now().UTC()
	}
	if order.QueueEnteredAt.IsZero() {
		order.QueueEnteredAt = order.CreatedAt
	}
	if order.QueueDeadline.IsZero() {
		order.QueueDeadline = order.QueueEnteredAt.Add(config.DefaultWorkOrderQueueTimeout)
	}
	if order.State == "" {
		var err error
		order.State, err = core.TransitionWorkOrder("", core.WorkOrderCmdCreate)
		if err != nil {
			return err
		}
	} else if expected, err := core.TransitionWorkOrder("", core.WorkOrderCmdCreate); err != nil || order.State != expected {
		return &core.ErrInvalidTransition{Space: core.WorkOrderLifecycle, From: "", Command: string(core.WorkOrderCmdCreate), Allowed: []core.TransitionAlternative{{Command: string(core.WorkOrderCmdCreate), To: string(expected)}}}
	}
	order.Claimable = order.ClaimableAt(time.Now().UTC())
	return s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := lockWorkOrderTaskTx(ctx, tx, workspace(ctx), order.TaskID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", "conveyor:work-order-create:"+workspace(ctx)+":"+order.TaskID); err != nil {
			return err
		}
		if order.Stage != core.StageReview {
			var activeSiblingID string
			err := tx.QueryRow(ctx, `SELECT id FROM work_orders
				WHERE workspace_id=$1 AND task_id=$2 AND stage=$3 AND state='claimed'
				ORDER BY created_at,id LIMIT 1`, workspace(ctx), order.TaskID, order.Stage).Scan(&activeSiblingID)
			if err == nil {
				return fmt.Errorf("work order %s cannot be created while same-stage order %s is actively claimed", order.ID, activeSiblingID)
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		var linked bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM tasks t
			JOIN jobs j ON j.task_id=t.id
			WHERE t.workspace_id=$1 AND t.id=$2 AND j.id=$3 AND j.stage=$4
		)`, workspace(ctx), order.TaskID, order.JobID, order.Stage).Scan(&linked); err != nil {
			return err
		}
		if !linked {
			return fmt.Errorf("work order task %s and job %s are not linked in workspace %s", order.TaskID, order.JobID, workspace(ctx))
		}
		if order.Stage == core.StageImplement || order.Stage == core.StageVerify {
			var blocked bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (
				SELECT 1 FROM task_dependencies edge
				JOIN tasks dependency ON dependency.workspace_id=edge.workspace_id
					AND dependency.id=edge.depends_on_task_id
				WHERE edge.workspace_id=$1 AND edge.task_id=$2 AND dependency.state<>'merged'
			)`, workspace(ctx), order.TaskID).Scan(&blocked); err != nil {
				return err
			}
			if blocked {
				order.QueueBlockedAt, order.Claimable = order.QueueEnteredAt, false
			}
			if err := repinTaskDesignContextTx(ctx, tx, q, workspace(ctx), order.TaskID, order.QueueEnteredAt); err != nil {
				return err
			}
		}
		digest, err := persistGovernanceSnapshot(ctx, tx, workspace(ctx), order.GovernanceSnapshot)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO work_orders (
			id, workspace_id, task_id, job_id, stage, state, claimant_id,
			session_id, client_token_hash, agent, model, worker_id, lease_expires_at,
				review_round, review_seat, required_model, required_harness, required_harness_config, execution_timeout, model_enforcement,
				reason_code, review_kind, review_scope, baseline_sha, head_sha,
			queue_entered_at, queue_deadline, queue_blocked_at, execution_started_at, execution_deadline,
			last_attempt_outcome, last_failure_message, last_failure_exit_status, last_failure_at,
			automatic_retry_count, next_retry_at, retry_suppressed,
			redispatch_count, progress, cost_usd, tokens_in, tokens_out,
			usage_reported, self_reported, created_at, updated_at, served_requirement_snapshot, governance_snapshot_digest
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29,$30,$31,$32,$33,$34,$35,$36,$37,$38,$39,$40,$41,$42,false,false,$43,$43,$44,$45)`,
			order.ID, workspace(ctx), order.TaskID, order.JobID, order.Stage, order.State,
			order.ClaimantID, order.SessionID, order.ClientTokenHash, order.Agent, order.Model, order.WorkerID,
			nullableTimeValue(order.LeaseExpiresAt), order.ReviewRound, order.ReviewSeat,
			order.RequiredModel, order.RequiredHarness, harnessSnapshotJSON(order.RequiredHarnessConfig), order.ExecutionTimeoutText, order.ModelEnforcement,
			order.ReasonCode, order.ReviewKind, order.ReviewScope, order.BaselineSHA, order.HeadSHA,
			order.QueueEnteredAt, order.QueueDeadline, nullableTimeValue(order.QueueBlockedAt),
			nullableTimeValue(order.ExecutionStartedAt), nullableTimeValue(order.ExecutionDeadline),
			order.LastAttemptOutcome, order.LastFailureMessage, order.LastFailureExitStatus, nullableTimeValue(order.LastFailureAt),
			order.AutomaticRetryCount, nullableTimeValue(order.NextRetryAt), order.RetrySuppressed,
			order.RedispatchCount, order.Progress, order.CostUSD, order.TokensIn,
			order.TokensOut, order.CreatedAt, servedRequirementSnapshotJSON(order.ServedRequirementSnapshot), digest)
		if err != nil {
			return err
		}
		if err := writeOrderUsageTelemetryTx(ctx, tx, order); err != nil {
			return err
		}
		if order.Stage == core.StageVerify {
			taskRow, taskErr := q.GetTask(ctx, db.GetTaskParams{ID: order.TaskID, WorkspaceID: workspace(ctx)})
			if taskErr != nil {
				return notFound(taskErr, "task %s", order.TaskID)
			}
			store.FreezePolishFailureReview(taskFromDB(taskRow), &order)
		} else {
			store.FreezePolishFailureReview(core.Task{}, &order)
		}
		if err := writeFailedPolishTx(ctx, tx, workspace(ctx), order); err != nil {
			return err
		}
		if err := firstOrderDirectionTx(ctx, tx, &order); err != nil {
			return err
		}
		if eventErr := insertEvent(ctx, q, core.Event{TaskID: order.TaskID, JobID: order.JobID, Kind: "work_order.created", Payload: store.WorkOrderEventPayload(order)}); eventErr != nil {
			return eventErr
		}
		return retireWorkOrderSiblingsTx(ctx, tx, q, workspace(ctx), order, "superseded by successor creation", time.Now().UTC(), true)
	})
}

// verifiedReviewSeatPinsTx reads, in the claim transaction, the sealed
// context a review seat names and the verify order that sealed it, and returns
// that order's snapshots for the seat's first claim. It reads only the task's
// verification_contexts rows. A read error or a refused source rolls back the
// claim before any claim write (DEC-185(4); feature-stops-clear-themselves
// change 4).
func verifiedReviewSeatPinsTx(ctx context.Context, tx pgx.Tx, q *db.Queries, task core.Task, seat core.WorkOrder) ([]core.ServedRequirementContext, *core.GovernanceSnapshot, error) {
	records, err := q.ListVerificationRecords(ctx, workspace(ctx), seat.TaskID, store.VerificationReviewPinTables)
	if err != nil {
		return nil, nil, err
	}
	vc, err := store.VerifiedReviewSeatContext(task, seat, verificationRows(records))
	if err != nil {
		return nil, nil, err
	}
	source, err := scanWorkOrder(tx.QueryRow(ctx, "SELECT "+workOrderColumns+" FROM work_orders WHERE workspace_id=$1 AND task_id=$2 AND id=$3", workspace(ctx), seat.TaskID, vc.WorkOrderID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, store.VerifiedReviewSeatSourceMissing(seat)
	}
	if err != nil {
		return nil, nil, err
	}
	return store.VerifiedReviewSeatPins(task, seat, vc, source)
}

// reviewRoundBindingTx reads the sealed context a review round reviews, as
// store.ReviewRoundBindingFor selects it: the failed context of a polished
// commit first, and otherwise the completed verify order at the verify head
// carrying a context, updated last. It is empty when no such order exists, with
// verify_stage off unless the commit has such a failure, and when the record of
// the failure is missing, which the second result tells.
func reviewRoundBindingTx(ctx context.Context, tx pgx.Tx, workspaceID string, task core.Task) (store.ReviewRoundBinding, core.PolishFailure, error) {
	deciding, err := failedPolishOrdersTx(ctx, tx, workspaceID, task)
	if err != nil {
		return store.ReviewRoundBinding{}, core.NoPolishFailure, err
	}
	if binding, failure := store.ReviewRoundBindingFor(task, deciding); failure != core.NoPolishFailure {
		return binding, failure, nil
	}
	if !task.SetupContract.VerifyStage {
		return store.ReviewRoundBinding{}, core.NoPolishFailure, nil
	}
	var binding store.ReviewRoundBinding
	err = tx.QueryRow(ctx, `SELECT verification_context_id FROM work_orders WHERE workspace_id=$1 AND task_id=$2 AND stage='verify' AND state='completed' AND head_sha=$3 AND head_sha<>'' AND verification_context_id<>'' ORDER BY updated_at DESC, id DESC LIMIT 1`, workspaceID, task.ID, core.VerifyStageHead(task)).Scan(&binding.ContextID)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.ReviewRoundBinding{}, core.NoPolishFailure, nil
	}
	return binding, core.NoPolishFailure, err
}

func (s *Store) CreateReviewRoundCommand(ctx context.Context, lease taskops.TaskLease, taskID string, seats store.ReviewRoundSeatResolution, jobs []core.Job, orders []core.WorkOrder) error {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateReviewRoundCommand")
	if !lease.ValidForCommand(taskID, string(core.WorkOrderCmdCreate)) {
		return fmt.Errorf("review-round create requires a valid taskops lease")
	}
	if len(jobs) == 0 || len(jobs) != len(orders) {
		return fmt.Errorf("review round requires one job per work order")
	}
	return s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := lockWorkOrderTaskTx(ctx, tx, workspace(ctx), taskID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", "conveyor:review-round-create:"+workspace(ctx)+":"+taskID); err != nil {
			return err
		}
		taskRow, err := q.GetTask(ctx, db.GetTaskParams{ID: taskID, WorkspaceID: workspace(ctx)})
		if err != nil {
			return notFound(err, "task %s", taskID)
		}
		task := taskFromDB(taskRow)
		// The admission read also names the sealed context every seat reviews.
		binding, failure, err := reviewRoundBindingTx(ctx, tx, workspace(ctx), task)
		if err != nil {
			return err
		}
		if failure == core.PolishFailureUnrecorded || (task.SetupContract.VerifyStage && binding.ContextID == "") {
			return fmt.Errorf("review requires completed verification for the submitted head")
		}
		round := orders[0].ReviewRound
		// A recorded round replays as a no-op (feature-review-seat-minimum RS-2).
		recorded, err := reviewRoundSeatsExistTx(ctx, tx, workspace(ctx), taskID, round)
		if err != nil || recorded {
			return err
		}
		var existing int
		if err = tx.QueryRow(ctx, `SELECT count(*) FROM work_orders WHERE workspace_id=$1 AND task_id=$2 AND stage='review' AND review_round=$3`, workspace(ctx), taskID, round).Scan(&existing); err != nil {
			return err
		}
		// A legacy round without a record keeps the order-count check.
		if existing == len(orders) {
			return nil
		}
		if existing != 0 {
			return fmt.Errorf("review round %d is only partially persisted", round)
		}
		for i, job := range jobs {
			if job.TaskID != taskID || job.Stage != core.StageReview || orders[i].TaskID != taskID || orders[i].JobID != job.ID || orders[i].ReviewRound != round {
				return fmt.Errorf("invalid review round member %d", i)
			}
		}
		// An enforcing task's round waits for its head's risk order
		// (component-review invariant 41; req-risk-based-review AC-5.10).
		if err = reviewRoundRiskHoldTx(ctx, tx, workspace(ctx), task, store.ReviewRoundHead(orders)); err != nil {
			return err
		}
		if err = checkReviewRoundSeatsTx(ctx, tx, workspace(ctx), task, seats, orders); err != nil {
			return err
		}
		now := time.Now().UTC()
		for i, job := range jobs {
			if err = insertJob(ctx, q, job); err != nil {
				return err
			}
			if err = insertEvent(ctx, q, core.Event{TaskID: taskID, JobID: job.ID, Kind: "job.created", Payload: core.JSONPayload(job)}); err != nil {
				return err
			}
			order := orders[i]
			if order.CreatedAt.IsZero() {
				order.CreatedAt = now
			}
			if order.QueueEnteredAt.IsZero() {
				order.QueueEnteredAt = order.CreatedAt
			}
			if order.QueueDeadline.IsZero() {
				order.QueueDeadline = order.QueueEnteredAt.Add(config.DefaultWorkOrderQueueTimeout)
			}
			state, transitionErr := core.TransitionWorkOrder("", core.WorkOrderCmdCreate)
			if transitionErr != nil {
				return transitionErr
			}
			order.State, order.Claimable = state, true
			binding.Apply(&order)
			digest, persistErr := persistGovernanceSnapshot(ctx, tx, workspace(ctx), order.GovernanceSnapshot)
			if persistErr != nil {
				return persistErr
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
				order.ID, workspace(ctx), taskID, job.ID, core.StageReview, order.State,
				order.ReviewRound, order.ReviewSeat, order.RequiredModel, order.RequiredHarness,
				harnessSnapshotJSON(order.RequiredHarnessConfig), order.ExecutionTimeoutText,
				order.ReasonCode, order.ReviewKind, order.ReviewScope, order.BaselineSHA, order.HeadSHA,
				order.QueueEnteredAt, order.QueueDeadline, order.CreatedAt, servedRequirementSnapshotJSON(order.ServedRequirementSnapshot), digest, order.VerificationContextID)
			if err != nil {
				return err
			}
			if err = writeFailedPolishTx(ctx, tx, workspace(ctx), order); err != nil {
				return err
			}
			if err = insertEvent(ctx, q, core.Event{TaskID: taskID, JobID: job.ID, Kind: "work_order.created", Payload: store.WorkOrderEventPayload(order)}); err != nil {
				return err
			}
		}
		if err = insertReviewRoundSeatsTx(ctx, tx, workspace(ctx), seats.Record(taskID, round, now)); err != nil {
			return err
		}
		return insertEvent(ctx, q, core.Event{TaskID: taskID, Kind: "review.round_created", Payload: core.JSONPayload(store.ReviewRoundCreatedPayload(round, seats, orders))})
	})
}

func (s *Store) CreateStageWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, job core.Job, order core.WorkOrder) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateStageWorkOrderCommand")
	if !lease.ValidForCommand(job.TaskID, string(core.WorkOrderCmdCreate)) {
		return false, fmt.Errorf("stage work-order create requires a valid taskops lease")
	}
	if !core.ValidWorkOrderStage(order.Stage) || job.Stage == core.StageReview || order.Stage != job.Stage || order.TaskID != job.TaskID || order.JobID != job.ID || order.ID != job.ID {
		return false, fmt.Errorf("invalid stage work order %s", order.ID)
	}
	created := false
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		workspaceID := workspace(ctx)
		if err := lockWorkOrderTaskTx(ctx, tx, workspaceID, job.TaskID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", "conveyor:stage-order:"+workspaceID+":"+job.TaskID); err != nil {
			return err
		}
		taskRow, err := q.GetTask(ctx, db.GetTaskParams{ID: job.TaskID, WorkspaceID: workspaceID})
		if err != nil {
			return notFound(err, "task %s", job.TaskID)
		}
		if err := core.ValidateVerifyDispatch(taskFromDB(taskRow), order); err != nil {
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
		if err := tx.QueryRow(ctx, `SELECT EXISTS(
			SELECT 1 FROM work_orders wo
			WHERE wo.workspace_id=$1 AND wo.task_id=$2 AND wo.stage=$3
			  AND (wo.state='claimed' OR (wo.state IN ('queued','stale','timed_out') AND NOT EXISTS (
			    SELECT 1 FROM work_orders later
			    WHERE later.workspace_id=wo.workspace_id AND later.task_id=wo.task_id AND later.stage<>'risk'
			      AND (later.created_at > wo.created_at OR (later.created_at = wo.created_at AND later.id > wo.id)))))
		)`, workspaceID, job.TaskID, order.Stage).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return nil
		}
		if err := insertJob(ctx, q, job); err != nil {
			return err
		}
		if err := insertEvent(ctx, q, core.Event{TaskID: job.TaskID, JobID: job.ID, Kind: "job.created", Payload: core.JSONPayload(job)}); err != nil {
			return err
		}
		now := time.Now().UTC()
		if order.CreatedAt.IsZero() {
			order.CreatedAt = now
		}
		if order.QueueEnteredAt.IsZero() {
			order.QueueEnteredAt = order.CreatedAt
		}
		if order.QueueDeadline.IsZero() {
			order.QueueDeadline = order.QueueEnteredAt.Add(config.DefaultWorkOrderQueueTimeout)
		}
		state, err := core.TransitionWorkOrder("", core.WorkOrderCmdCreate)
		if err != nil {
			return err
		}
		order.State, order.Claimable = state, true
		if order.Stage == core.StageImplement || order.Stage == core.StageVerify {
			var blocked bool
			if err = tx.QueryRow(ctx, `SELECT EXISTS (
				SELECT 1 FROM task_dependencies edge
				JOIN tasks dependency ON dependency.workspace_id=edge.workspace_id
					AND dependency.id=edge.depends_on_task_id
				WHERE edge.workspace_id=$1 AND edge.task_id=$2 AND dependency.state<>'merged'
			)`, workspaceID, order.TaskID).Scan(&blocked); err != nil {
				return err
			}
			if blocked {
				order.QueueBlockedAt, order.Claimable = order.QueueEnteredAt, false
			}
		}
		digest, persistErr := persistGovernanceSnapshot(ctx, tx, workspaceID, order.GovernanceSnapshot)
		if persistErr != nil {
			return persistErr
		}
		_, err = tx.Exec(ctx, `INSERT INTO work_orders (
			id, workspace_id, task_id, job_id, stage, state, claimant_id,
			session_id, client_token_hash, agent, model, worker_id, lease_expires_at,
			review_round, review_seat, required_model, required_harness, required_harness_config, execution_timeout, model_enforcement,
			reason_code, review_kind, review_scope, baseline_sha, head_sha,
			queue_entered_at, queue_deadline, queue_blocked_at, execution_started_at, execution_deadline,
			last_attempt_outcome, last_failure_message, last_failure_exit_status, last_failure_at,
			automatic_retry_count, next_retry_at, retry_suppressed,
			redispatch_count, progress, cost_usd, tokens_in, tokens_out,
			usage_reported, self_reported, created_at, updated_at, served_requirement_snapshot, governance_snapshot_digest
		) VALUES ($1,$2,$3,$4,$5,$6,'','','','','','',NULL,0,0,$7,$8,$9,$10,'',$11,'',$20,$12,$19,$13,$14,$15,NULL,NULL,'','',NULL,NULL,0,NULL,false,0,'',0,0,0,false,false,$16,$16,$17,$18)`,
			order.ID, workspaceID, job.TaskID, job.ID, order.Stage, order.State,
			order.RequiredModel, order.RequiredHarness, harnessSnapshotJSON(order.RequiredHarnessConfig), order.ExecutionTimeoutText,
			order.ReasonCode, order.BaselineSHA, order.QueueEnteredAt, order.QueueDeadline,
			nullableTimeValue(order.QueueBlockedAt), order.CreatedAt, servedRequirementSnapshotJSON(order.ServedRequirementSnapshot), digest, order.HeadSHA,
			// A verify order binds the head's review scope with its baseline,
			// as the memory and SingleStore backends store it
			// (feature-delta-review-rounds DR-4; component-verification-service).
			order.ReviewScope)
		if err != nil {
			return err
		}
		store.FreezePolishFailureReview(taskFromDB(taskRow), &order)
		if err := writeFailedPolishTx(ctx, tx, workspaceID, order); err != nil {
			return err
		}
		if err := firstOrderDirectionTx(ctx, tx, &order); err != nil {
			return err
		}
		if err = insertEvent(ctx, q, core.Event{TaskID: job.TaskID, JobID: job.ID, Kind: "work_order.created", Payload: store.WorkOrderEventPayload(order)}); err != nil {
			return err
		}
		created = true
		return retireWorkOrderSiblingsTx(ctx, tx, q, workspaceID, order, "superseded by stage re-entry", time.Now().UTC(), true)
	})
	return created, err
}

// reviewSeatRecoveryExhaustedSQL mirrors store.ReviewSeatRecoveryExhausted
// for a review work_orders row.
const reviewSeatRecoveryExhaustedSQL = `state='queued' AND retry_suppressed AND retry_suppression_reason='` + core.AutomaticRecoveryExhaustedReason + `' AND session_id='' AND worker_id=''`

func (s *Store) RetryReviewRoundCommand(ctx context.Context, lease taskops.TaskLease, request store.ReviewRoundRetryRequest, seats store.ReviewRoundSeatResolution, jobs []core.Job, orders []core.WorkOrder) (store.ReviewRoundRetryResult, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RetryReviewRoundCommand")
	if !lease.ValidForCommand(request.TaskID, string(core.WorkOrderCmdCreate)) {
		return store.ReviewRoundRetryResult{}, fmt.Errorf("review retry requires a valid taskops lease")
	}
	request.RequestID = strings.TrimSpace(request.RequestID)
	request.Reason = strings.TrimSpace(request.Reason)
	request.PRHead = strings.TrimSpace(request.PRHead)
	if request.RequestID == "" || request.Reason == "" || request.PRHead == "" {
		return store.ReviewRoundRetryResult{}, store.Refusef("review retry request_id, reason, and verified PR head are required")
	}
	if len(jobs) == 0 || len(jobs) != len(orders) {
		return store.ReviewRoundRetryResult{}, fmt.Errorf("review retry requires one job per work order")
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return store.ReviewRoundRetryResult{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	workspaceID := workspace(ctx)
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", "conveyor:review-retry-request:"+request.RequestID); err != nil {
		return store.ReviewRoundRetryResult{}, err
	}
	var storedWorkspace, storedTask, storedReason, storedHead, storedActor string
	var storedPrior, storedNew int
	err = tx.QueryRow(ctx, `SELECT workspace_id,task_id,reason,prior_round,new_round,pr_head,actor_id FROM review_round_retries WHERE request_id=$1`, request.RequestID).Scan(&storedWorkspace, &storedTask, &storedReason, &storedPrior, &storedNew, &storedHead, &storedActor)
	if err == nil {
		if storedWorkspace != workspaceID || storedTask != request.TaskID || storedReason != request.Reason || storedPrior != request.PriorRound || storedHead != request.PRHead {
			return store.ReviewRoundRetryResult{}, fmt.Errorf("%w: request_id %s was already used for different inputs", store.ErrReviewRetryConflict, request.RequestID)
		}
		created, loadErr := reviewRoundOrdersTx(ctx, tx, workspaceID, request.TaskID, storedNew)
		if loadErr != nil {
			return store.ReviewRoundRetryResult{}, loadErr
		}
		if err = tx.Commit(ctx); err != nil {
			return store.ReviewRoundRetryResult{}, err
		}
		return store.ReviewRoundRetryResult{RequestID: request.RequestID, TaskID: request.TaskID, PriorRound: storedPrior, NewRound: storedNew, PRHead: storedHead, WorkOrders: created}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return store.ReviewRoundRetryResult{}, err
	}
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", "conveyor:review-retry-task:"+workspaceID+":"+request.TaskID); err != nil {
		return store.ReviewRoundRetryResult{}, err
	}
	q := s.queries.WithTx(tx)
	before, err := q.GetTask(ctx, db.GetTaskParams{ID: request.TaskID, WorkspaceID: workspaceID})
	if err != nil {
		return store.ReviewRoundRetryResult{}, notFound(err, "task %s", request.TaskID)
	}
	var latestRound, activeCount, recoverableCount int
	if err = tx.QueryRow(ctx, `WITH latest AS (
		SELECT COALESCE(max(review_round),0) AS review_round FROM work_orders
		WHERE workspace_id=$1 AND task_id=$2 AND stage='review'
	) SELECT latest.review_round,
		count(*) FILTER (WHERE state IN ('queued','claimed','submitted') AND NOT (`+reviewSeatRecoveryExhaustedSQL+`)),
		count(*) FILTER (WHERE state='timed_out' OR (`+reviewSeatRecoveryExhaustedSQL+`) OR (state='completed' AND (last_attempt_outcome<>'' OR retry_suppressed OR last_failure_message<>'') AND (attempt_id='' OR last_attempt_id=attempt_id)))
	FROM latest LEFT JOIN work_orders ON workspace_id=$1 AND task_id=$2 AND stage='review' AND work_orders.review_round=latest.review_round
	GROUP BY latest.review_round`, workspaceID, request.TaskID).Scan(&latestRound, &activeCount, &recoverableCount); err != nil {
		return store.ReviewRoundRetryResult{}, err
	}
	var resolved bool
	if latestRound > 0 {
		err = tx.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM events WHERE workspace_id=$1 AND task_id=$2 AND kind='review.round_completed'
			AND payload_json->>'review_round'=$3
		)`, workspaceID, request.TaskID, strconv.Itoa(latestRound)).Scan(&resolved)
		if err != nil {
			return store.ReviewRoundRetryResult{}, err
		}
	}
	if latestRound == 0 || latestRound != request.PriorRound || recoverableCount == 0 || activeCount != 0 || resolved {
		return store.ReviewRoundRetryResult{}, fmt.Errorf("%w: task %s has no matching recoverable non-progressing review round", store.ErrReviewRetryConflict, request.TaskID)
	}
	if request.Automatic {
		automaticRows, listErr := q.ListEvents(ctx, db.ListEventsParams{TaskID: nullableText(request.TaskID), WorkspaceID: workspaceID})
		if listErr != nil {
			return store.ReviewRoundRetryResult{}, listErr
		}
		events := make([]core.Event, len(automaticRows))
		for i := range automaticRows {
			events[i] = eventFromDB(automaticRows[i])
		}
		if err = store.AutomaticReviewRetryRefusal(request, &store.ReviewRecoveryState{AutomaticRetryExhausted: store.AutomaticReviewAct(events, latestRound)}); err != nil {
			return store.ReviewRoundRetryResult{}, err
		}
	}
	newRound := request.PriorRound + 1
	seenSeats := make(map[int]struct{}, len(orders))
	for i, job := range jobs {
		order := orders[i]
		if job.TaskID != request.TaskID || job.Stage != core.StageReview || order.TaskID != request.TaskID || order.JobID != job.ID || order.Stage != core.StageReview || order.ReviewRound != newRound || order.ReviewSeat < 1 || order.ReviewSeat > seats.SeatCount {
			return store.ReviewRoundRetryResult{}, fmt.Errorf("invalid review retry member %d", i)
		}
		if _, dup := seenSeats[order.ReviewSeat]; dup {
			return store.ReviewRoundRetryResult{}, fmt.Errorf("duplicate review retry seat %d", order.ReviewSeat)
		}
		seenSeats[order.ReviewSeat] = struct{}{}
	}
	retryHead := store.ReviewRoundHead(orders)
	if retryHead == "" {
		retryHead = request.PRHead
	}
	if err = reviewRoundRiskHoldTx(ctx, tx, workspaceID, taskFromDB(before), retryHead); err != nil {
		return store.ReviewRoundRetryResult{}, fmt.Errorf("%w: %w", store.ErrReviewRetryConflict, err)
	}
	if err = checkReviewRoundSeatsTx(ctx, tx, workspaceID, taskFromDB(before), seats, orders); err != nil {
		return store.ReviewRoundRetryResult{}, fmt.Errorf("%w: %w", store.ErrReviewRetryConflict, err)
	}
	// The retried round reviews the same sealed context (component-verification-service).
	binding, failure, err := reviewRoundBindingTx(ctx, tx, workspaceID, taskFromDB(before))
	if err != nil {
		return store.ReviewRoundRetryResult{}, err
	}
	if failure == core.PolishFailureUnrecorded {
		return store.ReviewRoundRetryResult{}, store.PolishFailureUnrecordedRefusal(store.ErrReviewRetryConflict)
	}
	now := time.Now().UTC()
	created := make([]core.WorkOrder, 0, len(orders))
	for i, job := range jobs {
		if err = insertJob(ctx, q, job); err != nil {
			return store.ReviewRoundRetryResult{}, err
		}
		if err = insertEvent(ctx, q, core.Event{TaskID: request.TaskID, JobID: job.ID, Kind: "job.created", Payload: core.JSONPayload(job), At: now}); err != nil {
			return store.ReviewRoundRetryResult{}, err
		}
		order := orders[i]
		if order.CreatedAt.IsZero() {
			order.CreatedAt = now
		}
		if order.QueueEnteredAt.IsZero() {
			order.QueueEnteredAt = order.CreatedAt
		}
		if order.QueueDeadline.IsZero() {
			order.QueueDeadline = order.QueueEnteredAt.Add(config.DefaultWorkOrderQueueTimeout)
		}
		state, transitionErr := core.TransitionWorkOrder("", core.WorkOrderCmdCreate)
		if transitionErr != nil {
			return store.ReviewRoundRetryResult{}, transitionErr
		}
		order.State, order.Claimable, order.UpdatedAt = state, true, now
		binding.Apply(&order)
		digest, persistErr := persistGovernanceSnapshot(ctx, tx, workspaceID, order.GovernanceSnapshot)
		if persistErr != nil {
			return store.ReviewRoundRetryResult{}, persistErr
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
			order.ID, workspaceID, request.TaskID, job.ID, core.StageReview, core.WorkOrderQueued,
			order.ReviewRound, order.ReviewSeat, order.RequiredModel, order.RequiredHarness,
			harnessSnapshotJSON(order.RequiredHarnessConfig), order.ExecutionTimeoutText,
			order.ReasonCode, order.ReviewKind, order.ReviewScope, order.BaselineSHA, order.HeadSHA,
			order.QueueEnteredAt, order.QueueDeadline, order.CreatedAt, servedRequirementSnapshotJSON(order.ServedRequirementSnapshot), digest, order.VerificationContextID)
		if err != nil {
			return store.ReviewRoundRetryResult{}, err
		}
		if err = writeFailedPolishTx(ctx, tx, workspaceID, order); err != nil {
			return store.ReviewRoundRetryResult{}, err
		}
		created = append(created, order)
		if err = insertEvent(ctx, q, core.Event{TaskID: request.TaskID, JobID: job.ID, Kind: "work_order.created", Payload: store.WorkOrderEventPayload(order), At: now}); err != nil {
			return store.ReviewRoundRetryResult{}, err
		}
	}
	actor := store.ActorFromContext(ctx)
	if _, err = tx.Exec(ctx, `INSERT INTO review_round_retries (workspace_id,request_id,task_id,reason,prior_round,new_round,pr_head,actor_id,created_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`, workspaceID, request.RequestID, request.TaskID, request.Reason, request.PriorRound, newRound, request.PRHead, actor.ID, now); err != nil {
		return store.ReviewRoundRetryResult{}, err
	}
	timedOutOrders, err := reviewRoundOrdersTx(ctx, tx, workspaceID, request.TaskID, request.PriorRound)
	if err != nil {
		return store.ReviewRoundRetryResult{}, err
	}
	var timedOutIDs []string
	var inconsistentIDs []string
	exhaustedIDs := []string{}
	for _, order := range timedOutOrders {
		if store.ReviewSeatRecoveryExhausted(order) {
			exhaustedIDs = append(exhaustedIDs, order.ID)
		}
		if order.State == core.WorkOrderTimedOut {
			timedOutIDs = append(timedOutIDs, order.ID)
		}
		if order.State == core.WorkOrderCompleted && (order.LastAttemptOutcome != "" || order.RetrySuppressed || order.LastFailureMessage != "") && (order.AttemptID == "" || order.LastAttemptID == order.AttemptID) {
			inconsistentIDs = append(inconsistentIDs, order.ID)
		}
	}
	retryTask := taskFromDB(before)
	payload := map[string]any{"request_id": request.RequestID, "workspace_id": workspaceID, "task_id": request.TaskID, "actor": actor.ID, "reason": request.Reason, "prior_round": request.PriorRound, "new_round": newRound, "pr_head": request.PRHead, "timed_out_work_order_ids": timedOutIDs, "inconsistent_work_order_ids": inconsistentIDs, "exhausted_work_order_ids": exhaustedIDs, "setup_name": retryTask.SetupName, "setup_contract": retryTask.SetupContract}
	if request.Automatic {
		payload["automatic"] = true
	}
	if err = insertEvent(ctx, q, core.Event{TaskID: request.TaskID, Kind: "review.round_retried", Payload: core.JSONPayload(payload), At: now}); err != nil {
		return store.ReviewRoundRetryResult{}, err
	}
	if err = insertReviewRoundSeatsTx(ctx, tx, workspaceID, seats.Record(request.TaskID, newRound, now)); err != nil {
		return store.ReviewRoundRetryResult{}, err
	}
	createdPayload := store.ReviewRoundCreatedPayload(newRound, seats, orders)
	createdPayload["retry_request_id"] = request.RequestID
	if err = insertEvent(ctx, q, core.Event{TaskID: request.TaskID, Kind: "review.round_created", Payload: core.JSONPayload(createdPayload), At: now}); err != nil {
		return store.ReviewRoundRetryResult{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return store.ReviewRoundRetryResult{}, err
	}
	return store.ReviewRoundRetryResult{RequestID: request.RequestID, TaskID: request.TaskID, PriorRound: request.PriorRound, NewRound: newRound, PRHead: request.PRHead, WorkOrders: created}, nil
}

func (s *Store) RecoverInterruptedReviewRoundCommand(ctx context.Context, lease taskops.TaskLease, request store.InterruptedReviewRecoveryRequest, queueTimeout time.Duration) (store.InterruptedReviewRecoveryResult, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RecoverInterruptedReviewRoundCommand")
	if !lease.ValidForCommand(request.TaskID, string(core.WorkOrderCmdRecover)) {
		return store.InterruptedReviewRecoveryResult{}, fmt.Errorf("interrupted review recovery requires a valid taskops lease")
	}
	request.RequestID = strings.TrimSpace(request.RequestID)
	if request.RequestID == "" || request.TaskID == "" || request.Round <= 0 || queueTimeout <= 0 {
		return store.InterruptedReviewRecoveryResult{}, store.Refusef("interrupted review recovery requires task, request_id, round, and queue timeout")
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return store.InterruptedReviewRecoveryResult{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck -- commit below owns the outcome
	workspaceID := workspace(ctx)
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", "conveyor:interrupted-review-request:"+request.RequestID); err != nil {
		return store.InterruptedReviewRecoveryResult{}, err
	}
	var priorWorkspace, priorTask string
	var priorRound int
	var priorJSON []byte
	err = tx.QueryRow(ctx, `SELECT workspace_id,task_id,review_round,result_json FROM interrupted_review_recoveries WHERE request_id=$1`, request.RequestID).Scan(&priorWorkspace, &priorTask, &priorRound, &priorJSON)
	if err == nil {
		if priorWorkspace != workspaceID || priorTask != request.TaskID || priorRound != request.Round {
			return store.InterruptedReviewRecoveryResult{}, fmt.Errorf("%w: request_id %s was already used for different inputs", store.ErrReviewRetryConflict, request.RequestID)
		}
		var prior store.InterruptedReviewRecoveryResult
		if err = json.Unmarshal(priorJSON, &prior); err != nil {
			return store.InterruptedReviewRecoveryResult{}, err
		}
		if prior.RecoveredOrders == nil {
			prior.RecoveredOrders = []core.WorkOrder{}
		}
		if prior.RetainedOrders == nil {
			prior.RetainedOrders = []core.WorkOrder{}
		}
		return prior, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return store.InterruptedReviewRecoveryResult{}, err
	}
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", "conveyor:interrupted-review-task:"+workspaceID+":"+request.TaskID); err != nil {
		return store.InterruptedReviewRecoveryResult{}, err
	}
	q := s.queries.WithTx(tx)
	taskRow, err := q.GetTask(ctx, db.GetTaskParams{ID: request.TaskID, WorkspaceID: workspaceID})
	if err != nil {
		return store.InterruptedReviewRecoveryResult{}, notFound(err, "task %s", request.TaskID)
	}
	recoveryTask := taskFromDB(taskRow)
	if core.TaskTerminal(recoveryTask.State) {
		return store.InterruptedReviewRecoveryResult{}, fmt.Errorf("%w: terminal task %s cannot recover review work", store.ErrReviewRetryConflict, request.TaskID)
	}
	eventRows, err := q.ListEvents(ctx, db.ListEventsParams{TaskID: nullableText(request.TaskID), WorkspaceID: workspaceID})
	if err != nil {
		return store.InterruptedReviewRecoveryResult{}, err
	}
	events := make([]core.Event, len(eventRows))
	for i := range eventRows {
		events[i] = eventFromDB(eventRows[i])
	}
	var latest int
	if err = tx.QueryRow(ctx, `SELECT COALESCE(max(review_round),0) FROM work_orders WHERE workspace_id=$1 AND task_id=$2 AND stage='review'`, workspaceID, request.TaskID).Scan(&latest); err != nil {
		return store.InterruptedReviewRecoveryResult{}, err
	}
	if latest == 0 || latest != request.Round {
		return store.InterruptedReviewRecoveryResult{}, fmt.Errorf("%w: task %s has no matching latest review round", store.ErrReviewRetryConflict, request.TaskID)
	}
	rows, err := tx.Query(ctx, "SELECT "+workOrderColumns+" FROM work_orders WHERE workspace_id=$1 AND task_id=$2 AND stage='review' AND review_round=$3 ORDER BY review_seat FOR UPDATE", workspaceID, request.TaskID, request.Round)
	if err != nil {
		return store.InterruptedReviewRecoveryResult{}, err
	}
	var roundOrders []core.WorkOrder
	for rows.Next() {
		order, scanErr := scanWorkOrder(rows)
		if scanErr != nil {
			rows.Close()
			return store.InterruptedReviewRecoveryResult{}, scanErr
		}
		roundOrders = append(roundOrders, order)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return store.InterruptedReviewRecoveryResult{}, err
	}
	rows.Close()
	superseded, err := supersededReviewWorkOrdersTx(ctx, tx, workspaceID, request.TaskID)
	if err != nil {
		return store.InterruptedReviewRecoveryResult{}, err
	}
	currentOrders := roundOrders[:0]
	for _, order := range roundOrders {
		if !superseded[order.ID] {
			currentOrders = append(currentOrders, order)
		}
	}
	recovery := store.InterruptedReviewRecoveryNeeded(recoveryTask, currentOrders, events)
	if recovery == nil || recovery.ReviewRound != request.Round {
		return store.InterruptedReviewRecoveryResult{}, fmt.Errorf("%w: task %s has no recoverable interrupted review seats or has a conflicting active attempt", store.ErrReviewRetryConflict, request.TaskID)
	}
	if err = store.AutomaticInterruptedRecoveryRefusal(request, recovery); err != nil {
		return store.InterruptedReviewRecoveryResult{}, err
	}
	if err = refuseUnrecordedPolishFailureTx(ctx, tx, recoveryTask, store.ErrReviewRetryConflict); err != nil {
		return store.InterruptedReviewRecoveryResult{}, err
	}
	now := time.Now().UTC()
	result := store.InterruptedReviewRecoveryResult{
		RequestID:       request.RequestID,
		TaskID:          request.TaskID,
		ReviewRound:     request.Round,
		RecoveredOrders: make([]core.WorkOrder, 0, len(recovery.EligibleOrders)),
		RetainedOrders:  append(make([]core.WorkOrder, 0, len(recovery.RetainedOrders)), recovery.RetainedOrders...),
	}
	actor := store.ActorFromContext(ctx)
	for _, eligible := range recovery.EligibleOrders {
		priorOutcome := eligible.LastAttemptOutcome
		if !request.Automatic {
			eligible.Checkpoint = store.AnswerCheckpoint(ctx, eligible.Checkpoint, now)
		}
		eligible.LastAttemptOutcome = ""
		eligible.RetrySuppressed = false
		eligible.RetrySuppressionReason = ""
		eligible.AutomaticRetryCount = 0
		eligible.NextRetryAt = time.Time{}
		eligible.QueueEnteredAt, eligible.QueueDeadline = now, now.Add(queueTimeout)
		eligible.RedispatchCount++
		eligible.UpdatedAt, eligible.Claimable = now, true
		var command pgconn.CommandTag
		var updateErr error
		eligible.ClearExecutionPins()
		if change := request.Refreezes[eligible.ID]; change != nil {
			eligible.ExecutionTimeoutText = change.ExecutionTimeoutText
			command, updateErr = tx.Exec(ctx, `UPDATE work_orders SET last_attempt_outcome='',retry_suppressed=false,retry_suppression_reason='',automatic_retry_count=0,next_retry_at=NULL,queue_entered_at=$1,queue_deadline=$2,redispatch_count=redispatch_count+1,`+clearExecutionPinsSQL+`,execution_timeout=$3,checkpoint=$6,updated_at=$1 WHERE workspace_id=$4 AND id=$5 AND state='queued' AND retry_suppressed=true AND session_id='' AND worker_id=''`, now, now.Add(queueTimeout), change.ExecutionTimeoutText, workspaceID, eligible.ID, checkpointJSON(eligible.Checkpoint))
		} else {
			command, updateErr = tx.Exec(ctx, `UPDATE work_orders SET last_attempt_outcome='',retry_suppressed=false,retry_suppression_reason='',automatic_retry_count=0,next_retry_at=NULL,queue_entered_at=$1,queue_deadline=$2,redispatch_count=redispatch_count+1,`+clearExecutionPinsSQL+`,checkpoint=$5,updated_at=$1 WHERE workspace_id=$3 AND id=$4 AND state='queued' AND retry_suppressed=true AND session_id='' AND worker_id=''`, now, now.Add(queueTimeout), workspaceID, eligible.ID, checkpointJSON(eligible.Checkpoint))
		}
		if updateErr != nil {
			return store.InterruptedReviewRecoveryResult{}, updateErr
		}
		if command.RowsAffected() != 1 {
			return store.InterruptedReviewRecoveryResult{}, fmt.Errorf("%w: review seat %d changed concurrently", store.ErrReviewRetryConflict, eligible.ReviewSeat)
		}
		result.RecoveredOrders = append(result.RecoveredOrders, eligible)
		if err = insertEvent(ctx, q, core.Event{TaskID: request.TaskID, JobID: eligible.JobID, Kind: "review.seat_recovered", ActorID: actor.ID, ActorRole: actor.Role, Payload: core.JSONPayload(map[string]any{"workspace_id": workspaceID, "review_round": request.Round, "review_seat": eligible.ReviewSeat, "work_order_id": eligible.ID, "request_id": request.RequestID, "prior_state": core.WorkOrderQueued, "prior_outcome": priorOutcome, "resulting_state": eligible.State, "outcome": "recovered", "setup_name": recoveryTask.SetupName, "setup_contract": recoveryTask.SetupContract}), At: now}); err != nil {
			return store.InterruptedReviewRecoveryResult{}, err
		}
	}
	for _, retained := range recovery.RetainedOrders {
		if err = insertEvent(ctx, q, core.Event{TaskID: request.TaskID, JobID: retained.JobID, Kind: "review.seat_recovery_skipped", ActorID: actor.ID, ActorRole: actor.Role, Payload: core.JSONPayload(map[string]any{"workspace_id": workspaceID, "review_round": request.Round, "review_seat": retained.ReviewSeat, "work_order_id": retained.ID, "request_id": request.RequestID, "prior_state": retained.State, "resulting_state": retained.State, "outcome": "retained_completed", "setup_name": recoveryTask.SetupName, "setup_contract": recoveryTask.SetupContract}), At: now}); err != nil {
			return store.InterruptedReviewRecoveryResult{}, err
		}
	}
	recoveredPayload := map[string]any{"workspace_id": workspaceID, "review_round": request.Round, "request_id": request.RequestID, "actor": actor.ID, "recovered_seats": len(result.RecoveredOrders), "retained_completed_seats": len(result.RetainedOrders)}
	if request.Automatic {
		recoveredPayload["automatic"] = true
	}
	if err = insertEvent(ctx, q, core.Event{TaskID: request.TaskID, Kind: "review.round_recovered", ActorID: actor.ID, ActorRole: actor.Role, Payload: core.JSONPayload(recoveredPayload), At: now}); err != nil {
		return store.InterruptedReviewRecoveryResult{}, err
	}
	resultJSON, err := json.Marshal(result)
	if err != nil {
		return store.InterruptedReviewRecoveryResult{}, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO interrupted_review_recoveries (workspace_id,request_id,task_id,review_round,actor_id,result_json,created_at) VALUES ($1,$2,$3,$4,$5,$6,$7)`, workspaceID, request.RequestID, request.TaskID, request.Round, actor.ID, resultJSON, now); err != nil {
		return store.InterruptedReviewRecoveryResult{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return store.InterruptedReviewRecoveryResult{}, err
	}
	return result, nil
}

func reviewRoundOrdersTx(ctx context.Context, tx pgx.Tx, workspaceID, taskID string, round int) ([]core.WorkOrder, error) {
	rows, err := tx.Query(ctx, "SELECT "+workOrderColumns+" FROM work_orders WHERE workspace_id=$1 AND task_id=$2 AND stage='review' AND review_round=$3 ORDER BY review_seat", workspaceID, taskID, round)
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

func (s *Store) GetWorkOrder(ctx context.Context, id string) (core.WorkOrder, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetWorkOrder")
	order, err := scanWorkOrder(s.boundary.QueryRow(ctx, "SELECT "+workOrderColumns+" FROM work_orders WHERE workspace_id=$1 AND id=$2", workspace(ctx), id))
	if err != nil {
		return core.WorkOrder{}, notFound(err, "work order %s", id)
	}
	order = store.ProjectWorkOrderAt(order, time.Now().UTC())
	items := []core.WorkOrder{order}
	if err = s.hydrateWorkOrderAssignees(ctx, items); err != nil {
		return core.WorkOrder{}, err
	}
	return items[0], nil
}

// GetWorkOrderWithoutSnapshots is GetWorkOrder over activityWorkOrderColumns
// without assignee hydration, so neither authority snapshot leaves the
// database (component-work-orders invariant 23).
func (s *Store) GetWorkOrderWithoutSnapshots(ctx context.Context, id string) (core.WorkOrder, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetWorkOrderWithoutSnapshots")
	order, err := scanWorkOrder(s.boundary.QueryRow(ctx, "SELECT "+activityWorkOrderColumns+" FROM work_orders WHERE workspace_id=$1 AND id=$2", workspace(ctx), id))
	if err != nil {
		return core.WorkOrder{}, notFound(err, "work order %s", id)
	}
	return store.ProjectWorkOrderAt(order, time.Now().UTC()), nil
}

// OtherWorkOrderHoldsSession evaluates the claim session check's predicate in
// one statement that returns one boolean. A claimed order whose lease or
// execution deadline has passed holds no session, because
// store.ProjectWorkOrderAt clears it (component-work-orders invariant 23).
func (s *Store) OtherWorkOrderHoldsSession(ctx context.Context, workOrderID, sessionID string) (bool, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "OtherWorkOrderHoldsSession")
	return otherWorkOrderHoldsSession(ctx, s.boundary, workspace(ctx), workOrderID, sessionID, time.Now().UTC())
}

// otherWorkOrderHoldsSession is the predicate of OtherWorkOrderHoldsSession
// at now, which the refused renewal shares.
func otherWorkOrderHoldsSession(ctx context.Context, q workOrderRowQuerier, workspaceID, workOrderID, sessionID string, now time.Time) (bool, error) {
	if sessionID == "" {
		return false, nil
	}
	var held bool
	err := q.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM work_orders WHERE workspace_id=$1 AND session_id=$2 AND id<>$3
		AND NOT (state='claimed' AND ((execution_deadline IS NOT NULL AND execution_deadline<=$4) OR (lease_expires_at IS NOT NULL AND lease_expires_at<=$4)))
	)`, workspaceID, sessionID, workOrderID, now).Scan(&held)
	return held, err
}

func (s *Store) ListWorkOrders(ctx context.Context) ([]core.WorkOrder, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListWorkOrders")
	return s.listWorkspaceWorkOrders(ctx, workOrderColumns, time.Now().UTC())
}

// listWorkspaceWorkOrders reads every order of the bound workspace with the
// given column list, projects it at now, and hydrates assignees. ListWorkOrders
// passes workOrderColumns; the whole-workspace activity read passes
// activityWorkOrderColumns, so it returns the same orders without either
// snapshot (component-web-task-surfaces invariant 19).
func (s *Store) listWorkspaceWorkOrders(ctx context.Context, columns string, now time.Time) ([]core.WorkOrder, error) {
	rows, err := s.boundary.Query(ctx, "SELECT "+columns+" FROM work_orders WHERE workspace_id=$1 ORDER BY created_at,id", workspace(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	orders := make([]core.WorkOrder, 0)
	for rows.Next() {
		order, scanErr := scanWorkOrder(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		orders = append(orders, store.ProjectWorkOrderAt(order, now))
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if err = s.hydrateWorkOrderAssignees(ctx, orders); err != nil {
		return nil, err
	}
	return orders, nil
}

// ListLiveWorkOrders applies the live-state predicate in SQL, so completed,
// cancelled, and submitted history is never read, and selects
// activityWorkOrderColumns, so no authority snapshot leaves the database
// (component-work-orders, Listing).
func (s *Store) ListLiveWorkOrders(ctx context.Context) ([]core.WorkOrder, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListLiveWorkOrders")
	now := time.Now().UTC().Truncate(time.Microsecond)
	sortBy, args := store.LiveWorkOrderSort([]any{workspace(ctx), liveWorkOrderStates()}, now, true)
	rows, err := s.boundary.Query(ctx, "SELECT "+activityWorkOrderColumns+" FROM work_orders WHERE workspace_id=$1 AND state = ANY($2::text[]) ORDER BY "+sortBy, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	orders := make([]core.WorkOrder, 0)
	for rows.Next() {
		order, scanErr := scanWorkOrder(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		orders = append(orders, store.ProjectWorkOrderAt(order, now))
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if err = s.hydrateWorkOrderAssignees(ctx, orders); err != nil {
		return nil, err
	}
	return orders, nil
}

func liveWorkOrderStates() []string {
	states := make([]string, len(store.LiveWorkOrderStates))
	for i, state := range store.LiveWorkOrderStates {
		states[i] = string(state)
	}
	return states
}

func (s *Store) ListLiveWorkOrderPage(ctx context.Context, q store.LiveWorkOrderQuery) ([]core.WorkOrder, int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListLiveWorkOrderPage")
	q.Now = q.Now.UTC().Truncate(time.Microsecond)
	where, args := store.LiveWorkOrderPredicate(workspace(ctx), q, true)
	total := 0
	if !q.Candidates {
		if err := s.boundary.QueryRow(ctx, "SELECT count(*) FROM work_orders WHERE "+where, args...).Scan(&total); err != nil {
			return nil, 0, err
		}
	}
	sortBy, args := store.LiveWorkOrderSort(args, q.Now, true)
	args = append(args, q.Limit, q.Offset)
	query := fmt.Sprintf("SELECT %s FROM work_orders WHERE %s ORDER BY %s LIMIT $%d OFFSET $%d", activityWorkOrderColumns, where, sortBy, len(args)-1, len(args))
	rows, err := s.boundary.Query(ctx, query, args...)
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

func (s *Store) hydrateWorkOrderAssignees(ctx context.Context, orders []core.WorkOrder) error {
	return hydrateWorkOrderAssigneesWith(ctx, s.boundary, orders)
}

// rowsQuerier is the read surface both the pool boundary and a pgx.Tx
// provide, so a read inside a transaction stays on that transaction's
// connection.
type rowsQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// hydrateWorkOrderAssigneesWith is hydrateWorkOrderAssignees over q.
func hydrateWorkOrderAssigneesWith(ctx context.Context, q rowsQuerier, orders []core.WorkOrder) error {
	if len(orders) == 0 {
		return nil
	}
	taskIDs := make([]string, 0, len(orders))
	seen := make(map[string]bool, len(orders))
	for i := range orders {
		if !seen[orders[i].TaskID] {
			seen[orders[i].TaskID] = true
			taskIDs = append(taskIDs, orders[i].TaskID)
		}
	}
	assignees, err := readTaskAssignees(ctx, q, workspace(ctx), taskIDs)
	if err != nil {
		return err
	}
	for i := range orders {
		orders[i].Assignee = assignees[orders[i].TaskID].Clone()
	}
	return nil
}

func (s *Store) ListCheckpointContextCandidates(ctx context.Context, requirementID string) ([]store.CheckpointContextCandidate, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListCheckpointContextCandidates")
	rows, err := s.queries.ListCheckpointContextCandidates(ctx, db.ListCheckpointContextCandidatesParams{
		WorkspaceID: workspace(ctx), RequirementID: requirementID,
	})
	if err != nil {
		return nil, err
	}
	result := make([]store.CheckpointContextCandidate, len(rows))
	for i, row := range rows {
		result[i] = store.CheckpointContextCandidate{ID: row.ID, Title: row.Title, State: core.TaskState(row.State)}
	}
	return result, nil
}

// listWorkOrdersForTasks reads the orders of an explicit task set, or the whole
// workspace when the set is empty, over activityWorkOrderColumns either way. It
// backs the activity-marker projection so a page-scoped caller pays for its
// page only and no caller reads a snapshot body (component-work-orders
// invariant 23).
func (s *Store) listWorkOrdersForTasks(ctx context.Context, taskIDs []string) ([]core.WorkOrder, error) {
	if len(taskIDs) == 0 {
		return s.listWorkspaceWorkOrders(ctx, activityWorkOrderColumns, time.Now().UTC())
	}
	rows, err := s.boundary.Query(ctx, "SELECT "+activityWorkOrderColumns+" FROM work_orders WHERE workspace_id=$1 AND task_id=ANY($2::text[]) ORDER BY created_at,id", workspace(ctx), taskIDs)
	if err != nil {
		return nil, err
	}
	rows = pgBatchFailureRows(ctx, "ListWorkOrdersForTasks", "orders", rows)
	defer rows.Close()
	orders := make([]core.WorkOrder, 0)
	for rows.Next() {
		order, scanErr := scanWorkOrder(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		orders = append(orders, store.ProjectWorkOrderAt(order, time.Now().UTC()))
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return orders, nil
}

// ListTaskWorkOrders is the projected per-task read of detail and next-action
// folds. It selects clockWorkOrderColumns, so neither pin body leaves the
// database; readers that render or recheck a pin use
// ListTaskWorkOrdersSnapshot (component-work-orders invariant 23).
func (s *Store) ListTaskWorkOrders(ctx context.Context, taskID string) ([]core.WorkOrder, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListTaskWorkOrders")
	rows, err := s.boundary.Query(ctx, "SELECT "+clockWorkOrderColumns+" FROM work_orders WHERE workspace_id=$1 AND task_id=$2 ORDER BY created_at,id", workspace(ctx), taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	orders := make([]core.WorkOrder, 0)
	for rows.Next() {
		order, scanErr := scanWorkOrder(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		orders = append(orders, store.ProjectWorkOrderAt(order, time.Now().UTC()))
	}
	return orders, rows.Err()
}

// ListTaskWorkOrdersStored backs the dispatcher's stage-hold fold, which reads
// no authority snapshot, so it selects activityWorkOrderColumns
// (component-work-orders invariant 23).
func (s *Store) ListTaskWorkOrdersStored(ctx context.Context, taskID string) ([]core.WorkOrder, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListTaskWorkOrdersStored")
	rows, err := s.boundary.Query(ctx, "SELECT "+activityWorkOrderColumns+" FROM work_orders WHERE workspace_id=$1 AND task_id=$2 ORDER BY created_at,id", workspace(ctx), taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	orders := make([]core.WorkOrder, 0)
	for rows.Next() {
		order, scanErr := scanWorkOrder(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		orders = append(orders, order)
	}
	return orders, rows.Err()
}

// ListTaskWorkOrderAuditPins reports which pin bodies the task's orders hold
// in one statement that returns no body: an array length and a join to the
// governance_snapshots row whose content the snapshot read selects; the
// (workspace_id, digest) key admits at most one such row
// (component-web-task-surfaces invariant 22).
func (s *Store) ListTaskWorkOrderAuditPins(ctx context.Context, taskID string) (map[string]store.WorkOrderAuditPins, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListTaskWorkOrderAuditPins")
	rows, err := s.boundary.Query(ctx, `SELECT w.id, COALESCE(jsonb_array_length(w.served_requirement_snapshot),0)>0, gs.digest IS NOT NULL
		FROM work_orders w LEFT JOIN governance_snapshots gs ON gs.workspace_id=w.workspace_id AND gs.digest=w.governance_snapshot_digest
		WHERE w.workspace_id=$1 AND w.task_id=$2 AND (COALESCE(jsonb_array_length(w.served_requirement_snapshot),0)>0 OR gs.digest IS NOT NULL)`, workspace(ctx), taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]store.WorkOrderAuditPins{}
	for rows.Next() {
		var id string
		var pins store.WorkOrderAuditPins
		if err := rows.Scan(&id, &pins.ServedRequirements, &pins.Governance); err != nil {
			return nil, err
		}
		out[id] = pins
	}
	return out, rows.Err()
}

func (s *Store) ListTaskWorkOrdersSnapshot(ctx context.Context, taskID string) ([]core.WorkOrder, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListTaskWorkOrdersSnapshot")
	rows, err := s.boundary.Query(ctx, "SELECT "+workOrderColumns+" FROM work_orders WHERE workspace_id=$1 AND task_id=$2 ORDER BY created_at,id", workspace(ctx), taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	orders := make([]core.WorkOrder, 0)
	for rows.Next() {
		order, scanErr := scanWorkOrder(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		orders = append(orders, store.ProjectWorkOrderAt(order, time.Now().UTC()))
	}
	return orders, rows.Err()
}

func lockWorkOrderTaskTx(ctx context.Context, tx pgx.Tx, workspaceID, taskID string) error {
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", "conveyor:task-operation:"+workspaceID+":"+taskID); err != nil {
		return err
	}
	key := fmt.Sprintf("conveyor:work-order-claim:%s:%s", workspaceID, taskID)
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", key)
	return err
}

func workOrderTaskIDTx(ctx context.Context, tx pgx.Tx, workspaceID, id string) (string, error) {
	var taskID string
	if err := tx.QueryRow(ctx, `SELECT task_id FROM work_orders WHERE workspace_id=$1 AND id=$2`, workspaceID, id).Scan(&taskID); err != nil {
		return "", notFound(err, "work order %s", id)
	}
	return taskID, nil
}

func (s *Store) ClaimWorkOrderCommand(ctx context.Context, lifecycleLease taskops.TaskLease, id string, claim core.WorkOrderClaim) (core.WorkOrder, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ClaimWorkOrderCommand")
	// The claim locks the task before any token row: it begins without the
	// transaction-start token check and checks its own token with
	// checkClaimWorkOrderTokenTx once the task and order are locked, so two
	// claims of one order never wait on each other's token rows.
	tx, err := s.begin(store.WithoutWorkOrderTokenBinding(ctx))
	if err != nil {
		return core.WorkOrder{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	taskID, err := workOrderTaskIDTx(ctx, tx, workspace(ctx), id)
	if err != nil {
		return core.WorkOrder{}, err
	}
	if strings.TrimSpace(claim.CompanionID) != "" {
		if err := lockCompanionOwnerRowsTx(ctx, tx, workspace(ctx), claim.OwnerUserID); err != nil {
			return core.WorkOrder{}, err
		}
	}
	// Session and client-token independence spans the implementation order and
	// every seat in a review round. Serialize all claims for one task before
	// locking an individual order so concurrent seats cannot both pass the
	// sibling check against an uncommitted peer.
	if err := lockWorkOrderTaskTx(ctx, tx, workspace(ctx), taskID); err != nil {
		return core.WorkOrder{}, err
	}
	order, err := scanWorkOrder(tx.QueryRow(ctx, "SELECT "+workOrderColumns+" FROM work_orders WHERE workspace_id=$1 AND id=$2 FOR UPDATE", workspace(ctx), id))
	if err != nil {
		return core.WorkOrder{}, notFound(err, "work order %s", id)
	}
	if !lifecycleLease.ValidForCommand(order.TaskID, string(core.WorkOrderCmdClaim)) {
		return core.WorkOrder{}, fmt.Errorf("work-order claim requires a valid taskops lease")
	}
	if !core.ValidWorkOrderStage(order.Stage) {
		return core.WorkOrder{}, store.InvalidOrderStageRefusal(order, fmt.Errorf("invalid work-order stage %s", order.Stage))
	}
	taskRow, err := s.queries.WithTx(tx).GetTask(ctx, db.GetTaskParams{ID: order.TaskID, WorkspaceID: workspace(ctx)})
	if err != nil {
		return core.WorkOrder{}, err
	}
	orderRows, listErr := tx.Query(ctx, `SELECT `+workOrderColumns+` FROM work_orders WHERE workspace_id=$1 AND task_id=$2 ORDER BY created_at,id`, workspace(ctx), order.TaskID)
	if listErr != nil {
		return core.WorkOrder{}, listErr
	}
	var taskOrders []core.WorkOrder
	for orderRows.Next() {
		candidate, scanErr := scanWorkOrder(orderRows)
		if scanErr != nil {
			orderRows.Close()
			return core.WorkOrder{}, scanErr
		}
		taskOrders = append(taskOrders, candidate)
	}
	if listErr = orderRows.Err(); listErr != nil {
		orderRows.Close()
		return core.WorkOrder{}, listErr
	}
	orderRows.Close()
	task := taskFromDB(taskRow)
	// A stored stale order is a queued order the clock has not yet returned
	// (component-work-orders invariant 5), so it meets the same refusals.
	if order.State == core.WorkOrderQueued || order.State == core.WorkOrderStale {
		if err := store.ClaimRecoveryRefusal(task, order, taskOrders); err != nil {
			return core.WorkOrder{}, err
		}
		eventRows, eventErr := tx.Query(ctx, `SELECT kind, payload_json FROM events WHERE workspace_id=$1 AND task_id=$2 ORDER BY at,id`, workspace(ctx), order.TaskID)
		if eventErr != nil {
			return core.WorkOrder{}, eventErr
		}
		var events []core.Event
		for eventRows.Next() {
			var kind string
			var payload []byte
			if scanErr := eventRows.Scan(&kind, &payload); scanErr != nil {
				eventRows.Close()
				return core.WorkOrder{}, scanErr
			}
			events = append(events, core.Event{Kind: kind, Payload: payload})
		}
		if eventErr = eventRows.Err(); eventErr != nil {
			eventRows.Close()
			return core.WorkOrder{}, eventErr
		}
		eventRows.Close()
		if err := store.ClaimPlanRevisionRefusal(task, events, order); err != nil {
			return core.WorkOrder{}, err
		}
	}
	// Review seats and risk orders run beside their peers
	// (component-task-lifecycle invariant 2).
	if order.Stage != core.StageReview && order.Stage != core.StageRisk {
		var activeSiblingID string
		var activeSiblingStage core.Stage
		activeErr := tx.QueryRow(ctx, `SELECT id, stage FROM work_orders
			WHERE workspace_id=$1 AND task_id=$2 AND (stage=$3 OR ($3='verify' AND stage='implement') OR ($3='implement' AND stage='verify')) AND id<>$4 AND state='claimed'
			ORDER BY created_at,id LIMIT 1`, workspace(ctx), order.TaskID, order.Stage, order.ID).Scan(&activeSiblingID, &activeSiblingStage)
		if activeErr == nil {
			return core.WorkOrder{}, store.ActiveClaimConflictRefusal(order, activeSiblingStage, fmt.Errorf("work order %s cannot be claimed while same-stage order %s is actively claimed", order.ID, activeSiblingID))
		}
		if !errors.Is(activeErr, pgx.ErrNoRows) {
			return core.WorkOrder{}, activeErr
		}
	}
	if strings.TrimSpace(claim.CompanionID) != "" {
		// A Companion claim is decided from the connection, its owner, and
		// the task's assignee read in this transaction, never from the
		// owner's capabilities (component-companions invariants 2 and 3).
		if err := companionClaimAdmissionTx(ctx, tx, workspace(ctx), claim, order); err != nil {
			return core.WorkOrder{}, store.CompanionRefusal(store.OpClaim, order, err)
		}
	} else {
		// A member's claim reads both assignee columns under the task's
		// claim serialization. A connection assignee is judged from its
		// allowed_stages read under a share lock on its row, so a stage edit
		// commits either before this read or after the claim
		// (component-work-orders invariant 10; component-companions
		// invariant 2).
		assignee, err := lockedTaskAssigneeIdentityTx(ctx, tx, workspace(ctx), order.TaskID, "")
		if err != nil {
			return core.WorkOrder{}, err
		}
		if assignee.IsCompanion() {
			if assignee.CompanionStages, err = sharedCompanionStagesTx(ctx, tx, workspace(ctx), assignee.CompanionID); err != nil {
				return core.WorkOrder{}, err
			}
		}
		if claim.OwnerUserID == "" {
			if credential, ok := store.CredentialFromContext(ctx); ok {
				claim.OwnerUserID = credential.OwnerUserID
			}
		}
		if err := store.MemberClaimRefusal(order.TaskID, assignee, claim.OwnerUserID, order.Stage); err != nil {
			return core.WorkOrder{}, store.AssignedElsewhereRefusal(store.OpClaim, order, err)
		}
	}
	if order.Stage == core.StageReview {
		accepted, acceptedErr := reviewSeatAcceptedTx(ctx, tx, workspace(ctx), order.TaskID, order.ID)
		if acceptedErr != nil {
			return core.WorkOrder{}, acceptedErr
		}
		if accepted {
			return core.WorkOrder{}, store.ReviewVerdictRecordedRefusal(store.OpClaim, order, fmt.Errorf("accepted review seat %s is terminal and cannot be claimed", id))
		}
	}
	now := time.Now().UTC()
	var blockingTaskIDs []string
	if order.Stage == core.StageImplement || order.Stage == core.StageVerify {
		blockingRows, blockingErr := tx.Query(ctx, `SELECT dependency.id
			FROM task_dependencies edge
			JOIN tasks dependency ON dependency.workspace_id=edge.workspace_id
				AND dependency.id=edge.depends_on_task_id
			WHERE edge.workspace_id=$1 AND edge.task_id=$2 AND dependency.state<>'merged'
			ORDER BY dependency.id`, workspace(ctx), order.TaskID)
		if blockingErr != nil {
			return core.WorkOrder{}, blockingErr
		}
		for blockingRows.Next() {
			var dependencyID string
			if err = blockingRows.Scan(&dependencyID); err != nil {
				blockingRows.Close()
				return core.WorkOrder{}, err
			}
			blockingTaskIDs = append(blockingTaskIDs, dependencyID)
		}
		if err = blockingRows.Err(); err != nil {
			blockingRows.Close()
			return core.WorkOrder{}, err
		}
		blockingRows.Close()
		if len(blockingTaskIDs) > 0 {
			return core.WorkOrder{}, store.DependenciesUnmergedRefusal(order, fmt.Errorf("task %s is blocked by unmerged dependencies: %s", order.TaskID, strings.Join(blockingTaskIDs, ", ")))
		}
		if !order.QueueBlockedAt.IsZero() {
			order.QueueDeadline = order.QueueDeadline.Add(now.Sub(order.QueueBlockedAt))
			if _, err = tx.Exec(ctx, `UPDATE work_orders SET queue_deadline=$1,queue_blocked_at=NULL,updated_at=$2
				WHERE workspace_id=$3 AND id=$4`, order.QueueDeadline, now, workspace(ctx), order.ID); err != nil {
				return core.WorkOrder{}, err
			}
			order.QueueBlockedAt = time.Time{}
		}
	}
	if (order.State == core.WorkOrderQueued || order.State == core.WorkOrderClaimed) &&
		!order.ExecutionDeadline.IsZero() && !order.ExecutionDeadline.After(now) {
		order, err = s.transitionWorkOrderTx(ctx, tx, order, core.WorkOrderCmdTimeout, "work_order.timed_out", now)
		if err != nil {
			return core.WorkOrder{}, err
		}
		if err = tx.Commit(ctx); err != nil {
			return core.WorkOrder{}, err
		}
		return core.WorkOrder{}, store.ExecutionDeadlineRefusal(store.OpClaim, order, fmt.Errorf("%w: %s", store.ErrWorkOrderTimedOut, id))
	}
	// No queue deadline refuses a claim. A stored stale order returns to
	// queued in the claim's transaction and is then claimed in its queue
	// position; a refused claim leaves that return to the next clock fire
	// (component-work-orders invariant 5; req-task-lifecycle-and-queue
	// AC-9.5).
	if order.State == core.WorkOrderStale {
		if order, err = s.normalizeLegacyStaleTx(ctx, tx, order, now); err != nil {
			return core.WorkOrder{}, err
		}
	}
	if order.State == core.WorkOrderTimedOut {
		return core.WorkOrder{}, store.ExecutionDeadlineRefusal(store.OpClaim, order, fmt.Errorf("%w: %s", store.ErrWorkOrderTimedOut, id))
	}
	if order.State == core.WorkOrderClaimed && order.LeaseExpiresAt.After(now) {
		return core.WorkOrder{}, store.WorkOrderAlreadyClaimed(order)
	}
	if order.State == core.WorkOrderClaimed {
		if _, err = s.expireWorkOrderClaimTx(ctx, tx, order, now); err != nil {
			return core.WorkOrder{}, err
		}
		if err = tx.Commit(ctx); err != nil {
			return core.WorkOrder{}, err
		}
		return core.WorkOrder{}, store.ClaimExpiredLeaseRefusal(order, now, fmt.Errorf("work order %s lease expired; operator recovery is required", id))
	}
	if order.State != core.WorkOrderQueued && order.State != core.WorkOrderClaimed {
		return core.WorkOrder{}, store.OrderNotClaimableRefusal(order, fmt.Errorf("work order %s is not claimable", id))
	}
	if !order.ClaimableAt(now) {
		if order.RetrySuppressed {
			return core.WorkOrder{}, store.ClaimStopRefusal(order, fmt.Errorf("work order %s automatic retry is suppressed; operator recovery is required", id))
		}
		return core.WorkOrder{}, store.RetryBackoffRefusal(order, fmt.Errorf("work order %s is in retry backoff until %s", id, order.NextRetryAt.Format(time.RFC3339Nano)))
	}
	hash := ""
	if claim.ClientToken != "" {
		hash = fmt.Sprintf("%x", sha256.Sum256([]byte(claim.ClientToken)))
	}
	if order.Stage == core.StageReview {
		var blocked bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM work_orders
			WHERE workspace_id=$1 AND task_id=$2 AND id<>$3
			AND (stage='implement' OR (stage='review' AND review_round=$4))
			AND (($5 <> '' AND session_id=$5) OR ($6 <> '' AND client_token_hash=$6)))
			OR EXISTS (SELECT 1 FROM events e JOIN tasks t ON t.id=e.task_id
			WHERE t.workspace_id=$1 AND e.task_id=$2 AND e.kind='work_order.claimed'
			AND e.payload_json->>'id'<>$3
			AND (e.payload_json->>'stage'='implement' OR (e.payload_json->>'stage'='review' AND COALESCE((e.payload_json->>'review_round')::integer,0)=$4))
			AND $5<>'' AND e.payload_json->>'session_id'=$5)`,
			workspace(ctx), order.TaskID, order.ID, order.ReviewRound, claim.SessionID, hash).Scan(&blocked); err != nil {
			return core.WorkOrder{}, err
		}
		if blocked {
			return core.WorkOrder{}, store.ReviewNotIndependentRefusal(order, fmt.Errorf("self-review forbidden: review session independence requires a fresh session and client token"))
		}
		if err := store.ReviewSeatModelRefusal(task, order, claim.Model, taskOrders, now); err != nil {
			return core.WorkOrder{}, store.ReviewSeatModelClaimRefusal(order, claim.Model, err)
		}
		order.ModelEnforcement = "self-reported"
	}
	// A risk order is claimable only by a session independent of the task's
	// planning, implementation, and review (req-risk-based-review AC-12.1).
	// The refusal returns before any write, so the order stays claimable.
	tokenHistoryGaps, err := riskClaimCheckTx(ctx, tx, order, claim.SessionID, hash, taskOrders)
	if err != nil {
		return core.WorkOrder{}, store.RiskNotIndependentRefusal(order, err)
	}
	if !order.ExecutionStartedAt.IsZero() && order.ExecutionDeadline.IsZero() && claim.ExecutionTimeout > 0 {
		order.ExecutionDeadline = order.ExecutionStartedAt.Add(claim.ExecutionTimeout)
		if !order.ExecutionDeadline.After(now) {
			if _, err = tx.Exec(ctx, `UPDATE work_orders SET execution_deadline=$1 WHERE workspace_id=$2 AND id=$3`, order.ExecutionDeadline, workspace(ctx), id); err != nil {
				return core.WorkOrder{}, err
			}
			order, err = s.transitionWorkOrderTx(ctx, tx, order, core.WorkOrderCmdTimeout, "work_order.timed_out", now)
			if err != nil {
				return core.WorkOrder{}, err
			}
			if err = tx.Commit(ctx); err != nil {
				return core.WorkOrder{}, err
			}
			return core.WorkOrder{}, store.ExecutionDeadlineRefusal(store.OpClaim, order, fmt.Errorf("%w: %s", store.ErrWorkOrderTimedOut, id))
		}
	}
	if err := checkClaimWorkOrderTokenTx(ctx, tx, workspace(ctx), order, claim); err != nil {
		return core.WorkOrder{}, err
	}
	lease := claim.Lease
	if lease <= 0 {
		lease = core.DefaultWorkOrderClaimLease
	}
	if _, transitionErr := core.TransitionWorkOrder(order.State, core.WorkOrderCmdClaim); transitionErr != nil {
		return core.WorkOrder{}, transitionErr
	}
	expires := now.Add(lease)
	executionStarted, executionDeadline := order.ExecutionStartedAt, order.ExecutionDeadline
	if executionStarted.IsZero() {
		executionStarted = now
		if claim.ExecutionTimeout > 0 {
			executionDeadline = now.Add(claim.ExecutionTimeout)
		}
	}
	attemptID := core.NewWorkOrderAttemptID()
	repin := false
	if order.Stage == core.StageVerify {
		records, recordsErr := s.queries.WithTx(tx).ListVerificationRecords(ctx, workspace(ctx), order.TaskID, store.VerificationRepinTables)
		if recordsErr != nil {
			return core.WorkOrder{}, recordsErr
		}
		repin = store.VerifyClaimRepinsAuthority(order, verificationRows(records))
	}
	// claimRequirements feeds the UPDATE below. A review seat of a task whose
	// verify stage is on takes the pins of the sealed context its round names
	// at its first claim, and keeps them after; the claim's own snapshots are
	// never read (DEC-185(4); feature-stops-clear-themselves change 4).
	claimRequirements, claimGovernance := claim.Requirements, claim.Governance
	if store.ReviewSeatTakesVerifiedPins(task, order) {
		claimRequirements, claimGovernance = nil, nil
		if store.ReviewSeatFirstPin(order) {
			claimRequirements, claimGovernance, err = verifiedReviewSeatPinsTx(ctx, tx, s.queries.WithTx(tx), task, order)
			if err != nil {
				return core.WorkOrder{}, err
			}
		}
	}
	store.PinClaimGovernance(&order, claimGovernance, repin)
	prepared, err := store.PrepareClaimDelivery(order, claim.Delivery)
	if err != nil {
		return core.WorkOrder{}, err
	}
	// Only a Companion claim stores the claim attribution; a claim by a
	// person stores NULL in all three columns, also when OwnerUserID names
	// that person (component-companions; component-work-orders).
	companionID, companionOwner, companionHandle := store.CompanionClaimAttribution(claim)
	digest, persistErr := persistGovernanceSnapshot(ctx, tx, workspace(ctx), order.GovernanceSnapshot)
	if persistErr != nil {
		return core.WorkOrder{}, persistErr
	}
	row := tx.QueryRow(ctx, "UPDATE work_orders SET state='claimed', claimant_id=$1, session_id=$2, attempt_id=$3, client_token_hash=$4, agent=$5, model=$6, worker_id=$7, lease_expires_at=$8, execution_started_at=$9, execution_deadline=$10, model_enforcement=$11, updated_at=$12, served_requirement_snapshot=CASE WHEN $17 AND $13::jsonb IS NOT NULL THEN $13::jsonb ELSE COALESCE(served_requirement_snapshot,$13::jsonb) END, governance_snapshot_digest=COALESCE($14, governance_snapshot_digest), companion_id=NULLIF($18,''), owner_user_id=NULLIF($19,''), agent_handle=NULLIF($20,'') WHERE workspace_id=$15 AND id=$16 RETURNING "+workOrderColumns,
		claim.ClaimantID, claim.SessionID, attemptID, hash, claim.Agent, claim.Model, "", expires,
		executionStarted, nullableTimeValue(executionDeadline), order.ModelEnforcement, now, servedRequirementSnapshotJSON(claimRequirements), digest, workspace(ctx), id, repin,
		companionID, companionOwner, companionHandle)
	order, err = scanWorkOrder(row)
	if err != nil {
		return core.WorkOrder{}, err
	}
	if err = bindClaimWorkOrderTokensTx(ctx, tx, workspace(ctx), order, claim, now); err != nil {
		return core.WorkOrder{}, err
	}
	q := s.queries.WithTx(tx)
	if _, err := tx.Exec(ctx, `UPDATE jobs SET state='running', model_tier=$1,
		started_at=COALESCE(started_at,$2), updated_at=$2 WHERE id=$3`, claim.Model, executionStarted, order.JobID); err != nil {
		return core.WorkOrder{}, err
	}
	if err = refreshTaskActivityColumns(ctx, tx, order.TaskID); err != nil {
		return core.WorkOrder{}, err
	}
	if err = recordClaimIdentityTx(ctx, tx, order, hash, now); err != nil {
		return core.WorkOrder{}, err
	}
	var taskState core.TaskState
	if err = tx.QueryRow(ctx, `SELECT state FROM tasks WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspace(ctx), order.TaskID).Scan(&taskState); err != nil {
		return core.WorkOrder{}, err
	}
	// A risk order stands beside the serial stage, so its claim leaves the
	// task state as it is (component-work-orders invariant 62).
	if taskState == core.TaskQueued && order.Stage != core.StageRisk {
		nextTaskState, transitionErr := core.TransitionTask(taskState, core.TaskOrderClaim)
		if transitionErr != nil {
			return core.WorkOrder{}, transitionErr
		}
		if _, err = tx.Exec(ctx, `UPDATE tasks SET state=$1,gate_kind=$2,updated_at=$3 WHERE workspace_id=$4 AND id=$5 AND state=$6`, nextTaskState, string(core.GateKindFor(nextTaskState, core.TaskOrderClaim)), now, workspace(ctx), order.TaskID, taskState); err != nil {
			return core.WorkOrder{}, err
		}
		if err = insertEvent(ctx, q, core.Event{TaskID: order.TaskID, JobID: order.JobID, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": taskState, "to": nextTaskState, "command": core.TaskOrderClaim}), At: now}); err != nil {
			return core.WorkOrder{}, err
		}
	}
	// An implement claim advances each attached design to its current
	// confirmed version in the claim's transaction, before the session reads
	// the order. The read takes no design row lock, so the claim never waits
	// on a concurrent confirmation, and a failed read or append rolls back the
	// whole claim (DEC-185(2); feature-stops-clear-themselves).
	if order.Stage == core.StageImplement {
		if err = claimRepinTaskDesignContextTx(ctx, tx, q, workspace(ctx), order.TaskID, now); err != nil {
			return core.WorkOrder{}, err
		}
	}
	// A successful claim clears the order's claim-failure record in the claim
	// transaction (component-work-orders, Claim admission).
	if _, err := tx.Exec(ctx, `DELETE FROM work_order_claim_failures WHERE workspace_id=$1 AND work_order_id=$2`, workspace(ctx), order.ID); err != nil {
		return core.WorkOrder{}, err
	}
	if err := insertEvent(ctx, q, core.Event{TaskID: order.TaskID, JobID: order.JobID, Kind: "work_order.claimed", Payload: store.WorkOrderEventPayload(order)}); err != nil {
		return core.WorkOrder{}, err
	}
	// An admitted risk claim records any earlier token history it could not
	// verify on the risk order's activity (req-risk-based-review AC-12.1).
	if event, incomplete := store.RiskTokenHistoryIncomplete(order, tokenHistoryGaps, now); incomplete {
		if err := insertEvent(ctx, q, event); err != nil {
			return core.WorkOrder{}, err
		}
	}
	if prepared != nil {
		if err := insertClaimDeliveryTx(ctx, tx, order.ID, order.AttemptID, prepared.ClaimDelivery); err != nil {
			return core.WorkOrder{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return core.WorkOrder{}, err
	}
	order.PreparedDelivery = prepared
	return order, nil
}

func (s *Store) RedispatchWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, id string, queueTimeout time.Duration) (core.WorkOrder, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RedispatchWorkOrderCommand")
	if queueTimeout <= 0 {
		return core.WorkOrder{}, fmt.Errorf("work-order queue timeout must be positive")
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return core.WorkOrder{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	taskID, err := workOrderTaskIDTx(ctx, tx, workspace(ctx), id)
	if err != nil {
		return core.WorkOrder{}, err
	}
	if err = lockWorkOrderTaskTx(ctx, tx, workspace(ctx), taskID); err != nil {
		return core.WorkOrder{}, err
	}
	order, err := scanWorkOrder(tx.QueryRow(ctx, "SELECT "+workOrderColumns+" FROM work_orders WHERE workspace_id=$1 AND id=$2 FOR UPDATE", workspace(ctx), id))
	if err != nil {
		return core.WorkOrder{}, notFound(err, "work order %s", id)
	}
	if !lease.ValidForCommand(order.TaskID, string(core.WorkOrderCmdRedispatch)) {
		return core.WorkOrder{}, fmt.Errorf("work-order redispatch requires a valid taskops lease")
	}
	now := time.Now().UTC()
	if order.State == core.WorkOrderClaimed && order.LeaseExpiresAt.After(now) {
		return core.WorkOrder{}, core.OrderClaimActive(order)
	}
	projected := store.ProjectWorkOrderAt(order, now)
	if projected.State != core.WorkOrderStale {
		return core.WorkOrder{}, core.OrderNotStale(projected)
	}
	if !projected.ExecutionStartedAt.IsZero() {
		return core.WorkOrder{}, core.OrderPreviouslyClaimed(projected)
	}
	if err = workOrderSupersessionGuardTx(ctx, tx, workspace(ctx), projected, core.RecoveryOpRedispatch); err != nil {
		return core.WorkOrder{}, err
	}
	if order.State != core.WorkOrderStale {
		return core.WorkOrder{}, core.OrderNotStale(order)
	}
	if _, transitionErr := core.TransitionWorkOrder(order.State, core.WorkOrderCmdRedispatch); transitionErr != nil {
		return core.WorkOrder{}, transitionErr
	}
	order, err = writeRedispatchedWorkOrder(ctx, tx, id, now, queueTimeout, 0, time.Time{}, true, store.AnswerCheckpoint(ctx, order.Checkpoint, now))
	if err != nil {
		return core.WorkOrder{}, err
	}
	if _, err = tx.Exec(ctx, `UPDATE jobs SET state='pending', started_at=NULL,
		ended_at=NULL, updated_at=$1 WHERE id=$2`, now, order.JobID); err != nil {
		return core.WorkOrder{}, err
	}
	if err = refreshTaskActivityColumns(ctx, tx, order.TaskID); err != nil {
		return core.WorkOrder{}, err
	}
	q := s.queries.WithTx(tx)
	if order.Stage == core.StageImplement {
		if err = repinTaskDesignContextTx(ctx, tx, q, workspace(ctx), order.TaskID, now); err != nil {
			return core.WorkOrder{}, err
		}
	}
	if err = insertEvent(ctx, q, core.Event{TaskID: order.TaskID, JobID: order.JobID, Kind: "work_order.redispatched", Payload: core.JSONPayload(map[string]any{"work_order_id": id, "prior_state": core.WorkOrderStale, "new_state": order.State, "command": core.WorkOrderCmdRedispatch, "reason": "stale never-claimed queue redispatch"}), At: now}); err != nil {
		return core.WorkOrder{}, err
	}
	if err = retireWorkOrderSiblingsTx(ctx, tx, q, workspace(ctx), order, "superseded by stale redispatch", now, false); err != nil {
		return core.WorkOrder{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return core.WorkOrder{}, err
	}
	return order, nil
}

func reviewSeatAcceptedTx(ctx context.Context, tx pgx.Tx, workspaceID, taskID, workOrderID string) (bool, error) {
	var accepted bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM events e
		JOIN tasks t ON t.id=e.task_id
		WHERE t.workspace_id=$1 AND e.task_id=$2 AND e.kind='review.accepted'
		AND e.payload_json->>'review_work_order_id'=$3
	)`, workspaceID, taskID, workOrderID).Scan(&accepted)
	return accepted, err
}

func (s *Store) RecoverWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, id, requestID, direction string, queueTimeout time.Duration, refreeze ...*store.RecoveryRefreeze) (core.WorkOrder, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RecoverWorkOrderCommand")
	clean, sanitationErr := store.SanitizeVerificationRecovery(ctx, s)
	if sanitationErr != nil {
		return core.WorkOrder{}, sanitationErr
	}
	ctx = clean
	if err := store.AuthorizeVerificationRecovery(ctx, s); err != nil {
		return core.WorkOrder{}, err
	}
	var err error
	direction, err = core.NormalizeWorkOrderOperatorDirection(direction)
	if err != nil {
		return core.WorkOrder{}, err
	}
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return core.WorkOrder{}, store.RecoveryRequestIDMissing()
	}
	if queueTimeout <= 0 {
		return core.WorkOrder{}, fmt.Errorf("work-order queue timeout must be positive")
	}
	wait, err := store.PrepareRecoveryWait(ctx, requestID, direction)
	if err != nil {
		return core.WorkOrder{}, err
	}
	tx, err := s.begin(ctx)
	if err != nil {
		return core.WorkOrder{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if wait != nil {
		if err = lockRecoveryWaitTx(ctx, tx, *wait); err != nil {
			return core.WorkOrder{}, err
		}
	}
	taskID, err := workOrderTaskIDTx(ctx, tx, workspace(ctx), id)
	if wait != nil && errors.Is(err, store.ErrNotFound) {
		return core.WorkOrder{}, store.RecoveryWaitRefusal(store.RecoveryWaitOrderNotFoundCode, "", err)
	}
	if err != nil {
		return core.WorkOrder{}, err
	}
	if err = lockWorkOrderTaskTx(ctx, tx, workspace(ctx), taskID); err != nil {
		return core.WorkOrder{}, err
	}
	var waitStates map[string]core.TaskState
	if wait != nil {
		if waitStates, err = lockDependencyTasksTx(ctx, tx, taskID, wait.TargetID); err != nil {
			return core.WorkOrder{}, err
		}
	}
	order, err := scanWorkOrder(tx.QueryRow(ctx, "SELECT "+workOrderColumns+" FROM work_orders WHERE workspace_id=$1 AND id=$2 FOR UPDATE", workspace(ctx), id))
	if err != nil {
		return core.WorkOrder{}, notFound(err, "work order %s", id)
	}
	if !lease.ValidForCommand(order.TaskID, string(core.WorkOrderCmdRecover)) {
		return core.WorkOrder{}, fmt.Errorf("work-order recovery requires a valid taskops lease")
	}
	if wait != nil {
		replay, replayErr := recoveryWaitReplayTx(ctx, tx, order, *wait)
		if replayErr != nil {
			return core.WorkOrder{}, replayErr
		}
		if replay {
			return store.ProjectWorkOrderAt(order, time.Now().UTC()), nil
		}
		if err = wait.Refusal(ctx, order, waitStates); err != nil {
			return core.WorkOrder{}, err
		}
	}
	if store.VerificationRecoveryFromContext(ctx) != nil {
		if err = workOrderSupersessionGuardTx(ctx, tx, workspace(ctx), store.ProjectWorkOrderAt(order, time.Now().UTC()), core.RecoveryOpRecover); err != nil {
			return core.WorkOrder{}, err
		}
		q := s.queries.WithTx(tx)
		records, e := q.ListVerificationRecords(ctx, workspace(ctx), taskID, store.VerificationRecoveryTables)
		if e != nil {
			return core.WorkOrder{}, e
		}
		task, e := q.GetTask(ctx, db.GetTaskParams{ID: taskID, WorkspaceID: workspace(ctx)})
		if e != nil {
			return core.WorkOrder{}, e
		}
		changes, events, e := store.PrepareVerificationRecovery(ctx, taskFromDB(task), order, verificationRows(records), requestID, time.Now().UTC())
		if e != nil {
			return core.WorkOrder{}, e
		}
		for _, r := range changes {
			if _, e = tx.Exec(ctx, "UPDATE "+r.Table+" SET state=$1,body=$2 WHERE workspace_id=$3 AND id=$4", r.State, r.Body, workspace(ctx), r.ID); e != nil {
				return core.WorkOrder{}, e
			}
		}
		for _, event := range events {
			if e = insertEvent(ctx, q, event); e != nil {
				return core.WorkOrder{}, e
			}
		}
		if e = store.VerificationFault(ctx, "recovery"); e != nil {
			return core.WorkOrder{}, e
		}
	}
	var duplicate bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM work_order_recoveries WHERE workspace_id=$1 AND work_order_id=$2 AND request_id=$3)`, workspace(ctx), id, requestID).Scan(&duplicate); err != nil {
		return core.WorkOrder{}, err
	}
	if duplicate {
		if err = tx.Commit(ctx); err != nil {
			return core.WorkOrder{}, err
		}
		return order, nil
	}
	now := time.Now().UTC()
	projected := store.ProjectWorkOrderAt(order, now)
	if err = workOrderSupersessionGuardTx(ctx, tx, workspace(ctx), projected, core.RecoveryOpRecover); err != nil {
		return core.WorkOrder{}, err
	}
	if refusal := core.WorkOrderRecoverStateRefusalError(projected); refusal != nil {
		return core.WorkOrder{}, store.Refuse(refusal)
	}
	if wait != nil {
		if _, err = addTaskDependencyTx(ctx, tx, s.queries.WithTx(tx), wait.Dependency(order.TaskID), wait.Actor, now); err != nil {
			return core.WorkOrder{}, store.RecoveryWaitDependencyRefusal(order.TaskID, err)
		}
		if err = store.VerificationFault(ctx, "wait_recovery"); err != nil {
			return core.WorkOrder{}, err
		}
	}
	prior := order.LastAttemptOutcome
	priorAttemptID := order.LastAttemptID
	priorState := order.State
	priorFailureCategory := order.LastFailureCategory
	priorNextRetryAt := order.NextRetryAt
	priorTransientFailures := 0
	if priorFailureCategory == core.WorkOrderFailureTransientConnectivity {
		if err = tx.QueryRow(ctx, `SELECT COALESCE((payload_json->>'consecutive_transient_failures')::integer, 0) FROM events WHERE workspace_id=$1 AND task_id=$2 AND job_id=$3 AND kind IN ('work_order.child_failed','work_order.stalled') ORDER BY at DESC, id DESC LIMIT 1`, workspace(ctx), order.TaskID, order.JobID).Scan(&priorTransientFailures); errors.Is(err, pgx.ErrNoRows) {
			priorTransientFailures = 0
		} else if err != nil {
			return core.WorkOrder{}, err
		}
	}
	lifecycleCommand := core.WorkOrderCmdRecover
	eventKind := "work_order.recovered"
	if priorState == core.WorkOrderQueued {
		// Resetting retry metadata on an already-queued order is not a lifecycle
		// transition. Keep the historical event kind without mislabeling this
		// operator action as W14.
		lifecycleCommand = ""
		eventKind = "work_order.redispatched"
	}
	if lifecycleCommand != "" {
		if _, transitionErr := core.TransitionWorkOrder(priorState, lifecycleCommand); transitionErr != nil {
			return core.WorkOrder{}, transitionErr
		}
	}
	if len(refreeze) != 0 && refreeze[0] != nil {
		order.ExecutionTimeoutText = refreeze[0].ExecutionTimeoutText
	}
	order, err = writeRecoveredWorkOrder(ctx, tx, id, now, queueTimeout, direction, order.ExecutionTimeoutText, store.RecoveredAttemptOutcome(ctx, order), 0, time.Time{}, store.AnswerCheckpoint(ctx, order.Checkpoint, now))
	if errors.Is(err, pgx.ErrNoRows) {
		return core.WorkOrder{}, store.Refuse(core.OrderRecoveryChanged(fmt.Errorf("work order %s changed during recovery", id), order.TaskID))
	}
	if err != nil {
		return core.WorkOrder{}, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO work_order_recoveries (workspace_id,work_order_id,request_id,created_at) VALUES ($1,$2,$3,$4)`, workspace(ctx), id, requestID, now); err != nil {
		return core.WorkOrder{}, err
	}
	q := s.queries.WithTx(tx)
	if order.Stage == core.StageImplement {
		if err = repinTaskDesignContextTx(ctx, tx, q, workspace(ctx), order.TaskID, now); err != nil {
			return core.WorkOrder{}, err
		}
	}
	if _, err = tx.Exec(ctx, `UPDATE jobs SET state='pending',started_at=NULL,ended_at=NULL,updated_at=$1 WHERE id=$2`, now, order.JobID); err != nil {
		return core.WorkOrder{}, err
	}
	if err = refreshTaskActivityColumns(ctx, tx, order.TaskID); err != nil {
		return core.WorkOrder{}, err
	}
	if err = insertEvent(ctx, q, core.Event{TaskID: order.TaskID, JobID: order.JobID, Kind: eventKind, Payload: core.JSONPayload(map[string]any{"attempt_id": priorAttemptID, "workspace_id": workspace(ctx), "work_order_id": id, "request_id": requestID, "prior_state": priorState, "prior_outcome": prior, "new_state": order.State, "command": lifecycleCommand, "reason": "operator recovery", "direction": direction, "failure_category": priorFailureCategory, "consecutive_transient_failures": priorTransientFailures, "next_retry_at": priorNextRetryAt}), At: now}); err != nil {
		return core.WorkOrder{}, err
	}
	if wait != nil {
		// The add paused the task's queued orders. An order that was not queued
		// then is queued now and waits too.
		if err = tx.QueryRow(ctx, `UPDATE work_orders SET queue_blocked_at=COALESCE(queue_blocked_at,$1) WHERE workspace_id=$2 AND id=$3 RETURNING queue_blocked_at`, now, workspace(ctx), id).Scan(&order.QueueBlockedAt); err != nil {
			return core.WorkOrder{}, err
		}
		order.Claimable = false
	}
	if err = tx.Commit(ctx); err != nil {
		return core.WorkOrder{}, err
	}
	if wait != nil {
		store.NoteMutationCommitted(ctx)
	}
	return order, nil
}

// lockRecoveryWaitTx locks the person's account and role rows, reads the role
// under those locks, and takes the workspace's edge lock. A role change or a
// removal commits before the read or waits for this recovery. The edge lock
// comes before the task locks, as a start over takes them.
func lockRecoveryWaitTx(ctx context.Context, tx pgx.Tx, wait store.RecoveryWait) error {
	if err := lockCompanionOwnerRowsTx(ctx, tx, workspace(ctx), wait.UserID()); err != nil {
		return err
	}
	var role core.WorkspaceRole
	err := tx.QueryRow(ctx, `SELECT b.role FROM workspace_role_bindings b JOIN users u ON u.id=b.user_id`+liveWorkspaceJoin+`
		WHERE b.workspace_id=$1 AND b.user_id=$2 AND u.status='active'`, workspace(ctx), wait.UserID()).Scan(&role)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if !store.RecoveryWaitRoleAllows(ctx, role) {
		return store.RecoveryWaitRefusal(store.RecoveryWaitForbiddenCode, "", nil)
	}
	return lockDependencyEdgesTx(ctx, tx, workspace(ctx))
}

// recoveryWaitReplayTx reads both receipts of the request ID and reports
// whether the request already happened.
func recoveryWaitReplayTx(ctx context.Context, tx pgx.Tx, order core.WorkOrder, wait store.RecoveryWait) (bool, error) {
	var receipts store.RecoveryWaitReceipts
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM work_order_recoveries WHERE workspace_id=$1 AND work_order_id=$2 AND request_id=$3)`,
		workspace(ctx), order.ID, wait.RequestID).Scan(&receipts.Recovered); err != nil {
		return false, err
	}
	var err error
	if receipts.Addition, receipts.Actor, _, err = dependencyAdditionTx(ctx, tx, wait.RequestID); err != nil {
		return false, err
	}
	return wait.Replay(order.TaskID, receipts)
}

// terminalOrphanTasksSQL selects, in task-ID order and bounded by $3, merged or
// closed tasks of workspace $1 that still hold a non-terminal order, so the
// order clock retires them without a due transition (component-work-orders
// "Three clocks").
const terminalOrphanTasksSQL = `SELECT t.id FROM tasks t WHERE t.workspace_id=$1 AND t.state IN ('merged','closed')
		AND EXISTS (SELECT 1 FROM work_orders o WHERE o.workspace_id=t.workspace_id AND o.task_id=t.id AND o.state NOT IN ('completed','cancelled'))
		ORDER BY t.id LIMIT $3`

func (s *Store) ListElapsedWorkOrderTaskIDs(ctx context.Context, now time.Time) ([]string, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListElapsedWorkOrderTaskIDs")
	bound, policyErr := clockPolicyBound(ctx, s)
	if policyErr != nil {
		return nil, policyErr
	}
	query := `SELECT DISTINCT task_id FROM work_orders
		WHERE workspace_id=$1 AND (
			(state IN ('queued','claimed') AND execution_deadline IS NOT NULL AND execution_deadline <= $2)
			OR (state='claimed' AND lease_expires_at IS NOT NULL AND lease_expires_at <= $2)
			OR state='stale'`
	if bound != 0 {
		query += automaticRecoveryElapsedSQL
	}
	query += answeredAuthorityElapsedSQL
	query += ` OR task_id IN (` + terminalOrphanTasksSQL + `)) ORDER BY task_id`
	rows, err := s.boundary.Query(ctx, query, workspace(ctx), now, store.TerminalOrphanTaskBatch)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []string
	for rows.Next() {
		var taskID string
		if err = rows.Scan(&taskID); err != nil {
			return nil, err
		}
		result = append(result, taskID)
	}
	return result, rows.Err()
}

func (s *Store) ApplyWorkOrderClock(ctx context.Context, lease taskops.TaskLease, taskID string, now time.Time) (int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ApplyWorkOrderClock")
	if !lease.ValidFor(taskID) {
		return 0, fmt.Errorf("work-order lifecycle mutation requires a valid taskops lease")
	}
	count := 0
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		key := "conveyor:task-operation:" + workspace(ctx) + ":" + taskID
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", key); err != nil {
			return err
		}
		// An order of a terminal task has no clock: retire what history left
		// open instead of marking it stale or timed_out (component-work-orders
		// "Three clocks").
		var taskState core.TaskState
		if err := tx.QueryRow(ctx, `SELECT state FROM tasks WHERE workspace_id=$1 AND id=$2`, workspace(ctx), taskID).Scan(&taskState); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if core.TaskTerminal(taskState) {
			actor := store.ActorFromContext(ctx)
			retired, err := cancelTaskWorkOrdersTx(ctx, tx, q, taskID, "", actor.ID, actor.Role, now)
			count = len(retired)
			return err
		}
		rows, err := tx.Query(ctx, "SELECT "+clockWorkOrderColumns+" FROM work_orders WHERE workspace_id=$1 AND task_id=$2 AND state IN ('queued','claimed','stale') FOR UPDATE", workspace(ctx), taskID)
		if err != nil {
			return err
		}
		var orders []core.WorkOrder
		for rows.Next() {
			order, scanErr := scanWorkOrder(rows)
			if scanErr != nil {
				rows.Close()
				return scanErr
			}
			orders = append(orders, order)
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		var dependencyBlocked bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM task_dependencies edge
			JOIN tasks dependency ON dependency.workspace_id=edge.workspace_id
				AND dependency.id=edge.depends_on_task_id
			WHERE edge.workspace_id=$1 AND edge.task_id=$2 AND dependency.state<>'merged'
		)`, workspace(ctx), taskID).Scan(&dependencyBlocked); err != nil {
			return err
		}
		for _, order := range orders {
			if order.State == core.WorkOrderStale {
				if _, err = s.normalizeLegacyStaleTx(ctx, tx, order, now); err != nil {
					return err
				}
				count++
				continue
			}
			if (order.Stage == core.StageImplement || order.Stage == core.StageVerify) && order.State == core.WorkOrderQueued {
				if dependencyBlocked {
					if order.QueueBlockedAt.IsZero() {
						if _, err = tx.Exec(ctx, `UPDATE work_orders SET queue_blocked_at=$1,updated_at=$1
							WHERE workspace_id=$2 AND id=$3 AND queue_blocked_at IS NULL`,
							now, workspace(ctx), order.ID); err != nil {
							return err
						}
					}
					continue
				}
				if !order.QueueBlockedAt.IsZero() {
					order.QueueDeadline = order.QueueDeadline.Add(now.Sub(order.QueueBlockedAt))
					if _, err = tx.Exec(ctx, `UPDATE work_orders
						SET queue_deadline=$1,queue_blocked_at=NULL,updated_at=$2
						WHERE workspace_id=$3 AND id=$4`,
						order.QueueDeadline, now, workspace(ctx), order.ID); err != nil {
						return err
					}
					order.QueueBlockedAt = time.Time{}
				}
			}
			if !order.ExecutionDeadline.IsZero() && !order.ExecutionDeadline.After(now) {
				if _, err = s.transitionWorkOrderTx(ctx, tx, order, core.WorkOrderCmdTimeout, "work_order.timed_out", now); err != nil {
					return err
				}
				count++
				continue
			}
			if order.State == core.WorkOrderClaimed && !order.LeaseExpiresAt.After(now) {
				if _, err = s.expireWorkOrderClaimTx(ctx, tx, order, now); err != nil {
					return err
				}
				count++
				continue
			}
		}
		acted, recoveryErr := s.applyAutomaticRecoveryTx(ctx, tx, taskID, now)
		count += acted
		return recoveryErr
	})
	return count, err
}

// normalizeLegacyStaleTx returns a stored order that still holds the retired
// stale value to queued under the caller's task lock: the queue position,
// checkpoint, pins, and attempt history stay, one work_order.redispatched is
// recorded, and no recovery is counted. The state guard makes a repeated or
// concurrent tick change nothing (component-work-orders invariant 5).
//
// It returns the caller's order with only the repaired fields changed, never
// a reread row, so a value the caller set earlier in the same command stays
// for the caller's own write (component-work-orders invariant 11).
func (s *Store) normalizeLegacyStaleTx(ctx context.Context, tx pgx.Tx, order core.WorkOrder, now time.Time) (core.WorkOrder, error) {
	if _, transitionErr := core.TransitionWorkOrder(order.State, core.WorkOrderCmdRedispatch); transitionErr != nil {
		return core.WorkOrder{}, transitionErr
	}
	normalized := store.NormalizeLegacyStaleWorkOrder(order, now)
	normalized.UpdatedAt = now
	tag, err := tx.Exec(ctx, `UPDATE work_orders SET state='queued',retry_suppressed=$1,retry_suppression_reason=$2,
		next_automatic_recovery_at=$3,updated_at=$4 WHERE workspace_id=$5 AND id=$6 AND state='stale'`,
		normalized.RetrySuppressed, normalized.RetrySuppressionReason, nullableTimeValue(normalized.NextAutomaticRecoveryAt), now, workspace(ctx), order.ID)
	if err != nil {
		return core.WorkOrder{}, err
	}
	if tag.RowsAffected() == 0 {
		return normalized, nil
	}
	if err = insertEvent(ctx, s.queries.WithTx(tx), store.LegacyStaleNormalizedEvent(normalized, now)); err != nil {
		return core.WorkOrder{}, err
	}
	return normalized, nil
}

func (s *Store) expireWorkOrderClaimTx(ctx context.Context, tx pgx.Tx, order core.WorkOrder, now time.Time) (core.WorkOrder, error) {
	if _, transitionErr := core.TransitionWorkOrder(order.State, core.WorkOrderCmdExpire); transitionErr != nil {
		return core.WorkOrder{}, transitionErr
	}
	attemptID := order.AttemptID
	taskRunClaim := core.IsTaskRunClaimantID(order.ClaimantID)
	// The order rejoins the queue at its lease expiry, the time the projection
	// already shows (DEC-247).
	enteredAt, queueDeadline := store.QueueEntryAtLeaseExpiry(order)
	updated, err := scanWorkOrder(tx.QueryRow(ctx, `UPDATE work_orders SET state='queued',claimant_id='',session_id='',attempt_id='',last_attempt_id=$1,client_token_hash='',agent='',model='',worker_id='',lease_expires_at=NULL,model_enforcement='',execution_started_at=NULL,execution_deadline=NULL,`+clearExecutionPinsSQL+`,last_attempt_outcome=$2,next_retry_at=NULL,retry_suppressed=$3,updated_at=$4,queue_entered_at=$7,queue_deadline=$8 WHERE workspace_id=$5 AND id=$6 AND state='claimed' RETURNING `+clockWorkOrderColumns, attemptID, core.WorkOrderOutcomeExpired, !taskRunClaim, now, workspace(ctx), order.ID, enteredAt, queueDeadline))
	if err != nil {
		return core.WorkOrder{}, err
	}
	if _, err = tx.Exec(ctx, `UPDATE jobs SET state='pending',started_at=NULL,ended_at=NULL,updated_at=$1 WHERE id=$2`, now, order.JobID); err != nil {
		return core.WorkOrder{}, err
	}
	if err = refreshTaskActivityColumns(ctx, tx, order.TaskID); err != nil {
		return core.WorkOrder{}, err
	}
	q := s.queries.WithTx(tx)
	if err = insertEvent(ctx, q, core.Event{TaskID: updated.TaskID, JobID: updated.JobID, Kind: "work_order.expired", Payload: core.JSONPayload(map[string]any{"attempt_id": attemptID, "outcome": updated.LastAttemptOutcome, "release_cause": core.WorkOrderReleaseCauseLeaseLoss, "retry_suppressed": updated.RetrySuppressed}), At: now}); err != nil {
		return core.WorkOrder{}, err
	}
	return updated, nil
}

func (s *Store) transitionWorkOrderTx(ctx context.Context, tx pgx.Tx, order core.WorkOrder, command core.WorkOrderCommand, kind string, now time.Time) (core.WorkOrder, error) {
	state, transitionErr := core.TransitionWorkOrder(order.State, command)
	if transitionErr != nil {
		return core.WorkOrder{}, transitionErr
	}
	attemptID := ""
	var row pgx.Row
	if state == core.WorkOrderTimedOut && order.State == core.WorkOrderClaimed {
		attemptID = order.AttemptID
		row = tx.QueryRow(ctx, `UPDATE work_orders SET state=$1,claimant_id='',session_id='',attempt_id='',last_attempt_id=$2,
			client_token_hash='',agent='',model='',worker_id='',lease_expires_at=NULL,model_enforcement='',
			updated_at=$3 WHERE workspace_id=$4 AND id=$5 RETURNING `+workOrderColumns,
			state, attemptID, now, workspace(ctx), order.ID)
	} else {
		row = tx.QueryRow(ctx, `UPDATE work_orders SET state=$1, lease_expires_at=NULL,
			updated_at=$2 WHERE workspace_id=$3 AND id=$4 RETURNING `+workOrderColumns,
			state, now, workspace(ctx), order.ID)
	}
	updated, err := scanWorkOrder(row)
	if err != nil {
		return core.WorkOrder{}, err
	}
	if state == core.WorkOrderTimedOut {
		endedAt := now
		if !order.ExecutionDeadline.IsZero() && !order.ExecutionDeadline.After(now) {
			endedAt = order.ExecutionDeadline
		}
		if _, err = tx.Exec(ctx, `UPDATE jobs SET state='failed', ended_at=COALESCE(ended_at,$1),
			updated_at=$2 WHERE id=$3`, endedAt, now, order.JobID); err != nil {
			return core.WorkOrder{}, err
		}
	}
	q := s.queries.WithTx(tx)
	eventOrder := updated
	eventOrder.AttemptID = attemptID
	if err = insertEvent(ctx, q, core.Event{TaskID: updated.TaskID, JobID: updated.JobID, Kind: kind, Payload: store.WorkOrderEventPayload(eventOrder), At: now}); err != nil {
		return core.WorkOrder{}, err
	}
	return updated, nil
}

func (s *Store) UpdateWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, order core.WorkOrder, commands ...core.WorkOrderCommand) error {
	ctx = dbmetrics.WithReadLabel(ctx, "UpdateWorkOrderCommand")
	var lifecycleErr error
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		var err error
		lifecycleErr, err = s.updateWorkOrderCommandTx(ctx, tx, q, lease, order, commands...)
		return err
	})
	if err != nil {
		return err
	}
	return lifecycleErr
}

// ReportWorkOrderCommand locks the order row before it reads the order, and
// the job row before it reads the job, so the report changes only its own
// fields of the current rows. A renewal or another report that committed
// after the caller was admitted keeps what it wrote (component-persistence
// invariants 5 and 7).
func (s *Store) ReportWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, report store.WorkOrderReport) (core.WorkOrder, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ReportWorkOrderCommand")
	var updated core.WorkOrder
	var lifecycleErr error
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		taskID, err := workOrderTaskIDTx(ctx, tx, workspace(ctx), report.WorkOrderID)
		if err != nil {
			return err
		}
		if err = lockWorkOrderTaskTx(ctx, tx, workspace(ctx), taskID); err != nil {
			return err
		}
		current, err := scanWorkOrder(tx.QueryRow(ctx, "SELECT "+workOrderColumns+" FROM work_orders WHERE workspace_id=$1 AND id=$2 FOR UPDATE", workspace(ctx), report.WorkOrderID))
		if err != nil {
			return notFound(err, "work order %s", report.WorkOrderID)
		}
		if err = report.Refusal(ctx, current); err != nil {
			return err
		}
		updated = report.ApplyOrder(current)
		if lifecycleErr, err = s.updateWorkOrderCommandTx(ctx, tx, q, lease, updated); err != nil || lifecycleErr != nil {
			return err
		}
		if report.Usage != nil {
			if _, err = tx.Exec(ctx, `SELECT 1 FROM jobs WHERE id=$1 FOR UPDATE`, updated.JobID); err != nil {
				return err
			}
			row, err := q.GetJob(ctx, db.GetJobParams{ID: updated.JobID, WorkspaceID: workspace(ctx)})
			if err != nil {
				return notFound(err, "job %s", updated.JobID)
			}
			job := report.ApplyJob(jobFromDB(row))
			if _, err = q.UpdateJob(ctx, jobUpdateParams(job, workspace(ctx))); err != nil {
				return notFound(err, "job %s", job.ID)
			}
			if err = insertEvent(ctx, q, core.Event{TaskID: job.TaskID, JobID: job.ID, Kind: "job.updated", Payload: core.JSONPayload(job)}); err != nil {
				return err
			}
		}
		return insertEvent(ctx, q, report.OrderEvent(updated))
	})
	if err != nil {
		return core.WorkOrder{}, err
	}
	return updated, lifecycleErr
}

func (s *Store) updateWorkOrderCommandTx(ctx context.Context, tx pgx.Tx, q *db.Queries, lease taskops.TaskLease, order core.WorkOrder, commands ...core.WorkOrderCommand) (lifecycleErr error, err error) {
	return s.updateWorkOrderSubmissionTx(ctx, tx, q, lease, order, store.SubmissionReviewSeats{}, nil, "", commands...)
}

// updateWorkOrderSubmissionTx is the work-order update; only
// SubmitImplementationCommand passes review seats (feature-review-seat-minimum
// RS-4), and every other caller passes none.
func (s *Store) updateWorkOrderSubmissionTx(ctx context.Context, tx pgx.Tx, q *db.Queries, lease taskops.TaskLease, order core.WorkOrder, seats store.SubmissionReviewSeats, governance *core.SubmissionGovernanceResult, notes string, commands ...core.WorkOrderCommand) (lifecycleErr error, err error) {
	err = func() error {
		taskID, err := workOrderTaskIDTx(ctx, tx, workspace(ctx), order.ID)
		if err != nil {
			return err
		}
		if err = lockWorkOrderTaskTx(ctx, tx, workspace(ctx), taskID); err != nil {
			return err
		}
		current, err := scanWorkOrder(tx.QueryRow(ctx, "SELECT "+workOrderColumns+" FROM work_orders WHERE workspace_id=$1 AND id=$2 FOR UPDATE", workspace(ctx), order.ID))
		if err != nil {
			return notFound(err, "work order %s", order.ID)
		}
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
			if _, err := tx.Exec(ctx, `UPDATE tasks SET reviewed_head_sha=$1 WHERE workspace_id=$2 AND id=$3`, order.HeadSHA, workspace(ctx), order.TaskID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE work_orders SET head_sha=$1 WHERE workspace_id=$2 AND id=$3`, order.HeadSHA, workspace(ctx), order.ID); err != nil {
				return err
			}
		}
		order = store.KeepReportedFields(command, order, current)
		tag, err := tx.Exec(ctx, `UPDATE work_orders SET state=$1, claimant_id=$2, session_id=$3, attempt_id=$4,
			client_token_hash=$5, agent=$6, model=$7, lease_expires_at=$8,
			model_enforcement=$9, queue_entered_at=$10, queue_deadline=$11, execution_started_at=$12,
			execution_deadline=$13, last_attempt_id=$14, last_attempt_outcome=$15, last_failure_category=$16, last_failure_message=$17, last_failure_detail=$18,
			last_failure_exit_status=$19, last_failure_at=$20, automatic_retry_count=$21,
			next_retry_at=$22, retry_suppressed=$23, retry_suppression_reason=$24, redispatch_count=$25, progress=$26,
			cost_usd=$27, tokens_in=$28, tokens_out=$29, usage_reported=$30, self_reported=$31,
			operator_direction=$32,
			rate_limit=$33, rate_limit_observed_at=$34,
			cost_reported=$35, cache_read_tokens=$36, cache_write_tokens=$37, resolved_model=$38,
			updated_at=CASE WHEN $39 THEN updated_at ELSE now() END
			WHERE workspace_id=$40 AND id=$41`, order.State, order.ClaimantID, order.SessionID, order.AttemptID,
			order.ClientTokenHash, order.Agent, order.Model, nullableTimeValue(order.LeaseExpiresAt),
			order.ModelEnforcement,
			order.QueueEnteredAt, order.QueueDeadline, nullableTimeValue(order.ExecutionStartedAt),
			nullableTimeValue(order.ExecutionDeadline), order.LastAttemptID, order.LastAttemptOutcome, order.LastFailureCategory, order.LastFailureMessage, order.LastFailureDetail,
			order.LastFailureExitStatus, nullableTimeValue(order.LastFailureAt), order.AutomaticRetryCount,
			nullableTimeValue(order.NextRetryAt), order.RetrySuppressed, order.RetrySuppressionReason, order.RedispatchCount, order.Progress,
			order.CostUSD, order.TokensIn, order.TokensOut, order.UsageReported, order.SelfReported,
			order.OperatorDirection,
			rateLimitJSON(order.RateLimit), nullableTimeValue(order.RateLimitObservedAt),
			order.CostReported, order.CacheReadTokens, order.CacheWriteTokens, order.ResolvedModel,
			store.KeepsWorkOrderUpdatedAt(command, current.State), workspace(ctx), order.ID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return fmt.Errorf("work order %s: %w", order.ID, store.ErrNotFound)
		}
		// The ordinary update never writes declared_review_seats, so the event
		// carries the stored value; only the implementation submission writes
		// an admitted declaration in this transaction
		// (feature-review-seat-minimum RS-4).
		order.DeclaredReviewSeats = current.DeclaredReviewSeats
		if seats.Declared != nil {
			if _, err = tx.Exec(ctx, `UPDATE work_orders SET declared_review_seats=$1 WHERE workspace_id=$2 AND id=$3`, *seats.Declared, workspace(ctx), order.ID); err != nil {
				return err
			}
			declared := *seats.Declared
			order.DeclaredReviewSeats = &declared
		}
		if err = insertEvent(ctx, q, core.Event{TaskID: order.TaskID, JobID: order.JobID, Kind: "work_order.updated", Payload: store.SubmissionWorkOrderEventPayload(order, seats, governance, notes)}); err != nil {
			return err
		}
		if current.State != core.WorkOrderCompleted && order.State == core.WorkOrderCompleted {
			return retireWorkOrderSiblingsTx(ctx, tx, q, workspace(ctx), order, "stage completed", now, false)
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

// AcceptReviewDecision commits the durable verdict, routing decision, and
// eligible GitHub publication job as one transaction. A retry therefore sees
// either the entire accepted decision or none of it.
func (s *Store) AcceptReviewDecisionCommand(ctx context.Context, lease taskops.TaskLease, decision core.ReviewDecision) error {
	ctx = dbmetrics.WithReadLabel(ctx, "AcceptReviewDecisionCommand")
	if !lease.ValidFor(decision.TaskID) {
		return fmt.Errorf("review lifecycle mutation requires a valid taskops lease")
	}
	return s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := lockWorkOrderTaskTx(ctx, tx, workspace(ctx), decision.TaskID); err != nil {
			return err
		}
		lockKey := fmt.Sprintf("conveyor:review:%s:%s:%d", workspace(ctx), decision.TaskID, decision.ReviewRound)
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", lockKey); err != nil {
			return err
		}
		var completed, accepted bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM events e JOIN tasks t ON t.id=e.task_id
			WHERE t.workspace_id=$1 AND e.task_id=$2 AND e.kind='review.completed'
				AND e.payload_json->>'review_work_order_id'=$3
		), EXISTS (
			SELECT 1 FROM events e JOIN tasks t ON t.id=e.task_id
			WHERE t.workspace_id=$1 AND e.task_id=$2 AND e.kind='review.accepted'
				AND e.payload_json->>'review_work_order_id'=$3
		)`, workspace(ctx), decision.TaskID, decision.ReviewWorkOrderID).Scan(&completed, &accepted); err != nil {
			return err
		}
		before, err := q.GetTask(ctx, db.GetTaskParams{ID: decision.TaskID, WorkspaceID: workspace(ctx)})
		if err != nil {
			return notFound(err, "task %s", decision.TaskID)
		}
		// A regressed projection is re-derived on before below, so the state
		// guard needs what the row held when this command read it.
		storedState := before.State
		if err := requireVerifyReviewTx(ctx, tx, taskFromDB(before), decision.ReviewWorkOrderID); err != nil {
			return err
		}
		lookup := store.ExecutionDocumentLookup(func(ctx context.Context, id string, version int) (core.SpecVersion, bool, error) {
			var spec core.SpecVersion
			err := tx.QueryRow(ctx, `SELECT s.content,s.approved FROM task_specs s
JOIN tasks t ON t.id=s.task_id
WHERE t.workspace_id=$1 AND s.task_id=$2 AND (($3::integer=0 AND s.approved) OR ($3::integer>0 AND s.version=$3))
ORDER BY s.version DESC LIMIT 1`, workspace(ctx), id, version).Scan(&spec.Content, &spec.Approved)
			if errors.Is(err, pgx.ErrNoRows) {
				return core.SpecVersion{}, false, nil
			}
			return spec, err == nil, err
		})
		verificationState := store.VerificationReviewState{}
		if taskFromDB(before).SetupContract.VerifyStage {
			records, e := q.ListVerificationRecords(ctx, workspace(ctx), decision.TaskID, store.VerificationSnapshotTables)
			if e != nil {
				return e
			}
			reviewOrder, e := scanWorkOrder(tx.QueryRow(ctx, "SELECT "+workOrderColumns+" FROM work_orders WHERE workspace_id=$1 AND id=$2", workspace(ctx), decision.ReviewWorkOrderID))
			if e != nil {
				return e
			}
			verifyOrders, e := failedPolishSourcesTx(ctx, tx, workspace(ctx), taskFromDB(before), reviewOrder)
			if e != nil {
				return e
			}
			verificationState = store.VerificationReviewState{Rows: verificationRows(records), Order: reviewOrder, VerifyOrders: verifyOrders}
		}
		if err := store.ValidateReviewAcceptance(ctx, lookup, taskFromDB(before), &decision, verificationState); err != nil {
			return err
		}
		if len(decision.Findings) > 0 {
			existing, err := listTaskFindingsTx(ctx, tx, workspace(ctx), decision.TaskID)
			if err != nil {
				return err
			}
			byID := findingsMap(existing)
			store.AssignFindingIDs(&decision, byID)
			if err := store.ValidateFindingReopens(decision.Findings, byID); err != nil {
				return err
			}
		}

		// Only a missing or foreign row is a mismatch. The caller must see any
		// other failed read as itself, because a retry can clear it.
		job, err := q.GetJob(ctx, db.GetJobParams{ID: decision.JobID, WorkspaceID: workspace(ctx)})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err != nil || job.TaskID != decision.TaskID {
			return fmt.Errorf("job %s does not belong to task %s in workspace %s", decision.JobID, decision.TaskID, workspace(ctx))
		}
		lockedOrder := func() (core.WorkOrder, error) {
			return scanWorkOrder(tx.QueryRow(ctx, "SELECT "+workOrderColumns+" FROM work_orders WHERE workspace_id=$1 AND id=$2 FOR UPDATE", workspace(ctx), decision.ReviewWorkOrderID))
		}
		var order core.WorkOrder
		if decision.ClaimSession != "" {
			order, err = lockedOrder()
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if err != nil || order.TaskID != decision.TaskID || order.JobID != decision.JobID || order.Stage != core.StageReview {
				return fmt.Errorf("review work order %s does not belong to task %s in workspace %s", decision.ReviewWorkOrderID, decision.TaskID, workspace(ctx))
			}
			// The verdict, and its replay, are judged against the review
			// order locked here: a session and a live lease do not establish
			// claim attribution (component-mcp-protocol v48 invariant 8).
			if err := store.ClaimCommandRefusal(ctx, order); err != nil {
				return err
			}
		}
		if accepted {
			if decision.ClaimSession != "" {
				return s.settleAcceptedReviewTx(ctx, tx, q, order, jobFromDB(job), time.Now().UTC())
			}
			return nil
		}
		if decision.ClaimSession == "" {
			// A review that runs inside Conveyor can have no order. One that
			// has an order answers that order's round and seat.
			if order, err = lockedOrder(); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		}
		if order.ID != "" {
			if err := store.ValidateReviewDecisionSeat(order, decision); err != nil {
				return err
			}
		}
		// A verdict not yet accepted for a fail-fast round that already
		// settled is late; it changes no round, bounce, or order. The task row
		// lock and the round advisory lock serialize racing verdicts.
		if store.FailFastReviewRound(taskFromDB(before), decision.ReviewRound) {
			var settled bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM events WHERE workspace_id=$1 AND task_id=$2 AND kind='review.round_completed' AND payload_json->>'review_round'=$3)`, workspace(ctx), decision.TaskID, strconv.Itoa(decision.ReviewRound)).Scan(&settled); err != nil {
				return err
			}
			if err := store.ValidateFailFastReviewDecision(taskFromDB(before), decision, settled); err != nil {
				return err
			}
		}
		decisionRows, pendingDecisions, err := s.reviewedDecisionRowsTx(ctx, tx, q, decision.TaskID)
		if err != nil {
			return err
		}
		if err := store.ValidateDecisionCoverage(decision.DecisionCoverage, decision.Verdict, pendingDecisions); err != nil {
			return err
		}
		if decision.ClaimSession != "" {
			if order.State != core.WorkOrderClaimed || order.SessionID != decision.ClaimSession || !order.LeaseExpiresAt.After(time.Now()) {
				return store.ErrWorkOrderClaimLost
			}
			if core.TaskState(before.State) == core.TaskQueued {
				if err = insertEvent(ctx, q, core.Event{TaskID: decision.TaskID, JobID: decision.JobID, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{
					"from": core.TaskQueued, "to": core.TaskRunning, "command": core.TaskOrderClaim, "claim_authority_work_order_id": order.ID,
				})}); err != nil {
					return err
				}
				before.State = string(core.TaskRunning)
			}
		}
		if !completed {
			// A verdict records no rating and adds no seat
			// (req-risk-based-review AC-5.7; component-review invariant 13).
			if err := insertEvent(ctx, q, core.Event{TaskID: decision.TaskID, JobID: decision.JobID, Kind: "review.completed", Payload: reviewDecisionPayload(decision)}); err != nil {
				return err
			}
		}
		// An enforcing task's ratings, authors, and live trust state decide
		// the merge hold when the round settles (req-risk-based-review AC-8.2,
		// AC-9.2).
		var ratings []core.RiskRating
		if taskFromDB(before).SetupContract.Risk.Enforcing() {
			if ratings, err = listRiskRatings(ctx, tx, decision.TaskID); err != nil {
				return err
			}
		}
		if decision.PublicationEligible {
			if err := s.queueReviewPublicationTx(ctx, tx, q, reviewPublicationFromDecision(decision)); err != nil {
				return err
			}
		}
		if err := insertEvent(ctx, q, core.Event{TaskID: decision.TaskID, JobID: decision.JobID, Kind: "review.accepted", Payload: core.JSONPayload(map[string]any{"review_work_order_id": decision.ReviewWorkOrderID, "review_round": decision.ReviewRound, "review_seat": decision.ReviewSeat})}); err != nil {
			return err
		}
		if len(decision.Findings) > 0 {
			if err := recordTaskFindingsTx(ctx, tx, workspace(ctx), decision, time.Now().UTC()); err != nil {
				return err
			}
		}
		failedPolish, judgesFailure, err := failedPolishRoundTx(ctx, tx, workspace(ctx), decision)
		if err != nil {
			return err
		}
		if decision.ReviewRound > 0 && decision.ReviewSeat > 0 {
			covering := decision.Verdict
			if judgesFailure {
				// An approval of a commit that failed verification covers no
				// later round, and it ends what the seat covered before.
				covering = "changes_requested"
			}
			if err := store.RecordVerdictDecisions(decisionRows, decision, covering); err != nil {
				return err
			}
			switch covering {
			case "approve":
				approvedHead := decision.ReviewedCommitSHA
				if approvedHead == "" {
					approvedHead = decision.HeadSHA
				}
				if approvedHead != "" {
					if err := upsertSeatApprovalCoverageTx(ctx, tx, workspace(ctx), core.SeatApprovalCoverage{
						TaskID:            decision.TaskID,
						SeatIndex:         decision.ReviewSeat,
						ReviewRound:       decision.ReviewRound,
						ApprovedHeadSHA:   approvedHead,
						CoveredPaths:      decision.CoveredPaths,
						ReviewWorkOrderID: decision.ReviewWorkOrderID,
						UpdatedAt:         time.Now().UTC(),
					}, decision.ReviewScope == store.ReviewScopeDelta); err != nil {
						return err
					}
				}
			case "changes_requested":
				if err := deleteSeatApprovalCoverageTx(ctx, tx, workspace(ctx), decision.TaskID, decision.ReviewSeat); err != nil {
					return err
				}
			}
		}
		if decision.ClaimSession != "" {
			if err := s.settleAcceptedReviewTx(ctx, tx, q, order, jobFromDB(job), time.Now().UTC()); err != nil {
				return err
			}
		}
		reviews, required, err := completedReviewRoundTx(ctx, tx, workspace(ctx), decision.TaskID, decision.ReviewRound, decision.ReviewWorkOrderID)
		if err != nil {
			return err
		}
		failFast := store.FailFastSettles(taskFromDB(before), decision)
		if len(reviews) < required && !failFast {
			return insertEvent(ctx, q, core.Event{TaskID: decision.TaskID, Kind: "review.round_pending", Payload: core.JSONPayload(map[string]any{"review_round": decision.ReviewRound, "completed": len(reviews), "required": required})})
		}
		var carriedSeats []core.CarriedSeatApproval
		if decision.ReviewRound > 0 {
			seatRecords, seatErr := reviewRoundSeatsTx(ctx, tx, workspace(ctx), decision.TaskID)
			if seatErr != nil {
				return seatErr
			}
			for _, rec := range seatRecords {
				if rec.ReviewRound == decision.ReviewRound {
					carriedSeats = rec.CarriedSeats
					break
				}
			}
		}
		if !failFast && len(carriedSeats) > 0 {
			cov, covErr := listSeatApprovalCoverageTx(ctx, tx, workspace(ctx), decision.TaskID)
			if covErr != nil {
				return covErr
			}
			if err := store.ValidateCarriedSeatsForCompletion(carriedSeats, cov); err != nil {
				return err
			}
		}
		aggregate := aggregateReviewRoundResult(decision.ReviewRound, reviews, carriedSeats...)
		if failFast {
			// Fail-fast settlement retires every unfinished sibling seat in the
			// verdict transaction that settles the round (component-work-orders).
			round, settledBy := decision.ReviewRound, decision.ReviewWorkOrderID
			_, seats, cancelErr := cancelWorkOrdersTx(ctx, tx, q, decision.TaskID, round, settledBy, core.ReviewRoundSettledSuppressionReason, func(id, attemptID, sessionID string, from core.WorkOrderState) json.RawMessage {
				return store.SettledReviewSeatPayload(id, attemptID, sessionID, from, round, settledBy)
			}, store.ReviewRoundActorID(round), core.ActorAgent, time.Now().UTC())
			if cancelErr != nil {
				return cancelErr
			}
			sort.Ints(seats)
			aggregate.Settlement, aggregate.CancelledSeats = store.ReviewFailFastSettlement, seats
		}
		if judgesFailure {
			resolved := store.FailedPolishResolution(failedPolish.FailedPolishFeedback, store.RoundVerdict{Verdict: aggregate.Verdict, ReasonCode: aggregate.ReasonCode, Summary: aggregate.Summary, Feedback: aggregate.Feedback, ApprovedHeadSHA: aggregate.ApprovedHeadSHA})
			aggregate.Verdict, aggregate.ReasonCode, aggregate.Summary, aggregate.Feedback, aggregate.ApprovedHeadSHA = resolved.Verdict, resolved.ReasonCode, resolved.Summary, resolved.Feedback, resolved.ApprovedHeadSHA
		}
		if err = insertEvent(ctx, q, core.Event{TaskID: decision.TaskID, JobID: decision.JobID, Kind: "review.round_completed", Payload: core.JSONPayload(aggregate)}); err != nil {
			return err
		}

		command, next, recovery := core.TaskGateMerge, core.Stage(""), core.StageImplement
		decodedBefore := taskFromDB(before)
		polishOffered := false
		polishUpdate := struct {
			pending         bool
			fastCloseActive bool
			fallbackDelta   bool
			baselineSHA     string
			headSHA         string
			round           int
			citedPaths      []string
		}{}
		if aggregate.Verdict == "changes_requested" {
			count, countErr := q.CountEvents(ctx, db.CountEventsParams{TaskID: nullableText(decision.TaskID), Kind: "pipeline.bounced", WorkspaceID: workspace(ctx)})
			if countErr != nil {
				return countErr
			}
			// The check-in comparison uses bounces since the last human
			// intervention, not the lifetime count; the
			// recorded count in the event payload stays lifetime.
			window, windowErr := q.CountEventsSinceHumanIntervention(ctx, db.CountEventsSinceHumanInterventionParams{TaskID: nullableText(decision.TaskID), Kind: "pipeline.bounced", WorkspaceID: workspace(ctx)})
			if windowErr != nil {
				return windowErr
			}
			count++
			window++
			actorID := fmt.Sprintf("review:round:%d", decision.ReviewRound)
			plan := store.PlanChangesRequested(store.ChangesRequestedInput{
				TaskID: decision.TaskID, JobID: decision.JobID, ActorID: actorID, ActorRole: core.ActorAgent,
				ReasonCode: aggregate.ReasonCode, Feedback: aggregate.Feedback, Source: "mcp-review-panel",
				Count: int(count), Window: int(window), MaxBounces: decision.MaxBounces, ReviewRound: decision.ReviewRound,
				Reviews: aggregate.Reviews, ReviewPolicy: store.FrozenReviewPolicySummaryFor(decodedBefore.SetupContract),
				Requeue: core.TaskStageAdvance, EnforceLimit: true, VerificationFeedback: failedPolish.FailedPolishFeedback,
			})
			if core.TaskState(before.State) == core.TaskAwaiting && plan.Command == core.TaskStageBounceLimit {
				return nil
			}
			if _, err = q.InsertIntervention(ctx, interventionInsertParams(plan.Intervention)); err != nil {
				return err
			}
			for _, event := range plan.Events {
				if err = insertEvent(ctx, q, event); err != nil {
					return err
				}
			}
			command, next, recovery = plan.Command, plan.NextStage, plan.Recovery
		} else {
			findings, findingsErr := listTaskFindingsTx(ctx, tx, workspace(ctx), decision.TaskID)
			if findingsErr != nil {
				return findingsErr
			}
			var taskEvents []core.Event
			if decodedBefore.SetupContract.AdvisoryPolishSkipReview {
				eventRows, evErr := q.ListEvents(ctx, db.ListEventsParams{TaskID: nullableText(decision.TaskID), WorkspaceID: workspace(ctx)})
				if evErr != nil {
					return evErr
				}
				taskEvents = make([]core.Event, len(eventRows))
				for i, row := range eventRows {
					taskEvents[i] = eventFromDB(row)
				}
			}
			if offerPolish, citedPaths, findingCount := store.ShouldOfferAdvisoryPolish(decodedBefore, decision, aggregate.Verdict, aggregate.ApprovedHeadSHA, findings, taskEvents); offerPolish {
				polishOffered = true
				command, next, recovery = core.TaskStageAdvance, core.StageImplement, core.Stage("")
				polishUpdate.pending = true
				polishUpdate.baselineSHA = aggregate.ApprovedHeadSHA
				polishUpdate.round = decision.ReviewRound
				polishUpdate.citedPaths = citedPaths
				if err = insertEvent(ctx, q, store.AdvisoryPolishOfferedEvent(decodedBefore, decision.JobID, decision.ReviewRound, aggregate.ApprovedHeadSHA, citedPaths, findingCount)); err != nil {
					return err
				}
			} else if hold, holdErr := riskAcceptanceHoldTx(ctx, tx, q, decodedBefore, ratings); holdErr != nil {
				return holdErr
			} else if store.ReviewAcceptAdmitted(decision, aggregate.Verdict, hold) && !store.GateRefreshRound(decodedBefore, decision) {
				// DEC-64(8): one running -> approved edge, no intervention.
				command, recovery = core.TaskReviewAccept, ""
			}
		}
		if polishOffered || decodedBefore.PolishPending || decodedBefore.PolishFastCloseActive || decodedBefore.PolishFallbackDelta || decodedBefore.PolishBaselineSHA != "" || decodedBefore.PolishHeadSHA != "" || decodedBefore.PolishRound != 0 {
			cited := polishUpdate.citedPaths
			if cited == nil {
				cited = []string{}
			}
			citedJSON, _ := json.Marshal(cited)
			if _, err = tx.Exec(ctx, `UPDATE tasks SET polish_pending=$1, polish_fast_close_active=$2, polish_fallback_delta=$3, polish_baseline_sha=$4, polish_head_sha=$5, polish_round=$6, polish_cited_paths=$7, updated_at=now() WHERE id=$8 AND workspace_id=$9`,
				polishUpdate.pending, polishUpdate.fastCloseActive, polishUpdate.fallbackDelta, polishUpdate.baselineSHA, polishUpdate.headSHA, polishUpdate.round, string(citedJSON), decision.TaskID, workspace(ctx)); err != nil {
				return err
			}
		}
		fromState := core.TaskState(before.State)
		state, transitionErr := core.TransitionTask(fromState, command)
		if transitionErr != nil {
			return transitionErr
		}
		nonAdvancingRefresh := store.NonAdvancingRefreshBinding(decision, aggregate.ApprovedHeadSHA)
		if nonAdvancingRefresh {
			if err = insertEvent(ctx, q, core.Event{TaskID: decision.TaskID, JobID: decision.JobID, Kind: "review.refresh_binding_not_advanced", Payload: core.JSONPayload(map[string]any{
				"review_work_order_id": decision.ReviewWorkOrderID, "review_round": decision.ReviewRound,
				"baseline_sha": decision.BaselineSHA, "head_sha": decision.HeadSHA, "bound_sha": aggregate.ApprovedHeadSHA,
			})}); err != nil {
				return err
			}
		}
		if aggregate.Verdict == "approve" && aggregate.ApprovedHeadSHA != "" {
			if state == core.TaskApproved {
				query := `UPDATE tasks SET reviewed_head_sha=$1,updated_at=now() WHERE workspace_id=$2 AND id=$3`
				if !nonAdvancingRefresh {
					query = `UPDATE tasks SET reviewed_head_sha=$1,approved_head_sha=$1,approval_stale=false,refresh_baseline_sha='',refresh_head_sha='',refresh_review_scope='',updated_at=now() WHERE workspace_id=$2 AND id=$3`
				}
				if _, err = tx.Exec(ctx, query, aggregate.ApprovedHeadSHA, workspace(ctx), decision.TaskID); err != nil {
					return err
				}
			} else if state == core.TaskAwaiting && store.GateRefreshRound(decodedBefore, decision) && !nonAdvancingRefresh {
				// A gate refresh returns to merge_approval at the new reviewed
				// head and binds no approval (req-review-gates-evidence AC-4.7).
				if _, err = tx.Exec(ctx, `UPDATE tasks SET reviewed_head_sha=$1,approved_head_sha='',approval_stale=false,refresh_baseline_sha='',refresh_head_sha='',refresh_review_scope='',updated_at=now() WHERE workspace_id=$2 AND id=$3`, aggregate.ApprovedHeadSHA, workspace(ctx), decision.TaskID); err != nil {
					return err
				}
			} else if _, err = tx.Exec(ctx, `UPDATE tasks SET reviewed_head_sha=$1,updated_at=now() WHERE workspace_id=$2 AND id=$3`, aggregate.ApprovedHeadSHA, workspace(ctx), decision.TaskID); err != nil {
				return err
			}
		}

		if _, err := q.UpdateTaskTransition(ctx, db.UpdateTaskTransitionParams{
			ID: decision.TaskID, WorkspaceID: workspace(ctx), ExpectedState: storedState, State: string(state),
			NextStage: string(next), RecoveryStage: string(recovery),
			GateKind: string(core.GateKindFor(state, command)),
		}); err != nil {
			return taskStateGuardError(ctx, q, decision.TaskID, string(command), err)
		}
		if err := insertEvent(ctx, q, core.Event{TaskID: decision.TaskID, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"from": fromState, "to": state, "command": command})}); err != nil {
			return err
		}
		if err := insertEvent(ctx, q, core.Event{TaskID: decision.TaskID, Kind: "pipeline.transition_decided", Payload: core.JSONPayload(map[string]any{
			"from_stage": before.NextStage, "next_stage": next, "recovery_stage": recovery, "state": state,
			"review_round": decision.ReviewRound,
		})}); err != nil {
			return err
		}
		if state == core.TaskQueued {
			if _, err := s.enqueueTaskTx(ctx, tx, decision.TaskID, before.WorkspaceID); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) settleAcceptedReviewTx(ctx context.Context, tx pgx.Tx, q *db.Queries, order core.WorkOrder, job core.Job, now time.Time) error {
	if order.State != core.WorkOrderCompleted {
		next, err := core.TransitionWorkOrder(order.State, core.WorkOrderCmdSubmitReviewVerdict)
		if err != nil {
			return err
		}
		order.State, order.Claimable, order.OperatorDirection, order.UpdatedAt = next, false, "", now
		tag, err := tx.Exec(ctx, `UPDATE work_orders SET state=$1,operator_direction='',updated_at=$2
			WHERE workspace_id=$3 AND id=$4 AND state=$5`, order.State, now, workspace(ctx), order.ID, core.WorkOrderClaimed)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return fmt.Errorf("work order %s changed while accepting its review verdict", order.ID)
		}
		if err = insertEvent(ctx, q, core.Event{TaskID: order.TaskID, JobID: order.JobID, Kind: "work_order.updated", Payload: store.WorkOrderEventPayload(order), At: now}); err != nil {
			return err
		}
	}
	if job.State != core.JobDone {
		if err := store.ValidateJobTransition(job.State, core.JobDone); err != nil {
			return err
		}
		job.State, job.EndedAt = core.JobDone, now
		job.TokensIn, job.TokensOut = order.TokensIn, order.TokensOut
		job.CacheReadTokens, job.CacheWriteTokens = order.CacheReadTokens, order.CacheWriteTokens
		if cost := order.KnownCostUSD(); cost != nil {
			job.CostUSD = cost
		}
		if _, err := q.UpdateJob(ctx, jobUpdateParams(job, workspace(ctx))); err != nil {
			return err
		}
		if err := insertEvent(ctx, q, core.Event{TaskID: job.TaskID, JobID: job.ID, Kind: "job.updated", Payload: core.JSONPayload(job), At: now}); err != nil {
			return err
		}
	}
	return nil
}

type completedReviewRecord struct {
	DocumentationAssessment *core.DocumentationAssessment `json:"documentation_assessment,omitempty"`
	ReviewWorkOrderID       string                        `json:"review_work_order_id"`
	Verdict                 string                        `json:"verdict"`
	ReasonCode              string                        `json:"reason_code"`
	Summary                 string                        `json:"summary"`
	Feedback                string                        `json:"feedback"`
	ReviewerModel           string                        `json:"reviewer_model"`
	ReviewRound             int                           `json:"review_round"`
	ReviewSeat              int                           `json:"review_seat"`
	RequiredModel           string                        `json:"required_model"`
	RequiredHarness         string                        `json:"required_harness"`
	RequiredEffort          string                        `json:"required_effort"`
	ModelEnforcement        string                        `json:"model_enforcement"`
	ReviewedCommitSHA       string                        `json:"reviewed_commit_sha"`
	AuthorityDrift          bool                          `json:"authority_drift,omitempty"`
}

type reviewRoundResultRecord struct {
	ReviewRound     int                        `json:"review_round"`
	Verdict         string                     `json:"verdict"`
	ReasonCode      string                     `json:"reason_code"`
	Summary         string                     `json:"summary"`
	Feedback        string                     `json:"feedback,omitempty"`
	Reviews         []completedReviewRecord    `json:"reviews"`
	ApprovedHeadSHA string                     `json:"approved_head_sha,omitempty"`
	AuthorityDrift  bool                       `json:"authority_drift,omitempty"`
	Settlement      string                     `json:"settlement,omitempty"`
	CancelledSeats  []int                      `json:"cancelled_seats,omitempty"`
	CarriedSeats    []core.CarriedSeatApproval `json:"carried_seats,omitempty"`
}

func completedReviewRoundTx(ctx context.Context, tx pgx.Tx, workspaceID, taskID string, round int, workOrderID string) ([]completedReviewRecord, int, error) {
	superseded, err := supersededReviewWorkOrdersTx(ctx, tx, workspaceID, taskID)
	if err != nil {
		return nil, 0, err
	}
	required := 1
	if round > 0 {
		rows, countErr := tx.Query(ctx, `SELECT id FROM work_orders WHERE workspace_id=$1 AND task_id=$2 AND stage='review' AND review_round=$3`, workspaceID, taskID, round)
		if countErr != nil {
			return nil, 0, countErr
		}
		required = 0
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				rows.Close()
				return nil, 0, err
			}
			if !superseded[id] {
				required++
			}
		}
		if err = rows.Err(); err != nil {
			rows.Close()
			return nil, 0, err
		}
		rows.Close()
		if required == 0 {
			required = 1
		}
	}
	query := `SELECT e.payload_json FROM events e JOIN tasks t ON t.id=e.task_id WHERE t.workspace_id=$1 AND e.task_id=$2 AND e.kind='review.completed' AND COALESCE((e.payload_json->>'review_round')::integer,0)=$3`
	args := []any{workspaceID, taskID, round}
	if round == 0 {
		query += ` AND e.payload_json->>'review_work_order_id'=$4`
		args = append(args, workOrderID)
	}
	query += ` ORDER BY COALESCE((e.payload_json->>'review_seat')::integer,0), e.id`
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var reviews []completedReviewRecord
	for rows.Next() {
		var payload []byte
		if err = rows.Scan(&payload); err != nil {
			return nil, 0, err
		}
		var review completedReviewRecord
		if err = json.Unmarshal(payload, &review); err != nil {
			return nil, 0, err
		}
		if !superseded[review.ReviewWorkOrderID] {
			reviews = append(reviews, review)
		}
	}
	return reviews, required, rows.Err()
}

func aggregateReviewRoundResult(round int, reviews []completedReviewRecord, carried ...core.CarriedSeatApproval) reviewRoundResultRecord {
	sort.Slice(reviews, func(i, j int) bool { return reviews[i].ReviewSeat < reviews[j].ReviewSeat })
	if round == 0 && len(reviews) == 1 {
		review := reviews[0]
		result := reviewRoundResultRecord{ReviewRound: round, Verdict: review.Verdict, ReasonCode: review.ReasonCode, Summary: review.Summary, Feedback: review.Feedback, Reviews: reviews, AuthorityDrift: review.AuthorityDrift}
		if review.Verdict == "approve" {
			result.ApprovedHeadSHA = review.ReviewedCommitSHA
		}
		return result
	}
	result := reviewRoundResultRecord{ReviewRound: round, Verdict: "approve", ReasonCode: "approved", Summary: "All review panel seats approved.", Reviews: reviews, CarriedSeats: append([]core.CarriedSeatApproval(nil), carried...)}
	var feedback []string
	for _, review := range reviews {
		if review.Verdict == "changes_requested" {
			result.Verdict, result.ReasonCode, result.Summary = "changes_requested", "panel_changes_requested", "The review panel requested changes."
			if review.AuthorityDrift {
				result.AuthorityDrift = true
			}
		}
		if strings.TrimSpace(review.Feedback) != "" {
			feedback = append(feedback, fmt.Sprintf("Seat %d (%s, %s): %s", review.ReviewSeat, review.RequiredModel, review.ModelEnforcement, strings.TrimSpace(review.Feedback)))
		}
	}
	if result.Verdict == "approve" && len(reviews) > 0 {
		result.ApprovedHeadSHA = reviews[0].ReviewedCommitSHA
		for _, review := range reviews[1:] {
			if review.ReviewedCommitSHA != result.ApprovedHeadSHA {
				result.Verdict, result.ReasonCode, result.Summary, result.ApprovedHeadSHA = "changes_requested", "review_head_mismatch", "Review seats evaluated different pull-request heads.", ""
				break
			}
		}
	}
	result.Feedback = strings.Join(feedback, "\n")
	return result
}

func reviewDecisionPayload(decision core.ReviewDecision) []byte {
	payload := map[string]any{
		"review_work_order_id": decision.ReviewWorkOrderID, "verdict": decision.Verdict,
		"reason_code": decision.ReasonCode, "summary": decision.Summary, "feedback": decision.Feedback,
		"reviewed_commit_sha": decision.ReviewedCommitSHA, "reviewer": decision.Reviewer,
		"evidence_ids":            decision.EvidenceIDs,
		"requirement_citations":   decision.RequirementCitations,
		"done_criteria_coverage":  decision.DoneCriteriaAssessment,
		"governance_assessment":   decision.GovernanceAssessment,
		"verification_assessment": decision.VerificationAssessment,
		"reviewer_model":          decision.ReviewerModel, "reviewer_session": decision.ReviewerSession,
		"same_model_as_implementer": decision.SameModelAsImplementer,
		"review_round":              decision.ReviewRound, "review_seat": decision.ReviewSeat,
		"review_kind": decision.ReviewKind, "review_scope": decision.ReviewScope,
		"baseline_sha": decision.BaselineSHA, "head_sha": decision.HeadSHA,
		"required_model": decision.RequiredModel, "required_harness": decision.RequiredHarness,
		"required_effort":      decision.RequiredEffort,
		"model_enforcement":    decision.ModelEnforcement,
		"publication_eligible": decision.PublicationEligible,
	}
	if decision.AuthorityDrift {
		payload["authority_drift"] = true
	}
	if decision.DocumentationAssessment != nil {
		payload["documentation_assessment"] = decision.DocumentationAssessment
	}
	if len(decision.Findings) > 0 {
		payload["findings"] = decision.Findings
	}
	return core.JSONPayload(payload)
}

func scanWorkOrder(row interface{ Scan(...any) error }) (core.WorkOrder, error) {
	var order core.WorkOrder
	var stage, state string
	var harnessConfig, checkpoint, rateLimit, servedRequirementSnapshot, governanceSnapshot []byte
	var digest *string
	// The claim attribution is NULL for every claim by a person and for every
	// row written before it existed (component-companions).
	var companionID, ownerUserID, agentHandle pgtype.Text
	var lease, queueEntered, queueDeadline, queueBlockedAt, executionStarted, executionDeadline, lastFailureAt, nextRetryAt, recoveryWindow, nextAutomaticRecovery, baseConflictChecked, rateLimitObservedAt pgtype.Timestamptz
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
		&order.TokensOut, &order.CostReported, &order.CacheReadTokens, &order.CacheWriteTokens, &order.ResolvedModel, &order.UsageReported, &order.SelfReported, &rateLimit, &rateLimitObservedAt, &order.CreatedAt, &order.UpdatedAt, &servedRequirementSnapshot, &digest, &governanceSnapshot,
		&order.DeclaredReviewSeats, &companionID, &ownerUserID, &agentHandle)
	order.CompanionID, order.OwnerUserID, order.AgentHandle = companionID.String, ownerUserID.String, agentHandle.String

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

	if digest != nil {
		order.GovernanceSnapshotDigest = *digest
	}
	if governanceSnapshot != nil && err == nil {
		var snapshot core.GovernanceSnapshot
		err = json.Unmarshal(governanceSnapshot, &snapshot)
		order.GovernanceSnapshot = &snapshot
	}

	order.Claimable = order.ClaimableAt(time.Now().UTC())
	return order, err
}

// clearExecutionPinsSQL resets every harness, model, and effort pin on an
// order re-entering the queue, including a legacy server-pinned harness snapshot.
// Review round and seat stay untouched (req-worker AC-2.2, AC-2.3; DEC-56).
const clearExecutionPinsSQL = `required_model='',required_harness='',required_effort='',required_harness_config='{}'::jsonb`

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

func specFromDB(spec db.TaskSpec) core.SpecVersion {
	return core.SpecVersion{
		TaskID: spec.TaskID, Version: int(spec.Version), Content: spec.Content,
		AcceptanceCount: int(spec.AcceptanceCount), Acceptance: append([]byte(nil), spec.Acceptance...),
		Decomposition: append([]byte(nil), spec.Decomposition...), Approved: spec.Approved,
		Agent: spec.Agent, Model: spec.Model, ReviewSeats: seatCountFromInt4(spec.ReviewSeats),
		Origin: core.PlanOrigin(spec.Origin), BaseCommit: textPointer(spec.BaseCommit),
		CreatedAt: spec.CreatedAt.Time, ApprovedAt: nullableTime(spec.ApprovedAt),
	}
}

// textPointer maps a nullable text column to a nil or non-nil string.
func textPointer(value pgtype.Text) *string {
	if !value.Valid {
		return nil
	}
	text := value.String
	return &text
}

// int4FromSeatCount and seatCountFromInt4 map the nullable planned review
// seat count (feature-review-seat-minimum RS-2).
func int4FromSeatCount(value *int) pgtype.Int4 {
	if value == nil {
		return pgtype.Int4{}
	}
	return pgtype.Int4{Int32: int32(*value), Valid: true}
}

func seatCountFromInt4(value pgtype.Int4) *int {
	if !value.Valid {
		return nil
	}
	count := int(value.Int32)
	return &count
}

func firstOrderDirectionTx(ctx context.Context, tx pgx.Tx, order *core.WorkOrder) error {
	var direction string
	err := tx.QueryRow(ctx, `SELECT intake_operator_direction FROM tasks WHERE workspace_id=$1 AND id=$2 AND NOT EXISTS(SELECT 1 FROM work_orders WHERE workspace_id=$1 AND task_id=$2 AND id<>$3)`, workspace(ctx), order.TaskID, order.ID).Scan(&direction)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if direction == "" {
		return nil
	}
	order.OperatorDirection = direction
	_, err = tx.Exec(ctx, `UPDATE work_orders SET operator_direction=$3 WHERE workspace_id=$1 AND id=$2`, workspace(ctx), order.ID, direction)
	return err
}

// textFromPointer maps a nil or non-nil string to a nullable text column.
func textFromPointer(value *string) pgtype.Text {
	if value == nil {
		return pgtype.Text{}
	}
	return pgtype.Text{String: *value, Valid: true}
}

// approvePlanStateTx sets planning completed with cause plan_approved in the
// transaction that records a plan approval (component-task-lifecycle
// invariant 54; component-plan-state invariant 3; req-task-plan-state AC-1.3).
func approvePlanStateTx(ctx context.Context, tx pgx.Tx, q *db.Queries, taskID string) error {
	var current string
	if err := tx.QueryRow(ctx, `SELECT plan_state FROM tasks WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, workspace(ctx), taskID).Scan(&current); err != nil {
		return notFound(err, "task %s", taskID)
	}
	move := store.PlanStateMoveEvent(taskID, core.PlanState(current), core.PlanCompleted, core.PlanCausePlanApproved)
	if move == nil {
		return nil
	}
	if err := setTaskPlanStateTx(ctx, tx, taskID, core.PlanCompleted); err != nil {
		return err
	}
	return insertEvent(ctx, q, *move)
}

// companionClaimAdmissionTx decides a Companion claim inside the claim
// transaction. It locks the task row before it reads the assignee, so an
// assignment (which locks the same row FOR UPDATE) commits either before the
// read or after the claim. NO KEY UPDATE is the lock the claim's own
// task-state update takes later, so the claim never upgrades a row lock. It
// issues no write, and an error from any read returns before the claim
// writes anything (component-companions invariants 2 and 3).
func companionClaimAdmissionTx(ctx context.Context, tx pgx.Tx, workspaceID string, claim core.WorkOrderClaim, order core.WorkOrder) error {
	assignee, err := lockedTaskAssigneeIdentityTx(ctx, tx, workspaceID, order.TaskID, "FOR NO KEY UPDATE")
	if err != nil {
		return err
	}
	return companionClaimCheckTx(ctx, tx, store.CompanionClaimSubjectFor(workspaceID, claim, order, assignee))
}

// lockedTaskAssigneeIdentityTx reads the task's assignee identity, member or
// connection, from both columns with the named row lock ("" for none). It
// reads no display field.
func lockedTaskAssigneeIdentityTx(ctx context.Context, tx pgx.Tx, workspaceID, taskID, lock string) (*core.TaskAssignee, error) {
	var userID, companionID pgtype.Text
	if err := tx.QueryRow(ctx, `SELECT assignee_user_id, assignee_companion_id FROM tasks WHERE workspace_id=$1 AND id=$2 `+lock, workspaceID, taskID).Scan(&userID, &companionID); err != nil {
		return nil, err
	}
	switch {
	case companionID.Valid:
		return &core.TaskAssignee{CompanionID: companionID.String}, nil
	case userID.Valid:
		return &core.TaskAssignee{UserID: userID.String}, nil
	}
	return nil, nil
}

// sharedCompanionStagesTx reads an assigned connection's allowed_stages
// under a share lock on its row. A missing row reserves no stage.
func sharedCompanionStagesTx(ctx context.Context, tx pgx.Tx, workspaceID, companionID string) ([]string, error) {
	var raw []byte
	err := tx.QueryRow(ctx, `SELECT allowed_stages FROM companion_connections WHERE workspace_id=$1 AND id=$2 FOR SHARE`, workspaceID, companionID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return store.DecodeCompanionList(raw, store.CompanionStageAdmitted)
}

// companionClaimCheckTx reads the live Companion claim state inside the claim
// or renewal transaction and decides it. The connection row is locked, so a
// revocation, rotation, or configuration change of the connection commits
// either before this read or after the claim (component-companions
// invariants 2 and 3; component-work-orders, Claim admission).
func companionClaimCheckTx(ctx context.Context, tx pgx.Tx, subject store.CompanionClaimSubject) error {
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
		// The owner's rows were locked first in the transaction
		// (lockCompanionOwnerRowsTx); an owner that differs from the trusted
		// snapshot is refused by the policy whatever this read answers.
		eligible, ownerErr := companionOwnerEligible(ctx, tx, subject.WorkspaceID, record.OwnerUserID)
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

// lockCompanionOwnerRowsTx locks the owner's account and workspace binding
// rows FOR SHARE before any task or work-order lock, so a deactivation or
// demotion commits either before the Companion check reads them or after
// the claim or renewal. Those writes lock the same rows before any task row
// (a role revocation clears the user's assignments after deleting the
// binding), so taking the owner rows first keeps one lock order.
//
// The workspace row comes first, FOR KEY SHARE: a role revocation locks it
// FOR UPDATE before the binding it deletes, and the claim's event inserts
// take FOR KEY SHARE on it through their foreign key. Taking it first gives
// claims, renewals, and revocations one order: workspace, owner rows, then
// task and order locks. A deactivation and a role grant lock only the user
// or binding row, so they wait for the claim or the claim waits for them.
func lockCompanionOwnerRowsTx(ctx context.Context, tx pgx.Tx, workspaceID, ownerUserID string) error {
	ownerUserID = strings.TrimSpace(ownerUserID)
	if _, err := tx.Exec(ctx, `SELECT 1 FROM workspaces WHERE id=$1 FOR KEY SHARE`, workspaceID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM users WHERE id=$1 FOR SHARE`, ownerUserID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `SELECT 1 FROM workspace_role_bindings WHERE workspace_id=$1 AND user_id=$2 FOR SHARE`, workspaceID, ownerUserID)
	return err
}
