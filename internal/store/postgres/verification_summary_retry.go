package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// RetryVerificationDeliveriesCommand starts a new round for every failed newest
// delivery of the task in one transaction. It takes the task operation, the
// task's row and then the pull request locks in key order, which is the order
// every other delivery writer uses.
func (s *Store) RetryVerificationDeliveriesCommand(ctx context.Context, lease taskops.TaskLease, taskID, requestID string) ([]string, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RetryVerificationDeliveriesCommand")
	if err := store.ValidateVerificationDeliveryRetry(ctx, lease, taskID, requestID); err != nil {
		return nil, err
	}
	ws := workspace(ctx)
	var ids []string
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := lockWorkOrderTaskTx(ctx, tx, ws, taskID); err != nil {
			return err
		}
		var found string
		if err := tx.QueryRow(ctx, `SELECT id FROM tasks WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, ws, taskID).Scan(&found); err != nil {
			return notFound(err, "task %s", taskID)
		}
		prior, err := verificationDeliveryRetryEventsTx(ctx, tx, ws, taskID, store.ActorFromContext(ctx).ID, requestID)
		if err != nil {
			return err
		}
		if receipt, replayed := store.VerificationDeliveryRetryReceipt(prior, store.ActorFromContext(ctx).ID, requestID); replayed {
			ids = receipt
			return nil
		}
		keys, err := verificationDeliveryTaskKeysTx(ctx, tx, ws, taskID)
		if err != nil {
			return err
		}
		now := store.VerificationDeliveryNow(ctx)
		for _, key := range keys {
			if err = lockVerificationDeliveryTx(ctx, tx, key); err != nil {
				return err
			}
			latest, ok, err := latestVerificationDeliveryTx(ctx, q, key)
			if err != nil {
				return err
			}
			if !ok || latest.TaskID != taskID || latest.State != "failed" {
				continue
			}
			updated, event, err := store.PersonVerificationDeliveryRetry(latest, requestID, now)
			if err != nil {
				return err
			}
			if err = putDelivery(ctx, q, updated); err != nil {
				return err
			}
			if err = insertEvent(ctx, q, event); err != nil {
				return err
			}
			a := store.VerificationDeliveryArgs(updated)
			inserted, err := logqueue.Enqueue(logTx(ctx, tx), s.log, ws, a.Kind(), a.UniqueKey(), a, 5, now)
			if err != nil {
				return err
			}
			if !inserted {
				return store.VerificationDeliveryRetryBusy(taskID)
			}
			ids = append(ids, updated.ID)
		}
		if len(ids) == 0 {
			return store.VerificationDeliveryNotFailed(taskID)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return ids, nil
}

// verificationDeliveryTaskKeysTx returns the pull-request keys that hold a
// delivery of the task, in key order.
func verificationDeliveryTaskKeysTx(ctx context.Context, tx pgx.Tx, ws, taskID string) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT pr_key FROM verification_publication_deliveries WHERE workspace_id=$1 AND task_id=$2 ORDER BY pr_key`, ws, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var key string
		if err = rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return keys, nil
}

// verificationDeliveryRetryEventsTx reads the audit events of one person's
// earlier request, which are the receipt a repeated request gets.
func verificationDeliveryRetryEventsTx(ctx context.Context, tx pgx.Tx, ws, taskID, actorID, requestID string) ([]core.Event, error) {
	rows, err := tx.Query(ctx, `SELECT id,actor_id,kind,payload_json FROM events WHERE workspace_id=$1 AND task_id=$2 AND kind=$3 AND actor_id=$4 AND payload_json->>'request_id'=$5 ORDER BY at,id`, ws, taskID, store.VerificationDeliveryRetryEvent, actorID, requestID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []core.Event
	for rows.Next() {
		var event core.Event
		if err = rows.Scan(&event.ID, &event.ActorID, &event.Kind, &event.Payload); err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return events, nil
}
