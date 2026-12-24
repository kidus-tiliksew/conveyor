package postgres

import (
	"context"
	"github.com/jackc/pgx/v5"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

func (s *Store) ReadVerificationReview(ctx context.Context, taskID, orderID string) (store.VerificationReviewState, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ReadVerificationReview")
	var state store.VerificationReviewState
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		records, err := q.ListVerificationRecords(ctx, workspace(ctx), taskID, store.VerificationSnapshotTables)
		if err != nil {
			return err
		}
		order, err := scanWorkOrder(tx.QueryRow(ctx, "SELECT "+workOrderColumns+" FROM work_orders WHERE workspace_id=$1 AND id=$2", workspace(ctx), orderID))
		if err != nil {
			return err
		}
		if order.TaskID != taskID {
			return store.ErrVerificationAccess
		}
		task, err := q.GetTask(ctx, db.GetTaskParams{ID: taskID, WorkspaceID: workspace(ctx)})
		if err != nil {
			return notFound(err, "task %s", taskID)
		}
		verifyOrders, err := failedPolishSourcesTx(ctx, tx, workspace(ctx), taskFromDB(task), order)
		if err != nil {
			return err
		}
		state = store.VerificationReviewState{Rows: verificationRows(records), Order: order, VerifyOrders: verifyOrders}
		return nil
	})
	return state, err
}
