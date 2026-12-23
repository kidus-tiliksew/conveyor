package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
)

// implementerUploadRows is the staging of one claim attempt inside tx, which
// holds the task-operation lock and the order row lock (component-artifacts).
type implementerUploadRows struct {
	s           *Store
	ctx         context.Context
	tx          pgx.Tx
	taskID      string
	workOrderID string
	attemptID   string
	expiresAt   time.Time
}

func (r *implementerUploadRows) LoadManifest() (store.ImplementerUploadManifest, error) {
	var manifest store.ImplementerUploadManifest
	var header []byte
	err := r.tx.QueryRow(r.ctx, `SELECT header FROM implementer_uploads WHERE workspace_id=$1 AND work_order_id=$2 AND attempt_id=$3 AND upload_id='' AND chunk_index=-1 FOR UPDATE`, workspace(r.ctx), r.workOrderID, r.attemptID).Scan(&header)
	if errors.Is(err, pgx.ErrNoRows) {
		return manifest, nil
	}
	if err != nil {
		return manifest, err
	}
	if err = json.Unmarshal(header, &manifest); err != nil {
		return manifest, fmt.Errorf("read implementer upload manifest: %w", err)
	}
	return manifest, nil
}

func (r *implementerUploadRows) StoreManifest(manifest store.ImplementerUploadManifest, expiresAt time.Time) error {
	header, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	_, err = r.tx.Exec(r.ctx, `INSERT INTO implementer_uploads (workspace_id,task_id,work_order_id,attempt_id,upload_id,chunk_index,revision,header,expires_at) VALUES ($1,$2,$3,$4,'',-1,$5,$6,$7)
ON CONFLICT (workspace_id,work_order_id,attempt_id,upload_id,chunk_index) DO UPDATE SET revision=EXCLUDED.revision,header=EXCLUDED.header,expires_at=EXCLUDED.expires_at`,
		workspace(r.ctx), r.taskID, r.workOrderID, r.attemptID, manifest.Revision, header, expiresAt)
	if err != nil {
		return err
	}
	raiseTx(r.tx, store.ImplementerUploadDeadline(workspace(r.ctx), expiresAt))
	return nil
}

func (r *implementerUploadRows) StoreChunk(uploadID string, index int, content []byte) error {
	_, err := r.tx.Exec(r.ctx, `INSERT INTO implementer_uploads (workspace_id,task_id,work_order_id,attempt_id,upload_id,chunk_index,revision,content,expires_at) VALUES ($1,$2,$3,$4,$5,$6,0,$7,$8)`,
		workspace(r.ctx), r.taskID, r.workOrderID, r.attemptID, uploadID, index, content, r.expiresAt)
	return err
}

func (r *implementerUploadRows) LoadContent(upload store.ImplementerUpload) ([]byte, error) {
	rows, err := r.tx.Query(r.ctx, `SELECT chunk_index,content FROM implementer_uploads WHERE workspace_id=$1 AND work_order_id=$2 AND attempt_id=$3 AND upload_id=$4 AND chunk_index>=0 ORDER BY chunk_index`, workspace(r.ctx), r.workOrderID, r.attemptID, upload.UploadID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	content, next := make([]byte, 0, upload.ReceivedBytes), 0
	for rows.Next() {
		var index int
		var chunk []byte
		if err = rows.Scan(&index, &chunk); err != nil {
			return nil, err
		}
		if index != next {
			return nil, fmt.Errorf("staged evidence chunk %d is missing", next)
		}
		content, next = append(content, chunk...), next+1
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if next != len(upload.Chunks) {
		return nil, fmt.Errorf("staged evidence holds %d chunks, want %d", next, len(upload.Chunks))
	}
	return content, nil
}

func (r *implementerUploadRows) DropChunks(uploadID string) error {
	_, err := r.tx.Exec(r.ctx, `DELETE FROM implementer_uploads WHERE workspace_id=$1 AND work_order_id=$2 AND attempt_id=$3 AND upload_id=$4 AND chunk_index>=0`, workspace(r.ctx), r.workOrderID, r.attemptID, uploadID)
	return err
}

func (r *implementerUploadRows) StoreArtifact(artifact core.Artifact, content []byte) (core.Artifact, error) {
	return r.s.createArtifactTx(r.ctx, r.tx, artifact, content)
}

// ConfirmArtifact has nothing to wait for: a committed link is visible.
func (r *implementerUploadRows) ConfirmArtifact(core.Artifact) error { return nil }

// lockedUploadOrderTx takes the task-operation lock and then the order row
// lock, in the order every work-order command uses.
func lockedUploadOrderTx(ctx context.Context, tx pgx.Tx, taskID, workOrderID string) (core.WorkOrder, error) {
	if err := lockTaskOperationTx(ctx, tx, workspace(ctx), taskID); err != nil {
		return core.WorkOrder{}, err
	}
	order, err := scanWorkOrder(tx.QueryRow(ctx, "SELECT "+activityWorkOrderColumns+" FROM work_orders WHERE workspace_id=$1 AND id=$2 FOR UPDATE", workspace(ctx), workOrderID))
	return order, notFound(err, "work order %s", workOrderID)
}

// WriteImplementerEvidence applies one chunk or one finalize of an
// implementer's evidence upload in one transaction.
func (s *Store) WriteImplementerEvidence(ctx context.Context, request store.ImplementerEvidenceRequest) (store.ImplementerEvidenceResult, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "WriteImplementerEvidence")
	if _, err := store.RequireActor(ctx); err != nil {
		return store.ImplementerEvidenceResult{}, err
	}
	var result store.ImplementerEvidenceResult
	err := s.inTx(ctx, func(tx pgx.Tx, _ *db.Queries) error {
		order, err := lockedUploadOrderTx(ctx, tx, request.TaskID, request.WorkOrderID)
		if err != nil {
			return err
		}
		rows := &implementerUploadRows{s: s, ctx: ctx, tx: tx, taskID: order.TaskID, workOrderID: order.ID, attemptID: request.AttemptID, expiresAt: order.LeaseExpiresAt}
		result, err = store.ApplyImplementerEvidence(ctx, request, order, rows)
		return err
	})
	if err != nil {
		return store.ImplementerEvidenceResult{}, err
	}
	return result, nil
}

// ExpireImplementerUploads deletes the staging of ended claim attempts, and
// moves the expiry of a renewed claim's staging. Each attempt is judged again
// on its order row under the locks an upload takes.
func (s *Store) ExpireImplementerUploads(ctx context.Context, limit int) (int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ExpireImplementerUploads")
	ws, err := store.AuthorizeImplementerUploadExpiry(ctx)
	if err != nil {
		return 0, err
	}
	var attempts []store.ImplementerUploadAttempt
	err = s.inTx(ctx, func(tx pgx.Tx, _ *db.Queries) error {
		rows, err := tx.Query(ctx, `SELECT u.task_id,u.work_order_id,u.attempt_id FROM implementer_uploads u
LEFT JOIN work_orders w ON w.workspace_id=u.workspace_id AND w.id=u.work_order_id
WHERE u.workspace_id=$1 AND u.chunk_index=-1 AND (u.expires_at<=$2 OR w.id IS NULL OR w.state<>'claimed' OR w.attempt_id IS DISTINCT FROM u.attempt_id)
ORDER BY u.expires_at,u.work_order_id,u.attempt_id LIMIT $3`, ws, store.ImplementerEvidenceNow(ctx), store.ImplementerUploadExpiryLimitOrDefault(limit))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var attempt store.ImplementerUploadAttempt
			if err = rows.Scan(&attempt.TaskID, &attempt.WorkOrderID, &attempt.AttemptID); err != nil {
				return err
			}
			attempts = append(attempts, attempt)
		}
		return rows.Err()
	})
	if err != nil {
		return 0, err
	}
	return store.ExpireImplementerUploadAttempts(ctx, attempts, func(attempt store.ImplementerUploadAttempt) error {
		return s.inTx(ctx, func(tx pgx.Tx, _ *db.Queries) error {
			order, err := lockedUploadOrderTx(ctx, tx, attempt.TaskID, attempt.WorkOrderID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			expiresAt, live := store.ImplementerUploadLive(order, attempt.AttemptID, store.ImplementerEvidenceNow(ctx))
			if !live {
				_, err = tx.Exec(ctx, `DELETE FROM implementer_uploads WHERE workspace_id=$1 AND work_order_id=$2 AND attempt_id=$3`, ws, attempt.WorkOrderID, attempt.AttemptID)
				return err
			}
			if _, err = tx.Exec(ctx, `UPDATE implementer_uploads SET expires_at=$4 WHERE workspace_id=$1 AND work_order_id=$2 AND attempt_id=$3 AND chunk_index=-1`, ws, attempt.WorkOrderID, attempt.AttemptID, expiresAt); err != nil {
				return err
			}
			raiseTx(tx, store.ImplementerUploadDeadline(ws, expiresAt))
			return nil
		})
	})
}
