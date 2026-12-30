package singlestore

import (
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// TestInterviewsIntegration covers what the shared cases cannot: an interrupted
// startup adds the table again, and a failed event takes each write back with it.
func TestInterviewsIntegration(t *testing.T) {
	st := integrationStore(t)
	workspaceID := "interviews-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.Actor{ID: "user:usr-interview", Role: core.ActorHuman}), workspaceID)
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspaceID, Repos: []config.Repo{{Name: "app", URL: "https://example.test/app", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	exec := func(statement string) {
		t.Helper()
		if _, err := st.db.ExecContext(ctx, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	exec(`DROP TABLE requirement_interviews`)
	for range 2 {
		exec(`DELETE FROM conveyor_singlestore_migrations WHERE version=84`)
		if err := st.migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	created, err := st.CreateInterview(ctx, storetest.FullInterviewState())
	if err != nil {
		t.Fatal(err)
	}
	// SingleStore refuses text that is not UTF-8, so the event insert fails after
	// the row's write.
	broken := store.WithActor(ctx, store.Actor{ID: "user:\xff", Role: core.ActorHuman})
	if _, err := st.CreateInterview(broken, storetest.FullInterviewState()); err == nil {
		t.Fatal("a create without its event succeeded")
	}
	if _, err := st.SaveInterview(broken, created.ID, 1, storetest.FullInterviewState()); err == nil {
		t.Fatal("a save without its event succeeded")
	}
	if page, err := st.ListInterviews(ctx, store.InterviewListQuery{}); err != nil || page.Total != 1 || page.Items[0].Revision != 1 {
		t.Fatalf("after failed events: %+v, %v", page, err)
	}
}
