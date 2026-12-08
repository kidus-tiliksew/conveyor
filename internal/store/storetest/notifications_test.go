package storetest_test

import (
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// TestNotificationConformanceVolatile runs the shared notification suite on
// the volatile backend directly. RunAll runs the same suite on PostgreSQL
// and SingleStore (component-operator-notifications, Verification).
func TestNotificationConformanceVolatile(t *testing.T) {
	st := store.NewVolatileBackend()
	t.Cleanup(st.Close)
	workspace := "notifications-" + core.NewTaskID()
	ctx := store.WithActor(store.WithWorkspace(t.Context(), workspace), store.SystemActor())
	cfg := &config.Config{Workspace: workspace}
	if _, err := st.BootstrapWorkspaceConfig(ctx, cfg); err != nil {
		t.Fatal("bootstrap the fixture workspace failed")
	}
	storetest.RunNotificationConformance(t, storetest.Fixture{Backend: st, Context: ctx, Workspace: workspace, Config: cfg})
}
