package postgres

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

func TestVerificationIndexMigrationIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 197)
	ctx := store.WithActor(t.Context(), store.SystemActor())
	// The store reads the columns of a later migration. Its statements are safe
	// to replay, so the ledger stays at 197 and the upgrade applies it again.
	telemetry, err := migrationFiles.ReadFile("migrations/199_work_order_cache_tokens.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.pool.Exec(ctx, string(telemetry)); err != nil {
		t.Fatal(err)
	}
	polish, err := migrationFiles.ReadFile("migrations/203_advisory_polish_fast_close.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.pool.Exec(ctx, string(polish)); err != nil {
		t.Fatal(err)
	}
	failedPolish, err := migrationFiles.ReadFile("migrations/208_failed_polish_review.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.pool.Exec(ctx, string(failedPolish)); err != nil {
		t.Fatal(err)
	}
	// A claim binds and ends work-order tokens, so the token table of
	// migration 226 must exist too. Its statements are safe to replay.
	tokens, err := migrationFiles.ReadFile("migrations/226_work_order_tokens.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.pool.Exec(ctx, string(tokens)); err != nil {
		t.Fatal(err)
	}
	workspace := "verification-index-" + core.NewTaskID()
	if _, err := st.pool.Exec(ctx, `INSERT INTO workspaces(id,name) VALUES ($1,$1)`, workspace); err != nil {
		t.Fatal(err)
	}
	if _, err := st.pool.Exec(ctx, `INSERT INTO repos(workspace_id,name,url,default_base) VALUES ($1,'conveyor','https://example.test/conveyor','main')`, workspace); err != nil {
		t.Fatal(err)
	}
	taskID := core.NewTaskID()
	if _, err := st.pool.Exec(ctx, `INSERT INTO tasks (id,workspace_id,source,title,body,class,escalation_level,repo_name,base_branch,branch,state,created_at,mode,spec_approval,merge_approval) VALUES ($1,$2,'test','index','','','L2','conveyor','main',$3,'queued',$4,'',true,true)`, taskID, workspace, "conveyor/task-"+taskID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.pool.Exec(ctx, `INSERT INTO verification_contexts(workspace_id,id,task_id,context_id,logical_key,key_hash,state,body) VALUES ($1,'ctx',$2,'ctx','context','context','open','{}')`, workspace, taskID); err != nil {
		t.Fatal(err)
	}
	insert := `INSERT INTO verification_operations(workspace_id,id,task_id,context_id,logical_key,key_hash,state,body) VALUES ($1,$2,$3,'ctx',$2,$2,'registered',$4::jsonb)`
	body := `{"SubjectKey":"subject","StepID":"step","Target":"fixture"}`
	if _, err := st.pool.Exec(ctx, insert, workspace, "original", taskID, body); err != nil {
		t.Fatal(err)
	}
	var originalBefore string
	if err := st.pool.QueryRow(ctx, `SELECT body::text FROM verification_operations WHERE workspace_id=$1 AND id='original'`, workspace).Scan(&originalBefore); err != nil {
		t.Fatal(err)
	}
	fixtureWorkspace := workspace + "-fixture"
	fixtureCtx := store.WithActor(store.WithWorkspace(t.Context(), fixtureWorkspace), store.SystemActor())
	cfg := &config.Config{Workspace: fixtureWorkspace, Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}}
	if _, err := st.BootstrapWorkspaceConfig(fixtureCtx, cfg); err != nil {
		t.Fatal(err)
	}
	storetest.RunVerificationLegacyUpgrade(t, storetest.Fixture{Backend: st, Context: fixtureCtx, Workspace: fixtureWorkspace, Config: cfg}, func() {
		if err := Migrate(ctx, st.pool); err != nil {
			t.Fatal(err)
		}
	})
	for _, name := range []string{"verification_operations_unresolved_unscoped", "verification_operations_unresolved_identity"} {
		var def string
		if err := st.pool.QueryRow(ctx, `SELECT indexdef FROM pg_indexes WHERE schemaname=current_schema() AND indexname=$1`, name).Scan(&def); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(def, "WHERE") || !strings.Contains(def, "applied") {
			t.Fatalf("unexpected index %s: %s", name, def)
		}
		if name == "verification_operations_unresolved_unscoped" && (!strings.Contains(def, "UNIQUE") || !strings.Contains(def, "TargetResources")) {
			t.Fatalf("unexpected unscoped index: %s", def)
		}
	}
	var oldExists bool
	if err := st.pool.QueryRow(ctx, `SELECT to_regclass('verification_operations_unresolved') IS NOT NULL`).Scan(&oldExists); err != nil || oldExists {
		t.Fatalf("old index present=%v error=%v", oldExists, err)
	}
	_, err = st.pool.Exec(ctx, insert, workspace, "duplicate", taskID, body)
	var pgerr *pgconn.PgError
	if !errors.Is(translateDriverError(err), store.ErrVerificationConflict) || !errors.As(err, &pgerr) || pgerr.Code != "23505" || pgerr.ConstraintName != "verification_operations_unresolved_unscoped" {
		t.Fatalf("unscoped violation = %v", err)
	}
	otherTask := core.NewTaskID()
	if _, err := st.pool.Exec(ctx, `INSERT INTO tasks (id,workspace_id,source,title,body,class,escalation_level,repo_name,base_branch,branch,state,created_at,mode,spec_approval,merge_approval) VALUES ($1,$2,'test','index','','','L2','conveyor','main',$3,'queued',$4,'',true,true)`, otherTask, workspace, "conveyor/task-"+otherTask, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.pool.Exec(ctx, `INSERT INTO verification_contexts(workspace_id,id,task_id,context_id,logical_key,key_hash,state,body) VALUES ($1,'other-ctx',$2,'other-ctx','other-context','other-context','open','{}')`, workspace, otherTask); err != nil {
		t.Fatal(err)
	}
	if _, err := st.pool.Exec(ctx, `INSERT INTO verification_operations(workspace_id,id,task_id,context_id,logical_key,key_hash,state,body) VALUES ($1,'other-task',$2,'other-ctx','other-task','other-task','registered',$3::jsonb)`, workspace, otherTask, body); err != nil {
		t.Fatalf("cross-task retained identity: %v", err)
	}
	var originalAfter string
	if err := st.pool.QueryRow(ctx, `SELECT body::text FROM verification_operations WHERE workspace_id=$1 AND id='original'`, workspace).Scan(&originalAfter); err != nil {
		t.Fatal(err)
	}
	if originalAfter != originalBefore {
		t.Fatal("upgrade changed the retained operation")
	}
}
