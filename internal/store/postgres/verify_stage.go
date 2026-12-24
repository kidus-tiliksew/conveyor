package postgres

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// verifyReviewReadyTx reports whether the submitted commit passed
// verification, as core.VerifyReviewReady decides it. It guards an approval or
// a merge.
func verifyReviewReadyTx(ctx context.Context, tx pgx.Tx, task core.Task) (bool, error) {
	failure, err := polishFailureTx(ctx, tx, task)
	if err != nil || failure != core.NoPolishFailure {
		return false, err
	}
	if !task.SetupContract.VerifyStage {
		return true, nil
	}
	var ready bool
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM work_orders WHERE workspace_id=$1 AND task_id=$2 AND stage='verify' AND state='completed' AND head_sha=$3 AND head_sha<>'' AND verification_context_id<>'')`, workspace(ctx), task.ID, core.VerifyStageHead(task)).Scan(&ready)
	return ready, err
}

// polishFailureTx answers core.FailedPolishVerifyOrder for the stored task.
func polishFailureTx(ctx context.Context, tx pgx.Tx, task core.Task) (core.PolishFailure, error) {
	deciding, err := failedPolishOrdersTx(ctx, tx, workspace(ctx), task)
	if err != nil {
		return core.NoPolishFailure, err
	}
	_, failure := core.FailedPolishVerifyOrder(task, deciding)
	return failure, nil
}

// refuseUnrecordedPolishFailureTx refuses, in the words of class, to change a
// round while the polished commit has a failed verification without its record.
func refuseUnrecordedPolishFailureTx(ctx context.Context, tx pgx.Tx, task core.Task, class error) error {
	failure, err := polishFailureTx(ctx, tx, task)
	if err != nil {
		return err
	}
	if failure == core.PolishFailureUnrecorded {
		return store.PolishFailureUnrecordedRefusal(class)
	}
	return nil
}

// failedPolishOrdersTx reads the one order that decides
// core.FailedPolishVerifyOrder: the newest of the commit's completed verify
// orders and the task's submissions. It filters on no context, so an order whose
// failure has no record is read with its mark and its empty context. A task with
// no cleared polish pass needs no read.
func failedPolishOrdersTx(ctx context.Context, tx pgx.Tx, workspaceID string, task core.Task) ([]core.WorkOrder, error) {
	if !task.PolishFallbackDelta || task.PolishHeadSHA == "" {
		return nil, nil
	}
	return scannedOrdersTx(ctx, tx, "SELECT "+activityWorkOrderColumns+` FROM work_orders WHERE workspace_id=$1 AND task_id=$2
		AND ((stage='verify' AND state='completed' AND head_sha=$3) OR (stage='implement' AND state IN ('submitted','completed')))
		ORDER BY created_at DESC, id DESC LIMIT 1`, workspaceID, task.ID, task.PolishHeadSHA)
}

// failedPolishSourcesTx reads store.VerificationReviewState.VerifyOrders for
// one seat.
func failedPolishSourcesTx(ctx context.Context, tx pgx.Tx, workspaceID string, task core.Task, seat core.WorkOrder) ([]core.WorkOrder, error) {
	orders, err := failedPolishOrdersTx(ctx, tx, workspaceID, task)
	if err != nil || seat.FailedPolishContextID == "" {
		return orders, err
	}
	sources, err := scannedOrdersTx(ctx, tx, "SELECT "+activityWorkOrderColumns+` FROM work_orders WHERE workspace_id=$1 AND task_id=$2
		AND stage='verify' AND failed_polish_context_id=$3 ORDER BY id`, workspaceID, task.ID, seat.FailedPolishContextID)
	if err != nil {
		return nil, err
	}
	return append(orders, sources...), nil
}

// failedPolishRoundTx reads the failure that the seats of the decision's round
// recorded, as store.FailedPolishRound selects it.
func failedPolishRoundTx(ctx context.Context, tx pgx.Tx, workspaceID string, decision core.ReviewDecision) (store.ReviewRoundBinding, bool, error) {
	seats, err := scannedOrdersTx(ctx, tx, "SELECT "+activityWorkOrderColumns+` FROM work_orders WHERE workspace_id=$1 AND task_id=$2
		AND stage='review' AND review_round=$3 AND failed_polish_context_id<>'' ORDER BY review_seat, id`, workspaceID, decision.TaskID, decision.ReviewRound)
	if err != nil {
		return store.ReviewRoundBinding{}, false, err
	}
	binding, failed := store.FailedPolishRound(seats, decision.TaskID, decision.ReviewRound, decision.ReviewWorkOrderID)
	return binding, failed, nil
}

// scannedOrdersTx returns every order of a query over the activity columns, or
// the first query, scan or iteration error and no order.
func scannedOrdersTx(ctx context.Context, tx pgx.Tx, query string, args ...any) ([]core.WorkOrder, error) {
	rows, err := tx.Query(ctx, query, args...)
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
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return orders, nil
}

// requireVerifyReviewTx admits a verdict of reviewOrderID: the submitted commit
// passed verification, its failed polish pass is under review, or the seat
// repeats the verdict it already gave on such a failure.
func requireVerifyReviewTx(ctx context.Context, tx pgx.Tx, task core.Task, reviewOrderID string) error {
	failure, err := polishFailureTx(ctx, tx, task)
	if err != nil {
		return err
	}
	ready := failure == core.PolishFailureRecorded
	if failure == core.NoPolishFailure {
		if ready, err = verifyReviewReadyTx(ctx, tx, task); err != nil {
			return err
		}
	}
	if failure == core.NoPolishFailure && !ready {
		seats, readErr := scannedOrdersTx(ctx, tx, "SELECT "+activityWorkOrderColumns+` FROM work_orders WHERE workspace_id=$1 AND task_id=$2 AND id=$3`, workspace(ctx), task.ID, reviewOrderID)
		if readErr != nil {
			return readErr
		}
		ready = len(seats) == 1 && store.FailedPolishSeatAnswered(seats[0])
	}
	if !ready {
		return fmt.Errorf("review requires completed verification for the submitted head")
	}
	return nil
}
