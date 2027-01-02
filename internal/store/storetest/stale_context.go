package storetest

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// runStaleContext proves that each backend saves a task's document and
// decision versions when the task gains them, derives stale context from the
// committed authority on every read, ends detection at the first delivery
// claim, refuses that claim only under the workspace block policy, and lets a
// person clear the flag once.
func runStaleContext(t *testing.T, x Fixture) {
	t.Run("DocumentVersionAndRetirement", func(t *testing.T) { runStaleContextDocuments(t, x) })
	t.Run("DecisionSupersession", func(t *testing.T) { runStaleContextDecisions(t, x) })
	t.Run("PolicyAndClaims", func(t *testing.T) { runStaleContextClaims(t, x) })
	t.Run("PlanReplacement", func(t *testing.T) { runStaleContextPlanReplacement(t, x) })
	t.Run("DecisionSources", func(t *testing.T) { runStaleContextDecisionSources(t, x) })
	t.Run("ExpiredDeliveryClaim", func(t *testing.T) { runStaleContextExpiredClaim(t, x) })
	t.Run("ConcurrentClaims", func(t *testing.T) { runStaleContextConcurrentClaims(t, x) })
	t.Run("AcknowledgedSources", func(t *testing.T) { runStaleContextAcknowledgedSources(t, x) })
	t.Run("EditedSources", func(t *testing.T) { runStaleContextEditedSources(t, x) })
}

// runStaleContextEditedSources proves that a task edit moves the decision
// sources: an added citation is saved, a removed one is dropped, a changed
// repository or declared path drops a decision that only that scope selected,
// and an edit that changes none of them keeps the drift the task shows.
func runStaleContextEditedSources(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	text := func(value string) *string { return &value }
	edit := func(taskID string, request store.EditTaskRequest) {
		t.Helper()
		request.TaskID, request.RequestID, request.Reason = taskID, "stale-edit-"+core.NewTaskID(), "Adjust the task before work starts."
		_, err := st.EditTaskCommand(ctx, request)
		requireOK(t, err)
	}
	newTask := func(body string) string {
		t.Helper()
		id := createTask(t, st, ctx, x.Workspace, core.TaskQueued, core.StageTriage)
		if body != "" {
			edit(id, store.EditTaskRequest{Body: text(body)})
		}
		return id
	}
	added := confirmedDecision(t, st, ctx, "Stale edit added citation.", "")
	removed := confirmedDecision(t, st, ctx, "Stale edit removed citation.", "")
	kept := confirmedDecision(t, st, ctx, "Stale edit kept citation.", "")
	pathDecision, err := st.ProposeDecision(ctx, core.Decision{Statement: "Stale edit path scope.", Summary: "Stale edit path scope.", Context: "Fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator,
		Governs: []core.GovernedScope{{Repository: "conveyor", Paths: []string{"internal/staleedit/**"}}}})
	requireOK(t, err)
	pathDecision, err = st.ConfirmDecision(ctx, pathDecision.ID)
	requireOK(t, err)

	// An added citation is saved, so replacing it marks the task.
	citing := newTask("Start.")
	edit(citing, store.EditTaskRequest{Body: text("Follow " + added.ID + ".")})
	if got := decisionPinSources(t, x, citing)[added.ID]; !reflect.DeepEqual(got, []string{store.StaleSourceText}) {
		t.Fatalf("added citation sources = %v", got)
	}
	addedSuccessor := confirmedDecision(t, st, ctx, "Stale edit replaces the added citation.", added.ID)
	requireStaleChanges(t, x, "after replacing an added citation", citing, []core.StaleContextChange{{Kind: core.StaleContextDecision, ID: added.ID, SupersededBy: addedSuccessor.ID, Reason: core.StaleContextReasonSuperseded}})

	// A removed citation is dropped, so replacing it marks nothing.
	uncited := newTask("Follow " + removed.ID + ".")
	edit(uncited, store.EditTaskRequest{Body: text("No citation.")})
	if _, ok := decisionPinSources(t, x, uncited)[removed.ID]; ok {
		t.Fatal("a removed citation is still saved")
	}
	confirmedDecision(t, st, ctx, "Stale edit replaces the removed citation.", removed.ID)
	requireStaleChanges(t, x, "after replacing a removed citation", uncited, nil)

	// A declared path selects the path decision. Changing the path or the
	// repository drops it.
	for _, change := range []store.EditTaskRequest{{Body: text("Touches nothing now.")}, {Repo: text("app"), RepoBaseBranch: "main"}} {
		scoped := newTask("Touches `internal/staleedit/handler.go`.")
		if got := decisionPinSources(t, x, scoped)[pathDecision.ID]; !reflect.DeepEqual(got, []string{store.StaleSourceScope}) {
			t.Fatalf("path scope sources = %v", got)
		}
		edit(scoped, change)
		if _, ok := decisionPinSources(t, x, scoped)[pathDecision.ID]; ok {
			t.Fatalf("an edit %+v kept the path decision", change)
		}
	}

	// An edit that keeps the citation keeps the drift.
	drifted := newTask("Follow " + kept.ID + ".")
	keptSuccessor := confirmedDecision(t, st, ctx, "Stale edit replaces the kept citation.", kept.ID)
	want := []core.StaleContextChange{{Kind: core.StaleContextDecision, ID: kept.ID, SupersededBy: keptSuccessor.ID, Reason: core.StaleContextReasonSuperseded}}
	requireStaleChanges(t, x, "before an unrelated edit", drifted, want)
	edit(drifted, store.EditTaskRequest{Title: text("A new title"), Body: text("Follow " + kept.ID + " and keep going.")})
	requireStaleChanges(t, x, "after an unrelated edit", drifted, want)
}

// runStaleContextAcknowledgedSources proves that accepting a new design
// version moves the decision sources to that version's citations: a decision
// only the old version cited is dropped, a new citation is added, and a
// citation both versions share stays.
func runStaleContextAcknowledgedSources(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	removed := confirmedDecision(t, st, ctx, "Stale ack only in version one.", "")
	added := confirmedDecision(t, st, ctx, "Stale ack only in version two.", "")
	shared := confirmedDecision(t, st, ctx, "Stale ack in both versions.", "")
	design := staleSourceDesign(t, x, "ack", removed.ID, shared.ID)
	task := newAggregateTask(t, x)
	_, err := st.UpdateTaskContext(ctx, task.ID, store.TaskContextChange{Add: store.TaskContextInput{DesignIDs: []string{design}}})
	requireOK(t, err)
	source := []string{store.StaleSourceDesignPrefix + design}
	if got := decisionPinSources(t, x, task.ID); !reflect.DeepEqual(got, map[string][]string{removed.ID: source, shared.ID: source}) {
		t.Fatalf("decision sources before acknowledgement = %v", got)
	}
	_, err = st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: design, Content: claimPinDesignContent("ack", 2) + "\nFollow " + added.ID + " and " + shared.ID + ".\n", Origin: core.SystemDesignOriginOperator})
	requireOK(t, err)
	claimPinConfirm(t, x, design, 2)
	stale := requireStaleChanges(t, x, "after version two", task.ID, []core.StaleContextChange{{Kind: core.StaleContextSystemDesign, ID: design, PinnedVersion: 1, CurrentVersion: 2, Reason: core.StaleContextReasonNewVersion}})
	result, err := st.AcknowledgeStaleContext(ctx, task.ID, stale.Revision)
	requireOK(t, err)
	want := map[string][]string{added.ID: source, shared.ID: source}
	if got := decisionPinSources(t, x, task.ID); !reflect.DeepEqual(got, want) {
		t.Fatalf("decision sources after acknowledgement = %v, want %v", got, want)
	}
	recorded := map[string]bool{}
	for _, pin := range result.After {
		recorded[pin.ID] = true
	}
	if recorded[removed.ID] || !recorded[added.ID] || !recorded[shared.ID] {
		t.Fatalf("the acknowledgement records %+v", result.After)
	}
	confirmedDecision(t, st, ctx, "Stale ack replaces the dropped decision.", removed.ID)
	requireStaleChanges(t, x, "after replacing the dropped decision", task.ID, nil)
	successor := confirmedDecision(t, st, ctx, "Stale ack replaces the new citation.", added.ID)
	requireStaleChanges(t, x, "after replacing the new citation", task.ID, []core.StaleContextChange{{Kind: core.StaleContextDecision, ID: added.ID, SupersededBy: successor.ID, Reason: core.StaleContextReasonSuperseded}})
}

// staleSourceDesign creates a confirmed design whose text cites the named
// decisions. It governs a repository no fixture task uses.
func staleSourceDesign(t *testing.T, x Fixture, name string, cited ...string) string {
	t.Helper()
	id := "stale-source-" + name + "-" + strings.ToLower(fixtureTaskID())
	content := claimPinDesignContent(name, 1) + "\nFollow " + strings.Join(cited, " and ") + ".\n"
	document, version, err := x.Backend.CreateSystemDesign(x.Context, core.SystemDesign{ID: id, Title: "Stale source " + name, Category: "Component design"},
		core.SystemDesignVersion{Content: content, Origin: core.SystemDesignOriginOperator})
	requireOK(t, err)
	_, _, err = x.Backend.ConfirmSystemDesignVersion(x.Context, document.ID, version.Version, 0)
	requireOK(t, err)
	return id
}

func decisionPinSources(t *testing.T, x Fixture, taskID string) map[string][]string {
	t.Helper()
	pins, err := x.Backend.StaleContextPins(x.Context, taskID)
	requireOK(t, err)
	out := map[string][]string{}
	for _, pin := range pins {
		if pin.Kind == core.StaleContextDecision {
			out[pin.ID] = pin.Sources
		}
	}
	return out
}

// runStaleContextDecisionSources proves that a decision pin lasts while any
// source holds it: a detached design drops the decisions only it cited, a
// citation the task text shares stays, and a new plan version drops the
// decisions that only the earlier plan cited.
func runStaleContextDecisionSources(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	onlyDesign := confirmedDecision(t, st, ctx, "Stale source only in the design.", "")
	shared := confirmedDecision(t, st, ctx, "Stale source shared.", "")
	onlyPlan := confirmedDecision(t, st, ctx, "Stale source only in the plan.", "")
	design := staleSourceDesign(t, x, "design", onlyDesign.ID, shared.ID)
	id := fixtureTaskID()
	task := core.Task{ID: id, Workspace: x.Workspace, Repo: "conveyor", Title: id, Body: "Keep " + shared.ID + ".", BaseBranch: "main", Branch: "conveyor/task-" + id,
		State: core.TaskQueued, NextStage: core.StageImplement, CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}
	requireOK(t, st.CreateTask(ctx, task))
	_, err := st.UpdateTaskContext(ctx, id, store.TaskContextChange{Add: store.TaskContextInput{DesignIDs: []string{design}}})
	requireOK(t, err)
	want := map[string][]string{onlyDesign.ID: {store.StaleSourceDesignPrefix + design}, shared.ID: {store.StaleSourceDesignPrefix + design, store.StaleSourceText}}
	if got := decisionPinSources(t, x, id); !reflect.DeepEqual(got, want) {
		t.Fatalf("decision sources after attachment = %v, want %v", got, want)
	}
	_, err = st.CreateSpecVersion(ctx, core.SpecVersion{TaskID: id, Content: "## Approach\nFollow " + onlyPlan.ID + ".", Acceptance: json.RawMessage(`[]`), Decomposition: json.RawMessage(`[]`), Origin: core.PlanOriginPlanOrder})
	requireOK(t, err)
	if got := decisionPinSources(t, x, id)[onlyPlan.ID]; !reflect.DeepEqual(got, []string{store.StaleSourcePlan}) {
		t.Fatalf("plan source = %v", got)
	}

	// Detaching the design drops the decision that only it cited and keeps the
	// one the task text also cites. A replacement of the dropped decision then
	// marks nothing.
	_, err = st.UpdateTaskContext(ctx, id, store.TaskContextChange{Remove: store.TaskContextInput{DesignIDs: []string{design}}})
	requireOK(t, err)
	want = map[string][]string{shared.ID: {store.StaleSourceText}, onlyPlan.ID: {store.StaleSourcePlan}}
	if got := decisionPinSources(t, x, id); !reflect.DeepEqual(got, want) {
		t.Fatalf("decision sources after detaching = %v, want %v", got, want)
	}
	confirmedDecision(t, st, ctx, "Stale source replaces the design-only decision.", onlyDesign.ID)
	requireStaleChanges(t, x, "after replacing a dropped decision", id, nil)

	// A new plan version that no longer cites a decision drops it.
	_, err = st.CreateSpecVersion(ctx, core.SpecVersion{TaskID: id, Content: "## Approach\nNo citation.", Acceptance: json.RawMessage(`[]`), Decomposition: json.RawMessage(`[]`), Origin: core.PlanOriginPlanOrder})
	requireOK(t, err)
	want = map[string][]string{shared.ID: {store.StaleSourceText}}
	if got := decisionPinSources(t, x, id); !reflect.DeepEqual(got, want) {
		t.Fatalf("decision sources after a new plan = %v, want %v", got, want)
	}
	confirmedDecision(t, st, ctx, "Stale source replaces the plan-only decision.", onlyPlan.ID)
	requireStaleChanges(t, x, "after replacing a plan-only decision", id, nil)
	successor := confirmedDecision(t, st, ctx, "Stale source replaces the shared decision.", shared.ID)
	requireStaleChanges(t, x, "after replacing the shared decision", id, []core.StaleContextChange{{Kind: core.StaleContextDecision, ID: shared.ID, SupersededBy: successor.ID, Reason: core.StaleContextReasonSuperseded}})
}

// runStaleContextExpiredClaim proves that a delivery claim whose lease the
// clock expires still ends detection.
func runStaleContextExpiredClaim(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	design := claimPinDesign(t, x, "stale-expiry")
	task := newAggregateTask(t, x)
	_, err := st.UpdateTaskContext(ctx, task.ID, store.TaskContextChange{Add: store.TaskContextInput{DesignIDs: []string{design}}})
	requireOK(t, err)
	job := core.Job{ID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	order := core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued,
		QueueEnteredAt: task.CreatedAt, QueueDeadline: task.CreatedAt.Add(time.Hour), CreatedAt: task.CreatedAt}
	created, err := CreateStageWorkOrder(ctx, st, job, order)
	requireOK(t, err)
	if !created {
		t.Fatal("implement order was not created")
	}
	claim := core.WorkOrderClaim{ClaimantID: "run:stale", SessionID: "stale-expiry-" + task.ID, ClientToken: "stale-expiry-token-" + task.ID, Lease: time.Second, ExecutionTimeout: time.Hour}
	_, err = ClaimWorkOrder(ctx, st, order.ID, claim)
	requireOK(t, err)
	tickTask(t, x, task.ID, time.Now().UTC().Add(time.Minute))
	claimPinPropose(t, x, design, 2)
	claimPinConfirm(t, x, design, 2)
	requireStaleChanges(t, x, "after an expired delivery claim", task.ID, nil)
	if _, err = st.AcknowledgeStaleContext(ctx, task.ID, ""); err == nil {
		t.Fatal("an acknowledgement after an expired delivery claim was accepted")
	}
}

// runStaleContextConcurrentClaims races a claim against a confirmation and a
// policy change. Whatever the order, a claim under the block policy never
// saves a difference, and a saved difference always names the warn policy
// and the change that the claim saw.
func runStaleContextConcurrentClaims(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	t.Cleanup(func() {
		if _, err := st.SetStaleContextPolicy(ctx, core.StaleContextWarn); err != nil {
			t.Errorf("restore warn policy: %v", err)
		}
	})
	for round := range 6 {
		design := claimPinDesign(t, x, fmt.Sprintf("stale-race-%d", round))
		id := fixtureTaskID()
		task := core.Task{ID: id, Workspace: x.Workspace, Repo: "conveyor", Title: id, BaseBranch: "main", Branch: "conveyor/task-" + id,
			State: core.TaskQueued, NextStage: core.StageImplement, PlanState: core.PlanCompleted, CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}
		requireOK(t, st.CreateTask(ctx, task))
		_, err := st.UpdateTaskContext(ctx, task.ID, store.TaskContextChange{Add: store.TaskContextInput{DesignIDs: []string{design}}})
		requireOK(t, err)
		job := core.Job{ID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
		order := core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued,
			QueueEnteredAt: task.CreatedAt, QueueDeadline: task.CreatedAt.Add(time.Hour), CreatedAt: task.CreatedAt}
		_, err = CreateStageWorkOrder(ctx, st, job, order)
		requireOK(t, err)
		claimPinPropose(t, x, design, 2)
		start := core.StaleContextBlock
		if round%2 == 1 {
			start = core.StaleContextWarn
		}
		_, err = st.SetStaleContextPolicy(ctx, start)
		requireOK(t, err)
		// Each round races a claim with a confirmation and a policy change.
		// Rounds 2 and 3 add an acknowledgement, and rounds 4 and 5 add a
		// replacement plan. Their own refusals are allowed.
		var group sync.WaitGroup
		var claimErr error
		run := func(fn func()) {
			group.Add(1)
			go func() { defer group.Done(); fn() }()
		}
		run(func() {
			if _, _, confirmErr := st.ConfirmSystemDesignVersion(ctx, design, 2, 1); confirmErr != nil {
				t.Errorf("confirm: %v", confirmErr)
			}
		})
		run(func() {
			flip := core.StaleContextWarn
			if start == core.StaleContextWarn {
				flip = core.StaleContextBlock
			}
			if _, policyErr := st.SetStaleContextPolicy(ctx, flip); policyErr != nil {
				t.Errorf("policy: %v", policyErr)
			}
		})
		switch round / 2 {
		case 1:
			run(func() { _, _ = st.AcknowledgeStaleContext(ctx, task.ID, "") })
		case 2:
			run(func() {
				_, _ = taskops.ExecuteSetupChange(ctx, st, task.ID, func(lease taskops.TaskLease) (store.AttachPlanResult, error) {
					return st.AttachTaskPlanCommand(ctx, lease, store.AttachPlanRequest{TaskID: task.ID, RequestID: "stale-race-plan-" + task.ID, Reason: "replace the stale plan", Plan: planActAtomicPlan})
				})
			})
		}
		run(func() {
			_, claimErr = ClaimWorkOrder(ctx, st, order.ID, core.WorkOrderClaim{ClaimantID: "run:stale", SessionID: "stale-race-" + task.ID, ClientToken: "stale-race-token-" + task.ID, Lease: time.Hour, ExecutionTimeout: time.Hour})
		})
		group.Wait()
		record, saved, err := st.StaleContextClaim(ctx, task.ID)
		requireOK(t, err)
		stored, err := st.GetWorkOrder(ctx, order.ID)
		requireOK(t, err)
		if claimErr != nil {
			if saved || stored.State == core.WorkOrderClaimed {
				t.Fatalf("round %d: a refused claim (%v) saved %v or left the order %s", round, claimErr, saved, stored.State)
			}
			continue
		}
		if stored.State != core.WorkOrderClaimed {
			t.Fatalf("round %d: claimed order state = %s", round, stored.State)
		}
		if saved && (record.Policy != core.StaleContextWarn || len(record.Changes) != 1 || record.Changes[0].ID != design) {
			t.Fatalf("round %d: a claim saved %+v", round, record)
		}
		requireStaleChanges(t, x, fmt.Sprintf("round %d after the claim", round), task.ID, nil)
	}
}

// runStaleContextPlanReplacement proves that a person's replacement plan
// clears stale context in the attach itself, and that a task whose approved
// plan is not stale still refuses an attach.
func runStaleContextPlanReplacement(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	design := claimPinDesign(t, x, "stale-plan")
	newTask := func() core.Task {
		id := fixtureTaskID()
		task := core.Task{ID: id, Workspace: x.Workspace, Repo: "conveyor", Title: id, BaseBranch: "main", Branch: "conveyor/task-" + id,
			State: core.TaskQueued, NextStage: core.StageImplement, PlanState: core.PlanCompleted, CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}
		requireOK(t, st.CreateTask(ctx, task))
		_, err := st.UpdateTaskContext(ctx, id, store.TaskContextChange{Add: store.TaskContextInput{DesignIDs: []string{design}}})
		requireOK(t, err)
		return task
	}
	attach := func(task core.Task, requestID string) error {
		_, err := taskops.ExecuteSetupChange(ctx, st, task.ID, func(lease taskops.TaskLease) (store.AttachPlanResult, error) {
			return st.AttachTaskPlanCommand(ctx, lease, store.AttachPlanRequest{TaskID: task.ID, RequestID: requestID, Reason: "replace the stale plan", Plan: planActAtomicPlan})
		})
		return err
	}
	clean := newTask()
	if err := attach(clean, "stale-plan-clean-"+clean.ID); err == nil {
		t.Fatal("a task with an approved plan that is not stale took a plan")
	}
	stale := newTask()
	claimPinPropose(t, x, design, 2)
	claimPinConfirm(t, x, design, 2)
	requireStaleChanges(t, x, "before the replacement", stale.ID, []core.StaleContextChange{{Kind: core.StaleContextSystemDesign, ID: design, PinnedVersion: 1, CurrentVersion: 2, Reason: core.StaleContextReasonNewVersion}})
	requireOK(t, attach(stale, "stale-plan-replace-"+stale.ID))
	requireStaleChanges(t, x, "after the replacement", stale.ID, nil)
	pins, err := st.StaleContextPins(ctx, stale.ID)
	requireOK(t, err)
	if want := []core.StaleContextPin{{Kind: core.StaleContextSystemDesign, ID: design, Version: 2}}; !reflect.DeepEqual(pins, want) {
		t.Fatalf("saved versions after the replacement = %+v, want %+v", pins, want)
	}
}

func staleContextOf(t *testing.T, x Fixture, taskID string) (core.StaleContext, bool) {
	t.Helper()
	found, err := x.Backend.StaleContextForTasks(x.Context, []string{taskID})
	requireOK(t, err)
	stale, ok := found[taskID]
	return stale, ok
}

func requireStaleChanges(t *testing.T, x Fixture, label, taskID string, want []core.StaleContextChange) core.StaleContext {
	t.Helper()
	stale, ok := staleContextOf(t, x, taskID)
	if len(want) == 0 {
		if ok {
			t.Fatalf("%s: stale context = %+v, want none", label, stale)
		}
		return stale
	}
	if !ok {
		t.Fatalf("%s: task is not stale, want %+v", label, want)
	}
	if !reflect.DeepEqual(stale.Changes, want) {
		t.Fatalf("%s: changes = %+v, want %+v", label, stale.Changes, want)
	}
	if stale.Revision != core.StaleContextRevision(want) {
		t.Fatalf("%s: revision = %q, want the digest of the changes", label, stale.Revision)
	}
	return stale
}

func staleFilterIDs(t *testing.T, x Fixture, ids ...string) map[string]bool {
	t.Helper()
	tasks, err := x.Backend.ListTasksFiltered(x.Context, store.TaskFilter{Stale: true})
	requireOK(t, err)
	wanted := map[string]bool{}
	for _, id := range ids {
		wanted[id] = true
	}
	found := map[string]bool{}
	for _, task := range tasks {
		if wanted[task.ID] {
			found[task.ID] = true
		}
	}
	return found
}

func runStaleContextDocuments(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	design := claimPinDesign(t, x, "stale-doc")
	retiring := claimPinDesign(t, x, "stale-retire")
	unrelated := claimPinDesign(t, x, "stale-unrelated")
	task := newAggregateTask(t, x)
	other := newAggregateTask(t, x)
	_, err := st.UpdateTaskContext(ctx, task.ID, store.TaskContextChange{Add: store.TaskContextInput{DesignIDs: []string{design, retiring}}})
	requireOK(t, err)
	requireStaleChanges(t, x, "after attachment", task.ID, nil)
	pins, err := st.StaleContextPins(ctx, task.ID)
	requireOK(t, err)
	if want := []core.StaleContextPin{{Kind: core.StaleContextSystemDesign, ID: design, Version: 1}, {Kind: core.StaleContextSystemDesign, ID: retiring, Version: 1}}; !reflect.DeepEqual(pins, sortedPins(want)) {
		t.Fatalf("saved versions = %+v, want %+v", pins, want)
	}

	// A pending proposal and a change to a document the task does not hold
	// mark nothing.
	claimPinPropose(t, x, design, 2)
	claimPinPropose(t, x, unrelated, 2)
	claimPinConfirm(t, x, unrelated, 2)
	requireStaleChanges(t, x, "after a proposal", task.ID, nil)

	claimPinConfirm(t, x, design, 2)
	requireOK(t, st.ArchiveSystemDesign(ctx, retiring, "user:stale-fixture", nil))
	want := []core.StaleContextChange{
		{Kind: core.StaleContextSystemDesign, ID: design, PinnedVersion: 1, CurrentVersion: 2, Reason: core.StaleContextReasonNewVersion},
		{Kind: core.StaleContextSystemDesign, ID: retiring, PinnedVersion: 1, Retired: true, Reason: core.StaleContextReasonRetired},
	}
	sortChanges(want)
	stale := requireStaleChanges(t, x, "after confirmation and retirement", task.ID, want)
	if stale.Policy != core.StaleContextWarn {
		t.Fatalf("default policy = %q, want warn", stale.Policy)
	}
	if found := staleFilterIDs(t, x, task.ID, other.ID); !found[task.ID] || found[other.ID] {
		t.Fatalf("stale filter = %v, want only %s", found, task.ID)
	}
	// An unrelated attachment and an implement queue entry keep the saved
	// version, so the change stays visible.
	_, err = st.UpdateTaskContext(ctx, task.ID, store.TaskContextChange{Add: store.TaskContextInput{DesignIDs: []string{unrelated}}})
	requireOK(t, err)
	requireOK(t, st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: store.TaskContextDesignAdded, Payload: core.JSONPayload(map[string]any{"id": design, "version": 2})}))
	requireStaleChanges(t, x, "after an unrelated attachment and a repin", task.ID, want)

	// An older revision is refused and keeps the change.
	_, err = st.AcknowledgeStaleContext(ctx, task.ID, "older-revision")
	var refusal *core.Refusal
	if !errors.As(err, &refusal) || refusal.Code != core.StaleContextRevisionRefusalCode {
		t.Fatalf("acknowledge with an older revision = %v, want %s", err, core.StaleContextRevisionRefusalCode)
	}
	requireStaleChanges(t, x, "after a refused acknowledgement", task.ID, want)
	before := len(claimPinEvents(t, x, task.ID))
	result, err := st.AcknowledgeStaleContext(ctx, task.ID, stale.Revision)
	requireOK(t, err)
	if !result.Changed || !reflect.DeepEqual(result.Cleared, want) {
		t.Fatalf("acknowledgement = %+v, want the two changes cleared", result)
	}
	requireStaleChanges(t, x, "after acknowledgement", task.ID, nil)
	pins, err = st.StaleContextPins(ctx, task.ID)
	requireOK(t, err)
	wantPins := sortedPins([]core.StaleContextPin{
		{Kind: core.StaleContextSystemDesign, ID: design, Version: 2},
		{Kind: core.StaleContextSystemDesign, ID: retiring, Version: 1, Retired: true},
		{Kind: core.StaleContextSystemDesign, ID: unrelated, Version: 2},
	})
	if !reflect.DeepEqual(pins, wantPins) {
		t.Fatalf("saved versions after acknowledgement = %+v, want %+v", pins, wantPins)
	}
	again, err := st.AcknowledgeStaleContext(ctx, task.ID, stale.Revision)
	requireOK(t, err)
	if again.Changed {
		t.Fatalf("a repeated acknowledgement changed the task: %+v", again)
	}
	events := claimPinEvents(t, x, task.ID)
	acknowledged := 0
	for _, event := range events[before:] {
		if event.Kind == store.StaleContextAcknowledgedEvent {
			acknowledged++
		}
	}
	if acknowledged != 1 {
		t.Fatalf("acknowledgement events = %d, want 1", acknowledged)
	}

	// A detached document stops counting, and a closed task is never stale.
	claimPinPropose(t, x, unrelated, 3)
	claimPinConfirm(t, x, unrelated, 3)
	requireStaleChanges(t, x, "after a newer version", task.ID, []core.StaleContextChange{{Kind: core.StaleContextSystemDesign, ID: unrelated, PinnedVersion: 2, CurrentVersion: 3, Reason: core.StaleContextReasonNewVersion}})
	_, err = st.UpdateTaskContext(ctx, task.ID, store.TaskContextChange{Remove: store.TaskContextInput{DesignIDs: []string{unrelated}}})
	requireOK(t, err)
	requireStaleChanges(t, x, "after detaching", task.ID, nil)
}

func runStaleContextDecisions(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	first := confirmedDecision(t, st, ctx, "Stale fixture first.", "")
	already := confirmedDecision(t, st, ctx, "Stale fixture already replaced.", "")
	alreadySuccessor := confirmedDecision(t, st, ctx, "Stale fixture replacement before the task.", already.ID)
	unrelated := confirmedDecision(t, st, ctx, "Stale fixture unrelated.", "")
	id := fixtureTaskID()
	task := core.Task{ID: id, Workspace: x.Workspace, Repo: "conveyor", Title: id, Body: "Follow " + first.ID + " and " + already.ID + ".", BaseBranch: "main", Branch: "conveyor/task-" + id, State: core.TaskQueued, NextStage: core.StageImplement, CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}
	requireOK(t, st.CreateTask(ctx, task))
	// A decision replaced before the task cited it is no change.
	requireStaleChanges(t, x, "after creation", task.ID, nil)

	// A pending replacement and a replacement of another decision change
	// nothing.
	_, err := st.ProposeDecision(ctx, core.Decision{Statement: "Pending replacement.", Context: "Fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator, Supersedes: first.ID})
	requireOK(t, err)
	confirmedDecision(t, st, ctx, "Stale fixture unrelated replacement.", unrelated.ID)
	requireStaleChanges(t, x, "after a pending replacement", task.ID, nil)

	// Replacing the pinned successor of an already replaced decision counts.
	later := confirmedDecision(t, st, ctx, "Stale fixture later replacement.", alreadySuccessor.ID)
	want := []core.StaleContextChange{{Kind: core.StaleContextDecision, ID: already.ID, SupersededBy: later.ID, Reason: core.StaleContextReasonSuperseded}}
	stale := requireStaleChanges(t, x, "after a successor is replaced", task.ID, want)
	result, err := st.AcknowledgeStaleContext(ctx, task.ID, stale.Revision)
	requireOK(t, err)
	if !result.Changed {
		t.Fatal("acknowledgement changed nothing")
	}
	requireStaleChanges(t, x, "after acknowledgement", task.ID, nil)
	pins, err := st.StaleContextPins(ctx, task.ID)
	requireOK(t, err)
	wantPins := sortedPins([]core.StaleContextPin{{Kind: core.StaleContextDecision, ID: first.ID, Sources: []string{store.StaleSourceText}}, {Kind: core.StaleContextDecision, ID: already.ID, ResolvedID: later.ID, Sources: []string{store.StaleSourceText}}})
	if !reflect.DeepEqual(pins, wantPins) {
		t.Fatalf("decision pins = %+v, want %+v", pins, wantPins)
	}
}

func runStaleContextClaims(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	setting, err := st.GetStaleContextPolicy(ctx)
	requireOK(t, err)
	if setting.Policy != core.StaleContextWarn {
		t.Fatalf("absent policy = %q, want warn", setting.Policy)
	}
	t.Cleanup(func() {
		if _, err := st.SetStaleContextPolicy(ctx, core.StaleContextWarn); err != nil {
			t.Errorf("restore warn policy: %v", err)
		}
	})
	if _, err = st.SetStaleContextPolicy(ctx, core.StaleContextPolicy("sometimes")); err == nil {
		t.Fatal("an unknown policy was stored")
	}
	design := claimPinDesign(t, x, "stale-claim")
	task := newAggregateTask(t, x)
	planning := newAggregateTask(t, x, core.StageSpec)
	for _, id := range []string{task.ID, planning.ID} {
		_, err = st.UpdateTaskContext(ctx, id, store.TaskContextChange{Add: store.TaskContextInput{DesignIDs: []string{design}}})
		requireOK(t, err)
	}
	claimPinPropose(t, x, design, 2)
	claimPinConfirm(t, x, design, 2)
	want := []core.StaleContextChange{{Kind: core.StaleContextSystemDesign, ID: design, PinnedVersion: 1, CurrentVersion: 2, Reason: core.StaleContextReasonNewVersion}}
	requireStaleChanges(t, x, "before claims", task.ID, want)

	// A plan claim does not end detection.
	specJob := core.Job{ID: planning.ID + "-spec-1", TaskID: planning.ID, Stage: core.StageSpec, State: core.JobPending}
	spec := core.WorkOrder{ID: specJob.ID, TaskID: planning.ID, JobID: specJob.ID, Stage: core.StageSpec, State: core.WorkOrderQueued,
		QueueEnteredAt: planning.CreatedAt, QueueDeadline: planning.CreatedAt.Add(time.Hour), CreatedAt: planning.CreatedAt}
	created, err := CreateStageWorkOrder(ctx, st, specJob, spec)
	requireOK(t, err)
	if !created {
		t.Fatal("spec order was not created")
	}
	specClaim := core.WorkOrderClaim{ClaimantID: "run:stale", SessionID: "stale-spec-" + planning.ID, ClientToken: "stale-spec-token-" + planning.ID, Lease: time.Hour, ExecutionTimeout: time.Hour}
	_, err = ClaimWorkOrder(ctx, st, spec.ID, specClaim)
	requireOK(t, err)
	requireStaleChanges(t, x, "after a plan claim", planning.ID, want)

	job := core.Job{ID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	order := core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued,
		QueueEnteredAt: task.CreatedAt, QueueDeadline: task.CreatedAt.Add(time.Hour), CreatedAt: task.CreatedAt}
	created, err = CreateStageWorkOrder(ctx, st, job, order)
	requireOK(t, err)
	if !created {
		t.Fatal("implement order was not created")
	}
	blocked, err := st.SetStaleContextPolicy(ctx, core.StaleContextBlock)
	requireOK(t, err)
	if blocked.Policy != core.StaleContextBlock || blocked.UpdatedBy == "" {
		t.Fatalf("stored policy = %+v", blocked)
	}
	claim := core.WorkOrderClaim{ClaimantID: "run:stale", SessionID: "stale-implement-" + task.ID, ClientToken: "stale-implement-token-" + task.ID, Lease: time.Hour, ExecutionTimeout: time.Hour}
	_, err = ClaimWorkOrder(ctx, st, order.ID, claim)
	var refusal *core.Refusal
	if !errors.As(err, &refusal) || refusal.Code != core.StaleContextRefusalCode {
		t.Fatalf("claim under block = %v, want %s", err, core.StaleContextRefusalCode)
	}
	stored, err := st.GetWorkOrder(ctx, order.ID)
	requireOK(t, err)
	if stored.State != core.WorkOrderQueued || stored.AttemptID != "" || stored.SessionID != "" {
		t.Fatalf("refused claim changed the order: %+v", stored)
	}
	if _, saved, err := st.StaleContextClaim(ctx, task.ID); err != nil || saved {
		t.Fatalf("refused claim saved a record: %v %v", saved, err)
	}
	requireStaleChanges(t, x, "after a refused claim", task.ID, want)

	// Under warn the claim goes ahead, keeps the difference, and ends
	// detection.
	_, err = st.SetStaleContextPolicy(ctx, core.StaleContextWarn)
	requireOK(t, err)
	claimed, err := ClaimWorkOrder(ctx, st, order.ID, claim)
	requireOK(t, err)
	record, saved, err := st.StaleContextClaim(ctx, task.ID)
	requireOK(t, err)
	if !saved || record.WorkOrderID != order.ID || record.AttemptID != claimed.AttemptID || record.Policy != core.StaleContextWarn || !reflect.DeepEqual(record.Changes, want) {
		t.Fatalf("claim record = %+v %v, want the warned difference", record, saved)
	}
	requireStaleChanges(t, x, "after a delivery claim", task.ID, nil)
	if _, err = st.AcknowledgeStaleContext(ctx, task.ID, ""); !errors.As(err, &refusal) || refusal.Code != core.StaleContextNotEligibleCode {
		t.Fatalf("acknowledge after a delivery claim = %v, want %s", err, core.StaleContextNotEligibleCode)
	}
	// A release and a later confirmation do not start detection again.
	_, err = ReleaseWorkerClaim(ctx, st, order.ID, claim.ClaimantID, core.WorkOrderRelease{SessionID: claim.SessionID, Reason: "fixture released", Outcome: core.WorkOrderOutcomeReleased})
	requireOK(t, err)
	claimPinPropose(t, x, design, 3)
	claimPinConfirm(t, x, design, 3)
	requireStaleChanges(t, x, "after release", task.ID, nil)
	record, saved, err = st.StaleContextClaim(ctx, task.ID)
	requireOK(t, err)
	if !saved || !reflect.DeepEqual(record.Changes, want) {
		t.Fatalf("claim record after release = %+v %v", record, saved)
	}
}

func sortedPins(pins []core.StaleContextPin) []core.StaleContextPin {
	out := append([]core.StaleContextPin(nil), pins...)
	core.SortStaleContextPins(out)
	return out
}

func sortChanges(changes []core.StaleContextChange) {
	for i := range changes {
		for j := i + 1; j < len(changes); j++ {
			if changes[j].Kind < changes[i].Kind || (changes[j].Kind == changes[i].Kind && changes[j].ID < changes[i].ID) {
				changes[i], changes[j] = changes[j], changes[i]
			}
		}
	}
}
