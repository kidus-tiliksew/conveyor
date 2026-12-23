package singlestore

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/testimage"
)

// TestSingleStoreArtifactEvidenceExactTypeIntegration: the lineage read of evidence nodes
// compares the stored type exactly. A type with a parameter or in another case
// is history that no writer stores now, and the read leaves its file out.
func TestSingleStoreArtifactEvidenceExactTypeIntegration(t *testing.T) {
	st := integrationStore(t)
	const workspace = "artifact-exact-type"
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace)
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	task := core.Task{ID: core.NewTaskID(), Workspace: workspace, Repo: "conveyor", BaseBranch: "main", State: core.TaskRunning, CreatedAt: time.Now().UTC()}
	task.Branch = "conveyor/task-" + task.ID
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	types := []string{"image/png", "Image/PNG", "image/png; charset=binary"}
	ids := make([]string, len(types))
	nodes := make([]core.LineageNode, len(types))
	for i, contentType := range types {
		artifact, err := st.CreateArtifact(ctx, core.Artifact{Name: fmt.Sprintf("exact-%d.png", i), ContentType: "image/png", TaskID: task.ID, Role: core.ArtifactRoleVerificationEvidence}, testimage.PNG("exact type "+contentType))
		if err != nil {
			t.Fatal(err)
		}
		ids[i], nodes[i] = artifact.ID, core.LineageNode{Type: core.LineageEvidence, ID: artifact.ID}
	}
	selected := func() []string {
		t.Helper()
		artifacts, err := st.ListArtifactsForLineage(ctx, nodes)
		if err != nil {
			t.Fatal(err)
		}
		got := []string{}
		for _, artifact := range artifacts {
			got = append(got, artifact.ID)
		}
		return got
	}
	if got := selected(); !reflect.DeepEqual(got, ids) {
		t.Fatalf("evidence read=%q, want every canonical file %q", got, ids)
	}
	for i, contentType := range types {
		if _, err := st.db.ExecContext(ctx, `UPDATE artifacts SET content_type=? WHERE workspace_id=? AND id=?`, contentType, workspace, ids[i]); err != nil {
			t.Fatal(err)
		}
		var stored string
		if err := st.db.QueryRowContext(ctx, `SELECT content_type FROM artifacts WHERE workspace_id=? AND id=?`, workspace, ids[i]).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		if stored != contentType {
			t.Fatalf("stored type=%q, want %q unmodified", stored, contentType)
		}
	}
	if got, want := selected(), ids[:1]; !reflect.DeepEqual(got, want) {
		t.Fatalf("evidence read=%q, want only the canonical file %q", got, want)
	}
}
