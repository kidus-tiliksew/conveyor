package singlestore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

func (s *Store) UpsertTranscript(ctx context.Context, t core.Transcript) error {
	ctx = dbmetrics.WithReadLabel(ctx, "UpsertTranscript")
	if t.CreatedAt.IsZero() {
		t.CreatedAt = time.Now().UTC()
	}
	var task string
	if err := documentRow(ctx, s.db, `SELECT task_id FROM jobs WHERE workspace_id=? AND id=?`, documentWorkspace(ctx), t.JobID).Scan(&task); err != nil {
		return notFound(err, "job %s", t.JobID)
	}
	return s.taskTx(ctx, task, func(tx *sql.Tx) error {
		// A claim-bound upload is judged against the order read under the
		// task lock, before the pointer write and its event
		// (component-mcp-protocol v48 invariant 8).
		if claim, bound := store.ClaimBindingFromContext(ctx); bound {
			current, err := getOrderRowColumns(ctx, tx, activityWorkOrderColumns, claim.WorkOrderID)
			if err != nil {
				return err
			}
			if err := store.TranscriptClaimRefusal(ctx, claim, t.JobID, current, time.Now().UTC()); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO transcripts(workspace_id,job_id,uri,redaction_stats,created_at) VALUES(?,?,?,?,?) ON DUPLICATE KEY UPDATE uri=VALUES(uri),redaction_stats=VALUES(redaction_stats),created_at=VALUES(created_at)`, documentWorkspace(ctx), t.JobID, t.URI, core.JSONPayload(t.RedactionStats), t.CreatedAt); err != nil {
			return err
		}
		if id := strings.TrimPrefix(t.URI, "artifact://"); id != t.URI {
			var exists bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artifact_links WHERE workspace_id=? AND artifact_id=? AND task_id=? AND role=?)`, documentWorkspace(ctx), id, task, core.ArtifactRoleGeneratedAudit).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				if _, err := tx.ExecContext(ctx, `UPDATE artifact_links SET role=? WHERE workspace_id=? AND artifact_id=? AND task_id=? AND role=?`, core.ArtifactRoleGeneratedAudit, documentWorkspace(ctx), id, task, core.ArtifactRoleTaskContext); err != nil {
					return err
				}
			}
		}
		return taskEvent(ctx, tx, core.Event{TaskID: task, JobID: t.JobID, Kind: "transcript.persisted", Payload: core.JSONPayload(map[string]any{"uri": t.URI, "redaction_stats": t.RedactionStats})})
	})
}
func (s *Store) GetTranscript(ctx context.Context, id string) (core.Transcript, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetTranscript")
	var t core.Transcript
	var stats []byte
	err := documentRow(ctx, s.db, `SELECT job_id,uri,redaction_stats,created_at FROM transcripts WHERE workspace_id=? AND job_id=?`, documentWorkspace(ctx), id).Scan(&t.JobID, &t.URI, &stats, &t.CreatedAt)
	if err != nil {
		return core.Transcript{}, notFound(err, "transcript for job %s", id)
	}
	err = json.Unmarshal(stats, &t.RedactionStats)
	return t, err
}
func prepareArtifact(ctx context.Context, a core.Artifact, content []byte) (core.Artifact, error) {
	ws, err := workspace(ctx)
	if err != nil {
		return core.Artifact{}, err
	}
	if a.Workspace != "" && a.Workspace != ws {
		return core.Artifact{}, fmt.Errorf("artifact workspace mismatch")
	}
	a.ContentType, err = core.ValidateArtifactMedia(a.ContentType, content)
	if err != nil {
		return core.Artifact{}, store.RefuseArtifact(err)
	}
	a.Workspace = ws
	if a.Role == "" {
		a.Role = core.ArtifactRoleTaskContext
	}
	if !a.Role.Valid() {
		return core.Artifact{}, store.RefuseArtifact(fmt.Errorf("invalid artifact role %q", a.Role))
	}
	a.ID = fmt.Sprintf("%x", sha256.Sum256(content))
	a.SizeBytes = int64(len(content))
	if err = a.ValidateAttachmentTarget(); err != nil {
		return core.Artifact{}, store.RefuseArtifact(err)
	}
	if a.Role == core.ArtifactRoleTypedVerificationEvidence {
		if a.TaskID == "" {
			return core.Artifact{}, fmt.Errorf("typed evidence requires a task")
		}
		if _, err := core.ValidateTypedVerificationArtifact(a.ContentType, content); err != nil {
			return core.Artifact{}, err
		}
	}
	if a.Role == core.ArtifactRoleVerificationEvidence {
		if a.TaskID == "" {
			return core.Artifact{}, store.RefuseArtifact(fmt.Errorf("verification evidence must be attached directly to one task"))
		}
		a.ContentType, err = core.ValidateVerificationEvidenceArtifact(a.ContentType, content)
		if err != nil {
			return core.Artifact{}, store.RefuseArtifact(err)
		}
	}
	if a.CreatedAt.IsZero() {
		a.CreatedAt = time.Now().UTC()
	}
	return a, nil
}

// artifactStoredHolder marks an artifact key lock whose holder committed the
// artifact row. A commit spanning partitions can release the lock row before
// the artifact row is visible, so the next holder trusts the mark and does not
// insert a second row, then waits until the row is visible before its caller
// reads the metadata (component-persistence invariant 8).
const artifactStoredHolder = "stored"

// insertArtifactTx stores an artifact once. Artifacts can be columnstore with
// no unique key (DEC-139(2)), so the write is a check-then-insert under the
// artifact key lock: a repeated write of the same artifact keeps the stored row.
// When the lock carries the stored mark and the row stays invisible past
// claimedRecordWaitLimit, it returns store.ErrRetryable with nothing written.
func insertArtifactTx(ctx context.Context, tx *sql.Tx, a core.Artifact, content []byte) error {
	if err := workspaceRowExists(ctx, tx, a.Workspace); err != nil {
		return err
	}
	key := "artifact:" + a.Workspace + ":" + a.ID
	holder, err := claimKey(ctx, tx, key)
	if err != nil {
		return err
	}
	for _, p := range []struct{ table, id string }{{"tasks", a.TaskID}, {"requirements", a.RequirementID}, {"planning_sessions", a.PlanningSessionID}, {"crates", a.CrateID}} {
		if p.id == "" {
			continue
		}
		var exists int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM `+p.table+` WHERE workspace_id=? AND id=?`, a.Workspace, p.id).Scan(&exists)
		// Only the lookup's own empty result means that the caller named an
		// owner the workspace does not have. Any other error is a failure.
		if err == sql.ErrNoRows {
			return store.RefuseArtifact(notFound(err, "artifact attachment %s", p.id))
		}
		if err != nil {
			return notFound(err, "artifact attachment %s", p.id)
		}
	}
	visible := func() (bool, error) {
		var stored int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM artifacts WHERE workspace_id=? AND id=? LIMIT 1`, a.Workspace, a.ID).Scan(&stored)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return err == nil, err
	}
	if holder == artifactStoredHolder {
		stored, err := awaitClaimedVisibility(ctx, visible)
		if err != nil {
			return err
		}
		if !stored {
			return fmt.Errorf("%w: stored artifact %s is not visible", store.ErrRetryable, a.ID)
		}
	} else {
		stored, err := visible()
		if err != nil {
			return err
		}
		if !stored {
			if _, err = tx.ExecContext(ctx, `INSERT INTO artifacts(id,workspace_id,name,content_type,size_bytes,content,created_at) VALUES(?,?,?,?,?,?,?)`, a.ID, a.Workspace, a.Name, a.ContentType, a.SizeBytes, content, a.CreatedAt); err != nil {
				return err
			}
		}
		if err = setClaim(ctx, tx, key, artifactStoredHolder); err != nil {
			return err
		}
	}
	if a.TaskID == "" && a.RequirementID == "" && a.PlanningSessionID == "" && a.CrateID == "" {
		return nil
	}
	if a.Role == core.ArtifactRoleVerificationEvidence {
		return insertEvidenceLinkTx(ctx, tx, a)
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM artifact_links WHERE workspace_id=? AND artifact_id=? AND COALESCE(task_id,'')=? AND COALESCE(requirement_id,'')=? AND COALESCE(planning_session_id,'')=? AND COALESCE(crate_id,'')=? AND role=?)`, a.Workspace, a.ID, a.TaskID, a.RequirementID, a.PlanningSessionID, a.CrateID, a.Role).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return nil
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO artifact_links(workspace_id,artifact_id,task_id,requirement_id,planning_session_id,crate_id,role) VALUES(?,?,?,?,?,?,?)`, a.Workspace, a.ID, nullString(a.TaskID), nullString(a.RequirementID), nullString(a.PlanningSessionID), nullString(a.CrateID), a.Role)
	return err
}

// evidenceLinkedHolder marks the lock of one evidence link whose holder
// committed the link row. artifact_links has no unique key, so the next writer
// trusts the mark and never infers absence from a row it cannot see yet
// (component-persistence).
const evidenceLinkedHolder = "linked"

func evidenceLinkKey(a core.Artifact) string {
	return "artifact-link:" + a.Workspace + ":" + a.ID + ":" + a.TaskID + ":" + string(a.Role)
}

func evidenceLinkVisible(ctx context.Context, tx *sql.Tx, a core.Artifact) (bool, error) {
	var linked int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM artifact_links WHERE workspace_id=? AND artifact_id=? AND task_id=? AND role=? LIMIT 1`, a.Workspace, a.ID, a.TaskID, a.Role).Scan(&linked)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// awaitEvidenceLink returns once the evidence link of a is visible, or
// store.ErrRetryable after claimedRecordWaitLimit.
func awaitEvidenceLink(ctx context.Context, tx *sql.Tx, a core.Artifact) error {
	visible, err := awaitClaimedVisibility(ctx, func() (bool, error) { return evidenceLinkVisible(ctx, tx, a) })
	if err != nil {
		return err
	}
	if !visible {
		return fmt.Errorf("%w: evidence link of artifact %s is not visible", store.ErrRetryable, a.ID)
	}
	return nil
}

// insertEvidenceLinkTx links evidence to its task once. The operator upload
// and the implementer upload both run it, so they never add a second link.
func insertEvidenceLinkTx(ctx context.Context, tx *sql.Tx, a core.Artifact) error {
	key := evidenceLinkKey(a)
	holder, err := claimKey(ctx, tx, key)
	if err != nil {
		return err
	}
	if holder == evidenceLinkedHolder {
		return awaitEvidenceLink(ctx, tx, a)
	}
	linked, err := evidenceLinkVisible(ctx, tx, a)
	if err != nil {
		return err
	}
	if !linked {
		if _, err = tx.ExecContext(ctx, `INSERT INTO artifact_links(workspace_id,artifact_id,task_id,requirement_id,planning_session_id,role) VALUES(?,?,?,?,?,?)`, a.Workspace, a.ID, a.TaskID, nil, nil, a.Role); err != nil {
			return err
		}
	}
	return setClaim(ctx, tx, key, evidenceLinkedHolder)
}
func (s *Store) CreateArtifact(ctx context.Context, a core.Artifact, content []byte) (core.Artifact, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "CreateArtifact")
	if a.Role == core.ArtifactRoleTypedVerificationEvidence {
		return core.Artifact{}, store.ErrVerificationAccess
	}
	if a.Role == core.ArtifactRolePlanningContext {
		return core.Artifact{}, store.RefusePlanningArtifactPath()
	}
	a, err := prepareArtifact(ctx, a, content)
	if err != nil {
		return core.Artifact{}, err
	}
	write := func(tx *sql.Tx) error {
		if err := insertArtifactTx(ctx, tx, a, content); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT name,content_type,size_bytes,created_at FROM artifacts WHERE workspace_id=? AND id=?`, a.Workspace, a.ID).Scan(&a.Name, &a.ContentType, &a.SizeBytes, &a.CreatedAt)
	}
	if _, bound := store.ClaimBindingFromContext(ctx); bound {
		// A bound claim act writes its artifact only for the order it was
		// judged for, checked under the task lock in the write's
		// transaction (component-mcp-protocol v48 invariant 8).
		if a.TaskID == "" {
			return core.Artifact{}, store.ErrWorkOrderClaimUnauthorized
		}
		err = s.taskTx(ctx, a.TaskID, func(tx *sql.Tx) error {
			if err := claimBindingRefusalTx(ctx, tx, a.TaskID, ""); err != nil {
				return err
			}
			return write(tx)
		})
	} else {
		err = s.withTx(ctx, write)
	}
	if err != nil {
		return core.Artifact{}, err
	}
	return a, nil
}

// claimBindingRefusalTx applies a present claim binding to a write in tx,
// which holds the task lock: it reads the bound order in tx and judges it
// with store.ClaimBindingTargetRefusal against the write's task and job
// (component-mcp-protocol v48 invariant 8). A write with no binding does
// nothing here.
func claimBindingRefusalTx(ctx context.Context, tx *sql.Tx, taskID, jobID string) error {
	binding, bound := store.ClaimBindingFromContext(ctx)
	if !bound {
		return nil
	}
	current, err := getOrderRowColumns(ctx, tx, activityWorkOrderColumns, binding.WorkOrderID)
	if err != nil {
		return err
	}
	return store.ClaimBindingTargetRefusal(ctx, binding, current, taskID, jobID)
}
func (s *Store) GetArtifact(ctx context.Context, id string) (core.Artifact, []byte, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetArtifact")
	var artifact core.Artifact
	var content []byte
	err := documentRow(ctx, s.db, `SELECT a.id,a.workspace_id,a.name,a.content_type,a.size_bytes,a.content,a.created_at,COALESCE(l.role,'task_context'),COALESCE(l.task_id,''),COALESCE(l.requirement_id,''),COALESCE(l.planning_session_id,''),COALESCE(l.crate_id,'') FROM artifacts a LEFT JOIN artifact_links l ON l.workspace_id=a.workspace_id AND `+s.artifactLinkIDMatch("l", "a.id", false)+` WHERE a.workspace_id=? AND a.id=? ORDER BY (l.role='typed_verification_evidence') DESC,l.role LIMIT 1`, documentWorkspace(ctx), id).Scan(&artifact.ID, &artifact.Workspace, &artifact.Name, &artifact.ContentType, &artifact.SizeBytes, &content, &artifact.CreatedAt, &artifact.Role, &artifact.TaskID, &artifact.RequirementID, &artifact.PlanningSessionID, &artifact.CrateID)
	if err != nil {
		return core.Artifact{}, nil, notFound(err, "artifact %s", id)
	}
	if artifact.Role == core.ArtifactRoleTypedVerificationEvidence {
		return core.Artifact{}, nil, store.ErrVerificationAccess
	}
	return artifact, content, nil
}

func (s *Store) GetArtifactForPlanningSession(ctx context.Context, id, sessionID string) (core.Artifact, []byte, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "GetArtifactForPlanningSession")
	var artifact core.Artifact
	var content []byte
	sessionMatch := s.artifactLinkOwnerMatch("l", "planning_session_id", "?", false)
	args := []any{documentWorkspace(ctx), id}
	for range strings.Count(sessionMatch, "?") {
		args = append(args, sessionID)
	}
	err := documentRow(ctx, s.db, `SELECT a.id,a.workspace_id,a.name,a.content_type,a.size_bytes,a.content,a.created_at,l.role,COALESCE(l.task_id,''),COALESCE(l.requirement_id,''),COALESCE(l.planning_session_id,'')
		FROM artifacts a
		JOIN artifact_links l ON l.workspace_id=a.workspace_id AND `+s.artifactLinkIDMatch("l", "a.id", false)+`
		WHERE a.workspace_id=? AND a.id=? AND `+sessionMatch+`
		ORDER BY l.role LIMIT 1`, args...).Scan(
		&artifact.ID, &artifact.Workspace, &artifact.Name, &artifact.ContentType,
		&artifact.SizeBytes, &content, &artifact.CreatedAt, &artifact.Role,
		&artifact.TaskID, &artifact.RequirementID, &artifact.PlanningSessionID,
	)
	if err != nil {
		return core.Artifact{}, nil, notFound(err, "artifact %s", id)
	}
	return artifact, content, nil
}

// attemptCaptureInsertFault is a test-only seam that fails the capture
// transaction after the snapshot supersession and before the insert, so the
// native integration test can prove the rollback leaves no partial capture.
// SingleStore has no triggers to inject that failure. It is nil in production.
var attemptCaptureInsertFault func() error
