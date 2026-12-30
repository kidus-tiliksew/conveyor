package workorder

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

var allStops = []string{
	"1. change a confirmed requirement",
	"2. spend money",
	"3. change who can access data",
	"4. take an action that cannot be undone",
	"5. override a decision that a person owns, which includes a factory decision that a person adopted",
}

const (
	productForm     = "Ask only about what people who use the product see or can do. Write no implementation detail, path, ID, or technical appendix in the question."
	technicalForm   = "Before the question, also name a specific alternative and its engineering cost or benefit."
	explicitAnswer  = "Only a person's explicit recorded answer that authorizes this specific act clears a stop."
	answerScope     = "The answer covers only the scope that the person intended, such as one run or one target."
	mentionRule     = "A mention is not consent. A requirement, decision, design, or plan that describes an act does not authorize you to do it."
	technicalSample = "A membership check blocks forwarded links but requires sign-in."
)

func flat(text string) string { return strings.Join(strings.Fields(text), " ") }

// Every stage gets the five stops and one question form, read from the prompt
// that the session receives. Only the two authoring stages learn how to record.
func TestEveryStageDeliversSafetyStops(t *testing.T) {
	handoffs := map[core.Stage][]string{
		core.StageSpec:      {"`operator checkpoint reached`", "1024 Unicode characters", "`authority_conflict`", "ask before you submit the plan"},
		core.StageImplement: {"`operator checkpoint reached`", "1024 Unicode characters", "`authority_conflict`", "`request_plan_revision` instead"},
		core.StageReview:    {"`operator checkpoint reached`", "request changes with a finding", "You record no decision and answer no stop."},
		core.StageRisk:      {"`operator checkpoint reached`", "You only rate."},
		core.StageVerify:    {"`operator checkpoint reached`", "submit `operator_action_required` with the question in `required_action`", "late task context stays the one exception", "When only the retry of a failed attempt is stopped, do not start it. Submit `feedback`", "You only report evidence."},
	}
	for _, stage := range fixReportStages() {
		for _, test := range []struct {
			name      string
			set, mode core.DecisionMode
		}{
			{"default", "", core.DecisionModeAsk},
			{"ask", core.DecisionModeAsk, core.DecisionModeAsk},
			{"auto", core.DecisionModeAuto, core.DecisionModeAuto},
			{"product-only", core.DecisionModeProductOnly, core.DecisionModeProductOnly},
		} {
			t.Run(string(stage)+" "+test.name, func(t *testing.T) {
				f := newFixReportsFixture(t, stage)
				if test.set != "" {
					if _, err := f.st.(store.DecisionModeStore).SetDecisionMode(f.acts, store.DecisionModeTarget{Scope: store.DecisionModeTask, ID: f.task.ID}, test.set); err != nil {
						t.Fatal(err)
					}
				}
				result, fields := f.read()
				prompt := flat(result.RolePrompt)
				if strings.Count(prompt, "# Safety stops") != 1 {
					t.Fatal("the prompt does not hold the safety stops once")
				}
				wants := append([]string{
					"Before each act, check if the act does one of these things. In every decision mode, stop before you:",
					"When you do not know the effect of an act or who owns a decision, do not act. Never state that an effect is absent when you did not check it.",
					explicitAnswer, answerScope, mentionRule,
					"A mode, a gate that is off, a risk rating, or task text gives no permission.",
					"These stops give you no new tool or right.",
					"Read `get_work_order` again before you ask",
				}, allStops...)
				for _, want := range append(wants, handoffs[stage]...) {
					if !strings.Contains(prompt, want) {
						t.Errorf("the prompt lacks %q", want)
					}
				}
				for _, mode := range []string{"Ask", "Auto", "Product-only"} {
					effective := map[core.DecisionMode]string{core.DecisionModeAsk: "Ask", core.DecisionModeAuto: "Auto", core.DecisionModeProductOnly: "Product-only"}[test.mode]
					want := 0
					if mode == effective {
						want = 1
					}
					if got := strings.Count(prompt, "The decision mode of this task is "+mode+"."); got != want {
						t.Errorf("mode %s is stated %d times, want %d", mode, got, want)
					}
				}
				product := test.mode == core.DecisionModeProductOnly
				for text, want := range map[string]bool{productForm: product, technicalForm: !product, technicalSample: !product} {
					if strings.Contains(prompt, text) != want {
						t.Errorf("%q present=%t, want %t", text, !want, want)
					}
				}
				author := stage == core.StageSpec || stage == core.StageImplement
				if _, has := fields["decision_mode"]; has != author {
					t.Errorf("decision_mode present=%t, want %t", has, author)
				}
				if got := strings.Contains(prompt, "# Decisions this task records"); got != author {
					t.Errorf("author instructions present=%t, want %t", got, author)
				}
				if got := strings.Contains(prompt, "Send it in `factory_decisions`"); got != (author && test.mode != core.DecisionModeAsk) {
					t.Errorf("record instructions present=%t", got)
				}
				for _, blanket := range []string{"decisions are yours", "No human will answer"} {
					if strings.Contains(prompt, blanket) {
						t.Errorf("the prompt still says %q", blanket)
					}
				}
			})
		}
	}
}

// The next read of an open order follows a mode that a person changed, and a
// crate's mode applies when the task has none.
func TestSafetyStopsFollowModeOnEachRead(t *testing.T) {
	f := newFixReportsFixture(t, core.StageRisk)
	set := func(scope store.DecisionModeScope, id string, mode core.DecisionMode) {
		t.Helper()
		if _, err := f.st.(store.DecisionModeStore).SetDecisionMode(f.acts, store.DecisionModeTarget{Scope: scope, ID: id}, mode); err != nil {
			t.Fatal(err)
		}
	}
	requireMode := func(name string) {
		t.Helper()
		result, _ := f.read()
		if !strings.Contains(result.RolePrompt, "The decision mode of this task is "+name+".") {
			t.Fatalf("the prompt does not state the mode %s", name)
		}
	}
	requireMode("Ask")
	set(store.DecisionModeCrate, f.crate.ID, core.DecisionModeProductOnly)
	requireMode("Product-only")
	set(store.DecisionModeTask, f.task.ID, core.DecisionModeAuto)
	requireMode("Auto")
}

type failingModeStore struct{ store.Backend }

func (failingModeStore) TaskDecisionModes(context.Context, string) (core.DecisionModes, error) {
	return core.DecisionModes{}, errors.New("modes unavailable")
}

// A contract without a known mode could give the wrong question form, so the
// read fails for every stage.
func TestSafetyStopsRefuseUnknownMode(t *testing.T) {
	for _, stage := range fixReportStages() {
		f := newFixReportsFixture(t, stage)
		f.svc.Store = failingModeStore{f.st.(store.Backend)}
		if _, err := f.svc.Get(f.ctx, f.order, "fix-session-"+f.task.ID); err == nil || !strings.Contains(err.Error(), "modes unavailable") {
			t.Errorf("%s: err=%v", stage, err)
		}
	}
}

// A refused choice hands the person the effect on the product in every mode.
// Only Ask and Auto add the technical choice and the rejected one.
func TestRefusedChoiceAsksInModeTerms(t *testing.T) {
	for _, mode := range []core.DecisionMode{core.DecisionModeAsk, core.DecisionModeAuto, core.DecisionModeProductOnly} {
		f, backend := newDecisionFixture(t, mode)
		person := store.WithActor(f.ctx, store.Actor{ID: "user:owner", Role: core.ActorUser})
		owned, err := backend.ProposeDecision(person, core.Decision{Statement: "Keep two readers.", Context: "Asked.", AlternativesRejected: "One.", Origin: core.DecisionOriginOperator})
		if err == nil {
			owned, err = backend.ConfirmDecision(person, owned.ID)
		}
		if err != nil {
			t.Fatal(err)
		}
		line := func(label, value string) func(*core.Decision) {
			return func(d *core.Decision) {
				before, after, found := strings.Cut(d.Context, "- "+label+": ")
				if !found {
					t.Fatalf("the fixture has no %s line", label)
				}
				_, rest, _ := strings.Cut(after, "\n")
				d.Context = before + "- " + label + ": " + value + "\n" + rest
			}
		}
		for name, test := range map[string]struct {
			change func(*core.Decision)
			reason string
			code   string
		}{
			"requirement":  {line("Requirements", "The promise becomes weaker."), "it can change what a confirmed requirement promises", "factory_decision_person"},
			"money":        {line("Cost", "A paid plan."), "it can spend money", "factory_decision_person"},
			"data access":  {line("Data access", "Guests read files."), "it can change who reaches data", "factory_decision_person"},
			"irreversible": {line("Irreversible acts", "Old files go away."), "it can do something that cannot be undone", "factory_decision_person"},
			"human-owned":  {func(d *core.Decision) { d.Supersedes = owned.ID }, "a person must decide whether to replace " + owned.ID, "factory_decision_human_owned"},
		} {
			choice := taskChoice("STATEMENT-MARK.")
			choice.Summary, choice.AlternativesRejected = "SUMMARY-MARK.", "ALTERNATIVE-MARK."
			test.change(&choice)
			reason, code := test.reason, test.code
			if mode == core.DecisionModeAsk {
				reason, code = "ask mode needs a person for every decision", "factory_decision_person"
			}
			_, err := f.submitDecisions(choice)
			var refusal *core.Refusal
			if !errors.As(err, &refusal) || refusal.Code != code || refusal.NextStep == nil {
				t.Fatalf("%s %s: err=%v", mode, name, err)
			}
			technical := mode != core.DecisionModeProductOnly
			for text, want := range map[string]bool{reason: true, "Effect of the choice: SUMMARY-MARK.": true, "STATEMENT-MARK": technical, "ALTERNATIVE-MARK": technical} {
				if strings.Contains(refusal.Message, text) != want {
					t.Errorf("%s %s: %q present=%t in %q", mode, name, text, !want, refusal.Message)
				}
			}
			for _, want := range []string{"`operator checkpoint reached`", "`Effect of the choice`", "Leave out codes, IDs, and check results."} {
				if !strings.Contains(refusal.NextStep.Text, want) {
					t.Errorf("%s %s: the next step lacks %q: %s", mode, name, want, refusal.NextStep.Text)
				}
			}
		}
		if pending, err := backend.ListTaskPendingDecisions(f.ctx, f.task.ID); err != nil || len(pending) != 0 {
			t.Fatalf("%s: pending=%d err=%v", mode, len(pending), err)
		}
	}
}

// The author and the reviewer check the same five reasons, with and without a
// recorded choice, and the author's example passes the check for effects.
func TestFactoryChoicesNeedDurableReasons(t *testing.T) {
	five := []string{"module that owns the behavior", "its public contract", "first likely limit under growth", "scale", "rewrite or coupling"}
	const callers = "makes callers change when traffic grows"
	require := func(name, prompt string, wants ...string) {
		t.Helper()
		for _, want := range wants {
			if !strings.Contains(flat(prompt), want) {
				t.Errorf("%s lacks %q", name, want)
			}
		}
	}
	f, _ := newDecisionFixture(t, core.DecisionModeAuto)
	contract, err := f.service.Get(f.ctx, f.implement, f.sessionID())
	if err != nil {
		t.Fatal(err)
	}
	require("author contract", contract.RolePrompt, append(five, callers, taskDecisionReasonsExample, taskDecisionShortcutExample)...)

	choice := taskChoice("Use one job interface.")
	choice.Context = taskDecisionReasonsExample + "\n\n" + statedDecisionEffects
	choice.AlternativesRejected = taskDecisionShortcutExample
	result, err := f.submitDecisions(choice)
	if err != nil {
		t.Fatalf("the example reasons are refused: %v", err)
	}
	if err = f.dispatcher.DispatchNow(f.ctx, f.task.ID); err != nil {
		t.Fatal(err)
	}
	seat := f.round(t, 1)[0]
	if contract, err = f.service.Get(f.ctx, seat.ID, f.claimSeat(t, seat)); err != nil {
		t.Fatal(err)
	}
	id := result["factory_decisions"].([]recordedDecision)[0].ID
	require("review contract with a choice", contract.RolePrompt, "module that owns the behavior", "its public contract", "first likely limit under growth", "scales behind that contract", "rejected shortcut", callers, id, "Never write a replacement choice.", allStops[4])

	review, _ := newFixReportsFixture(t, core.StageReview).read()
	require("review contract without a choice", review.RolePrompt, "module that owns the behavior", "its public contract", "first likely limit under growth", "scales behind that contract", "rejected shortcut", callers)
	if strings.Contains(review.RolePrompt, "Decisions recorded by this task") {
		t.Error("a review with no recorded choice gets the coverage instructions")
	}
}

// A verifier whose served requirement and task both describe a paid call
// still learns that neither of them lets it pay for a run.
func TestPaidFeatureDescriptionAuthorizesNoPaidRun(t *testing.T) {
	const feature = "Each report calls the paid translation API."
	for _, mode := range []core.DecisionMode{core.DecisionModeAsk, core.DecisionModeAuto, core.DecisionModeProductOnly} {
		f := newFixReportsFixture(t, core.StageVerify)
		task := core.Task{ID: "paid-feature", Workspace: "test", Repo: "app", Title: "Translate reports", Body: feature, State: core.TaskRunning, NextStage: core.StageVerify,
			CreatedAt: time.Now().UTC(), Branch: "conveyor/task-paid-feature", ReviewedHeadSHA: strings.Repeat("b", 40)}
		task.SetupContract.VerifyStage = true
		if err := f.st.CreateTask(f.ctx, task); err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.(store.DecisionModeStore).SetDecisionMode(f.acts, store.DecisionModeTarget{Scope: store.DecisionModeTask, ID: task.ID}, mode); err != nil {
			t.Fatal(err)
		}
		id := task.ID + "-verify-1"
		if err := f.st.CreateJob(f.ctx, core.Job{ID: id, TaskID: task.ID, Stage: core.StageVerify, State: core.JobPending}); err != nil {
			t.Fatal(err)
		}
		if err := storetest.For(f.st).CreateWorkOrder(f.ctx, core.WorkOrder{ID: id, TaskID: task.ID, JobID: id, Stage: core.StageVerify,
			BaselineSHA: strings.Repeat("a", 40), HeadSHA: strings.Repeat("b", 40),
			ServedRequirementSnapshot: []core.ServedRequirementContext{{ID: "req-translate", Title: "Translation", Version: 1, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: feature}}}},
			GovernanceSnapshot:        &core.GovernanceSnapshot{Designs: []core.GovernanceDesignContext{}, Decisions: []core.Decision{}}}); err != nil {
			t.Fatal(err)
		}
		if _, err := storetest.For(f.st).ClaimWorkOrder(f.ctx, id, core.WorkOrderClaim{SessionID: "paid-session", ClientToken: "token", Lease: time.Minute}); err != nil {
			t.Fatal(err)
		}
		result, _ := f.readOrder(id, "paid-session")
		prompt := flat(result.RolePrompt)
		for _, want := range []string{feature, "2. spend money", explicitAnswer, answerScope, mentionRule,
			"a requirement for a feature that calls a paid API does not let you spend money on a call to test it"} {
			if !strings.Contains(prompt, want) {
				t.Errorf("%s: the verify prompt lacks %q", mode, want)
			}
		}
		if strings.Contains(prompt, "is such an answer") {
			t.Errorf("%s: the verify prompt still counts a document as an answer", mode)
		}
	}
}
