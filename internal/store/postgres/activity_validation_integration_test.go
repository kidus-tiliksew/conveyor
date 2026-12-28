package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/postgres/db"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// activityRevisionFixture is one empty store with two workspaces, each holding
// the repository isolationTask uses.
type activityRevisionFixture struct {
	t     *testing.T
	st    *Store
	ctx   context.Context
	ws    string
	other string
	now   time.Time
}

func newActivityRevisionFixture(t *testing.T) *activityRevisionFixture {
	t.Helper()
	return newActivityRevisionFixtureOn(t, newIdentityIntegrationStore(t, 0))
}

// newActivityRevisionFixtureOn builds the fixture on st. A test that changes
// the schema or reads its catalog passes a store with a schema of its own.
func newActivityRevisionFixtureOn(t *testing.T, st *Store) *activityRevisionFixture {
	t.Helper()
	f := &activityRevisionFixture{t: t, st: st, ctx: store.WithActor(t.Context(), store.SystemActor()), ws: "revisions-" + core.NewTaskID(), other: "revisions-other-" + core.NewTaskID()}
	for _, ws := range []string{f.ws, f.other} {
		if _, err := st.BootstrapWorkspaceConfig(store.WithWorkspace(f.ctx, ws), isolationConfig(ws)); err != nil {
			t.Fatal(err)
		}
	}
	f.ctx = store.WithWorkspace(f.ctx, f.ws)
	// The instant sits an hour ahead, so no write stamp passes between reads.
	f.now = time.Now().UTC().Add(time.Hour)
	return f
}

func (f *activityRevisionFixture) read(ws string) store.ActivityValidation {
	f.t.Helper()
	validation, err := f.st.ReadActivityValidation(store.WithWorkspace(f.ctx, ws), f.now)
	if err != nil {
		f.t.Fatal(err)
	}
	return validation
}

// events is the oracle: a direct count and maximum over events.
func (f *activityRevisionFixture) events(ws string) (int64, int64) {
	f.t.Helper()
	var count, maxID int64
	if err := f.st.pool.QueryRow(f.ctx, `SELECT count(*), coalesce(max(id), 0) FROM events WHERE workspace_id=$1`, ws).Scan(&count, &maxID); err != nil {
		f.t.Fatal(err)
	}
	return count, maxID
}

func (f *activityRevisionFixture) exec(sql string, args ...any) int64 {
	f.t.Helper()
	tag, err := f.st.pool.Exec(f.ctx, sql, args...)
	if err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
	return tag.RowsAffected()
}

// requireNoStaged proves every committed transaction flushed its staged
// trigger records.
func (f *activityRevisionFixture) requireNoStaged() {
	f.t.Helper()
	var staged int
	if err := f.st.pool.QueryRow(f.ctx, `SELECT count(*) FROM workspace_activity_revision_pending`).Scan(&staged); err != nil || staged != 0 {
		f.t.Fatalf("staged rows after commit = %d, err %v", staged, err)
	}
}

func (f *activityRevisionFixture) task(ws string) string {
	f.t.Helper()
	id := "task-" + core.NewTaskID()
	task := isolationTask(ws, id)
	task.State = core.TaskQueued
	if err := f.st.CreateTask(store.WithWorkspace(f.ctx, ws), task); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// activityCoveredCase is one covered table's event-free write sequence. The
// copy of the source row is the inserted row; key selects it.
type activityCoveredCase struct {
	table string
	// source selects one existing row as s; $1 is the workspace.
	source string
	// copy overrides the source row's columns to make a new row.
	copy map[string]any
	// key selects the copy; $1 is the workspace.
	key string
	// covered assigns one covered column a new value.
	covered string
	// excluded assigns only excluded columns new values, or is empty when
	// PostgreSQL stores no excluded column of the table.
	excluded string
	// global says the table advances the shared users revision.
	global bool
}

// TestActivityRevisionCoveredWritesIntegration proves migration 190's
// capture triggers on PostgreSQL (component-web-task-surfaces v76 invariant
// 18). The installed triggers project exactly the catalog's columns of each
// of the 16 tables minus the shared exclusions. Then, for every table, raw
// event-free SQL on real rows: an insert and a delete change the validation,
// an update that assigns the same value, a zero-row update, and an update
// of only excluded columns do not, and an update of a covered column does.
// A task moving to another workspace and a job moving to another workspace's
// task advance both workspaces. A users write, raw or through the binding,
// advances the shared users revision every workspace reads. A write in one
// workspace leaves another workspace's result unchanged, and no step
// appends an event.
func TestActivityRevisionCoveredWritesIntegration(t *testing.T) {
	f := newActivityRevisionFixtureOn(t, newInstalledIdentityStore(t, 0))
	st, ctx, ws := f.st, f.ctx, f.ws

	// The installed triggers and their projections.
	for _, table := range store.ActivityValidationTables {
		var columns []string
		if err := st.pool.QueryRow(ctx, `SELECT coalesce(array_agg(attname::text ORDER BY attnum), '{}') FROM pg_attribute
			WHERE attrelid=to_regclass($1) AND attnum>0 AND NOT attisdropped AND NOT (attname = ANY($2::text[]))`, table.Name, append([]string{}, table.Exclude...)).Scan(&columns); err != nil {
			t.Fatal(err)
		}
		var triggers []string
		if err := st.pool.QueryRow(ctx, `SELECT coalesce(array_agg(pg_get_triggerdef(t.oid) ORDER BY t.tgname), '{}') FROM pg_trigger t
			WHERE t.tgrelid=to_regclass($1) AND t.tgname LIKE 'conveyor_activity_%' AND t.tgenabled='O'`, table.Name).Scan(&triggers); err != nil {
			t.Fatal(err)
		}
		function := "conveyor_activity_capture_" + table.Name
		for i, want := range []string{
			"CREATE TRIGGER conveyor_activity_" + table.Name + "_delete AFTER DELETE ON ",
			"CREATE TRIGGER conveyor_activity_" + table.Name + "_insert AFTER INSERT ON ",
			"CREATE TRIGGER conveyor_activity_" + table.Name + "_update AFTER UPDATE ON ",
		} {
			if len(triggers) != 3 || !strings.HasPrefix(triggers[i], want) || !strings.Contains(triggers[i], "FOR EACH STATEMENT EXECUTE FUNCTION") || !regexp.MustCompile(`EXECUTE FUNCTION (\S+\.)?`+function+`\(\)$`).MatchString(triggers[i]) {
				t.Fatalf("%s triggers = %v, want the three statement triggers of %s", table.Name, triggers, function)
			}
		}
		var source string
		if err := st.pool.QueryRow(ctx, `SELECT prosrc FROM pg_proc WHERE proname=$1 AND pronamespace=current_schema()::regnamespace`, function).Scan(&source); err != nil {
			t.Fatal(err)
		}
		projected := regexp.MustCompile(`\(\(SELECT (.+?) FROM o EXCEPT ALL SELECT `).FindStringSubmatch(source)
		if projected == nil {
			t.Fatalf("%s projects no columns:\n%s", function, source)
		}
		got := strings.Split(strings.ReplaceAll(projected[1], `"`, ""), ", ")
		if !slices.Equal(got, columns) {
			t.Fatalf("%s projects %v, want every column but the exclusions %v", function, got, columns)
		}
	}

	// One source row per table, written through the store and its bindings.
	taskA, taskB, taskD := f.task(ws), f.task(ws), f.task(ws)
	dependent := isolationTask(ws, "task-dependent-"+core.NewTaskID())
	dependent.State = core.TaskQueued
	if err := st.CreateTaskWithDependencies(ctx, dependent, []string{taskA}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddTaskDependency(ctx, store.DependencyAdditionRequest{TaskID: taskB, DependsOnTaskID: taskA, Reason: "fixture", RequestID: "addition-" + core.NewTaskID()}); err != nil {
		t.Fatal(err)
	}
	jobID := taskA + "-implement-1"
	for _, id := range []string{jobID, "job-for-order-copy"} {
		if err := st.CreateJob(ctx, core.Job{ID: id, TaskID: taskA, Stage: core.StageImplement, State: core.JobPending}); err != nil {
			t.Fatal(err)
		}
	}
	if err := storetest.CreateWorkOrder(ctx, st, core.WorkOrder{ID: jobID, TaskID: taskA, JobID: jobID, Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: f.now.Add(-2 * time.Hour), QueueDeadline: f.now.Add(24 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateSpecVersion(ctx, core.SpecVersion{TaskID: taskA, Content: "plan", Acceptance: json.RawMessage(`[]`), Decomposition: json.RawMessage(`[]`), Origin: core.PlanOriginOperator}); err != nil {
		t.Fatal(err)
	}
	if _, version, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-revisions", Title: "Revisions"}, core.RequirementVersion{Content: "# v1", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "First."}}}); err != nil {
		t.Fatal(err)
	} else if _, _, err = st.ConfirmRequirementVersion(ctx, "req-revisions", version.Version); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "component-revisions", Title: "Revisions", Category: "Component design"}, core.SystemDesignVersion{Content: "# Revisions\n\n```conveyor:governs\n- repo: repo\n  paths:\n    - internal/store/**\n```", Origin: core.SystemDesignOriginOperator}); err != nil {
		t.Fatal(err)
	}
	decision, err := st.ProposeDecision(ctx, core.Decision{Statement: "Revisions.", Context: "Fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ProposeTaskContext(ctx, core.TaskContextProposalInput{TaskID: taskA, TargetKind: core.TaskContextProposalRequirement, TargetID: "req-revisions", Source: core.TaskContextProposalPlanning, Justification: "Fixture."}); err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO monitor_observations (workspace_id, identity, repository, kind, occurrence_id, source_url, observed_at) VALUES ($1, 'observation-source', 'repo', 'direct_push', 'occurrence', 'https://example.test/push', now())`, ws)
	member, err := st.queries.InsertIdentityUser(ctx, identityUserInsert("usr_member_"+core.NewTaskID(), "member-"+core.NewTaskID()+"@example.test", "Member"))
	if err != nil {
		t.Fatal(err)
	}
	spare, err := st.queries.InsertIdentityUser(ctx, identityUserInsert("usr_spare_"+core.NewTaskID(), "spare-"+core.NewTaskID()+"@example.test", "Spare"))
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO workspace_role_bindings (workspace_id, user_id, role) VALUES ($1, $2, 'executor')`, ws, member.ID)
	environment, err := st.CreateEnvironment(ctx, store.EnvironmentInput{Name: "Production"})
	if err != nil {
		t.Fatal(err)
	}
	key, err := st.IssueEnvironmentKey(ctx, environment.ID, "watcher")
	if err != nil {
		t.Fatal(err)
	}
	if err = ingestErr(st.RecordFeedbackReports(ctx, store.FeedbackReportBatch{EnvironmentID: environment.ID, KeyID: key.ID, ArrivedAt: time.Now().UTC(),
		Entries: []store.FeedbackReportEntry{{Kind: store.FeedbackReportError, Key: "revisions.crash", Summary: "Crash"}}})); err != nil {
		t.Fatal(err)
	}
	f.requireNoStaged()

	copyTask := "task-copy-" + core.NewTaskID()
	cases := []activityCoveredCase{
		{table: "tasks", source: "s.workspace_id=$1 AND s.id='" + taskB + "'", copy: map[string]any{"id": copyTask, "branch": "conveyor/" + copyTask}, key: "id='" + copyTask + "' AND $1::text<>''", covered: "title=title||'x'", excluded: "body=body||'x'"},
		{table: "task_dependencies", source: "s.workspace_id=$1 AND s.depends_on_task_id='" + taskA + "' AND s.task_id<>'" + taskB + "'", copy: map[string]any{"task_id": taskD}, key: "workspace_id=$1 AND task_id='" + taskD + "' AND depends_on_task_id='" + taskA + "'", covered: "created_at=created_at+interval '1 second'"},
		{table: "task_dependency_additions", source: "s.workspace_id=$1", copy: map[string]any{"request_id": "addition-copy"}, key: "workspace_id=$1 AND request_id='addition-copy'", covered: "reason=reason||'x'"},
		{table: "jobs", source: "s.id='" + jobID + "' AND $1::text<>''", copy: map[string]any{"id": "job-copy"}, key: "id='job-copy' AND $1::text<>''", covered: "harness=harness||'x'"},
		{table: "work_orders", source: "s.workspace_id=$1 AND s.id='" + jobID + "'", copy: map[string]any{"id": "order-copy", "job_id": "job-for-order-copy", "state": "cancelled"}, key: "workspace_id=$1 AND id='order-copy'", covered: "progress=progress||'x'", excluded: "served_requirement_snapshot='[]'::jsonb"},
		{table: "task_specs", source: "s.task_id='" + taskA + "' AND $1::text<>''", copy: map[string]any{"version": 99}, key: "task_id='" + taskA + "' AND version=99 AND $1::text<>''", covered: "agent=agent||'x'", excluded: "content=content||'x', acceptance='[{\"id\":\"AC-1\"}]'::jsonb, decomposition='[{}]'::jsonb"},
		{table: "requirements", source: "s.workspace_id=$1 AND s.id='req-revisions'", copy: map[string]any{"id": "req-copy", "slug": "req-copy", "current_version": nil}, key: "workspace_id=$1 AND id='req-copy'", covered: "title=title||'x'"},
		{table: "requirement_versions", source: "s.workspace_id=$1 AND s.requirement_id='req-revisions'", copy: map[string]any{"version": 99, "confirmed": false, "confirmed_by": "", "confirmed_at": nil}, key: "workspace_id=$1 AND requirement_id='req-revisions' AND version=99", covered: "created_at=created_at+interval '1 second'", excluded: "content=content||'x', statements_json='[{\"id\":\"REQ-9\"}]'::jsonb, derived_from='[\"x\"]'::jsonb"},
		{table: "system_designs", source: "s.workspace_id=$1 AND s.id='component-revisions'", copy: map[string]any{"id": "component-copy", "slug": "component-copy", "current_version": nil}, key: "workspace_id=$1 AND id='component-copy'", covered: "title=title||'x'"},
		{table: "system_design_versions", source: "s.workspace_id=$1 AND s.document_id='component-revisions'", copy: map[string]any{"version": 99}, key: "workspace_id=$1 AND document_id='component-revisions' AND version=99", covered: "created_at=created_at+interval '1 second'", excluded: "content=content||'x', governs='[\"x\"]'::jsonb"},
		{table: "decisions", source: "s.workspace_id=$1 AND s.id='" + decision.ID + "'", copy: map[string]any{"id": "DEC-9999"}, key: "workspace_id=$1 AND id='DEC-9999'", covered: "statement=statement||'x'", excluded: "context=context||'x', alternatives_rejected=alternatives_rejected||'x'"},
		{table: "task_context_proposals", source: "s.workspace_id=$1 AND s.task_id='" + taskA + "'", copy: map[string]any{"target_id": "req-copy-target"}, key: "workspace_id=$1 AND target_id='req-copy-target'", covered: "justification=justification||'x'"},
		{table: "monitor_observations", source: "s.workspace_id=$1 AND s.identity='observation-source'", copy: map[string]any{"identity": "observation-copy"}, key: "workspace_id=$1 AND identity='observation-copy'", covered: "observed_at=observed_at+interval '1 second'"},
		{table: "workspace_role_bindings", source: "s.workspace_id=$1 AND s.user_id='" + member.ID + "'", copy: map[string]any{"user_id": spare.ID}, key: "workspace_id=$1 AND user_id='" + spare.ID + "'", covered: "role='viewer'"},
		{table: "users", source: "s.id='" + member.ID + "' AND $1::text<>''", copy: map[string]any{"id": "usr_copy", "email": "copy@example.test"}, key: "id='usr_copy' AND $1::text<>''", covered: "display_name=display_name||'x'", excluded: "password_hash='$argon2id$fixture'", global: true},
		{table: "feedback_reports", source: "s.workspace_id=$1", copy: map[string]any{"id": "report-copy", "problem_key": "revisions.copy", "key_digest": strings.Repeat("c", 64)}, key: "workspace_id=$1 AND id='report-copy'", covered: "summary=summary||'x'",
			excluded: "linking_last_attempt_at=now(), line_progress='{\"done\":1}'::jsonb, timing_result='{\"t\":1}'::jsonb, fix_check_answers='[]'::jsonb, fix_check_next_attempt_at=now()"},
	}
	if len(cases) != len(store.ActivityValidationTables) {
		t.Fatalf("%d cases, want one per covered table", len(cases))
	}
	for i, tc := range cases {
		if tc.table != store.ActivityValidationTables[i].Name {
			t.Fatalf("case %d is %s, want %s", i, tc.table, store.ActivityValidationTables[i].Name)
		}
		t.Run(tc.table, func(t *testing.T) {
			f.t = t
			count, maxID := f.events(ws)
			otherBefore := f.read(f.other)
			current := f.read(ws)
			step := func(name string, changes bool, sql string, args ...any) {
				t.Helper()
				f.exec(sql, args...)
				f.requireNoStaged()
				next := f.read(ws)
				if next.EventCount != count || next.EventMaxID != maxID {
					t.Fatalf("%s: event counters moved to %d/%d from %d/%d", name, next.EventCount, next.EventMaxID, count, maxID)
				}
				if changes == (next.Signature == current.Signature) {
					t.Fatalf("%s: signature changed=%t, want %t", name, next.Signature != current.Signature, changes)
				}
				current = next
			}
			overrides, err := json.Marshal(tc.copy)
			if err != nil {
				t.Fatal(err)
			}
			// The database computes a generated column, so the copy names the rest.
			var columns string
			if err := st.pool.QueryRow(ctx, `SELECT string_agg(quote_ident(attname), ',' ORDER BY attnum) FROM pg_attribute
				WHERE attrelid=to_regclass($1) AND attnum>0 AND NOT attisdropped AND attgenerated=''`, tc.table).Scan(&columns); err != nil {
				t.Fatal(err)
			}
			step("insert", true, `INSERT INTO `+tc.table+`(`+columns+`) SELECT `+columns+` FROM (SELECT (jsonb_populate_record(NULL::`+tc.table+`, to_jsonb(s) || $2::jsonb)).* FROM `+tc.table+` s WHERE `+tc.source+` LIMIT 1) copied`, ws, string(overrides))
			if n := f.exec(`SELECT 1 FROM `+tc.table+` WHERE `+tc.key, ws); n != 1 {
				t.Fatalf("the copy matched %d rows", n)
			}
			column, _, _ := strings.Cut(tc.covered, "=")
			step("same value", false, `UPDATE `+tc.table+` SET `+column+`=`+column+` WHERE `+tc.key, ws)
			step("zero rows", false, `UPDATE `+tc.table+` SET `+tc.covered+` WHERE false AND `+tc.key, ws)
			step("covered column", true, `UPDATE `+tc.table+` SET `+tc.covered+` WHERE `+tc.key, ws)
			if tc.excluded != "" {
				step("excluded columns", false, `UPDATE `+tc.table+` SET `+tc.excluded+` WHERE `+tc.key, ws)
				step("excluded and covered columns", true, `UPDATE `+tc.table+` SET `+tc.excluded+`, `+tc.covered+` WHERE `+tc.key, ws)
			}
			if tc.table == "tasks" {
				// A task that moves workspace advances the old and the new one.
				before := f.read(f.other)
				step("workspace move", true, `UPDATE tasks SET workspace_id=$2 WHERE `+tc.key, ws, f.other)
				if f.read(f.other).Signature == before.Signature {
					t.Fatal("the task's new workspace did not advance")
				}
				otherBefore = f.read(f.other)
				step("workspace move back", true, `UPDATE tasks SET workspace_id=$1 WHERE `+tc.key, ws)
				if f.read(f.other).Signature == otherBefore.Signature {
					t.Fatal("the task's old workspace did not advance")
				}
				otherBefore = f.read(f.other)
			}
			if tc.table == "jobs" {
				// A job that moves to another workspace's task advances both.
				foreign := f.task(f.other)
				otherBefore = f.read(f.other)
				step("task move", true, `UPDATE jobs SET task_id=$2 WHERE `+tc.key, ws, foreign)
				if f.read(f.other).Signature == otherBefore.Signature {
					t.Fatal("the job's new task's workspace did not advance")
				}
				step("task move back", true, `UPDATE jobs SET task_id=$2 WHERE `+tc.key, ws, taskA)
				otherBefore = f.read(f.other)
			}
			step("delete", true, `DELETE FROM `+tc.table+` WHERE `+tc.key, ws)
			step("zero-row delete", false, `DELETE FROM `+tc.table+` WHERE false AND `+tc.key, ws)
			otherAfter := f.read(f.other)
			if tc.global != (otherAfter.Signature != otherBefore.Signature) {
				t.Fatalf("another workspace changed=%t, want %t: only users writes reach every workspace", otherAfter.Signature != otherBefore.Signature, tc.global)
			}
		})
		f.t = t
	}

	// A users write through the binding, of a bound member, advances the
	// shared users revision that every workspace reads.
	before, otherBefore := f.read(ws), f.read(f.other)
	if _, err = st.queries.InsertIdentityUser(ctx, identityUserInsert("usr_binding_"+core.NewTaskID(), "binding-"+core.NewTaskID()+"@example.test", "Binding")); err != nil {
		t.Fatal(err)
	}
	if f.read(ws).Signature == before.Signature || f.read(f.other).Signature == otherBefore.Signature {
		t.Fatal("a users insert through the binding left a workspace unchanged")
	}
	before = f.read(ws)
	f.exec(`UPDATE users SET display_name='Bound Member' WHERE id=$1`, member.ID)
	if f.read(ws).Signature == before.Signature {
		t.Fatal("a bound member's change left the workspace unchanged")
	}
}

// identityUserInsert builds the binding's users insert.
func identityUserInsert(id, email, name string) db.InsertIdentityUserParams {
	return db.InsertIdentityUserParams{ID: id, Email: email, DisplayName: name}
}

// TestActivityRevisionEventCountersIntegration proves the event counters
// equal a direct count and maximum over events after each kind of insert:
// a bulk statement, task-less events, a conflict-skipped insert, two
// transactions that commit in the reverse of their ID order, a rolled back
// transaction, and a rolled back savepoint. Another workspace's events
// never move them.
func TestActivityRevisionEventCountersIntegration(t *testing.T) {
	f := newActivityRevisionFixture(t)
	st, ctx, ws := f.st, f.ctx, f.ws
	task := f.task(ws)
	insert := `INSERT INTO events (workspace_id, task_id, kind, actor_id, actor_role, payload_json, at) VALUES ($1,$2,'task.noted','system','system','{}',now())`
	oracle := func(step string) {
		t.Helper()
		f.requireNoStaged()
		count, maxID := f.events(ws)
		got := f.read(ws)
		if got.EventCount != count || got.EventMaxID != maxID {
			t.Fatalf("%s: counters %d/%d, oracle %d/%d", step, got.EventCount, got.EventMaxID, count, maxID)
		}
	}
	oracle("store writes")
	f.exec(`INSERT INTO events (workspace_id, task_id, kind, actor_id, actor_role, payload_json, at) SELECT $1, $2, 'task.noted', 'system', 'system', '{}', now() FROM generate_series(1, 25)`, ws, task)
	oracle("bulk statement")
	f.exec(`INSERT INTO events (workspace_id, kind, actor_id, actor_role, payload_json) VALUES ($1,'config.updated','system','system','{}'), ($1,'config.updated','system','system','{}')`, ws)
	oracle("task-less events")
	_, maxID := f.events(ws)
	if n := f.exec(`INSERT INTO events (id, workspace_id, task_id, kind, actor_id, actor_role, payload_json, at) OVERRIDING SYSTEM VALUE VALUES ($3,$1,$2,'task.noted','system','system','{}',now()) ON CONFLICT DO NOTHING`, ws, task, maxID); n != 0 {
		t.Fatalf("the conflicting insert wrote %d rows", n)
	}
	oracle("conflict-skipped insert")

	// The lower ID commits last and still raises the count.
	lower, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lower.Rollback(ctx) //nolint:errcheck
	var lowerID, higherID int64
	if err = lower.QueryRow(ctx, insert+` RETURNING id`, ws, task).Scan(&lowerID); err != nil {
		t.Fatal(err)
	}
	if err = st.pool.QueryRow(ctx, insert+` RETURNING id`, ws, task).Scan(&higherID); err != nil {
		t.Fatal(err)
	}
	if higherID <= lowerID {
		t.Fatalf("ids %d then %d", lowerID, higherID)
	}
	oracle("higher ID committed first")
	before := f.read(ws)
	if err = lower.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	oracle("lower ID committed late")
	if after := f.read(ws); after.EventCount != before.EventCount+1 || after.EventMaxID != higherID {
		t.Fatalf("late lower ID: %+v then %+v", before, after)
	}

	rolled, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rolled.Rollback(ctx) //nolint:errcheck -- a no-op after the explicit rollback
	if _, err = rolled.Exec(ctx, insert, ws, task); err != nil {
		t.Fatal(err)
	}
	if err = rolled.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	oracle("rolled back transaction")

	saved, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer saved.Rollback(ctx) //nolint:errcheck
	for _, statement := range []string{"SAVEPOINT kept", insert, "RELEASE SAVEPOINT kept", "SAVEPOINT dropped", insert, "ROLLBACK TO SAVEPOINT dropped", insert} {
		args := []any{}
		if statement == insert {
			args = []any{ws, task}
		}
		if _, err = saved.Exec(ctx, statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	before = f.read(ws)
	if err = saved.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	oracle("savepoints")
	if after := f.read(ws); after.EventCount != before.EventCount+2 {
		t.Fatalf("savepoints: count %d then %d, want two kept inserts", before.EventCount, after.EventCount)
	}

	before = f.read(ws)
	foreign := f.task(f.other)
	f.exec(insert, f.other, foreign)
	if after := f.read(ws); after != before {
		t.Fatalf("another workspace's event moved the validation: %+v then %+v", before, after)
	}
	if count, maxID := f.events(f.other); f.read(f.other).EventCount != count || f.read(f.other).EventMaxID != maxID {
		t.Fatalf("the other workspace's counters differ from its oracle %d/%d", count, maxID)
	}
}

// TestActivityRevisionConcurrentWritersIntegration proves two writers that
// touch the workspace and the shared users key in opposite statement order
// take no counter lock before commit, both commit, and neither loses a delta.
func TestActivityRevisionConcurrentWritersIntegration(t *testing.T) {
	f := newActivityRevisionFixture(t)
	st, ctx, ws := f.st, f.ctx, f.ws
	taskA, taskB := f.task(ws), f.task(ws)
	userA, err := st.queries.InsertIdentityUser(ctx, identityUserInsert("usr_a_"+core.NewTaskID(), "a-"+core.NewTaskID()+"@example.test", "A"))
	if err != nil {
		t.Fatal(err)
	}
	userB, err := st.queries.InsertIdentityUser(ctx, identityUserInsert("usr_b_"+core.NewTaskID(), "b-"+core.NewTaskID()+"@example.test", "B"))
	if err != nil {
		t.Fatal(err)
	}
	var wsRevision, usersRevision int64
	revisions := func() (int64, int64, int64) {
		t.Helper()
		var w, g, events int64
		if err := st.pool.QueryRow(ctx, `SELECT coalesce((SELECT revision FROM workspace_activity_revisions WHERE workspace_id=$1),0), coalesce((SELECT revision FROM workspace_activity_revisions WHERE workspace_id='__global_users__'),0), coalesce((SELECT event_count FROM workspace_activity_revisions WHERE workspace_id=$1),0)`, ws).Scan(&w, &g, &events); err != nil {
			t.Fatal(err)
		}
		return w, g, events
	}
	wsRevision, usersRevision, eventsBefore := revisions()

	begin := func() pgx.Tx {
		t.Helper()
		tx, err := st.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
		// A wait on any lock fails the statement instead of blocking.
		if _, err = tx.Exec(ctx, `SET LOCAL lock_timeout = '2s'`); err != nil {
			t.Fatal(err)
		}
		return tx
	}
	first, second := begin(), begin()
	run := func(tx pgx.Tx, sql string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	// first: workspace then users. second: users then workspace.
	run(first, `UPDATE tasks SET title='first' WHERE id=$1`, taskA)
	run(second, `UPDATE users SET display_name='second' WHERE id=$1`, userB.ID)
	run(first, `UPDATE users SET display_name='first' WHERE id=$1`, userA.ID)
	run(second, `UPDATE tasks SET title='second' WHERE id=$1`, taskB)
	run(first, `INSERT INTO events (workspace_id, task_id, kind, actor_id, actor_role, payload_json, at) VALUES ($1,$2,'task.noted','system','system','{}',now())`, ws, taskA)
	run(second, `INSERT INTO events (workspace_id, task_id, kind, actor_id, actor_role, payload_json, at) VALUES ($1,$2,'task.noted','system','system','{}',now())`, ws, taskB)

	// Before either commit, a third session can lock both counter rows at
	// once: no capture trigger holds one.
	probe, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Rollback(ctx) //nolint:errcheck -- a no-op after the explicit rollback
	var locked int
	if err = probe.QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM workspace_activity_revisions WHERE workspace_id IN ($1, '__global_users__') FOR UPDATE NOWAIT) l`, ws).Scan(&locked); err != nil {
		t.Fatalf("a counter row is locked before commit: %v", err)
	}
	if err = probe.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if w, g, _ := revisions(); w != wsRevision || g != usersRevision {
		t.Fatalf("uncommitted writes are visible in the counters: %d/%d from %d/%d", w, g, wsRevision, usersRevision)
	}

	done := make(chan error, 2)
	go func() { done <- first.Commit(ctx) }()
	go func() { done <- second.Commit(ctx) }()
	for range 2 {
		if err := <-done; err != nil {
			t.Fatalf("commit: %v", err)
		}
	}
	f.requireNoStaged()
	w, g, events := revisions()
	if w != wsRevision+2 || g != usersRevision+2 || events != eventsBefore+2 {
		t.Fatalf("counters after both commits = revision %d, users %d, events %d; want %d, %d, %d", w, g, events, wsRevision+2, usersRevision+2, eventsBefore+2)
	}
	if count, maxID := f.events(ws); f.read(ws).EventCount != count || f.read(ws).EventMaxID != maxID {
		t.Fatalf("event counters differ from the oracle %d/%d", count, maxID)
	}
}

// TestActivityRevisionDeadlinesIntegration proves the passed-deadline count
// still covers every timestamp column of work_orders, with an inclusive
// comparison and nulls left out: it equals a direct count over every
// timestamp column at several instants, and time passing changes only it.
func TestActivityRevisionDeadlinesIntegration(t *testing.T) {
	f := newActivityRevisionFixtureOn(t, newInstalledIdentityStore(t, 0))
	st, ctx, ws := f.st, f.ctx, f.ws
	base := time.Now().UTC().Truncate(time.Microsecond)
	for i, deadline := range []time.Duration{time.Minute, 2 * time.Hour} {
		task := f.task(ws)
		job := task + "-implement-1"
		if err := st.CreateJob(ctx, core.Job{ID: job, TaskID: task, Stage: core.StageImplement, State: core.JobPending}); err != nil {
			t.Fatal(err)
		}
		order := core.WorkOrder{ID: job, TaskID: task, JobID: job, Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: base.Add(-time.Hour), QueueDeadline: base.Add(deadline)}
		if i == 1 {
			order.NextRetryAt = base.Add(30 * time.Minute)
		}
		if err := storetest.CreateWorkOrder(ctx, st, order); err != nil {
			t.Fatal(err)
		}
	}
	var columns []string
	if err := st.pool.QueryRow(ctx, `SELECT array_agg(column_name::text ORDER BY ordinal_position) FROM information_schema.columns WHERE table_schema=current_schema() AND table_name='work_orders' AND data_type LIKE 'timestamp%'`).Scan(&columns); err != nil {
		t.Fatal(err)
	}
	if len(columns) < 10 {
		t.Fatalf("work_orders has %d timestamp columns: %v", len(columns), columns)
	}
	terms := make([]string, 0, len(columns))
	for _, column := range columns {
		terms = append(terms, "(CASE WHEN "+pgx.Identifier{column}.Sanitize()+" <= $2 THEN 1 ELSE 0 END)")
	}
	oracle := `SELECT coalesce(sum(` + strings.Join(terms, "+") + `), 0) FROM work_orders WHERE workspace_id=$1`
	previous := store.ActivityValidation{}
	for i, at := range []time.Time{base.Add(-2 * time.Hour), base, base.Add(time.Minute), base.Add(31 * time.Minute), base.Add(3 * time.Hour)} {
		var want int64
		if err := st.pool.QueryRow(ctx, oracle, ws, at).Scan(&want); err != nil {
			t.Fatal(err)
		}
		got, err := st.ReadActivityValidation(ctx, at)
		if err != nil {
			t.Fatal(err)
		}
		if got.PassedDeadlines != want {
			t.Fatalf("at %s passed = %d, oracle %d", at, got.PassedDeadlines, want)
		}
		if i > 0 && (got.Signature != previous.Signature || got.EventCount != previous.EventCount || got.EventMaxID != previous.EventMaxID) {
			t.Fatalf("time passing changed more than the deadline count: %+v then %+v", previous, got)
		}
		if i > 0 && got.PassedDeadlines < previous.PassedDeadlines {
			t.Fatalf("the deadline count fell from %d to %d", previous.PassedDeadlines, got.PassedDeadlines)
		}
		previous = got
	}
}

// TestActivityRevisionReadErrorIntegration proves the read returns its
// discovery and query errors rather than zeros, and that a fault in the
// commit flush fails the ordinary write that staged it: the write's rows and
// its staged record roll back together, and no stale counter is left.
func TestActivityRevisionReadErrorIntegration(t *testing.T) {
	f := newActivityRevisionFixtureOn(t, newInstalledIdentityStore(t, 0))
	st, ctx := f.st, f.ctx
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	// The first read of a store runs the column discovery.
	if got, err := st.ReadActivityValidation(cancelled, f.now); err == nil || got != (store.ActivityValidation{}) {
		t.Fatalf("discovery on a cancelled context = %+v, %v", got, err)
	}
	if _, err := st.ReadActivityValidation(ctx, f.now); err != nil {
		t.Fatal(err)
	}
	if got, err := st.ReadActivityValidation(cancelled, f.now); err == nil || got != (store.ActivityValidation{}) {
		t.Fatalf("query on a cancelled context = %+v, %v", got, err)
	}
	f.exec(`ALTER TABLE workspace_activity_revisions RENAME TO workspace_activity_revisions_hidden`)
	got, err := st.ReadActivityValidation(ctx, f.now)
	if err == nil || got != (store.ActivityValidation{}) {
		t.Fatalf("read without the counter table = %+v, %v; want an error and no values", got, err)
	}
	// The flush cannot find the counters, so the commit fails and the task
	// it carried is not stored.
	lost := isolationTask(f.ws, "task-lost-"+core.NewTaskID())
	lost.State = core.TaskQueued
	if err = st.CreateTask(ctx, lost); err == nil {
		t.Fatal("a write whose commit flush failed committed")
	}
	var stored, staged int
	if err = st.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM tasks WHERE id=$1), (SELECT count(*) FROM workspace_activity_revision_pending)`, lost.ID).Scan(&stored, &staged); err != nil || stored != 0 || staged != 0 {
		t.Fatalf("after the failed flush: task rows %d, staged rows %d, err %v", stored, staged, err)
	}
	f.exec(`ALTER TABLE workspace_activity_revisions_hidden RENAME TO workspace_activity_revisions`)
	before := f.read(f.ws)
	if err = st.CreateTask(ctx, lost); err != nil {
		t.Fatal(err)
	}
	if f.read(f.ws).Signature == before.Signature {
		t.Fatal("the retried write did not advance the revision")
	}
	f.exec(`ALTER TABLE workspace_activity_revisions ALTER COLUMN event_max_id TYPE text USING 'not a number'`)
	if got, err = st.ReadActivityValidation(ctx, f.now); err != nil {
		// The read casts to bigint, so a text value fails in the query.
		if got != (store.ActivityValidation{}) {
			t.Fatalf("a failed read returned values %+v", got)
		}
	} else {
		t.Fatal("a counter that is not a number read without an error")
	}
}

// TestActivityRevisionChildWriteRacesParentMoveIntegration proves a jobs or
// task_specs write that keeps its task_id is ordered against a concurrent
// move of its parent task to another workspace (component-web-task-surfaces
// v76 invariant 18), in both orders. With the child write open first, the
// move fails at once with lock_not_available and changes nothing, so the
// child's commit advances the workspace that still holds the task. With the
// move open first, the child write is seen waiting for it, and after the move
// commits the child write resolves the new workspace. Each read of the new
// workspace pairs the validation result with a direct digest of the rows that
// workspace's Board reads, and two equal results must cover equal rows.
func TestActivityRevisionChildWriteRacesParentMoveIntegration(t *testing.T) {
	for _, tc := range []struct {
		table string
		// write changes a covered column of the task's child row and keeps
		// its task_id; $1 is the task.
		write string
	}{
		{"jobs", `UPDATE jobs SET harness=harness||'x' WHERE task_id=$1`},
		{"task_specs", `UPDATE task_specs SET agent=agent||'x' WHERE task_id=$1`},
	} {
		t.Run(tc.table, func(t *testing.T) {
			f := newActivityRevisionFixture(t)
			st, ctx := f.st, f.ctx
			task := f.task(f.ws)
			if err := st.CreateJob(ctx, core.Job{ID: task + "-implement-1", TaskID: task, Stage: core.StageImplement, State: core.JobPending}); err != nil {
				t.Fatal(err)
			}
			if _, err := st.CreateSpecVersion(ctx, core.SpecVersion{TaskID: task, Content: "plan", Acceptance: json.RawMessage(`[]`), Decomposition: json.RawMessage(`[]`), Origin: core.PlanOriginOperator}); err != nil {
				t.Fatal(err)
			}
			type observation struct {
				validation store.ActivityValidation
				rows       string
			}
			// observe reads the new workspace's validation result and the
			// rows it covers for this race: the tasks, jobs, and task_specs
			// of its tasks, without the excluded columns.
			observe := func() observation {
				t.Helper()
				var rows string
				if err := st.pool.QueryRow(ctx, `SELECT coalesce(md5(string_agg(r, '|' ORDER BY r)), '') FROM (
					SELECT 'task:' || t.id || ':' || t.workspace_id || ':' || t.title AS r FROM tasks t WHERE t.workspace_id=$1
					UNION ALL SELECT 'job:' || j.id || ':' || j.harness FROM jobs j JOIN tasks t ON t.id=j.task_id WHERE t.workspace_id=$1
					UNION ALL SELECT 'spec:' || s.task_id || ':' || s.version || ':' || s.agent FROM task_specs s JOIN tasks t ON t.id=s.task_id WHERE t.workspace_id=$1) covered`, f.other).Scan(&rows); err != nil {
					t.Fatal(err)
				}
				return observation{validation: f.read(f.other), rows: rows}
			}
			seen := []observation{observe()}
			move := `UPDATE tasks SET workspace_id=$2 WHERE id=$1`

			// The child write first: the move fails without waiting.
			oldBefore, newBefore := f.revision(f.ws), f.revision(f.other)
			child, err := st.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer child.Rollback(ctx) //nolint:errcheck -- a no-op after the commit
			if _, err = child.Exec(ctx, tc.write, task); err != nil {
				t.Fatal(err)
			}
			if err = requireMoveRefused(ctx, st, task, f.other); err != nil {
				t.Fatal(err)
			}
			seen = append(seen, observe())
			if err = child.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			f.requireNoStaged()
			seen = append(seen, observe())
			// The refused move changed nothing, so the child's commit
			// advances only the workspace that still holds the task.
			if f.revision(f.ws) <= oldBefore || f.revision(f.other) != newBefore {
				t.Fatalf("the child write before the refused move: old revision %d then %d, want an advance; new %d then %d, want no change", oldBefore, f.revision(f.ws), newBefore, f.revision(f.other))
			}

			// The move first: the child write waits for it. The test
			// observes that wait, so a write that is merely slow cannot pass
			// without the race. The child write runs in its own transaction,
			// so the revisions are read once after the move's commit and
			// again after the child's commit.
			oldBefore, newBefore = f.revision(f.ws), f.revision(f.other)
			mover, err := st.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer mover.Rollback(ctx) //nolint:errcheck -- a no-op after the commit
			if _, err = mover.Exec(ctx, move, task, f.other); err != nil {
				t.Fatalf("move: %v", err)
			}
			writer, err := st.pool.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}
			writerTx, err := writer.Begin(ctx)
			if err != nil {
				writer.Release()
				t.Fatal(err)
			}
			written := make(chan error, 1)
			writerDone := make(chan struct{})
			go func() {
				defer close(writerDone)
				_, err := writerTx.Exec(ctx, tc.write, task)
				written <- err
			}()
			// The connection goes back to the pool only after the write
			// returns. Ending the move first lets a waiting write finish
			// when the test stops early.
			defer func() {
				_ = mover.Rollback(context.Background())
				<-writerDone
				_ = writerTx.Rollback(context.Background())
				writer.Release()
			}()
			if err = awaitLockWait(ctx, st, writer.Conn().PgConn().PID(), written); err != nil {
				t.Fatalf("the child write did not wait for the open move: %v", err)
			}
			seen = append(seen, observe())
			if err = mover.Commit(ctx); err != nil {
				t.Fatalf("move commit: %v", err)
			}
			if err = <-written; err != nil {
				t.Fatalf("child write after the move: %v", err)
			}
			// The move alone, with the child write still open, advances
			// both workspaces.
			oldMoved, newMoved := f.revision(f.ws), f.revision(f.other)
			if oldMoved <= oldBefore || newMoved <= newBefore {
				t.Fatalf("the move left a workspace revision unchanged: old %d then %d, new %d then %d", oldBefore, oldMoved, newBefore, newMoved)
			}
			seen = append(seen, observe())
			if err = writerTx.Commit(ctx); err != nil {
				t.Fatalf("child commit after the move: %v", err)
			}
			f.requireNoStaged()
			seen = append(seen, observe())
			// The child write resolved the new workspace, so its commit
			// advances only that one.
			if f.revision(f.ws) != oldMoved || f.revision(f.other) <= newMoved {
				t.Fatalf("the child write after the move: old revision %d then %d, want no change; new %d then %d, want an advance", oldMoved, f.revision(f.ws), newMoved, f.revision(f.other))
			}
			for i := range seen {
				for j := i + 1; j < len(seen); j++ {
					if seen[i].validation == seen[j].validation && seen[i].rows != seen[j].rows {
						t.Fatalf("reads %d and %d of the new workspace have the same validation result %+v over different rows", i, j, seen[i].validation)
					}
				}
			}
			var workspace string
			if err = st.pool.QueryRow(ctx, `SELECT workspace_id FROM tasks WHERE id=$1`, task).Scan(&workspace); err != nil || workspace != f.other {
				t.Fatalf("task workspace = %q, err %v; want the move to apply", workspace, err)
			}
		})
	}
}

// TestActivityRevisionChildWriteLockOrderIntegration proves the parent-task
// lock a jobs write takes for its scope adds no lock cycle with the order
// claim and release paths, which take FOR NO KEY UPDATE on the task to
// refresh its activity columns. A release updates its job and then
// refreshes (worker.go). A claim of another order of the same task updates
// its job, refreshes, and then reads the task FOR UPDATE
// (work_orders_store.go). The release runs its job update first, the claim
// runs until it waits, and then the release refreshes. A weaker lock held
// from the release's job update would let the claim's refresh pass, block
// its FOR UPDATE, and deadlock the release's refresh. Both must commit.
func TestActivityRevisionChildWriteLockOrderIntegration(t *testing.T) {
	f := newActivityRevisionFixture(t)
	st, ctx := f.st, f.ctx
	task := f.task(f.ws)
	released, claimed := task+"-review-1", task+"-review-2"
	for _, id := range []string{released, claimed} {
		if err := st.CreateJob(ctx, core.Job{ID: id, TaskID: task, Stage: core.StageReview, State: core.JobPending}); err != nil {
			t.Fatal(err)
		}
	}
	refresh := `SELECT id FROM tasks WHERE workspace_id=$1 AND id=$2 FOR NO KEY UPDATE`
	release, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer release.Rollback(ctx) //nolint:errcheck -- a no-op after the commit
	if _, err = release.Exec(ctx, `UPDATE jobs SET state='pending',started_at=NULL,ended_at=NULL,updated_at=now() WHERE id=$1`, released); err != nil {
		t.Fatal(err)
	}
	claimPID := make(chan uint32, 1)
	claimDone := make(chan error, 1)
	go func() {
		claimDone <- func() error {
			claim, err := st.pool.Begin(ctx)
			if err != nil {
				return err
			}
			defer claim.Rollback(ctx) //nolint:errcheck -- a no-op after the commit
			claimPID <- claim.Conn().PgConn().PID()
			for _, statement := range []struct {
				sql  string
				args []any
			}{
				{`UPDATE jobs SET state='running', updated_at=now() WHERE id=$1`, []any{claimed}},
				{refresh, []any{f.ws, task}},
				{`SELECT state FROM tasks WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, []any{f.ws, task}},
			} {
				if _, err := claim.Exec(ctx, statement.sql, statement.args...); err != nil {
					return err
				}
			}
			return claim.Commit(ctx)
		}()
	}()
	var pid uint32
	select {
	case pid = <-claimPID:
	case err = <-claimDone:
		if err != nil {
			t.Fatalf("the claim failed before it was watched: %v", err)
		}
		// The claim already committed; its PID was sent first.
		pid = <-claimPID
		claimDone <- nil
	}
	// Let the claim run until it waits on a lock the release holds, or ends.
	var claimErr error
	claimEnded := false
	switch err = awaitLockWait(ctx, st, pid, claimDone); {
	case err == nil:
	case err == errEndedWithoutLockWait:
		// The claim committed without waiting; its nil result is back on
		// claimDone.
	case errors.Is(err, errEndedWithoutLockWait):
		claimEnded, claimErr = true, err
	default:
		t.Fatalf("watching the claim: %v", err)
	}
	releaseErr := func() error {
		if _, err := release.Exec(ctx, refresh, f.ws, task); err != nil {
			return err
		}
		return release.Commit(ctx)
	}()
	if !claimEnded {
		claimErr = <-claimDone
	}
	if releaseErr != nil || claimErr != nil {
		t.Fatalf("release err=%v, claim err=%v; want both to commit", releaseErr, claimErr)
	}
	f.requireNoStaged()
}

// errEndedWithoutLockWait reports that the watched statement finished before
// its connection was seen waiting on a lock.
var errEndedWithoutLockWait = errors.New("the statement ended without waiting on a lock")

// awaitLockWait returns nil once the backend pid is seen waiting on a heavy
// lock. If done delivers first, it returns that result wrapped in
// errEndedWithoutLockWait; a nil result is put back for the caller. It gives
// up after ten seconds, and each observation query ends by that deadline.
func awaitLockWait(ctx context.Context, st *Store, pid uint32, done chan error) error {
	deadline := time.Now().Add(10 * time.Second)
	for {
		select {
		case err := <-done:
			if err == nil {
				done <- nil
				return errEndedWithoutLockWait
			}
			return fmt.Errorf("%w: %v", errEndedWithoutLockWait, err)
		default:
		}
		var waiting bool
		queryCtx, cancel := context.WithDeadline(ctx, deadline)
		err := st.pool.QueryRow(queryCtx, `SELECT coalesce(bool_or(wait_event_type='Lock'), false) FROM pg_stat_activity WHERE pid=$1`, int32(pid)).Scan(&waiting)
		cancel()
		if err != nil {
			if time.Now().After(deadline) {
				return fmt.Errorf("no lock wait within ten seconds: %w", err)
			}
			return err
		}
		if waiting {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("no lock wait within ten seconds")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestActivityRevisionTaskFirstChildWriteIntegration proves the capture
// triggers add no lock cycle with a path that locks a task first and then
// updates its jobs, as task cancellation does (tasks_store.go: cancelTaskTx
// reads the task FOR UPDATE, then cancelWorkOrdersTx updates its unfinished
// jobs). While cancellation holds the task, a second connection updates a
// covered non-key column of that task's job with no event. That write must
// commit without waiting for the task row, as it did before the triggers,
// and cancellation then updates the job and commits.
func TestActivityRevisionTaskFirstChildWriteIntegration(t *testing.T) {
	for _, tc := range []struct {
		table string
		// write changes a covered non-key column of the task's child row
		// with no event; $1 is the task.
		write string
		// cancel is the task-first path's own child write; $1 is the task.
		cancel string
	}{
		{"jobs", `UPDATE jobs SET harness=harness||'x' WHERE task_id=$1`, `UPDATE jobs SET state='failed',ended_at=now(),updated_at=now() WHERE task_id=$1 AND state<>'done'`},
		{"task_specs", `UPDATE task_specs SET agent=agent||'x' WHERE task_id=$1`, `UPDATE task_specs SET approved=true WHERE task_id=$1`},
	} {
		t.Run(tc.table, func(t *testing.T) {
			f := newActivityRevisionFixture(t)
			st, ctx := f.st, f.ctx
			task := f.task(f.ws)
			if err := st.CreateJob(ctx, core.Job{ID: task + "-implement-1", TaskID: task, Stage: core.StageImplement, State: core.JobPending}); err != nil {
				t.Fatal(err)
			}
			if _, err := st.CreateSpecVersion(ctx, core.SpecVersion{TaskID: task, Content: "plan", Acceptance: json.RawMessage(`[]`), Decomposition: json.RawMessage(`[]`), Origin: core.PlanOriginOperator}); err != nil {
				t.Fatal(err)
			}
			cancel, err := st.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer cancel.Rollback(ctx) //nolint:errcheck -- a no-op after the commit
			if _, err = cancel.Exec(ctx, `SELECT state FROM tasks WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, f.ws, task); err != nil {
				t.Fatal(err)
			}
			writer, err := st.pool.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Release()
			written := make(chan error, 1)
			go func() {
				_, err := writer.Exec(ctx, tc.write, task)
				written <- err
			}()
			// The event-free write must finish while the task is held. A
			// lock wait here is the cycle: the write would hold the child
			// row and wait for the task row that cancellation holds.
			switch err = awaitLockWait(ctx, st, writer.Conn().PgConn().PID(), written); {
			case err == errEndedWithoutLockWait:
				// The write committed without waiting.
				<-written
			case errors.Is(err, errEndedWithoutLockWait):
				t.Fatalf("child write: %v", err)
			default:
				// Let cancellation reach the child row, so the cycle shows.
				_, cancelErr := cancel.Exec(ctx, tc.cancel, task)
				t.Fatalf("the child write waited for the task row that cancellation holds (%v); then cancellation's child write returned %v and the child write returned %v", err, cancelErr, <-written)
			}
			if _, err = cancel.Exec(ctx, tc.cancel, task); err != nil {
				t.Fatalf("cancellation's child write: %v", err)
			}
			if err = cancel.Commit(ctx); err != nil {
				t.Fatalf("cancellation commit: %v", err)
			}
			f.requireNoStaged()
		})
	}
}

// revision reads ws's stored activity revision, zero when it has no row.
func (f *activityRevisionFixture) revision(ws string) int64 {
	f.t.Helper()
	var revision int64
	if err := f.st.pool.QueryRow(f.ctx, `SELECT coalesce((SELECT revision FROM workspace_activity_revisions WHERE workspace_id=$1), 0)`, ws).Scan(&revision); err != nil {
		f.t.Fatal(err)
	}
	return revision
}

// requireMoveRefused runs a raw move of task to workspace on its own
// connection and requires it to end without waiting on a lock, with
// lock_not_available, and to leave the task where it was. The connection runs
// with lock_timeout off, so a lock timeout, which raises the same SQLSTATE,
// cannot stand in for the trigger's NOWAIT: a move that waits stays waiting
// until the watch sees it.
func requireMoveRefused(ctx context.Context, st *Store, task, workspace string) error {
	mover, err := st.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer mover.Release()
	if _, err = mover.Exec(ctx, `SET lock_timeout = 0`); err != nil {
		return err
	}
	defer mover.Exec(context.Background(), `RESET lock_timeout`) //nolint:errcheck -- a cancelled move closes the connection
	var before string
	if err = st.pool.QueryRow(ctx, `SELECT workspace_id FROM tasks WHERE id=$1`, task).Scan(&before); err != nil {
		return err
	}
	moveCtx, cancelMove := context.WithCancel(ctx)
	defer cancelMove()
	moved := make(chan error, 1)
	var moveErr error
	moverDone := make(chan struct{})
	go func() {
		defer close(moverDone)
		_, moveErr = mover.Exec(moveCtx, `UPDATE tasks SET workspace_id=$2 WHERE id=$1`, task, workspace)
		moved <- moveErr
	}()
	watchErr := awaitLockWait(ctx, st, mover.Conn().PgConn().PID(), moved)
	if !errors.Is(watchErr, errEndedWithoutLockWait) {
		// A waiting move is the failure; cancel it so the connection can
		// go back to the pool.
		cancelMove()
		<-moverDone
		return fmt.Errorf("the contested move waited on a lock or was not watched: %v (move returned %v)", watchErr, moveErr)
	}
	<-moverDone
	var pgErr *pgconn.PgError
	if !errors.As(moveErr, &pgErr) || pgErr.Code != "55P03" {
		return fmt.Errorf("the contested move returned %v, want lock_not_available (55P03)", moveErr)
	}
	var after string
	if err = st.pool.QueryRow(ctx, `SELECT workspace_id FROM tasks WHERE id=$1`, task).Scan(&after); err != nil {
		return err
	}
	if after != before {
		return fmt.Errorf("the refused move changed the task's workspace from %s to %s", before, after)
	}
	return nil
}

// TestActivityRevisionMoveAgainstReleaseIntegration proves a raw workspace
// move adds no lock cycle with a store path that writes a child row first
// and then locks the task. A release (worker.go: ReleaseWorkerClaimCommand)
// updates its job and then takes the task row, either FOR NO KEY UPDATE in
// refreshTaskActivityColumns or FOR KEY SHARE in the foreign-key check of
// its task event. A move that starts between those two steps fails at once
// with lock_not_available and changes nothing, the release then takes the
// task row and commits, and a move retried after the release succeeds and
// advances both workspace revisions.
func TestActivityRevisionMoveAgainstReleaseIntegration(t *testing.T) {
	for _, next := range []struct {
		name string
		// sql is the release's next lock on the task; $1 is the
		// workspace and $2 the task.
		sql string
	}{
		{"activity refresh", `SELECT id FROM tasks WHERE workspace_id=$1 AND id=$2 FOR NO KEY UPDATE`},
		{"task event", `INSERT INTO events (workspace_id, task_id, kind, actor_id, actor_role, payload_json, at) VALUES ($1,$2,'work_order.released','system','system','{}',now())`},
	} {
		t.Run(next.name, func(t *testing.T) {
			f := newActivityRevisionFixture(t)
			st, ctx := f.st, f.ctx
			task := f.task(f.ws)
			job := task + "-review-1"
			if err := st.CreateJob(ctx, core.Job{ID: job, TaskID: task, Stage: core.StageReview, State: core.JobRunning}); err != nil {
				t.Fatal(err)
			}
			release, err := st.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer release.Rollback(ctx) //nolint:errcheck -- a no-op after the commit
			if _, err = release.Exec(ctx, `UPDATE jobs SET state='pending',started_at=NULL,ended_at=NULL,updated_at=now() WHERE id=$1`, job); err != nil {
				t.Fatal(err)
			}
			if err = requireMoveRefused(ctx, st, task, f.other); err != nil {
				t.Fatal(err)
			}
			if _, err = release.Exec(ctx, next.sql, f.ws, task); err != nil {
				t.Fatalf("the release's next task lock: %v", err)
			}
			if err = release.Commit(ctx); err != nil {
				t.Fatalf("release commit: %v", err)
			}
			f.requireNoStaged()

			oldBefore, newBefore := f.revision(f.ws), f.revision(f.other)
			if _, err = st.pool.Exec(ctx, `UPDATE tasks SET workspace_id=$2 WHERE id=$1`, task, f.other); err != nil {
				t.Fatalf("retried move: %v", err)
			}
			f.requireNoStaged()
			if f.revision(f.ws) <= oldBefore || f.revision(f.other) <= newBefore {
				t.Fatalf("the move left a workspace revision unchanged: old %d then %d, new %d then %d", oldBefore, f.revision(f.ws), newBefore, f.revision(f.other))
			}
			var workspace string
			if err = st.pool.QueryRow(ctx, `SELECT workspace_id FROM tasks WHERE id=$1`, task).Scan(&workspace); err != nil || workspace != f.other {
				t.Fatalf("task workspace = %q, err %v; want the retried move to apply", workspace, err)
			}
		})
	}
}
