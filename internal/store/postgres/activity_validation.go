package postgres

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

// activityValidationColumns caches each store's discovered deadline
// columns. The schema changes only through migrations at startup, so one
// successful discovery serves the store's lifetime.
var activityValidationColumns sync.Map // *Store -> *activityValidationSchema

type activityValidationSchema struct {
	// deadlines holds the quoted timestamp columns of work_orders.
	deadlines []string
}

// activityGlobalUsers keys the workspace_activity_revisions row that every
// covered users write advances, as on SingleStore. users carries no
// workspace (store.ActivityScopeMember).
const activityGlobalUsers = "__global_users__"

// activitySignatureDomain tags the PostgreSQL revision signature, so a
// signature from the earlier per-table row hashes never equals one from the
// counters.
const activitySignatureDomain = "postgres:workspace_activity_revisions:v1"

// ReadActivityValidation reads the Board validation state in one statement,
// so every value comes from one snapshot (component-web-task-surfaces v76
// invariant 18). Migration 190's triggers advance the workspace's revision
// and event counters, and the shared users revision, in the transaction of
// every covered write, so the read takes two primary-key lookups of
// workspace_activity_revisions and the passed-deadline count of the
// workspace's work orders. It scans neither events nor a covered table. A
// workspace or the users row with no counted write yet reads as zero.
func (s *Store) ReadActivityValidation(ctx context.Context, now time.Time) (store.ActivityValidation, error) {
	ctx = dbmetrics.WithReadLabel(ctx, "ReadActivityValidation")
	schema, err := s.activityValidationSchema(ctx)
	if err != nil {
		return store.ActivityValidation{}, err
	}
	var out store.ActivityValidation
	var revision, usersRevision int64
	if err = s.boundary.QueryRow(ctx, activityValidationSQL(schema), workspace(ctx), now, activityGlobalUsers).Scan(&revision, &out.EventCount, &out.EventMaxID, &usersRevision, &out.PassedDeadlines); err != nil {
		return store.ActivityValidation{}, err
	}
	out.Signature = activityRevisionSignature(revision, usersRevision)
	return out, nil
}

// activityRevisionSignature folds the workspace and shared users revisions
// under the PostgreSQL domain tag.
func activityRevisionSignature(revision, usersRevision int64) [32]byte {
	return store.FoldActivityValidationTables([]store.ActivityTableSignature{
		{Table: activitySignatureDomain},
		{Table: "workspace", Rows: revision},
		{Table: activityGlobalUsers, Rows: usersRevision},
	})
}

// activityValidationSQL reads the workspace counter row ($1), the shared
// users row ($3), and the work orders' timestamps at or before $2. Each
// LEFT JOIN is one primary-key lookup, and the deadline aggregate always
// returns its one row.
func activityValidationSQL(schema *activityValidationSchema) string {
	passed := make([]string, 0, len(schema.deadlines))
	for _, column := range schema.deadlines {
		passed = append(passed, "(CASE WHEN "+column+" <= $2 THEN 1 ELSE 0 END)")
	}
	if len(passed) == 0 {
		passed = append(passed, "0")
	}
	return `SELECT coalesce(w.revision, 0)::bigint, coalesce(w.event_count, 0)::bigint, coalesce(w.event_max_id, 0)::bigint, coalesce(g.revision, 0)::bigint, d.passed
FROM (SELECT coalesce(sum(` + strings.Join(passed, "+") + `), 0)::bigint AS passed FROM work_orders WHERE workspace_id=$1) d
LEFT JOIN workspace_activity_revisions w ON w.workspace_id=$1
LEFT JOIN workspace_activity_revisions g ON g.workspace_id=$3`
}

// activityValidationSchema discovers every timestamp column of work_orders
// from information_schema once per store.
func (s *Store) activityValidationSchema(ctx context.Context) (*activityValidationSchema, error) {
	if cached, ok := activityValidationColumns.Load(s); ok {
		return cached.(*activityValidationSchema), nil
	}
	rows, err := s.boundary.Query(ctx, `SELECT column_name::text, data_type::text FROM information_schema.columns
		WHERE table_schema=current_schema() AND table_name='work_orders' ORDER BY ordinal_position`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var deadlines []string
	columns := 0
	for rows.Next() {
		var column, dataType string
		if err = rows.Scan(&column, &dataType); err != nil {
			return nil, err
		}
		columns++
		if strings.HasPrefix(dataType, "timestamp") {
			deadlines = append(deadlines, activityQuoteIdentifier(column))
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if columns == 0 {
		return nil, fmt.Errorf("activity validation: table work_orders has no columns")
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

// activityWorkOrdersAt is listWorkOrdersForTasks projected at now. A whole
// workspace read selects the same activityWorkOrderColumns and hydrates
// assignees as ListWorkOrders does, so no activity read decodes a snapshot
// body (component-web-task-surfaces invariant 19).
func (s *Store) activityWorkOrdersAt(ctx context.Context, taskIDs []string, now time.Time) ([]core.WorkOrder, error) {
	if len(taskIDs) == 0 {
		return s.listWorkspaceWorkOrders(ctx, activityWorkOrderColumns, now)
	}
	rows, err := s.boundary.Query(ctx, "SELECT "+activityWorkOrderColumns+" FROM work_orders WHERE workspace_id=$1 AND task_id=ANY($2::text[]) ORDER BY created_at,id", workspace(ctx), taskIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	orders := make([]core.WorkOrder, 0)
	for rows.Next() {
		order, scanErr := scanWorkOrder(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		orders = append(orders, store.ProjectWorkOrderAt(order, now))
	}
	return orders, rows.Err()
}

func activityQuoteIdentifier(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}
