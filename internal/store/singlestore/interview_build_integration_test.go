package singlestore

import (
	"errors"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// TestInterviewBuildIntegration covers what the shared cases cannot: an
// interrupted startup adds the receipts again, and one interview has one receipt.
func TestInterviewBuildIntegration(t *testing.T) {
	st := integrationStore(t)
	workspaceID := "interview-build-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.Actor{ID: "user:usr-build", Role: core.ActorHuman}), workspaceID)
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspaceID, Repos: []config.Repo{{Name: "app", URL: "https://example.test/app", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	exec := func(statement string, args ...any) error {
		_, err := st.db.ExecContext(ctx, statement, args...)
		return err
	}
	if err := exec(`DROP TABLE interview_builds`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := exec(`DELETE FROM conveyor_singlestore_migrations WHERE version=85`); err != nil {
			t.Fatal(err)
		}
		if err := st.migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	created, err := st.CreateInterview(ctx, storetest.FullInterviewState())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetInterviewBuild(ctx, created.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("build of a draft = %v", err)
	}
	receipt := []any{workspaceID, created.ID, 1, "f", "user:a", `{"interview_id":"` + created.ID + `"}`, created.CreatedAt}
	if err := exec(interviewBuildInsert, receipt...); err != nil {
		t.Fatal(err)
	}
	if err := exec(interviewBuildInsert, receipt...); err == nil {
		t.Fatal("one interview has two receipts")
	}
	if result, err := st.GetInterviewBuild(ctx, created.ID); err != nil || result.InterviewID != created.ID {
		t.Fatalf("receipt = %+v, %v", result, err)
	}
	if _, err := st.SaveInterview(ctx, created.ID, 1, storetest.FullInterviewState()); !errors.Is(err, store.ErrInterviewBuilt) {
		t.Fatalf("a save after a receipt = %v", err)
	}
}
