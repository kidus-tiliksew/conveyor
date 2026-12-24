package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// runCitedDelivery covers what a claim saves for its session and the reads
// that serve a renewal, an acknowledgement, and a refresh without document
// text.
func runCitedDelivery(t *testing.T, x Fixture) {
	t.Run("task", func(t *testing.T) { runDeliveryTaskRead(t, x) })
	t.Run("live", func(t *testing.T) { runLiveDeliveryMetadata(t, x) })
	t.Run("authority", func(t *testing.T) { runDeliveryAuthority(t, x) })
	t.Run("absent", func(t *testing.T) { runAbsentClaimDelivery(t, x) })
	t.Run("winner", func(t *testing.T) { runClaimDeliveryWinner(t, x) })
	t.Run("rollback", func(t *testing.T) { runClaimDeliveryRollback(t, x) })
	t.Run("workspace", func(t *testing.T) { runDeliveryWorkspace(t, x) })
}

// runDeliveryWorkspace reads one claimed order's delivery facts with its own
// workspace, with another one, and with none. Only the first may return
// anything. A missing workspace can be an error or an empty answer, because
// the backends differ there.
func runDeliveryWorkspace(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	design := citedDesign(t, x, "workspace", "conveyor", "The text cites nothing.")
	citedDecision(t, x, "Fixture rule of one workspace.", "")
	order := newAggregateOrder(t, x, core.StageVerify)
	session := "workspace-" + core.NewTaskID()
	governance := &core.GovernanceSnapshot{Designs: []core.GovernanceDesignContext{{ID: design, Title: "Pinned", Version: 1}}, Decisions: citedDecisions()}
	claimed, err := ClaimWorkOrder(ctx, st, order.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("cited"), SessionID: session, ClientToken: session, Lease: time.Hour, ExecutionTimeout: time.Hour,
		Requirements: []core.ServedRequirementContext{}, Governance: governance, Delivery: &core.ClaimDeliveryInputs{Body: "The task follows DEC-3.", Repository: "conveyor"}})
	requireOK(t, err)
	for _, tc := range []struct {
		name string
		ctx  context.Context
		want bool
	}{
		{"bound", ctx, true},
		{"foreign", store.WithWorkspace(ctx, x.Workspace+"-foreign"), false},
		{"missing", store.WithActor(context.Background(), store.SystemActor()), false},
	} {
		check := func(read string, got bool, err error) {
			t.Helper()
			empty := err == nil || errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrWorkspaceRequired)
			if got != tc.want || !empty || (tc.want && err != nil) {
				t.Fatalf("%s with a %s workspace returned data=%t, %v; want data=%t", read, tc.name, got, err, tc.want)
			}
		}
		record, found, err := st.GetClaimDelivery(tc.ctx, claimed.ID, claimed.AttemptID)
		check("GetClaimDelivery", found || !reflect.DeepEqual(record, core.ClaimDelivery{}), err)
		task, err := st.GetDeliveryTask(tc.ctx, claimed.TaskID)
		check("GetDeliveryTask", !reflect.DeepEqual(task, core.Task{}), err)
		authority, err := st.GetDeliveryAuthority(tc.ctx, claimed.ID)
		check("GetDeliveryAuthority", authority.Governance != nil || authority.Requirements != nil, err)
		live, err := st.GetLiveDeliveryMetadata(tc.ctx, "conveyor", nil)
		check("GetLiveDeliveryMetadata", len(live.Designs) > 0 || live.ConfirmedDecisions > 0 || live.HasDecisions, err)
	}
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

// citedDecisions is an authority with one decision for each design version of
// the winner cases, one for the task body, one superseded, and one that
// nothing cites.
func citedDecisions() []core.Decision {
	return []core.Decision{
		{ID: "DEC-1", Status: core.DecisionConfirmed, Statement: "Version one cites this rule."},
		{ID: "DEC-2", Status: core.DecisionConfirmed, Statement: "Version two cites this rule."},
		{ID: "DEC-3", Status: core.DecisionConfirmed, Statement: "The task body cites this rule."},
		{ID: "DEC-4", Status: core.DecisionConfirmed, Statement: "Nothing cites this rule."},
		{ID: "DEC-5", Status: core.DecisionSuperseded, SupersededBy: "DEC-3", Statement: "The plan cites this old rule."},
	}
}

// requireClaimDelivery compares the prepared answer of a claim and the stored
// record with the wanted selection.
func requireClaimDelivery(t *testing.T, x Fixture, label string, claimed core.WorkOrder, want core.ClaimDelivery) {
	t.Helper()
	if claimed.PreparedDelivery == nil || !reflect.DeepEqual(claimed.PreparedDelivery.ClaimDelivery, want) {
		t.Fatalf("%s prepared %+v, want %+v", label, claimed.PreparedDelivery, want)
	}
	stored, found, err := x.Backend.GetClaimDelivery(x.Context, claimed.ID, claimed.AttemptID)
	requireOK(t, err)
	if !found || !reflect.DeepEqual(stored, want) {
		t.Fatalf("%s stored %+v (found=%t), want %+v", label, stored, found, want)
	}
	if _, found, err := x.Backend.GetClaimDelivery(store.WithWorkspace(x.Context, x.Workspace+"-foreign"), claimed.ID, claimed.AttemptID); err != nil || found {
		t.Fatalf("%s record read from another workspace: found=%t err=%v", label, found, err)
	}
}

// runClaimDeliveryWinner proves that the selection reads the pin that the
// claim keeps. Each caller also sends a newer candidate that cites another
// decision, which must not appear.
func runClaimDeliveryWinner(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	empty := core.ClaimDelivery{SelectedIDs: []string{}, DiffDesignIDs: []string{}}
	inputs := func(designID string) *core.ClaimDeliveryInputs {
		return &core.ClaimDeliveryInputs{Body: "The task follows DEC-3.", Plan: "The plan replaces DEC-5.", Repository: "conveyor", Provenance: core.GovernanceDesignProvenance{Attached: []string{designID}}}
	}
	selected := func(ids ...string) core.ClaimDelivery {
		return core.ClaimDelivery{SelectedIDs: ids, DiffDesignIDs: []string{}}
	}
	withDecisions := func(snapshot *core.GovernanceSnapshot) *core.GovernanceSnapshot {
		copied := *snapshot
		copied.Decisions = citedDecisions()
		return &copied
	}
	version := func(id string, number int, content string) *core.GovernanceSnapshot {
		return &core.GovernanceSnapshot{Designs: []core.GovernanceDesignContext{{ID: id, Title: "Winner", Version: number, Content: content}}, Decisions: citedDecisions()}
	}
	claim := func(session string, governance *core.GovernanceSnapshot, delivery *core.ClaimDeliveryInputs) core.WorkOrderClaim {
		return core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("cited"), SessionID: session, ClientToken: session + "-token", Lease: time.Hour, ExecutionTimeout: time.Hour, Requirements: []core.ServedRequirementContext{}, Governance: governance, Delivery: delivery}
	}

	t.Run("sealed seat", func(t *testing.T) {
		sealed, designID := createReviewPinDesign(t, x, reviewPinDesignContent("The sealed text cites DEC-1."))
		v := newVerificationFixtureBound(t, x, []core.VerificationRevision{{Repository: "conveyor", RemoteIdentity: "https://example.test/conveyor", SHA: strings.Repeat("a", 40)}}, nil, 1, "", "", withDecisions(sealed), true)
		coverage := store.VerificationCoverage{ObligationIDs: []string{}, Justification: "The empty fixture has no executable check.", Sources: []store.VerificationCoverageSource{
			{Source: store.VerificationCoverageReference{DocumentID: "req-fixture", Version: 1, SectionID: "AC-1.1"}, Disposition: "not_applicable", Explanation: "No executable check applies to this fixture.", Subjects: []core.VerificationSubject{}},
			{Source: store.VerificationCoverageReference{DocumentID: designID, Version: 1, SectionID: reviewPinDesignSection}, Disposition: "not_applicable", Explanation: "No executable check applies to this design section.", Subjects: []core.VerificationSubject{}},
		}}
		v.apply(t, store.VerificationCommand{Kind: store.VerificationSeal, Submission: &store.VerificationSubmission{Outcome: "succeeded", Coverage: coverage}})
		live := withDecisions(confirmReviewPinDesign(t, x, designID, reviewPinDesignContent("The live text cites DEC-2.")))
		verify, err := st.GetWorkOrder(ctx, v.access.WorkOrderID)
		requireOK(t, err)
		job := core.Job{ID: verify.TaskID + "-review-1", TaskID: verify.TaskID, Stage: core.StageReview, State: core.JobPending}
		seat := core.WorkOrder{ID: job.ID, JobID: job.ID, TaskID: job.TaskID, Stage: core.StageReview, State: core.WorkOrderQueued, HeadSHA: verify.HeadSHA, ReviewRound: 1, ReviewSeat: 1, CreatedAt: time.Now().UTC()}
		requireOK(t, CreateReviewRound(ctx, st, seat.TaskID, []core.Job{job}, []core.WorkOrder{seat}))
		claimed, err := ClaimWorkOrder(ctx, st, seat.ID, claim("sealed-"+seat.ID, live, inputs(designID)))
		requireOK(t, err)
		if claimed.GovernanceSnapshot == nil || claimed.GovernanceSnapshot.Designs[0].Version != 1 {
			t.Fatalf("the seat did not take the sealed pin: %+v", claimed.GovernanceSnapshot)
		}
		requireClaimDelivery(t, x, "sealed seat", claimed, selected("DEC-1", "DEC-3", "DEC-5"))
	})
	for _, stage := range []core.Stage{core.StageReview, core.StageVerify} {
		t.Run(string(stage)+" repeated", func(t *testing.T) {
			const designID = "component-cited-winner"
			var order core.WorkOrder
			if stage == core.StageReview {
				task := newAggregateTask(t, x, core.StageReview)
				jobs, orders := reviewRound(task.ID, 1)
				requireOK(t, CreateReviewRound(ctx, st, task.ID, jobs, orders))
				order = orders[0]
			} else {
				order = newAggregateOrder(t, x, core.StageVerify)
			}
			first := claim("first-"+order.ID, version(designID, 1, "DEC-1"), inputs(designID))
			first.Lease = time.Nanosecond
			claimed, err := ClaimWorkOrder(ctx, st, order.ID, first)
			requireOK(t, err)
			firstWant := selected("DEC-1", "DEC-3", "DEC-5")
			requireClaimDelivery(t, x, "first claim", claimed, firstWant)
			tickTask(t, x, order.TaskID, time.Now().UTC().Add(time.Second))
			// The task body no longer cites a decision, so a claim that reused
			// the first list would show it.
			second := inputs(designID)
			second.Body = "The task cites nothing now."
			again, err := ClaimWorkOrder(ctx, st, order.ID, claim("second-"+order.ID, version(designID, 2, "DEC-2"), second))
			requireOK(t, err)
			want := selected("DEC-1", "DEC-5")
			if stage == core.StageVerify {
				want = selected("DEC-2", "DEC-5")
			}
			requireClaimDelivery(t, x, "second claim", again, want)
			// The first attempt keeps its own record.
			kept, found, err := st.GetClaimDelivery(ctx, claimed.ID, claimed.AttemptID)
			requireOK(t, err)
			if !found || !reflect.DeepEqual(kept, firstWant) || claimed.AttemptID == again.AttemptID {
				t.Fatalf("first attempt record = %+v (found=%t)", kept, found)
			}
		})
	}
	t.Run("implement and other stages", func(t *testing.T) {
		order := newAggregateOrder(t, x, core.StageImplement)
		live := inputs("component-cited-live")
		live.Live = version("component-cited-live", 4, "DEC-2")
		live.Parent = core.ParentItemDescriptor{Present: true, Digest: strings.Repeat("a", 64), Bytes: 70_000, FenceBytes: 5}
		claimed, err := ClaimWorkOrder(ctx, st, order.ID, claim("implement-"+order.ID, nil, live))
		requireOK(t, err)
		if claimed.GovernanceSnapshot != nil {
			t.Fatal("an implement claim pinned governance")
		}
		want := selected("DEC-2", "DEC-3", "DEC-5")
		want.Parent = live.Parent
		requireClaimDelivery(t, x, "implement claim", claimed, want)

		plan := newAggregateOrder(t, x, core.StageSpec)
		claimed, err = ClaimWorkOrder(ctx, st, plan.ID, claim("spec-"+plan.ID, nil, inputs("component-cited-live")))
		requireOK(t, err)
		requireClaimDelivery(t, x, "spec claim", claimed, empty)
		if claimed.PreparedDelivery.References != nil {
			t.Fatal("a spec claim prepared a document list")
		}
	})
	t.Run("review diff group", func(t *testing.T) {
		task := newAggregateTask(t, x, core.StageReview)
		jobs, orders := reviewRound(task.ID, 1)
		requireOK(t, CreateReviewRound(ctx, st, task.ID, jobs, orders))
		design := func(id, content string) core.GovernanceDesignContext {
			return core.GovernanceDesignContext{ID: id, Title: id, Version: 1, Content: content, Governs: []core.GovernedScope{{Repository: "conveyor", Paths: []string{"cited/**"}}}}
		}
		governance := &core.GovernanceSnapshot{Designs: []core.GovernanceDesignContext{design("component-cited-diff", "DEC-1"), design("component-cited-submitted", "DEC-2")}, Decisions: citedDecisions()}
		delivery := &core.ClaimDeliveryInputs{Repository: "conveyor", ChangedPaths: []string{"cited/file.go"}, Provenance: core.GovernanceDesignProvenance{DiffScoped: []string{"component-cited-submitted"}}}
		claimed, err := ClaimWorkOrder(ctx, st, orders[0].ID, claim("diff-"+orders[0].ID, governance, delivery))
		requireOK(t, err)
		requireClaimDelivery(t, x, "review diff", claimed, core.ClaimDelivery{SelectedIDs: []string{"DEC-1", "DEC-2"}, DiffDesignIDs: []string{"component-cited-diff"}})
	})
}

// runClaimDeliveryRollback sends a record that the backend refuses to write.
// The claim must leave the order, the task, and the events as they were, and
// the same claim with a valid record must succeed.
func runClaimDeliveryRollback(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	order := newAggregateOrder(t, x, core.StageImplement)
	observe := func() (core.WorkOrder, core.Task, []core.Event) {
		t.Helper()
		stored, err := st.GetWorkOrder(ctx, order.ID)
		requireOK(t, err)
		task, err := st.GetTask(ctx, order.TaskID)
		requireOK(t, err)
		events, err := st.ListEvents(ctx, order.TaskID)
		requireOK(t, err)
		return stored, task, events
	}
	beforeOrder, beforeTask, beforeEvents := observe()
	claim := core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("cited"), SessionID: "rollback-" + order.ID, ClientToken: "rollback-token-" + order.ID, Lease: time.Hour, ExecutionTimeout: time.Hour,
		Delivery: &core.ClaimDeliveryInputs{Body: "DEC-3", Repository: "conveyor", Live: &core.GovernanceSnapshot{Decisions: citedDecisions()}, Parent: core.ParentItemDescriptor{Present: true, Digest: "short", Bytes: 1, FenceBytes: 3}}}
	if claimed, err := ClaimWorkOrder(ctx, st, order.ID, claim); err == nil {
		t.Fatalf("a claim with an unwritable record succeeded: %+v", claimed.PreparedDelivery)
	}
	afterOrder, afterTask, afterEvents := observe()
	requireSameJSON(t, "order after a failed record", afterOrder, beforeOrder)
	requireSameJSON(t, "task after a failed record", afterTask, beforeTask)
	requireSameJSON(t, "events after a failed record", afterEvents, beforeEvents)
	claim.Delivery.Parent.Digest = strings.Repeat("b", 64)
	claimed, err := ClaimWorkOrder(ctx, st, order.ID, claim)
	requireOK(t, err)
	requireClaimDelivery(t, x, "claim after a failed record", claimed, core.ClaimDelivery{SelectedIDs: []string{"DEC-3"}, DiffDesignIDs: []string{}, Parent: claim.Delivery.Parent})
	_, _, claimedEvents := observe()
	if len(claimedEvents) <= len(beforeEvents) {
		t.Fatalf("the successful claim recorded %d events, want more than %d", len(claimedEvents), len(beforeEvents))
	}
}

// CitedDeliveryReads connects RunCitedDeliveryReads to one durable backend.
// Recorded is a store over the fixture's database whose driver reports every
// statement, prepared ones included.
type CitedDeliveryReads struct {
	Recorded store.Backend
	// Reset forgets the reported statements and Statements returns those since,
	// in order.
	Reset      func()
	Statements func() []string
	// BeforeStatement runs act once, just before the first statement that
	// matches pattern. The transaction that issues it waits for act.
	BeforeStatement func(pattern string, act func())
	// FailRecords makes each write of a claim's delivery record fail until the
	// returned function runs.
	FailRecords func(t *testing.T) (repair func())
	// Reassign commits another assignee on the task row from a connection of its
	// own, without the locks that an assignment takes. A real assignment waits
	// for the renewal, so only this shows what the locked read is for.
	Reassign func(taskID, userID string) error
	// Refresh is the refresh of workorder.Service over Recorded, and Claim is
	// its claim. storetest cannot import workorder.
	Refresh func(ctx context.Context, workOrderID, session string) (core.ContextFreshness, error)
	Claim   func(ctx context.Context, workOrderID string, claim core.WorkOrderClaim) (core.WorkOrder, error)
}

// citedTextColumns match the columns that hold a task body, a plan, a design
// text, or a snapshot, and the forms that select every column of such a table.
var citedTextColumns = map[string]*regexp.Regexp{
	"task body":            regexp.MustCompile(`(?i)\bbody\b`),
	"plan":                 regexp.MustCompile(`(?i)\btask_specs\b`),
	"document content":     regexp.MustCompile(`(?i)\bcontent\b`),
	"requirement snapshot": regexp.MustCompile(`(?i)\bserved_requirement_snapshot\b`),
	"governance snapshot":  regexp.MustCompile(`(?i)\bgovernance_snapshots\b`),
	"every column":         regexp.MustCompile(`(?i)(select[^;()]*[\s.,]\*[^;()]*\bfrom\s+(tasks|work_orders|task_specs|system_design_versions|governance_snapshots)\b|returning\s+(\w+\.)?\*)`),
}

// requireNoTextColumns fails when a statement selects one of the named text
// columns. No name means all of them.
func requireNoTextColumns(t *testing.T, label string, statements []string, names ...string) {
	t.Helper()
	if len(statements) == 0 {
		t.Fatalf("%s reported no statement", label)
	}
	for name, column := range citedTextColumns {
		if len(names) > 0 && !slices.Contains(names, name) {
			continue
		}
		for _, statement := range statements {
			if column.MatchString(statement) {
				t.Fatalf("%s reads the %s: %s", label, name, statement)
			}
		}
	}
}

// statementIndex returns the position of the first statement that matches, or
// -1.
func statementIndex(statements []string, pattern string) int {
	match := regexp.MustCompile(`(?is)` + pattern)
	return slices.IndexFunc(statements, func(statement string) bool { return match.MatchString(statement) })
}

// RunCitedDeliveryReads proves at the database driver which columns the
// observation write, the renewal acknowledgement, and a Companion renewal
// read. It also fails the record write inside the database and restarts a
// server over a claim that an older one made.
func RunCitedDeliveryReads(t *testing.T, factory Factory, reads CitedDeliveryReads) {
	f := newCompanionFixture(t, factory)
	st, person := f.Backend, f.as(f.operator)
	claimant := core.TaskRunClaimantID(f.operator)
	design := citedDesign(t, f.Fixture, "driver", "conveyor", "DESIGN-CONTENT-SENTINEL")
	parent := citedDeliveryTask(t, f.Fixture, core.StageSpec, nil)
	plan, err := st.CreateSpecVersion(f.Context, core.SpecVersion{TaskID: parent.ID, Content: "PARENT-PLAN-SENTINEL", Acceptance: json.RawMessage(`[]`), Decomposition: json.RawMessage(`[]`)})
	requireOK(t, err)
	// A child without a plan of its own follows the approved parent plan.
	requireOK(t, st.ApproveSpecVersion(f.Context, parent.ID, plan.Version))
	children := 0
	child := func(t *testing.T, stage core.Stage, change ...func(*core.Task)) core.WorkOrder {
		t.Helper()
		// One live task can come from each entry of a parent plan.
		children++
		origin := fmt.Sprintf("SUB-%d", children)
		task := citedDeliveryTask(t, f.Fixture, stage, func(task *core.Task) {
			task.ParentTaskID, task.OriginSpecVersion, task.OriginSubID = parent.ID, 1, origin
			if stage == core.StageVerify {
				task.ReviewedHeadSHA = "submitted-head"
				task.SetupContract.VerifyStage = true
			}
			for _, apply := range change {
				apply(task)
			}
		})
		_, err := st.UpdateTaskContext(f.Context, task.ID, store.TaskContextChange{Add: store.TaskContextInput{DesignIDs: []string{design}}})
		requireOK(t, err)
		job := core.Job{ID: task.ID + "-" + string(stage) + "-1", TaskID: task.ID, Stage: stage, State: core.JobPending}
		order := core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: stage, State: core.WorkOrderQueued, HeadSHA: task.ReviewedHeadSHA, QueueEnteredAt: task.CreatedAt, QueueDeadline: task.CreatedAt.Add(time.Hour), CreatedAt: task.CreatedAt}
		_, err = CreateStageWorkOrder(f.Context, st, job, order)
		requireOK(t, err)
		return order
	}
	request := func(session string) core.WorkOrderClaim {
		return core.WorkOrderClaim{ClaimantID: claimant, OwnerUserID: f.operator, SessionID: session, ClientToken: session + "-token", Agent: "codex", Model: "model", Lease: time.Hour, ExecutionTimeout: 2 * time.Hour}
	}
	const eventInsert = "insert\\s+into\\s+`?events"
	observe := func(order core.WorkOrder) string {
		t.Helper()
		stored, err := st.GetWorkOrder(f.Context, order.ID)
		requireOK(t, err)
		task, err := st.GetTask(f.Context, order.TaskID)
		requireOK(t, err)
		events, err := st.ListEvents(f.Context, order.TaskID)
		requireOK(t, err)
		return string(core.JSONPayload(map[string]any{"order": stored, "task": task, "events": events}))
	}

	t.Run("control", func(t *testing.T) {
		// The full reads select every column that the cases below forbid, so
		// the recorder and the patterns do see them.
		order := child(t, core.StageVerify)
		reads.Reset()
		_, err := reads.Recorded.GetWorkOrder(f.Context, order.ID)
		requireOK(t, err)
		_, err = reads.Recorded.GetTask(f.Context, order.TaskID)
		requireOK(t, err)
		_, _, err = reads.Recorded.GetSpecVersion(f.Context, parent.ID, 1)
		requireOK(t, err)
		_, err = reads.Recorded.GetSystemDesignVersion(f.Context, design, 1)
		requireOK(t, err)
		statements := reads.Statements()
		for name, column := range citedTextColumns {
			if name != "every column" && !slices.ContainsFunc(statements, column.MatchString) {
				t.Fatalf("the control reads show no %s in %q", name, statements)
			}
		}
	})

	t.Run("rollback", func(t *testing.T) {
		order := child(t, core.StageImplement)
		before := observe(order)
		repair := reads.FailRecords(t)
		claimed, err := reads.Claim(person, order.ID, request("rollback-"+order.ID))
		repair()
		if err == nil {
			t.Fatalf("the claim survived its failed record: %+v", claimed.PreparedDelivery)
		}
		// Only the failure record of the whole claim may exist, and it is no
		// part of the order, the task, or the events.
		if after := observe(order); after != before {
			t.Fatalf("the failed claim left\n%s\nwant\n%s", after, before)
		}
		claimed, err = reads.Claim(person, order.ID, request("repaired-"+order.ID))
		requireOK(t, err)
		record, found, err := st.GetClaimDelivery(f.Context, claimed.ID, claimed.AttemptID)
		requireOK(t, err)
		if !found || !record.Parent.Present || observe(order) == before {
			t.Fatalf("the repaired claim saved %+v (found=%t)", record, found)
		}
	})

	t.Run("observation", func(t *testing.T) {
		order := child(t, core.StageImplement)
		claimed, err := reads.Claim(person, order.ID, request("observed-"+order.ID))
		requireOK(t, err)
		snapshot := core.ContextSnapshot{Schema: 1, Workspace: f.Workspace, TaskID: order.TaskID}
		snapshot.Seal()
		observation := core.ContextObservation{Schema: 1, Workspace: f.Workspace, TaskID: order.TaskID, WorkOrderID: order.ID, AttemptID: claimed.AttemptID, SessionID: claimed.SessionID, Kind: "context.refresh_observed", SelectionRevision: snapshot.Revision, Snapshot: &snapshot, Outcome: "available", DeliveryBoundary: "service"}
		write := func() (core.ContextObservation, []string) {
			t.Helper()
			var receipt core.ContextObservation
			var statements []string
			_, err := taskops.ExecuteWorkOrder(person, reads.Recorded, order.TaskID, store.ContextObservationCommand, func(lease taskops.TaskLease) (struct{}, error) {
				reads.Reset()
				var err error
				receipt, err = reads.Recorded.(store.ContextObservationStore).RecordContextObservation(person, lease, observation)
				statements = reads.Statements()
				return struct{}{}, err
			})
			requireOK(t, err)
			return receipt, statements
		}
		first, statements := write()
		requireNoTextColumns(t, "observation write", statements)
		if first.ID == "" || statementIndex(statements, eventInsert) < 0 {
			t.Fatalf("observation %q inserted no event: %q", first.ID, statements)
		}
		replay, statements := write()
		requireNoTextColumns(t, "observation replay", statements)
		if replay.ID != first.ID || !replay.ObservedAt.Equal(first.ObservedAt) || statementIndex(statements, eventInsert) >= 0 {
			t.Fatalf("replay = %q at %s with %q, want the first receipt and no insert", replay.ID, replay.ObservedAt, statements)
		}
		events, err := st.ListEvents(f.Context, order.TaskID)
		requireOK(t, err)
		recorded := 0
		for _, event := range events {
			if event.Kind == "context.refresh_observed" && strings.Contains(string(event.Payload), first.ID) {
				recorded++
			}
		}
		if recorded != 1 {
			t.Fatalf("the task holds %d events of observation %s, want 1", recorded, first.ID)
		}
	})

	t.Run("refresh after a restart", func(t *testing.T) {
		// Both claims exist before the recorded store reads them, as after a
		// restart. The older one saved no record.
		for _, saved := range []bool{true, false} {
			order := child(t, core.StageImplement)
			session := "restart-" + order.ID
			var claimed core.WorkOrder
			var err error
			if saved {
				claimed, err = reads.Claim(person, order.ID, request(session))
			} else {
				claimed, err = ClaimWorkOrder(person, st, order.ID, request(session))
			}
			requireOK(t, err)
			if _, found, err := reads.Recorded.GetClaimDelivery(f.Context, order.ID, claimed.AttemptID); err != nil || found != saved {
				t.Fatalf("saved=%t: record found=%t, %v", saved, found, err)
			}
			first, err := reads.Refresh(person, order.ID, session)
			requireOK(t, err)
			reads.Reset()
			second, err := reads.Refresh(person, order.ID, session)
			requireOK(t, err)
			statements := reads.Statements()
			requireNoTextColumns(t, "refresh", statements, "task body", "plan", "every column")
			for _, statement := range statements {
				if strings.Contains(statement, "system_design_versions") && citedTextColumns["document content"].MatchString(statement) {
					t.Fatalf("saved=%t: refresh reads design text: %s", saved, statement)
				}
			}
			want := "unavailable"
			if saved {
				want = "unchanged"
			}
			if first.ComparisonStatus != "unavailable" || second.ComparisonStatus != want || second.ObservationRecorded != saved {
				t.Fatalf("saved=%t: refreshes = %q and %q (recorded=%t), want %q last", saved, first.ComparisonStatus, second.ComparisonStatus, second.ObservationRecorded, want)
			}
		}
	})

	renew := func(ctx context.Context, order core.WorkOrder) (core.WorkOrder, []string, error) {
		t.Helper()
		bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		var statements []string
		renewed, err := taskops.ExecuteWorkOrder(bounded, reads.Recorded, order.TaskID, core.WorkOrderCmdRenew, func(lease taskops.TaskLease) (core.WorkOrder, error) {
			reads.Reset()
			renewed, err := reads.Recorded.RenewWorkerClaimCommand(bounded, lease, order.ID, core.WorkOrderClaimIdentity{ClaimantID: order.ClaimantID, SessionID: order.SessionID}, 90*time.Minute)
			statements = reads.Statements()
			return renewed, err
		})
		return renewed, statements, err
	}
	bind := func(ctx context.Context, order core.WorkOrder) context.Context {
		return store.WithClaimBinding(ctx, store.ClaimBinding{WorkOrderID: order.ID, SessionID: order.SessionID, ClaimantID: order.ClaimantID})
	}

	t.Run("acknowledgement", func(t *testing.T) {
		order := child(t, core.StageVerify)
		claimed, err := reads.Claim(person, order.ID, request("acknowledged-"+order.ID))
		requireOK(t, err)
		claimed.PreparedDelivery = nil
		claimed.State = core.WorkOrderCompleted
		requireOK(t, UpdateWorkOrder(person, st, claimed, core.WorkOrderCmdSubmitVerification))
		stored, err := st.GetWorkOrder(f.Context, order.ID)
		requireOK(t, err)
		if stored.GovernanceSnapshot == nil || !strings.Contains(string(core.JSONPayload(stored.GovernanceSnapshot)), "DESIGN-CONTENT-SENTINEL") {
			t.Fatal("the completed order pins no design text, so its acknowledgement proves nothing")
		}
		before := observe(order)
		for name, ctx := range map[string]context.Context{"unbound": person, "bound": bind(person, claimed)} {
			reply, statements, err := renew(ctx, claimed)
			requireOK(t, err)
			requireNoTextColumns(t, name+" acknowledgement", statements)
			if reply.State != core.WorkOrderCompleted || reply.AttemptID != stored.AttemptID || reply.HeadSHA != stored.HeadSHA || reply.GovernanceSnapshotDigest != stored.GovernanceSnapshotDigest || reply.GovernanceSnapshotDigest == "" || !reply.LeaseExpiresAt.Equal(stored.LeaseExpiresAt) {
				t.Fatalf("%s acknowledgement = %+v", name, reply)
			}
		}
		if after := observe(order); after != before {
			t.Fatalf("an acknowledgement changed the order:\n%s\nwant\n%s", after, before)
		}
	})

	t.Run("lapsed lease", func(t *testing.T) {
		// A claim that finds a lapsed lease saves the expiry and is refused, so
		// it reads no authority. The next claim gets the order and does.
		order := child(t, core.StageImplement)
		held, err := reads.Claim(person, order.ID, request("lapsed-"+order.ID))
		requireOK(t, err)
		held.PreparedDelivery = nil
		held.LeaseExpiresAt = time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
		requireOK(t, UpdateWorkOrder(person, st, held))
		const authorityRead = `from\s+system_design_versions`
		reads.Reset()
		_, err = reads.Claim(person, order.ID, request("early-"+order.ID))
		var refusal *core.Refusal
		if !errors.As(err, &refusal) || refusal.Code != store.RefusalLeaseExpired {
			t.Fatalf("claim over a lapsed lease = %v, want %s", err, store.RefusalLeaseExpired)
		}
		if at := statementIndex(reads.Statements(), authorityRead); at >= 0 {
			t.Fatalf("the refused claim reads the authority: %s", reads.Statements()[at])
		}
		reads.Reset()
		claimed, err := reads.Claim(person, order.ID, request("next-"+order.ID))
		requireOK(t, err)
		if statementIndex(reads.Statements(), authorityRead) < 0 {
			t.Fatal("the granted claim shows no authority read, so the check above proves nothing")
		}
		if _, found, err := st.GetClaimDelivery(f.Context, order.ID, claimed.AttemptID); err != nil || !found {
			t.Fatalf("the granted claim saved no list: found=%t, %v", found, err)
		}
	})

	t.Run("blocked claims", func(t *testing.T) {
		// Nobody can claim these orders now. The store refuses, and the service
		// has read no plan before it.
		const planRead = `from\s+task_specs`
		refuse := func(label string, order core.WorkOrder, code string) {
			t.Helper()
			before := observe(order)
			reads.Reset()
			_, err := reads.Claim(person, order.ID, request("blocked-"+order.ID))
			if store.RefusalCode(err) != code {
				t.Fatalf("claim %s = %v, want %s", label, err, code)
			}
			if at := statementIndex(reads.Statements(), planRead); at >= 0 {
				t.Fatalf("the refused claim %s reads a plan: %s", label, reads.Statements()[at])
			}
			if after := observe(order); after != before {
				t.Fatalf("the refused claim %s left\n%s\nwant\n%s", label, after, before)
			}
		}

		order := child(t, core.StageImplement)
		blocker := citedDeliveryTask(t, f.Fixture, core.StageImplement, func(task *core.Task) { task.State = core.TaskQueued })
		_, err := st.AddTaskDependency(f.Context, store.DependencyAdditionRequest{TaskID: order.TaskID, DependsOnTaskID: blocker.ID, RequestID: order.ID + "-dependency", Reason: "The fixture waits."})
		requireOK(t, err)
		refuse("behind an unmerged dependency", order, store.RefusalDependenciesUnmerged)
		transitionBlueprintTaskToMerged(t, f.Context, st, blocker.ID)
		reads.Reset()
		claimed, err := reads.Claim(person, order.ID, request("merged-"+order.ID))
		requireOK(t, err)
		if statementIndex(reads.Statements(), planRead) < 0 {
			t.Fatal("the granted claim shows no plan read, so the checks above prove nothing")
		}
		if _, found, err := st.GetClaimDelivery(f.Context, order.ID, claimed.AttemptID); err != nil || !found {
			t.Fatalf("the granted claim saved no list: found=%t, %v", found, err)
		}

		// A held implement order stops the verify order, also after its lease
		// has lapsed and before the expiry is saved.
		held := child(t, core.StageImplement, func(task *core.Task) {
			task.ReviewedHeadSHA, task.SetupContract.VerifyStage = "submitted-head", true
		})
		holder, err := reads.Claim(person, held.ID, request("holder-"+held.ID))
		requireOK(t, err)
		requireOK(t, ProjectTaskNextStage(f.Context, st, held.TaskID, core.StageVerify))
		job := core.Job{ID: held.TaskID + "-verify-1", TaskID: held.TaskID, Stage: core.StageVerify, State: core.JobPending}
		at := held.CreatedAt.Add(time.Second)
		verify := core.WorkOrder{ID: job.ID, TaskID: held.TaskID, JobID: job.ID, Stage: core.StageVerify, State: core.WorkOrderQueued, HeadSHA: "submitted-head", QueueEnteredAt: at, QueueDeadline: at.Add(time.Hour), CreatedAt: at}
		_, err = CreateStageWorkOrder(f.Context, st, job, verify)
		requireOK(t, err)
		refuse("beside a held implement order", verify, store.RefusalExecutorClaimConflict)
		holder.PreparedDelivery = nil
		holder.LeaseExpiresAt = time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
		requireOK(t, UpdateWorkOrder(person, st, holder))
		refuse("beside a lapsed implement lease", verify, store.RefusalExecutorClaimConflict)
	})

	t.Run("companion", func(t *testing.T) {
		connection := f.create(t, "Cited reads", store.CompanionConnectionInput{Capabilities: []core.Capability{core.CapabilityClaimWork}, AllowedStages: []string{"implement"}})
		companion := store.WithActor(f.Context, core.CompanionActor(connection.ID, f.operator, ""))
		other := f.member(t, f.Workspace, "cited-other", core.WorkspaceRoleExecutor)
		claimed := func() core.WorkOrder {
			t.Helper()
			order := child(t, core.StageImplement)
			_, err := taskops.New(st).SetAssignee(f.ctx, order.TaskID, "", connection.ID)
			requireOK(t, err)
			claim := request("companion-" + order.ID)
			claim.CompanionID = connection.ID
			held, err := ClaimWorkOrder(companion, st, order.ID, claim)
			requireOK(t, err)
			return held
		}
		const assigneeRead, leaseUpdate = `select[^;]*assignee_user_id[^;]*from\s+tasks\b[^;]*`, `update\s+work_orders\s+set\s+lease_expires_at`
		const lockedAssignee = assigneeRead + `for\s+(update|share)`
		// requireAssigneeReads compares the assignee reads, in order and by
		// whether each one locks the row, and requires each one before the
		// lease update when there is one.
		requireAssigneeReads := func(t *testing.T, label string, statements []string, renewed bool, want ...bool) {
			t.Helper()
			read, locks := regexp.MustCompile(`(?is)`+assigneeRead), regexp.MustCompile(`(?is)`+lockedAssignee)
			update, got := statementIndex(statements, leaseUpdate), []bool{}
			for i, statement := range statements {
				if !read.MatchString(statement) {
					continue
				}
				got = append(got, locks.MatchString(statement))
				if update >= 0 && i > update {
					t.Fatalf("%s reads the assignee after the lease write: %q", label, statements)
				}
			}
			if !slices.Equal(got, want) || (update >= 0) != renewed {
				t.Fatalf("%s reads the assignee with locks %v and writes the lease at %d, want locks %v and a write=%t: %q", label, got, update, want, renewed, statements)
			}
		}

		order := claimed()
		renewed, statements, err := renew(bind(companion, order), order)
		requireOK(t, err)
		requireNoTextColumns(t, "Companion renewal", statements)
		requireAssigneeReads(t, "Companion renewal", statements, true, false, true)
		if !renewed.LeaseExpiresAt.After(order.LeaseExpiresAt) || renewed.CompanionID != connection.ID {
			t.Fatalf("Companion renewal = lease %s of %q, want one after %s", renewed.LeaseExpiresAt, renewed.CompanionID, order.LeaseExpiresAt)
		}

		// refuse renews an order that the renewal may not extend and requires
		// the given refusal and an unchanged order and events.
		refuse := func(t *testing.T, label, reason string, order core.WorkOrder, locks ...bool) {
			t.Helper()
			before, err := st.GetWorkOrder(f.Context, order.ID)
			requireOK(t, err)
			eventsBefore, err := st.ListEvents(f.Context, order.TaskID)
			requireOK(t, err)
			_, statements, err := renew(bind(companion, order), order)
			if !errors.Is(err, store.ErrCompanionClaimRefused) || !strings.Contains(err.Error(), reason) {
				t.Fatalf("%s = %v, want the refusal %q", label, err, reason)
			}
			requireAssigneeReads(t, label, statements, false, locks...)
			after, err := st.GetWorkOrder(f.Context, order.ID)
			requireOK(t, err)
			eventsAfter, err := st.ListEvents(f.Context, order.TaskID)
			requireOK(t, err)
			before.Assignee, after.Assignee = nil, nil
			requireSameJSON(t, "order after "+label, after, before)
			requireSameJSON(t, "events after "+label, eventsAfter, eventsBefore)
		}

		// The task moves to another person after the renewal's first assignee
		// check and before its locked read. The renewal is refused, and the
		// lease stays.
		order = claimed()
		moved := make(chan error, 1)
		reads.BeforeStatement(lockedAssignee, func() { moved <- reads.Reassign(order.TaskID, other) })
		refuse(t, "renewal across a reassignment", "is assigned to "+other, order, false, true)
		select {
		case moveErr := <-moved:
			requireOK(t, moveErr)
		default:
			t.Fatal("the renewal never reached its locked assignee read")
		}

		// The first check already finds the other person, so the renewal stops
		// there and takes no lock on the task row.
		order = claimed()
		requireOK(t, reads.Reassign(order.TaskID, other))
		refuse(t, "renewal after a reassignment", "is assigned to "+other, order, false)

		// A revoked connection is the first reason, also for a task that
		// belongs to someone else.
		_, err = st.RevokeCompanionConnection(f.ctx, f.Workspace, connection.ID)
		requireOK(t, err)
		refuse(t, "renewal of a revoked connection after a reassignment", "the companion connection is revoked", order, false)
	})
}
