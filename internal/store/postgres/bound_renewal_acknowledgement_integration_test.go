package postgres

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// TestBoundRenewalAcknowledgementOnOneConnectionIntegration runs the bound
// renewal acknowledgement cases on a store whose pool holds one connection
// (component-mcp-protocol v48 invariant 8; component-work-orders invariants
// 14 and 23). The fixture is written through the shared conformance store;
// every acknowledgement runs on the one-connection store over the same
// schema. The acknowledgement's transaction holds that connection, so a read
// through the pool while it is open would wait on itself until the case's
// bounded timeout. Valid personal and Companion acknowledgements must return
// the full submitted order with its hydrated assignee, and the mismatch
// cases stay refused.
func TestBoundRenewalAcknowledgementOnOneConnectionIntegration(t *testing.T) {
	integrationDatabaseURL(t)
	poolConfig := conformanceStore(t).pool.Config()
	poolConfig.MaxConns, poolConfig.MinConns = 1, 0
	pool, err := pgxpool.NewWithConfig(t.Context(), poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	oneConnection := newStore(pool)
	t.Cleanup(oneConnection.Close)
	if got := oneConnection.pool.Config().MaxConns; got != 1 {
		t.Fatalf("pool MaxConns = %d, want 1", got)
	}
	storetest.RunBoundRenewalAcknowledgement(t, storetest.Factory{
		Capabilities: storetest.Capabilities{Identity: true, Membership: true, Tokens: true},
		New: func(t *testing.T, repos []config.Repo) storetest.Fixture {
			t.Helper()
			st := conformanceStore(t)
			workspace := "one-connection-" + core.NewTaskID()
			ctx := store.WithActor(store.WithWorkspace(t.Context(), workspace), store.SystemActor())
			cfg := &config.Config{Workspace: workspace, Repos: repos, Routing: config.Routing{Stages: map[string]config.StageRoute{
				"implement": {Timeout: time.Hour}, "review": {Execution: config.ExecutionMCP, Timeout: time.Hour},
			}}}
			if _, err := st.BootstrapWorkspaceConfig(ctx, cfg); err != nil {
				t.Fatal(err)
			}
			return storetest.Fixture{Backend: st, Context: ctx, Workspace: workspace, Config: cfg}
		},
	}, storetest.BoundRenewalAcknowledgementOptions{HydratesAssignee: true, Acknowledger: oneConnection})
}

// TestBoundWritesTakeTheTaskOperationLockFirstIntegration proves that each
// bound claim write takes its task's task-operation lock before it locks the
// bound order row (component-mcp-protocol v48 invariant 8; the lock order in
// lifecycle_store.go). A raw transaction holds the task-operation lock, as
// task cancellation does. The bound write must wait there holding no order
// row, so the raw transaction then takes the task row and the order row
// FOR UPDATE NOWAIT, in cancellation's order. After it commits, the write
// completes. With the order row locked first, the write would finish
// without waiting or hold the row the NOWAIT lock needs, and cancellation
// and the write could deadlock.
func TestBoundWritesTakeTheTaskOperationLockFirstIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 0)
	workspace := "bound-lock-order-" + core.NewTaskID()
	system := store.WithActor(store.WithWorkspace(t.Context(), workspace), store.SystemActor())
	if _, err := st.CreateWorkspace(system, workspace, workspace, &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "repo", URL: "https://example.test/repo.git", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	user, err := st.ProvisionIdentityUser(system, "bound-lock-order-"+core.NewTaskID()+"@example.test", "Lock order person")
	if err != nil {
		t.Fatal(err)
	}
	writes := map[string]func(ctx context.Context, order core.WorkOrder) error{
		"AppendEvent": func(ctx context.Context, order core.WorkOrder) error {
			return st.AppendEvent(ctx, core.Event{TaskID: order.TaskID, JobID: order.JobID, Kind: "transcript.self_reported", Payload: core.JSONPayload(map[string]any{"self_reported": true})})
		},
		"UpdateJob": func(ctx context.Context, order core.WorkOrder) error {
			jobs, err := st.ListJobs(system, order.TaskID)
			if err != nil {
				return err
			}
			for _, job := range jobs {
				if job.ID == order.JobID {
					return st.UpdateJob(ctx, job)
				}
			}
			return fmt.Errorf("job %s not found", order.JobID)
		},
		"UpsertTranscript": func(ctx context.Context, order core.WorkOrder) error {
			return st.UpsertTranscript(ctx, core.Transcript{JobID: order.JobID, URI: "artifact://lock-order", CreatedAt: time.Now().UTC()})
		},
		"CreateArtifact": func(ctx context.Context, order core.WorkOrder) error {
			content := []byte("lock order " + order.ID)
			_, err := st.CreateArtifact(ctx, core.Artifact{ID: fmt.Sprintf("%x", sha256.Sum256(content)), Workspace: workspace, Name: order.ID + "-lock-order.txt", ContentType: "text/plain",
				SizeBytes: int64(len(content)), Role: core.ArtifactRoleGeneratedAudit, TaskID: order.TaskID}, content)
			return err
		},
	}
	for name, write := range writes {
		t.Run(name, func(t *testing.T) {
			order := core.WorkOrder{ID: forumFaultClaim(t, st, system, user.ID)}
			if order, err = st.GetWorkOrder(system, order.ID); err != nil {
				t.Fatal(err)
			}
			bound := store.WithClaimBinding(system, store.ClaimBinding{WorkOrderID: order.ID, SessionID: order.SessionID, ClaimantID: order.ClaimantID})
			holder, err := st.pool.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer holder.Rollback(context.Background()) //nolint:errcheck
			if _, err := holder.Exec(t.Context(), "SELECT pg_advisory_xact_lock(hashtext($1))", "conveyor:task-operation:"+workspace+":"+order.TaskID); err != nil {
				t.Fatal(err)
			}
			bounded, cancel := context.WithTimeout(bound, 20*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- write(bounded, order) }()
			select {
			case err := <-done:
				t.Fatalf("the bound %s finished while the task-operation lock was held: err=%v", name, err)
			case <-time.After(500 * time.Millisecond):
			}
			if _, err := holder.Exec(t.Context(), "SELECT id FROM tasks WHERE workspace_id=$1 AND id=$2 FOR UPDATE NOWAIT", workspace, order.TaskID); err != nil {
				t.Fatalf("the waiting %s holds the task row: %v", name, err)
			}
			if _, err := holder.Exec(t.Context(), "SELECT id FROM work_orders WHERE workspace_id=$1 AND id=$2 FOR UPDATE NOWAIT", workspace, order.ID); err != nil {
				t.Fatalf("the waiting %s holds the order row: %v", name, err)
			}
			if err := holder.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("the bound %s after the lock was released: %v", name, err)
				}
			case <-time.After(20 * time.Second):
				t.Fatalf("the bound %s did not finish after the lock was released", name)
			}
		})
	}
}
