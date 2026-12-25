package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

// lifecycleAuditRowsPerWrite bounds one upsert of the judged states.
const lifecycleAuditRowsPerWrite = 5000

// lifecycleAuditFetch is how many events one fetch of the full check's cursor
// returns. A part that stops early reads no more than the rest of one fetch.
const lifecycleAuditFetch = 10000

// The statements of a start-up check's page. The unique (workspace_id, id)
// index bounds the reads of new events, and the workspace timeline index gives
// the full check its order without a sort.
const (
	lifecycleAuditMarkSQL     = `SELECT progress,checksum FROM lifecycle_audit_heads WHERE workspace_id=$1`
	lifecycleAuditCountersSQL = `SELECT event_count,event_max_id FROM workspace_activity_revisions WHERE workspace_id=$1`
	// An ordinary commit takes this row last, so the page does too.
	lifecycleAuditLockCountersSQL = lifecycleAuditCountersSQL + ` FOR UPDATE`
	lifecycleAuditMaxIDSQL        = `SELECT COALESCE(max(id),0) FROM events WHERE workspace_id=$1`
	lifecycleAuditKeysSQL         = `SELECT id,COALESCE(task_id,''),COALESCE(job_id,''),kind FROM events WHERE workspace_id=$1 AND id>$2 AND id<=$3`
	lifecycleAuditPrefixSQL       = `SELECT count(*) FROM events WHERE workspace_id=$1 AND task_id IS NOT NULL AND kind=ANY($2) AND id<=$3 AND (at,id)<=($4,$5)`
	// An exact count, not an existence test: a planner that expects an early
	// match walks the whole workspace when there is none. The indexes on task_id
	// and job_id reach only the events of the named entities.
	lifecycleAuditPriorTasksSQL  = `SELECT count(*) FROM events WHERE workspace_id=$1 AND id<=$2 AND kind=ANY($3) AND task_id=ANY($4)`
	lifecycleAuditPriorOrdersSQL = `SELECT count(*) FROM events WHERE workspace_id=$1 AND id<=$2 AND kind=ANY($3) AND task_id IS NOT NULL AND job_id=ANY($4)`
	lifecycleAuditHistorySQL     = `SELECT id,task_id,COALESCE(job_id,''),kind,payload_json,at FROM events
WHERE workspace_id=$1 AND task_id IS NOT NULL AND kind=ANY($2) AND id>$3 AND id<=$4`
	lifecycleAuditBehindSQL = ` AND (at,id)>($5,$6)`
	lifecycleAuditOrderSQL  = ` ORDER BY at,id`
	// The full check reads all of its rows, so the cursor takes the plan that
	// is best for all of them and not for the first ones.
	lifecycleAuditPlanSQL    = `SET LOCAL cursor_tuple_fraction=1`
	lifecycleAuditDeclareSQL = `DECLARE lifecycle_audit NO SCROLL CURSOR FOR `
	lifecycleAuditCloseSQL   = `CLOSE lifecycle_audit`
	lifecycleAuditStatesSQL  = `SELECT space,entity,state,last_at,last_id,checksum FROM lifecycle_audit_states WHERE workspace_id=$1 AND generation=$2`
	lifecycleAuditTouchSQL   = lifecycleAuditStatesSQL + ` AND space=$3 AND entity_digest=ANY($4)`
	lifecycleAuditSaveSQL    = `INSERT INTO lifecycle_audit_states (workspace_id,generation,space,entity_digest,entity,state,last_at,last_id,checksum)
SELECT $1,$2,r.* FROM unnest($3::text[],$4::text[],$5::text[],$6::text[],$7::bigint[],$8::bigint[],$9::text[]) AS r
ON CONFLICT (workspace_id,space,entity_digest) DO UPDATE SET entity=EXCLUDED.entity,generation=EXCLUDED.generation,state=EXCLUDED.state,
	last_at=EXCLUDED.last_at,last_id=EXCLUDED.last_id,checksum=EXCLUDED.checksum`
	lifecycleAuditSaveMarkSQL = `INSERT INTO lifecycle_audit_heads (workspace_id,progress,checksum) VALUES ($1,$2,$3)
ON CONFLICT (workspace_id) DO UPDATE SET progress=EXCLUDED.progress,checksum=EXCLUDED.checksum`
)

// lifecycleAuditTx runs a page's statements in its transaction. A commit makes
// an event and its counter visible together, and each READ COMMITTED statement
// sees at least what the one before it saw, so every event that a counter read
// counted is visible to the reads that follow.
type lifecycleAuditTx struct {
	tx        pgx.Tx
	q         *db.Queries
	workspace string
}

func lifecycleAuditEntityDigest(entity string) string {
	sum := sha256.Sum256([]byte(entity))
	return hex.EncodeToString(sum[:])
}

func (t lifecycleAuditTx) Mark(ctx context.Context) (mark store.LifecycleAuditMark, err error) {
	err = t.tx.QueryRow(ctx, lifecycleAuditMarkSQL, t.workspace).Scan(&mark.Progress, &mark.Checksum)
	if errors.Is(err, pgx.ErrNoRows) {
		return mark, nil
	}
	return mark, err
}

func (t lifecycleAuditTx) Counters(ctx context.Context) (store.LifecycleAuditCounters, error) {
	return t.counters(ctx, lifecycleAuditCountersSQL)
}

func (t lifecycleAuditTx) LockCounters(ctx context.Context) (store.LifecycleAuditCounters, error) {
	return t.counters(ctx, lifecycleAuditLockCountersSQL)
}

func (t lifecycleAuditTx) counters(ctx context.Context, query string) (store.LifecycleAuditCounters, error) {
	var count, highest int64
	err := t.tx.QueryRow(ctx, query, t.workspace).Scan(&count, &highest)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.LifecycleAuditCounters{}, nil
	}
	return store.CountedLifecycleEvents(count, highest), err
}

// AwaitVisible has nothing to wait for: this store counts no positions, because
// a counter never shows before its events.
func (lifecycleAuditTx) AwaitVisible(context.Context, int64, int64) error { return nil }

// AwaitCommits has nothing to wait for either: a commit shows all of its events
// at once.
func (lifecycleAuditTx) AwaitCommits(context.Context, int64) error { return nil }

func (t lifecycleAuditTx) MaxEventID(ctx context.Context) (id int64, err error) {
	err = t.tx.QueryRow(ctx, lifecycleAuditMaxIDSQL, t.workspace).Scan(&id)
	return id, err
}

func (t lifecycleAuditTx) Keys(ctx context.Context, after, through int64, each func(store.LifecycleAuditKey)) error {
	rows, err := t.tx.Query(ctx, lifecycleAuditKeysSQL, t.workspace, after, through)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key store.LifecycleAuditKey
		if err := rows.Scan(&key.ID, &key.TaskID, &key.JobID, &key.Kind); err != nil {
			return err
		}
		each(key)
	}
	return rows.Err()
}

func (t lifecycleAuditTx) CountHistory(ctx context.Context, through int64, cursor store.LifecycleAuditCursor) (count int64, err error) {
	err = t.tx.QueryRow(ctx, lifecycleAuditPrefixSQL, t.workspace, store.LifecycleAuditEventKinds(), through, cursor.At, cursor.ID).Scan(&count)
	return count, err
}

func (t lifecycleAuditTx) CountPrior(ctx context.Context, through int64, space core.LifecycleSpace, ids []string) (count int64, err error) {
	query := lifecycleAuditPriorOrdersSQL
	if space == core.TaskLifecycle {
		query = lifecycleAuditPriorTasksSQL
	}
	err = t.tx.QueryRow(ctx, query, t.workspace, through, store.LifecycleAuditSpaceKinds(space), ids).Scan(&count)
	return count, err
}

func (t lifecycleAuditTx) Recorded(ctx context.Context) (map[store.LifecycleCorrectionKey]bool, error) {
	return recordedLifecycleCorrectionsTx(ctx, t.tx, t.workspace)
}

// lifecycleAuditHistoryStatement returns the one ordered read of a page.
func lifecycleAuditHistoryStatement(workspaceID string, events store.LifecycleAuditRange) (string, []any) {
	kinds := store.LifecycleAuditEventKinds()
	if events.Corrections {
		kinds = append(kinds, store.TaskHistoryCorrected)
	}
	query, args := lifecycleAuditHistorySQL, []any{workspaceID, kinds, events.After, events.Through}
	if events.Cursor.ID != 0 {
		query += lifecycleAuditBehindSQL
		args = append(args, events.Cursor.At, events.Cursor.ID)
	}
	return query + lifecycleAuditOrderSQL, args
}

// History reads new events with one query. The full check reads through a
// cursor instead: it can stop in the middle of a long history and still has to
// write on this connection, and a query would first deliver every row that is
// left.
func (t lifecycleAuditTx) History(ctx context.Context, events store.LifecycleAuditRange, each func(core.Event) (bool, error)) error {
	query, args := lifecycleAuditHistoryStatement(t.workspace, events)
	if events.After > 0 {
		_, _, err := t.events(ctx, each, query, args...)
		return err
	}
	if _, err := t.tx.Exec(ctx, lifecycleAuditPlanSQL); err != nil {
		return err
	}
	if _, err := t.tx.Exec(ctx, lifecycleAuditDeclareSQL+query, args...); err != nil {
		return err
	}
	for {
		read, more, err := t.events(ctx, each, fmt.Sprintf(`FETCH FORWARD %d FROM lifecycle_audit`, lifecycleAuditFetch))
		if err != nil {
			return err
		}
		if !more || read < lifecycleAuditFetch {
			_, err = t.tx.Exec(ctx, lifecycleAuditCloseSQL)
			return err
		}
	}
}

// events passes the rows of one read, and returns how many it passed and
// whether the receiver wants more.
func (t lifecycleAuditTx) events(ctx context.Context, each func(core.Event) (bool, error), query string, args ...any) (int, bool, error) {
	rows, err := t.tx.Query(ctx, query, args...)
	if err != nil {
		return 0, false, err
	}
	defer rows.Close()
	read := 0
	for rows.Next() {
		var event core.Event
		if err := rows.Scan(&event.ID, &event.TaskID, &event.JobID, &event.Kind, &event.Payload, &event.At); err != nil {
			return read, false, err
		}
		read++
		if more, err := each(event); err != nil || !more {
			return read, false, err
		}
	}
	return read, true, rows.Err()
}

func (t lifecycleAuditTx) States(ctx context.Context, generation string, entities []store.LifecycleAuditEntity, all bool) ([]store.LifecycleAuditState, error) {
	var states []store.LifecycleAuditState
	if all {
		return t.states(ctx, states, lifecycleAuditStatesSQL, t.workspace, generation)
	}
	digests := map[core.LifecycleSpace][]string{}
	for _, entity := range entities {
		digests[entity.Space] = append(digests[entity.Space], lifecycleAuditEntityDigest(entity.ID))
	}
	for space, wanted := range digests {
		var err error
		if states, err = t.states(ctx, states, lifecycleAuditTouchSQL, t.workspace, generation, string(space), wanted); err != nil {
			return nil, err
		}
	}
	return states, nil
}

func (t lifecycleAuditTx) states(ctx context.Context, states []store.LifecycleAuditState, query string, args ...any) ([]store.LifecycleAuditState, error) {
	rows, err := t.tx.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var state store.LifecycleAuditState
		var at int64
		if err := rows.Scan(&state.Entity.Space, &state.Entity.ID, &state.State, &at, &state.Last.ID, &state.Checksum); err != nil {
			return nil, err
		}
		state.Last.At = time.UnixMicro(at).UTC()
		states = append(states, state)
	}
	return states, rows.Err()
}

func (t lifecycleAuditTx) Append(ctx context.Context, pending store.PendingLifecycleCorrection) (int64, error) {
	return insertEventWithID(ctx, t.q, pending.Event())
}

func (t lifecycleAuditTx) SaveStates(ctx context.Context, generation string, states []store.LifecycleAuditState) error {
	for len(states) > 0 {
		batch := states[:min(len(states), lifecycleAuditRowsPerWrite)]
		states = states[len(batch):]
		var spaces, digests, entities, values, sums []string
		var ats, ids []int64
		for _, state := range batch {
			spaces, entities = append(spaces, string(state.Entity.Space)), append(entities, state.Entity.ID)
			digests, values = append(digests, lifecycleAuditEntityDigest(state.Entity.ID)), append(values, state.State)
			ats, ids, sums = append(ats, state.Last.At.UnixMicro()), append(ids, state.Last.ID), append(sums, state.Checksum)
		}
		if _, err := t.tx.Exec(ctx, lifecycleAuditSaveSQL, t.workspace, generation, spaces, digests, entities, values, ats, ids, sums); err != nil {
			return err
		}
	}
	return nil
}

func (t lifecycleAuditTx) SaveMark(ctx context.Context, mark store.LifecycleAuditMark) error {
	_, err := t.tx.Exec(ctx, lifecycleAuditSaveMarkSQL, t.workspace, mark.Progress, mark.Checksum)
	return err
}
