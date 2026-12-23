package singlestore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

// implementerUploadRows is the staging of one claim attempt inside tx, which
// holds the task lock and the order row lock (component-artifacts). A commit
// that spans partitions can release a lock before its rows are visible, so the
// attempt's claim row names the last committed manifest revision, and a reader
// waits for that revision and for the chunks it names (component-persistence).
type implementerUploadRows struct {
	ctx         context.Context
	tx          *sql.Tx
	workspace   string
	taskID      string
	workOrderID string
	attemptID   string
	expiresAt   time.Time
	stored      bool
}

func (r *implementerUploadRows) claim() string {
	return "implementer-upload:" + r.workspace + ":" + r.workOrderID + ":" + r.attemptID
}

func (r *implementerUploadRows) LoadManifest() (store.ImplementerUploadManifest, error) {
	holder, err := claimKey(r.ctx, r.tx, r.claim())
	if err != nil {
		return store.ImplementerUploadManifest{}, err
	}
	marked := int64(0)
	if holder != "" {
		if marked, err = strconv.ParseInt(holder, 10, 64); err != nil {
			return store.ImplementerUploadManifest{}, fmt.Errorf("claim holder %q names no upload revision", holder)
		}
	}
	var manifest store.ImplementerUploadManifest
	read := func() (bool, error) {
		var header []byte
		err := r.tx.QueryRowContext(r.ctx, `SELECT header FROM implementer_uploads WHERE workspace_id=? AND work_order_id=? AND attempt_id=? AND upload_id='' AND chunk_index=-1`, r.workspace, r.workOrderID, r.attemptID).Scan(&header)
		if errors.Is(err, sql.ErrNoRows) {
			return marked == 0, nil
		}
		if err != nil {
			return false, err
		}
		manifest = store.ImplementerUploadManifest{}
		if err = json.Unmarshal(header, &manifest); err != nil {
			return false, fmt.Errorf("read implementer upload manifest: %w", err)
		}
		r.stored = true
		return manifest.Revision >= marked, nil
	}
	visible, err := awaitClaimedVisibility(r.ctx, read)
	if err != nil {
		return store.ImplementerUploadManifest{}, err
	}
	if !visible {
		return store.ImplementerUploadManifest{}, fmt.Errorf("%w: implementer upload revision %d is not visible", store.ErrRetryable, marked)
	}
	return manifest, nil
}

func (r *implementerUploadRows) StoreManifest(manifest store.ImplementerUploadManifest, expiresAt time.Time) error {
	header, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	if r.stored {
		_, err = r.tx.ExecContext(r.ctx, `UPDATE implementer_uploads SET revision=?,header=?,expires_at=? WHERE workspace_id=? AND work_order_id=? AND attempt_id=? AND upload_id='' AND chunk_index=-1`,
			manifest.Revision, string(header), expiresAt.UTC(), r.workspace, r.workOrderID, r.attemptID)
	} else {
		_, err = r.tx.ExecContext(r.ctx, `INSERT INTO implementer_uploads(workspace_id,task_id,work_order_id,attempt_id,upload_id,chunk_index,revision,header,content,expires_at) VALUES(?,?,?,?,'',-1,?,?,'',?)`,
			r.workspace, r.taskID, r.workOrderID, r.attemptID, manifest.Revision, string(header), expiresAt.UTC())
	}
	if err != nil {
		return err
	}
	if err = setClaim(r.ctx, r.tx, r.claim(), strconv.FormatInt(manifest.Revision, 10)); err != nil {
		return err
	}
	raiseTx(r.tx, store.ImplementerUploadDeadline(r.workspace, expiresAt))
	return nil
}

func (r *implementerUploadRows) StoreChunk(uploadID string, index int, content []byte) error {
	_, err := r.tx.ExecContext(r.ctx, `INSERT INTO implementer_uploads(workspace_id,task_id,work_order_id,attempt_id,upload_id,chunk_index,revision,header,content,expires_at) VALUES(?,?,?,?,?,?,0,'',?,?)`,
		r.workspace, r.taskID, r.workOrderID, r.attemptID, uploadID, index, content, r.expiresAt.UTC())
	return err
}

// awaitChunks waits until every chunk that upload names is visible.
func (r *implementerUploadRows) awaitChunks(upload store.ImplementerUpload) error {
	visible, err := awaitClaimedVisibility(r.ctx, func() (bool, error) {
		var chunks int
		err := r.tx.QueryRowContext(r.ctx, `SELECT COUNT(*) FROM implementer_uploads WHERE workspace_id=? AND work_order_id=? AND attempt_id=? AND upload_id=? AND chunk_index>=0`, r.workspace, r.workOrderID, r.attemptID, upload.UploadID).Scan(&chunks)
		return chunks >= len(upload.Chunks), err
	})
	if err != nil {
		return err
	}
	if !visible {
		return fmt.Errorf("%w: implementer upload chunks are not visible", store.ErrRetryable)
	}
	return nil
}

func (r *implementerUploadRows) LoadContent(upload store.ImplementerUpload) ([]byte, error) {
	if err := r.awaitChunks(upload); err != nil {
		return nil, err
	}
	rows, err := r.tx.QueryContext(r.ctx, `SELECT chunk_index,content FROM implementer_uploads WHERE workspace_id=? AND work_order_id=? AND attempt_id=? AND upload_id=? AND chunk_index>=0 ORDER BY chunk_index`, r.workspace, r.workOrderID, r.attemptID, upload.UploadID)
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
	_, err := r.tx.ExecContext(r.ctx, `DELETE FROM implementer_uploads WHERE workspace_id=? AND work_order_id=? AND attempt_id=? AND upload_id=? AND chunk_index>=0`, r.workspace, r.workOrderID, r.attemptID, uploadID)
	return err
}

func (r *implementerUploadRows) StoreArtifact(artifact core.Artifact, content []byte) (core.Artifact, error) {
	artifact, err := prepareArtifact(r.ctx, artifact, content)
	if err != nil {
		return core.Artifact{}, err
	}
	if err = insertArtifactTx(r.ctx, r.tx, artifact, content); err != nil {
		return core.Artifact{}, err
	}
	err = r.tx.QueryRowContext(r.ctx, `SELECT name,content_type,size_bytes,created_at FROM artifacts WHERE workspace_id=? AND id=?`, artifact.Workspace, artifact.ID).Scan(&artifact.Name, &artifact.ContentType, &artifact.SizeBytes, &artifact.CreatedAt)
	return artifact, err
}

// ConfirmArtifact waits until the link that a finished upload committed is
// visible, so a repeated finalize never names a file its caller cannot read.
func (r *implementerUploadRows) ConfirmArtifact(artifact core.Artifact) error {
	return awaitEvidenceLink(r.ctx, r.tx, artifact)
}

// WriteImplementerEvidence applies one chunk or one finalize of an
// implementer's evidence upload in one transaction.
func (s *Store) WriteImplementerEvidence(ctx context.Context, request store.ImplementerEvidenceRequest) (store.ImplementerEvidenceResult, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "WriteImplementerEvidence")
	if _, err := store.RequireActor(ctx); err != nil {
		return store.ImplementerEvidenceResult{}, err
	}
	var result store.ImplementerEvidenceResult
	err := s.taskTx(ctx, request.TaskID, func(tx *sql.Tx) error {
		order, err := lockedOrderRow(ctx, tx, request.WorkOrderID)
		if err != nil {
			return err
		}
		rows := &implementerUploadRows{ctx: ctx, tx: tx, workspace: documentWorkspace(ctx), taskID: order.TaskID, workOrderID: order.ID, attemptID: request.AttemptID, expiresAt: order.LeaseExpiresAt}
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
// on its order row under the locks an upload takes, after the attempt's last
// committed rows are visible, so no row outlives its manifest.
func (s *Store) ExpireImplementerUploads(ctx context.Context, limit int) (int, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ExpireImplementerUploads")
	ws, err := store.AuthorizeImplementerUploadExpiry(ctx)
	if err != nil {
		return 0, err
	}
	attempts, err := s.dueImplementerUploads(ctx, ws, limit)
	if err != nil {
		return 0, err
	}
	return store.ExpireImplementerUploadAttempts(ctx, attempts, func(attempt store.ImplementerUploadAttempt) error {
		return s.taskTx(ctx, attempt.TaskID, func(tx *sql.Tx) error {
			order, err := lockedOrderRow(ctx, tx, attempt.WorkOrderID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			rows := &implementerUploadRows{ctx: ctx, tx: tx, workspace: ws, taskID: attempt.TaskID, workOrderID: attempt.WorkOrderID, attemptID: attempt.AttemptID}
			manifest, err := rows.LoadManifest()
			if err != nil {
				return err
			}
			expiresAt, live := store.ImplementerUploadLive(order, attempt.AttemptID, store.ImplementerEvidenceNow(ctx))
			if live {
				if !rows.stored {
					return nil
				}
				if _, err = tx.ExecContext(ctx, `UPDATE implementer_uploads SET expires_at=? WHERE workspace_id=? AND work_order_id=? AND attempt_id=? AND upload_id='' AND chunk_index=-1`, expiresAt, ws, attempt.WorkOrderID, attempt.AttemptID); err != nil {
					return err
				}
				raiseTx(tx, store.ImplementerUploadDeadline(ws, expiresAt))
				return nil
			}
			if manifest.Active != nil {
				if err = rows.awaitChunks(*manifest.Active); err != nil {
					return err
				}
			}
			if _, err = tx.ExecContext(ctx, `DELETE FROM implementer_uploads WHERE workspace_id=? AND work_order_id=? AND attempt_id=?`, ws, attempt.WorkOrderID, attempt.AttemptID); err != nil {
				return err
			}
			return setClaim(ctx, tx, rows.claim(), "")
		})
	})
}

// dueImplementerUploads reads the attempts whose staging expired or whose
// order is no longer claimed by them.
func (s *Store) dueImplementerUploads(ctx context.Context, ws string, limit int) ([]store.ImplementerUploadAttempt, error) {
	rows, err := documentRows(ctx, s.db, `SELECT u.task_id,u.work_order_id,u.attempt_id FROM implementer_uploads u
LEFT JOIN work_orders w ON w.workspace_id=u.workspace_id AND w.id=u.work_order_id
WHERE u.workspace_id=? AND u.chunk_index=-1 AND (u.expires_at<=? OR w.id IS NULL OR w.state<>'claimed' OR COALESCE(w.attempt_id,'')<>u.attempt_id)
ORDER BY u.expires_at,u.work_order_id,u.attempt_id LIMIT ?`, ws, store.ImplementerEvidenceNow(ctx), store.ImplementerUploadExpiryLimitOrDefault(limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var attempts []store.ImplementerUploadAttempt
	for rows.Next() {
		var attempt store.ImplementerUploadAttempt
		if err = rows.Scan(&attempt.TaskID, &attempt.WorkOrderID, &attempt.AttemptID); err != nil {
			return nil, err
		}
		attempts = append(attempts, attempt)
	}
	return attempts, rows.Err()
}
