package singlestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

const companionEventColumns = `workspace_id, seq, event_id, event_type, occurred_at, payload`

func scanCompanionEvent(row interface{ Scan(...any) error }) (store.CompanionEvent, error) {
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
// next cursor of the locked companion_workspace_state row in the same
// transaction, on the workspace's own partition, so cursors become visible
// in ascending order. No process-local counter or global AUTO_INCREMENT
// cursor is used (req-companion-connections AC-4.1, AC-4.3).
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
	err = s.companionTx(ctx, workspaceID, func(ctx context.Context, tx *sql.Tx) error {
		seq, err := lockCompanionWorkspaceTx(ctx, tx, workspaceID)
		if err != nil {
			return err
		}
		existing, err := scanCompanionEvent(tx.QueryRowContext(ctx, `SELECT `+companionEventColumns+` FROM companion_events WHERE workspace_id=? AND event_id=?`, workspaceID, input.EventID))
		if err == nil {
			recorded = existing
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		seq++
		if _, err := tx.ExecContext(ctx, `INSERT INTO companion_events (workspace_id, seq, event_id, event_type, occurred_at, payload) VALUES (?, ?, ?, ?, ?, ?)`,
			workspaceID, seq, input.EventID, input.EventType, input.OccurredAt, payload); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE companion_workspace_state SET event_seq=? WHERE workspace_id=?`, seq, workspaceID); err != nil {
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
	err = s.companionTx(ctx, workspaceID, func(ctx context.Context, tx *sql.Tx) error {
		var highWater int64
		if err := tx.QueryRowContext(ctx, `SELECT event_seq FROM companion_workspace_state WHERE workspace_id=?`, workspaceID).Scan(&highWater); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		record, err := scanCompanionRecord(tx.QueryRowContext(ctx, `SELECT `+companionConnectionColumns+` FROM companion_connections WHERE workspace_id=? AND id=?`, workspaceID, companionID))
		if errors.Is(err, sql.ErrNoRows) {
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
		if types := record.SubscribedEventTypes; len(types) > 0 {
			args := []any{workspaceID, cursor, highWater}
			for _, eventType := range types {
				args = append(args, eventType)
			}
			args = append(args, limit)
			rows, err := tx.QueryContext(ctx, `SELECT `+companionEventColumns+` FROM companion_events WHERE workspace_id=? AND seq>? AND seq<=? AND event_type IN (`+
				strings.TrimSuffix(strings.Repeat("?,", len(types)), ",")+`) ORDER BY seq LIMIT ?`, args...)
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
