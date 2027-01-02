package store

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

func TestPrepareEditTaskRequestRefusesBadInput(t *testing.T) {
	text := func(value string) *string { return &value }
	base := EditTaskRequest{TaskID: "task-1", RequestID: "edit-1", Reason: "Fix it."}
	for name, tc := range map[string]struct {
		edit func(*EditTaskRequest)
		code string
	}{
		"no field":         {func(*EditTaskRequest) {}, TaskEditInvalid},
		"blank request id": {func(r *EditTaskRequest) { r.RequestID, r.Title = " ", text("x") }, TaskEditInvalid},
		"blank reason":     {func(r *EditTaskRequest) { r.Reason, r.Title = " ", text("x") }, TaskEditInvalid},
		"blank title":      {func(r *EditTaskRequest) { r.Title = text(" ") }, TaskEditInvalid},
		"two-line title":   {func(r *EditTaskRequest) { r.Title = text("a\nb") }, TaskEditInvalid},
		"blank body":       {func(r *EditTaskRequest) { r.Body = text("\n\t") }, TaskEditInvalid},
		"blank repo":       {func(r *EditTaskRequest) { r.Repo = text(" ") }, TaskEditInvalid},
		"illegal base":     {func(r *EditTaskRequest) { r.BaseBranch = text("bad..base") }, TaskEditInvalidBaseBranch},
		"list with additions": {func(r *EditTaskRequest) {
			r.RequirementIDs, r.AddRequirementIDs = &[]string{"req-a"}, []string{"req-b"}
		}, TaskEditInvalid},
		"design list and removal": {func(r *EditTaskRequest) { r.SystemDesignIDs, r.RemoveSystemDesignIDs = &[]string{}, []string{"d"} }, TaskEditInvalid},
		"added and removed": {func(r *EditTaskRequest) {
			r.AddRequirementIDs, r.RemoveRequirementIDs = []string{"req-a"}, []string{"req-a"}
		}, TaskEditInvalid},
		"empty link ID": {func(r *EditTaskRequest) { r.AddRequirementIDs = []string{" "} }, TaskEditInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			request := base
			tc.edit(&request)
			_, err := PrepareEditTaskRequest(request)
			var refusal *TaskEditError
			if !errors.As(err, &refusal) || refusal.Code != tc.code || !errors.Is(err, ErrRefusal) {
				t.Fatalf("err = %v, want input refusal %s", err, tc.code)
			}
		})
	}
	prepared, err := PrepareEditTaskRequest(EditTaskRequest{TaskID: " task-1 ", RequestID: " edit-1 ", Reason: " Fix. ", Title: text("  Title  "), Body: text("  body kept  "),
		AddRequirementIDs: []string{" req-b", "req-a", "req-b"}})
	if err != nil {
		t.Fatal(err)
	}
	if prepared.TaskID != "task-1" || prepared.Reason != "Fix." || *prepared.Title != "Title" || *prepared.Body != "  body kept  " || !slices.Equal(prepared.AddRequirementIDs, []string{"req-a", "req-b"}) {
		t.Fatalf("prepared = %+v", prepared)
	}
}

func TestPlanTaskEditRefusesOnceWorkStarted(t *testing.T) {
	title := "New"
	request := EditTaskRequest{TaskID: "task-1", RequestID: "edit-1", Reason: "Fix.", Title: &title}
	task := core.Task{ID: "task-1", Title: "Old", Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-task-1", State: core.TaskQueued}
	for name, tc := range map[string]struct {
		task   func(core.Task) core.Task
		orders []core.WorkOrder
		pr     bool
		code   string
	}{
		"queued implement order":    {orders: []core.WorkOrder{{ID: "o", Stage: core.StageImplement, State: core.WorkOrderQueued}}},
		"claimed plan order":        {orders: []core.WorkOrder{{ID: "o", Stage: core.StageSpec, State: core.WorkOrderClaimed}}},
		"claimed implement order":   {orders: []core.WorkOrder{{ID: "o", Stage: core.StageImplement, State: core.WorkOrderClaimed}}, code: TaskEditWorkStarted},
		"released implement order":  {orders: []core.WorkOrder{{ID: "o", Stage: core.StageImplement, State: core.WorkOrderQueued, LastAttemptID: "a"}}, code: TaskEditWorkStarted},
		"submitted implement order": {orders: []core.WorkOrder{{ID: "o", Stage: core.StageImplement, State: core.WorkOrderSubmitted}}, code: TaskEditWorkStarted},
		"completed verify order":    {orders: []core.WorkOrder{{ID: "o", Stage: core.StageVerify, State: core.WorkOrderCompleted}}, code: TaskEditWorkStarted},
		"claimed review order":      {orders: []core.WorkOrder{{ID: "o", Stage: core.StageReview, State: core.WorkOrderClaimed}}, code: TaskEditWorkStarted},
		"expired unpersisted claim": {orders: []core.WorkOrder{{ID: "o", Stage: core.StageImplement, State: core.WorkOrderQueued, ClaimExpiryUnpersisted: true}}, code: TaskEditWorkStarted},
		"recorded pull request":     {pr: true, code: TaskEditPullRequestRecorded},
		"merged task":               {task: func(t core.Task) core.Task { t.State = core.TaskMerged; return t }, code: TaskEditTerminal},
		"closed task":               {task: func(t core.Task) core.Task { t.State = core.TaskClosed; return t }, code: TaskEditTerminal},
		"task at the plan gate": {task: func(t core.Task) core.Task {
			t.State, t.GateKind = core.TaskAwaiting, core.GateKindPlanApproval
			return t
		}},
		"parked task before the work": {task: func(t core.Task) core.Task { t.State = core.TaskParked; return t }},
	} {
		t.Run(name, func(t *testing.T) {
			subject := task
			if tc.task != nil {
				subject = tc.task(subject)
			}
			plan, err := PlanTaskEdit(subject, request, TaskEditFacts{Orders: tc.orders, PullRequestOpened: tc.pr})
			if tc.code == "" {
				if err != nil || plan.Task.Title != "New" || !plan.Changed() {
					t.Fatalf("plan = %+v err = %v, want the title change", plan, err)
				}
				return
			}
			var refusal *TaskEditError
			if !errors.As(err, &refusal) || refusal.Code != tc.code || !errors.Is(err, ErrSetupChangeConflict) {
				t.Fatalf("err = %v, want conflict %s", err, tc.code)
			}
		})
	}
}

func TestPlanTaskEditFieldRules(t *testing.T) {
	text := func(value string) *string { return &value }
	task := core.Task{ID: "task-1", Title: "Old", Body: "secret body", Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-task-1", State: core.TaskQueued}
	facts := TaskEditFacts{ActiveRequirements: map[string]bool{"req-a": true, "req-b": true}, ActiveDesigns: map[string]int{"design-a": 2}}

	moved, err := PlanTaskEdit(task, EditTaskRequest{Repo: text("other"), RepoBaseBranch: "trunk"}, facts)
	if err != nil || moved.Task.Repo != "other" || moved.Task.BaseBranch != "trunk" || !moved.RepoChanged || !moved.BaseChanged {
		t.Fatalf("repository move = %+v err = %v, want the configured base", moved, err)
	}
	stated, err := PlanTaskEdit(task, EditTaskRequest{Repo: text("other"), BaseBranch: text("release"), RepoBaseBranch: "trunk"}, facts)
	if err != nil || stated.Task.BaseBranch != "release" {
		t.Fatalf("stated base = %+v err = %v", stated, err)
	}
	crate := task
	crate.Crate = &core.TaskCrate{ID: "crate-1"}
	var refusal *TaskEditError
	if _, err := PlanTaskEdit(crate, EditTaskRequest{Repo: text("other")}, facts); !errors.As(err, &refusal) || refusal.Code != TaskEditCrateMember {
		t.Fatalf("crate member move err = %v", err)
	}
	if plan, err := PlanTaskEdit(crate, EditTaskRequest{Repo: text("conveyor"), Title: text("Crate title")}, facts); err != nil || plan.RepoChanged {
		t.Fatalf("crate member with the same repository = %+v err = %v", plan, err)
	}
	if _, err := PlanTaskEdit(task, EditTaskRequest{BaseBranch: text(task.Branch)}, facts); !errors.As(err, &refusal) || refusal.Code != TaskEditInvalidBaseBranch {
		t.Fatalf("base equal to the task branch err = %v", err)
	}

	body, err := PlanTaskEdit(task, EditTaskRequest{Body: text("new body")}, facts)
	if err != nil {
		t.Fatal(err)
	}
	if old := body.Changes["body"].Old.(map[string]any); old["bytes"] != len("secret body") || old["sha256"] == "" {
		t.Fatalf("body change = %+v, want a digest and size", body.Changes["body"])
	}

	replaced, err := PlanTaskEdit(task, EditTaskRequest{RequirementIDs: &[]string{"req-b", "req-c"}, SystemDesignIDs: &[]string{}}, facts)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(replaced.Context.Add.RequirementIDs, []string{"req-c"}) || !slices.Equal(replaced.Context.Remove.RequirementIDs, []string{"req-a"}) ||
		!slices.Equal(replaced.Context.Remove.DesignIDs, []string{"design-a"}) {
		t.Fatalf("replacement context = %+v", replaced.Context)
	}
	if change := replaced.Changes["requirement_ids"]; !slices.Equal(change.New.([]string), []string{"req-b", "req-c"}) {
		t.Fatalf("requirement change = %+v", change)
	}
	if !slices.Equal(replaced.ChangedFields, []string{"requirement_ids", "system_design_ids"}) {
		t.Fatalf("changed fields = %v", replaced.ChangedFields)
	}

	added, err := PlanTaskEdit(task, EditTaskRequest{AddRequirementIDs: []string{"req-a"}}, facts)
	if err != nil || added.Changed() {
		t.Fatalf("adding an active link = %+v err = %v, want no change", added, err)
	}
	var reference *TaskContextReferenceError
	if _, err := PlanTaskEdit(task, EditTaskRequest{RemoveRequirementIDs: []string{"req-z"}}, facts); !errors.As(err, &reference) {
		t.Fatalf("removing an absent link err = %v", err)
	}
}

func TestTaskEditAuditCopyIsRedacted(t *testing.T) {
	const secret = "ghp_abcdefghijklmnopqrstuvwxyz0123456789"
	base := "release/" + secret
	task := core.Task{ID: "task-1", Title: "Old", Repo: "conveyor", BaseBranch: "main-" + secret, Branch: "conveyor/task-task-1", State: core.TaskQueued}
	request := EditTaskRequest{TaskID: "task-1", RequestID: "retry-" + secret, Reason: "Because " + secret, BaseBranch: &base}
	plan, err := PlanTaskEdit(task, request, TaskEditFacts{})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Task.BaseBranch != base {
		t.Fatalf("the task row lost the real base branch: %q", plan.Task.BaseBranch)
	}
	event := TaskEditedAuditEvent(task.ID, request, plan, time.Now(), Actor{ID: "user:one", Role: core.ActorUser})
	if strings.Contains(string(event.Payload), secret) {
		t.Fatalf("audit payload holds the secret: %s", event.Payload)
	}
	result := EditTaskPlanResult(request, plan.Task, plan)
	if result.RequestID != request.RequestID || result.Task.BaseBranch != base {
		t.Fatalf("result lost the real retry key or branch: %+v", result)
	}
	if encoded := string(core.JSONPayload(result.Changes)); strings.Contains(encoded, secret) {
		t.Fatalf("recorded changes hold the secret: %s", encoded)
	}
}
