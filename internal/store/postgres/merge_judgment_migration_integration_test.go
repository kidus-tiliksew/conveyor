package postgres

import (
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

const mergeJudgedMigrationVersion = 210

var scopeCheckKind = regexp.MustCompile(`'([a-z_]+\.[a-z_]+)'::text`)

// TestMergeJudgmentScopeMigrationIntegration upgrades the schema just before
// the merge judgment migration. A wrong event rule could refuse events that
// Conveyor writes today, so the test reads the rule from the database on both
// sides and shows that one added kind is the whole difference.
func TestMergeJudgmentScopeMigrationIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, mergeJudgedMigrationVersion-1)
	ctx := store.WithActor(t.Context(), store.SystemActor())
	workspace := "merge-judged-" + core.NewTaskID()
	if _, err := st.BootstrapWorkspaceConfig(store.WithWorkspace(ctx, workspace), isolationConfig(workspace)); err != nil {
		t.Fatal(err)
	}
	taskID := core.NewTaskID()
	if _, err := st.pool.Exec(ctx, `INSERT INTO tasks
		(id,workspace_id,source,title,body,class,escalation_level,repo_name,base_branch,branch,state,created_at,mode,spec_approval,merge_approval)
		VALUES ($1,$2,'test','merge judgment','','','L2',(SELECT name FROM repos WHERE workspace_id=$2 ORDER BY name LIMIT 1),'main',$3,'queued',$4,'',true,true)`,
		taskID, workspace, "conveyor/task-"+taskID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	const judged = "system_design.merge_judged"
	// insert writes one event. An empty task or job is stored as NULL.
	insert := func(kind, task, job string) error {
		_, err := st.pool.Exec(ctx, `INSERT INTO events(workspace_id,task_id,job_id,kind,actor_id,actor_role,payload_json,at)
			VALUES($1,NULLIF($2,''),NULLIF($3,''),$4,'system','system',jsonb_build_object('delivery_task_id',$5::text),now())`, workspace, task, job, kind, taskID)
		return err
	}
	accepts := func(when, kind, task, job string) {
		t.Helper()
		if err := insert(kind, task, job); err != nil {
			t.Fatalf("%s refused %s (task %q): %v", when, kind, task, err)
		}
	}
	refuses := func(when, kind, task, job string) {
		t.Helper()
		var refused *pgconn.PgError
		if err := insert(kind, task, job); !errors.As(err, &refused) || refused.ConstraintName != "events_scope_check" {
			t.Fatalf("%s: %s (task %q, job %q) gave %v, want a refusal by events_scope_check", when, kind, task, job, err)
		}
	}
	rule := func() (string, []string) {
		t.Helper()
		var definition string
		if err := st.pool.QueryRow(ctx, `SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid='events'::regclass AND conname='events_scope_check'`).Scan(&definition); err != nil {
			t.Fatal(err)
		}
		var kinds []string
		for _, match := range scopeCheckKind.FindAllStringSubmatch(definition, -1) {
			kinds = append(kinds, match[1])
		}
		return definition, kinds
	}
	const ledger = `SELECT id,workspace_id,task_id,job_id,kind,actor_id,actor_role,payload_json,at FROM events`

	before, earlier := rule()
	if len(earlier) == 0 || slices.Contains(earlier, judged) {
		t.Fatalf("the rule before the migration lists %v", earlier)
	}
	exercise := func(when string) {
		t.Helper()
		for _, kind := range earlier {
			accepts(when, kind, "", "")
		}
		accepts(when, "merge.confirmed", taskID, "")
		accepts(when, "workspace.unrelated_kind", taskID, "")
		refuses(when, "workspace.unrelated_kind", "", "")
		refuses(when, earlier[0], "", "job-of-no-task")
	}
	exercise("the schema before the migration")
	refuses("the schema before the migration", judged, "", "")
	accepts("the schema before the migration", judged, taskID, "")
	recorded := rowsAsJSON(t, ctx, st.pool, ledger)

	if err := migrateControlPlaneToVersion(ctx, st.pool, mergeJudgedMigrationVersion); err != nil {
		t.Fatal(err)
	}
	var applied int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM conveyor_schema_migrations WHERE version=$1 AND name='210_system_design_merge_judged.sql'`, mergeJudgedMigrationVersion).Scan(&applied); err != nil || applied != 1 {
		t.Fatalf("migration ledger rows=%d err=%v", applied, err)
	}
	if after := rowsAsJSON(t, ctx, st.pool, ledger); !slices.Equal(after, recorded) {
		t.Fatalf("the migration changed recorded events:\nbefore=%v\nafter=%v", recorded, after)
	}
	accepts("the migrated schema", judged, "", "")
	refuses("the migrated schema", judged, "", "job-of-no-task")
	accepts("the migrated schema", judged, taskID, "")
	exercise("the migrated schema")
	after, current := rule()
	if !slices.Contains(current, judged) || strings.Replace(after, "'"+judged+"'::text, ", "", 1) != before {
		t.Fatalf("the rule changed by more than the one added kind:\nbefore=%s\nafter=%s", before, after)
	}
}
