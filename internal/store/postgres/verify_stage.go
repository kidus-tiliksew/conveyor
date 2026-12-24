package postgres

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// verifyReviewReadyTx reports whether the submitted commit passed
// verification. It guards an approval or a merge, so a polish pass that failed
// verification answers no, also when the commit passed an earlier one.
func verifyReviewReadyTx(ctx context.Context, tx pgx.Tx, task core.Task) (bool, error) {
	failed, err := failedPolishReviewTx(ctx, tx, task)
	if err != nil || failed {
		return false, err
	}
	if !task.SetupContract.VerifyStage {
		return true, nil
	}
	var ready bool
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM work_orders WHERE workspace_id=$1 AND task_id=$2 AND stage='verify' AND state='completed' AND head_sha=$3 AND head_sha<>'' AND verification_context_id<>'')`, workspace(ctx), task.ID, core.VerifyStageHead(task)).Scan(&ready)
	return ready, err
}

// failedPolishReviewTx reports whether the task stands at the review of a
// polished commit that failed verification. It admits a review only.
func failedPolishReviewTx(ctx context.Context, tx pgx.Tx, task core.Task) (bool, error) {
	deciding, err := failedPolishOrdersTx(ctx, tx, workspace(ctx), task)
	if err != nil {
		return false, err
	}
	_, failed := core.FailedPolishVerifyOrder(task, deciding)
	return failed, nil
}

// failedPolishOrdersTx reads the one order that decides
// core.FailedPolishVerifyOrder: the newest of the commit's completed verify
// orders and the task's submissions. A task with no cleared polish pass needs
// no read.
func failedPolishOrdersTx(ctx context.Context, tx pgx.Tx, workspaceID string, task core.Task) ([]core.WorkOrder, error) {
	if !task.PolishFallbackDelta || task.PolishHeadSHA == "" {
		return nil, nil
	}
	rows, err := tx.Query(ctx, "SELECT "+activityWorkOrderColumns+` FROM work_orders WHERE workspace_id=$1 AND task_id=$2
		AND ((stage='verify' AND state='completed' AND head_sha=$3) OR (stage='implement' AND state IN ('submitted','completed')))
		ORDER BY created_at DESC, id DESC LIMIT 1`, workspaceID, task.ID, task.PolishHeadSHA)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var orders []core.WorkOrder
	for rows.Next() {
		order, scanErr := scanWorkOrder(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		orders = append(orders, order)
	}
	return orders, rows.Err()
}

// failedPolishRoundTx reads the failure that the seats of the decision's round
// recorded, as store.FailedPolishRound selects it.
func failedPolishRoundTx(ctx context.Context, tx pgx.Tx, workspaceID string, decision core.ReviewDecision) (store.ReviewRoundBinding, bool, error) {
	rows, err := tx.Query(ctx, "SELECT "+activityWorkOrderColumns+` FROM work_orders WHERE workspace_id=$1 AND task_id=$2
		AND stage='review' AND review_round=$3 AND failed_polish_context_id<>'' ORDER BY review_seat, id`, workspaceID, decision.TaskID, decision.ReviewRound)
	if err != nil {
		return store.ReviewRoundBinding{}, false, err
	}
	defer rows.Close()
	var seats []core.WorkOrder
	for rows.Next() {
		seat, scanErr := scanWorkOrder(rows)
		if scanErr != nil {
			return store.ReviewRoundBinding{}, false, scanErr
		}
		seats = append(seats, seat)
	}
	if err = rows.Err(); err != nil {
		return store.ReviewRoundBinding{}, false, err
	}
	binding, failed := store.FailedPolishRound(seats, decision.TaskID, decision.ReviewRound, decision.ReviewWorkOrderID)
	return binding, failed, nil
}

func requireVerifyReviewTx(ctx context.Context, tx pgx.Tx, task core.Task) error {
	ready, err := verifyReviewReadyTx(ctx, tx, task)
	if err != nil {
		return err
	}
	if !ready {
		if ready, err = failedPolishReviewTx(ctx, tx, task); err != nil {
			return err
		}
	}
	if !ready {
		return fmt.Errorf("review requires completed verification for the submitted head")
	}
	return nil
}
