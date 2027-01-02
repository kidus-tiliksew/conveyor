package storetest

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// interviewBuildCase holds one workspace and a person who can build in it.
type interviewBuildCase struct {
	Fixture
	person context.Context
	owner  core.IdentityUser
}

func runInterviewBuild(t *testing.T, factory Factory) {
	for _, c := range []struct {
		name string
		run  func(*testing.T, interviewBuildCase)
	}{
		{"Result", runInterviewBuildResult},
		{"Modes", runInterviewBuildModes},
		{"SafetyStops", runInterviewBuildSafetyStops},
		{"Approvals", runInterviewBuildApprovals},
		{"Refusals", runInterviewBuildRefusals},
		{"Authors", runInterviewBuildAuthors},
		{"Rollback", runInterviewBuildRollback},
		{"Repeats", runInterviewBuildRepeats},
		{"SaveRace", runInterviewBuildSaveRace},
	} {
		t.Run(c.name, func(t *testing.T) {
			x := factory.fresh(t, nil)
			person, owner := bootstrapOwner(t, x)
			c.run(t, interviewBuildCase{x, person, owner})
		})
	}
}

// BuildableInterviewState is a draft that Build accepts: two roots, a tree of
// three levels whose child stands before its parent, a standard and an
// architecture choice that the factory can make, and one from an older client.
func BuildableInterviewState() core.InterviewState {
	ptr := func(s string) *string { return &s }
	effects := func(links string) *core.InterviewDecisionEffects {
		return &core.InterviewDecisionEffects{
			Requirements: "None. No confirmed requirement changes for " + links + ".", Cost: "None. No money is spent for " + links + ".",
			DataAccess: "None. Nobody gains or loses access to data for " + links + ".", IrreversibleActs: "None. A later commit restores the present state without loss for " + links + ".",
		}
	}
	return core.InterviewState{
		ProjectKind: core.InterviewProjectExisting, Repository: "app", ExistingBehavior: "The shop shows one page.", PreservationNotes: []string{"Keep the export."},
		Requirements: []core.InterviewRequirement{
			{ID: "leaf", ParentID: ptr("branch"), Text: "A receipt shows the total."},
			{ID: "branch", ParentID: ptr("root"), Text: "A buyer gets a receipt.", AcceptanceCriteria: []core.InterviewCriterion{{ID: "z", Text: "When an order ends, the shop shows a receipt."}, {ID: "a", Text: "The receipt names the shop."}}},
			{ID: "root", Text: "# Orders\n\nA buyer places an order."},
			{ID: "second", Text: "A seller lists a product."},
		},
		Decisions: []core.InterviewDecision{
			{ID: "standard", Statement: "Keep the orders in one ordered list.", Rationale: "One list is simple to search.", RequirementIDs: []string{"root", "leaf"}, StorageNotes: "The list sits behind one port.",
				Kind: core.DecisionStandard, Summary: "Orders stay in one list.", AlternativesRejected: "Two lists.", Effects: effects("root, leaf")},
			{ID: "architecture", Statement: "Put the list behind one port.", Rationale: "The port has one adapter.", RequirementIDs: []string{"second"}, DependencyNotes: "No service calls the list directly.",
				Kind: core.DecisionArchitecture, Summary: "The list has one port.", AlternativesRejected: "Direct calls.", Effects: effects("second"),
				TargetState: "One port and one adapter.", TransitionRules: "Add the port first and then the adapter.", RollbackPlan: "Revert the commit."},
			{ID: "old", Statement: "Name each order with a number.", Rationale: "Short.", RequirementIDs: []string{"root"}},
		},
	}
}

// create saves a draft that an agent wrote, so the factory can own its decisions.
func (w interviewBuildCase) create(t *testing.T, change func(*core.InterviewState)) core.Interview {
	t.Helper()
	return w.createAs(t, w.agent(), change)
}

func (w interviewBuildCase) agent() context.Context {
	return store.WithActor(w.person, core.CompanionActor("cmp-build", w.owner.ID, ""))
}

func (w interviewBuildCase) createAs(t *testing.T, writer context.Context, change func(*core.InterviewState)) core.Interview {
	t.Helper()
	state := BuildableInterviewState()
	if change != nil {
		change(&state)
	}
	interview, err := w.Backend.CreateInterview(writer, state)
	requireOK(t, err)
	return interview
}

// review reads what a person would see now.
func (w interviewBuildCase) review(t *testing.T, id string) store.InterviewBuildReview {
	t.Helper()
	interview, err := w.Backend.GetInterview(w.person, id)
	requireOK(t, err)
	current, err := w.Backend.WorkspaceConfig(w.person)
	requireOK(t, err)
	settings, err := w.Backend.RuntimeConfig(w.person, w.Config)
	requireOK(t, err)
	mode, err := w.Backend.GetDecisionMode(w.person, store.DecisionModeTarget{Scope: store.DecisionModeWorkspace, ID: w.Workspace})
	requireOK(t, err)
	review, err := store.ReviewInterviewBuild(interview, store.InterviewBuildAuthority{ConfigVersion: current.Version, Settings: settings, WorkspaceMode: mode.EffectiveMode})
	requireOK(t, err)
	return review
}

// request accepts a review with the named decisions as the person's own.
func (w interviewBuildCase) request(t *testing.T, review store.InterviewBuildReview, agreed bool, owned ...string) store.InterviewBuildRequest {
	t.Helper()
	settings, err := w.Backend.RuntimeConfig(w.person, w.Config)
	requireOK(t, err)
	request := store.InterviewBuildRequest{
		InterviewID: review.InterviewID, ExpectedRevision: review.Revision, ReviewDigest: review.ReviewDigest, HumanReviewedDecisionIDs: owned,
		UserID: w.owner.ID, ConfigVersion: review.ConfigVersion, Settings: settings,
	}
	for _, item := range review.Requirements {
		request.RequirementRefs = append(request.RequirementRefs, item.Ref)
	}
	for _, item := range review.Decisions {
		request.DecisionRefs = append(request.DecisionRefs, item.Ref)
	}
	if agreed {
		request.Mode = &core.InterviewModeProposal{Mode: review.ProposedMode.Mode, Scope: review.ProposedMode.Scope}
	}
	return request
}

func (w interviewBuildCase) build(t *testing.T, request store.InterviewBuildRequest) store.InterviewBuildResult {
	t.Helper()
	result, replayed, err := w.Backend.BuildInterview(w.person, request)
	requireOK(t, err)
	if replayed {
		t.Fatal("the first Build is a replay")
	}
	return result
}

// interviewBuildFootprint counts everything that a Build can write.
type interviewBuildFootprint struct {
	Requirements, Decisions, Tasks, Crates, Events int
	Mode                                           core.DecisionMode
	Revision                                       int64
}

func (w interviewBuildCase) footprint(t *testing.T, id string) interviewBuildFootprint {
	t.Helper()
	requirements, err := w.Backend.ListRequirements(w.person, true)
	requireOK(t, err)
	decisions, err := w.Backend.ListDecisions(w.person)
	requireOK(t, err)
	tasks, err := w.Backend.ListTasks(w.person)
	requireOK(t, err)
	crates, err := w.Backend.ListCrates(w.person, store.CrateListQuery{})
	requireOK(t, err)
	events, err := w.WorkspaceEvents(w.person, "")
	requireOK(t, err)
	mode, err := w.Backend.GetDecisionMode(w.person, store.DecisionModeTarget{Scope: store.DecisionModeWorkspace, ID: w.Workspace})
	requireOK(t, err)
	interview, err := w.Backend.GetInterview(w.person, id)
	requireOK(t, err)
	return interviewBuildFootprint{len(requirements), len(decisions), len(tasks), len(crates), len(events), mode.EffectiveMode, interview.Revision}
}

// decisions reads the active decisions of a Build. The review, the result and the
// record must name the same author for each one.
func (w interviewBuildCase) decisions(t *testing.T, review store.InterviewBuildReview, result store.InterviewBuildResult) map[string]core.Decision {
	t.Helper()
	if len(result.Decisions) != len(review.Decisions) {
		t.Fatalf("built %d decisions, want %d", len(result.Decisions), len(review.Decisions))
	}
	all, err := w.Backend.ListDecisions(w.person)
	requireOK(t, err)
	found := map[string]core.Decision{}
	for i, built := range result.Decisions {
		index := slices.IndexFunc(all, func(d core.Decision) bool { return d.ID == built.DecisionID })
		if index < 0 {
			t.Fatalf("decision %+v is not stored", built)
		}
		shown, stored := review.Decisions[i], all[index]
		if built.LocalID != shown.LocalID || built.AuthorKind != shown.AuthorKind || stored.AuthorKind != shown.AuthorKind || built.OwnerKind != stored.OwnerKind {
			t.Fatalf("review shows %s by %s, result %+v, record by %s owned by %s", shown.LocalID, shown.AuthorKind, built, stored.AuthorKind, stored.OwnerKind)
		}
		found[built.LocalID] = stored
	}
	return found
}

// case: req-product-level-work AC-1.1
// case: req-factory-decisions REQ-5
func runInterviewBuildResult(t *testing.T, w interviewBuildCase) {
	interview := w.create(t, func(state *core.InterviewState) {
		state.ProposedMode = &core.InterviewModeProposal{Mode: core.DecisionModeProductOnly, Scope: core.InterviewModeCrate}
	})
	review := w.review(t, interview.ID)
	if again := w.review(t, interview.ID); !reflect.DeepEqual(again, review) {
		t.Fatalf("two reads of one revision differ:\n%+v\n%+v", review, again)
	}
	if len(review.Problems) != 0 {
		t.Fatalf("problems = %+v", review.Problems)
	}
	result := w.build(t, w.request(t, review, true, "old"))

	// Each document is exactly what the review showed, under its parent.
	order := []string{}
	for i, shown := range review.Requirements {
		order = append(order, shown.LocalID)
		built := result.Requirements[i]
		if built != (store.InterviewBuiltRequirement{LocalID: shown.LocalID, RequirementID: shown.RequirementID, Version: 1}) {
			t.Fatalf("built %+v, want %+v", built, shown)
		}
		requirement, err := w.Backend.GetRequirement(w.person, shown.RequirementID)
		requireOK(t, err)
		version, err := w.Backend.GetRequirementVersion(w.person, shown.RequirementID, 1)
		requireOK(t, err)
		if requirement.CurrentVersion != 1 || requirement.Title != shown.Title || requirement.ParentID != shown.ParentRequirementID ||
			!version.Confirmed || version.ConfirmedBy != store.UserActorID(w.owner.ID) || version.Content != shown.Content || !reflect.DeepEqual(version.Statements, shown.Statements) {
			t.Fatalf("stored %+v %+v, want %+v", requirement, version, shown)
		}
	}
	if !slices.Equal(order, []string{"root", "branch", "leaf", "second"}) {
		t.Fatalf("order = %v", order)
	}
	branch := review.Requirements[1]
	if want := []core.AcceptanceCriterion{{ID: "AC-1.1", Statement: "When an order ends, the shop shows a receipt."}, {ID: "AC-1.2", Statement: "The receipt names the shop."}}; review.Requirements[0].Title != "Orders" ||
		branch.ParentRequirementID != review.Requirements[0].RequirementID || !reflect.DeepEqual(branch.Statements[0].AcceptanceCriteria, want) {
		t.Fatalf("branch = %+v", branch)
	}

	decisions := w.decisions(t, review, result)
	for id, owner := range map[string]core.DecisionParty{"standard": core.DecisionFactory, "architecture": core.DecisionFactory, "old": core.DecisionHuman} {
		decision := decisions[id]
		if decision.Status != core.DecisionConfirmed || decision.Lifecycle != core.DecisionActive || decision.OwnerKind != owner || decision.OriginSessionID != interview.ID || len(decision.RequirementIDs) == 0 {
			t.Fatalf("%s = %+v", id, decision)
		}
	}
	if text := decisions["standard"].Context; !strings.Contains(text, "## Storage\n\nThe list sits behind one port.") || !strings.Contains(text, "- Cost: None. No money is spent for "+review.Requirements[2].RequirementID+", "+review.Requirements[0].RequirementID+".") {
		t.Fatalf("context = %s", text)
	}
	if got := decisions["architecture"]; got.Kind != core.DecisionArchitecture || got.TargetState == "" || got.TransitionRules == "" || got.RollbackPlan == "" {
		t.Fatalf("architecture = %+v", got)
	}

	// The mode reaches the new crate and nothing else.
	workspaceMode, err := w.Backend.GetDecisionMode(w.person, store.DecisionModeTarget{Scope: store.DecisionModeWorkspace, ID: w.Workspace})
	requireOK(t, err)
	crateMode, err := w.Backend.GetDecisionMode(w.person, store.DecisionModeTarget{Scope: store.DecisionModeCrate, ID: result.CrateID})
	requireOK(t, err)
	if workspaceMode.Mode != nil || crateMode.Mode == nil || *crateMode.Mode != core.DecisionModeProductOnly || result.EffectiveMode != core.DecisionModeProductOnly {
		t.Fatalf("workspace mode %+v, crate mode %+v, result %+v", workspaceMode, crateMode, result)
	}

	if len(result.Tasks) != 2 {
		t.Fatalf("tasks = %+v", result.Tasks)
	}
	for i, built := range result.Tasks {
		shown := review.Tasks[i]
		task, err := w.Backend.GetTask(w.person, built.TaskID)
		requireOK(t, err)
		if task.State != core.TaskQueued || task.NextStage != core.StageTriage || task.Title != shown.Title || task.Body != shown.Body || task.Repo != "app" || task.TaskCrateID() != result.CrateID {
			t.Fatalf("task = %+v, want %+v", task, shown)
		}
		events, err := w.Backend.ListTaskContextEvents(w.person, built.TaskID)
		requireOK(t, err)
		attached, _ := store.ActiveTaskContextReferences(events)
		if !slices.Equal(slices.Sorted(maps.Keys(attached)), slices.Sorted(slices.Values(shown.RequirementIDs))) || len(attached) != []int{3, 1}[i] {
			t.Fatalf("task context = %v, want %v", attached, shown.RequirementIDs)
		}
	}
	events, err := w.WorkspaceEvents(w.person, store.InterviewBuiltEvent)
	requireOK(t, err)
	if len(events) != 1 || events[0].ActorID != store.UserActorID(w.owner.ID) || strings.Contains(string(events[0].Payload), "A buyer") {
		t.Fatalf("audit = %+v", events)
	}

	// A decision of the Build is not bound to a task, so it outlives the task.
	_, err = (Adapter{w.Backend}).CancelTask(w.person, core.Intervention{TaskID: result.Tasks[0].TaskID, Action: core.InterventionCancel, ReasonCode: "not needed"})
	requireOK(t, err)
	for id, decision := range w.decisions(t, review, result) {
		if !decision.IsActive() {
			t.Fatalf("%s lapsed with its task: %+v", id, decision)
		}
	}
}

// case: req-factory-decisions AC-1.3
// case: req-factory-decisions AC-2.1
// case: req-factory-decisions AC-2.2
func runInterviewBuildModes(t *testing.T, w interviewBuildCase) {
	workspace := store.DecisionModeTarget{Scope: store.DecisionModeWorkspace, ID: w.Workspace}
	for _, c := range []struct {
		name      string
		workspace core.DecisionMode
		proposal  *core.InterviewModeProposal
		agreed    bool
		effective core.DecisionMode
	}{
		{"none set", "", nil, false, modeAsk},
		{"proposal not agreed", "", &core.InterviewModeProposal{Mode: modeProduct, Scope: core.InterviewModeWorkspace}, false, modeAsk},
		{"inherited auto", modeAuto, nil, false, modeAuto},
		{"crate over workspace", modeAuto, &core.InterviewModeProposal{Mode: modeAsk, Scope: core.InterviewModeCrate}, true, modeAsk},
		{"crate product", modeAuto, &core.InterviewModeProposal{Mode: modeProduct, Scope: core.InterviewModeCrate}, true, modeProduct},
		{"workspace product", modeAuto, &core.InterviewModeProposal{Mode: modeProduct, Scope: core.InterviewModeWorkspace}, true, modeProduct},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.workspace != "" {
				_, err := w.Backend.SetDecisionMode(w.person, workspace, c.workspace)
				requireOK(t, err)
			}
			interview := w.create(t, func(state *core.InterviewState) { state.ProposedMode = c.proposal })
			review := w.review(t, interview.ID)
			// The old draft always needs a person, and so does each choice that the
			// mode withholds.
			needed := map[core.DecisionMode][]string{modeAsk: {"architecture", "old", "standard"}, modeAuto: {"architecture", "old"}, modeProduct: {"old"}}[c.effective]
			for i := range needed {
				_, _, err := w.Backend.BuildInterview(w.person, w.request(t, review, c.agreed, slices.Delete(slices.Clone(needed), i, i+1)...))
				requireBuildRefusal(t, err, store.InterviewBuildDecisionReview, needed[i])
			}
			result := w.build(t, w.request(t, review, c.agreed, needed...))
			for id, decision := range w.decisions(t, review, result) {
				want := core.DecisionFactory
				if slices.Contains(needed, id) {
					want = core.DecisionHuman
				}
				if decision.OwnerKind != want || !decision.IsActive() {
					t.Fatalf("%s is owned by %s, want %s", id, decision.OwnerKind, want)
				}
			}
			stored, err := w.Backend.GetDecisionMode(w.person, workspace)
			requireOK(t, err)
			want := c.workspace
			if c.agreed && c.proposal.Scope == core.InterviewModeWorkspace {
				want = c.proposal.Mode
			}
			if got := stored.Mode; (got == nil) != (want == "") || got != nil && *got != want {
				t.Fatalf("workspace mode = %v, want %q", got, want)
			}
			if result.EffectiveMode != c.effective || (result.CrateID != "") != (c.agreed && c.proposal.Scope == core.InterviewModeCrate) {
				t.Fatalf("result = %+v", result)
			}
		})
	}
}

func requireBuildRefusal(t *testing.T, err error, code, localID string) {
	t.Helper()
	var invalid *store.InterviewBuildInvalidError
	if !errors.As(err, &invalid) || invalid.Code != code {
		t.Fatalf("err = %v, want code %s", err, code)
	}
	if localID != "" && !slices.ContainsFunc(invalid.Problems, func(p store.InterviewBuildProblem) bool { return p.LocalID == localID && p.Message != "" }) {
		t.Fatalf("problems = %+v, want one for %s", invalid.Problems, localID)
	}
}

// No mode lets the factory make a choice with an effect that needs a person, or
// one whose evidence is missing.
//
// case: req-factory-decisions REQ-3
// case: req-factory-decisions AC-3.1
func runInterviewBuildSafetyStops(t *testing.T, w interviewBuildCase) {
	for name, change := range map[string]func(*core.InterviewDecision){
		"requirement change": func(d *core.InterviewDecision) { d.Statement = "Change the requirement for orders." },
		"cost":               func(d *core.InterviewDecision) { d.Statement = "Buy a hosted list." },
		"data access":        func(d *core.InterviewDecision) { d.Statement = "Anyone can read the orders." },
		"irreversible":       func(d *core.InterviewDecision) { d.Statement = "Purge the first list." },
		"human decision":     func(d *core.InterviewDecision) { d.Statement = "Override DEC-1 for the list." },
		"stated effect":      func(d *core.InterviewDecision) { d.Effects.Cost = "Ten a month." },
		"partial claim":      func(d *core.InterviewDecision) { d.Effects.Cost = "None. No money is spent for root." },
		"no kind":            func(d *core.InterviewDecision) { d.Kind = "" },
		"no summary":         func(d *core.InterviewDecision) { d.Summary = " " },
		"no rationale":       func(d *core.InterviewDecision) { d.Rationale = "" },
		"no alternative":     func(d *core.InterviewDecision) { d.AlternativesRejected = "" },
		"no effects":         func(d *core.InterviewDecision) { d.Effects = nil },
		"one effect open":    func(d *core.InterviewDecision) { d.Effects.DataAccess = "" },
	} {
		t.Run(name, func(t *testing.T) {
			interview := w.create(t, func(state *core.InterviewState) {
				change(&state.Decisions[0])
				state.ProposedMode = &core.InterviewModeProposal{Mode: modeProduct, Scope: core.InterviewModeCrate}
			})
			review, before := w.review(t, interview.ID), w.footprint(t, interview.ID)
			_, _, err := w.Backend.BuildInterview(w.person, w.request(t, review, true, "old"))
			requireBuildRefusal(t, err, store.InterviewBuildDecisionReview, "standard")
			if after := w.footprint(t, interview.ID); after != before {
				t.Fatalf("a refused Build changed %+v to %+v", before, after)
			}
			// Product-only asks in product terms, and Ask adds the technical choice.
			shown := review.Decisions[0]
			if strings.Contains(shown.Proposed.Question, "Technical choice") || !strings.Contains(shown.Inherited.Question, "Technical choice") {
				t.Fatalf("questions = %+v", shown)
			}
			result := w.build(t, w.request(t, review, true, "old", "standard"))
			if owner := w.decisions(t, review, result)["standard"].OwnerKind; owner != core.DecisionHuman {
				t.Fatalf("owner = %s", owner)
			}
		})
	}
}

// case: req-product-level-work AC-2.1
// case: req-product-level-work AC-2.2
// case: req-factory-decisions AC-2.4
func runInterviewBuildApprovals(t *testing.T, w interviewBuildCase) {
	for _, c := range []struct {
		name          string
		mode          core.DecisionMode
		plan, merge   bool
		wantPlan      core.PlanState
		wantMergeGate bool
	}{
		{"product only", modeProduct, false, false, core.PlanNotRequired, false},
		{"product only with operator approvals", modeProduct, true, true, core.PlanNeeded, true},
		{"product only with its merge approval", modeProduct, false, true, core.PlanNotRequired, true},
		{"auto", modeAuto, false, false, core.PlanNotRequired, false},
		{"auto with operator approvals", modeAuto, true, true, core.PlanNeeded, true},
		{"auto with its plan approval", modeAuto, true, false, core.PlanNeeded, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			current, err := w.Backend.WorkspaceConfig(w.person)
			requireOK(t, err)
			settings, err := w.Backend.RuntimeConfig(w.person, w.Config)
			requireOK(t, err)
			// Ask asks for both, and the mode that the Build does not take holds
			// the opposite of the case's choices, so a Build that reads the wrong
			// mode fails.
			settings.Execution.MergeApproval, settings.Execution.DefaultPlanState = true, string(core.PlanNeeded)
			settings.Execution.AutoPlanApproval, settings.Execution.AutoMergeApproval = !c.plan, !c.merge
			settings.Execution.ProductOnlyPlanApproval, settings.Execution.ProductOnlyMergeApproval = !c.plan, !c.merge
			if c.mode == modeAuto {
				settings.Execution.AutoPlanApproval, settings.Execution.AutoMergeApproval = c.plan, c.merge
			} else {
				settings.Execution.ProductOnlyPlanApproval, settings.Execution.ProductOnlyMergeApproval = c.plan, c.merge
			}
			settings.RiskPolicy = &riskpolicy.Settings{Mode: riskpolicy.ModeEnforce}
			_, err = w.Backend.UpdateWorkspaceConfig(w.person, current.Version, settings)
			requireOK(t, err)
			interview := w.create(t, func(state *core.InterviewState) {
				state.ProposedMode = &core.InterviewModeProposal{Mode: c.mode, Scope: core.InterviewModeCrate}
			})
			review := w.review(t, interview.ID)
			request := w.request(t, review, true, "old", "architecture")
			result := w.build(t, request)
			task, err := w.Backend.GetTask(w.person, result.Tasks[0].TaskID)
			requireOK(t, err)
			if shown := *review.Tasks[0].Proposed; task.PlanState != c.wantPlan || task.MergeApproval != c.wantMergeGate || shown != (store.TaskApprovalDefaults{PlanState: c.wantPlan, MergeApproval: c.wantMergeGate}) {
				t.Fatalf("plan %s merge %v shown %+v", task.PlanState, task.MergeApproval, shown)
			}
			// The task freezes the workspace's own policy, so an enforced risk rule
			// still asks for its approvals with every gate off.
			if !task.SetupContract.Risk.Enforcing() || !reflect.DeepEqual(task.SetupContract.Risk.Tiers, riskpolicy.DefaultTable()) || !reflect.DeepEqual(core.JSONPayload(task.SetupContract), core.JSONPayload(request.Settings.FreezePolicy())) {
				t.Fatalf("policy = %+v", task.SetupContract)
			}
		})
	}
}

func runInterviewBuildRefusals(t *testing.T, w interviewBuildCase) {
	interview := w.create(t, func(state *core.InterviewState) {
		state.ProposedMode = &core.InterviewModeProposal{Mode: modeProduct, Scope: core.InterviewModeWorkspace}
	})
	other := w.create(t, nil)
	review, foreign, before := w.review(t, interview.ID), w.review(t, other.ID), w.footprint(t, interview.ID)
	for name, c := range map[string]struct {
		change func(*store.InterviewBuildRequest)
		want   error
		code   string
	}{
		"old revision":         {func(r *store.InterviewBuildRequest) { r.ExpectedRevision++ }, store.ErrInterviewBuildStale, ""},
		"other digest":         {func(r *store.InterviewBuildRequest) { r.ReviewDigest = foreign.ReviewDigest }, store.ErrInterviewBuildStale, ""},
		"other settings":       {func(r *store.InterviewBuildRequest) { r.ConfigVersion++ }, store.ErrInterviewBuildStale, ""},
		"requirement left out": {func(r *store.InterviewBuildRequest) { r.RequirementRefs = r.RequirementRefs[1:] }, nil, store.InterviewBuildBadReferences},
		"requirement twice": {func(r *store.InterviewBuildRequest) {
			r.RequirementRefs = append(r.RequirementRefs, r.RequirementRefs[0])
		}, nil, store.InterviewBuildBadReferences},
		"decision left out": {func(r *store.InterviewBuildRequest) { r.DecisionRefs = nil }, nil, store.InterviewBuildBadReferences},
		"foreign decision": {func(r *store.InterviewBuildRequest) {
			r.DecisionRefs = append(r.DecisionRefs[1:], foreign.Decisions[0].Ref)
		}, nil, store.InterviewBuildBadReferences},
		"unknown owned decision":  {func(r *store.InterviewBuildRequest) { r.HumanReviewedDecisionIDs = []string{"old", "none"} }, nil, store.InterviewBuildBadReferences},
		"owned decision twice":    {func(r *store.InterviewBuildRequest) { r.HumanReviewedDecisionIDs = []string{"old", "old"} }, nil, store.InterviewBuildBadReferences},
		"mode not reviewed":       {func(r *store.InterviewBuildRequest) { r.Mode.Mode = modeAuto }, nil, store.InterviewBuildBadMode},
		"scope not reviewed":      {func(r *store.InterviewBuildRequest) { r.Mode.Scope = core.InterviewModeCrate }, nil, store.InterviewBuildBadMode},
		"missing interview":       {func(r *store.InterviewBuildRequest) { r.InterviewID = "int_missing" }, store.ErrNotFound, ""},
		"no person":               {func(r *store.InterviewBuildRequest) { r.UserID = "" }, store.ErrInterviewBuildActor, ""},
		"another person's ID":     {func(r *store.InterviewBuildRequest) { r.UserID = "usr-other" }, store.ErrInterviewBuildActor, ""},
		"decision without review": {func(r *store.InterviewBuildRequest) { r.HumanReviewedDecisionIDs = nil }, nil, store.InterviewBuildDecisionReview},
	} {
		request := w.request(t, review, true, "old")
		c.change(&request)
		_, _, err := w.Backend.BuildInterview(w.person, request)
		if c.code != "" {
			requireBuildRefusal(t, err, c.code, "")
		} else if !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v, want %v", name, err, c.want)
		}
	}
	// A Companion and an agent are refused by their role, whatever the request says.
	for _, actor := range []store.Actor{core.CompanionActor("cmp-build", w.owner.ID, ""), {ID: store.UserActorID(w.owner.ID), Role: core.ActorAgent}} {
		if _, _, err := w.Backend.BuildInterview(store.WithActor(w.person, actor), w.request(t, review, true, "old")); !errors.Is(err, store.ErrInterviewBuildActor) {
			t.Errorf("%+v: err = %v", actor, err)
		}
	}
	// The write itself checks the role again, also when the route already did.
	for _, role := range []core.WorkspaceRole{core.WorkspaceRoleMaintainer, ""} {
		user, err := w.Backend.ProvisionIdentityUser(w.person, "build-"+string(role)+"x@example.test", "Builder")
		requireOK(t, err)
		_, err = w.Backend.GrantWorkspaceRole(w.person, user.Email, w.Workspace, core.WorkspaceRoleOperator)
		requireOK(t, err)
		if role != "" {
			_, err = w.Backend.GrantWorkspaceRole(w.person, user.Email, w.Workspace, role)
		} else {
			err = w.Backend.RevokeWorkspaceRole(w.person, user.ID, w.Workspace)
		}
		requireOK(t, err)
		request := w.request(t, review, true, "old")
		request.UserID = user.ID
		if _, _, err := w.Backend.BuildInterview(store.WithActor(w.person, store.Actor{ID: store.UserActorID(user.ID), Role: core.ActorUser}), request); !errors.Is(err, store.ErrInterviewBuildActor) {
			t.Errorf("role %q: err = %v", role, err)
		}
	}
	after := w.footprint(t, interview.ID)
	after.Events = before.Events // The role changes above have their own events.
	if after != before {
		t.Fatalf("refused Builds changed %+v to %+v", before, after)
	}

	// A draft that cannot be built names each problem.
	for name, c := range map[string]struct {
		localID string
		change  func(*core.InterviewState)
	}{
		"no requirement":     {"", func(s *core.InterviewState) { s.Requirements, s.Decisions = nil, nil }},
		"no repository":      {"", func(s *core.InterviewState) { s.Repository = "" }},
		"unknown repository": {"", func(s *core.InterviewState) { s.Repository = "elsewhere" }},
		"unlinked decision":  {"standard", func(s *core.InterviewState) { s.Decisions[0].RequirementIDs = nil }},
		"repeated decision": {"again", func(s *core.InterviewState) {
			again := s.Decisions[0]
			again.ID = "again"
			s.Decisions = append(s.Decisions, again)
		}},
		"half an architecture": {"architecture", func(s *core.InterviewState) { s.Decisions[1].RollbackPlan = "" }},
	} {
		draft := w.review(t, w.create(t, c.change).ID)
		_, _, err := w.Backend.BuildInterview(w.person, w.request(t, draft, false, "old", "standard", "architecture"))
		if len(draft.Problems) == 0 {
			t.Errorf("%s: the review shows no problem", name)
		}
		requireBuildRefusal(t, err, store.InterviewBuildNotReady, c.localID)
	}

	// A mode that changes after the review makes the review stale.
	request := w.request(t, review, true, "old")
	_, err := w.Backend.SetDecisionMode(w.person, store.DecisionModeTarget{Scope: store.DecisionModeWorkspace, ID: w.Workspace}, modeAuto)
	requireOK(t, err)
	if _, _, err := w.Backend.BuildInterview(w.person, request); !errors.Is(err, store.ErrInterviewBuildStale) {
		t.Fatalf("after a mode change: %v", err)
	}
	if _, err := w.Backend.GetInterviewBuild(w.person, interview.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("receipt of an interview that was not built: %v", err)
	}
}

// A person who takes an agent's decision owns it, and the record still says who
// wrote it.
//
// case: req-factory-decisions AC-4.1
func runInterviewBuildAuthors(t *testing.T, w interviewBuildCase) {
	interview := w.createAs(t, w.person, func(state *core.InterviewState) {
		state.ProposedMode = &core.InterviewModeProposal{Mode: modeProduct, Scope: core.InterviewModeCrate}
	})
	save := func(ctx context.Context, revision int64, change func(*core.InterviewState)) {
		t.Helper()
		state := BuildableInterviewState()
		state.ProposedMode = &core.InterviewModeProposal{Mode: modeProduct, Scope: core.InterviewModeCrate}
		change(&state)
		saved, err := w.Backend.SaveInterview(ctx, interview.ID, revision, state)
		requireOK(t, err)
		read, err := w.Backend.GetInterview(w.person, interview.ID)
		requireOK(t, err)
		if !reflect.DeepEqual(read, saved) {
			t.Fatalf("read %+v, want %+v", read, saved)
		}
	}
	// The Companion changes one decision and only repeats the others. The person
	// then edits that one, which does not make it theirs from the start.
	save(w.agent(), 1, func(state *core.InterviewState) { state.Decisions[2].Statement = "Name each order with a letter." })
	save(w.person, 2, func(state *core.InterviewState) { state.Decisions[2].Statement = "Name each order with a word." })
	review := w.review(t, interview.ID)
	// The mode and the evidence permit both of the person's own choices. The
	// factory still cannot take one, because the record would then lose its author.
	before := w.footprint(t, interview.ID)
	for id, owned := range map[string][]string{"standard": {"old", "architecture"}, "architecture": {"old", "standard"}} {
		for _, agreed := range []bool{true, false} {
			_, _, err := w.Backend.BuildInterview(w.person, w.request(t, review, agreed, owned...))
			requireBuildRefusal(t, err, store.InterviewBuildDecisionReview, id)
		}
	}
	if after := w.footprint(t, interview.ID); after != before {
		t.Fatalf("refused Builds changed %+v to %+v", before, after)
	}
	result := w.build(t, w.request(t, review, true, "standard", "architecture", "old"))
	decisions := w.decisions(t, review, result)
	for id, author := range map[string]core.DecisionParty{"standard": core.DecisionHuman, "architecture": core.DecisionHuman, "old": core.DecisionFactory} {
		decision := decisions[id]
		adopted := decision.AdoptedBy == store.UserActorID(w.owner.ID) && !decision.AdoptedAt.IsZero()
		if decision.AuthorKind != author || decision.OwnerKind != core.DecisionHuman || decision.ConfirmedBy != store.UserActorID(w.owner.ID) || adopted != (author == core.DecisionFactory) {
			t.Fatalf("%s = %+v", id, decision)
		}
	}
	events, err := w.WorkspaceEvents(w.person, "decision.")
	requireOK(t, err)
	kinds := map[string]int{}
	for _, event := range events {
		kinds[event.Kind]++
	}
	if want := map[string]int{"decision.proposed": 3, "decision.confirmed": 3, store.DecisionAdoptedEvent: 1}; !reflect.DeepEqual(kinds, want) {
		t.Fatalf("decision events = %v, want %v", kinds, want)
	}
}

// A failure after any step leaves nothing, and the same request then builds.
func runInterviewBuildRollback(t *testing.T, w interviewBuildCase) {
	interview := w.create(t, func(state *core.InterviewState) {
		state.ProposedMode = &core.InterviewModeProposal{Mode: modeProduct, Scope: core.InterviewModeWorkspace}
	})
	request, before := w.request(t, w.review(t, interview.ID), true, "old"), w.footprint(t, interview.ID)
	injected := errors.New("injected failure")
	for _, step := range []string{"requirements", "mode", "decisions", "tasks", "receipt"} {
		reached := false
		ctx := store.WithInterviewBuildFault(w.person, func(at string) error {
			if at != step {
				return nil
			}
			reached = true
			return injected
		})
		if _, _, err := w.Backend.BuildInterview(ctx, request); !errors.Is(err, injected) || !reached {
			t.Fatalf("%s: reached=%v err=%v", step, reached, err)
		}
		if after := w.footprint(t, interview.ID); after != before {
			t.Fatalf("a failure after %s changed %+v to %+v", step, before, after)
		}
	}
	if result := w.build(t, request); len(result.Tasks) != 2 {
		t.Fatalf("result = %+v", result)
	}
}

func runInterviewBuildRepeats(t *testing.T, w interviewBuildCase) {
	interview := w.create(t, nil)
	review := w.review(t, interview.ID)
	request := w.request(t, review, false, "old", "standard", "architecture")
	results := make([]store.InterviewBuildResult, 6)
	replays := make([]bool, len(results))
	failures := make([]error, len(results))
	calls := make([]func(), len(results))
	for i := range results {
		calls[i] = func() { results[i], replays[i], failures[i] = w.Backend.BuildInterview(w.person, request) }
	}
	together(calls...)
	first := 0
	for i := range results {
		requireOK(t, failures[i])
		if !replays[i] {
			first++
		}
		if !reflect.DeepEqual(core.JSONPayload(results[i]), core.JSONPayload(results[0])) {
			t.Fatalf("answers differ: %+v and %+v", results[i], results[0])
		}
	}
	if first != 1 {
		t.Fatalf("%d requests built the interview, want 1", first)
	}
	stored, err := w.Backend.GetInterviewBuild(w.person, interview.ID)
	requireOK(t, err)
	if !reflect.DeepEqual(core.JSONPayload(stored), core.JSONPayload(results[0])) {
		t.Fatalf("receipt = %+v, want %+v", stored, results[0])
	}
	before := w.footprint(t, interview.ID)
	if before.Tasks != 2 || before.Requirements != 4 || before.Decisions != 3 {
		t.Fatalf("footprint = %+v", before)
	}
	// The order of a list does not make another request, and other content does.
	slices.Reverse(request.RequirementRefs)
	if _, replayed, err := w.Backend.BuildInterview(w.person, request); err != nil || !replayed {
		t.Fatalf("replayed=%v err=%v", replayed, err)
	}
	request.HumanReviewedDecisionIDs = []string{"old"}
	if _, _, err := w.Backend.BuildInterview(w.person, request); !errors.Is(err, store.ErrInterviewBuilt) {
		t.Fatalf("another request: %v", err)
	}
	if _, err := w.Backend.SaveInterview(w.person, interview.ID, 1, BuildableInterviewState()); !errors.Is(err, store.ErrInterviewBuilt) {
		t.Fatalf("a save after the Build: %v", err)
	}
	if after := w.footprint(t, interview.ID); after != before {
		t.Fatalf("repeats changed %+v to %+v", before, after)
	}
	if w.ReopenVerification != nil {
		reopened, err := w.ReopenVerification(t).GetInterviewBuild(w.person, interview.ID)
		requireOK(t, err)
		if !reflect.DeepEqual(core.JSONPayload(reopened), core.JSONPayload(stored)) {
			t.Fatalf("after a restart: %+v", reopened)
		}
	}
}

// together runs every call at the same time and waits for all of them.
func together(calls ...func()) {
	var group sync.WaitGroup
	for _, call := range calls {
		group.Add(1)
		go func() { defer group.Done(); call() }()
	}
	group.Wait()
}

// A save and a Build of one revision never both succeed.
func runInterviewBuildSaveRace(t *testing.T, w interviewBuildCase) {
	for range 4 {
		interview := w.create(t, nil)
		request, before := w.request(t, w.review(t, interview.ID), false, "old", "standard", "architecture"), w.footprint(t, interview.ID)
		var saveErr, buildErr error
		together(
			func() {
				_, saveErr = w.Backend.SaveInterview(w.person, interview.ID, 1, BuildableInterviewState())
			},
			func() { _, _, buildErr = w.Backend.BuildInterview(w.person, request) },
		)
		after := w.footprint(t, interview.ID)
		switch {
		case saveErr == nil && errors.Is(buildErr, store.ErrInterviewBuildStale):
			if after.Tasks != before.Tasks || after.Requirements != before.Requirements || after.Revision != 2 {
				t.Fatalf("the refused Build changed %+v to %+v", before, after)
			}
		case buildErr == nil && errors.Is(saveErr, store.ErrInterviewBuilt):
			if after.Tasks != before.Tasks+2 || after.Requirements != before.Requirements+4 || after.Revision != 1 {
				t.Fatalf("the Build changed %+v to %+v", before, after)
			}
		default:
			t.Fatalf("save err=%v, Build err=%v", saveErr, buildErr)
		}
	}
}
