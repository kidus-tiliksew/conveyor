package storetest

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// runTaskDetailReads proves the task-detail document metadata read on every
// backend: it equals the same backend's single-item reads for its selection
// and never returns another workspace's rows (component-persistence,
// Task-detail batch reads).
func runTaskDetailReads(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	foreign := store.WithWorkspace(ctx, "task-detail-foreign")

	t.Run("UnrelatedHistoryLeavesSelectionsUnchanged", func(t *testing.T) {
		seed := SeedTaskDetailReads(t, st, ctx, "detail-"+strings.ToLower(core.NewTaskID()))
		before := ReadTaskDetailSelections(t, st, ctx, seed)
		GrowUnrelatedTaskDetailHistory(t, st, ctx, seed, "CONFORMANCE-DETAIL-SENTINEL", 3)
		after := ReadTaskDetailSelections(t, st, ctx, seed)
		if before != after || strings.Contains(after, "CONFORMANCE-DETAIL-SENTINEL") {
			t.Fatalf("selections changed with unrelated history:\nbefore %s\nafter  %s", before, after)
		}
	})

	t.Run("SelectedGrowthFollowsTheOutputBounds", func(t *testing.T) {
		seed := SeedTaskDetailReads(t, st, ctx, "detail-grow-"+strings.ToLower(core.NewTaskID()))
		count := func() int {
			t.Helper()
			metadata, err := st.ListDocumentMetadata(ctx, seed.DocumentIDs)
			requireOK(t, err)
			return len(metadata.Requirements) + len(metadata.Designs)
		}
		documents := count()
		GrowSelectedTaskDetail(t, st, ctx, &seed, 3)
		if grown := count(); grown != documents+3 {
			t.Fatalf("selected growth: documents %d->%d", documents, grown)
		}
		ReadTaskDetailSelections(t, st, ctx, seed)
	})

	t.Run("SelectionsFailWithoutPartialResults", func(t *testing.T) {
		seed := SeedTaskDetailReads(t, st, ctx, "detail-fail-"+strings.ToLower(core.NewTaskID()))
		done, cancel := context.WithCancel(ctx)
		cancel()
		if metadata, err := st.ListDocumentMetadata(done, seed.DocumentIDs); err == nil || metadata.Requirements != nil || metadata.Designs != nil {
			t.Fatalf("metadata with a done context = %+v, %v; want no result and an error", metadata, err)
		}
		// The live context still reads every selection.
		ReadTaskDetailSelections(t, st, ctx, seed)
	})

	t.Run("CitedDecisions", func(t *testing.T) { runCitedDecisions(t, st, ctx, foreign) })

	t.Run("DocumentMetadataKeepsBothTiers", func(t *testing.T) {
		suffix := core.NewTaskID()
		requirementVersion := func(content string) core.RequirementVersion {
			return core.RequirementVersion{Content: content, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Keep detail metadata."}}, Origin: core.RequirementOriginOperator}
		}
		shared, confirmedOnly, unconfirmed, successor := "detail-shared-"+suffix, "detail-req-"+suffix, "detail-draft-"+suffix, "detail-next-"+suffix
		for _, id := range []string{shared, confirmedOnly, successor} {
			_, version, err := st.CreateRequirement(ctx, core.Requirement{ID: id, Title: "Requirement " + id}, requirementVersion("# "+id))
			requireOK(t, err)
			_, _, err = st.ConfirmRequirementVersion(ctx, id, version.Version)
			requireOK(t, err)
		}
		_, _, err := st.CreateRequirement(ctx, core.Requirement{ID: unconfirmed, Title: "Draft " + unconfirmed}, requirementVersion("# draft"))
		requireOK(t, err)
		for _, id := range []string{shared, successor} {
			design, version, designErr := st.CreateSystemDesign(ctx, core.SystemDesign{ID: id, Title: "Design " + id, Category: "Component design"}, core.SystemDesignVersion{Content: designContent(id), Origin: core.SystemDesignOriginOperator})
			requireOK(t, designErr)
			_, _, designErr = st.ConfirmSystemDesignVersion(ctx, design.ID, version.Version)
			requireOK(t, designErr)
		}
		requireOK(t, st.ArchiveRequirement(ctx, confirmedOnly, "operator", []string{successor}))
		requireOK(t, st.ArchiveSystemDesign(ctx, shared, "operator", []string{successor}))

		ids := []string{shared, confirmedOnly, unconfirmed, successor, "detail-missing-" + suffix, shared}
		metadata, err := st.ListDocumentMetadata(ctx, ids)
		requireOK(t, err)
		want := store.NewDocumentMetadataSet()
		for _, id := range ids {
			if requirement, getErr := st.GetRequirement(ctx, id); getErr == nil {
				want.Add(store.DocumentMetadata{ID: id, Tier: store.DocumentHeadRequirement, Title: requirement.Title, CurrentVersion: requirement.CurrentVersion, Archived: requirement.Archived, SupersededBy: requirement.SupersededBy})
			}
			if design, getErr := st.GetSystemDesign(ctx, id); getErr == nil {
				want.Add(store.DocumentMetadata{ID: id, Tier: store.DocumentHeadSystemDesign, Title: design.Title, CurrentVersion: design.CurrentVersion, Archived: design.Archived, SupersededBy: design.SupersededBy})
			}
		}
		if len(want.Requirements) != 4 || len(want.Designs) != 2 || !reflect.DeepEqual(metadata, want) {
			t.Fatalf("metadata = %+v, want %+v", metadata, want)
		}
		if got := metadata.Requirements[unconfirmed]; got.CurrentVersion != 0 || got.SupersededBy == nil {
			t.Fatalf("unconfirmed requirement = %+v", got)
		}
		if got := metadata.Designs[shared]; !got.Archived || !reflect.DeepEqual(got.SupersededBy, []string{successor}) || metadata.Requirements[shared].Archived {
			t.Fatalf("shared ID tiers = %+v / %+v", metadata.Requirements[shared], got)
		}
		for label, selection := range map[string]struct {
			ctxWorkspace bool
			ids          []string
		}{"empty": {true, nil}, "foreign workspace": {false, ids}} {
			readCtx := ctx
			if !selection.ctxWorkspace {
				readCtx = foreign
			}
			got, readErr := st.ListDocumentMetadata(readCtx, selection.ids)
			if readErr != nil || got.Requirements == nil || got.Designs == nil || len(got.Requirements)+len(got.Designs) != 0 {
				t.Fatalf("%s metadata = %+v, %v", label, got, readErr)
			}
		}
	})
}

// runTriageIntakeRetryKey proves on every backend that one retry key makes one
// task in each workspace, and that a retry finds only the task of its own
// workspace (req-intake-and-triage REQ-2; DEC-261).
func runTriageIntakeRetryKey(t *testing.T, factory Factory) {
	t.Run("IntakeRetryKeyByWorkspace", func(t *testing.T) {
		x := factory.fresh(t, nil)
		st, ctx := x.Backend, x.Context
		other := x.Workspace + "-intake-retry"
		otherCtx := store.WithWorkspace(ctx, other)
		_, err := st.CreateWorkspace(otherCtx, other, "Intake retry", &config.Config{Workspace: other, Repos: x.Config.Repos})
		requireOK(t, err)
		key := "Intake-Retry-" + core.NewTaskID()
		file := func(ctx context.Context, workspace string) core.Task {
			t.Helper()
			id := core.NewTaskID()
			requireOK(t, st.CreateTask(ctx, core.Task{ID: id, Workspace: workspace, Repo: "conveyor", Title: "Filed in " + workspace, Body: "Body of " + workspace, BaseBranch: "main", Branch: "conveyor/task-" + id,
				State: core.TaskQueued, NextStage: core.StageTriage, IntakeKey: key, CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}))
			task, err := st.GetTask(ctx, id)
			requireOK(t, err)
			if task.ID != id || task.Workspace != workspace || task.Body != "Body of "+workspace || task.IntakeKey != key {
				t.Fatalf("stored task = %+v, want %s in %s under the key", task, id, workspace)
			}
			return task
		}
		requireFound := func(ctx context.Context, want core.Task) {
			t.Helper()
			got, found, err := st.GetTaskByIntakeKey(ctx, key)
			if err != nil || !found || !reflect.DeepEqual(got, want) {
				t.Fatalf("retry in %s = %+v, %t, %v; want its own task %+v", want.Workspace, got, found, err, want)
			}
		}
		first := file(ctx, x.Workspace)
		if got, found, err := st.GetTaskByIntakeKey(otherCtx, key); err != nil || found {
			t.Fatalf("retry in %s before it holds the key = %+v, %t, %v; want no task", other, got, found, err)
		}
		requireFound(ctx, first)
		second := file(otherCtx, other)
		if first.ID == second.ID {
			t.Fatalf("both workspaces hold task %s", first.ID)
		}
		requireFound(ctx, first)
		requireFound(otherCtx, second)
	})
}

// ProposeCitedDecision proposes one decision, replacing supersedes when it is
// set, and returns its minted ID.
func ProposeCitedDecision(t *testing.T, st store.Store, ctx context.Context, supersedes string) string {
	t.Helper()
	human := store.WithActor(ctx, store.Actor{ID: "operator", Role: core.ActorHuman})
	decision, err := st.ProposeDecision(human, core.Decision{Statement: "Cited decision fixture.", Context: "Fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator, Supersedes: supersedes})
	requireOK(t, err)
	return decision.ID
}

// ConfirmCitedDecision proposes one decision and confirms it.
func ConfirmCitedDecision(t *testing.T, st store.Store, ctx context.Context, supersedes string) string {
	t.Helper()
	id := ProposeCitedDecision(t, st, ctx, supersedes)
	_, err := st.ConfirmDecision(store.WithActor(ctx, store.Actor{ID: "operator", Role: core.ActorHuman}), id)
	requireOK(t, err)
	return id
}

// runCitedDecisions proves the cited-decision read on every backend: each
// requested decision with its replacements up to the shared limit and its own
// proposals, equal to the same backend's single reads, and nothing else
// (DEC-199).
func runCitedDecisions(t *testing.T, st store.Store, ctx, foreign context.Context) {
	human := store.WithActor(ctx, store.Actor{ID: "operator", Role: core.ActorHuman})
	resolve := func(t *testing.T, ids ...string) nextaction.CitedAuthority {
		t.Helper()
		decisions, err := st.ListCitedDecisions(ctx, ids)
		requireOK(t, err)
		citations := make([]core.WorkOrderAuthorityConflictCitation, len(ids))
		for i, id := range ids {
			citations[i].DocumentID = id
		}
		return nextaction.ResolveCitedAuthority(citations, nextaction.CitedAuthorityFacts{Decisions: decisions})
	}

	t.Run("RootsReplacementsAndProposals", func(t *testing.T) {
		alone := ConfirmCitedDecision(t, st, ctx, "")
		root := ConfirmCitedDecision(t, st, ctx, "")
		sibling, dismissed := ProposeCitedDecision(t, st, ctx, root), ProposeCitedDecision(t, st, ctx, root)
		_, err := st.DismissDecision(human, dismissed)
		requireOK(t, err)
		second := ConfirmCitedDecision(t, st, ctx, root)
		third := ConfirmCitedDecision(t, st, ctx, second)
		uncited := ProposeCitedDecision(t, st, ctx, third)
		selected := []string{alone, root, second, third, sibling}
		// A repeated ID and a missing one change nothing.
		got, err := st.ListCitedDecisions(ctx, []string{alone, root, "DEC-999999", root})
		requireOK(t, err)
		want := map[string]core.Decision{}
		for _, id := range selected {
			decision, getErr := st.GetDecision(ctx, id)
			requireOK(t, getErr)
			want[id] = store.CitedDecisionFields(decision)
		}
		if len(got) != len(want) {
			t.Fatalf("selected %d decisions %+v, want %v without %s and %s", len(got), got, selected, dismissed, uncited)
		}
		for id, decision := range want {
			read := got[id]
			if !read.CreatedAt.Equal(decision.CreatedAt) {
				t.Fatalf("%s created at %s, want %s", id, read.CreatedAt, decision.CreatedAt)
			}
			read.CreatedAt = decision.CreatedAt
			if !reflect.DeepEqual(read, decision) {
				t.Fatalf("%s = %+v, want %+v", id, read, decision)
			}
		}
		answer := resolve(t, alone, root)
		if answer.Citations[0].Successor != "" || answer.Citations[1].Successor != third || !answer.Blocked || len(answer.Pending) != 1 || answer.Pending[0].ID != sibling {
			t.Fatalf("answer = %+v, want %s by %s held by %s", answer, root, third, sibling)
		}
		// Citing the second decision too shares its rows, once each.
		if shared := resolve(t, second, root); shared.Citations[0].Successor != third || shared.Citations[1].Successor != third {
			t.Fatalf("shared chain = %+v, want both ended by %s", shared, third)
		}
	})

	t.Run("ReplacementLimit", func(t *testing.T) {
		neighbor := ConfirmCitedDecision(t, st, ctx, "")
		answer := ConfirmCitedDecision(t, st, ctx, neighbor)
		first := ConfirmCitedDecision(t, st, ctx, "")
		next, last := "", first
		for replaced := 0; replaced <= nextaction.MaxDecisionReplacements; replaced++ {
			last = ConfirmCitedDecision(t, st, ctx, last)
			if replaced == 0 {
				next = last
			}
		}
		// The chain now holds one replacement more than the limit from first,
		// and exactly the limit from the decision after it.
		direction := fmt.Sprintf("Continue under the newly confirmed authority: %s by %s, %s by %s.", next, last, neighbor, answer)
		if got := resolve(t, next, neighbor); !got.Answered || got.Direction != direction {
			t.Fatalf("%d replacements = %+v, want %q", nextaction.MaxDecisionReplacements, got, direction)
		}
		got := resolve(t, first, neighbor)
		if got.Answered || got.Direction != "" || got.Citations[0].Successor != "" || got.Citations[1].Successor != answer {
			t.Fatalf("%d replacements = %+v, want no answer beside %s", nextaction.MaxDecisionReplacements+1, got, answer)
		}
	})

	t.Run("NoPartialResult", func(t *testing.T) {
		cited := ConfirmCitedDecision(t, st, ctx, "")
		read, err := st.ListCitedDecisions(ctx, []string{cited})
		if err != nil || len(read) != 1 {
			t.Fatalf("live read = %+v, %v", read, err)
		}
		done, cancel := context.WithCancel(ctx)
		cancel()
		if got, err := st.ListCitedDecisions(done, []string{cited}); err == nil || got != nil {
			t.Fatalf("read with a done context = %+v, %v; want no result and an error", got, err)
		}
		for label, read := range map[string]func() (map[string]core.Decision, error){
			"empty":             func() (map[string]core.Decision, error) { return st.ListCitedDecisions(ctx, nil) },
			"foreign workspace": func() (map[string]core.Decision, error) { return st.ListCitedDecisions(foreign, []string{cited}) },
		} {
			if got, err := read(); err != nil || got == nil || len(got) != 0 {
				t.Fatalf("%s selection = %+v, %v; want an empty result", label, got, err)
			}
		}
	})
}

// TaskDetailReadsSeed names one task whose detail selection the durable
// observers read: its orders and one confirmed requirement and System Design.
type TaskDetailReadsSeed struct {
	TaskID      string
	OrderIDs    []string
	DocumentIDs []string
}

// SeedTaskDetailReads creates the observed task and documents in the
// context's workspace, which must already be configured with a "conveyor"
// repository.
func SeedTaskDetailReads(t *testing.T, st store.Store, ctx context.Context, prefix string) TaskDetailReadsSeed {
	t.Helper()
	workspace, _ := store.WorkspaceFromContext(ctx)
	now := time.Now().UTC().Truncate(time.Microsecond)
	task := core.Task{ID: prefix + "-task", Workspace: workspace, Repo: "conveyor", Title: prefix, BaseBranch: "main", Branch: "conveyor/task-" + prefix, State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: now}
	requireOK(t, st.CreateTask(ctx, task))
	seed := TaskDetailReadsSeed{TaskID: task.ID}
	for i := 0; i < 2; i++ {
		id := fmt.Sprintf("%s-implement-%d", task.ID, i+1)
		requireOK(t, st.CreateJob(ctx, core.Job{ID: id, TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}))
		requireOK(t, CreateWorkOrder(ctx, st, core.WorkOrder{ID: id, TaskID: task.ID, JobID: id, Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now.Add(time.Duration(i) * time.Second)}))
		seed.OrderIDs = append(seed.OrderIDs, id)
	}
	human := store.WithActor(ctx, store.Actor{ID: "operator", Role: core.ActorHuman})
	requirementID, designID := prefix+"-requirement", prefix+"-design"
	_, version, err := st.CreateRequirement(human, core.Requirement{ID: requirementID, Title: "Detail " + requirementID}, core.RequirementVersion{Content: "# Detail " + requirementID, Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Keep detail metadata."}}})
	requireOK(t, err)
	_, _, err = st.ConfirmRequirementVersion(human, requirementID, version.Version)
	requireOK(t, err)
	design, designVersion, err := st.CreateSystemDesign(human, core.SystemDesign{ID: designID, Title: "Detail " + designID, Category: "Component design"}, core.SystemDesignVersion{Content: designContent(designID), Origin: core.SystemDesignOriginOperator})
	requireOK(t, err)
	_, _, err = st.ConfirmSystemDesignVersion(human, design.ID, designVersion.Version)
	requireOK(t, err)
	seed.DocumentIDs = []string{requirementID, designID}
	return seed
}

// GrowUnrelatedTaskDetailHistory adds, around a seed, history no selection
// may read: another task's orders, new unconfirmed versions of the
// selected documents, other documents, and artifact blobs, every body
// carrying sentinel and growing with size.
func GrowUnrelatedTaskDetailHistory(t *testing.T, st store.Store, ctx context.Context, seed TaskDetailReadsSeed, sentinel string, size int) {
	t.Helper()
	workspace, _ := store.WorkspaceFromContext(ctx)
	body := strings.Repeat(sentinel+" ", 64*size)
	now := time.Now().UTC().Truncate(time.Microsecond)
	other := core.Task{ID: fmt.Sprintf("%s-unrelated-%d", seed.TaskID, size), Workspace: workspace, Repo: "conveyor", Title: "unrelated", BaseBranch: "main", Branch: fmt.Sprintf("conveyor/task-%s-unrelated-%d", seed.TaskID, size), State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: now}
	requireOK(t, st.CreateTask(ctx, other))
	for i := 0; i < size; i++ {
		id := fmt.Sprintf("%s-implement-%d", other.ID, i+1)
		requireOK(t, st.CreateJob(ctx, core.Job{ID: id, TaskID: other.ID, Stage: core.StageImplement, State: core.JobPending}))
		requireOK(t, CreateWorkOrder(ctx, st, core.WorkOrder{ID: id, TaskID: other.ID, JobID: id, Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now.Add(time.Duration(i) * time.Second)}))
	}
	human := store.WithActor(ctx, store.Actor{ID: "operator", Role: core.ActorHuman})
	for i := 0; i < size; i++ {
		_, err := st.ProposeRequirementVersion(human, core.RequirementVersion{RequirementID: seed.DocumentIDs[0], Content: "# Detail " + seed.DocumentIDs[0] + "\n\n" + body, Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Unrelated " + body[:64]}}})
		requireOK(t, err)
		_, err = st.ProposeSystemDesignVersion(human, core.SystemDesignVersion{DocumentID: seed.DocumentIDs[1], Content: designContent(body), Origin: core.SystemDesignOriginOperator})
		requireOK(t, err)
		id := fmt.Sprintf("%s-unrelated-%d-%d", seed.DocumentIDs[1], size, i)
		_, _, err = st.CreateSystemDesign(human, core.SystemDesign{ID: id, Title: "Unrelated " + id, Category: "Component design"}, core.SystemDesignVersion{Content: designContent(body), Origin: core.SystemDesignOriginOperator})
		requireOK(t, err)
		_, err = st.CreateArtifact(ctx, core.Artifact{Workspace: workspace, Name: fmt.Sprintf("unrelated-%d-%d.txt", size, i), ContentType: "text/plain", Role: core.ArtifactRoleTaskContext, TaskID: other.ID, CreatedAt: now}, []byte(fmt.Sprintf("%d %d %s", size, i, body)))
		requireOK(t, err)
	}
}

// ReadTaskDetailSelections reads the seed's document selection and returns it
// as one canonical JSON document.
func ReadTaskDetailSelections(t *testing.T, st store.Store, ctx context.Context, seed TaskDetailReadsSeed) string {
	t.Helper()
	metadata, err := st.ListDocumentMetadata(ctx, seed.DocumentIDs)
	requireOK(t, err)
	if len(metadata.Requirements)+len(metadata.Designs) != len(seed.DocumentIDs) {
		t.Fatalf("seed selection: metadata=%+v", metadata)
	}
	out, err := json.Marshal(struct {
		Metadata store.DocumentMetadataSet
	}{metadata})
	requireOK(t, err)
	return string(out)
}

// GrowSelectedTaskDetail adds n confirmed requirements to the requested
// metadata, so the selection returns n more metadata rows.
func GrowSelectedTaskDetail(t *testing.T, st store.Store, ctx context.Context, seed *TaskDetailReadsSeed, n int) {
	t.Helper()
	human := store.WithActor(ctx, store.Actor{ID: "operator", Role: core.ActorHuman})
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("%s-grown-%d", seed.DocumentIDs[0], len(seed.DocumentIDs))
		_, version, err := st.CreateRequirement(human, core.Requirement{ID: id, Title: "Detail " + id}, core.RequirementVersion{Content: "# Detail " + id, Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Keep grown metadata."}}})
		requireOK(t, err)
		_, _, err = st.ConfirmRequirementVersion(human, id, version.Version)
		requireOK(t, err)
		seed.DocumentIDs = append(seed.DocumentIDs, id)
	}
}
