package singlestore

import (
	"context"

	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

func (s *Store) FirstCrateRetargetBase(ctx context.Context, taskID string) (string, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "FirstCrateRetargetBase")
	ws := documentWorkspace(ctx)
	rows, err := documentRows(ctx, s.db, `SELECT kind, payload_json FROM events_columnstore
WHERE workspace_id=? AND ((task_id=? AND kind='task.crate_set') OR
 (task_id IS NULL AND kind IN ('crate.updated','crate.closed','crate.reopened')
 AND INSTR(payload_json,?)>0)) ORDER BY at,id`, ws, taskID, taskID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		var kind string
		var payload []byte
		if err := rows.Scan(&kind, &payload); err != nil {
			return "", err
		}
		if base, err := store.RetargetBaseBefore(ws, taskID, kind, payload); err != nil || base != "" {
			return base, err
		}
	}
	return "", rows.Err()
}
