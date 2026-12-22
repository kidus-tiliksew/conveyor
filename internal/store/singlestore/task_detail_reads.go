package singlestore

import (
	"context"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

// Task-detail batch reads (component-persistence, Task-detail batch reads):
// one workspace-scoped set query per selection, joined to the task's own
// work orders in SQL, with one parameterized IN list for a selection. Each
// selection's rows are collected by one helper that returns no result with
// any scan or iterator error.

// detailRows is the part of documentResultSet the collection helpers read.
type detailRows interface {
	Next() bool
	Scan(...any) error
	Err() error
}

func (s *Store) ListDocumentMetadata(ctx context.Context, ids []string) (store.DocumentMetadataSet, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListDocumentMetadata")
	if len(ids) == 0 {
		return store.NewDocumentMetadataSet(), nil
	}
	ws, err := workspace(ctx)
	if err != nil {
		return store.DocumentMetadataSet{}, err
	}
	marks := taskMapMarks(len(ids))
	args := append([]any{ws}, taskMapArgs(ids)...)
	args = append(args, ws)
	args = append(args, taskMapArgs(ids)...)
	rows, err := documentRows(ctx, s.db, `SELECT id,'requirement' AS tier,title,COALESCE(current_version,0),archived_at IS NOT NULL,superseded_by FROM requirements
WHERE workspace_id=? AND id IN (`+marks+`)
UNION ALL SELECT id,'system_design',title,COALESCE(current_version,0),archived_at IS NOT NULL,superseded_by FROM system_designs
WHERE workspace_id=? AND id IN (`+marks+`)`, args...)
	if err != nil {
		return store.DocumentMetadataSet{}, err
	}
	defer rows.Close()
	return collectDocumentMetadata(rows)
}

func collectDocumentMetadata(rows detailRows) (store.DocumentMetadataSet, error) {
	out := store.NewDocumentMetadataSet()
	for rows.Next() {
		var row store.DocumentMetadata
		if err := rows.Scan(&row.ID, &row.Tier, &row.Title, &row.CurrentVersion, &row.Archived, &row.SupersededBy); err != nil {
			return store.DocumentMetadataSet{}, err
		}
		out.Add(row)
	}
	if err := rows.Err(); err != nil {
		return store.DocumentMetadataSet{}, translateBackendConflict(err)
	}
	return out, nil
}

// citedDecisionColumns are the fields of one cited-decision row.
const citedDecisionColumns = `d.id,d.statement,d.status,d.origin,COALESCE(d.origin_session_id,''),COALESCE(d.origin_task_id,''),COALESCE(d.supersedes,''),COALESCE(d.superseded_by,''),d.created_at`

// citedDecisionsSQL selects, for the requested decisions, each one and the
// decisions that replaced it in turn, and at depth zero the decisions proposed
// to replace it. SingleStore's recursive part takes UNION ALL and removes no
// duplicates, so recursion stops at the shared depth limit and a cycle ends
// there too; a row that two chains share is returned for each. Every join is
// on the shard key (DEC-199).
func citedDecisionsSQL(marks string) string {
	return `WITH RECURSIVE chain(workspace_id,id,superseded_by,depth) AS (
	SELECT workspace_id,id,superseded_by,0 FROM decisions WHERE workspace_id=? AND id IN (` + marks + `)
	UNION ALL
	SELECT d.workspace_id,d.id,d.superseded_by,c.depth+1 FROM chain c
	JOIN decisions d ON d.workspace_id=c.workspace_id AND d.id=c.superseded_by WHERE c.depth<?
)
SELECT ` + citedDecisionColumns + `
FROM chain c JOIN decisions d ON d.workspace_id=c.workspace_id AND (d.id=c.id OR (c.depth=0 AND d.status='proposed' AND d.supersedes=c.id))`
}

func (s *Store) ListCitedDecisions(ctx context.Context, ids []string) (map[string]core.Decision, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListCitedDecisions")
	if len(ids) == 0 {
		return map[string]core.Decision{}, nil
	}
	ws, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	args := append([]any{ws}, taskMapArgs(ids)...)
	rows, err := documentRows(ctx, s.db, citedDecisionsSQL(taskMapMarks(len(ids))), append(args, nextaction.MaxDecisionReplacements)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectCitedDecisions(rows)
}

func collectCitedDecisions(rows detailRows) (map[string]core.Decision, error) {
	out := map[string]core.Decision{}
	for rows.Next() {
		var row core.Decision
		if err := rows.Scan(&row.ID, &row.Statement, &row.Status, &row.Origin, &row.OriginSessionID, &row.OriginTaskID, &row.Supersedes, &row.SupersededBy, &row.CreatedAt); err != nil {
			return nil, err
		}
		out[row.ID] = row
	}
	if err := rows.Err(); err != nil {
		return nil, translateBackendConflict(err)
	}
	return out, nil
}
