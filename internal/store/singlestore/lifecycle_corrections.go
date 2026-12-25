package singlestore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

// lifecycleCorrectionClaimKey names the claim row of one correction. The
// digest covers the length-delimited event ID and reason, so two different
// pairs never share a key.
func lifecycleCorrectionClaimKey(workspaceID string, key store.LifecycleCorrectionKey) string {
	id := strconv.FormatInt(key.EventID, 10)
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d:%s%d:%s", len(id), id, len(key.Reason), key.Reason)))
	return "lifecycle-correction:" + workspaceID + ":" + hex.EncodeToString(sum[:])
}

// RecordLifecycleHistoryCorrections implements store.Backend. The workspace
// row lock serializes the runs of one workspace, but a commit that spans
// partitions can release it before its events are visible. Each correction
// therefore also has a claim row that names its event, and a run that finds
// one waits for exactly that event before it decides. The start-up check asks
// for one page and resumes from its mark. Every other call judges the whole
// history.
func (s *Store) RecordLifecycleHistoryCorrections(ctx context.Context) (int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordLifecycleHistoryCorrections")
	ws, err := store.LifecycleCorrectionScope(ctx)
	if err != nil {
		return 0, err
	}
	written := 0
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		var locked string
		if err := tx.QueryRowContext(ctx, `SELECT id FROM workspaces WHERE id=? FOR UPDATE`, ws).Scan(&locked); err != nil {
			return notFound(err, "workspace %s", ws)
		}
		if page := store.LifecycleAuditPageFrom(ctx); page != nil {
			var err error
			written, err = store.RunLifecycleAuditPage(ctx, ws, page, lifecycleAuditTx{db: s.db, tx: tx, workspace: ws})
			return err
		}
		recorded, err := recordedLifecycleCorrectionsTx(ctx, tx, ws)
		if err != nil {
			return err
		}
		violations, err := auditLifecycleWorkspaceTx(ctx, tx, ws)
		if err != nil {
			return err
		}
		for _, pending := range store.PendingLifecycleCorrections(violations, recorded) {
			id, err := appendLifecycleCorrectionTx(ctx, tx, ws, pending)
			if err != nil {
				return err
			}
			if id != 0 {
				written++
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return written, nil
}

// appendLifecycleCorrectionTx appends one correction unless its claim row
// names an event that already holds it. It returns the new event's ID, or zero.
func appendLifecycleCorrectionTx(ctx context.Context, tx *sql.Tx, ws string, pending store.PendingLifecycleCorrection) (int64, error) {
	claim := lifecycleCorrectionClaimKey(ws, pending.Correction.Key())
	record, found, err := awaitClaimedRecord(ctx, tx, claim, ws, pending.TaskID)
	if err != nil {
		return 0, err
	}
	if found {
		var payload []byte
		if err := tx.QueryRowContext(ctx, `SELECT payload_json FROM events_columnstore WHERE workspace_id=? AND event_shard_key=? AND id=? AND kind=?`,
			ws, record.Shard, record.ID, store.TaskHistoryCorrected).Scan(&payload); err != nil {
			return 0, notFound(err, "claimed lifecycle history correction %d", record.ID)
		}
		key, err := store.DecodeLifecycleCorrectionKey(payload)
		if err != nil {
			return 0, err
		}
		if key != pending.Correction.Key() {
			return 0, fmt.Errorf("claimed lifecycle history correction %d records another violation", record.ID)
		}
		return 0, nil
	}
	id, err := insertEventWithID(ctx, tx, pending.Event())
	if err != nil {
		return 0, err
	}
	return id, recordClaimedRecord(ctx, tx, claim, claimedRecord{Table: claimedEventsTable, ID: id, Shard: eventShardKey(pending.TaskID)})
}

func recordedLifecycleCorrectionsTx(ctx context.Context, tx *sql.Tx, ws string) (map[store.LifecycleCorrectionKey]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT payload_json FROM events_columnstore WHERE workspace_id=? AND task_id IS NOT NULL AND kind=?`, ws, store.TaskHistoryCorrected)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	recorded := map[store.LifecycleCorrectionKey]bool{}
	for rows.Next() {
		var payload []byte
		if err := rows.Scan(&payload); err != nil {
			return nil, err
		}
		key, err := store.DecodeLifecycleCorrectionKey(payload)
		if err != nil {
			return nil, err
		}
		recorded[key] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return recorded, rows.Close()
}

// auditLifecycleWorkspaceTx folds the workspace's audited events from one
// cursor, so its payloads never sit in memory together. The cursor closes
// before the caller writes on the same connection.
func auditLifecycleWorkspaceTx(ctx context.Context, tx *sql.Tx, ws string) ([]store.LifecycleAuditViolation, error) {
	kinds := store.LifecycleAuditEventKinds()
	args := []any{ws}
	for _, kind := range kinds {
		args = append(args, kind)
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,task_id,COALESCE(job_id,''),kind,payload_json,at FROM events_columnstore
WHERE workspace_id=? AND task_id IS NOT NULL AND kind IN (?`+strings.Repeat(",?", len(kinds)-1)+`) ORDER BY at,id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	fold := store.NewLifecycleAuditFold()
	for rows.Next() {
		var event core.Event
		if err := rows.Scan(&event.ID, &event.TaskID, &event.JobID, &event.Kind, &event.Payload, &event.At); err != nil {
			return nil, err
		}
		fold.Observe(event)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return fold.Violations(), rows.Close()
}
