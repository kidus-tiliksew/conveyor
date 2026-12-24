package singlestore

import (
	"context"
	"database/sql"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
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
	ws, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	var ids []string
	err = s.taskTx(ctx, taskID, func(tx *sql.Tx) error {
		var found string
		if err := tx.QueryRowContext(ctx, `SELECT id FROM tasks WHERE workspace_id=? AND id=? FOR UPDATE`, ws, taskID).Scan(&found); err != nil {
			return notFound(err, "task %s", taskID)
		}
		// The receipt of an earlier request is an event on another partition
		// than the lock, so the claim waits until that event is visible.
		receiptKey := "verification-delivery-retry:" + ws + ":" + taskID
		if _, _, err := awaitClaimedRecord(ctx, tx, receiptKey, ws, taskID); err != nil {
			return err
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
			if err = claimVerificationDeliveryTx(ctx, tx, ws, key); err != nil {
				return err
			}
			latest, ok, err := deliveryLatestRowTx(ctx, tx, ws, key)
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
			if err = putDelivery(ctx, tx, updated); err != nil {
				return err
			}
			id, err := insertEventWithID(ctx, tx, event)
			if err != nil {
				return err
			}
			if err = recordClaimedRecord(ctx, tx, receiptKey, claimedRecord{Table: claimedEventsTable, ID: id}); err != nil {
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
func verificationDeliveryTaskKeysTx(ctx context.Context, tx *sql.Tx, ws, taskID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT pr_key FROM verification_publication_deliveries WHERE workspace_id=? AND task_id=? ORDER BY pr_key`, ws, taskID)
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
func verificationDeliveryRetryEventsTx(ctx context.Context, tx *sql.Tx, ws, taskID, actorID, requestID string) ([]core.Event, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,actor_id,kind,payload_json FROM events_columnstore WHERE workspace_id=? AND event_shard_key=? AND task_id=event_shard_key AND kind=? AND actor_id=? AND JSON_EXTRACT_STRING(payload_json,'request_id')=? ORDER BY at,id`, ws, taskID, store.VerificationDeliveryRetryEvent, actorID, requestID)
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
