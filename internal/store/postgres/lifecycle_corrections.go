package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

// RecordLifecycleHistoryCorrections implements store.Backend. The workspace
// lock comes first and each read after it is a new READ COMMITTED statement,
// so a run that waited sees every correction the earlier run committed. The
// start-up check asks for one page and resumes from its mark. Every other call
// judges the whole history.
func (s *Store) RecordLifecycleHistoryCorrections(ctx context.Context) (int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "RecordLifecycleHistoryCorrections")
	workspaceID, err := store.LifecycleCorrectionScope(ctx)
	if err != nil {
		return 0, err
	}
	written := 0
	err = s.inTx(ctx, func(tx pgx.Tx, q *db.Queries) error {
		if err := lockLifecycleCorrections(ctx, tx, workspaceID); err != nil {
			return err
		}
		if page := store.LifecycleAuditPageFrom(ctx); page != nil {
			var err error
			written, err = store.RunLifecycleAuditPage(ctx, workspaceID, page, lifecycleAuditTx{tx: tx, q: q, workspace: workspaceID})
			return err
		}
		recorded, err := recordedLifecycleCorrectionsTx(ctx, tx, workspaceID)
		if err != nil {
			return err
		}
		violations, err := auditLifecycleWorkspaceTx(ctx, tx, workspaceID)
		if err != nil {
			return err
		}
		for _, pending := range store.PendingLifecycleCorrections(violations, recorded) {
			if err := insertEvent(ctx, q, pending.Event()); err != nil {
				return err
			}
			written++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return written, nil
}

// lockLifecycleCorrections serializes every correction writer of one
// workspace until the transaction ends.
func lockLifecycleCorrections(ctx context.Context, tx pgx.Tx, workspaceID string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('conveyor:lifecycle-corrections:' || $1, 0))`, workspaceID)
	return err
}

func recordedLifecycleCorrectionsTx(ctx context.Context, tx pgx.Tx, workspaceID string) (map[store.LifecycleCorrectionKey]bool, error) {
	rows, err := tx.Query(ctx, `SELECT payload_json FROM events WHERE workspace_id=$1 AND task_id IS NOT NULL AND kind=$2`, workspaceID, store.TaskHistoryCorrected)
	if err != nil {
		return nil, err
	}
	return scanLifecycleCorrectionKeys(rows)
}

func scanLifecycleCorrectionKeys(rows pgx.Rows) (map[store.LifecycleCorrectionKey]bool, error) {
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
	return recorded, nil
}

// auditLifecycleWorkspaceTx folds the workspace's audited events from one
// cursor, so its payloads never sit in memory together.
func auditLifecycleWorkspaceTx(ctx context.Context, tx pgx.Tx, workspaceID string) ([]store.LifecycleAuditViolation, error) {
	rows, err := tx.Query(ctx, `SELECT id,task_id,COALESCE(job_id,''),kind,payload_json,at FROM events
WHERE workspace_id=$1 AND task_id IS NOT NULL AND kind=ANY($2) ORDER BY at,id`, workspaceID, store.LifecycleAuditEventKinds())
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
	return fold.Violations(), nil
}
