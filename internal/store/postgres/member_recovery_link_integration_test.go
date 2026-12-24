package postgres

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

const memberRecoveryLinkMigrationVersion = 213

// TestMemberRecoveryKindUpgradeIntegration upgrades a schema that holds one
// recorded event of every kind admitted before the migration. The database
// itself then says which kinds each side admits.
func TestMemberRecoveryKindUpgradeIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, memberRecoveryLinkMigrationVersion-1)
	ctx := store.WithActor(t.Context(), store.SystemActor())
	workspace := "member-recovery-" + core.NewTaskID()
	if _, err := st.BootstrapWorkspaceConfig(store.WithWorkspace(ctx, workspace), isolationConfig(workspace)); err != nil {
		t.Fatal(err)
	}
	taskID := core.NewTaskID()
	if _, err := st.pool.Exec(ctx, `INSERT INTO tasks
		(id,workspace_id,source,title,body,class,escalation_level,repo_name,base_branch,branch,state,created_at,mode,spec_approval,merge_approval)
		VALUES ($1,$2,'test','member recovery','','','L2',(SELECT name FROM repos WHERE workspace_id=$2 ORDER BY name LIMIT 1),'main',$3,'queued',$4,'',true,true)`,
		taskID, workspace, "conveyor/task-"+taskID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	const sent = store.EventMemberRecoveryLinkSent
	// write stores one event. An empty task or job is stored as NULL.
	write := func(kind, task, job string) error {
		_, err := st.pool.Exec(ctx, `INSERT INTO events(workspace_id,task_id,job_id,kind,actor_id,actor_role,payload_json,at)
			VALUES($1,NULLIF($2,''),NULLIF($3,''),$4,'user:fixture','user','{}',now())`, workspace, task, job, kind)
		return err
	}
	admits := func(when, kind, task string) {
		t.Helper()
		if err := write(kind, task, ""); err != nil {
			t.Fatalf("%s refused %s (task %q): %v", when, kind, task, err)
		}
	}
	refuses := func(when, kind, job string) {
		t.Helper()
		var refused *pgconn.PgError
		if err := write(kind, "", job); !errors.As(err, &refused) || refused.ConstraintName != "events_scope_check" {
			t.Fatalf("%s: %s (job %q) gave %v, want a refusal by events_scope_check", when, kind, job, err)
		}
	}
	rule := func() (definition string, kinds []string) {
		t.Helper()
		if err := st.pool.QueryRow(ctx, `SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid='events'::regclass AND conname='events_scope_check'`).Scan(&definition); err != nil {
			t.Fatal(err)
		}
		for _, match := range scopeCheckKind.FindAllStringSubmatch(definition, -1) {
			kinds = append(kinds, match[1])
		}
		return definition, kinds
	}

	before, earlier := rule()
	if !slices.Contains(earlier, "workspace.invitation_resent") || slices.Contains(earlier, sent) {
		t.Fatalf("the rule before the migration lists %v", earlier)
	}
	exercise := func(when string) {
		t.Helper()
		for _, kind := range earlier {
			admits(when, kind, "")
		}
		admits(when, "workspace.unrelated_kind", taskID)
		refuses(when, "workspace.unrelated_kind", "")
		refuses(when, earlier[0], "job-of-no-task")
	}
	exercise("the schema before the migration")
	refuses("the schema before the migration", sent, "")
	const ledger = `SELECT id,workspace_id,task_id,job_id,kind,actor_id,actor_role,payload_json,at FROM events ORDER BY id`
	recorded := rowsAsJSON(t, ctx, st.pool, ledger)
	if len(recorded) <= len(earlier) {
		t.Fatalf("the ledger holds %d events, want more than the %d admitted kinds", len(recorded), len(earlier))
	}

	if err := migrateControlPlaneToVersion(ctx, st.pool, memberRecoveryLinkMigrationVersion); err != nil {
		t.Fatal(err)
	}
	var applied int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM conveyor_schema_migrations WHERE version=$1 AND name LIKE '%_member_recovery_link.sql'`, memberRecoveryLinkMigrationVersion).Scan(&applied); err != nil || applied != 1 {
		t.Fatalf("migration ledger rows=%d err=%v", applied, err)
	}
	if after := rowsAsJSON(t, ctx, st.pool, ledger); !slices.Equal(after, recorded) {
		t.Fatalf("the migration changed the recorded events, %d before and %d after", len(recorded), len(after))
	}
	admits("the migrated schema", sent, "")
	refuses("the migrated schema", sent, "job-of-no-task")
	exercise("the migrated schema")
	after, current := rule()
	if !slices.Contains(current, sent) || strings.Replace(after, "'"+sent+"'::text, ", "", 1) != before {
		t.Fatalf("the rule changed by more than the one added kind:\nbefore=%s\nafter=%s", before, after)
	}
}
