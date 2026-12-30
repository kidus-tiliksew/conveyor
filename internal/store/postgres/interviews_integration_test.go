package postgres

import (
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

const interviewsMigrationVersion = 220

// TestInterviewsMigrationIntegration upgrades a stored workspace, keeps the
// values that the table refuses out of it, and proves that a failed event takes
// each write back with it.
func TestInterviewsMigrationIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, interviewsMigrationVersion-1)
	workspaceID := "interviews-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.Actor{ID: "user:usr-interview", Role: core.ActorHuman}), workspaceID)
	if _, err := st.BootstrapWorkspaceConfig(ctx, isolationConfig(workspaceID)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		// The second pass is a repeated startup.
		if err := migrateControlPlaneToVersion(ctx, st.pool, interviewsMigrationVersion); err != nil {
			t.Fatal(err)
		}
	}
	// A save also reads the receipts of the Build, which the next migration adds.
	for range 2 {
		if err := migrateControlPlaneToVersion(ctx, st.pool, interviewsMigrationVersion+1); err != nil {
			t.Fatal(err)
		}
	}
	created, err := st.CreateInterview(ctx, storetest.FullInterviewState())
	if err != nil {
		t.Fatal(err)
	}
	for name, args := range map[string][]any{
		"revision":     {workspaceID, "int_a", 0, "new", `{}`},
		"project kind": {workspaceID, "int_a", 1, "old", `{}`},
		"state":        {workspaceID, "int_a", 1, "new", `[]`},
		"workspace":    {"missing", "int_a", 1, "new", `{}`},
	} {
		if _, err := st.pool.Exec(ctx, `INSERT INTO requirement_interviews (workspace_id, id, revision, project_kind, repository, state, created_at, updated_at) VALUES ($1, $2, $3, $4, '', $5, now(), now())`, args...); err == nil {
			t.Errorf("%s: the table took the row", name)
		}
	}
	// PostgreSQL refuses a NUL in text, so the event insert fails after the row's
	// write.
	broken := store.WithActor(ctx, store.Actor{ID: "user:\x00", Role: core.ActorHuman})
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
