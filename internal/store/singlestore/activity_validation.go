package singlestore

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

// activityValidationColumns caches each store's discovered deadline columns.
// The schema changes only through migrations at startup, so one successful
// discovery serves the store's lifetime.
var activityValidationColumns sync.Map // *Store -> *activityValidationSchema

type activityValidationSchema struct {
	// deadlines holds the quoted datetime and timestamp columns of
	// work_orders.
	deadlines []string
}

// ReadActivityValidation reads the Board validation state in one UNION ALL
// statement (component-web-task-surfaces invariant 18). The table signature
// folds the workspace's activity revision and the shared users revision,
// which every covered write advances in its own transaction
// (activityRevisionKey), so the read scans no covered table.
func (s *Store) ReadActivityValidation(ctx context.Context, now time.Time) (store.ActivityValidation, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ReadActivityValidation")
	schema, err := s.activityValidationSchema(ctx)
	if err != nil {
		return store.ActivityValidation{}, err
	}
	query, args := activityValidationSQL(schema, documentWorkspace(ctx), now.UTC())
	rows, err := documentRows(ctx, s.db, query, args...)
	if err != nil {
		return store.ActivityValidation{}, err
	}
	defer rows.Close()
	// A workspace or the users row with no covered write yet reads as
	// revision 0.
	revisions := []store.ActivityTableSignature{{Table: "workspace_activity_revisions"}, {Table: activityGlobalUsers}}
	var out store.ActivityValidation
	for rows.Next() {
		var ordinal int
		var name, value string
		var count int64
		if err = rows.Scan(&ordinal, &name, &count, &value); err != nil {
			return store.ActivityValidation{}, err
		}
		switch ordinal {
		case -2:
			out.EventCount = count
			if out.EventMaxID, err = strconv.ParseInt(value, 10, 64); err != nil {
				return store.ActivityValidation{}, fmt.Errorf("activity validation event frontier: %w", err)
			}
		case -1:
			out.PassedDeadlines = count
		case 0:
			if name == activityGlobalUsers {
				revisions[1].Rows = count
			} else {
				revisions[0].Rows = count
			}
		default:
			return store.ActivityValidation{}, fmt.Errorf("activity validation row %d", ordinal)
		}
	}
	if err = rows.Err(); err != nil {
		return store.ActivityValidation{}, err
	}
	out.Signature = store.FoldActivityValidationTables(revisions)
	return out, nil
}

func activityValidationSQL(schema *activityValidationSchema, workspace string, now time.Time) (string, []any) {
	parts := []string{
		"SELECT -2, 'events', event_count, CAST(event_max_id AS CHAR) FROM workspace_activity_revisions WHERE workspace_id=?",
	}
	args := []any{workspace}
	passed := make([]string, 0, len(schema.deadlines))
	for _, column := range schema.deadlines {
		passed = append(passed, "(CASE WHEN "+column+" <= t.now_ts THEN 1 ELSE 0 END)")
	}
	if len(passed) == 0 {
		passed = append(passed, "0")
	}
	parts = append(parts, "SELECT -1, 'deadlines', CAST(COALESCE(SUM("+strings.Join(passed, "+")+"), 0) AS SIGNED), '' FROM work_orders CROSS JOIN (SELECT ? AS now_ts) t WHERE workspace_id=?")
	args = append(args, now, workspace)
	parts = append(parts, "SELECT 0, workspace_id, revision, '' FROM workspace_activity_revisions WHERE workspace_id IN (?, ?)")
	args = append(args, workspace, activityGlobalUsers)
	return strings.Join(parts, "\nUNION ALL "), args
}

// activityValidationSchema discovers the work_orders deadline columns from
// information_schema once per store.
func (s *Store) activityValidationSchema(ctx context.Context) (*activityValidationSchema, error) {
	if cached, ok := activityValidationColumns.Load(s); ok {
		return cached.(*activityValidationSchema), nil
	}
	rows, err := documentRows(ctx, s.db, "SELECT column_name, data_type FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='work_orders' ORDER BY ordinal_position")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var deadlines []string
	for rows.Next() {
		var column, dataType string
		if err = rows.Scan(&column, &dataType); err != nil {
			return nil, err
		}
		if strings.EqualFold(dataType, "datetime") || strings.EqualFold(dataType, "timestamp") {
			deadlines = append(deadlines, "`"+column+"`")
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	schema := &activityValidationSchema{deadlines: deadlines}
	activityValidationColumns.Store(s, schema)
	return schema, nil
}

// ReadActivityInputs returns the markers and the one order selection they
// fold, both at now, and the review lease horizon.
func (s *Store) ReadActivityInputs(ctx context.Context, taskIDs []string, now time.Time) (store.ActivityInputs, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ReadActivityInputs")
	if taskIDs != nil && len(taskIDs) == 0 {
		return store.ActivityInputs{Markers: []store.ActivityMarker{}, Orders: []core.WorkOrder{}}, nil
	}
	markers, orders, horizon, err := s.listActivityMarkers(ctx, taskIDs, now)
	if err != nil {
		return store.ActivityInputs{}, err
	}
	return store.ActivityInputs{Markers: markers, Orders: orders, ValidUntil: horizon}, nil
}

// activityWorkOrdersAt is ListWorkOrdersForTasks projected at now. A whole
// workspace read selects the same activityWorkOrderColumns and hydrates
// assignees as ListWorkOrders does, so no activity read decodes a snapshot
// body (component-web-task-surfaces invariant 19).
func (s *Store) activityWorkOrdersAt(ctx context.Context, taskIDs []string, now time.Time) ([]core.WorkOrder, error) {
	if len(taskIDs) == 0 {
		return s.listWorkspaceOrders(ctx, activityWorkOrderColumns, now)
	}
	orders, err := s.listOrderColumns(ctx, s.db, activityWorkOrderColumns, taskIDs)
	if err != nil {
		return nil, err
	}
	for i := range orders {
		orders[i] = store.ProjectWorkOrderAt(orders[i], now)
	}
	return orders, nil
}

// activityWorkOrdersStored is the unprojected order read. Cache deadlines use
// these timestamps. ProjectWorkOrderAt clears an expired claim's execution
// deadline, so a horizon built from the projected copy cannot see it.
func (s *Store) activityWorkOrdersStored(ctx context.Context, taskIDs []string) ([]core.WorkOrder, error) {
	if len(taskIDs) == 0 {
		orders, err := s.listOrderColumns(ctx, s.db, activityWorkOrderColumns, nil)
		if err != nil {
			return orders, err
		}
		return orders, s.hydrateWorkOrderAssignees(ctx, orders)
	}
	return s.listOrderColumns(ctx, s.db, activityWorkOrderColumns, taskIDs)
}
