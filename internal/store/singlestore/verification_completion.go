package singlestore

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func (s *Store) completeVerificationTx(ctx context.Context, tx *sql.Tx, c store.VerificationCommand, order core.WorkOrder, rows []store.VerificationRow) error {
	task, err := getTaskRow(ctx, tx, order.TaskID)
	if err != nil {
		return err
	}
	job, err := scanJob(documentRow(ctx, tx, `SELECT `+jobColumns+` FROM jobs WHERE workspace_id=? AND id=?`, documentWorkspace(ctx), order.JobID))
	if err != nil {
		return err
	}
	events, err := documentTaskEvents(ctx, tx, order.TaskID)
	if err != nil {
		return err
	}
	polishRiskHold := false
	if task.PolishFastCloseActive && c.Submission != nil && c.Submission.Outcome == "succeeded" && task.SetupContract.Risk.Enforcing() {
		ratings, ratingsErr := lockRiskRatingsTx(ctx, tx, task.ID)
		if ratingsErr != nil {
			return ratingsErr
		}
		hold, holdErr := riskAcceptanceHoldTx(ctx, tx, task, ratings)
		if holdErr != nil {
			return holdErr
		}
		polishRiskHold = hold
	}
	v, err := store.PrepareVerificationCompletion(ctx, task, order, job, rows, events, c, polishRiskHold, time.Now().UTC())
	if err != nil {
		return err
	}
	if err = orderWrite(ctx, tx, v.Order); err != nil {
		return err
	}
	if _, err = writeRow(ctx, tx, rowWrite{table: "jobs", operation: "UPDATE", values: jobValues(v.Job), where: map[string]any{"workspace_id": documentWorkspace(ctx), "id": job.ID}}); err != nil {
		return err
	}
	values := map[string]any{"state": v.Task.State, "gate_kind": string(v.Task.GateKind), "next_stage": v.Task.NextStage, "recovery_stage": v.Task.RecoveryStage}
	if v.RefreshChanged {
		values["reviewed_head_sha"], values["approved_head_sha"], values["approval_stale"] = v.Task.ReviewedHeadSHA, v.Task.ApprovedHeadSHA, v.Task.ApprovalStale
		values["refresh_baseline_sha"], values["refresh_head_sha"], values["refresh_review_scope"] = v.Task.RefreshBaselineSHA, v.Task.RefreshHeadSHA, v.Task.RefreshReviewScope
	}
	if v.PolishChanged {
		cited := v.Task.PolishCitedPaths
		if cited == nil {
			cited = []string{}
		}
		citedJSON, _ := json.Marshal(cited)
		values["polish_pending"] = v.Task.PolishPending
		values["polish_fast_close_active"] = v.Task.PolishFastCloseActive
		values["polish_fallback_delta"] = v.Task.PolishFallbackDelta
		values["polish_baseline_sha"] = v.Task.PolishBaselineSHA
		values["polish_head_sha"] = v.Task.PolishHeadSHA
		values["polish_round"] = v.Task.PolishRound
		values["polish_cited_paths"] = string(citedJSON)
	}
	if err = taskWrite(ctx, tx, task.ID, values); err != nil {
		return err
	}
	if v.Intervention != nil {
		if err = insertInterventionTx(ctx, tx, *v.Intervention); err != nil {
			return err
		}
	}
	for _, e := range v.Events {
		if err = taskEvent(ctx, tx, e); err != nil {
			return err
		}
	}
	if v.Task.State == core.TaskQueued && !v.Order.RetrySuppressed {
		_, err = s.enqueueTaskTx(ctx, tx, task.ID, documentWorkspace(ctx))
	}
	return err
}
