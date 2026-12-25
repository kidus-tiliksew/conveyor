package singlestore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// The statements of a start-up check's page. events_columnstore has no ordered
// index on id, so a read of new events examines the id column of the
// workspace, and only the rows it returns have their payload read. The progress
// row is read under its lock: a commit that spans partitions can release the
// workspace row before this one shows.
const (
	lifecycleAuditMarkSQL     = `SELECT progress,checksum FROM lifecycle_audit_heads WHERE workspace_id=? FOR UPDATE`
	lifecycleAuditCountersSQL = `SELECT 0 AS source,event_count AS n,event_max_id AS highest FROM workspace_activity_revisions WHERE workspace_id=?
UNION ALL
SELECT 1 AS source,position AS n,0 AS highest FROM task_event_positions WHERE workspace_id=?`
	// An ordinary commit takes these two rows last and in this order, so the
	// page does too.
	lifecycleAuditLockPositionSQL = `SELECT position FROM task_event_positions WHERE workspace_id=? FOR UPDATE`
	lifecycleAuditLockCountersSQL = `SELECT event_count,event_max_id FROM workspace_activity_revisions WHERE workspace_id=? FOR UPDATE`
	lifecycleAuditWitnessesSQL    = `SELECT COUNT(*) FROM task_event_witnesses w WHERE w.workspace_id=? AND w.position>? AND w.position<=?`
	lifecycleAuditVisibleSQL      = `SELECT COUNT(*) FROM task_event_witnesses w
JOIN events_columnstore e FORCE INDEX (events_task_event_idx) ON e.event_shard_key=w.event_shard_key AND e.workspace_id=w.workspace_id AND e.id=w.event_id
WHERE w.workspace_id=? AND w.position>? AND w.position<=?`
	lifecycleAuditMaxIDSQL  = `SELECT COALESCE(MAX(id),0) FROM events_columnstore WHERE workspace_id=?`
	lifecycleAuditKeysSQL   = `SELECT id,COALESCE(task_id,''),COALESCE(job_id,''),kind FROM events_columnstore WHERE workspace_id=? AND id>? AND id<=?`
	lifecycleAuditPrefixSQL = `SELECT COUNT(*) FROM events_columnstore WHERE workspace_id=? AND task_id IS NOT NULL AND id<=? AND (at<? OR (at=? AND id<=?)) AND kind IN (`
	// The hash index on task_id reaches a task's events. job_id has no index in
	// this table, so a new order costs a look at the kind, id and job_id columns
	// of the workspace, and never at a payload.
	lifecycleAuditPriorSQL       = `SELECT COUNT(*) FROM events_columnstore WHERE workspace_id=? AND id<=? AND kind IN (`
	lifecycleAuditPriorTasksSQL  = ` AND task_id IN (`
	lifecycleAuditPriorOrdersSQL = ` AND task_id IS NOT NULL AND job_id IN (`
	lifecycleAuditHistorySQL     = `SELECT id,task_id,COALESCE(job_id,''),kind,payload_json,at FROM events_columnstore
WHERE workspace_id=? AND task_id IS NOT NULL AND id>? AND id<=? AND kind IN (`
	lifecycleAuditBehindSQL = ` AND (at>? OR (at=? AND id>?))`
	lifecycleAuditOrderSQL  = ` ORDER BY at,id`
	lifecycleAuditStatesSQL = `SELECT space,entity,state,last_at,last_id,checksum FROM lifecycle_audit_states WHERE workspace_id=? AND generation=?`
	lifecycleAuditTouchSQL  = lifecycleAuditStatesSQL + ` AND space=? AND entity_digest IN (`
	lifecycleAuditSaveSQL   = `INSERT INTO lifecycle_audit_states (workspace_id,generation,space,entity_digest,entity,state,last_at,last_id,checksum) VALUES `
	lifecycleAuditUpsertSQL = ` ON DUPLICATE KEY UPDATE entity=VALUES(entity),generation=VALUES(generation),state=VALUES(state),last_at=VALUES(last_at),last_id=VALUES(last_id),checksum=VALUES(checksum)`

	lifecycleAuditSaveMarkSQL = `INSERT INTO lifecycle_audit_heads (workspace_id,progress,checksum) VALUES (?,?,?) ON DUPLICATE KEY UPDATE progress=VALUES(progress),checksum=VALUES(checksum)`
)

// lifecycleAuditTx runs a page's statements in its transaction.
type lifecycleAuditTx struct {
	st        *Store
	tx        *sql.Tx
	workspace string
}

// lifecycleAuditRows is a result of the page's transaction or of the full
// check's own connection.
type lifecycleAuditRows interface {
	documentScanner
	Next() bool
	Err() error
}

func lifecycleAuditEntityDigest(entity string) string {
	sum := sha256.Sum256([]byte(entity))
	return hex.EncodeToString(sum[:])
}

func (t lifecycleAuditTx) Mark(ctx context.Context) (mark store.LifecycleAuditMark, err error) {
	err = t.tx.QueryRowContext(ctx, lifecycleAuditMarkSQL, t.workspace).Scan(&mark.Progress, &mark.Checksum)
	if errors.Is(err, sql.ErrNoRows) {
		return mark, nil
	}
	return mark, err
}

func (t lifecycleAuditTx) Counters(ctx context.Context) (store.LifecycleAuditCounters, error) {
	var counters store.LifecycleAuditCounters
	var position int64
	err := t.each(ctx, lifecycleAuditCountersSQL, []any{t.workspace, t.workspace}, func(rows lifecycleAuditRows) (bool, error) {
		var source int
		var n, highest int64
		err := rows.Scan(&source, &n, &highest)
		if source == 0 {
			counters = store.CountedLifecycleEvents(n, highest)
		} else {
			position = n
		}
		return true, err
	})
	return counters.At(position), err
}

// LockCounters waits for a commit that shows an event before its counter,
// because that commit still holds the rows.
func (t lifecycleAuditTx) LockCounters(ctx context.Context) (store.LifecycleAuditCounters, error) {
	var position, count, highest int64
	if err := t.tx.QueryRowContext(ctx, lifecycleAuditLockPositionSQL, t.workspace).Scan(&position); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return store.LifecycleAuditCounters{}, err
	}
	err := t.tx.QueryRowContext(ctx, lifecycleAuditLockCountersSQL, t.workspace).Scan(&count, &highest)
	if errors.Is(err, sql.ErrNoRows) {
		return store.LifecycleAuditCounters{}.At(position), nil
	}
	return store.CountedLifecycleEvents(count, highest).At(position), err
}

// AwaitVisible compares the witnesses of the positions with those that join a
// visible event. The witnesses are counted first: a prune between the two reads
// removes only witnesses of visible events, so it can only make the comparison
// fail and the wait go on.
func (t lifecycleAuditTx) AwaitVisible(ctx context.Context, after, through int64) error {
	visible, err := awaitClaimedVisibility(ctx, func() (bool, error) {
		var witnesses, joined int64
		if err := t.tx.QueryRowContext(ctx, lifecycleAuditWitnessesSQL, t.workspace, after, through).Scan(&witnesses); err != nil {
			return false, err
		}
		if err := t.tx.QueryRowContext(ctx, lifecycleAuditVisibleSQL, t.workspace, after, through).Scan(&joined); err != nil {
			return false, err
		}
		return joined >= witnesses, nil
	})
	if err == nil && !visible {
		err = fmt.Errorf("%w: a committed task event is not visible yet", store.ErrRetryable)
	}
	return err
}

// AwaitCommits covers a commit that spans partitions. The events of one task
// share a partition and show together, but a corrupt history can hold one
// order's events on two tasks, and the later one can show first. Every commit
// holds the position row until that row's partition commits. The locking read
// therefore waits for a commit in flight, and the position it returns counts
// all commits that have shown an event. It runs in a transaction of its own, so
// the page never holds the row while it still has to write.
func (t lifecycleAuditTx) AwaitCommits(ctx context.Context, after int64) error {
	var position int64
	if err := t.st.withTx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, lifecycleAuditLockPositionSQL, t.workspace).Scan(&position)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}); err != nil {
		return err
	}
	if position <= after {
		return nil
	}
	return t.AwaitVisible(ctx, after, position)
}

func (t lifecycleAuditTx) MaxEventID(ctx context.Context) (id int64, err error) {
	err = t.tx.QueryRowContext(ctx, lifecycleAuditMaxIDSQL, t.workspace).Scan(&id)
	return id, err
}

// each passes the rows of one read in the page's transaction until scan
// returns false.
func (t lifecycleAuditTx) each(ctx context.Context, query string, args []any, scan func(lifecycleAuditRows) (bool, error)) error {
	rows, err := t.tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	if err := scanLifecycleAuditRows(rows, scan); err != nil {
		return err
	}
	return rows.Close()
}

func scanLifecycleAuditRows(rows lifecycleAuditRows, scan func(lifecycleAuditRows) (bool, error)) error {
	for rows.Next() {
		if more, err := scan(rows); err != nil || !more {
			return err
		}
	}
	return rows.Err()
}

func (t lifecycleAuditTx) Keys(ctx context.Context, after, through int64, pass func(store.LifecycleAuditKey)) error {
	return t.each(ctx, lifecycleAuditKeysSQL, []any{t.workspace, after, through}, func(rows lifecycleAuditRows) (bool, error) {
		var key store.LifecycleAuditKey
		err := rows.Scan(&key.ID, &key.TaskID, &key.JobID, &key.Kind)
		if err == nil {
			pass(key)
		}
		return true, err
	})
}

func lifecycleAuditMarks(values []string, args []any) (string, []any) {
	for _, value := range values {
		args = append(args, value)
	}
	return "?" + strings.Repeat(",?", len(values)-1) + ")", args
}

func (t lifecycleAuditTx) CountHistory(ctx context.Context, through int64, cursor store.LifecycleAuditCursor) (count int64, err error) {
	marks, args := lifecycleAuditMarks(store.LifecycleAuditEventKinds(), []any{t.workspace, through, cursor.At, cursor.At, cursor.ID})
	err = t.tx.QueryRowContext(ctx, lifecycleAuditPrefixSQL+marks, args...).Scan(&count)
	return count, err
}

func lifecycleAuditPriorStatement(ws string, through int64, space core.LifecycleSpace, ids []string) (string, []any) {
	kinds, args := lifecycleAuditMarks(store.LifecycleAuditSpaceKinds(space), []any{ws, through})
	entities := lifecycleAuditPriorOrdersSQL
	if space == core.TaskLifecycle {
		entities = lifecycleAuditPriorTasksSQL
	}
	marks, args := lifecycleAuditMarks(padStrings(ids), args)
	return lifecycleAuditPriorSQL + kinds + entities + marks, args
}

func (t lifecycleAuditTx) CountPrior(ctx context.Context, through int64, space core.LifecycleSpace, ids []string) (int64, error) {
	for batch := range slices.Chunk(ids, queryBucketSizes[len(queryBucketSizes)-1]) {
		var count int64
		query, args := lifecycleAuditPriorStatement(t.workspace, through, space, batch)
		if err := t.tx.QueryRowContext(ctx, query, args...).Scan(&count); err != nil || count > 0 {
			return count, err
		}
	}
	return 0, nil
}

func (t lifecycleAuditTx) Recorded(ctx context.Context) (map[store.LifecycleCorrectionKey]bool, error) {
	return recordedLifecycleCorrectionsTx(ctx, t.tx, t.workspace)
}

// lifecycleAuditHistoryStatement returns the one ordered read of a page.
func lifecycleAuditHistoryStatement(ws string, events store.LifecycleAuditRange) (string, []any) {
	kinds := store.LifecycleAuditEventKinds()
	if events.Corrections {
		kinds = append(kinds, store.TaskHistoryCorrected)
	}
	marks, args := lifecycleAuditMarks(kinds, []any{ws, events.After, events.Through})
	query := lifecycleAuditHistorySQL + marks
	if events.Cursor.ID != 0 {
		query += lifecycleAuditBehindSQL
		args = append(args, events.Cursor.At, events.Cursor.At, events.Cursor.ID)
	}
	return query + lifecycleAuditOrderSQL, args
}

// History reads new events in the page's transaction. The full check reads on a
// connection of its own: it can stop in the middle of a long history, and
// closing a read delivers every row that is left first. Ending that connection
// does not. The page has written nothing yet and holds the workspace's
// corrections, so both connections read the same committed events.
func (t lifecycleAuditTx) History(ctx context.Context, events store.LifecycleAuditRange, pass func(core.Event) (bool, error)) error {
	query, args := lifecycleAuditHistoryStatement(t.workspace, events)
	more := true
	scan := func(rows lifecycleAuditRows) (_ bool, err error) {
		var event core.Event
		if err = rows.Scan(&event.ID, &event.TaskID, &event.JobID, &event.Kind, &event.Payload, &event.At); err != nil {
			return false, err
		}
		more, err = pass(event)
		return more, err
	}
	if events.After > 0 {
		return t.each(ctx, query, args, scan)
	}
	readCtx, stop := context.WithCancel(ctx)
	defer stop()
	rows, err := backendRows(readCtx, t.st.db, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	if err = scanLifecycleAuditRows(rows, scan); err != nil {
		stop()
		return err
	}
	if !more {
		stop()
		return nil
	}
	return rows.Close()
}

func (t lifecycleAuditTx) States(ctx context.Context, generation string, entities []store.LifecycleAuditEntity, all bool) ([]store.LifecycleAuditState, error) {
	var states []store.LifecycleAuditState
	read := func(query string, args ...any) error {
		return t.each(ctx, query, args, func(rows lifecycleAuditRows) (bool, error) {
			var state store.LifecycleAuditState
			var at int64
			err := rows.Scan(&state.Entity.Space, &state.Entity.ID, &state.State, &at, &state.Last.ID, &state.Checksum)
			state.Last.At = time.UnixMicro(at).UTC()
			states = append(states, state)
			return true, err
		})
	}
	if all {
		return states, read(lifecycleAuditStatesSQL, t.workspace, generation)
	}
	digests := map[core.LifecycleSpace][]string{}
	for _, entity := range entities {
		digests[entity.Space] = append(digests[entity.Space], lifecycleAuditEntityDigest(entity.ID))
	}
	for space, wanted := range digests {
		for batch := range slices.Chunk(wanted, queryBucketSizes[len(queryBucketSizes)-1]) {
			marks, args := lifecycleAuditMarks(padStrings(batch), []any{t.workspace, generation, string(space)})
			if err := read(lifecycleAuditTouchSQL+marks, args...); err != nil {
				return nil, err
			}
		}
	}
	return states, nil
}

func (t lifecycleAuditTx) Append(ctx context.Context, pending store.PendingLifecycleCorrection) (int64, error) {
	return appendLifecycleCorrectionTx(ctx, t.tx, t.workspace, pending)
}

// SaveStates writes the rows in a few fixed widths, so the server compiles few
// plans.
func (t lifecycleAuditTx) SaveStates(ctx context.Context, generation string, states []store.LifecycleAuditState) error {
	for i := len(queryBucketSizes) - 1; i >= 0; i-- {
		for width := queryBucketSizes[i]; len(states) >= width; states = states[width:] {
			args := make([]any, 0, 9*width)
			for _, state := range states[:width] {
				args = append(args, t.workspace, generation, string(state.Entity.Space), lifecycleAuditEntityDigest(state.Entity.ID), state.Entity.ID,
					state.State, state.Last.At.UnixMicro(), state.Last.ID, state.Checksum)
			}
			if _, err := t.tx.ExecContext(ctx, lifecycleAuditSaveSQL+"(?,?,?,?,?,?,?,?,?)"+strings.Repeat(",(?,?,?,?,?,?,?,?,?)", width-1)+lifecycleAuditUpsertSQL, args...); err != nil {
				return err
			}
		}
	}
	return nil
}

func (t lifecycleAuditTx) SaveMark(ctx context.Context, mark store.LifecycleAuditMark) error {
	_, err := t.tx.ExecContext(ctx, lifecycleAuditSaveMarkSQL, t.workspace, mark.Progress, mark.Checksum)
	return err
}
