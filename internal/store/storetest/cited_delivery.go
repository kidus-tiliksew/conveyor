package storetest

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// runCitedDelivery covers what a claim saves for its session and the reads
// that serve a renewal, an acknowledgement, and a refresh without document
// text.
func runCitedDelivery(t *testing.T, x Fixture) {
	t.Run("task", func(t *testing.T) { runDeliveryTaskRead(t, x) })
	t.Run("live", func(t *testing.T) { runLiveDeliveryMetadata(t, x) })
	t.Run("authority", func(t *testing.T) { runDeliveryAuthority(t, x) })
	t.Run("absent", func(t *testing.T) { runAbsentClaimDelivery(t, x) })
}

// citedDeliveryTask creates one ordinary task whose body holds a sentinel that
// no delivery read may return.
func citedDeliveryTask(t *testing.T, x Fixture, stage core.Stage, change func(*core.Task)) core.Task {
	t.Helper()
	id := fixtureTaskID()
	task := core.Task{ID: id, Workspace: x.Workspace, Repo: "conveyor", Title: id, Body: "TASK-BODY-SENTINEL", BaseBranch: "main", Branch: "conveyor/task-" + id, State: core.TaskRunning, NextStage: stage, CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}
	if change != nil {
		change(&task)
	}
	requireOK(t, x.Backend.CreateTask(x.Context, task))
	return task
}

func runDeliveryTaskRead(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	parent := citedDeliveryTask(t, x, core.StageImplement, nil)
	first := citedDeliveryTask(t, x, core.StageImplement, nil)
	second := citedDeliveryTask(t, x, core.StageImplement, nil)
	child := citedDeliveryTask(t, x, core.StageImplement, func(task *core.Task) {
		task.ParentTaskID, task.OriginSpecVersion, task.OriginSubID = parent.ID, 1, "child-1"
	})
	for i, dependency := range []string{second.ID, first.ID} {
		_, err := st.AddTaskDependency(ctx, store.DependencyAdditionRequest{TaskID: child.ID, DependsOnTaskID: dependency, RequestID: child.ID + "-dependency-" + string(rune('a'+i)), Reason: "fixture"})
		requireOK(t, err)
	}
	full, err := st.GetTask(ctx, child.ID)
	requireOK(t, err)
	if full.Body != "TASK-BODY-SENTINEL" || len(full.Dependencies) != 2 {
		t.Fatalf("full task holds body %q and %d dependencies", full.Body, len(full.Dependencies))
	}
	want := core.Task{ID: full.ID, Workspace: full.Workspace, Repo: full.Repo, ParentTaskID: parent.ID, OriginSpecVersion: 1, OriginSubID: "child-1"}
	for _, dependency := range full.Dependencies {
		want.Dependencies = append(want.Dependencies, core.TaskRelation{ID: dependency.ID})
	}
	got, err := st.GetDeliveryTask(ctx, child.ID)
	requireOK(t, err)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("delivery task = %+v, want %+v", got, want)
	}
	foreign := store.WithWorkspace(ctx, x.Workspace+"-foreign")
	for _, missing := range []struct {
		ctx context.Context
		id  string
	}{{ctx, "missing-" + child.ID}, {foreign, child.ID}} {
		if _, err := st.GetDeliveryTask(missing.ctx, missing.id); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("delivery task %s = %v, want not found", missing.id, err)
		}
	}
}

// citedDesign confirms a design with the given governed repository and content.
func citedDesign(t *testing.T, x Fixture, name, repository, content string) string {
	t.Helper()
	id := "component-cited-" + name + "-" + strings.ToLower(fixtureTaskID())
	document, version, err := x.Backend.CreateSystemDesign(x.Context, core.SystemDesign{ID: id, Title: "Cited " + name, Category: "Component design"},
		core.SystemDesignVersion{Content: citedDesignContent(repository, content), Origin: core.SystemDesignOriginOperator})
	requireOK(t, err)
	_, _, err = x.Backend.ConfirmSystemDesignVersion(x.Context, document.ID, version.Version, 0)
	requireOK(t, err)
	return id
}

func citedDesignContent(repository, content string) string {
	return "# Cited\n\n" + content + "\n\n```conveyor:governs\n- repo: " + repository + "\n  paths:\n    - cited/**\n```\n"
}

// citedDesignRevision confirms the next version of a design.
func citedDesignRevision(t *testing.T, x Fixture, id string, version int, repository, content string) {
	t.Helper()
	_, err := x.Backend.ProposeSystemDesignVersion(x.Context, core.SystemDesignVersion{DocumentID: id, Content: citedDesignContent(repository, content), Origin: core.SystemDesignOriginOperator})
	requireOK(t, err)
	_, _, err = x.Backend.ConfirmSystemDesignVersion(x.Context, id, version, version-1)
	requireOK(t, err)
}

// citedDecision confirms one decision, or supersedes another with it.
func citedDecision(t *testing.T, x Fixture, statement, supersedes string) string {
	t.Helper()
	decision, err := x.Backend.ProposeDecision(x.Context, core.Decision{Statement: statement, Context: "Fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator, Supersedes: supersedes})
	requireOK(t, err)
	_, err = x.Backend.ConfirmDecision(x.Context, decision.ID)
	requireOK(t, err)
	return decision.ID
}

// requireLiveMetadata compares the thin live read with the full resolution
// after the parts that a delivery never shows are removed.
func requireLiveMetadata(t *testing.T, x Fixture, taskID, repository string) store.DeliveryDesigns {
	t.Helper()
	st, ctx := x.Backend, x.Context
	full, err := store.GovernanceForTask(ctx, st, taskID, repository)
	requireOK(t, err)
	events, err := st.ListTaskContextEvents(ctx, taskID)
	requireOK(t, err)
	_, attached := store.ActiveTaskContextReferences(events)
	got, err := st.GetLiveDeliveryMetadata(ctx, repository, attached)
	requireOK(t, err)
	confirmed := 0
	for _, decision := range full.Decisions {
		if decision.Status == core.DecisionConfirmed {
			confirmed++
		}
	}
	if got.ConfirmedDecisions != confirmed || got.HasDecisions != (len(full.Decisions) > 0) {
		t.Fatalf("live metadata counts %d confirmed (any=%t), want %d of %d", got.ConfirmedDecisions, got.HasDecisions, confirmed, len(full.Decisions))
	}
	want := core.GovernanceReferencePin(full).Designs
	requireSameJSON(t, "live designs", got.Designs, want)
	for _, design := range got.Designs {
		if design.Content != "" || design.Governs != nil || design.Category != "" {
			t.Fatalf("live metadata carries more than references: %+v", design)
		}
	}
	return got
}

func runLiveDeliveryMetadata(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	empty := citedDeliveryTask(t, x, core.StageImplement, nil)
	head := citedDesign(t, x, "head", "conveyor", "CONTENT-SENTINEL")
	older := citedDesign(t, x, "older", "conveyor", "CONTENT-SENTINEL")
	elsewhere := citedDesign(t, x, "elsewhere", "app", "CONTENT-SENTINEL")
	archived := citedDesign(t, x, "archived", "conveyor", "CONTENT-SENTINEL")
	retired := citedDecision(t, x, "Fixture rule that a successor retires.", "")
	citedDecision(t, x, "Fixture rule in force.", retired)
	task := citedDeliveryTask(t, x, core.StageImplement, nil)
	_, err := st.UpdateTaskContext(ctx, task.ID, store.TaskContextChange{Add: store.TaskContextInput{DesignIDs: []string{older, elsewhere, archived}}})
	requireOK(t, err)
	citedDesignRevision(t, x, older, 2, "conveyor", "CONTENT-SENTINEL two")
	requireOK(t, st.ArchiveSystemDesign(ctx, archived, "operator", []string{head}))

	got := requireLiveMetadata(t, x, task.ID, "conveyor")
	byID := map[string]core.GovernanceDesignContext{}
	for _, design := range got.Designs {
		byID[design.ID] = design
	}
	if design := byID[older]; design.Version != 1 || !design.PinnedAtAttachment {
		t.Fatalf("attached design with a newer head = %+v, want v1 marked as pinned", design)
	}
	if design := byID[archived]; !design.Archived || !reflect.DeepEqual(design.SupersededBy, []string{head}) {
		t.Fatalf("archived attached design = %+v, want its successor", design)
	}
	if byID[elsewhere].Version != 1 || byID[head].Version != 1 {
		t.Fatalf("live designs = %+v, want the attachment of another repository and the repository's head", got.Designs)
	}
	if got.ConfirmedDecisions < 1 || !got.HasDecisions {
		t.Fatalf("live counts = %+v", got)
	}
	// Without the attachments only the repository's current designs stay.
	bare := requireLiveMetadata(t, x, empty.ID, "conveyor")
	for _, design := range bare.Designs {
		if design.ID == elsewhere || design.ID == archived || (design.ID == older && design.Version != 2) {
			t.Fatalf("live designs without attachments = %+v", bare.Designs)
		}
	}
	if _, err := st.GetLiveDeliveryMetadata(ctx, "conveyor", map[string]int{older: 99}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing attached version = %v, want not found", err)
	}
	foreign, err := st.GetLiveDeliveryMetadata(store.WithWorkspace(ctx, x.Workspace+"-foreign"), "conveyor", map[string]int{older: 1})
	requireOK(t, err)
	if len(foreign.Designs) != 0 || foreign.ConfirmedDecisions != 0 || foreign.HasDecisions {
		t.Fatalf("foreign live metadata = %+v, want none", foreign)
	}
}

func runDeliveryAuthority(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	designs, requirement := governanceReferenceCorpus(t, x)
	suffix := core.NewTaskID()
	fixtures := []governanceReferenceTask{
		newGovernanceReferenceTask(t, x, core.StageVerify, designs, requirement, "authority-verify-"+suffix),
		newGovernanceReferenceTask(t, x, core.StageReview, designs, requirement, "authority-review-"+suffix),
	}
	for _, fixture := range fixtures {
		full, err := st.GetWorkOrder(ctx, fixture.pinned.ID)
		requireOK(t, err)
		got, err := st.GetDeliveryAuthority(ctx, fixture.pinned.ID)
		requireOK(t, err)
		if got.Governance == nil || got.Requirements == nil || len(got.Governance.Designs) == 0 || len(got.Requirements) == 0 {
			t.Fatalf("%s authority = %+v, want both pins", full.Stage, got)
		}
		for _, design := range got.Governance.Designs {
			if design.Content != "" || design.Governs != nil || design.Title == "" {
				t.Fatalf("%s authority design = %+v", full.Stage, design)
			}
		}
		for i, requirement := range got.Requirements {
			if requirement.Statements != nil || requirement.ID != full.ServedRequirementSnapshot[i].ID || requirement.Archived != full.ServedRequirementSnapshot[i].Archived {
				t.Fatalf("%s authority requirement = %+v", full.Stage, requirement)
			}
		}
		// The context comparison must see the same authority either way.
		base := core.ContextSnapshot{Schema: 1, Workspace: x.Workspace, TaskID: full.TaskID}
		requireSameJSON(t, string(full.Stage)+" authority references",
			core.WithContextAuthority(base, "pinned", got.Requirements, got.Governance),
			core.WithContextAuthority(base, "pinned", full.ServedRequirementSnapshot, full.GovernanceSnapshot))
		unpinned, err := st.GetDeliveryAuthority(ctx, fixture.unpinned.ID)
		requireOK(t, err)
		if unpinned.Governance != nil || unpinned.Requirements != nil {
			t.Fatalf("%s unpinned authority = %+v, want nil pins", full.Stage, unpinned)
		}
		for _, missing := range []struct {
			ctx context.Context
			id  string
		}{{ctx, "missing-" + suffix}, {store.WithWorkspace(ctx, x.Workspace+"-foreign"), fixture.pinned.ID}} {
			if _, err := st.GetDeliveryAuthority(missing.ctx, missing.id); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("%s authority of %s = %v, want not found", full.Stage, missing.id, err)
			}
		}
	}
	// An empty pin differs from no pin.
	order := newAggregateOrder(t, x, core.StageVerify)
	_, err := ClaimWorkOrder(ctx, st, order.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("cited"), SessionID: "empty-" + suffix, ClientToken: "empty-" + suffix, Lease: time.Hour, ExecutionTimeout: time.Hour, Requirements: []core.ServedRequirementContext{}, Governance: &core.GovernanceSnapshot{}})
	requireOK(t, err)
	got, err := st.GetDeliveryAuthority(ctx, order.ID)
	requireOK(t, err)
	if got.Requirements == nil || len(got.Requirements) != 0 || got.Governance == nil || len(got.Governance.Designs) != 0 {
		t.Fatalf("empty pin authority = %+v, want empty pins that are not nil", got)
	}
}

// runAbsentClaimDelivery claims without delivery inputs, as a server before
// the saved lists did. The read must report that nothing was saved.
func runAbsentClaimDelivery(t *testing.T, x Fixture) {
	order := newAggregateOrder(t, x, core.StageImplement)
	session := "absent-" + core.NewTaskID()
	claimed, err := ClaimWorkOrder(x.Context, x.Backend, order.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("cited"), SessionID: session, ClientToken: session, Lease: time.Hour, ExecutionTimeout: time.Hour})
	requireOK(t, err)
	if claimed.PreparedDelivery != nil {
		t.Fatalf("a claim without inputs prepared %+v", claimed.PreparedDelivery)
	}
	if record, found, err := x.Backend.GetClaimDelivery(x.Context, claimed.ID, claimed.AttemptID); err != nil || found || !reflect.DeepEqual(record, core.ClaimDelivery{}) {
		t.Fatalf("absent record = %+v, %t, %v", record, found, err)
	}
}

// sortedIDs copies and sorts IDs, for a set whose order is not a contract.
func sortedIDs(ids []string) []string {
	sorted := append([]string{}, ids...)
	sort.Strings(sorted)
	return sorted
}
