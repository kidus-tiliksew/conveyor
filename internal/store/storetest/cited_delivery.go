package storetest

import (
	"context"
	"errors"
	"reflect"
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
	t.Run("winner", func(t *testing.T) { runClaimDeliveryWinner(t, x) })
	t.Run("rollback", func(t *testing.T) { runClaimDeliveryRollback(t, x) })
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
