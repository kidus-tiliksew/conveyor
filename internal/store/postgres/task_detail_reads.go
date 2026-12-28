package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

// Task-detail batch reads (component-persistence, Task-detail batch reads):
// one workspace-scoped set query per selection, joined to the task's own
// work orders in SQL. Each selection's rows are collected by one helper that
// returns no result with any scan or iterator error.

// detailRows is the part of pgx.Rows the collection helpers read.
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
	rows, err := s.boundary.Query(ctx, `SELECT id, 'requirement'::text, title, COALESCE(current_version,0)::int, archived_at IS NOT NULL, superseded_by FROM requirements
WHERE workspace_id=$1 AND id=ANY($2::text[])
UNION ALL
SELECT id, 'system_design'::text, title, COALESCE(current_version,0)::int, archived_at IS NOT NULL, superseded_by FROM system_designs
WHERE workspace_id=$1 AND id=ANY($2::text[])`, workspace(ctx), ids)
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
		return store.DocumentMetadataSet{}, err
	}
	return out, nil
}

// citedDecisionsSQL selects, for the requested decisions, each one and the
// decisions that replaced it in turn, and at depth zero the decisions proposed
// to replace it. Recursion stops at the shared depth limit, so a cycle ends
// too; a row that two chains share is returned for each (DEC-199).
const citedDecisionsSQL = `WITH RECURSIVE chain(workspace_id,id,superseded_by,depth) AS (
	SELECT workspace_id,id,superseded_by,0 FROM decisions WHERE workspace_id=$1 AND id=ANY($2::text[])
	UNION ALL
	SELECT d.workspace_id,d.id,d.superseded_by,c.depth+1 FROM chain c
	JOIN decisions d ON d.workspace_id=c.workspace_id AND d.id=c.superseded_by WHERE c.depth<$3
)
SELECT d.id,d.statement,d.status,d.origin,coalesce(d.origin_session_id,''),coalesce(d.origin_task_id,''),coalesce(d.supersedes,''),coalesce(d.superseded_by,''),d.created_at
FROM chain c JOIN decisions d ON d.workspace_id=c.workspace_id AND (d.id=c.id OR (c.depth=0 AND d.status='proposed' AND d.author_kind='human' AND d.supersedes=c.id))`

type decisionQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func (s *Store) ListCitedDecisions(ctx context.Context, ids []string) (map[string]core.Decision, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListCitedDecisions")
	return citedDecisions(ctx, s.boundary, ids)
}

// citedDecisions runs the one cited-decision statement on the pool for a page
// read, or on the order clock's transaction after it locked the cited rows.
func citedDecisions(ctx context.Context, q decisionQuerier, ids []string) (map[string]core.Decision, error) {
	if len(ids) == 0 {
		return map[string]core.Decision{}, nil
	}
	rows, err := q.Query(ctx, citedDecisionsSQL, workspace(ctx), ids, nextaction.MaxDecisionReplacements)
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
		return nil, err
	}
	return out, nil
}
