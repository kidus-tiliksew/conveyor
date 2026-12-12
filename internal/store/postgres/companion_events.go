package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

func scanCompanionEvent(row pgx.Row) (store.CompanionEvent, error) {
	var event store.CompanionEvent
	var payload []byte
	if err := row.Scan(&event.WorkspaceID, &event.Seq, &event.EventID, &event.EventType, &event.OccurredAt, &payload); err != nil {
		return store.CompanionEvent{}, err
	}
	decoded, err := store.DecodeCompanionEventPayload(payload)
	if err != nil {
		return store.CompanionEvent{}, err
	}
	event.Payload, event.OccurredAt = decoded, event.OccurredAt.UTC()
	return event, nil
}

// AppendCompanionEvent implements store.CompanionStore. The event takes the
// next cursor of the locked companion_workspace_state row, which stays
// locked until commit, so cursors become visible in ascending order. No
// global sequence is used (req-companion-connections AC-4.1, AC-4.3).
func (s *Store) AppendCompanionEvent(ctx context.Context, workspaceID string, input store.CompanionEventInput) (store.CompanionEvent, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "AppendCompanionEvent")
	if _, err := store.RequireActor(ctx); err != nil {
		return store.CompanionEvent{}, err
	}
	workspaceID, err := store.NormalizeCompanionWorkspace(workspaceID)
	if err != nil {
		return store.CompanionEvent{}, err
	}
	input, payload, err := store.NormalizeCompanionEvent(input, time.Now())
	if err != nil {
		return store.CompanionEvent{}, err
	}
	var recorded store.CompanionEvent
	err = s.companionTx(ctx, func(tx pgx.Tx, _ *db.Queries) error {
		seq, err := lockCompanionWorkspaceTx(ctx, tx, workspaceID)
		if err != nil {
			return err
		}
		existing, err := scanCompanionEvent(tx.QueryRow(ctx, db.GetCompanionEventByID, workspaceID, input.EventID))
		if err == nil {
			recorded = existing
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		seq++
		if _, err := tx.Exec(ctx, db.InsertCompanionEvent, workspaceID, seq, input.EventID, input.EventType, input.OccurredAt, payload); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, db.SetCompanionEventSeq, workspaceID, seq); err != nil {
			return err
		}
		recorded = store.CompanionEvent{EventID: input.EventID, Seq: seq, EventType: input.EventType, WorkspaceID: workspaceID, OccurredAt: input.OccurredAt, Payload: input.Payload}
		return nil
	})
	if err != nil {
		return store.CompanionEvent{}, err
	}
	return recorded, nil
}

// ListCompanionEvents implements store.CompanionStore. The high-water mark is
// read first and bounds the page, and the connection's subscription is read
// after it. Every returned event committed before that subscription read, so
// a subscription change never makes the cursor pass an event of a newly
// subscribed type.
func (s *Store) ListCompanionEvents(ctx context.Context, workspaceID, companionID, after string, limit int) (store.CompanionEventPage, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListCompanionEvents")
	workspaceID, companionID, err := store.NormalizeCompanionTarget(workspaceID, companionID)
	if err != nil {
		return store.CompanionEventPage{}, err
	}
	limit = store.CompanionEventLimit(limit)
	var page store.CompanionEventPage
	err = s.inTx(ctx, func(tx pgx.Tx, _ *db.Queries) error {
		var highWater int64
		if err := tx.QueryRow(ctx, db.ReadCompanionEventSeq, workspaceID).Scan(&highWater); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		record, err := scanCompanionRecord(tx.QueryRow(ctx, db.GetCompanionConnection, workspaceID, companionID))
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: companion connection", store.ErrNotFound)
		}
		if err != nil {
			return err
		}
		if !record.Active() {
			return store.ErrCompanionUnauthorized
		}
		cursor, err := store.ParseCompanionCursor(after, highWater)
		if err != nil {
			return err
		}
		events := []store.CompanionEvent{}
		if len(record.SubscribedEventTypes) > 0 {
			rows, err := tx.Query(ctx, db.ListCompanionEventsAfter, workspaceID, cursor, highWater, record.SubscribedEventTypes, limit)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				event, err := scanCompanionEvent(rows)
				if err != nil {
					return err
				}
				events = append(events, event)
			}
			if err := rows.Err(); err != nil {
				return err
			}
		}
		page = store.CompanionEventPageOf(events, cursor)
		return nil
	})
	if err != nil {
		return store.CompanionEventPage{}, err
	}
	return page, nil
}
