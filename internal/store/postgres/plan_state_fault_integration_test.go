package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// planActAtomicSQLState is the error code of the injected fault. The store
// hides a driver error from its caller and logs the code.
const planActAtomicSQLState = "PA001"

// planActAtomicFault fails one plan act with a trigger on the event that the
// act appends at the requested step. The trigger reads the act's own rows
// inside its transaction, and advances a sequence only when they had changed as
// expected. A rollback does not take back a sequence, so its value proves
// afterwards that the trigger ran once and what it read.
func planActAtomicFault(t *testing.T, ctx context.Context, st *Store, workspace string, request storetest.PlanActAtomicFaultRequest) storetest.PlanActAtomicFault {
	t.Helper()
	kind, cancelled, plan := "work_order.cancelled", request.Selected[:1], "plan_state <> "
	if request.Step == storetest.PlanActAtomicLifecycle {
		kind, cancelled, plan = "task.plan_state_changed", request.Selected, "plan_state = "
	}
	quote := func(text string) string { return "'" + strings.ReplaceAll(text, "'", "''") + "'" }
	drop := func(ctx context.Context) error {
		for _, statement := range []string{`DROP TRIGGER IF EXISTS plan_act_atomic_fault ON events`, `DROP FUNCTION IF EXISTS plan_act_atomic_fault()`, `DROP SEQUENCE IF EXISTS plan_act_atomic_witness`} {
			if _, err := st.pool.Exec(ctx, statement); err != nil {
				return fmt.Errorf("%s: %w", statement, err)
			}
		}
		return nil
	}
	if err := drop(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := drop(cleanup); err != nil {
			t.Error(err)
		}
	})
	for _, statement := range []string{
		`CREATE SEQUENCE plan_act_atomic_witness`,
		`CREATE FUNCTION plan_act_atomic_fault() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	IF (SELECT coalesce(string_agg(id, ',' ORDER BY id), '') FROM work_orders WHERE workspace_id=NEW.workspace_id AND task_id=NEW.task_id AND stage <> 'risk' AND state='cancelled') = ` + quote(strings.Join(cancelled, ",")) + `
		AND EXISTS (SELECT 1 FROM tasks WHERE id=NEW.task_id AND ` + plan + quote(string(request.To)) + `) THEN
		PERFORM nextval('plan_act_atomic_witness');
	END IF;
	RAISE EXCEPTION 'injected plan act fault' USING ERRCODE = '` + planActAtomicSQLState + `';
END $$`,
		`CREATE TRIGGER plan_act_atomic_fault AFTER INSERT ON events FOR EACH ROW WHEN (NEW.workspace_id = ` + quote(workspace) + ` AND NEW.task_id = ` + quote(request.TaskID) + ` AND NEW.kind = ` + quote(kind) + `) EXECUTE FUNCTION plan_act_atomic_fault()`,
	} {
		if _, err := st.pool.Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	var logged bytes.Buffer
	previous := log.Writer()
	restore := func() { log.SetOutput(previous) }
	t.Cleanup(restore)
	log.SetOutput(&logged)
	return storetest.PlanActAtomicFault{Backend: st, Context: ctx, Err: store.ErrBackendOperation, RequireRan: func(t *testing.T) {
		t.Helper()
		restore()
		if count := strings.Count(logged.String(), "sqlstate="+planActAtomicSQLState+" "); count != 1 {
			t.Fatalf("the server logged the injected fault %d times, want 1:\n%s", count, logged.String())
		}
		var value int64
		var called bool
		if err := st.pool.QueryRow(ctx, `SELECT last_value,is_called FROM plan_act_atomic_witness`).Scan(&value, &called); err != nil {
			t.Fatal(err)
		}
		if value != 1 || !called {
			t.Fatalf("the injected fault did not read the changed rows once: last_value=%d is_called=%t", value, called)
		}
	}, Remove: func(t *testing.T) {
		t.Helper()
		if err := drop(ctx); err != nil {
			t.Fatal(err)
		}
	}}
}

// planActAtomicRows reads whole rows as JSON text, every column included.
func planActAtomicRows(t *testing.T, ctx context.Context, st *Store, workspace, taskID string) []storetest.PlanActAtomicRow {
	t.Helper()
	type read struct{ table, key, where string }
	argument := taskID
	reads := []read{
		{"tasks", "id", "id=$1"}, {"task_specs", "version::text", "task_id=$1"}, {"work_orders", "id", "task_id=$1"}, {"events", "id::text", "task_id=$1"},
		{"jobs", "id", "task_id=$1"}, {"risk_orders", "work_order_id", "task_id=$1"}, {"task_risk_ratings", "to_jsonb(r)::text", "task_id=$1"}, {"task_setup_changes", "request_id", "task_id=$1"},
	}
	if taskID == "" {
		argument = workspace
		reads = []read{{"links", "to_jsonb(r)::text", "workspace_id=$1"}, {"events", "id::text", "workspace_id=$1 AND task_id IS NULL"}}
	}
	var out []storetest.PlanActAtomicRow
	for _, read := range reads {
		order := read.key
		if read.table == "events" {
			order = "id"
		}
		rows, err := st.pool.Query(ctx, "SELECT "+read.key+",to_jsonb(r)::text FROM "+read.table+" r WHERE "+read.where+" ORDER BY "+order, argument)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			row := storetest.PlanActAtomicRow{Table: read.table}
			if err := rows.Scan(&row.Key, &row.Record); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			out = append(out, row)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// seedPlanActAtomicReplay stores one replay record as the act itself would.
func seedPlanActAtomicReplay(t *testing.T, ctx context.Context, st *Store, workspace string, replay storetest.PlanActAtomicReplay) {
	t.Helper()
	var taskID, requestID string
	var identity, result json.RawMessage
	if replay.Attach != nil {
		taskID, requestID = replay.Attach.TaskID, replay.Attach.RequestID
		identity, result = core.JSONPayload(store.AttachPlanIdentity(*replay.Attach)), core.JSONPayload(replay.AttachResult)
	} else {
		taskID, requestID = replay.Policy.TaskID, replay.Policy.RequestID
		identity, result = core.JSONPayload(store.SetupChangeIdentity(*replay.Policy)), core.JSONPayload(replay.PolicyResult)
	}
	if _, err := st.pool.Exec(ctx, `INSERT INTO task_setup_changes (workspace_id,request_id,task_id,request_json,result_json,actor_id,created_at) VALUES ($1,$2,$3,$4,$5,$6,now())`,
		workspace, requestID, taskID, identity, result, store.ActorFromContext(ctx).ID); err != nil {
		t.Fatal(err)
	}
}
