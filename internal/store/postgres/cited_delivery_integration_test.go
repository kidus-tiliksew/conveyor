package postgres

import (
	"context"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

// citedTracer is the package's queryRecorder that can also run one act before
// a matching statement leaves for the database.
type citedTracer struct {
	queryRecorder
	mu      sync.Mutex
	pattern *regexp.Regexp
	act     func()
}

func (r *citedTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	r.mu.Lock()
	var act func()
	if r.act != nil && r.pattern.MatchString(data.SQL) {
		act, r.act = r.act, nil
	}
	r.mu.Unlock()
	if act != nil {
		act()
	}
	return r.queryRecorder.TraceQueryStart(ctx, conn, data)
}

func (r *citedTracer) before(pattern string, act func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pattern, r.act = regexp.MustCompile(`(?is)`+pattern), act
}

// TestCitedDeliveryReadsIntegration runs the shared driver-level cases in a
// schema of its own, so the rollback case can take the record table away.
func TestCitedDeliveryReadsIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 0)
	poolConfig := st.pool.Config()
	tracer := &citedTracer{}
	poolConfig.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(t.Context(), poolConfig)
	if err != nil {
		t.Fatal(err)
	}
	recorded := newStore(pool)
	t.Cleanup(recorded.Close)
	stages := config.Routing{Stages: map[string]config.StageRoute{
		"spec": {Timeout: 2 * time.Hour}, "implement": {Timeout: 2 * time.Hour}, "verify": {Timeout: 2 * time.Hour}, "review": {Execution: config.ExecutionMCP, Timeout: 2 * time.Hour},
	}}
	service := &workorder.Service{Store: recorded, ConfigProvider: func(context.Context) (*config.Config, error) {
		return &config.Config{Repos: []config.Repo{{Name: "conveyor", Base: "main"}}, Routing: stages}, nil
	}}
	storetest.RunCitedDeliveryReads(t, storetest.Factory{
		Capabilities: storetest.Capabilities{Identity: true, Membership: true, Tokens: true},
		New: func(t *testing.T, repos []config.Repo) storetest.Fixture {
			t.Helper()
			workspace := "cited-reads-" + core.NewTaskID()
			ctx := store.WithActor(store.WithWorkspace(t.Context(), workspace), store.SystemActor())
			cfg := &config.Config{Workspace: workspace, Repos: repos, Routing: stages}
			if _, err := st.BootstrapWorkspaceConfig(ctx, cfg); err != nil {
				t.Fatal(err)
			}
			return storetest.Fixture{Backend: st, Context: ctx, Workspace: workspace, Config: cfg}
		},
	}, storetest.CitedDeliveryReads{
		Recorded:        recorded,
		Reset:           tracer.reset,
		Statements:      tracer.snapshot,
		BeforeStatement: tracer.before,
		FailRecords: func(t *testing.T) func() {
			t.Helper()
			system := store.WithActor(t.Context(), store.SystemActor())
			if _, err := st.pool.Exec(system, `ALTER TABLE work_order_delivery RENAME TO work_order_delivery_away`); err != nil {
				t.Fatal(err)
			}
			return func() {
				if _, err := st.pool.Exec(system, `ALTER TABLE work_order_delivery_away RENAME TO work_order_delivery`); err != nil {
					t.Fatal(err)
				}
			}
		},
		Reassign: func(taskID, userID string) error {
			_, err := st.pool.Exec(store.WithActor(context.Background(), store.SystemActor()), `UPDATE tasks SET assignee_user_id=$1,assignee_companion_id=NULL WHERE id=$2`, userID, taskID)
			return err
		},
		Refresh: func(ctx context.Context, workOrderID, session string) (core.ContextFreshness, error) {
			return service.RefreshContext(ctx, workOrderID, session, "")
		},
		Claim: service.Claim,
	})
}
