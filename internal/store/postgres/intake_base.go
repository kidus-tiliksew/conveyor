package postgres

import (
	"context"

	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

func (s *Store) FirstCrateRetargetBase(ctx context.Context, taskID string) (string, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "FirstCrateRetargetBase")
	ws := workspace(ctx)
	rows, err := s.boundary.Query(ctx, `SELECT kind, payload_json FROM events
WHERE workspace_id=$1 AND ((task_id=$2 AND kind='task.crate_set') OR
 (task_id IS NULL AND kind IN ('crate.updated','crate.closed','crate.reopened')
 AND payload_json->'retargeted_tasks' @> jsonb_build_array(jsonb_build_object('task_id',$2::text))))
ORDER BY id`, ws, taskID)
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
