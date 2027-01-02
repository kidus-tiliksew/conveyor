// Hand-maintained sqlc-style bindings; see component-persistence and AGENTS.md.
// versions:
//   sqlc v1.28.0
// source: control_plane.sql

package db

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// ListVerificationReadPage selects only view projections, never retained bodies.
// The relation is selected from a closed set; all identities are parameters.
func (q *Queries) ListVerificationReadPage(ctx context.Context, ws, task, kind, contextID, at, id string, limit int) ([]VerificationReadRecord, error) {
	switch kind {
	case "contexts", "attempts", "assertions", "evidence", "operations", "publications", "selections", "obligations":
	default:
		return nil, fmt.Errorf("invalid verification read collection")
	}
	rows, err := q.db.Query(ctx, `SELECT id,context_id,run_id,state,read_at,metadata FROM verification_read_`+kind+` WHERE workspace_id=$1 AND task_id=$2 AND ($3::text='' OR context_id=$3) AND ($4::text='' OR read_at<$4 OR (read_at=$4 AND id COLLATE "C"<$5)) ORDER BY read_at DESC,id COLLATE "C" DESC LIMIT $6`, ws, task, contextID, at, id, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []VerificationReadRecord{}
	for rows.Next() {
		var v VerificationReadRecord
		if err = rows.Scan(&v.ID, &v.ContextID, &v.RunID, &v.State, &v.At, &v.Metadata); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

const listDecisionSupersessionSweeps = `-- name: ListDecisionSupersessionSweeps :many
SELECT workspace_id, decision_id, superseded_decision_id, document_tier,
       document_id, status, detected_by, detected_at, resolved_by, resolved_at
FROM decision_supersession_sweeps
WHERE workspace_id = $1
  AND ($2::text = '' OR decision_id = $2)
ORDER BY decision_id, document_tier, document_id
`

type ListDecisionSupersessionSweepsParams struct {
	WorkspaceID string `json:"workspace_id"`
	DecisionID  string `json:"decision_id"`
}

func (q *Queries) ListDecisionSupersessionSweeps(ctx context.Context, arg ListDecisionSupersessionSweepsParams) ([]DecisionSupersessionSweep, error) {
	rows, err := q.db.Query(ctx, listDecisionSupersessionSweeps, arg.WorkspaceID, arg.DecisionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []DecisionSupersessionSweep
	for rows.Next() {
		var item DecisionSupersessionSweep
		if err := rows.Scan(&item.WorkspaceID, &item.DecisionID, &item.SupersededDecisionID, &item.DocumentTier, &item.DocumentID, &item.Status, &item.DetectedBy, &item.DetectedAt, &item.ResolvedBy, &item.ResolvedAt); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

const listCheckpointContextCandidates = `-- name: ListCheckpointContextCandidates :many
SELECT t.id, t.title, t.state
FROM tasks t
JOIN LATERAL (
    SELECT w.state, w.last_attempt_outcome, w.last_failure_message
    FROM work_orders w
    WHERE w.workspace_id = t.workspace_id AND w.task_id = t.id
      AND NOT (
          w.stage = 'risk'
          AND COALESCE(t.setup_contract #>> '{risk,mode}', '') = 'record'
          AND EXISTS (
              SELECT 1 FROM work_orders other
              WHERE other.workspace_id = t.workspace_id AND other.task_id = t.id
                AND other.stage <> 'risk' AND other.state IN ('queued', 'claimed')))
    ORDER BY w.created_at DESC, w.id DESC
    LIMIT 1
) latest ON true
WHERE t.workspace_id = $1
  AND t.state NOT IN ('merged', 'closed')
  AND latest.state = 'queued'
  AND latest.last_attempt_outcome = 'released'
  AND latest.last_failure_message = 'operator checkpoint reached'
  AND COALESCE((
      SELECT e.kind
      FROM events e
      WHERE e.workspace_id = t.workspace_id
        AND e.task_id = t.id
        AND e.kind IN ('task.context_requirement_added', 'task.context_requirement_removed')
        AND e.payload_json ->> 'id' = $2::text
      ORDER BY e.at DESC, e.id DESC
      LIMIT 1
  ), '') <> 'task.context_requirement_added'
ORDER BY t.id
`

type ListCheckpointContextCandidatesParams struct {
	WorkspaceID   string `json:"workspace_id"`
	RequirementID string `json:"requirement_id"`
}

type ListCheckpointContextCandidatesRow struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	State string `json:"state"`
}

func (q *Queries) ListCheckpointContextCandidates(ctx context.Context, arg ListCheckpointContextCandidatesParams) ([]ListCheckpointContextCandidatesRow, error) {
	rows, err := q.db.Query(ctx, listCheckpointContextCandidates, arg.WorkspaceID, arg.RequirementID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []ListCheckpointContextCandidatesRow{}
	for rows.Next() {
		var i ListCheckpointContextCandidatesRow
		if err := rows.Scan(&i.ID, &i.Title, &i.State); err != nil {
			return nil, err
		}
		items = append(items, i)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

const approveLatestSpecVersion = `-- name: ApproveLatestSpecVersion :one
UPDATE task_specs s
SET approved = true, approved_at = now()
FROM tasks t
WHERE s.task_id = t.id
  AND s.task_id = $1
  AND s.version = $2
  AND t.workspace_id = $3
  AND s.version = (SELECT MAX(version) FROM task_specs WHERE task_id = $1)
RETURNING s.task_id, s.version, s.content, s.acceptance_count, s.acceptance, s.decomposition, s.approved, s.created_at, s.approved_at, s.agent, s.model, s.review_seats, s.origin, s.base_commit
`

type ApproveLatestSpecVersionParams struct {
	TaskID      string `json:"task_id"`
	Version     int32  `json:"version"`
	WorkspaceID string `json:"workspace_id"`
}

func (q *Queries) ApproveLatestSpecVersion(ctx context.Context, arg ApproveLatestSpecVersionParams) (TaskSpec, error) {
	row := q.db.QueryRow(ctx, approveLatestSpecVersion, arg.TaskID, arg.Version, arg.WorkspaceID)
	var i TaskSpec
	err := row.Scan(
		&i.TaskID,
		&i.Version,
		&i.Content,
		&i.AcceptanceCount,
		&i.Acceptance,
		&i.Decomposition,
		&i.Approved,
		&i.CreatedAt,
		&i.ApprovedAt,
		&i.Agent,
		&i.Model,
		&i.ReviewSeats,
		&i.Origin,
		&i.BaseCommit,
	)
	return i, err
}

const bindTaskApproval = `-- name: BindTaskApproval :one
UPDATE tasks
SET reviewed_head_sha = $1,
    approved_head_sha = $1,
    approval_stale = false,
    refresh_baseline_sha = '', refresh_head_sha = '', refresh_review_scope = '',
    updated_at = now()
WHERE id = $2 AND workspace_id = $3
RETURNING id, workspace_id, source, title, body, class, escalation_level, repo_name, base_branch, branch, state, parent_task_id, created_at, updated_at, next_stage, recovery_stage, intake_key, mode, spec_approval, merge_approval, policy_version, setup_name, setup_contract, hold, reviewed_head_sha, approved_head_sha, approval_stale, refresh_baseline_sha, refresh_head_sha, refresh_review_scope, origin_spec_version, origin_sub_id, supersedes, superseded_by, intake_operator_direction, gate_kind, check_status_deadline, check_status_deadline_head, plan_state, crate_id
`

type BindTaskApprovalParams struct {
	HeadSha     string `json:"head_sha"`
	ID          string `json:"id"`
	WorkspaceID string `json:"workspace_id"`
}

func (q *Queries) BindTaskApproval(ctx context.Context, arg BindTaskApprovalParams) (Task, error) {
	row := q.db.QueryRow(ctx, bindTaskApproval, arg.HeadSha, arg.ID, arg.WorkspaceID)
	var i Task
	err := row.Scan(
		&i.ID,
		&i.WorkspaceID,
		&i.Source,
		&i.Title,
		&i.Body,
		&i.Class,
		&i.EscalationLevel,
		&i.RepoName,
		&i.BaseBranch,
		&i.Branch,
		&i.State,
		&i.ParentTaskID,
		&i.CreatedAt,
		&i.UpdatedAt,
		&i.NextStage,
		&i.RecoveryStage,
		&i.IntakeKey,
		&i.Mode,
		&i.SpecApproval,
		&i.MergeApproval,
		&i.PolicyVersion,
		&i.SetupName,
		&i.SetupContract,
		&i.Hold,
		&i.ReviewedHeadSha,
		&i.ApprovedHeadSha,
		&i.ApprovalStale,
		&i.RefreshBaselineSha,
		&i.RefreshHeadSha,
		&i.RefreshReviewScope,
		&i.OriginSpecVersion,
		&i.OriginSubID, &i.Supersedes, &i.SupersededBy, &i.IntakeOperatorDirection,
		&i.GateKind,
		&i.CheckStatusDeadline,
		&i.CheckStatusDeadlineHead,
		&i.PlanState,
		&i.CrateID,
	)
	return i, err
}

const countEvents = `-- name: CountEvents :one
SELECT count(*)::bigint FROM events e
JOIN tasks t ON t.id = e.task_id
WHERE e.task_id = $1 AND e.kind = $2 AND t.workspace_id = $3
`

type CountEventsParams struct {
	TaskID      pgtype.Text `json:"task_id"`
	Kind        string      `json:"kind"`
	WorkspaceID string      `json:"workspace_id"`
}

func (q *Queries) CountEvents(ctx context.Context, arg CountEventsParams) (int64, error) {
	row := q.db.QueryRow(ctx, countEvents, arg.TaskID, arg.Kind, arg.WorkspaceID)
	var column_1 int64
	err := row.Scan(&column_1)
	return column_1, err
}

const countEventsSinceHumanIntervention = `-- name: CountEventsSinceHumanIntervention :one
SELECT count(*)::bigint FROM events e
JOIN tasks t ON t.id = e.task_id
WHERE e.task_id = $1 AND e.kind = $2 AND t.workspace_id = $3
  AND e.at > COALESCE((
      SELECT max(i.at) FROM interventions i
      WHERE i.task_id = $1 AND i.actor_role = 'human'
  ), '-infinity'::timestamptz)
`

type CountEventsSinceHumanInterventionParams struct {
	TaskID      pgtype.Text `json:"task_id"`
	Kind        string      `json:"kind"`
	WorkspaceID string      `json:"workspace_id"`
}

// The check-in window: events of a kind recorded after the latest
// human intervention on the task (all of them when no human has intervened).
func (q *Queries) CountEventsSinceHumanIntervention(ctx context.Context, arg CountEventsSinceHumanInterventionParams) (int64, error) {
	row := q.db.QueryRow(ctx, countEventsSinceHumanIntervention, arg.TaskID, arg.Kind, arg.WorkspaceID)
	var column_1 int64
	err := row.Scan(&column_1)
	return column_1, err
}

const getJob = `-- name: GetJob :one
SELECT j.id, j.task_id, j.stage, j.harness, j.model_tier, j.runner, j.pack_version, j.confinement_tier, j.cost_usd, j.tokens_in, j.tokens_out, j.state, j.started_at, j.ended_at, j.updated_at, j.auth_mode, j.cache_read_tokens, j.cache_write_tokens FROM jobs j
JOIN tasks t ON t.id = j.task_id
WHERE j.id = $1 AND t.workspace_id = $2
`

type GetJobParams struct {
	ID          string `json:"id"`
	WorkspaceID string `json:"workspace_id"`
}

func (q *Queries) GetJob(ctx context.Context, arg GetJobParams) (Job, error) {
	row := q.db.QueryRow(ctx, getJob, arg.ID, arg.WorkspaceID)
	var i Job
	err := row.Scan(
		&i.ID,
		&i.TaskID,
		&i.Stage,
		&i.Harness,
		&i.ModelTier,
		&i.Runner,
		&i.PackVersion,
		&i.ConfinementTier,
		&i.CostUsd,
		&i.TokensIn,
		&i.TokensOut,
		&i.State,
		&i.StartedAt,
		&i.EndedAt,
		&i.UpdatedAt,
		&i.AuthMode,
		&i.CacheReadTokens,
		&i.CacheWriteTokens,
	)
	return i, err
}

const getLatestJob = `-- name: GetLatestJob :one
SELECT j.id, j.task_id, j.stage, j.harness, j.model_tier, j.runner, j.pack_version, j.confinement_tier, j.cost_usd, j.tokens_in, j.tokens_out, j.state, j.started_at, j.ended_at, j.updated_at, j.auth_mode, j.cache_read_tokens, j.cache_write_tokens FROM jobs j
JOIN tasks t ON t.id = j.task_id
LEFT JOIN work_orders wo ON wo.job_id = j.id
WHERE j.task_id = $1 AND t.workspace_id = $2
ORDER BY COALESCE(j.started_at, wo.queue_entered_at) DESC, j.id DESC
LIMIT 1
`

type GetLatestJobParams struct {
	TaskID      string `json:"task_id"`
	WorkspaceID string `json:"workspace_id"`
}

func (q *Queries) GetLatestJob(ctx context.Context, arg GetLatestJobParams) (Job, error) {
	row := q.db.QueryRow(ctx, getLatestJob, arg.TaskID, arg.WorkspaceID)
	var i Job
	err := row.Scan(
		&i.ID,
		&i.TaskID,
		&i.Stage,
		&i.Harness,
		&i.ModelTier,
		&i.Runner,
		&i.PackVersion,
		&i.ConfinementTier,
		&i.CostUsd,
		&i.TokensIn,
		&i.TokensOut,
		&i.State,
		&i.StartedAt,
		&i.EndedAt,
		&i.UpdatedAt,
		&i.AuthMode,
		&i.CacheReadTokens,
		&i.CacheWriteTokens,
	)
	return i, err
}

const getLatestSpecVersion = `-- name: GetLatestSpecVersion :one
SELECT s.task_id, s.version, s.content, s.acceptance_count, s.acceptance, s.decomposition, s.approved, s.created_at, s.approved_at, s.agent, s.model, s.review_seats, s.origin, s.base_commit FROM task_specs s
JOIN tasks t ON t.id = s.task_id
WHERE s.task_id = $1 AND t.workspace_id = $2
ORDER BY s.version DESC
LIMIT 1
`

type GetLatestSpecVersionParams struct {
	TaskID      string `json:"task_id"`
	WorkspaceID string `json:"workspace_id"`
}

func (q *Queries) GetLatestSpecVersion(ctx context.Context, arg GetLatestSpecVersionParams) (TaskSpec, error) {
	row := q.db.QueryRow(ctx, getLatestSpecVersion, arg.TaskID, arg.WorkspaceID)
	var i TaskSpec
	err := row.Scan(
		&i.TaskID,
		&i.Version,
		&i.Content,
		&i.AcceptanceCount,
		&i.Acceptance,
		&i.Decomposition,
		&i.Approved,
		&i.CreatedAt,
		&i.ApprovedAt,
		&i.Agent,
		&i.Model,
		&i.ReviewSeats,
		&i.Origin,
		&i.BaseCommit,
	)
	return i, err
}

const getTask = `-- name: GetTask :one
SELECT id, workspace_id, source, title, body, class, escalation_level, repo_name, base_branch, branch, state, parent_task_id, created_at, updated_at, next_stage, recovery_stage, intake_key, mode, spec_approval, merge_approval, policy_version, setup_name, setup_contract, hold, reviewed_head_sha, approved_head_sha, approval_stale, refresh_baseline_sha, refresh_head_sha, refresh_review_scope, origin_spec_version, origin_sub_id, supersedes, superseded_by, intake_operator_direction, gate_kind, check_status_deadline, check_status_deadline_head, plan_state, crate_id, polish_pending, polish_fast_close_active, polish_fallback_delta, polish_baseline_sha, polish_head_sha, polish_round, polish_cited_paths FROM tasks WHERE id = $1 AND workspace_id = $2
`

type GetTaskParams struct {
	ID          string `json:"id"`
	WorkspaceID string `json:"workspace_id"`
}

func (q *Queries) GetTask(ctx context.Context, arg GetTaskParams) (Task, error) {
	row := q.db.QueryRow(ctx, getTask, arg.ID, arg.WorkspaceID)
	var i Task
	err := row.Scan(
		&i.ID,
		&i.WorkspaceID,
		&i.Source,
		&i.Title,
		&i.Body,
		&i.Class,
		&i.EscalationLevel,
		&i.RepoName,
		&i.BaseBranch,
		&i.Branch,
		&i.State,
		&i.ParentTaskID,
		&i.CreatedAt,
		&i.UpdatedAt,
		&i.NextStage,
		&i.RecoveryStage,
		&i.IntakeKey,
		&i.Mode,
		&i.SpecApproval,
		&i.MergeApproval,
		&i.PolicyVersion,
		&i.SetupName,
		&i.SetupContract,
		&i.Hold,
		&i.ReviewedHeadSha,
		&i.ApprovedHeadSha,
		&i.ApprovalStale,
		&i.RefreshBaselineSha,
		&i.RefreshHeadSha,
		&i.RefreshReviewScope,
		&i.OriginSpecVersion,
		&i.OriginSubID, &i.Supersedes, &i.SupersededBy, &i.IntakeOperatorDirection,
		&i.GateKind,
		&i.CheckStatusDeadline,
		&i.CheckStatusDeadlineHead,
		&i.PlanState,
		&i.CrateID,
		&i.PolishPending,
		&i.PolishFastCloseActive,
		&i.PolishFallbackDelta,
		&i.PolishBaselineSha,
		&i.PolishHeadSha,
		&i.PolishRound,
		&i.PolishCitedPaths,
	)
	return i, err
}

const getTaskByIntakeKey = `-- name: GetTaskByIntakeKey :one
SELECT id, workspace_id, source, title, body, class, escalation_level, repo_name, base_branch, branch, state, parent_task_id, created_at, updated_at, next_stage, recovery_stage, intake_key, mode, spec_approval, merge_approval, policy_version, setup_name, setup_contract, hold, reviewed_head_sha, approved_head_sha, approval_stale, refresh_baseline_sha, refresh_head_sha, refresh_review_scope, origin_spec_version, origin_sub_id, supersedes, superseded_by, intake_operator_direction, gate_kind, check_status_deadline, check_status_deadline_head, plan_state, crate_id, polish_pending, polish_fast_close_active, polish_fallback_delta, polish_baseline_sha, polish_head_sha, polish_round, polish_cited_paths FROM tasks WHERE workspace_id = $1 AND intake_key = $2
`

type GetTaskByIntakeKeyParams struct {
	WorkspaceID string      `json:"workspace_id"`
	IntakeKey   pgtype.Text `json:"intake_key"`
}

func (q *Queries) GetTaskByIntakeKey(ctx context.Context, arg GetTaskByIntakeKeyParams) (Task, error) {
	row := q.db.QueryRow(ctx, getTaskByIntakeKey, arg.WorkspaceID, arg.IntakeKey)
	var i Task
	err := row.Scan(
		&i.ID,
		&i.WorkspaceID,
		&i.Source,
		&i.Title,
		&i.Body,
		&i.Class,
		&i.EscalationLevel,
		&i.RepoName,
		&i.BaseBranch,
		&i.Branch,
		&i.State,
		&i.ParentTaskID,
		&i.CreatedAt,
		&i.UpdatedAt,
		&i.NextStage,
		&i.RecoveryStage,
		&i.IntakeKey,
		&i.Mode,
		&i.SpecApproval,
		&i.MergeApproval,
		&i.PolicyVersion,
		&i.SetupName,
		&i.SetupContract,
		&i.Hold,
		&i.ReviewedHeadSha,
		&i.ApprovedHeadSha,
		&i.ApprovalStale,
		&i.RefreshBaselineSha,
		&i.RefreshHeadSha,
		&i.RefreshReviewScope,
		&i.OriginSpecVersion,
		&i.OriginSubID, &i.Supersedes, &i.SupersededBy, &i.IntakeOperatorDirection,
		&i.GateKind,
		&i.CheckStatusDeadline,
		&i.CheckStatusDeadlineHead,
		&i.PlanState,
		&i.CrateID,
		&i.PolishPending,
		&i.PolishFastCloseActive,
		&i.PolishFallbackDelta,
		&i.PolishBaselineSha,
		&i.PolishHeadSha,
		&i.PolishRound,
		&i.PolishCitedPaths,
	)
	return i, err
}

const getTranscript = `-- name: GetTranscript :one
SELECT tr.job_id, tr.uri, tr.redaction_stats, tr.created_at FROM transcripts tr
JOIN jobs j ON j.id = tr.job_id
JOIN tasks t ON t.id = j.task_id
WHERE tr.job_id = $1 AND t.workspace_id = $2
`

type GetTranscriptParams struct {
	JobID       string `json:"job_id"`
	WorkspaceID string `json:"workspace_id"`
}

func (q *Queries) GetTranscript(ctx context.Context, arg GetTranscriptParams) (Transcript, error) {
	row := q.db.QueryRow(ctx, getTranscript, arg.JobID, arg.WorkspaceID)
	var i Transcript
	err := row.Scan(
		&i.JobID,
		&i.Uri,
		&i.RedactionStats,
		&i.CreatedAt,
	)
	return i, err
}

const getWorkspaceConfig = `-- name: GetWorkspaceConfig :one
SELECT id, name, config_yaml, created_at, config_version FROM workspaces WHERE id = $1
`

func (q *Queries) GetWorkspaceConfig(ctx context.Context, id string) (Workspace, error) {
	row := q.db.QueryRow(ctx, getWorkspaceConfig, id)
	var i Workspace
	err := row.Scan(
		&i.ID,
		&i.Name,
		&i.ConfigYaml,
		&i.CreatedAt,
		&i.ConfigVersion,
	)
	return i, err
}

const insertEvent = `-- name: InsertEvent :one
INSERT INTO events (workspace_id, task_id, job_id, kind, actor_id, actor_role, payload_json, at)
SELECT t.workspace_id, $1, $2, $3,
       $4, $5, $6, $7
FROM tasks t
WHERE t.id = $1
RETURNING id, task_id, job_id, kind, actor_id, actor_role, payload_json, at, workspace_id
`

type InsertEventParams struct {
	TaskID      pgtype.Text        `json:"task_id"`
	JobID       pgtype.Text        `json:"job_id"`
	Kind        string             `json:"kind"`
	ActorID     string             `json:"actor_id"`
	ActorRole   string             `json:"actor_role"`
	PayloadJson []byte             `json:"payload_json"`
	At          pgtype.Timestamptz `json:"at"`
}

func (q *Queries) InsertEvent(ctx context.Context, arg InsertEventParams) (Event, error) {
	row := q.db.QueryRow(ctx, insertEvent,
		arg.TaskID,
		arg.JobID,
		arg.Kind,
		arg.ActorID,
		arg.ActorRole,
		arg.PayloadJson,
		arg.At,
	)
	var i Event
	err := row.Scan(
		&i.ID,
		&i.TaskID,
		&i.JobID,
		&i.Kind,
		&i.ActorID,
		&i.ActorRole,
		&i.PayloadJson,
		&i.At,
		&i.WorkspaceID,
	)
	return i, err
}

const insertDeploymentEvent = `-- name: InsertDeploymentEvent :exec
INSERT INTO deployment_events (kind, actor_id, actor_role, payload_json, at)
VALUES ($1, $2, $3, $4, $5)
`

type InsertDeploymentEventParams struct {
	Kind        string             `json:"kind"`
	ActorID     string             `json:"actor_id"`
	ActorRole   string             `json:"actor_role"`
	PayloadJson []byte             `json:"payload_json"`
	At          pgtype.Timestamptz `json:"at"`
}

func (q *Queries) InsertDeploymentEvent(ctx context.Context, arg InsertDeploymentEventParams) error {
	_, err := q.db.Exec(ctx, insertDeploymentEvent,
		arg.Kind,
		arg.ActorID,
		arg.ActorRole,
		arg.PayloadJson,
		arg.At,
	)
	return err
}

const insertIntervention = `-- name: InsertIntervention :one
INSERT INTO interventions (
    task_id, job_id, actor_id, actor_role, action, reason_code, comment, at
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING id, task_id, job_id, actor_id, actor_role, action, reason_code, comment, at
`

type InsertInterventionParams struct {
	TaskID     string             `json:"task_id"`
	JobID      pgtype.Text        `json:"job_id"`
	ActorID    string             `json:"actor_id"`
	ActorRole  string             `json:"actor_role"`
	Action     string             `json:"action"`
	ReasonCode string             `json:"reason_code"`
	Comment    string             `json:"comment"`
	At         pgtype.Timestamptz `json:"at"`
}

func (q *Queries) InsertIntervention(ctx context.Context, arg InsertInterventionParams) (Intervention, error) {
	row := q.db.QueryRow(ctx, insertIntervention,
		arg.TaskID,
		arg.JobID,
		arg.ActorID,
		arg.ActorRole,
		arg.Action,
		arg.ReasonCode,
		arg.Comment,
		arg.At,
	)
	var i Intervention
	err := row.Scan(
		&i.ID,
		&i.TaskID,
		&i.JobID,
		&i.ActorID,
		&i.ActorRole,
		&i.Action,
		&i.ReasonCode,
		&i.Comment,
		&i.At,
	)
	return i, err
}

const insertJob = `-- name: InsertJob :one
INSERT INTO jobs (
    id, task_id, stage, harness, model_tier, auth_mode, runner,
    pack_version, confinement_tier, cost_usd, tokens_in,
    tokens_out, state, started_at, ended_at
) VALUES (
    $1, $2, $3, $4, $5, $6, $7,
    $8, $9, $10, $11,
    $12, $13, $14, $15
)
RETURNING id, task_id, stage, harness, model_tier, runner, pack_version, confinement_tier, cost_usd, tokens_in, tokens_out, state, started_at, ended_at, updated_at, auth_mode
`

type InsertJobParams struct {
	ID              string             `json:"id"`
	TaskID          string             `json:"task_id"`
	Stage           string             `json:"stage"`
	Harness         string             `json:"harness"`
	ModelTier       string             `json:"model_tier"`
	AuthMode        string             `json:"auth_mode"`
	Runner          string             `json:"runner"`
	PackVersion     string             `json:"pack_version"`
	ConfinementTier string             `json:"confinement_tier"`
	CostUsd         pgtype.Float8      `json:"cost_usd"`
	TokensIn        int64              `json:"tokens_in"`
	TokensOut       int64              `json:"tokens_out"`
	State           string             `json:"state"`
	StartedAt       pgtype.Timestamptz `json:"started_at"`
	EndedAt         pgtype.Timestamptz `json:"ended_at"`
}

func (q *Queries) InsertJob(ctx context.Context, arg InsertJobParams) (Job, error) {
	row := q.db.QueryRow(ctx, insertJob,
		arg.ID,
		arg.TaskID,
		arg.Stage,
		arg.Harness,
		arg.ModelTier,
		arg.AuthMode,
		arg.Runner,
		arg.PackVersion,
		arg.ConfinementTier,
		arg.CostUsd,
		arg.TokensIn,
		arg.TokensOut,
		arg.State,
		arg.StartedAt,
		arg.EndedAt,
	)
	var i Job
	err := row.Scan(
		&i.ID,
		&i.TaskID,
		&i.Stage,
		&i.Harness,
		&i.ModelTier,
		&i.Runner,
		&i.PackVersion,
		&i.ConfinementTier,
		&i.CostUsd,
		&i.TokensIn,
		&i.TokensOut,
		&i.State,
		&i.StartedAt,
		&i.EndedAt,
		&i.UpdatedAt,
		&i.AuthMode,
	)
	return i, err
}

const insertSpecVersion = `-- name: InsertSpecVersion :one
INSERT INTO task_specs (
    task_id, version, content, acceptance_count, acceptance, decomposition,
    approved, approved_at, created_at, agent, model, review_seats, origin, base_commit
)
SELECT
    $1,
    COALESCE(MAX(version), 0) + 1,
    $2,
    $3,
    $4,
    $5,
    false,
    NULL,
    $6,
    $7,
    $8,
    $9,
    $10,
    $11
FROM task_specs
WHERE task_id = $1
RETURNING task_id, version, content, acceptance_count, acceptance, decomposition, approved, created_at, approved_at, agent, model, review_seats, origin, base_commit
`

type InsertSpecVersionParams struct {
	TaskID          string             `json:"task_id"`
	Content         string             `json:"content"`
	AcceptanceCount int32              `json:"acceptance_count"`
	Acceptance      []byte             `json:"acceptance"`
	Decomposition   []byte             `json:"decomposition"`
	CreatedAt       pgtype.Timestamptz `json:"created_at"`
	Agent           string             `json:"agent"`
	Model           string             `json:"model"`
	ReviewSeats     pgtype.Int4        `json:"review_seats"`
	Origin          string             `json:"origin"`
	BaseCommit      pgtype.Text        `json:"base_commit"`
}

func (q *Queries) InsertSpecVersion(ctx context.Context, arg InsertSpecVersionParams) (TaskSpec, error) {
	row := q.db.QueryRow(ctx, insertSpecVersion,
		arg.TaskID,
		arg.Content,
		arg.AcceptanceCount,
		arg.Acceptance,
		arg.Decomposition,
		arg.CreatedAt,
		arg.Agent,
		arg.Model,
		arg.ReviewSeats,
		arg.Origin,
		arg.BaseCommit,
	)
	var i TaskSpec
	err := row.Scan(
		&i.TaskID,
		&i.Version,
		&i.Content,
		&i.AcceptanceCount,
		&i.Acceptance,
		&i.Decomposition,
		&i.Approved,
		&i.CreatedAt,
		&i.ApprovedAt,
		&i.Agent,
		&i.Model,
		&i.ReviewSeats,
		&i.Origin,
		&i.BaseCommit,
	)
	return i, err
}

const insertTask = `-- name: InsertTask :one
INSERT INTO tasks (
    id, workspace_id, source, title, body, class, escalation_level, mode, hold, spec_approval, merge_approval, policy_version,
    setup_name, setup_contract, reviewed_head_sha, approved_head_sha, approval_stale,
    refresh_baseline_sha, refresh_head_sha, refresh_review_scope,
    repo_name, base_branch, branch, state, next_stage, recovery_stage, parent_task_id,
    origin_spec_version, origin_sub_id, intake_key, created_at
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12,
    $13, $14, $15, $16, $17, $18, $19, $20,
    $21, $22, $23, $24, $25, $26, $27,
    $28, $29,
    $30, $31
)
RETURNING id, workspace_id, source, title, body, class, escalation_level, repo_name, base_branch, branch, state, parent_task_id, created_at, updated_at, next_stage, recovery_stage, intake_key, mode, spec_approval, merge_approval, policy_version, setup_name, setup_contract, hold, reviewed_head_sha, approved_head_sha, approval_stale, refresh_baseline_sha, refresh_head_sha, refresh_review_scope, origin_spec_version, origin_sub_id
`

type InsertTaskParams struct {
	ID                 string             `json:"id"`
	WorkspaceID        string             `json:"workspace_id"`
	Source             string             `json:"source"`
	Title              string             `json:"title"`
	Body               string             `json:"body"`
	Class              string             `json:"class"`
	EscalationLevel    string             `json:"escalation_level"`
	Mode               string             `json:"mode"`
	Hold               bool               `json:"hold"`
	SpecApproval       bool               `json:"spec_approval"`
	MergeApproval      bool               `json:"merge_approval"`
	PolicyVersion      int32              `json:"policy_version"`
	SetupName          string             `json:"setup_name"`
	SetupContract      []byte             `json:"setup_contract"`
	ReviewedHeadSha    string             `json:"reviewed_head_sha"`
	ApprovedHeadSha    string             `json:"approved_head_sha"`
	ApprovalStale      bool               `json:"approval_stale"`
	RefreshBaselineSha string             `json:"refresh_baseline_sha"`
	RefreshHeadSha     string             `json:"refresh_head_sha"`
	RefreshReviewScope string             `json:"refresh_review_scope"`
	RepoName           string             `json:"repo_name"`
	BaseBranch         string             `json:"base_branch"`
	Branch             string             `json:"branch"`
	State              string             `json:"state"`
	NextStage          string             `json:"next_stage"`
	RecoveryStage      string             `json:"recovery_stage"`
	ParentTaskID       pgtype.Text        `json:"parent_task_id"`
	OriginSpecVersion  int32              `json:"origin_spec_version"`
	OriginSubID        string             `json:"origin_sub_id"`
	IntakeKey          pgtype.Text        `json:"intake_key"`
	CreatedAt          pgtype.Timestamptz `json:"created_at"`
}

func (q *Queries) InsertTask(ctx context.Context, arg InsertTaskParams) (Task, error) {
	row := q.db.QueryRow(ctx, insertTask,
		arg.ID,
		arg.WorkspaceID,
		arg.Source,
		arg.Title,
		arg.Body,
		arg.Class,
		arg.EscalationLevel,
		arg.Mode,
		arg.Hold,
		arg.SpecApproval,
		arg.MergeApproval,
		arg.PolicyVersion,
		arg.SetupName,
		arg.SetupContract,
		arg.ReviewedHeadSha,
		arg.ApprovedHeadSha,
		arg.ApprovalStale,
		arg.RefreshBaselineSha,
		arg.RefreshHeadSha,
		arg.RefreshReviewScope,
		arg.RepoName,
		arg.BaseBranch,
		arg.Branch,
		arg.State,
		arg.NextStage,
		arg.RecoveryStage,
		arg.ParentTaskID,
		arg.OriginSpecVersion,
		arg.OriginSubID,
		arg.IntakeKey,
		arg.CreatedAt,
	)
	var i Task
	err := row.Scan(
		&i.ID,
		&i.WorkspaceID,
		&i.Source,
		&i.Title,
		&i.Body,
		&i.Class,
		&i.EscalationLevel,
		&i.RepoName,
		&i.BaseBranch,
		&i.Branch,
		&i.State,
		&i.ParentTaskID,
		&i.CreatedAt,
		&i.UpdatedAt,
		&i.NextStage,
		&i.RecoveryStage,
		&i.IntakeKey,
		&i.Mode,
		&i.SpecApproval,
		&i.MergeApproval,
		&i.PolicyVersion,
		&i.SetupName,
		&i.SetupContract,
		&i.Hold,
		&i.ReviewedHeadSha,
		&i.ApprovedHeadSha,
		&i.ApprovalStale,
		&i.RefreshBaselineSha,
		&i.RefreshHeadSha,
		&i.RefreshReviewScope,
		&i.OriginSpecVersion,
		&i.OriginSubID,
	)
	return i, err
}

const insertWorkspace = `-- name: InsertWorkspace :one
INSERT INTO workspaces (id, name, config_yaml)
VALUES ($1, $2, $3)
ON CONFLICT (id) DO NOTHING
RETURNING id, name, config_yaml, created_at, config_version
`

type InsertWorkspaceParams struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	ConfigYaml string `json:"config_yaml"`
}

func (q *Queries) InsertWorkspace(ctx context.Context, arg InsertWorkspaceParams) (Workspace, error) {
	row := q.db.QueryRow(ctx, insertWorkspace, arg.ID, arg.Name, arg.ConfigYaml)
	var i Workspace
	err := row.Scan(
		&i.ID,
		&i.Name,
		&i.ConfigYaml,
		&i.CreatedAt,
		&i.ConfigVersion,
	)
	return i, err
}

const insertWorkspaceEvent = `-- name: InsertWorkspaceEvent :one
INSERT INTO events (workspace_id, task_id, job_id, kind, actor_id, actor_role, payload_json, at)
VALUES ($1, NULL, NULL, $2, $3, $4, $5, $6)
RETURNING id, task_id, job_id, kind, actor_id, actor_role, payload_json, at, workspace_id
`

type InsertWorkspaceEventParams struct {
	WorkspaceID string             `json:"workspace_id"`
	Kind        string             `json:"kind"`
	ActorID     string             `json:"actor_id"`
	ActorRole   string             `json:"actor_role"`
	PayloadJson []byte             `json:"payload_json"`
	At          pgtype.Timestamptz `json:"at"`
}

func (q *Queries) InsertWorkspaceEvent(ctx context.Context, arg InsertWorkspaceEventParams) (Event, error) {
	row := q.db.QueryRow(ctx, insertWorkspaceEvent,
		arg.WorkspaceID,
		arg.Kind,
		arg.ActorID,
		arg.ActorRole,
		arg.PayloadJson,
		arg.At,
	)
	var i Event
	err := row.Scan(
		&i.ID,
		&i.TaskID,
		&i.JobID,
		&i.Kind,
		&i.ActorID,
		&i.ActorRole,
		&i.PayloadJson,
		&i.At,
		&i.WorkspaceID,
	)
	return i, err
}

const listActivityMarkers = `-- name: ListActivityMarkers :many
SELECT
    t.id AS task_id,
    COALESCE((
        SELECT w.stage FROM work_orders w
        WHERE w.workspace_id = t.workspace_id
          AND w.task_id = t.id
          AND w.state = 'claimed'
        ORDER BY w.execution_started_at DESC NULLS LAST, w.created_at DESC, w.id DESC
        LIMIT 1
    ), (
        SELECT j.stage FROM jobs j
        WHERE j.task_id = t.id
        ORDER BY j.started_at DESC, j.id DESC
        LIMIT 1
    ), '')::text AS latest_stage,
    COALESCE((
        SELECT e.at FROM events e
        WHERE e.task_id = t.id
        ORDER BY e.at DESC, e.id DESC
        LIMIT 1
    ), t.created_at)::timestamptz AS last_event_at
FROM tasks t
WHERE t.workspace_id = $1
ORDER BY t.created_at DESC, t.id
`

type ListActivityMarkersRow struct {
	TaskID      string             `json:"task_id"`
	LatestStage string             `json:"latest_stage"`
	LastEventAt pgtype.Timestamptz `json:"last_event_at"`
}

func (q *Queries) ListActivityMarkers(ctx context.Context, workspaceID string) ([]ListActivityMarkersRow, error) {
	rows, err := q.db.Query(ctx, listActivityMarkers, workspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []ListActivityMarkersRow{}
	for rows.Next() {
		var i ListActivityMarkersRow
		if err := rows.Scan(&i.TaskID, &i.LatestStage, &i.LastEventAt); err != nil {
			return nil, err
		}
		items = append(items, i)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

const listRiskRatingsForTasks = `-- name: ListRiskRatingsForTasks :many
SELECT r.task_id,r.payload_json,
  EXISTS (SELECT 1 FROM task_specs s WHERE s.task_id=r.task_id
    AND s.version=CAST(r.payload_json->>'plan_version' AS integer) AND s.approved) AS plan_approved
FROM task_risk_ratings r
WHERE r.workspace_id=$1 AND r.task_id=ANY($2::text[])
ORDER BY r.task_id,r.seq
`

type ListRiskRatingsForTasksRow struct {
	TaskID       string
	PayloadJSON  []byte
	PlanApproved bool
}

func (q *Queries) ListRiskRatingsForTasks(ctx context.Context, workspaceID string, taskIDs []string) ([]ListRiskRatingsForTasksRow, error) {
	rows, err := q.db.Query(ctx, listRiskRatingsForTasks, workspaceID, taskIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []ListRiskRatingsForTasksRow
	for rows.Next() {
		var row ListRiskRatingsForTasksRow
		if err := rows.Scan(&row.TaskID, &row.PayloadJSON, &row.PlanApproved); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

const listClaimEventsForTasks = `-- name: ListClaimEventsForTasks :many
SELECT e.id,e.task_id,e.job_id,e.kind,e.actor_id,e.actor_role,
  CASE WHEN jsonb_typeof(e.payload_json) = 'object'
    THEN e.payload_json - 'governance_snapshot' - 'served_requirement_snapshot'
    ELSE e.payload_json END::jsonb AS payload_json,
  e.at,e.workspace_id
FROM events e JOIN tasks t ON t.id=e.task_id
WHERE t.workspace_id=$1 AND e.task_id=ANY($2::text[]) AND e.kind='work_order.claimed'
ORDER BY e.task_id,e.at,e.id
`

func (q *Queries) ListClaimEventsForTasks(ctx context.Context, workspaceID string, taskIDs []string) ([]Event, error) {
	rows, err := q.db.Query(ctx, listClaimEventsForTasks, workspaceID, taskIDs)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByName[Event])
}

const listTaskApprovalsForTasks = `-- name: ListTaskApprovalsForTasks :many
SELECT task_id, payload_json FROM task_risk_approvals
WHERE workspace_id = $1 AND task_id = ANY($2::text[])
ORDER BY task_id, seq
`

type ListTaskApprovalsForTasksParams struct {
	WorkspaceID string
	TaskIDs     []string
}

type ListTaskApprovalsForTasksRow struct {
	TaskID      string
	PayloadJSON []byte
}

func (q *Queries) ListTaskApprovalsForTasks(ctx context.Context, arg ListTaskApprovalsForTasksParams) ([]ListTaskApprovalsForTasksRow, error) {
	rows, err := q.db.Query(ctx, listTaskApprovalsForTasks, arg.WorkspaceID, arg.TaskIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []ListTaskApprovalsForTasksRow
	for rows.Next() {
		var row ListTaskApprovalsForTasksRow
		if err := rows.Scan(&row.TaskID, &row.PayloadJSON); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

const listEvents = `-- name: ListEvents :many
SELECT e.id, e.task_id, e.job_id, e.kind, e.actor_id, e.actor_role, e.payload_json, e.at, e.workspace_id FROM events e
JOIN tasks t ON t.id = e.task_id
WHERE e.task_id = $1 AND t.workspace_id = $2
ORDER BY e.at, e.id
`

type ListEventsParams struct {
	TaskID      pgtype.Text `json:"task_id"`
	WorkspaceID string      `json:"workspace_id"`
}

func (q *Queries) ListEvents(ctx context.Context, arg ListEventsParams) ([]Event, error) {
	rows, err := q.db.Query(ctx, listEvents, arg.TaskID, arg.WorkspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Event{}
	for rows.Next() {
		var i Event
		if err := rows.Scan(
			&i.ID,
			&i.TaskID,
			&i.JobID,
			&i.Kind,
			&i.ActorID,
			&i.ActorRole,
			&i.PayloadJson,
			&i.At,
			&i.WorkspaceID,
		); err != nil {
			return nil, err
		}
		items = append(items, i)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

const listCompactEvents = `-- name: ListCompactEvents :many
SELECT e.id, e.task_id, e.job_id, e.kind, e.actor_id, e.actor_role,
  CASE WHEN left(e.kind, 11) = 'work_order.' AND jsonb_typeof(e.payload_json) = 'object'
    THEN e.payload_json - 'governance_snapshot' - 'served_requirement_snapshot'
    ELSE e.payload_json END::jsonb AS payload_json,
  e.at, e.workspace_id
FROM events e
JOIN tasks t ON t.id = e.task_id
WHERE e.task_id = $1 AND t.workspace_id = $2
ORDER BY e.at, e.id
`

type ListCompactEventsParams struct {
	TaskID      pgtype.Text `json:"task_id"`
	WorkspaceID string      `json:"workspace_id"`
}

// ListCompactEvents is ListEvents with the governance and served-requirement
// snapshot bodies removed from work_order.* object payloads by the database
// (component-task-lifecycle invariants 51 and 52).
func (q *Queries) ListCompactEvents(ctx context.Context, arg ListCompactEventsParams) ([]Event, error) {
	rows, err := q.db.Query(ctx, listCompactEvents, arg.TaskID, arg.WorkspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Event{}
	for rows.Next() {
		var i Event
		if err := rows.Scan(
			&i.ID,
			&i.TaskID,
			&i.JobID,
			&i.Kind,
			&i.ActorID,
			&i.ActorRole,
			&i.PayloadJson,
			&i.At,
			&i.WorkspaceID,
		); err != nil {
			return nil, err
		}
		items = append(items, i)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

const listRequirementEvents = `-- name: ListRequirementEvents :many
SELECT e.id, e.task_id, e.job_id, e.kind, e.actor_id, e.actor_role, e.payload_json, e.at, e.workspace_id FROM events e
WHERE e.workspace_id = $1
  AND e.task_id IS NULL
  AND e.payload_json->>'requirement_id' = $2
ORDER BY e.at, e.id
`

type ListRequirementEventsParams struct {
	WorkspaceID   string `json:"workspace_id"`
	RequirementID string `json:"requirement_id"`
}

func (q *Queries) ListRequirementEvents(ctx context.Context, arg ListRequirementEventsParams) ([]Event, error) {
	rows, err := q.db.Query(ctx, listRequirementEvents, arg.WorkspaceID, arg.RequirementID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Event{}
	for rows.Next() {
		var i Event
		if err := rows.Scan(
			&i.ID,
			&i.TaskID,
			&i.JobID,
			&i.Kind,
			&i.ActorID,
			&i.ActorRole,
			&i.PayloadJson,
			&i.At,
			&i.WorkspaceID,
		); err != nil {
			return nil, err
		}
		items = append(items, i)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

const listEventsAfter = `-- name: ListEventsAfter :many
SELECT e.id, e.task_id, e.job_id, e.kind, e.actor_id, e.actor_role, e.payload_json, e.at, e.workspace_id FROM events e
JOIN tasks t ON t.id = e.task_id
WHERE e.task_id = $1 AND t.workspace_id = $2
  AND ($3::bigint = 0 OR (e.at, e.id) > (SELECT a.at, a.id FROM events a WHERE a.task_id = $1 AND a.id = $3))
ORDER BY e.at, e.id
`

type ListEventsAfterParams struct {
	TaskID      pgtype.Text `json:"task_id"`
	WorkspaceID string      `json:"workspace_id"`
	ID          int64       `json:"id"`
}

func (q *Queries) ListEventsAfter(ctx context.Context, arg ListEventsAfterParams) ([]Event, error) {
	rows, err := q.db.Query(ctx, listEventsAfter, arg.TaskID, arg.WorkspaceID, arg.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Event{}
	for rows.Next() {
		var i Event
		if err := rows.Scan(
			&i.ID,
			&i.TaskID,
			&i.JobID,
			&i.Kind,
			&i.ActorID,
			&i.ActorRole,
			&i.PayloadJson,
			&i.At,
			&i.WorkspaceID,
		); err != nil {
			return nil, err
		}
		items = append(items, i)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

const listInterventions = `-- name: ListInterventions :many
SELECT i.id, i.task_id, i.job_id, i.actor_id, i.actor_role, i.action, i.reason_code, i.comment, i.at FROM interventions i
JOIN tasks t ON t.id = i.task_id
WHERE i.task_id = $1 AND t.workspace_id = $2
ORDER BY i.at, i.id
`

type ListInterventionsParams struct {
	TaskID      string `json:"task_id"`
	WorkspaceID string `json:"workspace_id"`
}

func (q *Queries) ListInterventions(ctx context.Context, arg ListInterventionsParams) ([]Intervention, error) {
	rows, err := q.db.Query(ctx, listInterventions, arg.TaskID, arg.WorkspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Intervention{}
	for rows.Next() {
		var i Intervention
		if err := rows.Scan(
			&i.ID,
			&i.TaskID,
			&i.JobID,
			&i.ActorID,
			&i.ActorRole,
			&i.Action,
			&i.ReasonCode,
			&i.Comment,
			&i.At,
		); err != nil {
			return nil, err
		}
		items = append(items, i)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

const listJobs = `-- name: ListJobs :many
SELECT j.id, j.task_id, j.stage, j.harness, j.model_tier, j.runner, j.pack_version, j.confinement_tier, j.cost_usd, j.tokens_in, j.tokens_out, j.state, j.started_at, j.ended_at, j.updated_at, j.auth_mode, j.cache_read_tokens, j.cache_write_tokens FROM jobs j
JOIN tasks t ON t.id = j.task_id
LEFT JOIN work_orders wo ON wo.job_id = j.id
WHERE j.task_id = $1 AND t.workspace_id = $2
ORDER BY COALESCE(j.started_at, wo.queue_entered_at), j.id
`

type ListJobsParams struct {
	TaskID      string `json:"task_id"`
	WorkspaceID string `json:"workspace_id"`
}

func (q *Queries) ListJobs(ctx context.Context, arg ListJobsParams) ([]Job, error) {
	rows, err := q.db.Query(ctx, listJobs, arg.TaskID, arg.WorkspaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Job{}
	for rows.Next() {
		var i Job
		if err := rows.Scan(
			&i.ID,
			&i.TaskID,
			&i.Stage,
			&i.Harness,
			&i.ModelTier,
			&i.Runner,
			&i.PackVersion,
			&i.ConfinementTier,
			&i.CostUsd,
			&i.TokensIn,
			&i.TokensOut,
			&i.State,
			&i.StartedAt,
			&i.EndedAt,
			&i.UpdatedAt,
			&i.AuthMode,
			&i.CacheReadTokens,
			&i.CacheWriteTokens,
		); err != nil {
			return nil, err
		}
		items = append(items, i)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

var countTaskOperationsTasks = `-- name: CountTaskOperationsTasks :one
SELECT count(*)::bigint
FROM tasks t
WHERE t.workspace_id = $1
  AND (cardinality($2::text[]) = 0 OR t.state = ANY($2::text[]))
  AND (cardinality($3::text[]) = 0 OR t.repo_name = ANY($3::text[]))
  AND ($4::text = '' OR
       strpos(lower(t.title), lower($4)) > 0 OR
       strpos(lower(t.id), lower($4)) > 0 OR
       strpos(lower(t.source), lower($4)) > 0 OR
       strpos(lower(t.branch), lower($4)) > 0)
  AND ($5::timestamptz IS NULL OR t.created_at >= $5)
  AND ($6::timestamptz IS NULL OR t.created_at < $6)
  AND (cardinality($7::text[]) = 0 OR EXISTS (
           SELECT 1 FROM unnest($7::text[]) AS wanted(document_id)
           WHERE (
               SELECT e.kind FROM events e
               WHERE e.workspace_id = t.workspace_id AND e.task_id = t.id
                 AND e.kind IN ('task.context_requirement_added', 'task.context_requirement_removed')
                 AND e.payload_json ->> 'id' = wanted.document_id
               ORDER BY e.at DESC, e.id DESC LIMIT 1
           ) = 'task.context_requirement_added'
       ))
  AND (cardinality($8::text[]) = 0 OR EXISTS (
           SELECT 1 FROM unnest($8::text[]) AS wanted(document_id)
           WHERE (
               SELECT e.kind FROM events e
               WHERE e.workspace_id = t.workspace_id AND e.task_id = t.id
                 AND e.kind IN ('task.context_design_added', 'task.context_design_removed')
                 AND e.payload_json ->> 'id' = wanted.document_id
               ORDER BY e.at DESC, e.id DESC LIMIT 1
           ) = 'task.context_design_added'
       ))
  AND ($9::text = '' OR
       ($9 = 'unassigned' AND t.assignee_user_id IS NULL AND t.assignee_companion_id IS NULL) OR
       ($9 <> 'unassigned' AND (t.assignee_user_id = $9 OR t.assignee_companion_id = $9)))
  AND ($10::timestamptz IS NULL OR t.last_event_at >= $10)
  AND ($11::timestamptz IS NULL OR t.last_event_at < $11)
  AND (NOT $12::boolean OR (
           t.state NOT IN ('merged', 'closed')
           AND NOT EXISTS (
               SELECT 1 FROM tasks child
               WHERE child.workspace_id = t.workspace_id AND child.parent_task_id = t.id
           )))
  AND (NOT $13::boolean OR NOT EXISTS (
           SELECT 1 FROM tasks child
           WHERE child.workspace_id = t.workspace_id AND child.parent_task_id = t.id
       ))
  AND (cardinality($14::text[]) = 0 OR t.plan_state = ANY($14::text[]))
  AND ($15::text = '' OR t.crate_id = $15::text)
  AND (NOT $16::boolean OR t.crate_id IS NULL)
` + staleTaskPredicate(17) + `
`

type CountTaskOperationsTasksParams struct {
	WorkspaceID        string             `json:"workspace_id"`
	TaskStates         []string           `json:"task_states"`
	Repositories       []string           `json:"repositories"`
	Search             string             `json:"search"`
	CreatedFrom        pgtype.Timestamptz `json:"created_from"`
	CreatedTo          pgtype.Timestamptz `json:"created_to"`
	ServesRequirements []string           `json:"serves_requirements"`
	GoverningDesigns   []string           `json:"governing_designs"`
	Assignee           string             `json:"assignee"`
	UpdatedFrom        pgtype.Timestamptz `json:"updated_from"`
	UpdatedTo          pgtype.Timestamptz `json:"updated_to"`
	OpenOnly           bool               `json:"open_only"`
	ExcludeAnchors     bool               `json:"exclude_anchors"`
	PlanStates         []string           `json:"plan_states"`
	Crate              string             `json:"crate"`
	NoCrate            bool               `json:"no_crate"`
	StaleOnly          bool               `json:"stale_only"`
}

func (q *Queries) CountTaskOperationsTasks(ctx context.Context, arg CountTaskOperationsTasksParams) (int64, error) {
	row := q.db.QueryRow(ctx, countTaskOperationsTasks,
		arg.WorkspaceID,
		arg.TaskStates,
		arg.Repositories,
		arg.Search,
		arg.CreatedFrom,
		arg.CreatedTo,
		arg.ServesRequirements,
		arg.GoverningDesigns,
		arg.Assignee,
		arg.UpdatedFrom,
		arg.UpdatedTo,
		arg.OpenOnly,
		arg.ExcludeAnchors,
		arg.PlanStates,
		arg.Crate,
		arg.NoCrate,
		arg.StaleOnly,
	)
	var column_1 int64
	err := row.Scan(&column_1)
	return column_1, err
}

const listTaskOperationsEvents = `-- name: ListTaskOperationsEvents :many
SELECT e.id, e.task_id, e.job_id, e.kind, e.actor_id, e.actor_role, e.payload_json, e.at, e.workspace_id
FROM events e
JOIN tasks t ON t.id = e.task_id
WHERE t.workspace_id = $1
  AND e.task_id = ANY($2::text[])
  AND e.kind IN (
    'task.context_requirement_added', 'task.context_requirement_removed',
    'task.context_design_added', 'task.context_design_removed',
    'task.state_changed'
  )
ORDER BY e.task_id, e.at, e.id
`

type ListTaskOperationsEventsParams struct {
	WorkspaceID string   `json:"workspace_id"`
	TaskIds     []string `json:"task_ids"`
}

func (q *Queries) ListTaskOperationsEvents(ctx context.Context, arg ListTaskOperationsEventsParams) ([]Event, error) {
	rows, err := q.db.Query(ctx, listTaskOperationsEvents, arg.WorkspaceID, arg.TaskIds)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Event{}
	for rows.Next() {
		var i Event
		if err := rows.Scan(
			&i.ID,
			&i.TaskID,
			&i.JobID,
			&i.Kind,
			&i.ActorID,
			&i.ActorRole,
			&i.PayloadJson,
			&i.At,
			&i.WorkspaceID,
		); err != nil {
			return nil, err
		}
		items = append(items, i)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

const listTaskOperationsLatestPlans = `-- name: ListTaskOperationsLatestPlans :many
SELECT DISTINCT ON (s.task_id) s.task_id, s.version, s.content, s.acceptance_count, s.acceptance, s.decomposition, s.approved, s.created_at, s.approved_at, s.agent, s.model, s.review_seats, s.origin, s.base_commit
FROM task_specs s
JOIN tasks t ON t.id = s.task_id
WHERE t.workspace_id = $1
  AND s.task_id = ANY($2::text[])
ORDER BY s.task_id, s.version DESC
`

type ListTaskOperationsLatestPlansParams struct {
	WorkspaceID string   `json:"workspace_id"`
	TaskIds     []string `json:"task_ids"`
}

func (q *Queries) ListTaskOperationsLatestPlans(ctx context.Context, arg ListTaskOperationsLatestPlansParams) ([]TaskSpec, error) {
	rows, err := q.db.Query(ctx, listTaskOperationsLatestPlans, arg.WorkspaceID, arg.TaskIds)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []TaskSpec{}
	for rows.Next() {
		var i TaskSpec
		if err := rows.Scan(
			&i.TaskID,
			&i.Version,
			&i.Content,
			&i.AcceptanceCount,
			&i.Acceptance,
			&i.Decomposition,
			&i.Approved,
			&i.CreatedAt,
			&i.ApprovedAt,
			&i.Agent,
			&i.Model,
			&i.ReviewSeats,
			&i.Origin,
			&i.BaseCommit,
		); err != nil {
			return nil, err
		}
		items = append(items, i)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

var listTaskOperationsTasks = `-- name: ListTaskOperationsTasks :many
SELECT t.id, t.workspace_id, t.source, t.title, t.body, t.class, t.escalation_level, t.repo_name, t.base_branch, t.branch, t.state, t.parent_task_id, t.created_at, t.updated_at, t.next_stage, t.recovery_stage, t.intake_key, t.mode, t.spec_approval, t.merge_approval, t.policy_version, t.setup_name, t.setup_contract, t.hold, t.reviewed_head_sha, t.approved_head_sha, t.approval_stale, t.refresh_baseline_sha, t.refresh_head_sha, t.refresh_review_scope, t.origin_spec_version, t.origin_sub_id, supersedes, superseded_by, intake_operator_direction, gate_kind, check_status_deadline, check_status_deadline_head, plan_state, crate_id, polish_pending, polish_fast_close_active, polish_fallback_delta, polish_baseline_sha, polish_head_sha, polish_round, polish_cited_paths,
       EXISTS (
           SELECT 1 FROM task_dependencies edge
           WHERE edge.workspace_id = t.workspace_id AND edge.task_id = t.id
       ) AS has_dependencies,
       EXISTS (
           SELECT 1 FROM tasks child
           WHERE child.workspace_id = t.workspace_id AND child.parent_task_id = t.id
       ) AS has_children
FROM tasks t
WHERE t.workspace_id = $1
  AND (cardinality($2::text[]) = 0 OR t.state = ANY($2::text[]))
  AND (cardinality($3::text[]) = 0 OR t.repo_name = ANY($3::text[]))
  AND ($4::text = '' OR
       strpos(lower(t.title), lower($4)) > 0 OR
       strpos(lower(t.id), lower($4)) > 0 OR
       strpos(lower(t.source), lower($4)) > 0 OR
       strpos(lower(t.branch), lower($4)) > 0)
  AND ($5::timestamptz IS NULL OR t.created_at >= $5)
  AND ($6::timestamptz IS NULL OR t.created_at < $6)
  AND (cardinality($7::text[]) = 0 OR EXISTS (
           SELECT 1 FROM unnest($7::text[]) AS wanted(document_id)
           WHERE (
               SELECT e.kind FROM events e
               WHERE e.workspace_id = t.workspace_id AND e.task_id = t.id
                 AND e.kind IN ('task.context_requirement_added', 'task.context_requirement_removed')
                 AND e.payload_json ->> 'id' = wanted.document_id
               ORDER BY e.at DESC, e.id DESC LIMIT 1
           ) = 'task.context_requirement_added'
       ))
  AND (cardinality($8::text[]) = 0 OR EXISTS (
           SELECT 1 FROM unnest($8::text[]) AS wanted(document_id)
           WHERE (
               SELECT e.kind FROM events e
               WHERE e.workspace_id = t.workspace_id AND e.task_id = t.id
                 AND e.kind IN ('task.context_design_added', 'task.context_design_removed')
                 AND e.payload_json ->> 'id' = wanted.document_id
               ORDER BY e.at DESC, e.id DESC LIMIT 1
           ) = 'task.context_design_added'
       ))
  AND ($9::text = '' OR
       ($9 = 'unassigned' AND t.assignee_user_id IS NULL AND t.assignee_companion_id IS NULL) OR
       ($9 <> 'unassigned' AND (t.assignee_user_id = $9 OR t.assignee_companion_id = $9)))
  AND ($10::timestamptz IS NULL OR t.last_event_at >= $10)
  AND ($11::timestamptz IS NULL OR t.last_event_at < $11)
  AND (NOT $14::boolean OR (
           t.state NOT IN ('merged', 'closed')
           AND NOT EXISTS (
               SELECT 1 FROM tasks child
               WHERE child.workspace_id = t.workspace_id AND child.parent_task_id = t.id
           )))
  AND (NOT $15::boolean OR NOT EXISTS (
           SELECT 1 FROM tasks child
           WHERE child.workspace_id = t.workspace_id AND child.parent_task_id = t.id
       ))
  AND (cardinality($16::text[]) = 0 OR t.plan_state = ANY($16::text[]))
  AND ($17::text = '' OR t.crate_id = $17::text)
  AND (NOT $18::boolean OR t.crate_id IS NULL)
` + staleTaskPredicate(19) + `
ORDER BY t.created_at DESC, t.id
LIMIT NULLIF($13::int, 0)
OFFSET $12::int
`

type ListTaskOperationsTasksParams struct {
	WorkspaceID        string             `json:"workspace_id"`
	TaskStates         []string           `json:"task_states"`
	Repositories       []string           `json:"repositories"`
	Search             string             `json:"search"`
	CreatedFrom        pgtype.Timestamptz `json:"created_from"`
	CreatedTo          pgtype.Timestamptz `json:"created_to"`
	ServesRequirements []string           `json:"serves_requirements"`
	GoverningDesigns   []string           `json:"governing_designs"`
	Assignee           string             `json:"assignee"`
	UpdatedFrom        pgtype.Timestamptz `json:"updated_from"`
	UpdatedTo          pgtype.Timestamptz `json:"updated_to"`
	PageOffset         int32              `json:"page_offset"`
	PageLimit          int32              `json:"page_limit"`
	OpenOnly           bool               `json:"open_only"`
	ExcludeAnchors     bool               `json:"exclude_anchors"`
	PlanStates         []string           `json:"plan_states"`
	Crate              string             `json:"crate"`
	NoCrate            bool               `json:"no_crate"`
	StaleOnly          bool               `json:"stale_only"`
}

type ListTaskOperationsTasksRow struct {
	Task            Task `json:"task"`
	HasDependencies bool `json:"has_dependencies"`
	HasChildren     bool `json:"has_children"`
}

// listTaskOperationsTasksForList omits the body while retaining frozen policy
// for next-action projections. Its predicate and order cannot drift from the
// whole-row read (component-web-task-surfaces invariant 15).
var listTaskOperationsTasksForList = strings.Replace(listTaskOperationsTasks, "t.title, t.body, t.class", "t.title, ''::text AS body, t.class", 1)

func (q *Queries) ListTaskOperationsTasks(ctx context.Context, arg ListTaskOperationsTasksParams) ([]ListTaskOperationsTasksRow, error) {
	return q.listTaskOperationsTasksRows(ctx, listTaskOperationsTasks, arg)
}

func (q *Queries) ListTaskOperationsTasksForList(ctx context.Context, arg ListTaskOperationsTasksParams) ([]ListTaskOperationsTasksRow, error) {
	return q.listTaskOperationsTasksRows(ctx, listTaskOperationsTasksForList, arg)
}

func (q *Queries) listTaskOperationsTasksRows(ctx context.Context, query string, arg ListTaskOperationsTasksParams) ([]ListTaskOperationsTasksRow, error) {
	rows, err := q.db.Query(ctx, query,
		arg.WorkspaceID,
		arg.TaskStates,
		arg.Repositories,
		arg.Search,
		arg.CreatedFrom,
		arg.CreatedTo,
		arg.ServesRequirements,
		arg.GoverningDesigns,
		arg.Assignee,
		arg.UpdatedFrom,
		arg.UpdatedTo,
		arg.PageOffset,
		arg.PageLimit,
		arg.OpenOnly,
		arg.ExcludeAnchors,
		arg.PlanStates,
		arg.Crate,
		arg.NoCrate,
		arg.StaleOnly,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []ListTaskOperationsTasksRow{}
	for rows.Next() {
		var i ListTaskOperationsTasksRow
		if err := rows.Scan(
			&i.Task.ID,
			&i.Task.WorkspaceID,
			&i.Task.Source,
			&i.Task.Title,
			&i.Task.Body,
			&i.Task.Class,
			&i.Task.EscalationLevel,
			&i.Task.RepoName,
			&i.Task.BaseBranch,
			&i.Task.Branch,
			&i.Task.State,
			&i.Task.ParentTaskID,
			&i.Task.CreatedAt,
			&i.Task.UpdatedAt,
			&i.Task.NextStage,
			&i.Task.RecoveryStage,
			&i.Task.IntakeKey,
			&i.Task.Mode,
			&i.Task.SpecApproval,
			&i.Task.MergeApproval,
			&i.Task.PolicyVersion,
			&i.Task.SetupName,
			&i.Task.SetupContract,
			&i.Task.Hold,
			&i.Task.ReviewedHeadSha,
			&i.Task.ApprovedHeadSha,
			&i.Task.ApprovalStale,
			&i.Task.RefreshBaselineSha,
			&i.Task.RefreshHeadSha,
			&i.Task.RefreshReviewScope,
			&i.Task.OriginSpecVersion,
			&i.Task.OriginSubID, &i.Task.Supersedes, &i.Task.SupersededBy, &i.Task.IntakeOperatorDirection,
			&i.Task.GateKind,
			&i.Task.CheckStatusDeadline,
			&i.Task.CheckStatusDeadlineHead,
			&i.Task.PlanState,
			&i.Task.CrateID,
			&i.Task.PolishPending,
			&i.Task.PolishFastCloseActive,
			&i.Task.PolishFallbackDelta,
			&i.Task.PolishBaselineSha,
			&i.Task.PolishHeadSha,
			&i.Task.PolishRound,
			&i.Task.PolishCitedPaths,
			&i.HasDependencies,
			&i.HasChildren,
		); err != nil {
			return nil, err
		}
		items = append(items, i)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

const listTasksSelect = `SELECT t.id, t.workspace_id, t.source, t.title, t.body, t.class, t.escalation_level, t.repo_name, t.base_branch, t.branch, t.state, t.parent_task_id, t.created_at, t.updated_at, t.next_stage, t.recovery_stage, t.intake_key, t.mode, t.spec_approval, t.merge_approval, t.policy_version, t.setup_name, t.setup_contract, t.hold, t.reviewed_head_sha, t.approved_head_sha, t.approval_stale, t.refresh_baseline_sha, t.refresh_head_sha, t.refresh_review_scope, t.origin_spec_version, t.origin_sub_id, supersedes, superseded_by, intake_operator_direction, gate_kind, check_status_deadline, check_status_deadline_head, plan_state, crate_id, polish_pending, polish_fast_close_active, polish_fallback_delta, polish_baseline_sha, polish_head_sha, polish_round, polish_cited_paths,
       EXISTS (
           SELECT 1 FROM task_dependencies edge
           WHERE edge.workspace_id = t.workspace_id AND edge.task_id = t.id
       ) AS has_dependencies,
       EXISTS (
           SELECT 1 FROM tasks child
           WHERE child.workspace_id = t.workspace_id AND child.parent_task_id = t.id
       ) AS has_children
FROM tasks t
`

const listTasks = `-- name: ListTasks :many
` + listTasksSelect + `WHERE t.workspace_id = $1
ORDER BY t.created_at DESC, t.id
`

type ListTasksRow struct {
	Task            Task `json:"task"`
	HasDependencies bool `json:"has_dependencies"`
	HasChildren     bool `json:"has_children"`
}

func (q *Queries) ListTasks(ctx context.Context, workspaceID string) ([]ListTasksRow, error) {
	return q.listTasksRows(ctx, listTasks, workspaceID)
}

func (q *Queries) listTasksRows(ctx context.Context, query string, args ...any) ([]ListTasksRow, error) {
	rows, err := q.db.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []ListTasksRow{}
	for rows.Next() {
		i, err := scanListTasksRow(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, i)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func scanListTasksRow(rows pgx.Rows) (ListTasksRow, error) {
	var i ListTasksRow
	if err := rows.Scan(
		&i.Task.ID,
		&i.Task.WorkspaceID,
		&i.Task.Source,
		&i.Task.Title,
		&i.Task.Body,
		&i.Task.Class,
		&i.Task.EscalationLevel,
		&i.Task.RepoName,
		&i.Task.BaseBranch,
		&i.Task.Branch,
		&i.Task.State,
		&i.Task.ParentTaskID,
		&i.Task.CreatedAt,
		&i.Task.UpdatedAt,
		&i.Task.NextStage,
		&i.Task.RecoveryStage,
		&i.Task.IntakeKey,
		&i.Task.Mode,
		&i.Task.SpecApproval,
		&i.Task.MergeApproval,
		&i.Task.PolicyVersion,
		&i.Task.SetupName,
		&i.Task.SetupContract,
		&i.Task.Hold,
		&i.Task.ReviewedHeadSha,
		&i.Task.ApprovedHeadSha,
		&i.Task.ApprovalStale,
		&i.Task.RefreshBaselineSha,
		&i.Task.RefreshHeadSha,
		&i.Task.RefreshReviewScope,
		&i.Task.OriginSpecVersion,
		&i.Task.OriginSubID, &i.Task.Supersedes, &i.Task.SupersededBy, &i.Task.IntakeOperatorDirection,
		&i.Task.GateKind,
		&i.Task.CheckStatusDeadline,
		&i.Task.CheckStatusDeadlineHead,
		&i.Task.PlanState,
		&i.Task.CrateID,
		&i.Task.PolishPending,
		&i.Task.PolishFastCloseActive,
		&i.Task.PolishFallbackDelta,
		&i.Task.PolishBaselineSha,
		&i.Task.PolishHeadSha,
		&i.Task.PolishRound,
		&i.Task.PolishCitedPaths,
		&i.HasDependencies,
		&i.HasChildren,
	); err != nil {
		return ListTasksRow{}, err
	}
	return i, nil
}

// blueprintFilter selects the workspace tasks that have a child in the same
// workspace.
const blueprintFilter = `WHERE t.workspace_id = $1 AND EXISTS (
    SELECT 1 FROM tasks anchored
    WHERE anchored.workspace_id = t.workspace_id AND anchored.parent_task_id = t.id
)
`

const countBlueprints = `-- name: CountBlueprints :one
SELECT COUNT(*) FROM tasks t
` + blueprintFilter

func (q *Queries) CountBlueprints(ctx context.Context, workspaceID string) (int64, error) {
	var count int64
	err := q.db.QueryRow(ctx, countBlueprints, workspaceID).Scan(&count)
	return count, err
}

const listBlueprintPage = `-- name: ListBlueprintPage :many
` + listTasksSelect + blueprintFilter + `ORDER BY t.created_at DESC, t.id
LIMIT $2 OFFSET $3
`

type ListBlueprintPageParams struct {
	WorkspaceID string `json:"workspace_id"`
	PageLimit   int32  `json:"page_limit"`
	PageOffset  int32  `json:"page_offset"`
}

// ListBlueprintPage returns ListTasks rows, one page of the blueprint anchors.
func (q *Queries) ListBlueprintPage(ctx context.Context, arg ListBlueprintPageParams) ([]ListTasksRow, error) {
	return q.listTasksRows(ctx, listBlueprintPage, arg.WorkspaceID, arg.PageLimit, arg.PageOffset)
}

const markTaskApprovalStale = `-- name: MarkTaskApprovalStale :one
UPDATE tasks
SET approved_head_sha = $1, approval_stale = true,
    refresh_baseline_sha = $1,
    refresh_head_sha = $2, reviewed_head_sha = $2,
    refresh_review_scope = $3, updated_at = now()
WHERE id = $4 AND workspace_id = $5
  AND NOT (approval_stale
    AND refresh_baseline_sha = $1
    AND refresh_head_sha = $2)
RETURNING id, workspace_id, source, title, body, class, escalation_level, repo_name, base_branch, branch, state, parent_task_id, created_at, updated_at, next_stage, recovery_stage, intake_key, mode, spec_approval, merge_approval, policy_version, setup_name, setup_contract, hold, reviewed_head_sha, approved_head_sha, approval_stale, refresh_baseline_sha, refresh_head_sha, refresh_review_scope, origin_spec_version, origin_sub_id, supersedes, superseded_by, intake_operator_direction, gate_kind, check_status_deadline, check_status_deadline_head, plan_state, crate_id
`

type MarkTaskApprovalStaleParams struct {
	ApprovedHeadSha    string `json:"approved_head_sha"`
	NewHeadSha         string `json:"new_head_sha"`
	RefreshReviewScope string `json:"refresh_review_scope"`
	ID                 string `json:"id"`
	WorkspaceID        string `json:"workspace_id"`
}

func (q *Queries) MarkTaskApprovalStale(ctx context.Context, arg MarkTaskApprovalStaleParams) (Task, error) {
	row := q.db.QueryRow(ctx, markTaskApprovalStale,
		arg.ApprovedHeadSha,
		arg.NewHeadSha,
		arg.RefreshReviewScope,
		arg.ID,
		arg.WorkspaceID,
	)
	var i Task
	err := row.Scan(
		&i.ID,
		&i.WorkspaceID,
		&i.Source,
		&i.Title,
		&i.Body,
		&i.Class,
		&i.EscalationLevel,
		&i.RepoName,
		&i.BaseBranch,
		&i.Branch,
		&i.State,
		&i.ParentTaskID,
		&i.CreatedAt,
		&i.UpdatedAt,
		&i.NextStage,
		&i.RecoveryStage,
		&i.IntakeKey,
		&i.Mode,
		&i.SpecApproval,
		&i.MergeApproval,
		&i.PolicyVersion,
		&i.SetupName,
		&i.SetupContract,
		&i.Hold,
		&i.ReviewedHeadSha,
		&i.ApprovedHeadSha,
		&i.ApprovalStale,
		&i.RefreshBaselineSha,
		&i.RefreshHeadSha,
		&i.RefreshReviewScope,
		&i.OriginSpecVersion,
		&i.OriginSubID, &i.Supersedes, &i.SupersededBy, &i.IntakeOperatorDirection,
		&i.GateKind,
		&i.CheckStatusDeadline,
		&i.CheckStatusDeadlineHead,
		&i.PlanState,
		&i.CrateID,
	)
	return i, err
}

const skipTaskRefresh = `-- name: SkipTaskRefresh :one
UPDATE tasks
SET reviewed_head_sha = $1, approved_head_sha = $1,
    approval_stale = false, refresh_baseline_sha = '', refresh_head_sha = '',
    refresh_review_scope = '', updated_at = now()
WHERE id = $2 AND workspace_id = $3
RETURNING id, workspace_id, source, title, body, class, escalation_level, repo_name, base_branch, branch, state, parent_task_id, created_at, updated_at, next_stage, recovery_stage, intake_key, mode, spec_approval, merge_approval, policy_version, setup_name, setup_contract, hold, reviewed_head_sha, approved_head_sha, approval_stale, refresh_baseline_sha, refresh_head_sha, refresh_review_scope, origin_spec_version, origin_sub_id, supersedes, superseded_by, intake_operator_direction, gate_kind, check_status_deadline, check_status_deadline_head, plan_state, crate_id
`

type SkipTaskRefreshParams struct {
	HeadSha     string `json:"head_sha"`
	ID          string `json:"id"`
	WorkspaceID string `json:"workspace_id"`
}

func (q *Queries) SkipTaskRefresh(ctx context.Context, arg SkipTaskRefreshParams) (Task, error) {
	row := q.db.QueryRow(ctx, skipTaskRefresh, arg.HeadSha, arg.ID, arg.WorkspaceID)
	var i Task
	err := row.Scan(
		&i.ID,
		&i.WorkspaceID,
		&i.Source,
		&i.Title,
		&i.Body,
		&i.Class,
		&i.EscalationLevel,
		&i.RepoName,
		&i.BaseBranch,
		&i.Branch,
		&i.State,
		&i.ParentTaskID,
		&i.CreatedAt,
		&i.UpdatedAt,
		&i.NextStage,
		&i.RecoveryStage,
		&i.IntakeKey,
		&i.Mode,
		&i.SpecApproval,
		&i.MergeApproval,
		&i.PolicyVersion,
		&i.SetupName,
		&i.SetupContract,
		&i.Hold,
		&i.ReviewedHeadSha,
		&i.ApprovedHeadSha,
		&i.ApprovalStale,
		&i.RefreshBaselineSha,
		&i.RefreshHeadSha,
		&i.RefreshReviewScope,
		&i.OriginSpecVersion,
		&i.OriginSubID, &i.Supersedes, &i.SupersededBy, &i.IntakeOperatorDirection,
		&i.GateKind,
		&i.CheckStatusDeadline,
		&i.CheckStatusDeadlineHead,
		&i.PlanState,
		&i.CrateID,
	)
	return i, err
}

const updateJob = `-- name: UpdateJob :one
UPDATE jobs
SET stage = $2,
    harness = $3,
    model_tier = $4,
    auth_mode = $5,
    runner = $6,
    pack_version = $7,
    confinement_tier = $8,
    cost_usd = $9,
    tokens_in = $10,
    tokens_out = $11,
    state = $12,
    started_at = $13,
    ended_at = $14,
    cache_read_tokens = $16,
    cache_write_tokens = $17,
    updated_at = now()
WHERE jobs.id = $1
  AND EXISTS (
      SELECT 1 FROM tasks t
      WHERE t.id = jobs.task_id AND t.workspace_id = $15
  )
RETURNING jobs.id, jobs.task_id, jobs.stage, jobs.harness, jobs.model_tier, jobs.runner, jobs.pack_version, jobs.confinement_tier, jobs.cost_usd, jobs.tokens_in, jobs.tokens_out, jobs.state, jobs.started_at, jobs.ended_at, jobs.updated_at, jobs.auth_mode, jobs.cache_read_tokens, jobs.cache_write_tokens
`

type UpdateJobParams struct {
	ID               string             `json:"id"`
	Stage            string             `json:"stage"`
	Harness          string             `json:"harness"`
	ModelTier        string             `json:"model_tier"`
	AuthMode         string             `json:"auth_mode"`
	Runner           string             `json:"runner"`
	PackVersion      string             `json:"pack_version"`
	ConfinementTier  string             `json:"confinement_tier"`
	CostUsd          pgtype.Float8      `json:"cost_usd"`
	TokensIn         int64              `json:"tokens_in"`
	TokensOut        int64              `json:"tokens_out"`
	State            string             `json:"state"`
	StartedAt        pgtype.Timestamptz `json:"started_at"`
	EndedAt          pgtype.Timestamptz `json:"ended_at"`
	WorkspaceID      string             `json:"workspace_id"`
	CacheReadTokens  int64              `json:"cache_read_tokens"`
	CacheWriteTokens int64              `json:"cache_write_tokens"`
}

func (q *Queries) UpdateJob(ctx context.Context, arg UpdateJobParams) (Job, error) {
	row := q.db.QueryRow(ctx, updateJob,
		arg.ID,
		arg.Stage,
		arg.Harness,
		arg.ModelTier,
		arg.AuthMode,
		arg.Runner,
		arg.PackVersion,
		arg.ConfinementTier,
		arg.CostUsd,
		arg.TokensIn,
		arg.TokensOut,
		arg.State,
		arg.StartedAt,
		arg.EndedAt,
		arg.WorkspaceID,
		arg.CacheReadTokens,
		arg.CacheWriteTokens,
	)
	var i Job
	err := row.Scan(
		&i.ID,
		&i.TaskID,
		&i.Stage,
		&i.Harness,
		&i.ModelTier,
		&i.Runner,
		&i.PackVersion,
		&i.ConfinementTier,
		&i.CostUsd,
		&i.TokensIn,
		&i.TokensOut,
		&i.State,
		&i.StartedAt,
		&i.EndedAt,
		&i.UpdatedAt,
		&i.AuthMode,
		&i.CacheReadTokens,
		&i.CacheWriteTokens,
	)
	return i, err
}

const updateTaskClassification = `-- name: UpdateTaskClassification :one
UPDATE tasks
SET class = $1, updated_at = now()
WHERE id = $2
  AND workspace_id = $3
RETURNING id, workspace_id, source, title, body, class, escalation_level, repo_name, base_branch, branch, state, parent_task_id, created_at, updated_at, next_stage, recovery_stage, intake_key, mode, spec_approval, merge_approval, policy_version, setup_name, setup_contract, hold, reviewed_head_sha, approved_head_sha, approval_stale, refresh_baseline_sha, refresh_head_sha, refresh_review_scope, origin_spec_version, origin_sub_id, supersedes, superseded_by, intake_operator_direction, gate_kind, check_status_deadline, check_status_deadline_head, plan_state, crate_id
`

type UpdateTaskClassificationParams struct {
	Class       string `json:"class"`
	ID          string `json:"id"`
	WorkspaceID string `json:"workspace_id"`
}

func (q *Queries) UpdateTaskClassification(ctx context.Context, arg UpdateTaskClassificationParams) (Task, error) {
	row := q.db.QueryRow(ctx, updateTaskClassification, arg.Class, arg.ID, arg.WorkspaceID)
	var i Task
	err := row.Scan(
		&i.ID,
		&i.WorkspaceID,
		&i.Source,
		&i.Title,
		&i.Body,
		&i.Class,
		&i.EscalationLevel,
		&i.RepoName,
		&i.BaseBranch,
		&i.Branch,
		&i.State,
		&i.ParentTaskID,
		&i.CreatedAt,
		&i.UpdatedAt,
		&i.NextStage,
		&i.RecoveryStage,
		&i.IntakeKey,
		&i.Mode,
		&i.SpecApproval,
		&i.MergeApproval,
		&i.PolicyVersion,
		&i.SetupName,
		&i.SetupContract,
		&i.Hold,
		&i.ReviewedHeadSha,
		&i.ApprovedHeadSha,
		&i.ApprovalStale,
		&i.RefreshBaselineSha,
		&i.RefreshHeadSha,
		&i.RefreshReviewScope,
		&i.OriginSpecVersion,
		&i.OriginSubID, &i.Supersedes, &i.SupersededBy, &i.IntakeOperatorDirection,
		&i.GateKind,
		&i.CheckStatusDeadline,
		&i.CheckStatusDeadlineHead,
		&i.PlanState,
		&i.CrateID,
	)
	return i, err
}

const updateTaskAssignee = `-- name: UpdateTaskAssignee :one
UPDATE tasks
SET assignee_user_id = $1, assignee_companion_id = $2, updated_at = now()
WHERE id = $3
  AND workspace_id = $4
RETURNING id, workspace_id, source, title, body, class, escalation_level, repo_name, base_branch, branch, state, parent_task_id, created_at, updated_at, next_stage, recovery_stage, intake_key, mode, spec_approval, merge_approval, policy_version, setup_name, setup_contract, hold, reviewed_head_sha, approved_head_sha, approval_stale, refresh_baseline_sha, refresh_head_sha, refresh_review_scope, origin_spec_version, origin_sub_id, supersedes, superseded_by, intake_operator_direction, assignee_user_id, gate_kind, check_status_deadline, check_status_deadline_head, plan_state, crate_id, assignee_companion_id
`

type UpdateTaskAssigneeParams struct {
	AssigneeUserID      pgtype.Text `json:"assignee_user_id"`
	AssigneeCompanionID pgtype.Text `json:"assignee_companion_id"`
	ID                  string      `json:"id"`
	WorkspaceID         string      `json:"workspace_id"`
}

func (q *Queries) UpdateTaskAssignee(ctx context.Context, arg UpdateTaskAssigneeParams) (Task, error) {
	row := q.db.QueryRow(ctx, updateTaskAssignee, arg.AssigneeUserID, arg.AssigneeCompanionID, arg.ID, arg.WorkspaceID)
	var i Task
	err := row.Scan(
		&i.ID, &i.WorkspaceID, &i.Source, &i.Title, &i.Body, &i.Class,
		&i.EscalationLevel, &i.RepoName, &i.BaseBranch, &i.Branch, &i.State,
		&i.ParentTaskID, &i.CreatedAt, &i.UpdatedAt, &i.NextStage,
		&i.RecoveryStage, &i.IntakeKey, &i.Mode,
		&i.SpecApproval, &i.MergeApproval, &i.PolicyVersion, &i.SetupName,
		&i.SetupContract, &i.Hold, &i.ReviewedHeadSha, &i.ApprovedHeadSha,
		&i.ApprovalStale, &i.RefreshBaselineSha, &i.RefreshHeadSha,
		&i.RefreshReviewScope, &i.OriginSpecVersion, &i.OriginSubID, &i.Supersedes, &i.SupersededBy, &i.IntakeOperatorDirection,
		&i.AssigneeUserID,
		&i.GateKind,
		&i.CheckStatusDeadline,
		&i.CheckStatusDeadlineHead,
		&i.PlanState,
		&i.CrateID,
		&i.AssigneeCompanionID,
	)
	return i, err
}

const updateTaskState = `-- name: UpdateTaskState :one
UPDATE tasks
SET state = $1, gate_kind = $2, updated_at = now()
WHERE id = $3
  AND workspace_id = $4
  AND state = $5
RETURNING id, workspace_id, source, title, body, class, escalation_level, repo_name, base_branch, branch, state, parent_task_id, created_at, updated_at, next_stage, recovery_stage, intake_key, mode, spec_approval, merge_approval, policy_version, setup_name, setup_contract, hold, reviewed_head_sha, approved_head_sha, approval_stale, refresh_baseline_sha, refresh_head_sha, refresh_review_scope, origin_spec_version, origin_sub_id, supersedes, superseded_by, intake_operator_direction, gate_kind, check_status_deadline, check_status_deadline_head, plan_state, crate_id
`

type UpdateTaskStateParams struct {
	State         string `json:"state"`
	GateKind      string `json:"gate_kind"`
	ID            string `json:"id"`
	WorkspaceID   string `json:"workspace_id"`
	ExpectedState string `json:"expected_state"`
}

func (q *Queries) UpdateTaskState(ctx context.Context, arg UpdateTaskStateParams) (Task, error) {
	row := q.db.QueryRow(ctx, updateTaskState, arg.State, arg.GateKind, arg.ID, arg.WorkspaceID, arg.ExpectedState)
	var i Task
	err := row.Scan(
		&i.ID,
		&i.WorkspaceID,
		&i.Source,
		&i.Title,
		&i.Body,
		&i.Class,
		&i.EscalationLevel,
		&i.RepoName,
		&i.BaseBranch,
		&i.Branch,
		&i.State,
		&i.ParentTaskID,
		&i.CreatedAt,
		&i.UpdatedAt,
		&i.NextStage,
		&i.RecoveryStage,
		&i.IntakeKey,
		&i.Mode,
		&i.SpecApproval,
		&i.MergeApproval,
		&i.PolicyVersion,
		&i.SetupName,
		&i.SetupContract,
		&i.Hold,
		&i.ReviewedHeadSha,
		&i.ApprovedHeadSha,
		&i.ApprovalStale,
		&i.RefreshBaselineSha,
		&i.RefreshHeadSha,
		&i.RefreshReviewScope,
		&i.OriginSpecVersion,
		&i.OriginSubID, &i.Supersedes, &i.SupersededBy, &i.IntakeOperatorDirection,
		&i.GateKind,
		&i.CheckStatusDeadline,
		&i.CheckStatusDeadlineHead,
		&i.PlanState,
		&i.CrateID,
	)
	return i, err
}

const updateTaskTransition = `-- name: UpdateTaskTransition :one
UPDATE tasks
SET state = $1,
    next_stage = $2,
    recovery_stage = $3,
    gate_kind = $4,
    updated_at = now()
WHERE id = $5
  AND workspace_id = $6
  AND state = $7
RETURNING id, workspace_id, source, title, body, class, escalation_level, repo_name, base_branch, branch, state, parent_task_id, created_at, updated_at, next_stage, recovery_stage, intake_key, mode, spec_approval, merge_approval, policy_version, setup_name, setup_contract, hold, reviewed_head_sha, approved_head_sha, approval_stale, refresh_baseline_sha, refresh_head_sha, refresh_review_scope, origin_spec_version, origin_sub_id, supersedes, superseded_by, intake_operator_direction, gate_kind, check_status_deadline, check_status_deadline_head, plan_state, crate_id
`

type UpdateTaskTransitionParams struct {
	State         string `json:"state"`
	NextStage     string `json:"next_stage"`
	RecoveryStage string `json:"recovery_stage"`
	GateKind      string `json:"gate_kind"`
	ID            string `json:"id"`
	WorkspaceID   string `json:"workspace_id"`
	ExpectedState string `json:"expected_state"`
}

func (q *Queries) UpdateTaskTransition(ctx context.Context, arg UpdateTaskTransitionParams) (Task, error) {
	row := q.db.QueryRow(ctx, updateTaskTransition,
		arg.State,
		arg.NextStage,
		arg.RecoveryStage,
		arg.GateKind,
		arg.ID,
		arg.WorkspaceID,
		arg.ExpectedState,
	)
	var i Task
	err := row.Scan(
		&i.ID,
		&i.WorkspaceID,
		&i.Source,
		&i.Title,
		&i.Body,
		&i.Class,
		&i.EscalationLevel,
		&i.RepoName,
		&i.BaseBranch,
		&i.Branch,
		&i.State,
		&i.ParentTaskID,
		&i.CreatedAt,
		&i.UpdatedAt,
		&i.NextStage,
		&i.RecoveryStage,
		&i.IntakeKey,
		&i.Mode,
		&i.SpecApproval,
		&i.MergeApproval,
		&i.PolicyVersion,
		&i.SetupName,
		&i.SetupContract,
		&i.Hold,
		&i.ReviewedHeadSha,
		&i.ApprovedHeadSha,
		&i.ApprovalStale,
		&i.RefreshBaselineSha,
		&i.RefreshHeadSha,
		&i.RefreshReviewScope,
		&i.OriginSpecVersion,
		&i.OriginSubID, &i.Supersedes, &i.SupersededBy, &i.IntakeOperatorDirection,
		&i.GateKind,
		&i.CheckStatusDeadline,
		&i.CheckStatusDeadlineHead,
		&i.PlanState,
		&i.CrateID,
	)
	return i, err
}

const updateWorkspaceConfig = `-- name: UpdateWorkspaceConfig :one
UPDATE workspaces
SET config_yaml = $1,
    config_version = config_version + 1
WHERE id = $2
  AND config_version = $3
RETURNING id, name, config_yaml, created_at, config_version
`

type UpdateWorkspaceConfigParams struct {
	ConfigYaml      string `json:"config_yaml"`
	ID              string `json:"id"`
	ExpectedVersion int64  `json:"expected_version"`
}

func (q *Queries) UpdateWorkspaceConfig(ctx context.Context, arg UpdateWorkspaceConfigParams) (Workspace, error) {
	row := q.db.QueryRow(ctx, updateWorkspaceConfig, arg.ConfigYaml, arg.ID, arg.ExpectedVersion)
	var i Workspace
	err := row.Scan(
		&i.ID,
		&i.Name,
		&i.ConfigYaml,
		&i.CreatedAt,
		&i.ConfigVersion,
	)
	return i, err
}

const upsertRepo = `-- name: UpsertRepo :exec
INSERT INTO repos (workspace_id, name, url, github_slug, default_base, devcontainer_path, install_conveyor)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (workspace_id, name) DO UPDATE
SET url = EXCLUDED.url,
    github_slug = EXCLUDED.github_slug,
    default_base = EXCLUDED.default_base,
    devcontainer_path = EXCLUDED.devcontainer_path,
    install_conveyor = EXCLUDED.install_conveyor
`

type UpsertRepoParams struct {
	InstallConveyor  bool   `json:"install_conveyor"`
	WorkspaceID      string `json:"workspace_id"`
	Name             string `json:"name"`
	Url              string `json:"url"`
	GithubSlug       string `json:"github_slug"`
	DefaultBase      string `json:"default_base"`
	DevcontainerPath string `json:"devcontainer_path"`
}

func (q *Queries) UpsertRepo(ctx context.Context, arg UpsertRepoParams) error {
	_, err := q.db.Exec(ctx, upsertRepo,
		arg.WorkspaceID,
		arg.Name,
		arg.Url,
		arg.GithubSlug,
		arg.DefaultBase,
		arg.DevcontainerPath,
		arg.InstallConveyor,
	)
	return err
}

const upsertTranscript = `-- name: UpsertTranscript :one
INSERT INTO transcripts (job_id, uri, redaction_stats, created_at)
VALUES ($1, $2, $3, $4)
ON CONFLICT (job_id) DO UPDATE
SET uri = EXCLUDED.uri,
    redaction_stats = EXCLUDED.redaction_stats
RETURNING job_id, uri, redaction_stats, created_at
`

type UpsertTranscriptParams struct {
	JobID          string             `json:"job_id"`
	Uri            string             `json:"uri"`
	RedactionStats []byte             `json:"redaction_stats"`
	CreatedAt      pgtype.Timestamptz `json:"created_at"`
}

func (q *Queries) UpsertTranscript(ctx context.Context, arg UpsertTranscriptParams) (Transcript, error) {
	row := q.db.QueryRow(ctx, upsertTranscript,
		arg.JobID,
		arg.Uri,
		arg.RedactionStats,
		arg.CreatedAt,
	)
	var i Transcript
	err := row.Scan(
		&i.JobID,
		&i.Uri,
		&i.RedactionStats,
		&i.CreatedAt,
	)
	return i, err
}

const countUsers = `-- name: CountUsers :one
SELECT count(*)::bigint FROM users
`

func (q *Queries) CountUsers(ctx context.Context) (int64, error) {
	row := q.db.QueryRow(ctx, countUsers)
	var count int64
	err := row.Scan(&count)
	return count, err
}

const updateDeploymentOrgName = `-- name: UpdateDeploymentOrgName :one
UPDATE orgs SET name = $1 WHERE singleton = true
RETURNING id, name, singleton, created_at
`

func (q *Queries) UpdateDeploymentOrgName(ctx context.Context, name string) (Org, error) {
	row := q.db.QueryRow(ctx, updateDeploymentOrgName, name)
	var item Org
	err := row.Scan(&item.ID, &item.Name, &item.Singleton, &item.CreatedAt)
	return item, err
}

type InsertIdentityUserParams struct {
	ID          string `json:"id"`
	Email       string `json:"email"`
	DisplayName string `json:"display_name"`
}

const getIdentityUser = `-- name: GetIdentityUser :one
SELECT id, email, display_name, status, created_at FROM users WHERE id = $1
`

func (q *Queries) GetIdentityUser(ctx context.Context, id string) (User, error) {
	row := q.db.QueryRow(ctx, getIdentityUser, id)
	var item User
	err := row.Scan(&item.ID, &item.Email, &item.DisplayName, &item.Status, &item.CreatedAt)
	return item, err
}

const insertIdentityUser = `-- name: InsertIdentityUser :one
INSERT INTO users (id, email, display_name, status)
VALUES ($1, $2, $3, 'active')
RETURNING id, email, display_name, status, created_at
`

func (q *Queries) InsertIdentityUser(ctx context.Context, arg InsertIdentityUserParams) (User, error) {
	row := q.db.QueryRow(ctx, insertIdentityUser, arg.ID, arg.Email, arg.DisplayName)
	var item User
	err := row.Scan(&item.ID, &item.Email, &item.DisplayName, &item.Status, &item.CreatedAt)
	return item, err
}

type InsertUserTokenParams struct {
	ID        string `json:"id"`
	UserID    string `json:"user_id"`
	Label     string `json:"label"`
	TokenHash []byte `json:"token_hash"`
	Kind      string `json:"kind"`
	Scope     string `json:"scope"`
}

const insertUserToken = `-- name: InsertUserToken :one
INSERT INTO user_tokens (id, user_id, label, token_hash, kind, scope, deployment_credential)
VALUES ($1, $2, $3, $4, $5, $6, false)
RETURNING id, user_id, label, token_hash, kind, scope, last_used_at, revoked_at, created_at
`

func (q *Queries) InsertUserToken(ctx context.Context, arg InsertUserTokenParams) (UserToken, error) {
	row := q.db.QueryRow(ctx, insertUserToken, arg.ID, arg.UserID, arg.Label, arg.TokenHash, arg.Kind, arg.Scope)
	var item UserToken
	err := row.Scan(&item.ID, &item.UserID, &item.Label, &item.TokenHash, &item.Kind, &item.Scope, &item.LastUsedAt, &item.RevokedAt, &item.CreatedAt)
	return item, err
}

type InsertDeploymentCredentialParams struct {
	ID        string `json:"id"`
	UserID    string `json:"user_id"`
	Label     string `json:"label"`
	TokenHash []byte `json:"token_hash"`
	Kind      string `json:"kind"`
	Scope     string `json:"scope"`
}

const insertDeploymentCredential = `-- name: InsertDeploymentCredential :one
INSERT INTO user_tokens (id, user_id, label, token_hash, kind, scope, deployment_credential)
VALUES ($1, $2, $3, $4, $5, $6, true)
RETURNING id, user_id, label, token_hash, kind, scope, last_used_at, revoked_at, created_at
`

func (q *Queries) InsertDeploymentCredential(ctx context.Context, arg InsertDeploymentCredentialParams) (UserToken, error) {
	row := q.db.QueryRow(ctx, insertDeploymentCredential, arg.ID, arg.UserID, arg.Label, arg.TokenHash, arg.Kind, arg.Scope)
	var item UserToken
	err := row.Scan(&item.ID, &item.UserID, &item.Label, &item.TokenHash, &item.Kind, &item.Scope, &item.LastUsedAt, &item.RevokedAt, &item.CreatedAt)
	return item, err
}

const revokeUserToken = `-- name: RevokeUserToken :one
UPDATE user_tokens SET revoked_at = COALESCE(revoked_at, now())
WHERE id = $1 AND kind = 'user'
RETURNING id, user_id, label, token_hash, kind, scope, last_used_at, revoked_at, created_at
`

func (q *Queries) RevokeUserToken(ctx context.Context, id string) (UserToken, error) {
	row := q.db.QueryRow(ctx, revokeUserToken, id)
	var item UserToken
	err := row.Scan(&item.ID, &item.UserID, &item.Label, &item.TokenHash, &item.Kind, &item.Scope, &item.LastUsedAt, &item.RevokedAt, &item.CreatedAt)
	return item, err
}

const listOwnUserTokens = `-- name: ListOwnUserTokens :many
SELECT id, user_id, label, deployment_credential,
       last_used_at, revoked_at, created_at
FROM user_tokens
WHERE user_id = $1 AND kind = 'user'
ORDER BY created_at DESC, id
`

type ListOwnUserTokensRow struct {
	ID                   string             `json:"id"`
	UserID               string             `json:"user_id"`
	Label                string             `json:"label"`
	DeploymentCredential bool               `json:"deployment_credential"`
	LastUsedAt           pgtype.Timestamptz `json:"last_used_at"`
	RevokedAt            pgtype.Timestamptz `json:"revoked_at"`
	CreatedAt            pgtype.Timestamptz `json:"created_at"`
}

func (q *Queries) ListOwnUserTokens(ctx context.Context, userID string) ([]ListOwnUserTokensRow, error) {
	rows, err := q.db.Query(ctx, listOwnUserTokens, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []ListOwnUserTokensRow{}
	for rows.Next() {
		var i ListOwnUserTokensRow
		if err := rows.Scan(
			&i.ID,
			&i.UserID,
			&i.Label,
			&i.DeploymentCredential,
			&i.LastUsedAt,
			&i.RevokedAt,
			&i.CreatedAt,
		); err != nil {
			return nil, err
		}
		items = append(items, i)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

const revokeOwnUserToken = `-- name: RevokeOwnUserToken :one
UPDATE user_tokens SET revoked_at = COALESCE(revoked_at, now())
WHERE id = $1 AND user_id = $2 AND kind = 'user'
RETURNING id, user_id, label, token_hash, kind, scope, last_used_at, revoked_at, created_at
`

type RevokeOwnUserTokenParams struct {
	ID     string `json:"id"`
	UserID string `json:"user_id"`
}

func (q *Queries) RevokeOwnUserToken(ctx context.Context, arg RevokeOwnUserTokenParams) (UserToken, error) {
	row := q.db.QueryRow(ctx, revokeOwnUserToken, arg.ID, arg.UserID)
	var item UserToken
	err := row.Scan(&item.ID, &item.UserID, &item.Label, &item.TokenHash, &item.Kind, &item.Scope, &item.LastUsedAt, &item.RevokedAt, &item.CreatedAt)
	return item, err
}

const deactivateIdentityUser = `-- name: DeactivateIdentityUser :one
UPDATE users SET status = 'deactivated' WHERE id = $1
RETURNING id, email, display_name, status, created_at
`

func (q *Queries) DeactivateIdentityUser(ctx context.Context, id string) (User, error) {
	row := q.db.QueryRow(ctx, deactivateIdentityUser, id)
	var item User
	err := row.Scan(&item.ID, &item.Email, &item.DisplayName, &item.Status, &item.CreatedAt)
	return item, err
}

// Verification record bindings (component-verification-evidence) are hand-maintained; the table allowlist is never caller SQL.
func verificationTable(table string) bool {
	switch table {
	case "verification_contexts", "verification_selections", "verification_obligations", "verification_attempts", "verification_operations", "verification_evidence", "verification_evidence_links", "verification_publications", "verification_upload_chunks":
		return true
	}
	return false
}

// ListVerificationRecords reads one task's rows of the named tables. The
// predicate is task-scoped for every table, so a read's bytes never grow with
// another task's verification rows (component-persistence, Metrics and database
// read accounting).
func (q *Queries) ListVerificationRecords(ctx context.Context, workspaceID, taskID string, tables []string) ([]VerificationRecord, error) {
	var out []VerificationRecord
	for _, table := range tables {
		if !verificationTable(table) {
			return nil, fmt.Errorf("invalid verification table")
		}
		rows, err := q.db.Query(ctx, "SELECT id,task_id,context_id,run_id,logical_key,key_hash,state,body,expires_at FROM "+table+" WHERE workspace_id=$1 AND task_id=$2 ORDER BY id", workspaceID, taskID)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			v := VerificationRecord{Table: table, WorkspaceID: workspaceID}
			if err = rows.Scan(&v.ID, &v.TaskID, &v.ContextID, &v.RunID, &v.LogicalKey, &v.KeyHash, &v.State, &v.Body, &v.ExpiresAt); err != nil {
				rows.Close()
				return nil, err
			}
			out = append(out, v)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
func (q *Queries) PutVerificationRecord(ctx context.Context, v VerificationRecord) error {
	if !verificationTable(v.Table) {
		return fmt.Errorf("invalid verification table")
	}
	suffix := ""
	switch v.Table {
	case "verification_contexts", "verification_attempts", "verification_operations":
		suffix = " ON CONFLICT(workspace_id,id) DO UPDATE SET state=EXCLUDED.state,body=EXCLUDED.body"
	}
	_, err := q.db.Exec(ctx, "INSERT INTO "+v.Table+" (workspace_id,id,task_id,context_id,run_id,logical_key,key_hash,state,body,expires_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)"+suffix, v.WorkspaceID, v.ID, v.TaskID, v.ContextID, v.RunID, v.LogicalKey, v.KeyHash, v.State, v.Body, v.ExpiresAt)
	return err
}
func (q *Queries) DeleteVerificationChunk(ctx context.Context, workspaceID, id string) error {
	_, err := q.db.Exec(ctx, "DELETE FROM verification_upload_chunks WHERE workspace_id=$1 AND id=$2", workspaceID, id)
	return err
}

func (q *Queries) PutVerificationPublicationDelivery(ctx context.Context, r VerificationPublicationDeliveryRecord) error {
	_, err := q.db.Exec(ctx, `INSERT INTO verification_publication_deliveries(workspace_id,id,task_id,context_id,source_publication_id,pr_key,generation,state,body,next_attempt_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) ON CONFLICT(workspace_id,id) DO UPDATE SET state=EXCLUDED.state,body=EXCLUDED.body,next_attempt_at=EXCLUDED.next_attempt_at WHERE verification_publication_deliveries.task_id=EXCLUDED.task_id AND verification_publication_deliveries.context_id=EXCLUDED.context_id AND verification_publication_deliveries.source_publication_id=EXCLUDED.source_publication_id AND verification_publication_deliveries.pr_key=EXCLUDED.pr_key AND verification_publication_deliveries.generation=EXCLUDED.generation`, r.WorkspaceID, r.ID, r.TaskID, r.ContextID, r.SourcePublicationID, r.PRKey, r.Generation, r.State, r.Body, r.NextAttemptAt)
	return err
}
func (q *Queries) ListVerificationPublicationDeliveries(ctx context.Context, ws, key string) ([]VerificationPublicationDeliveryRecord, error) {
	rows, err := q.db.Query(ctx, `SELECT workspace_id,id,task_id,context_id,source_publication_id,pr_key,generation,state,body FROM verification_publication_deliveries WHERE workspace_id=$1 AND pr_key=$2 ORDER BY generation`, ws, key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []VerificationPublicationDeliveryRecord
	for rows.Next() {
		var r VerificationPublicationDeliveryRecord
		if err = rows.Scan(&r.WorkspaceID, &r.ID, &r.TaskID, &r.ContextID, &r.SourcePublicationID, &r.PRKey, &r.Generation, &r.State, &r.Body); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// LatestVerificationPublicationDelivery reads the newest generation of one
// pull-request key: the row a delivery command advances, without the whole
// generation history (component-persistence, Metrics and database read
// accounting).
func (q *Queries) LatestVerificationPublicationDelivery(ctx context.Context, workspaceID, prKey string) (VerificationPublicationDeliveryRecord, bool, error) {
	var r VerificationPublicationDeliveryRecord
	err := q.db.QueryRow(ctx, `SELECT workspace_id,id,task_id,context_id,source_publication_id,pr_key,generation,state,body FROM verification_publication_deliveries WHERE workspace_id=$1 AND pr_key=$2 AND state<>'superseded' ORDER BY generation DESC LIMIT 1`, workspaceID, prKey).Scan(&r.WorkspaceID, &r.ID, &r.TaskID, &r.ContextID, &r.SourcePublicationID, &r.PRKey, &r.Generation, &r.State, &r.Body)
	if errors.Is(err, pgx.ErrNoRows) {
		return VerificationPublicationDeliveryRecord{}, false, nil
	}
	if err != nil {
		return VerificationPublicationDeliveryRecord{}, false, err
	}
	return r, true, nil
}

// VerificationOperationByKeyHash reads the operation that owns a logical key
// anywhere in the workspace. Registration uses it instead of a workspace-wide
// operation read (component-verification-service).
func (q *Queries) VerificationOperationByKeyHash(ctx context.Context, workspaceID, keyHash string) (VerificationRecord, bool, error) {
	var v VerificationRecord
	err := q.db.QueryRow(ctx, `SELECT id,task_id,context_id,run_id,logical_key,key_hash,state,body,expires_at FROM verification_operations WHERE workspace_id=$1 AND key_hash=$2 LIMIT 1`, workspaceID, keyHash).Scan(&v.ID, &v.TaskID, &v.ContextID, &v.RunID, &v.LogicalKey, &v.KeyHash, &v.State, &v.Body, &v.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return VerificationRecord{}, false, nil
	}
	if err != nil {
		return VerificationRecord{}, false, err
	}
	v.Table, v.WorkspaceID = "verification_operations", workspaceID
	return v, true, nil
}

// ForeignVerificationRecord is another task's verification operation with the
// state of the task that owns it (component-verification-service).
type ForeignVerificationRecord struct {
	VerificationRecord
	OwnerTaskState string
}

// UnresolvedVerificationOperations reads the operations another task holds that
// are unresolved for one subject, step, and target: changing the source cannot
// hide an unresolved external action (component-verification-service). Each
// record carries its owning task's state, joined by the task row's key; the
// state is empty when that row is missing.
func (q *Queries) UnresolvedVerificationOperations(ctx context.Context, workspaceID, taskID, subjectKey, stepID, target string) ([]ForeignVerificationRecord, error) {
	rows, err := q.db.Query(ctx, `SELECT o.id,o.task_id,o.context_id,o.run_id,o.logical_key,o.key_hash,o.state,o.body,o.expires_at,COALESCE(t.state,'') FROM verification_operations o LEFT JOIN tasks t ON t.workspace_id=o.workspace_id AND t.id=o.task_id WHERE o.workspace_id=$1 AND o.task_id<>$2 AND o.state NOT IN ('applied','not_applied','completed') AND o.body::jsonb->>'SubjectKey'=$3 AND o.body::jsonb->>'StepID'=$4 AND o.body::jsonb->>'Target'=$5 ORDER BY o.id`, workspaceID, taskID, subjectKey, stepID, target)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ForeignVerificationRecord
	for rows.Next() {
		v := ForeignVerificationRecord{VerificationRecord: VerificationRecord{Table: "verification_operations", WorkspaceID: workspaceID}}
		if err = rows.Scan(&v.ID, &v.TaskID, &v.ContextID, &v.RunID, &v.LogicalKey, &v.KeyHash, &v.State, &v.Body, &v.ExpiresAt, &v.OwnerTaskState); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// staleTaskPredicate selects a task row t that is stale now: open, never
// claimed for implementation, verification, or review, and holding a saved
// version that the committed authority moved past. It is the SQL form of
// core.CompareStaleContext, so the filter applies before paging and totals. A
// decision pin needs one step here: it is changed when the decision it
// accepted has a successor.
func staleTaskPredicate(n int) string {
	return fmt.Sprintf(`  AND (NOT $%d::boolean OR (
           t.state NOT IN ('merged', 'closed')
           AND NOT EXISTS (SELECT 1 FROM task_stale_context m WHERE m.workspace_id = t.workspace_id AND m.task_id = t.id)
           AND EXISTS (
               SELECT 1 FROM task_stale_context_pins p
               WHERE p.workspace_id = t.workspace_id AND p.task_id = t.id AND (
                   (p.kind = 'requirement' AND NOT EXISTS (
                       SELECT 1 FROM requirements r WHERE r.workspace_id = p.workspace_id AND r.id = p.subject_id
                         AND COALESCE(r.current_version, 0) <= p.version AND (r.archived_at IS NULL OR p.retired)))
                   OR (p.kind = 'system_design' AND NOT EXISTS (
                       SELECT 1 FROM system_designs d WHERE d.workspace_id = p.workspace_id AND d.id = p.subject_id
                         AND COALESCE(d.current_version, 0) <= p.version AND (d.archived_at IS NULL OR p.retired)))
                   OR (p.kind = 'decision' AND EXISTS (
                       SELECT 1 FROM decisions c WHERE c.workspace_id = p.workspace_id
                         AND c.id = COALESCE(NULLIF(p.resolved_id, ''), p.subject_id)
                         AND c.status = 'superseded' AND COALESCE(c.superseded_by, '') <> '')))
           )))`, n)
}
