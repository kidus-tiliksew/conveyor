package singlestore

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// The shared event writers check the context actor before any SQL. An actor
// already named on the event envelope does not bypass the check, and the
// caller's transaction rolls back on refusal (component-persistence, Actor
// context; req-accounts-and-membership REQ-3).

func insertEvent(ctx context.Context, tx *sql.Tx, e core.Event) error {
	_, err := insertEventWithID(ctx, tx, e)
	return err
}
func insertEventWithID(ctx context.Context, tx *sql.Tx, e core.Event) (int64, error) {
	if _, err := store.RequireActor(ctx); err != nil {
		return 0, fmt.Errorf("task event %q: %w", e.Kind, err)
	}
	if e.TaskID == "" {
		return 0, fmt.Errorf("task-bound event requires a task id")
	}
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM tasks WHERE workspace_id=? AND id=?`, documentWorkspace(ctx), e.TaskID).Scan(&exists); err != nil {
		return 0, notFound(err, "task %s", e.TaskID)
	}
	if e.At.IsZero() {
		e.At = time.Now().UTC()
	}
	// A history correction is no activity, so it leaves the task's stored event
	// columns as they are.
	if e.Kind == store.TaskHistoryCorrected {
		ctx = context.WithValue(ctx, withoutTaskActivityKey{}, true)
	}
	if err := insertWorkspaceEvent(ctx, tx, e); err != nil {
		return 0, err
	}
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT LAST_INSERT_ID()`).Scan(&id)
	if err != nil {
		return 0, err
	}
	if err = noteTaskEventActivity(ctx, tx, e.TaskID, e.At, id); err != nil {
		return 0, err
	}
	// The saved versions of a task change in the transaction that records the
	// event which brings them.
	if err = applyStaleContextEventTx(ctx, tx, documentWorkspace(ctx), e, false); err != nil {
		return 0, fmt.Errorf("save stale-context versions for %q: %w", e.Kind, err)
	}
	return id, nil
}

const refreshTaskActivityColumnsSQL = `UPDATE tasks SET latest_job_stage=?, latest_claim_stage=? WHERE workspace_id=? AND id=?`

type taskActivityMark struct {
	at time.Time
	id int64
}

// withoutTaskActivityKey marks the write of an event that is no activity on
// its task. The event writer and the row writer below it both note activity,
// so the mark travels in the context and both obey it.
type withoutTaskActivityKey struct{}

// noteTaskEventActivity remembers the newest event tuple in tx. Commit
// preparation writes it, so a held event transaction does not lock the task
// row for as long as it stays open.
func noteTaskEventActivity(ctx context.Context, tx *sql.Tx, taskID string, at time.Time, id int64) error {
	if strings.TrimSpace(taskID) == "" || id == 0 || ctx.Value(withoutTaskActivityKey{}) != nil {
		return nil
	}
	value, ok := txBatches.Load(tx)
	if !ok {
		return nil
	}
	state := value.(*txNoticeState)
	if state.taskActivity == nil {
		state.taskActivity = map[string]taskActivityMark{}
	}
	key := documentWorkspace(ctx) + "\x00" + taskID
	cur, seen := state.taskActivity[key]
	at = storedEventInstant(at)
	if keepsNewerTaskActivity(cur, seen, at, id) {
		state.taskActivity[key] = taskActivityMark{at: at, id: id}
	}
	return nil
}

// storedEventInstant is the precision events_columnstore keeps. mysql.TimeTruncate
// stores microseconds, so a nanosecond comparison can keep an older event id.
func storedEventInstant(at time.Time) time.Time {
	return at.UTC().Truncate(time.Microsecond)
}

func keepsNewerTaskActivity(cur taskActivityMark, seen bool, at time.Time, id int64) bool {
	at = storedEventInstant(at)
	curAt := storedEventInstant(cur.at)
	return !seen || at.After(curAt) || (at.Equal(curAt) && id > cur.id)
}

func activityColumnsMissing(err error) bool {
	if err == nil {
		return false
	}
	text := err.Error()
	return strings.Contains(text, "Unknown column") || strings.Contains(text, "1054")
}

// refreshTaskActivityColumns reloads the two stage columns from rowstore
// point reads. A correlated UPDATE compiled for longer than the write budget
// on SingleStore.
func refreshTaskActivityColumns(ctx context.Context, tx *sql.Tx, taskID string) error {
	if strings.TrimSpace(taskID) == "" {
		return nil
	}
	ws := documentWorkspace(ctx)
	var jobStage string
	err := tx.QueryRowContext(ctx, `SELECT stage FROM jobs WHERE workspace_id=? AND task_id=? ORDER BY started_at DESC, id DESC LIMIT 1`, ws, taskID).Scan(&jobStage)
	if errors.Is(err, sql.ErrNoRows) {
		jobStage, err = "", nil
	}
	if err != nil {
		return err
	}
	var claimStage string
	err = tx.QueryRowContext(ctx, `SELECT stage FROM work_orders WHERE workspace_id=? AND task_id=? AND state='claimed' ORDER BY execution_started_at DESC, created_at DESC, id DESC LIMIT 1`, ws, taskID).Scan(&claimStage)
	if errors.Is(err, sql.ErrNoRows) {
		claimStage, err = "", nil
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, refreshTaskActivityColumnsSQL, jobStage, claimStage, ws, taskID)
	if activityColumnsMissing(err) {
		return nil
	}
	return err
}

// refreshStagesForRowWrite reloads stage columns after a jobs or work_orders
// write. activityExec paths that change started_at or leave claimed refresh
// themselves; this covers writeRow.
func refreshStagesForRowWrite(ctx context.Context, tx *sql.Tx, w rowWrite) error {
	taskID, _ := w.values["task_id"].(string)
	if taskID == "" {
		taskID, _ = w.where["task_id"].(string)
	}
	if taskID == "" {
		id, _ := w.where["id"].(string)
		if id == "" {
			id, _ = w.values["id"].(string)
		}
		if id == "" {
			return nil
		}
		err := tx.QueryRowContext(ctx, `SELECT task_id FROM `+w.table+` WHERE workspace_id=? AND id=?`, documentWorkspace(ctx), id).Scan(&taskID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	return refreshTaskActivityColumns(ctx, tx, taskID)
}

func insertWorkspaceEvent(ctx context.Context, tx *sql.Tx, event core.Event) error {
	return insertWorkspaceEventInto(ctx, tx, event, "events_columnstore")
}

func insertWorkspaceEventInto(ctx context.Context, tx *sql.Tx, event core.Event, table string) error {
	ws, err := workspace(ctx)
	if err != nil {
		return err
	}
	actor, err := store.RequireActor(ctx)
	if err != nil {
		return fmt.Errorf("workspace event %q: %w", event.Kind, err)
	}
	if event.ActorID == "" {
		event.ActorID = actor.ID
	}
	if event.ActorRole == "" {
		event.ActorRole = actor.Role
	}
	if event.At.IsZero() {
		event.At = time.Now().UTC()
	}
	if event.Payload == nil {
		event.Payload = json.RawMessage(`{}`)
	}
	result, err := writeRow(logTx(ctx, tx), tx, rowWrite{table: table, operation: "INSERT", values: map[string]any{"workspace_id": ws, "task_id": nullString(event.TaskID), "job_id": nullString(event.JobID), "kind": event.Kind, "actor_id": event.ActorID, "actor_role": string(event.ActorRole), "payload_json": []byte(event.Payload), "at": event.At}})
	if err != nil {
		return err
	}
	event.ID, err = result.LastInsertId()
	if err != nil {
		return err
	}
	store.NoteCommittedTaskEvent(ctx, event)
	projection := store.ProjectLineageEvent(ws, event)
	for _, l := range projection.Suppresses {
		if _, err = tx.ExecContext(ctx, `DELETE FROM links WHERE workspace_id=? AND src_type=? AND src_id=? AND dst_type=? AND dst_id=? AND kind=?`, ws, l.SrcType, l.SrcID, l.DstType, l.DstID, l.Kind); err != nil {
			return err
		}
	}
	for _, l := range projection.Links {
		if err = insertLineageLink(ctx, tx, l); err != nil {
			return err
		}
	}
	return nil
}

// Task timelines stay on one partition. Task-less audit rows use independent
// random keys instead of concentrating every NULL task ID on one partition.
func eventShardKey(taskID string) string {
	if taskID != "" {
		return taskID
	}
	return "event/" + rand.Text()
}
