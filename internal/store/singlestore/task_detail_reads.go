package singlestore

import (
	"context"
	"maps"
	"slices"
	"sort"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/s2log"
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

func (s *Store) ListCitedDecisions(ctx context.Context, ids []string) (map[string]core.Decision, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ListCitedDecisions")
	out := map[string]core.Decision{}
	if len(ids) == 0 {
		return out, nil
	}
	ws, err := workspace(ctx)
	if err != nil {
		return nil, err
	}
	marks := taskMapMarks(len(ids))
	if err = readCitedDecisions(ctx, s.db, ws, "", out, `(d.id IN (`+marks+`) OR (d.status='proposed' AND d.author_kind='human' AND d.supersedes IN (`+marks+`)))`, append(taskMapArgs(ids), taskMapArgs(ids)...)...); err != nil {
		return nil, err
	}
	if err = followCitedDecisions(ctx, s.db, ws, "", out, ids); err != nil {
		return nil, err
	}
	return out, nil
}

// readCitedDecisions adds the decision rows that where selects to out. lock is
// empty for a page read and FOR UPDATE for the order clock's transaction.
func readCitedDecisions(ctx context.Context, db s2log.Executor, ws, lock string, out map[string]core.Decision, where string, args ...any) error {
	rows, err := documentRows(ctx, db, `SELECT `+citedDecisionColumns+` FROM decisions d WHERE d.workspace_id=? AND `+where+lock, append([]any{ws}, args...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	found, err := collectCitedDecisions(rows)
	if err != nil {
		return err
	}
	maps.Copy(out, found)
	return nil
}

// followCitedDecisions reads the decisions that replaced the cited ones, one
// step at a time, with one set query for every chain still open. It stops at
// the shared limit, so a cycle ends there too. SingleStore fails a recursive
// query at that depth (error 2741), so no statement here recurses (DEC-199).
func followCitedDecisions(ctx context.Context, db s2log.Executor, ws, lock string, out map[string]core.Decision, cited []string) error {
	ends := cited
	for range nextaction.MaxDecisionReplacements {
		var next, missing []string
		for _, id := range ends {
			successor := out[id].SupersededBy
			if successor == "" || slices.Contains(next, successor) {
				continue
			}
			next = append(next, successor)
			if _, ok := out[successor]; !ok {
				missing = append(missing, successor)
			}
		}
		if len(next) == 0 {
			return nil
		}
		if len(missing) > 0 {
			sort.Strings(missing)
			if err := readCitedDecisions(ctx, db, ws, lock, out, `d.id IN (`+taskMapMarks(len(missing))+`)`, taskMapArgs(missing)...); err != nil {
				return err
			}
		}
		ends = next
	}
	return nil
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
