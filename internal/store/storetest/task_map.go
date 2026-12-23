package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// taskMapBodySentinel must never appear in a map read.
const taskMapBodySentinel = "TASK-MAP-BODY-SENTINEL"

// taskMapRepos registers the common repositories and one pair for each hidden
// dependency case, so a repository filter selects that case's tasks alone.
func taskMapRepos() []config.Repo {
	names := []string{"conveyor", "app", "map-web", "map-api", "map-isolated", "map-isolated-target", "map-hides-1", "map-hides-1-target", "map-hides-12", "map-hides-12-target"}
	repos := make([]config.Repo, len(names))
	for i, name := range names {
		repos[i] = config.Repo{Name: name, URL: "https://example.test/" + name, Base: "main"}
	}
	return repos
}

// RunTaskMapConformance runs unchanged against memory, PostgreSQL, and
// SingleStore (DEC-38, DEC-39). It covers the map's finished-task scopes,
// repository selection, served-requirement fold and aggregates, body
// exclusion, and the batched next-action input reads against their per-task
// equivalents (req-board-map AC-1.3, AC-1.7, AC-3.1, AC-3.4;
// component-persistence).
func RunTaskMapConformance(t *testing.T, x Fixture) {
	st, ws := x.Backend, x.Workspace
	ctx := store.WithActor(x.Context, store.Actor{ID: requirementConformanceActor, Role: core.ActorHuman})
	plane := taskops.New(st)
	created := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	newTask := func(title, repo string, state core.TaskState, dependencies ...string) core.Task {
		t.Helper()
		id := core.NewTaskID()
		created = created.Add(time.Second)
		task := core.Task{ID: id, Workspace: ws, Repo: repo, BaseBranch: "main", Branch: "conveyor/task-" + id, Title: title, Body: taskMapBodySentinel + " " + title, State: state, NextStage: core.StageImplement, CreatedAt: created}
		if err := st.CreateTaskWithDependencies(ctx, task, dependencies); err != nil {
			t.Fatal(err)
		}
		return task
	}
	perform := func(id string, command core.TaskCommand) {
		t.Helper()
		if _, err := plane.Perform(ctx, id, taskops.Command{Kind: command}); err != nil {
			t.Fatalf("%s %s: %v", id, command, err)
		}
	}
	requirement := func(title string, confirm bool) string {
		t.Helper()
		id := "req-map-" + core.NewTaskID()
		_, version, err := st.CreateRequirement(ctx, core.Requirement{ID: id, Title: title}, core.RequirementVersion{Content: "# " + title, Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "The map counts " + title + "."}}})
		if err != nil {
			t.Fatal(err)
		}
		if confirm {
			if _, _, err = st.ConfirmRequirementVersion(ctx, id, version.Version); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	attach := func(taskID string, add, remove []string) {
		t.Helper()
		if _, err := st.UpdateTaskContext(ctx, taskID, store.TaskContextChange{Add: store.TaskContextInput{RequirementIDs: add}, Remove: store.TaskContextInput{RequirementIDs: remove}}); err != nil {
			t.Fatalf("attach %s add=%v remove=%v: %v", taskID, add, remove, err)
		}
	}

	alpha := requirement("Alpha", true)
	beta := requirement("Beta", true)
	proposed := requirement("Proposed only", true)

	depMerged := newTask("merged dependency", "app", core.TaskQueued)
	depClosed := newTask("closed dependency", "conveyor", core.TaskQueued)
	openConveyor := newTask("open conveyor", "conveyor", core.TaskQueued, depMerged.ID, depClosed.ID)
	openApp := newTask("open app", "app", core.TaskRunning)
	mergedUnrelated := newTask("merged unrelated", "conveyor", core.TaskQueued)
	closedUnrelated := newTask("closed unrelated", "conveyor", core.TaskQueued)

	// Remove and re-add count once, as does a repeated add; a removed
	// attachment and a pending context proposal are not served.
	attach(openConveyor.ID, []string{alpha, beta}, nil)
	attach(openConveyor.ID, nil, []string{alpha})
	attach(openConveyor.ID, []string{alpha}, nil)
	attach(openConveyor.ID, []string{alpha}, nil)
	attach(openApp.ID, []string{alpha, beta}, nil)
	attach(openApp.ID, nil, []string{beta})
	attach(depMerged.ID, []string{alpha}, nil)
	attach(mergedUnrelated.ID, []string{alpha}, nil)
	attach(closedUnrelated.ID, []string{alpha}, nil)
	if _, _, err := st.ProposeTaskContext(ctx, core.TaskContextProposalInput{TaskID: openApp.ID, TargetKind: core.TaskContextProposalRequirement, TargetID: proposed, Source: core.TaskContextProposalPlanning, Justification: "Pending only."}); err != nil {
		t.Fatal(err)
	}
	// An archived requirement stays a served attachment, as in attached
	// task context.
	if err := st.ArchiveRequirement(ctx, beta, requirementConformanceActor, nil); err != nil {
		t.Fatal(err)
	}
	perform(depMerged.ID, core.TaskMergeRecover)
	perform(mergedUnrelated.ID, core.TaskMergeRecover)
	perform(depClosed.ID, core.TaskCancel)
	perform(closedUnrelated.ID, core.TaskCancel)

	wantRequirements := []store.TaskMapRequirement{
		{ID: alpha, Title: "Alpha", OpenTaskCount: 2, MergedTaskCount: 2, TotalTaskCount: 4},
		{ID: beta, Title: "Beta", OpenTaskCount: 1, MergedTaskCount: 0, TotalTaskCount: 1},
	}
	sort.Slice(wantRequirements, func(i, j int) bool { return wantRequirements[i].ID < wantRequirements[j].ID })
	wantServed := map[string][]string{openConveyor.ID: {alpha, beta}, openApp.ID: {alpha}, depMerged.ID: {alpha}, mergedUnrelated.ID: {alpha}, closedUnrelated.ID: {alpha}}
	for id := range wantServed {
		sort.Strings(wantServed[id])
	}
	wantDeps := []string{depMerged.ID, depClosed.ID}
	sort.Strings(wantDeps)

	read := func(query store.TaskMapQuery, want ...string) store.TaskMap {
		t.Helper()
		got, err := st.ListTaskMap(ctx, query)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, node := range got.Tasks {
			ids = append(ids, node.Task.ID)
			if node.Task.Body != "" {
				t.Fatalf("map read carried body for %s: %q", node.Task.ID, node.Task.Body)
			}
			wantRefs := wantServed[node.Task.ID]
			var refs []string
			for _, ref := range node.Requirements {
				refs = append(refs, ref.ID)
				if (ref.ID == alpha && ref.Title != "Alpha") || (ref.ID == beta && ref.Title != "Beta") {
					t.Fatalf("requirement title %+v", ref)
				}
			}
			if !slices.Equal(refs, wantRefs) {
				t.Fatalf("task %s served=%v want %v", node.Task.ID, refs, wantRefs)
			}
			wantEdges := []string{}
			if node.Task.ID == openConveyor.ID {
				wantEdges = wantDeps
			}
			if !slices.Equal(node.DependsOn, wantEdges) {
				t.Fatalf("task %s depends_on=%v want %v", node.Task.ID, node.DependsOn, wantEdges)
			}
		}
		sort.Strings(want)
		if !slices.Equal(ids, want) {
			t.Fatalf("query %+v tasks=%v want %v", query, ids, want)
		}
		if !reflect.DeepEqual(got.Requirements, wantRequirements) {
			t.Fatalf("query %+v requirements=%+v want %+v", query, got.Requirements, wantRequirements)
		}
		var open []string
		for _, task := range got.OpenTasks {
			open = append(open, task.ID)
			if task.Body != "" {
				t.Fatalf("open set carried body for %s", task.ID)
			}
		}
		wantOpen := []string{openConveyor.ID, openApp.ID}
		sort.Strings(wantOpen)
		if !slices.Equal(open, wantOpen) {
			t.Fatalf("query %+v open=%v want %v", query, open, wantOpen)
		}
		return got
	}

	t.Run("default scope returns open tasks and their finished dependencies", func(t *testing.T) {
		read(store.TaskMapQuery{}, openConveyor.ID, openApp.ID, depMerged.ID, depClosed.ID)
	})
	t.Run("repository selection narrows nodes, not counts or edges", func(t *testing.T) {
		read(store.TaskMapQuery{Repositories: []string{"conveyor"}}, openConveyor.ID, depClosed.ID)
		read(store.TaskMapQuery{Repositories: []string{"app"}}, openApp.ID)
		read(store.TaskMapQuery{Repositories: []string{"app", "conveyor"}}, openConveyor.ID, openApp.ID, depMerged.ID, depClosed.ID)
		read(store.TaskMapQuery{Repositories: []string{"absent"}})
	})
	t.Run("include finished returns every selected task", func(t *testing.T) {
		read(store.TaskMapQuery{IncludeFinished: true}, openConveyor.ID, openApp.ID, depMerged.ID, depClosed.ID, mergedUnrelated.ID, closedUnrelated.ID)
		read(store.TaskMapQuery{IncludeFinished: true, Repositories: []string{"conveyor"}}, openConveyor.ID, depClosed.ID, mergedUnrelated.ID, closedUnrelated.ID)
	})
	t.Run("batched next-action inputs equal per-task reads", func(t *testing.T) {
		at := time.Now().UTC().Truncate(time.Second)
		for _, event := range []core.Event{
			{TaskID: openApp.ID, Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"number": 7})},
			{TaskID: openApp.ID, Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"command": "triage.park"})},
			{TaskID: openConveyor.ID, Kind: "pipeline.bounce_limit", Payload: core.JSONPayload(map[string]any{"window": 2})},
		} {
			event.ActorRole, event.At = core.ActorSystem, at
			if err := st.AppendEvent(ctx, event); err != nil {
				t.Fatal(err)
			}
		}
		for i := 0; i < 2; i++ {
			if _, err := st.CreateSpecVersion(ctx, core.SpecVersion{TaskID: openApp.ID, Content: "plan", Acceptance: core.JSONPayload([]any{}), Decomposition: core.JSONPayload([]any{})}); err != nil {
				t.Fatal(err)
			}
		}
		version := core.RequirementVersion{RequirementID: alpha, Content: "# Alpha", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "The map counts Alpha twice."}}, Origin: core.RequirementOriginImplementation, OriginTaskID: openApp.ID}
		if _, err := st.ProposeRequirementVersion(ctx, version); err != nil {
			t.Fatal(err)
		}
		ids := []string{openConveyor.ID, openApp.ID, depMerged.ID, depClosed.ID, "missing-" + core.NewTaskID()}
		events, err := st.ListNextActionEvents(ctx, ids)
		if err != nil {
			t.Fatal(err)
		}
		specs, err := st.ListLatestSpecVersionNumbers(ctx, ids)
		if err != nil {
			t.Fatal(err)
		}
		heads, err := st.ListTaskHeads(ctx, ids)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range ids[:4] {
			all, err := st.ListEvents(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			var want []core.Event
			for _, event := range all {
				if store.NextActionEventKind(event.Kind) {
					want = append(want, event)
				}
			}
			if !sameEvents(events[id], want) {
				t.Fatalf("task %s batched events=%+v want %+v", id, events[id], want)
			}
			spec, found, err := st.GetLatestSpecVersion(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if got, ok := specs[id]; ok != found || (found && got != spec.Version) {
				t.Fatalf("task %s latest spec=%d/%t want %d/%t", id, got, ok, spec.Version, found)
			}
			task, err := st.GetTask(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if heads[id] != (store.TaskHead{ID: task.ID, Title: task.Title, State: task.State}) {
				t.Fatalf("task %s head=%+v", id, heads[id])
			}
		}
		if specs[openApp.ID] != 2 || len(events[openApp.ID]) != 2 {
			t.Fatalf("fixture did not exercise batched reads: specs=%v events=%d", specs, len(events[openApp.ID]))
		}
		if _, ok := heads[ids[4]]; ok {
			t.Fatal("missing task returned a head")
		}
	})
	t.Run("map projection equals the single-task next action", func(t *testing.T) {
		got := read(store.TaskMapQuery{IncludeFinished: true}, openConveyor.ID, openApp.ID, depMerged.ID, depClosed.ID, mergedUnrelated.ID, closedUnrelated.ID)
		now := time.Now().UTC().Truncate(time.Second)
		tasks := make([]core.Task, 0, len(got.Tasks))
		for _, node := range got.Tasks {
			tasks = append(tasks, node.Task)
		}
		batch, err := store.ReadNextActions(ctx, st, tasks, store.NextActionOptions{Now: now, OpenTasksLoaded: true, OpenTasks: got.OpenTasks, CompactOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		for _, task := range tasks {
			one, err := store.ReadNextAction(ctx, st, task.ID, store.NextActionOptions{Now: now})
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(nextaction.CompactFrom(batch[task.ID]), nextaction.CompactFrom(one)) {
				t.Fatalf("task %s map compact=%+v single=%+v", task.ID, nextaction.CompactFrom(batch[task.ID]), nextaction.CompactFrom(one))
			}
		}
	})
	t.Run("next-action batch reads equal their per-task and full-history reads", func(t *testing.T) {
		runNextActionBatchReads(t, x, ctx, newTask, requirement)
	})
	t.Run("recovery task read", func(t *testing.T) {
		runTaskRecoveryReads(t, x, ctx)
	})
	t.Run("hidden route", func(t *testing.T) {
		runTaskMapHiddenDependencies(t, x, ctx, newTask, perform)
	})
	t.Run("hidden dependencies stay in the workspace", func(t *testing.T) {
		runTaskMapHiddenIsolation(t, x, ctx, newTask)
	})
	t.Run("one statement count for one or many hidden dependencies", func(t *testing.T) {
		runTaskMapHiddenStatements(t, x, ctx, newTask)
	})
	t.Run("unresolved", runTaskMapUnresolved)
	t.Run("empty workspace reads empty arrays", func(t *testing.T) {
		other := x.Workspace + "-map-empty"
		emptyCtx := store.WithWorkspace(ctx, other)
		got, err := st.ListTaskMap(emptyCtx, store.TaskMapQuery{IncludeFinished: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Tasks) != 0 || len(got.HiddenDependencies) != 0 || len(got.OpenTasks) != 0 || len(got.Requirements) != 0 {
			t.Fatalf("foreign workspace map=%+v", got)
		}
	})
}

// recoveryFields narrows a task to what ListTasksForRecovery carries.
func recoveryFields(task core.Task) core.Task {
	return core.Task{
		ID: task.ID, State: task.State, NextStage: task.NextStage, RecoveryStage: task.RecoveryStage,
		SetupContract: task.SetupContract, ApprovalStale: task.ApprovalStale,
		ReviewedHeadSHA: task.ReviewedHeadSHA, RefreshHeadSHA: task.RefreshHeadSHA,
	}
}

// runTaskRecoveryReads holds ListTasksForRecovery to GetTask on every backend:
// the same rows and refusals, the same missing-task error, and no row of
// another workspace (component-persistence, Workspace scope;
// component-task-lifecycle invariant 55).
func runTaskRecoveryReads(t *testing.T, x Fixture, ctx context.Context) {
	st := x.Backend
	seed := func(t *testing.T, ctx context.Context, workspace string, edit func(*core.Task), dependencies ...string) core.Task {
		t.Helper()
		id := core.NewTaskID()
		task := core.Task{ID: id, Workspace: workspace, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-" + id, Title: taskMapBodySentinel, Body: taskMapBodySentinel, State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now().UTC().Truncate(time.Second)}
		if edit != nil {
			edit(&task)
		}
		requireOK(t, st.CreateTaskWithDependencies(ctx, task, dependencies))
		return task
	}
	dependency := seed(t, ctx, x.Workspace, nil)
	full := seed(t, ctx, x.Workspace, func(task *core.Task) {
		task.State, task.NextStage, task.RecoveryStage = core.TaskAwaiting, core.StageVerify, core.StageImplement
		task.SetupContract.VerifyStage = true
		task.ApprovalStale, task.ReviewedHeadSHA, task.RefreshHeadSHA = true, "reviewed-head", "refresh-head"
	})
	dependent := seed(t, ctx, x.Workspace, nil, dependency.ID)

	t.Run("rows equal GetTask on the fields they carry and nothing else", func(t *testing.T) {
		ids := []string{dependency.ID, full.ID, dependent.ID}
		got, err := st.ListTasksForRecovery(ctx, ids)
		requireOK(t, err)
		if len(got) != len(ids) {
			t.Fatalf("rows=%d want %d", len(got), len(ids))
		}
		for _, id := range ids {
			task, err := st.GetTask(ctx, id)
			requireOK(t, err)
			if !reflect.DeepEqual(got[id], recoveryFields(task)) {
				t.Fatalf("task %s batched=%+v want %+v", id, got[id], recoveryFields(task))
			}
		}
		// A backend that dropped a field would match GetTask only if it also
		// failed to store it, so the seeded values are stated too.
		row := got[full.ID]
		if row.State != core.TaskAwaiting || row.NextStage != core.StageVerify || row.RecoveryStage != core.StageImplement || !row.SetupContract.VerifyStage || !row.ApprovalStale || row.ReviewedHeadSHA != "reviewed-head" || row.RefreshHeadSHA != "refresh-head" {
			t.Fatalf("seeded fields lost: %+v", row)
		}
		if row := got[dependent.ID]; row.Title != "" || row.Body != "" || row.Dependencies != nil || row.BlockingTaskIDs != nil {
			t.Fatalf("read carried fields outside the recovery inputs: %+v", row)
		}
	})
	t.Run("request order and duplicates do not change the rows", func(t *testing.T) {
		forward, err := st.ListTasksForRecovery(ctx, []string{dependency.ID, full.ID, dependent.ID})
		requireOK(t, err)
		reordered, err := st.ListTasksForRecovery(ctx, []string{dependent.ID, full.ID, dependent.ID, dependency.ID, full.ID})
		requireOK(t, err)
		if !reflect.DeepEqual(forward, reordered) {
			t.Fatalf("forward=%+v reordered=%+v", forward, reordered)
		}
		// More copies than a prepared statement has parameters still read as one.
		repeated, err := st.ListTasksForRecovery(ctx, slices.Repeat([]string{full.ID}, 70000))
		requireOK(t, err)
		if len(repeated) != 1 || !reflect.DeepEqual(repeated[full.ID], forward[full.ID]) {
			t.Fatalf("repeated request rows=%+v", repeated)
		}
	})
	t.Run("an empty request returns an empty map", func(t *testing.T) {
		for _, ids := range [][]string{nil, {}} {
			got, err := st.ListTasksForRecovery(ctx, ids)
			requireOK(t, err)
			if got == nil || len(got) != 0 {
				t.Fatalf("empty request rows=%#v", got)
			}
		}
	})
	t.Run("a missing task keeps the GetTask error", func(t *testing.T) {
		missing := "missing-" + core.NewTaskID()
		_, want := st.GetTask(ctx, missing)
		if !errors.Is(want, store.ErrNotFound) {
			t.Fatalf("GetTask error=%v", want)
		}
		for _, ids := range [][]string{{missing}, {full.ID, missing}, {missing, full.ID}} {
			got, err := st.ListTasksForRecovery(ctx, ids)
			if got != nil || !errors.Is(err, store.ErrNotFound) || err.Error() != want.Error() {
				t.Fatalf("request %v rows=%+v err=%v want %v", ids, got, err, want)
			}
		}
		other := "missing-" + core.NewTaskID()
		_, want = st.GetTask(ctx, other)
		if _, err := st.ListTasksForRecovery(ctx, []string{other, missing}); err == nil || err.Error() != want.Error() {
			t.Fatalf("first missing err=%v want %v", err, want)
		}
	})
	t.Run("the workspace scopes the rows", func(t *testing.T) {
		foreign := x.Workspace + "-recovery"
		foreignCtx := store.WithActor(store.WithWorkspace(context.Background(), foreign), store.SystemActor())
		_, err := st.BootstrapWorkspaceConfig(foreignCtx, &config.Config{Workspace: foreign, Repos: x.Config.Repos})
		requireOK(t, err)
		other := seed(t, foreignCtx, foreign, nil)
		for _, ids := range [][]string{{other.ID}, {full.ID, other.ID}} {
			got, err := st.ListTasksForRecovery(ctx, ids)
			if got != nil || !errors.Is(err, store.ErrNotFound) || !strings.Contains(err.Error(), other.ID) {
				t.Fatalf("home read of a foreign task rows=%+v err=%v", got, err)
			}
		}
		got, err := st.ListTasksForRecovery(foreignCtx, []string{other.ID})
		requireOK(t, err)
		if got[other.ID].ID != other.ID {
			t.Fatalf("foreign workspace rows=%+v", got)
		}
		if got, err = st.ListTasksForRecovery(foreignCtx, []string{full.ID}); got != nil || !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("foreign read of a home task rows=%+v err=%v", got, err)
		}
		// An unbound context behaves as GetTask does on each backend: no row on
		// PostgreSQL, ErrWorkspaceRequired on SingleStore, unscoped on memory.
		unbound := store.WithActor(context.Background(), store.SystemActor())
		task, want := st.GetTask(unbound, full.ID)
		got, err = st.ListTasksForRecovery(unbound, []string{full.ID})
		switch {
		case want == nil:
			if err != nil || !reflect.DeepEqual(got[full.ID], recoveryFields(task)) {
				t.Fatalf("unbound rows=%+v err=%v", got, err)
			}
		case err == nil || err.Error() != want.Error():
			t.Fatalf("unbound err=%v want %v", err, want)
		}
	})
	t.Run("refusals and the gate read the same from either task", func(t *testing.T) {
		head := func(reviewed, refresh string, stale bool) func(*core.Task) {
			return func(task *core.Task) {
				task.State, task.NextStage = core.TaskRunning, core.StageVerify
				task.SetupContract.VerifyStage = true
				task.ReviewedHeadSHA, task.RefreshHeadSHA, task.ApprovalStale = reviewed, refresh, stale
			}
		}
		for _, tc := range []struct {
			name  string
			edit  func(*core.Task)
			order core.WorkOrder
			want  string
		}{
			{"verify stage off", func(task *core.Task) { task.NextStage = core.StageVerify }, core.WorkOrder{Stage: core.StageVerify, State: core.WorkOrderQueued, HeadSHA: "head"}, "verify stage is off"},
			{"next stage", func(task *core.Task) { task.SetupContract.VerifyStage = true }, core.WorkOrder{Stage: core.StageVerify, State: core.WorkOrderQueued, HeadSHA: "head"}, "next_stage is implement"},
			{"reviewed head", head("reviewed-head", "", false), core.WorkOrder{Stage: core.StageVerify, State: core.WorkOrderQueued, HeadSHA: "other-head"}, "differs from the verify head reviewed-head"},
			{"refresh head", head("reviewed-head", "refresh-head", true), core.WorkOrder{Stage: core.StageVerify, State: core.WorkOrderQueued, HeadSHA: "reviewed-head"}, "because approval_stale is set"},
			{"recovery stage", func(task *core.Task) { task.RecoveryStage = core.StageImplement }, core.WorkOrder{Stage: core.StageSpec, State: core.WorkOrderQueued}, "passed the plan gate"},
			{"task state", func(task *core.Task) { task.State = core.TaskClosed }, core.WorkOrder{Stage: core.StageImplement, State: core.WorkOrderTimedOut}, "terminal task state"},
			{"no refusal", head("reviewed-head", "", false), core.WorkOrder{Stage: core.StageVerify, State: core.WorkOrderQueued, HeadSHA: "reviewed-head"}, ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				task := seed(t, ctx, x.Workspace, tc.edit)
				loaded, err := st.GetTask(ctx, task.ID)
				requireOK(t, err)
				batched, err := st.ListTasksForRecovery(ctx, []string{task.ID})
				requireOK(t, err)
				order := tc.order
				order.ID, order.TaskID = task.ID+"-order", task.ID
				orders := []core.WorkOrder{order}
				fromTask, fromBatch := store.WorkOrderRecoveryRefusal(loaded, order, orders), store.WorkOrderRecoveryRefusal(batched[task.ID], order, orders)
				if fmt.Sprint(fromTask) != fmt.Sprint(fromBatch) {
					t.Fatalf("GetTask refusal=%v batched refusal=%v", fromTask, fromBatch)
				}
				if tc.want == "" && fromBatch != nil || tc.want != "" && (fromBatch == nil || !strings.Contains(RefusalDiagnostic(fromBatch), tc.want)) {
					t.Fatalf("refusal=%v want %q", fromBatch, tc.want)
				}
			})
		}
		awaiting := seed(t, ctx, x.Workspace, func(task *core.Task) { task.State = core.TaskAwaiting })
		requireOK(t, st.AppendEvent(ctx, core.Event{TaskID: awaiting.ID, Kind: "task.state_changed", At: time.Now().UTC(), Payload: json.RawMessage(`{"command":7}`)}))
		events, err := st.ListCompactEvents(ctx, awaiting.ID)
		requireOK(t, err)
		loaded, err := st.GetTask(ctx, awaiting.ID)
		requireOK(t, err)
		batched, err := st.ListTasksForRecovery(ctx, []string{awaiting.ID})
		requireOK(t, err)
		_, pending, gateErr := store.PlanRevisionGateState(batched[awaiting.ID], events)
		_, wantPending, wantErr := store.PlanRevisionGateState(loaded, events)
		if !pending || !errors.Is(gateErr, store.ErrPlanRevisionGateUnreadable) || pending != wantPending || gateErr.Error() != wantErr.Error() {
			t.Fatalf("batched gate pending=%t err=%v, GetTask gate pending=%t err=%v", pending, gateErr, wantPending, wantErr)
		}
	})
}

func sameEvents(got, want []core.Event) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i].ID != want[i].ID || got[i].Kind != want[i].Kind || got[i].TaskID != want[i].TaskID || !got[i].At.Equal(want[i].At) || string(got[i].Payload) != string(want[i].Payload) {
			return false
		}
	}
	return true
}

// runNextActionBatchReads compares the next-action assembler's batch reads
// with the per-task or full-history reads they replace on every backend
// (component-persistence, Task map and next-action batch reads).
func runNextActionBatchReads(t *testing.T, x Fixture, ctx context.Context, newTask func(string, string, core.TaskState, ...string) core.Task, requirement func(string, bool) string) {
	st := x.Backend
	base := time.Now().UTC().Add(-30 * time.Minute).Truncate(time.Second)
	t.Run("history equals the full-history fold", func(t *testing.T) {
		at := base
		next := func() time.Time { at = at.Add(time.Second); return at }
		raw := func(taskID, kind string, payload string) {
			t.Helper()
			requireOK(t, st.AppendEvent(ctx, core.Event{TaskID: taskID, Kind: kind, ActorRole: core.ActorSystem, At: next(), Payload: json.RawMessage(payload)}))
		}
		order := func(task core.Task, attempt int, terminal bool) string {
			t.Helper()
			id := fmt.Sprintf("%s-implement-%d", task.ID, attempt)
			requireOK(t, st.CreateJob(ctx, core.Job{ID: id, TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}))
			wo := core.WorkOrder{ID: id, TaskID: task.ID, JobID: id, Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: base, QueueDeadline: base.Add(time.Hour)}
			if terminal {
				wo.LastAttemptOutcome = core.WorkOrderOutcomeReleased
			}
			requireOK(t, CreateWorkOrder(ctx, st, wo))
			return id
		}

		history := newTask("history", "conveyor", core.TaskParked)
		raw(history.ID, "task.state_changed", `{"command":"triage.park"}`)
		for i := 0; i < 25; i++ {
			raw(history.ID, "task.state_changed", `{"from":"queued","to":"running"}`)
			raw(history.ID, "task.created", `{"body":"unrelated"}`)
		}
		raw(history.ID, "task.state_changed", `{"command":5}`)
		raw(history.ID, "task.state_changed", `{"command":""}`)
		raw(history.ID, "pipeline.bounce_limit", `{"window":2}`)
		raw(history.ID, "pipeline.bounce_limit", `{"window":0}`)
		// Pull-request numbers the Go int decoder rejects never displace an
		// older accepted one.
		overflow := newTask("pr overflow", "conveyor", core.TaskParked)
		raw(overflow.ID, "pull_request.opened", `{"number":42}`)
		raw(overflow.ID, "pull_request.opened", `{"number":9223372036854775808}`)
		boundary := newTask("pr boundary", "conveyor", core.TaskParked)
		raw(boundary.ID, "pull_request.opened", `{"number":42}`)
		raw(boundary.ID, "pull_request.opened", `{"number":9223372036854775807}`)
		invalid := newTask("pr invalid", "conveyor", core.TaskParked)
		raw(invalid.ID, "pull_request.opened", `{"number":3}`)
		for _, payload := range []string{`{"number":0}`, `{"number":-3}`, `{"number":null}`, `{}`, `{"number":"12"}`, `{"number":12.5}`, `{"number":99999999999999999999}`, `{"number":-9223372036854775809}`, `{"number":true}`, `[1]`, `null`} {
			raw(invalid.ID, "pull_request.opened", payload)
		}

		// An open episode with failures, an exhaustion, and dispatches inside
		// and outside episodes, of other heads, and of another task's order.
		episode := newTask("conflict episodes", "conveyor", core.TaskApproved)
		stranger := newTask("conflict stranger", "conveyor", core.TaskRunning)
		strangerOrder := order(stranger, 1, true)
		first, second, live, early := order(episode, 1, true), order(episode, 2, true), order(episode, 3, false), order(episode, 4, true)
		raw(episode.ID, "merge.conflict_fix_dispatched", `{"approved_head":"a","new_head":"b","work_order_id":"`+early+`"}`)
		for i := 0; i < 3; i++ {
			raw(episode.ID, "merge.blocked", `{"approved_head":"a","new_head":"b"}`)
			raw(episode.ID, "merge.conflict_dispatch_failed", `{"approved_head":"a","new_head":"b","next_retry_at":"2026-01-01T00:00:00Z"}`)
			raw(episode.ID, "merge.conflict_cleared", `{}`)
		}
		raw(episode.ID, "merge.blocked", `{"approved_head":"a","new_head":"b"}`)
		raw(episode.ID, "merge.conflict_fix_dispatched", `{"approved_head":"a","new_head":"b","work_order_id":"`+first+`"}`)
		raw(episode.ID, "merge.conflict_cleared", `{}`)
		raw(episode.ID, "merge.conflict_fix_dispatched", `{"approved_head":"a","new_head":"b","work_order_id":"`+early+`"}`)
		raw(episode.ID, "merge.blocked", `{"approved_head":"other","new_head":"b"}`)
		raw(episode.ID, "merge.blocked", `{"approved_head":"a","new_head":"b"}`)
		raw(episode.ID, "merge.conflict_fix_dispatched", `{"approved_head":"a","new_head":"b","work_order_id":"`+second+`"}`)
		raw(episode.ID, "merge.conflict_fix_dispatched", `{"approved_head":"a","new_head":"b","work_order_id":"`+strangerOrder+`"}`)
		raw(episode.ID, "merge.conflict_fix_dispatched", `{"approved_head":"a","new_head":"other","work_order_id":"`+live+`"}`)
		raw(episode.ID, "merge.conflict_fix_dispatched", `{"approved_head":"a","new_head":"b","work_order_id":7}`)
		raw(episode.ID, "merge.conflict_dispatch_failed", `{"approved_head":"a","new_head":"b","next_retry_at":"2026-02-01T00:00:00Z"}`)
		raw(episode.ID, "merge.conflict_dispatch_failed", `{"approved_head":"a","new_head":"b","next_retry_at":"not a time"}`)
		raw(episode.ID, "merge.conflict_dispatch_failed", `{"approved_head":"a","new_head":"b","next_retry_at":null}`)
		raw(episode.ID, "merge.conflict_dispatch_failed", `{"approved_head":"a","new_head":"other","next_retry_at":"2026-03-01T00:00:00Z"}`)
		raw(episode.ID, "merge.conflict_dispatch_exhausted", `{"approved_head":"a","new_head":"b"}`)
		raw(episode.ID, "merge.conflict_recovery_blocked", `{"approved_head":"a","new_head":"b"}`)
		// A cleared latest episode keeps only its dispatched orders.
		cleared := newTask("conflict cleared", "conveyor", core.TaskApproved)
		clearedOrder := order(cleared, 1, true)
		raw(cleared.ID, "merge.blocked", `{"approved_head":"a","new_head":"b"}`)
		raw(cleared.ID, "merge.conflict_fix_dispatched", `{"approved_head":"a","new_head":"b","work_order_id":"`+clearedOrder+`"}`)
		raw(cleared.ID, "merge.conflict_dispatch_exhausted", `{"approved_head":"a","new_head":"b"}`)
		raw(cleared.ID, "merge.conflict_cleared", `{}`)
		// An undecodable latest block is no conflict; a null block reads
		// empty heads.
		undecodable := newTask("conflict undecodable", "conveyor", core.TaskApproved)
		raw(undecodable.ID, "merge.blocked", `{"approved_head":"a","new_head":"b"}`)
		raw(undecodable.ID, "merge.blocked", `{"approved_head":5,"new_head":"b"}`)
		nullHeads := newTask("conflict null heads", "conveyor", core.TaskApproved)
		raw(nullHeads.ID, "merge.blocked", `null`)
		raw(nullHeads.ID, "merge.conflict_dispatch_failed", `{"approved_head":null,"new_head":""}`)
		raw(nullHeads.ID, "merge.conflict_dispatch_failed", `[1]`)
		tiedAt := next()
		requireOK(t, st.AppendEvent(ctx, core.Event{TaskID: nullHeads.ID, Kind: "merge.conflict_dispatch_failed", ActorRole: core.ActorSystem, At: tiedAt, Payload: json.RawMessage(`{"next_retry_at":"2026-04-01T00:00:00Z"}`)}))
		requireOK(t, st.AppendEvent(ctx, core.Event{TaskID: nullHeads.ID, Kind: "merge.conflict_fix_dispatched", ActorRole: core.ActorSystem, At: tiedAt, Payload: json.RawMessage(`{}`)}))
		// Unrelated kinds that carry the folded keys, a large unrelated
		// payload, and same-instant events: only the three folded kinds
		// count, and the higher event ID wins a timestamp tie.
		unrelated := newTask("history unrelated and tied", "conveyor", core.TaskParked)
		raw(unrelated.ID, "pipeline.bounce_limit", `{"window":4}`)
		raw(unrelated.ID, "task.note", `{"command":"unrelated.command","number":99,"window":99,"body":"`+strings.Repeat("y", 64<<10)+`"}`)
		raw(unrelated.ID, "pull_request.closed", `{"number":98}`)
		raw(unrelated.ID, "pipeline.bounced", `{"window":97,"command":"unrelated.bounce"}`)
		tie := next()
		for _, event := range []struct{ kind, payload string }{
			{"task.state_changed", `{"command":"tie.first"}`}, {"pull_request.opened", `{"number":11}`},
			{"task.state_changed", `{"command":"tie.second"}`}, {"pull_request.opened", `{"number":12}`},
		} {
			requireOK(t, st.AppendEvent(ctx, core.Event{TaskID: unrelated.ID, Kind: event.kind, ActorRole: core.ActorSystem, At: tie, Payload: json.RawMessage(event.payload)}))
		}
		raw(unrelated.ID, "task.note", `{"command":"later.unrelated","number":96}`)
		quiet := newTask("quiet history", "conveyor", core.TaskParked)
		raw(quiet.ID, "task.state_changed", `{"from":"queued","to":"parked"}`)
		// The gate source is the latest gate-source event's string source,
		// whichever of the three kinds it is (component-triage invariant 26).
		gateTriage := newTask("gate source triage", "conveyor", core.TaskAwaiting)
		raw(gateTriage.ID, "pipeline.bounce_limit", `{"source":"triage.output_invalid","window":3}`)
		raw(gateTriage.ID, "job.failed", `{"error":"invalid","source":"triage.output_invalid","diagnostic":{"phase":"output_validation"}}`)
		raw(gateTriage.ID, "job.summary", `{"source":"unrelated"}`)
		gateLater := newTask("gate source superseded", "conveyor", core.TaskAwaiting)
		raw(gateLater.ID, "job.failed", `{"error":"invalid","source":"triage.output_invalid"}`)
		raw(gateLater.ID, "context.authority_budget_exceeded", `{"reason_code":"authority_budget_exceeded"}`)
		raw(gateLater.ID, "pull_request.opened", `{"number":7}`)
		gateNumber := newTask("gate source number", "conveyor", core.TaskAwaiting)
		raw(gateNumber.ID, "pipeline.bounce_limit", `{"source":"spec.output_invalid","window":1}`)
		raw(gateNumber.ID, "pipeline.bounce_limit", `{"source":5,"window":2}`)
		gateArray := newTask("gate source array", "conveyor", core.TaskAwaiting)
		raw(gateArray.ID, "pipeline.bounce_limit", `{"source":"spec.output_invalid","window":1}`)
		raw(gateArray.ID, "job.failed", `[{"source":"triage.output_invalid"}]`)
		gateLong := newTask("gate source long", "conveyor", core.TaskAwaiting)
		longSource := strings.Repeat("é", 70)
		raw(gateLong.ID, "job.failed", `{"source":"`+longSource+`"}`)
		bounceDetails := newTask("bounce details", "conveyor", core.TaskAwaiting)
		raw(bounceDetails.ID, "pipeline.bounce_limit", `{"window":2,"feedback":"fix tests","review_policy":{"later_round_review":"full","refresh_review":"delta","fail_fast":true,"max_bounces":2,"distinct_models":true,"review_seat_min":2}}`)
		findingDispute := newTask("finding dispute", "conveyor", core.TaskAwaiting)
		raw(findingDispute.ID, "work_order.finding_dispute_escalated", `{"work_order_id":"wo-1","head_sha":"deadbeef","rationale":"reviewer misread","review_round":3}`)

		// One task per retry time at and beyond each acceptance boundary of
		// the Go decoder: each failure follows a dispatch, so the failure
		// alone decides the count and the last effective time.
		retryValues := []string{
			`"2026-01-01T00:00:00Z"`, `"2026-01-01T1:00:00Z"`, `"2026-01-01T00:00:00,5Z"`, `"2026-01-01T00:00:00.123456789012345678901234567890Z"`,
			`"2026-01-01T00:00:00+24:00"`, `"2026-01-01T00:00:00+24:01"`, `"2026-01-01T00:00:00+24:60"`, `"2026-01-01T23:59:59-23:59"`,
			`"2024-02-29T00:00:00Z"`, `"0000-02-29T00:00:00Z"`, `"2000-02-29T00:00:00Z"`, `"2026-04-30T00:00:00Z"`, `null`,
			`"2026-01-01T00:00:00+25:00"`, `"2026-01-01T00:00:00+24:61"`, `"2026-01-01T24:00:00Z"`, `"2026-01-01T00:60:00Z"`, `"2026-01-01T00:00:60Z"`,
			`"2023-02-29T00:00:00Z"`, `"1900-02-29T00:00:00Z"`, `"2026-04-31T00:00:00Z"`, `"2026-13-01T00:00:00Z"`, `"2026-00-01T00:00:00Z"`, `"2026-01-00T00:00:00Z"`,
			`"2026-01-01T123:00:00Z"`, `"2026-01-01t00:00:00Z"`, `"2026-01-01T00:00:00"`, `"2026-01-01T00:00:00.Z"`, `"2026-01-01T00:00:00+0100"`, `"26-01-01T00:00:00Z"`,
			`"\u0032026-01-01T00:00:00Z"`, `5`, `true`, `{}`, `["2026-01-01T00:00:00Z"]`, `"` + strings.Repeat("x", 4096) + `"`,
		}
		var retryTasks []core.Task
		for i, value := range retryValues {
			task := newTask(fmt.Sprintf("retry %d", i), "conveyor", core.TaskApproved)
			raw(task.ID, "merge.blocked", `{"approved_head":"a","new_head":"b"}`)
			raw(task.ID, "merge.conflict_fix_dispatched", `{"approved_head":"a","new_head":"b"}`)
			raw(task.ID, "merge.conflict_dispatch_failed", `{"approved_head":"a","new_head":"b","next_retry_at":`+value+`}`)
			retryTasks = append(retryTasks, task)
		}
		missingRetry := newTask("retry missing", "conveyor", core.TaskApproved)
		raw(missingRetry.ID, "merge.blocked", `{"approved_head":"a","new_head":"b"}`)
		raw(missingRetry.ID, "merge.conflict_dispatch_failed", `{"approved_head":"a","new_head":"b","next_retry_at":"2026-01-01T00:00:00Z"}`)
		raw(missingRetry.ID, "merge.conflict_dispatch_failed", `{"approved_head":"a","new_head":"b"}`)
		retryTasks = append(retryTasks, missingRetry)

		tasks := append([]core.Task{history, overflow, boundary, invalid, episode, cleared, undecodable, nullHeads, unrelated, quiet, gateTriage, gateLater, gateNumber, gateArray, gateLong, bounceDetails, findingDispute}, retryTasks...)
		ids := []string{"missing-" + core.NewTaskID()}
		for _, task := range tasks {
			ids = append(ids, task.ID)
		}
		got, err := st.ListNextActionHistory(ctx, ids)
		requireOK(t, err)
		for _, task := range tasks {
			all, err := st.ListEvents(ctx, task.ID)
			requireOK(t, err)
			orders, err := st.ListWorkOrdersForTasks(ctx, []string{task.ID})
			requireOK(t, err)
			want := store.FoldNextActionHistory(all, orders)
			if !sameHistory(got[task.ID], want) {
				t.Fatalf("task %s history=%+v want full fold %+v", task.Title, got[task.ID], want)
			}
			if gotConflict, oracle := store.MergeConflictFromHistory(got[task.ID].MergeConflict, orders), previousMergeConflict(all, orders); !sameConflict(gotConflict, oracle) {
				t.Fatalf("task %s merge conflict=%+v previous fold %+v", task.Title, gotConflict, oracle)
			}
		}
		if h := got[history.ID]; h.ParkCommand != "triage.park" || h.BounceCount != 0 || h.MergeConflict.Open {
			t.Fatalf("history fixture=%+v", h)
		}
		if g := got[gateTriage.ID]; g.GateSource != "triage.output_invalid" || g.BounceCount != 3 {
			t.Fatalf("gate source triage=%+v", g)
		}
		if g := got[gateLater.ID]; g.GateSource != "" || g.PullRequest != 7 {
			t.Fatalf("a later sourceless gate event kept an older source: %+v", g)
		}
		if g := got[gateNumber.ID]; g.GateSource != "" || g.BounceCount != 2 {
			t.Fatalf("a non-string source displaced nothing: %+v", g)
		}
		if g := got[gateArray.ID]; g.GateSource != "" || g.BounceCount != 1 {
			t.Fatalf("a non-object gate event reads no source: %+v", g)
		}
		if g := got[gateLong.ID]; g.GateSource != strings.Repeat("é", store.ParkCommandSummaryLength) {
			t.Fatalf("long gate source=%q, want its first %d characters", g.GateSource, store.ParkCommandSummaryLength)
		}
		if b := got[bounceDetails.ID]; b.BounceFeedback != "fix tests" || b.FrozenReviewPolicy == nil || !b.FrozenReviewPolicy.FailFast || b.FrozenReviewPolicy.ReviewSeatMin != 2 {
			t.Fatalf("bounce details=%+v", b)
		}
		if d := got[findingDispute.ID]; d.FindingDispute == nil || d.FindingDispute.HeadSHA != "deadbeef" || d.FindingDispute.Rationale != "reviewer misread" || d.FindingDispute.ReviewRound != 3 {
			t.Fatalf("finding dispute=%+v", d)
		}
		if u := got[unrelated.ID]; u.ParkCommand != "tie.second" || u.PullRequest != 12 || u.BounceCount != 4 {
			t.Fatalf("unrelated and tied history=%+v, want the tied events' higher IDs and only the folded kinds", u)
		}
		if got[overflow.ID].PullRequest != 42 || got[boundary.ID].PullRequest != 9223372036854775807 {
			t.Fatalf("pull requests overflow=%d boundary=%d, want 42 and the int64 maximum", got[overflow.ID].PullRequest, got[boundary.ID].PullRequest)
		}
		if n := got[invalid.ID].PullRequest; n != 3 && n != 100 {
			t.Fatalf("invalid pull request numbers displaced the valid one: %d", n)
		}
		e := got[episode.ID].MergeConflict
		if !e.Open || e.Cleared || !e.Exhausted || e.Failures != 2 || e.NextRetryAt != nil || !reflect.DeepEqual(e.DispatchedOrderIDs, sortedStrings(first, second)) {
			t.Fatalf("episode summary=%+v want dispatched %s and %s", e, first, second)
		}
		if c := got[cleared.ID].MergeConflict; !c.Open || !c.Cleared || c.Exhausted || c.Failures != 0 || c.NextRetryAt != nil || !reflect.DeepEqual(c.DispatchedOrderIDs, []string{clearedOrder}) {
			t.Fatalf("cleared summary=%+v", c)
		}
		if got[undecodable.ID].MergeConflict.Open || !got[nullHeads.ID].MergeConflict.Open {
			t.Fatalf("undecodable=%+v null heads=%+v", got[undecodable.ID].MergeConflict, got[nullHeads.ID].MergeConflict)
		}
		for _, id := range []string{quiet.ID, undecodable.ID, ids[0]} {
			if _, ok := got[id]; ok {
				t.Fatalf("task %s without a folded field returned %+v", id, got[id])
			}
		}
		empty, err := st.ListNextActionHistory(ctx, nil)
		requireOK(t, err)
		foreign, err := st.ListNextActionHistory(store.WithWorkspace(ctx, x.Workspace+"-history-foreign"), ids)
		requireOK(t, err)
		if len(empty) != 0 || len(foreign) != 0 {
			t.Fatalf("empty=%+v foreign=%+v", empty, foreign)
		}
	})
	t.Run("open dependents read only the neighborhood", func(t *testing.T) {
		blocker := newTask("dependents blocker", "conveyor", core.TaskRunning)
		other := newTask("dependents other blocker", "conveyor", core.TaskRunning)
		open := newTask("dependents open", "conveyor", core.TaskQueued, blocker.ID)
		both := newTask("dependents both", "app", core.TaskAwaiting, blocker.ID, other.ID)
		merged := newTask("dependents merged", "conveyor", core.TaskMerged, blocker.ID)
		closed := newTask("dependents closed", "conveyor", core.TaskClosed, blocker.ID)
		elsewhere := newTask("dependents elsewhere", "conveyor", core.TaskQueued, other.ID)
		head := func(task core.Task) store.TaskHead {
			return store.TaskHead{ID: task.ID, Title: task.Title, State: task.State}
		}
		sorted := func(heads ...store.TaskHead) []store.TaskHead {
			sort.Slice(heads, func(i, j int) bool { return heads[i].ID < heads[j].ID })
			return heads
		}
		got, err := st.ListOpenDependents(ctx, []string{blocker.ID})
		requireOK(t, err)
		if want := sorted(head(open), head(both)); !reflect.DeepEqual(got, want) {
			t.Fatalf("dependents of blocker=%+v want %+v (merged %s, closed %s excluded)", got, want, merged.ID, closed.ID)
		}
		got, err = st.ListOpenDependents(ctx, []string{other.ID, blocker.ID, blocker.ID})
		requireOK(t, err)
		if want := sorted(head(open), head(both), head(elsewhere)); !reflect.DeepEqual(got, want) {
			t.Fatalf("dependents of both=%+v want %+v", got, want)
		}
		got, err = st.ListOpenDependents(ctx, nil)
		requireOK(t, err)
		foreign, err := st.ListOpenDependents(store.WithWorkspace(ctx, x.Workspace+"-dependents-foreign"), []string{blocker.ID})
		requireOK(t, err)
		if len(got) != 0 || len(foreign) != 0 {
			t.Fatalf("empty=%+v foreign=%+v", got, foreign)
		}
	})
	t.Run("design pins equal the full context fold", func(t *testing.T) {
		pinned := newTask("pins", "conveyor", core.TaskQueued)
		unpinned := newTask("pins none", "conveyor", core.TaskQueued)
		at := base.Add(10 * time.Minute)
		attach := func(taskID, kind, payload string) {
			t.Helper()
			at = at.Add(time.Second)
			requireOK(t, st.AppendEvent(ctx, core.Event{TaskID: taskID, Kind: kind, ActorRole: core.ActorSystem, At: at, Payload: json.RawMessage(payload)}))
		}
		for round := 1; round <= 3; round++ {
			attach(pinned.ID, store.TaskContextDesignAdded, fmt.Sprintf(`{"id":"design-pin-x","version":%d}`, round))
			attach(pinned.ID, store.TaskContextDesignAdded, `{"id":"design-pin-y","version":1}`)
			attach(pinned.ID, store.TaskContextDesignRemoved, `{"id":"design-pin-y"}`)
			attach(pinned.ID, store.TaskContextDesignRemoved, `{"id":"design-pin-x"}`)
		}
		attach(pinned.ID, store.TaskContextDesignAdded, `{"id":"design-pin-x","version":4}`)
		attach(pinned.ID, "task.state_changed", `{"from":"queued","to":"running"}`)
		attach(pinned.ID, store.TaskContextDesignAdded, `{"id":"design-pin-z","version":1}`)
		attach(pinned.ID, store.TaskContextDesignAdded, `{"id":"design-pin-z","version":"two"}`)
		attach(pinned.ID, store.TaskContextDesignRemoved, `{"id":"design-pin-z","version":2.5}`)
		attach(pinned.ID, store.TaskContextDesignRemoved, `{"id":5}`)
		attach(pinned.ID, store.TaskContextDesignAdded, `{"id":"design-pin-w","version":9223372036854775808}`)
		attach(pinned.ID, store.TaskContextDesignAdded, `{"id":"design-pin-n","version":-9223372036854775808}`)
		attach(pinned.ID, store.TaskContextDesignAdded, `{"id":"design-pin-v","version":null}`)
		attach(pinned.ID, store.TaskContextDesignAdded, `[1]`)
		attach(pinned.ID, store.TaskContextRequirementAdded, `{"id":"req-pin"}`)
		attach(unpinned.ID, store.TaskContextRequirementAdded, `{"id":"req-pin"}`)
		attach(unpinned.ID, store.TaskContextDesignAdded, `{"id":"design-pin-gone","version":1}`)
		attach(unpinned.ID, store.TaskContextDesignRemoved, `{"id":"design-pin-gone"}`)
		requested := []string{"design-pin-x", "design-pin-z", "design-pin-n", "design-pin-v", "design-pin-w", "design-pin-y", "design-pin-gone", ""}
		got, err := st.ListTaskContextDesignPins(ctx, []string{pinned.ID, unpinned.ID}, requested)
		requireOK(t, err)
		all, err := st.ListEvents(ctx, pinned.ID)
		requireOK(t, err)
		_, want := store.ActiveTaskContextReferences(all)
		if !reflect.DeepEqual(got[pinned.ID], want) || want["design-pin-x"] != 4 || want["design-pin-z"] != 1 || len(want) != 4 {
			t.Fatalf("pins=%+v want %+v", got[pinned.ID], want)
		}
		// Only requested documents cross the boundary.
		narrow, err := st.ListTaskContextDesignPins(ctx, []string{pinned.ID, unpinned.ID}, []string{"design-pin-z", "design-pin-missing"})
		requireOK(t, err)
		if !reflect.DeepEqual(narrow, map[string]map[string]int{pinned.ID: {"design-pin-z": 1}}) {
			t.Fatalf("narrow pins=%+v", narrow)
		}
		none, err := st.ListTaskContextDesignPins(ctx, []string{pinned.ID}, nil)
		requireOK(t, err)
		if len(none) != 0 {
			t.Fatalf("pins without requested documents=%+v", none)
		}
		if _, ok := got[unpinned.ID]; ok {
			t.Fatalf("task without a design pin returned %+v", got[unpinned.ID])
		}
	})
	t.Run("document heads equal the per-document reads", func(t *testing.T) {
		confirmed := requirement("heads confirmed", true)
		unconfirmed := requirement("heads unconfirmed", false)
		archived := requirement("heads archived", true)
		requireOK(t, st.ArchiveRequirement(ctx, archived, requirementConformanceActor, nil))
		designID := "design-heads-" + core.NewTaskID()
		design, version, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: designID, Title: "Heads design", Category: "Component design"}, core.SystemDesignVersion{Content: designContent("heads"), Origin: core.SystemDesignOriginOperator})
		requireOK(t, err)
		_, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, version.Version)
		requireOK(t, err)
		pendingDesign := "design-heads-pending-" + core.NewTaskID()
		_, _, err = st.CreateSystemDesign(ctx, core.SystemDesign{ID: pendingDesign, Title: "Heads pending design", Category: "Component design"}, core.SystemDesignVersion{Content: designContent("pending"), Origin: core.SystemDesignOriginOperator})
		requireOK(t, err)
		missing := "missing-doc-" + core.NewTaskID()
		ids := []string{confirmed, unconfirmed, archived, designID, pendingDesign, missing, confirmed}
		got, err := st.ListDocumentHeads(ctx, ids)
		requireOK(t, err)
		for _, id := range ids {
			var want store.DocumentHead
			found := true
			if requirement, err := st.GetRequirement(ctx, id); err == nil {
				want = store.DocumentHead{ID: id, Tier: store.DocumentHeadRequirement, CurrentVersion: requirement.CurrentVersion, Archived: requirement.Archived}
			} else if design, err := st.GetSystemDesign(ctx, id); err == nil {
				want = store.DocumentHead{ID: id, Tier: store.DocumentHeadSystemDesign, CurrentVersion: design.CurrentVersion, Archived: design.Archived}
			} else {
				found = false
			}
			head, ok := got[id]
			if ok != found || head != want {
				t.Fatalf("document %s head=%+v/%t want %+v/%t", id, head, ok, want, found)
			}
		}
		if !got[archived].Archived || got[unconfirmed].CurrentVersion != 0 || got[designID].Tier != store.DocumentHeadSystemDesign || got[designID].CurrentVersion != version.Version {
			t.Fatalf("fixture did not exercise the heads: %+v", got)
		}
	})
	t.Run("verification reviews equal the per-order reads", func(t *testing.T) {
		reader, ok := st.(store.VerificationReviewReader)
		batch, batched := st.(store.VerificationReviewBatchReader)
		if !ok || !batched {
			t.Fatalf("backend reads verification reviews=%t batched=%t", ok, batched)
		}
		now := time.Now().UTC().Truncate(time.Second)
		order := func(task core.Task) string {
			t.Helper()
			id := task.ID + "-verify-1"
			requireOK(t, st.CreateJob(ctx, core.Job{ID: id, TaskID: task.ID, Stage: core.StageVerify, State: core.JobPending}))
			requireOK(t, CreateWorkOrder(ctx, st, core.WorkOrder{ID: id, TaskID: task.ID, JobID: id, Stage: core.StageVerify, State: core.WorkOrderQueued, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour)}))
			return id
		}
		first, second := newTask("reviews first", "conveyor", core.TaskRunning), newTask("reviews second", "conveyor", core.TaskRunning)
		refs := []store.VerificationReviewRef{{TaskID: first.ID, OrderID: order(first)}, {TaskID: second.ID, OrderID: order(second)}}
		got, err := batch.ReadVerificationReviews(ctx, refs)
		requireOK(t, err)
		for _, ref := range refs {
			want, err := reader.ReadVerificationReview(ctx, ref.TaskID, ref.OrderID)
			requireOK(t, err)
			if !reflect.DeepEqual(got[ref.OrderID].Rows, want.Rows) || got[ref.OrderID].Order.ID != want.Order.ID || got[ref.OrderID].Order.TaskID != ref.TaskID {
				t.Fatalf("order %s batch=%+v single=%+v", ref.OrderID, got[ref.OrderID], want)
			}
		}
		empty, err := batch.ReadVerificationReviews(ctx, nil)
		requireOK(t, err)
		if len(empty) != 0 {
			t.Fatalf("empty input=%+v", empty)
		}
		// An order of another task gets the per-order read's outcome: the
		// durable backends refuse it, and the volatile read returns the order
		// for the caller's own refusal.
		crossed := store.VerificationReviewRef{TaskID: first.ID, OrderID: refs[1].OrderID}
		single, singleErr := reader.ReadVerificationReview(ctx, crossed.TaskID, crossed.OrderID)
		crossedBatch, batchErr := batch.ReadVerificationReviews(ctx, []store.VerificationReviewRef{crossed})
		if (singleErr == nil) != (batchErr == nil) || errors.Is(singleErr, store.ErrVerificationAccess) != errors.Is(batchErr, store.ErrVerificationAccess) {
			t.Fatalf("another task's order batch err=%v single err=%v", batchErr, singleErr)
		}
		if singleErr == nil && (crossedBatch[crossed.OrderID].Order.ID != single.Order.ID || !reflect.DeepEqual(crossedBatch[crossed.OrderID].Rows, single.Rows)) {
			t.Fatalf("another task's order batch=%+v single=%+v", crossedBatch[crossed.OrderID], single)
		}
	})
}

// sameHistory compares two summaries field by field; the retry time
// compares by the instant it decodes to, because each backend serializes
// JSON its own way.
func sameHistory(got, want store.NextActionHistory) bool {
	g, w := got.MergeConflict, want.MergeConflict
	if got.ParkCommand != want.ParkCommand || got.PullRequest != want.PullRequest || got.BounceCount != want.BounceCount ||
		got.BounceFeedback != want.BounceFeedback || !reflect.DeepEqual(got.FrozenReviewPolicy, want.FrozenReviewPolicy) ||
		!reflect.DeepEqual(got.FindingDispute, want.FindingDispute) || got.GateSource != want.GateSource ||
		g.Open != w.Open || g.Cleared != w.Cleared || g.Exhausted != w.Exhausted || g.Failures != w.Failures ||
		(g.NextRetryAt == nil) != (w.NextRetryAt == nil) || !reflect.DeepEqual(g.DispatchedOrderIDs, w.DispatchedOrderIDs) {
		return false
	}
	if g.NextRetryAt == nil {
		return true
	}
	if len(g.NextRetryAt) > 37 {
		return false
	}
	decode := func(raw json.RawMessage) (time.Time, bool) {
		var payload struct {
			NextRetryAt time.Time `json:"next_retry_at"`
		}
		err := json.Unmarshal(append(append(json.RawMessage(`{"next_retry_at":`), raw...), '}'), &payload)
		return payload.NextRetryAt, err == nil
	}
	a, okA := decode(g.NextRetryAt)
	b, okB := decode(w.NextRetryAt)
	return okA && okB && a.Equal(b)
}

// previousMergeConflict is the merge-conflict fold the assembler applied to
// the full history before the bounded summary: the latest merge.blocked
// decides the episode, and MergeConflictDispatchState folds every event.
func previousMergeConflict(events []core.Event, orders []core.WorkOrder) nextaction.MergeConflict {
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind != "merge.blocked" {
			continue
		}
		var heads struct {
			ApprovedHead string `json:"approved_head"`
			NewHead      string `json:"new_head"`
		}
		if json.Unmarshal(events[i].Payload, &heads) != nil {
			return nextaction.MergeConflict{}
		}
		state := store.MergeConflictDispatchState(events, heads.ApprovedHead, heads.NewHead, orders)
		return nextaction.MergeConflict{Open: true, Exhausted: state.Exhausted || state.Failures >= 3, NextRetryAt: state.NextRetryAt}
	}
	return nextaction.MergeConflict{}
}

// sameConflict compares merge-conflict results by instant, because each
// decode of an offset time builds its own fixed zone.
func sameConflict(a, b nextaction.MergeConflict) bool {
	return a.Open == b.Open && a.Exhausted == b.Exhausted && a.NextRetryAt.Equal(b.NextRetryAt)
}

// taskMapEventSentinel is stored in a hidden task's event payload and must
// never appear in a map answer.
const taskMapEventSentinel = "TASK-MAP-EVENT-SENTINEL"

const taskMapFilterLabel = "Hidden by the repository filter"

// taskMapEnvelope is the served map's part the hidden-dependency cases read.
type taskMapEnvelope struct {
	Tasks []struct {
		ID string `json:"id"`
	} `json:"tasks"`
	HiddenDependencies []taskMapHiddenWire `json:"hidden_dependencies"`
	StatusLabels       []struct {
		ID    string `json:"id"`
		Label string `json:"label"`
	} `json:"status_labels"`
	LegendGroups []struct {
		ID     string `json:"id"`
		Label  string `json:"label"`
		Status string `json:"status"`
	} `json:"legend_groups"`
}

type taskMapHiddenWire struct {
	ID    string         `json:"id"`
	Title string         `json:"title"`
	State core.TaskState `json:"state"`
	Label string         `json:"label"`
}

// readTaskMapRoute reads GET /v1/task-map through the real handler, checks
// the parts every answer carries whatever it selects, and returns the decoded
// answer with its raw body. Every array is present and sorted, each hidden
// dependency carries exactly four fields, and the status and legend labels
// are complete and in order.
func readTaskMapRoute(t *testing.T, x Fixture, query string) (taskMapEnvelope, string) {
	t.Helper()
	if x.LineageHTTP == nil {
		t.Fatal("conformance fixture must provide LineageHTTP for the task map route")
	}
	request := httptest.NewRequest(http.MethodGet, "/v1/task-map?"+query, nil)
	request.Header.Set("Authorization", "Bearer "+LineageHTTPToken)
	request.Header.Set("X-Workspace-ID", x.Workspace)
	response := httptest.NewRecorder()
	x.LineageHTTP(t).ServeHTTP(response, request)
	raw := response.Body.String()
	if response.Code != http.StatusOK {
		t.Fatalf("%s status=%d body=%s", query, response.Code, raw)
	}
	var fields map[string][]map[string]json.RawMessage
	requireOK(t, json.Unmarshal([]byte(raw), &fields))
	for _, name := range []string{"tasks", "requirements", "hidden_dependencies", "status_labels", "legend_groups"} {
		if fields[name] == nil {
			t.Fatalf("%s answered no %s array: %s", query, name, raw)
		}
	}
	for _, entry := range fields["hidden_dependencies"] {
		keys := make([]string, 0, len(entry))
		for key := range entry {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		if !slices.Equal(keys, []string{"id", "label", "state", "title"}) {
			t.Fatalf("%s hidden dependency keys=%v", query, keys)
		}
	}
	var got taskMapEnvelope
	requireOK(t, json.Unmarshal([]byte(raw), &got))
	if !slices.IsSortedFunc(got.HiddenDependencies, func(a, b taskMapHiddenWire) int { return strings.Compare(a.ID, b.ID) }) {
		t.Fatalf("%s hidden dependencies are not in ID order: %+v", query, got.HiddenDependencies)
	}
	var statuses, legend []string
	for _, entry := range got.StatusLabels {
		statuses = append(statuses, entry.ID+"="+entry.Label)
	}
	for _, entry := range got.LegendGroups {
		legend = append(legend, entry.ID+"="+entry.Label+"/"+entry.Status)
	}
	if want := []string{"blocked=Blocked", "plan_gate=Plan gate", "merge_gate=Merge gate", "needs_you=Needs you", "running=Running", "ready=Ready", "parked=Parked"}; !slices.Equal(statuses, want) {
		t.Fatalf("%s status labels=%v want %v", query, statuses, want)
	}
	if want := []string{"needs_you=Needs you/needs_you", "working=Working/running", "queued=Queued/ready", "blocked=Blocked/blocked", "finished=Finished/merged"}; !slices.Equal(legend, want) {
		t.Fatalf("%s legend groups=%v want %v", query, legend, want)
	}
	return got, raw
}

// runTaskMapHiddenDependencies reads the real route over one repository that
// waits on another. Two open web tasks share one open api target, and one of
// them also waits on a merged and a closed api task and on a closed web task
// that waited on a merged web task. The web filter hides the three api
// targets. With Finished off it also leaves out the merged web task, which
// only a finished task names (req-board-map; DEC-276).
func runTaskMapHiddenDependencies(t *testing.T, x Fixture, ctx context.Context, newTask func(string, string, core.TaskState, ...string) core.Task, perform func(string, core.TaskCommand)) {
	const web, api = "map-web", "map-api"
	openTarget := newTask("open api target", api, core.TaskRunning)
	mergedTarget := newTask("merged api target", api, core.TaskQueued)
	closedTarget := newTask("closed api target", api, core.TaskQueued)
	chainMerged := newTask("merged web root", web, core.TaskQueued)
	chainClosed := newTask("closed web link", web, core.TaskQueued, chainMerged.ID)
	first := newTask("first web task", web, core.TaskQueued, openTarget.ID, mergedTarget.ID, closedTarget.ID, chainClosed.ID)
	second := newTask("second web task", web, core.TaskQueued, openTarget.ID)
	requireOK(t, x.Backend.AppendEvent(ctx, core.Event{TaskID: openTarget.ID, Kind: "pipeline.dispatched", ActorRole: core.ActorSystem, At: time.Now().UTC().Truncate(time.Second), Payload: core.JSONPayload(map[string]any{"note": taskMapEventSentinel})}))
	perform(mergedTarget.ID, core.TaskMergeRecover)
	perform(chainMerged.ID, core.TaskMergeRecover)
	perform(closedTarget.ID, core.TaskCancel)
	perform(chainClosed.ID, core.TaskCancel)

	hidden := func(task core.Task, state core.TaskState, label string) taskMapHiddenWire {
		return taskMapHiddenWire{ID: task.ID, Title: task.Title, State: state, Label: label}
	}
	api3 := []taskMapHiddenWire{
		hidden(openTarget, core.TaskRunning, taskMapFilterLabel),
		hidden(mergedTarget, core.TaskMerged, "Merged"),
		hidden(closedTarget, core.TaskClosed, "Closed"),
	}
	root := hidden(chainMerged, core.TaskMerged, "Merged")
	webOpen := []string{first.ID, second.ID, chainClosed.ID}
	all := append([]string{openTarget.ID, mergedTarget.ID, closedTarget.ID}, webOpen...)
	for _, c := range []struct {
		query  string
		tasks  []string
		hidden []taskMapHiddenWire
	}{
		{"repository=" + web, webOpen, append(slices.Clone(api3), root)},
		{"include_finished=true&repository=" + web, append(slices.Clone(webOpen), chainMerged.ID), api3},
		{"repository=" + web + "&repository=" + api, all, []taskMapHiddenWire{root}},
		{"include_finished=true&repository=" + web + "&repository=" + api, append(slices.Clone(all), chainMerged.ID), nil},
		{"repository=" + api, []string{openTarget.ID}, nil},
		{"repository=absent", nil, nil},
	} {
		got, raw := readTaskMapRoute(t, x, c.query)
		ids := map[string]int{}
		for _, item := range got.Tasks {
			ids[item.ID]++
		}
		want := map[string]int{}
		for _, id := range c.tasks {
			want[id] = 1
		}
		if !reflect.DeepEqual(ids, want) {
			t.Fatalf("%s tasks=%v want %v", c.query, ids, want)
		}
		sort.Slice(c.hidden, func(i, j int) bool { return c.hidden[i].ID < c.hidden[j].ID })
		if !slices.Equal(got.HiddenDependencies, c.hidden) {
			t.Fatalf("%s hidden=%+v want %+v", c.query, got.HiddenDependencies, c.hidden)
		}
		for _, sentinel := range []string{taskMapBodySentinel, taskMapEventSentinel} {
			if strings.Contains(raw, sentinel) {
				t.Fatalf("%s answer carried %s: %s", c.query, sentinel, raw)
			}
		}
	}
	// The unfiltered answer carries the three api targets as tasks, so only
	// the finished root that a finished task names is outside it.
	unfiltered, _ := readTaskMapRoute(t, x, "")
	if !slices.Contains(unfiltered.HiddenDependencies, root) || slices.ContainsFunc(unfiltered.HiddenDependencies, func(entry taskMapHiddenWire) bool {
		return entry.ID == openTarget.ID || entry.ID == mergedTarget.ID || entry.ID == closedTarget.ID
	}) {
		t.Fatalf("unfiltered hidden=%+v want %+v and no api target", unfiltered.HiddenDependencies, root)
	}
	finished, _ := readTaskMapRoute(t, x, "include_finished=true")
	if len(finished.HiddenDependencies) != 0 {
		t.Fatalf("an answer with every task still hides %+v", finished.HiddenDependencies)
	}
	// The body and the event the answers leave out are stored.
	stored, err := x.Backend.GetTask(ctx, openTarget.ID)
	requireOK(t, err)
	events, err := x.Backend.ListEvents(ctx, openTarget.ID)
	requireOK(t, err)
	if !strings.Contains(stored.Body, taskMapBodySentinel) || !slices.ContainsFunc(events, func(event core.Event) bool {
		return strings.Contains(string(event.Payload), taskMapEventSentinel)
	}) {
		t.Fatalf("the hidden target stores no sentinel: body=%q events=%d", stored.Body, len(events))
	}
}

// runTaskMapHiddenIsolation shows that no title, ID, or state of another
// workspace reaches a map answer, and that no public writer stores an edge to
// another workspace's task (component-persistence rule 5).
func runTaskMapHiddenIsolation(t *testing.T, x Fixture, ctx context.Context, newTask func(string, string, core.TaskState, ...string) core.Task) {
	const title = "TASK-MAP-FOREIGN-TITLE"
	st, foreign := x.Backend, x.Workspace+"-map-foreign"
	foreignCtx := store.WithActor(store.WithWorkspace(context.Background(), foreign), store.SystemActor())
	_, err := st.BootstrapWorkspaceConfig(foreignCtx, &config.Config{Workspace: foreign, Repos: x.Config.Repos})
	requireOK(t, err)
	build := func(workspace, name string) core.Task {
		id := core.NewTaskID()
		return core.Task{ID: id, Workspace: workspace, Repo: "map-isolated", BaseBranch: "main", Branch: "conveyor/task-" + id, Title: name, State: core.TaskQueued, NextStage: core.StageImplement, CreatedAt: time.Now().UTC().Truncate(time.Second)}
	}
	other := build(foreign, title)
	requireOK(t, st.CreateTaskWithDependencies(foreignCtx, other, nil))
	stored, err := st.GetTask(foreignCtx, other.ID)
	requireOK(t, err)
	if stored.Title != title {
		t.Fatalf("the foreign task's title=%q want %q", stored.Title, title)
	}
	target := newTask("isolated target", "map-isolated-target", core.TaskQueued)
	crossing := build(x.Workspace, "crossing task")
	if err = st.CreateTaskWithDependencies(ctx, crossing, []string{other.ID}); err == nil {
		t.Fatal("the backend stored a dependency on another workspace's task")
	}
	// The same task is accepted with a dependency of its own workspace.
	requireOK(t, st.CreateTaskWithDependencies(ctx, crossing, []string{target.ID}))
	got, raw := readTaskMapRoute(t, x, "repository=map-isolated")
	want := taskMapHiddenWire{ID: target.ID, Title: target.Title, State: core.TaskQueued, Label: taskMapFilterLabel}
	if !slices.Equal(got.HiddenDependencies, []taskMapHiddenWire{want}) {
		t.Fatalf("hidden=%+v want %+v", got.HiddenDependencies, want)
	}
	_, everything := readTaskMapRoute(t, x, "include_finished=true")
	for _, body := range []string{raw, everything} {
		if !strings.Contains(body, crossing.ID) || strings.Contains(body, title) || strings.Contains(body, other.ID) {
			t.Fatalf("the answer lost its own task or carried the foreign one: %s", body)
		}
	}
}

// runTaskMapHiddenStatements holds the read to one statement count whether a
// task hides one dependency or many, so no target is read on its own.
func runTaskMapHiddenStatements(t *testing.T, x Fixture, ctx context.Context, newTask func(string, string, core.TaskState, ...string) core.Task) {
	if x.DrainReadQueries == nil {
		if x.Backend.IsDurable() {
			t.Fatal("a durable conformance fixture must provide DrainReadQueries")
		}
		t.Skip("the memory backend runs no SQL statements")
	}
	counts := map[int]uint64{}
	for _, size := range []int{1, 12} {
		repo := fmt.Sprintf("map-hides-%d", size)
		targets := make([]string, size)
		for i := range targets {
			targets[i] = newTask(fmt.Sprintf("counted target %d", i), repo+"-target", core.TaskQueued).ID
		}
		newTask("counted task", repo, core.TaskQueued, targets...)
		x.DrainReadQueries()
		got, err := x.Backend.ListTaskMap(ctx, store.TaskMapQuery{Repositories: []string{repo}})
		counts[size] = x.DrainReadQueries()["ListTaskMap"]
		requireOK(t, err)
		if len(got.Tasks) != 1 || len(got.HiddenDependencies) != size {
			t.Fatalf("size %d: tasks=%d hidden=%d", size, len(got.Tasks), len(got.HiddenDependencies))
		}
	}
	if counts[1] == 0 || counts[1] != counts[12] {
		t.Fatalf("statements by hidden dependencies=%v, want one nonzero count", counts)
	}
}

// runTaskMapUnresolved assembles maps whose edges name targets no backend
// can store without an error in another part. A target absent from the
// workspace fails the whole read. An open target is served with the filter
// label whatever left it out, so a task filed between two queries of one read
// never fails the map.
func runTaskMapUnresolved(t *testing.T) {
	const web, api = "web", "api"
	waiting := core.Task{ID: "waiting", Repo: web, State: core.TaskQueued}
	edges := map[string][]string{waiting.ID: {"target"}}
	assemble := func(repositories []string, targets map[string]store.TaskHead) (store.TaskMap, error) {
		return store.AssembleTaskMap(store.TaskMapQuery{Repositories: repositories}, []core.Task{waiting}, edges, targets, nil)
	}
	head := func(state core.TaskState) map[string]store.TaskHead {
		return map[string]store.TaskHead{"target": {ID: "target", Title: "Target", State: state}}
	}
	for _, c := range []struct {
		name         string
		repositories []string
		state        core.TaskState
		label        string
	}{
		{"open behind the filter", []string{web}, core.TaskRunning, taskMapFilterLabel},
		{"open inside the selection", []string{web, api}, core.TaskRunning, taskMapFilterLabel},
		{"open with no selection", nil, core.TaskQueued, taskMapFilterLabel},
		{"merged", nil, core.TaskMerged, "Merged"},
		{"closed", nil, core.TaskClosed, "Closed"},
	} {
		got, err := assemble(c.repositories, head(c.state))
		requireOK(t, err)
		want := []store.TaskMapHiddenDependency{{ID: "target", Title: "Target", State: c.state, Label: c.label}}
		if len(got.Tasks) != 1 || !slices.Equal(got.HiddenDependencies, want) {
			t.Fatalf("%s: tasks=%d hidden=%+v want %+v", c.name, len(got.Tasks), got.HiddenDependencies, want)
		}
	}
	// A task missing altogether and a task of another workspace look alike
	// here: neither is among the bound workspace's targets.
	for name, targets := range map[string]map[string]store.TaskHead{
		"missing": nil,
		"foreign": {"other": {ID: "other", Title: "Other", State: core.TaskRunning}},
	} {
		got, err := assemble([]string{web}, targets)
		if err == nil || !strings.Contains(err.Error(), "target") {
			t.Fatalf("%s target: error=%v", name, err)
		}
		if !reflect.DeepEqual(got, store.TaskMap{}) {
			t.Fatalf("%s target returned a partial map: %+v", name, got)
		}
	}
}
