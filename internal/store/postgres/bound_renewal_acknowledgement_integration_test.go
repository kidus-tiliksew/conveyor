package postgres

import (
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
