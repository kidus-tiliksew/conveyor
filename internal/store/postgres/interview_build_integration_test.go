package postgres

import (
	"errors"
	"reflect"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// TestInterviewBuildMigrationIntegration upgrades a draft that was stored before
// the Build, admits one well-formed receipt for each interview, and keeps the
// earlier event kinds beside the new one.
func TestInterviewBuildMigrationIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, interviewsMigrationVersion)
	workspaceID := "interview-build-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.Actor{ID: "user:usr-build", Role: core.ActorHuman}), workspaceID)
	if _, err := st.BootstrapWorkspaceConfig(ctx, isolationConfig(workspaceID)); err != nil {
		t.Fatal(err)
	}
	state := storetest.FullInterviewState()
	old, err := core.EncodeInterviewState(state)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.pool.Exec(ctx, `INSERT INTO requirement_interviews (workspace_id, id, revision, project_kind, repository, state, created_at, updated_at) VALUES ($1, 'int_old', 1, 'existing', 'app', $2, now(), now())`, workspaceID, old); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		// The second pass is a repeated startup.
		if err := migrateControlPlaneToVersion(ctx, st.pool, interviewsMigrationVersion+1); err != nil {
			t.Fatal(err)
		}
	}
	read, err := st.GetInterview(ctx, "int_old")
	if err != nil || !reflect.DeepEqual(read.State, state) || len(read.DecisionAuthors) != 0 {
		t.Fatalf("old draft = %+v, %v", read, err)
	}
	if _, err := st.GetInterviewBuild(ctx, "int_old"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("build of a draft = %v", err)
	}
	insert := func(id string, revision int, fingerprint, actor, result string) error {
		_, err := st.pool.Exec(ctx, `INSERT INTO interview_builds (workspace_id, interview_id, revision, request_fingerprint, actor_id, result, created_at) VALUES ($1, $2, $3, $4, $5, $6, now())`, workspaceID, id, revision, fingerprint, actor, result)
		return err
	}
	for name, err := range map[string]error{
		"interview":   insert("missing", 1, "f", "user:a", `{}`),
		"revision":    insert("int_old", 0, "f", "user:a", `{}`),
		"fingerprint": insert("int_old", 1, "", "user:a", `{}`),
		"actor":       insert("int_old", 1, "f", "", `{}`),
		"result":      insert("int_old", 1, "f", "user:a", `[]`),
	} {
		if err == nil {
			t.Errorf("%s: the table took the row", name)
		}
	}
	if err := insert("int_old", 1, "f", "user:a", `{"interview_id":"int_old"}`); err != nil {
		t.Fatal(err)
	}
	if err := insert("int_old", 1, "g", "user:a", `{}`); err == nil {
		t.Fatal("one interview has two receipts")
	}
	if _, err := st.SaveInterview(ctx, "int_old", 1, state); !errors.Is(err, store.ErrInterviewBuilt) {
		t.Fatalf("a save after a receipt = %v", err)
	}
	for kind, admitted := range map[string]bool{store.InterviewBuiltEvent: true, store.InterviewSavedEvent: true, store.DecisionModeChangedEvent: true, "interview.other": false} {
		_, err := st.pool.Exec(ctx, `INSERT INTO events (workspace_id, kind, actor_id, actor_role, payload_json, at) VALUES ($1, $2, 'user:a', 'human', '{}', now())`, workspaceID, kind)
		if (err == nil) != admitted {
			t.Errorf("event %s: %v, want admitted %v", kind, err, admitted)
		}
	}
}
