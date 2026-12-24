package singlestore

import (
	"context"
	"database/sql"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

func (s *Store) ReadVerificationReview(ctx context.Context, taskID, orderID string) (store.VerificationReviewState, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ReadVerificationReview")
	var state store.VerificationReviewState
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		rows, err := verificationRowsTx(ctx, tx, documentWorkspace(ctx), taskID, store.VerificationSnapshotTables)
		if err != nil {
			return err
		}
		order, err := getOrderRow(ctx, tx, orderID)
		if err != nil {
			return err
		}
		if order.TaskID != taskID {
			return store.ErrVerificationAccess
		}
		task, err := getTaskRow(ctx, tx, taskID)
		if err != nil {
			return err
		}
		verifyOrders, err := failedPolishSourcesTx(ctx, tx, task, order)
		if err != nil {
			return err
		}
		state = store.VerificationReviewState{Rows: rows, Order: order, VerifyOrders: verifyOrders}
		return nil
	})
	return state, err
}
