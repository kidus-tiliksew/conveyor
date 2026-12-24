package planning

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/gitx"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// archiveSnapshotStore answers the archive state of each workspace and records
// the workspaces whose planning sessions are read.
type archiveSnapshotStore struct {
	store.Store
	archived map[string]bool
	err      error
	listed   []string
}

func (s *archiveSnapshotStore) WorkspaceArchived(_ context.Context, id string) (bool, error) {
	if s.err != nil {
		return false, s.err
	}
	archived, ok := s.archived[id]
	if !ok {
		return false, store.WorkspaceArchiveNotFound(id)
	}
	return archived, nil
}

func (s *archiveSnapshotStore) ListPlanningSessions(ctx context.Context) ([]core.PlanningSession, error) {
	workspace, _ := store.WorkspaceFromContext(ctx)
	s.listed = append(s.listed, workspace)
	return s.Store.ListPlanningSessions(ctx)
}

// The start-up cleanup reads no session of an archived workspace and keeps its
// files. The first start after the restore cleans them as usual.
func TestArchiveSnapshots(t *testing.T) {
	ctx, backend, _ := planningFixture(t, "session-261224-a1b2c3")
	local := createPlanningRepo(t, filepath.Join(t.TempDir(), "repo"), "README.md", "planning\n")
	cfg := &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "repo", URL: "file://" + local, Base: "main"}}}
	manager := planningSnapshotManager(t, cfg)
	credentialCtx, _ := planningTestCredential(ctx, "")
	pin, err := manager.PinSnapshot(credentialCtx, cfg.Repos[0].URL, "main")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, workspace := range []string{"archived", "demo", "gone"} {
		snapshot, err := manager.OpenSnapshot(credentialCtx, workspace, "closed-session", cfg.Repos[0].URL, pin.Revision)
		if err != nil {
			t.Fatal(err)
		}
		files[workspace] = snapshot.Repository
	}
	kept := func(workspace string) bool {
		t.Helper()
		_, err := os.Stat(files[workspace])
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return err == nil
	}
	st := &archiveSnapshotStore{Store: backend, archived: map[string]bool{"archived": true, "demo": false}}
	start := func() error {
		restarted := gitx.NewManager(manager.API, 0)
		restarted.Root = manager.Root
		return (&Service{Store: st, Git: restarted}).CleanupSnapshots(ctx, cfg)
	}

	st.err = errors.New("state unavailable")
	if err := start(); !errors.Is(err, st.err) || !kept("archived") || len(st.listed) != 0 {
		t.Fatalf("start with an unreadable state: err=%v kept=%t sessions read in %v, want the error and no change", err, kept("archived"), st.listed)
	}
	st.err = nil
	if err := start(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(st.listed)
	if !slices.Equal(st.listed, []string{"demo", "gone"}) {
		t.Fatalf("sessions read in %v, want demo and gone: the archived workspace's sessions were queried", st.listed)
	}
	if !kept("archived") || kept("demo") || kept("gone") {
		t.Fatalf("files kept: archived=%t demo=%t gone=%t, want only the archived workspace's", kept("archived"), kept("demo"), kept("gone"))
	}
	st.archived["archived"] = false
	if err := start(); err != nil || kept("archived") {
		t.Fatalf("start after the restore: err=%v kept=%t, want the closed session's files removed", err, kept("archived"))
	}
}
