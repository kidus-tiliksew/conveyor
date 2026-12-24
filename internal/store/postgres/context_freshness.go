package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func (s *Store) RecordContextObservation(ctx context.Context, lease taskops.TaskLease, observation core.ContextObservation) (core.ContextObservation, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordContextObservation")
	var result core.ContextObservation
	id := observation.WorkOrderID
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		taskID, err := workOrderTaskIDTx(ctx, tx, workspace(ctx), id)
		if err != nil {
			return err
		}
		if !lease.ValidForCommand(taskID, string(store.ContextObservationCommand)) {
			return fmt.Errorf("context observation requires taskops lease")
		}
		if err = lockWorkOrderTaskTx(ctx, tx, workspace(ctx), taskID); err != nil {
			return err
		}
		// The checks compare the claim's identity and clocks, and the replay
		// check reads this attempt's earlier observations of the same kind, so
		// the transaction selects nothing else.
		order, err := lockClaimRowTx(ctx, tx, id)
		if err != nil {
			return err
		}
		task := core.Task{ID: taskID, Workspace: workspace(ctx)}
		events, err := attemptObservationsTx(ctx, tx, taskID, observation)
		if err != nil {
			return err
		}
		var event *core.Event
		result, event, err = store.EvaluateContextObservation(ctx, task, order, events, observation, time.Now().UTC())
		if err != nil {
			return err
		}
		if event != nil {
			if err = insertEvent(ctx, q, *event); err != nil {
				return err
			}
		}
		return nil
	})
	return result, err
}

func (s *Store) RecordInProcessContextObservation(ctx context.Context, lease taskops.TaskLease, o core.ContextObservation) (core.ContextObservation, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordInProcessContextObservation")
	var result core.ContextObservation
	if !lease.ValidForCommand(o.TaskID, string(store.ContextObservationCommand)) {
		return result, store.ErrWorkOrderClaimUnauthorized
	}
	err := s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := lockWorkOrderTaskTx(ctx, tx, workspace(ctx), o.TaskID); err != nil {
			return err
		}
		row, err := q.GetJob(ctx, db.GetJobParams{ID: o.JobID, WorkspaceID: workspace(ctx)})
		if err != nil {
			return err
		}
		rows, err := q.ListEvents(ctx, db.ListEventsParams{TaskID: nullableText(o.TaskID), WorkspaceID: workspace(ctx)})
		if err != nil {
			return err
		}
		events := make([]core.Event, len(rows))
		for i := range rows {
			events[i] = eventFromDB(rows[i])
		}
		var event *core.Event
		result, event, err = store.EvaluateInProcessContextObservation(ctx, core.Task{ID: o.TaskID, Workspace: workspace(ctx)}, jobFromDB(row), events, o, time.Now().UTC())
		if err != nil {
			return err
		}
		if event != nil {
			if err = insertEvent(ctx, q, *event); err != nil {
				return err
			}
		}
		return nil
	})
	return result, err
}
