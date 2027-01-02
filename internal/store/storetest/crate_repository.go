package storetest

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// A crate with a branch collects pull requests for one repository, so every
// backend refuses a branch on a crate whose tasks come from two repositories
// and refuses a task from a second repository in a crate with a branch. A
// crate without a branch keeps taking tasks from any repository.

const (
	crateRepoApp   = "app"
	crateRepoOther = "conveyor"
)

func repositoryRefusal(joining bool) func(error) bool {
	return func(err error) bool {
		var refusal *store.CrateRepositoryConflictError
		return errors.As(err, &refusal) && refusal.Joining == joining && len(refusal.Repositories) == 2
	}
}

// crateRepoTask builds a task of repo, in crateID when it is not empty, with
// a base branch that a join with crateRepoBasesAll would retarget.
func crateRepoTask(x Fixture, repo, crateID string, state core.TaskState) core.Task {
	id := fixtureTaskID()
	task := core.Task{ID: id, Workspace: x.Workspace, Repo: repo, Title: "Repository member " + id, Body: "Repository member.", State: state,
		NextStage: core.StageImplement, CreatedAt: time.Now().UTC(), BaseBranch: "main", Branch: "conveyor/task-" + id}
	if crateID != "" {
		task.Crate = &core.TaskCrate{ID: crateID}
	}
	return task
}

func createCrateRepoTask(t *testing.T, x Fixture, repo, crateID string, state core.TaskState) core.Task {
	t.Helper()
	task := crateRepoTask(x, repo, crateID, state)
	requireOK(t, x.Backend.CreateTask(x.Context, task))
	return task
}

func crateRepoBasesAll() map[string]string {
	return map[string]string{crateRepoApp: "main", crateRepoOther: "main"}
}

// crateRepositorySnapshot is everything a refused write must leave unchanged: the
// crate row, its members, and the workspace crate events.
type crateRepositorySnapshot struct {
	record store.CrateRecord
	events int
}

func snapshotRepositoryCrate(t *testing.T, x Fixture, crateID string) crateRepositorySnapshot {
	t.Helper()
	record, err := x.Backend.GetCrate(x.Context, crateID)
	requireOK(t, err)
	return crateRepositorySnapshot{record: record, events: len(crateEvents(t, x))}
}

func requireCrateUnchanged(t *testing.T, x Fixture, label string, before crateRepositorySnapshot) {
	t.Helper()
	after := snapshotRepositoryCrate(t, x, before.record.ID)
	if !slices.Equal(after.record.TaskIDs, before.record.TaskIDs) || !sameOptionalText(after.record.Branch, before.record.Branch) ||
		!sameOptionalText(after.record.ConsolidationTaskID, before.record.ConsolidationTaskID) || after.record.Name != before.record.Name || after.record.State != before.record.State {
		t.Fatalf("%s: crate changed from %+v to %+v", label, before.record, after.record)
	}
	if after.events != before.events {
		t.Fatalf("%s: crate events %d, want %d", label, after.events, before.events)
	}
}

func sameOptionalText(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// requireTaskUnchanged checks a refused move: the same crate, base branch,
// and task events as before.
func requireTaskUnchanged(t *testing.T, x Fixture, label string, before core.Task, events []string) {
	t.Helper()
	after, err := x.Backend.GetTask(x.Context, before.ID)
	requireOK(t, err)
	if after.TaskCrateID() != before.TaskCrateID() || after.BaseBranch != before.BaseBranch {
		t.Fatalf("%s: task moved to crate %q base %q, want crate %q base %q", label, after.TaskCrateID(), after.BaseBranch, before.TaskCrateID(), before.BaseBranch)
	}
	if got := taskEventKinds(t, x, before.ID); !slices.Equal(got, events) {
		t.Fatalf("%s: task events %v, want %v", label, got, events)
	}
}

func requireNoTask(t *testing.T, x Fixture, label, taskID string) {
	t.Helper()
	if _, err := x.Backend.GetTask(x.Context, taskID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("%s: refused creation left task %s: %v", label, taskID, err)
	}
	if events, err := x.Backend.ListEvents(x.Context, taskID); err == nil && len(events) > 0 {
		t.Fatalf("%s: refused creation recorded events for %s: %+v", label, taskID, events)
	}
}

func runCrateSingleRepository(t *testing.T, x Fixture) {
	branched, err := x.Backend.CreateCrate(x.Context, store.CrateInput{Name: "One repository", Branch: crateText("crate/one-repository")})
	requireOK(t, err)
	unbranched, err := x.Backend.CreateCrate(x.Context, store.CrateInput{Name: "Any repository"})
	requireOK(t, err)

	// An empty crate with a branch takes a first task from any repository.
	first := createCrateRepoTask(t, x, crateRepoApp, branched.ID, core.TaskQueued)
	same := createCrateRepoTask(t, x, crateRepoApp, branched.ID, core.TaskQueued)

	// Direct creation of a task from a second repository records nothing.
	before := snapshotRepositoryCrate(t, x, branched.ID)
	refused := crateRepoTask(x, crateRepoOther, branched.ID, core.TaskQueued)
	if err := x.Backend.CreateTask(x.Context, refused); !repositoryRefusal(true)(err) {
		t.Fatalf("creation from a second repository err = %v", err)
	}
	requireNoTask(t, x, "creation", refused.ID)
	requireCrateUnchanged(t, x, "creation", before)

	// Intake with a stated branch and consolidation intake are refused the
	// same way, and the crate keeps no consolidation link.
	stated := crateRepoTask(x, crateRepoOther, branched.ID, core.TaskQueued)
	stated.Branch = "release/second-repository"
	if err := x.Backend.CreateTaskWithDependenciesAndContext(intakeBranchContext(x, stated.Branch, false), stated, nil, store.TaskContextInput{}); !repositoryRefusal(true)(err) {
		t.Fatalf("stated branch intake from a second repository err = %v", err)
	}
	requireNoTask(t, x, "stated branch intake", stated.ID)
	consolidation := crateRepoTask(x, crateRepoOther, branched.ID, core.TaskQueued)
	consolidation.Branch = *branched.Branch
	if err := x.Backend.CreateTaskWithDependenciesAndContext(intakeBranchContext(x, "", true), consolidation, nil, store.TaskContextInput{}); !repositoryRefusal(true)(err) {
		t.Fatalf("consolidation intake from a second repository err = %v", err)
	}
	requireNoTask(t, x, "consolidation intake", consolidation.ID)
	requireCrateUnchanged(t, x, "intake", before)

	// A join from no crate and a move from another crate are refused. The
	// task keeps its crate, its base branch, and its events, and neither
	// crate changes.
	loose := createCrateRepoTask(t, x, crateRepoOther, "", core.TaskQueued)
	looseEvents := taskEventKinds(t, x, loose.ID)
	if _, err := x.Backend.SetTaskCrate(x.Context, loose.ID, branched.ID, crateRepoBasesAll()); !repositoryRefusal(true)(err) {
		t.Fatalf("join from a second repository err = %v", err)
	}
	if _, changed, err := x.Backend.JoinTaskCrate(x.Context, loose.ID, branched.ID, crateRepoBasesAll()); !repositoryRefusal(true)(err) || changed {
		t.Fatalf("JoinTaskCrate from a second repository changed=%v err=%v", changed, err)
	}
	requireTaskUnchanged(t, x, "join", loose, looseEvents)
	mover := createCrateRepoTask(t, x, crateRepoOther, unbranched.ID, core.TaskQueued)
	moverEvents := taskEventKinds(t, x, mover.ID)
	source := snapshotRepositoryCrate(t, x, unbranched.ID)
	if _, err := x.Backend.SetTaskCrate(x.Context, mover.ID, branched.ID, crateRepoBasesAll()); !repositoryRefusal(true)(err) {
		t.Fatalf("move from a second repository err = %v", err)
	}
	requireTaskUnchanged(t, x, "move", mover, moverEvents)
	requireCrateUnchanged(t, x, "move source", source)
	requireCrateUnchanged(t, x, "move destination", before)

	// A same repository join still works and adopts the crate branch.
	joiner := createCrateRepoTask(t, x, crateRepoApp, unbranched.ID, core.TaskQueued)
	joined, err := x.Backend.SetTaskCrate(x.Context, joiner.ID, branched.ID, crateRepoBasesAll())
	requireOK(t, err)
	if joined.TaskCrateID() != branched.ID || joined.BaseBranch != *branched.Branch {
		t.Fatalf("same repository join = crate %q base %q", joined.TaskCrateID(), joined.BaseBranch)
	}

	// A crate without a branch takes tasks from every repository.
	mixed := createCrateRepoTask(t, x, crateRepoApp, unbranched.ID, core.TaskMerged)
	_, err = x.Backend.SetTaskCrate(x.Context, loose.ID, unbranched.ID, crateRepoBasesAll())
	requireOK(t, err)

	// A mixed crate cannot take a branch, even when one repository has only
	// a merged task. Other edits and branch removal still work.
	mixedBefore := snapshotRepositoryCrate(t, x, unbranched.ID)
	memberBases := map[string]string{}
	for _, id := range mixedBefore.record.TaskIDs {
		task, err := x.Backend.GetTask(x.Context, id)
		requireOK(t, err)
		memberBases[id] = task.BaseBranch
	}
	if _, err := updateCrateRetrying(x.Context, x.Backend, unbranched.ID, store.CratePatch{BranchSet: true, Branch: crateText("crate/mixed"), RepoBases: crateRepoBasesAll()}); !repositoryRefusal(false)(err) {
		t.Fatalf("branch on a mixed crate err = %v", err)
	}
	requireCrateUnchanged(t, x, "branch on a mixed crate", mixedBefore)
	for id, base := range memberBases {
		task, err := x.Backend.GetTask(x.Context, id)
		requireOK(t, err)
		if task.BaseBranch != base {
			t.Fatalf("refused branch retargeted %s from %q to %q", id, base, task.BaseBranch)
		}
	}
	if _, err := x.Backend.UpdateCrate(x.Context, unbranched.ID, store.CratePatch{Name: crateText("Any repository renamed")}); err != nil {
		t.Fatalf("rename of a mixed crate: %v", err)
	}
	if _, err := x.Backend.UpdateCrate(x.Context, unbranched.ID, store.CratePatch{BranchSet: true, Branch: nil}); err != nil {
		t.Fatalf("branch removal on a mixed crate: %v", err)
	}

	// The repository pin ends with the last task of the other repository:
	// once every task of one repository leaves, the crate takes a branch.
	for _, id := range []string{loose.ID, mover.ID} {
		_, err := x.Backend.ClearTaskCrate(x.Context, id)
		requireOK(t, err)
	}
	withBranch, err := updateCrateRetrying(x.Context, x.Backend, unbranched.ID, store.CratePatch{BranchSet: true, Branch: crateText("crate/single-after-leave"), RepoBases: crateRepoBasesAll()})
	requireOK(t, err)
	if withBranch.Branch == nil || *withBranch.Branch != "crate/single-after-leave" {
		t.Fatalf("branch after the leave = %v", withBranch.Branch)
	}
	if task, err := x.Backend.GetTask(x.Context, mixed.ID); err != nil || task.TaskCrateID() != unbranched.ID {
		t.Fatalf("merged member after the branch = %+v %v", task.Crate, err)
	}

	// A merged or closed member still pins its crate's repository.
	terminal, err := x.Backend.CreateCrate(x.Context, store.CrateInput{Name: "Terminal members", Branch: crateText("crate/terminal-members")})
	requireOK(t, err)
	createCrateRepoTask(t, x, crateRepoApp, terminal.ID, core.TaskClosed)
	late := crateRepoTask(x, crateRepoOther, terminal.ID, core.TaskQueued)
	if err := x.Backend.CreateTask(x.Context, late); !repositoryRefusal(true)(err) {
		t.Fatalf("creation beside a closed member err = %v", err)
	}
	requireNoTask(t, x, "creation beside a closed member", late.ID)

	// Replacing the branch of a crate for one repository works, and clearing
	// it lets a second repository join again.
	replaced, err := updateCrateRetrying(x.Context, x.Backend, branched.ID, store.CratePatch{BranchSet: true, Branch: crateText("crate/one-repository-2"), RepoBases: crateRepoBasesAll()})
	requireOK(t, err)
	if replaced.Branch == nil || *replaced.Branch != "crate/one-repository-2" {
		t.Fatalf("replaced branch = %v", replaced.Branch)
	}
	_, err = updateCrateRetrying(x.Context, x.Backend, branched.ID, store.CratePatch{BranchSet: true, Branch: nil})
	requireOK(t, err)
	_, err = x.Backend.SetTaskCrate(x.Context, loose.ID, branched.ID, crateRepoBasesAll())
	requireOK(t, err)
	_, err = x.Backend.ClearTaskCrate(x.Context, loose.ID)
	requireOK(t, err)
	for _, id := range []string{first.ID, same.ID, joiner.ID} {
		if task, err := x.Backend.GetTask(x.Context, id); err != nil || task.TaskCrateID() != branched.ID {
			t.Fatalf("same repository member %s = %+v %v", id, task.Crate, err)
		}
	}

	// The crates of another workspace are out of reach: a task there cannot
	// name this crate, and that workspace's own crate follows its own tasks.
	other := x.Workspace + "-repository"
	y := x
	y.Workspace, y.Context = other, store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), other)
	_, err = x.Backend.BootstrapWorkspaceConfig(y.Context, &config.Config{Workspace: other, Repos: []config.Repo{{Name: crateRepoOther, URL: "https://example.test/conveyor", Base: "main"}}})
	requireOK(t, err)
	foreign := crateRepoTask(y, crateRepoOther, branched.ID, core.TaskQueued)
	if err := y.Backend.CreateTask(y.Context, foreign); !notFoundRefusal(err) {
		t.Fatalf("creation in another workspace's crate err = %v", err)
	}
	theirs, err := y.Backend.CreateCrate(y.Context, store.CrateInput{Name: "Their crate", Branch: crateText("crate/theirs")})
	requireOK(t, err)
	createCrateRepoTask(t, y, crateRepoOther, theirs.ID, core.TaskQueued)
	if err := x.Backend.CreateTask(x.Context, crateRepoTask(x, crateRepoApp, terminal.ID, core.TaskQueued)); err != nil {
		t.Fatalf("another workspace's member changed this crate's repository: %v", err)
	}
}

// runCrateSingleRepositoryRace starts first joins from two repositories into
// one empty crate with a branch, and a branch assignment that races joins
// from a second repository into a crate without one. Neither race may leave
// a crate with a branch holding two repositories.
func runCrateSingleRepositoryRace(t *testing.T, x Fixture) {
	const joiners = 4
	requireOneRepository := func(label, crateID string) {
		t.Helper()
		record, err := x.Backend.GetCrate(x.Context, crateID)
		requireOK(t, err)
		if record.Branch == nil {
			return
		}
		repos := map[string]bool{}
		for _, id := range record.TaskIDs {
			task, err := x.Backend.GetTask(x.Context, id)
			requireOK(t, err)
			repos[task.Repo] = true
		}
		if len(repos) > 1 {
			t.Fatalf("%s: crate with branch %s holds repositories %v", label, *record.Branch, repos)
		}
	}

	empty, err := x.Backend.CreateCrate(x.Context, store.CrateInput{Name: "First joins", Branch: crateText("crate/first-joins")})
	requireOK(t, err)
	var acts []crateRepositoryAct
	for i := range joiners {
		repo := crateRepoApp
		if i%2 == 1 {
			repo = crateRepoOther
		}
		loose := createCrateRepoTask(t, x, repo, "", core.TaskQueued)
		acts = append(acts, crateRepositoryAct{fmt.Sprintf("join %d", i), func() error {
			_, err := x.Backend.SetTaskCrate(x.Context, loose.ID, empty.ID, crateRepoBasesAll())
			return err
		}})
		created := crateRepoTask(x, repo, empty.ID, core.TaskQueued)
		acts = append(acts, crateRepositoryAct{fmt.Sprintf("creation %d", i), func() error { return x.Backend.CreateTask(x.Context, created) }})
	}
	runCrateRepositoryActs(t, acts, func(label string, err error) {
		if err != nil && !repositoryRefusal(true)(err) {
			t.Fatalf("racing %s err = %v", label, err)
		}
	})
	requireOneRepository("first joins", empty.ID)

	for round := range 3 {
		crate, err := x.Backend.CreateCrate(x.Context, store.CrateInput{Name: fmt.Sprintf("Branch race %d", round)})
		requireOK(t, err)
		createCrateRepoTask(t, x, crateRepoApp, crate.ID, core.TaskQueued)
		acts = acts[:0]
		var branchErr error
		acts = append(acts, crateRepositoryAct{"branch", func() error {
			_, branchErr = updateCrateRetrying(x.Context, x.Backend, crate.ID, store.CratePatch{BranchSet: true, Branch: crateText(fmt.Sprintf("crate/branch-race-%d", round)), RepoBases: crateRepoBasesAll()})
			return branchErr
		}})
		for i := range joiners {
			loose := createCrateRepoTask(t, x, crateRepoOther, "", core.TaskQueued)
			acts = append(acts, crateRepositoryAct{fmt.Sprintf("join %d", i), func() error {
				_, err := x.Backend.SetTaskCrate(x.Context, loose.ID, crate.ID, crateRepoBasesAll())
				return err
			}})
		}
		runCrateRepositoryActs(t, acts, func(label string, err error) {
			switch {
			case err == nil:
			case label == "branch" && repositoryRefusal(false)(err):
			case label != "branch" && repositoryRefusal(true)(err):
			default:
				t.Fatalf("round %d: racing %s err = %v", round, label, err)
			}
		})
		requireOneRepository(fmt.Sprintf("branch race %d", round), crate.ID)
	}
}

// crateRepositoryAct is one racing write and the label its check reports.
type crateRepositoryAct struct {
	label string
	run   func() error
}

func runCrateRepositoryActs(t *testing.T, acts []crateRepositoryAct, check func(string, error)) {
	t.Helper()
	errs := make([]error, len(acts))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, act := range acts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs[i] = act.run()
		}()
	}
	close(start)
	wg.Wait()
	for i, act := range acts {
		check(act.label, errs[i])
	}
}
