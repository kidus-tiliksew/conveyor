package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// runTaskEditConformance proves that every backend edits a task before work
// starts in one act: the fields, the context links, the audit event, and the
// replay record change together, and every refusal changes nothing.
func runTaskEditConformance(t *testing.T, factory Factory) {
	edit := func(ctx context.Context, st store.Store, request store.EditTaskRequest) (store.EditTaskResult, bool, error) {
		callCtx, outcome := store.WithMutationOutcome(ctx)
		result, err := st.EditTaskCommand(callCtx, request)
		return result, outcome.Committed(), err
	}
	text := func(value string) *string { return &value }
	editedEvents := func(t *testing.T, st store.Store, ctx context.Context, taskID string) []core.Event {
		t.Helper()
		events, err := st.ListEvents(ctx, taskID)
		requireOK(t, err)
		var edited []core.Event
		for _, event := range events {
			if event.Kind == store.TaskEditedEvent {
				edited = append(edited, event)
			}
		}
		return edited
	}
	requireCode := func(t *testing.T, err error, code string) {
		t.Helper()
		var refusal *store.TaskEditError
		if !errors.As(err, &refusal) || refusal.Code != code {
			t.Fatalf("err = %v, want task edit refusal %s", err, code)
		}
	}
	requireUnchanged := func(t *testing.T, st store.Store, ctx context.Context, before core.Task, eventsBefore int) {
		t.Helper()
		after, err := st.GetTask(ctx, before.ID)
		requireOK(t, err)
		if after.Title != before.Title || after.Body != before.Body || after.Repo != before.Repo || after.BaseBranch != before.BaseBranch {
			t.Fatalf("a refused edit changed the task: before=%+v after=%+v", before, after)
		}
		events, err := st.ListEvents(ctx, before.ID)
		requireOK(t, err)
		if len(events) != eventsBefore {
			t.Fatalf("a refused edit wrote %d events", len(events)-eventsBefore)
		}
	}

	t.Run("edits fields and links in one audited act", func(t *testing.T) {
		x := factory.fresh(t, nil)
		st, ctx := x.Backend, x.Context
		taskID := createTask(t, st, ctx, x.Workspace, core.TaskQueued, core.StageTriage)
		first, second := outcomeRequirement(t, st, ctx), outcomeRequirement(t, st, ctx)
		before, err := st.GetTask(ctx, taskID)
		requireOK(t, err)
		request := store.EditTaskRequest{TaskID: taskID, RequestID: "edit-" + taskID, Reason: "Fix the target before work starts.",
			Title: text("Edited title"), Body: text("Edited body\n"), BaseBranch: text("release"), AddRequirementIDs: []string{first}}
		result, committed, err := edit(ctx, st, request)
		requireOK(t, err)
		if !committed {
			t.Fatal("a committed edit noted no mutation")
		}
		got, err := st.GetTask(ctx, taskID)
		requireOK(t, err)
		if got.Title != "Edited title" || got.Body != "Edited body\n" || got.BaseBranch != "release" || got.Repo != before.Repo {
			t.Fatalf("edited task = %+v", got)
		}
		if result.Task.Title != got.Title || result.RequestID != request.RequestID {
			t.Fatalf("result = %+v", result)
		}
		contextNow, err := store.TaskContextForTask(ctx, st, taskID)
		requireOK(t, err)
		if len(contextNow.Requirements) != 1 || contextNow.Requirements[0].ID != first {
			t.Fatalf("context after the edit = %+v", contextNow)
		}
		edited := editedEvents(t, st, ctx, taskID)
		if len(edited) != 1 {
			t.Fatalf("task.edited events = %d, want 1", len(edited))
		}
		actor := store.ActorFromContext(ctx)
		if edited[0].ActorID != actor.ID {
			t.Fatalf("audit actor = %q, want %q", edited[0].ActorID, actor.ID)
		}
		var payload struct {
			RequestID string   `json:"request_id"`
			Reason    string   `json:"reason"`
			Fields    []string `json:"fields"`
			Changes   map[string]struct {
				Old json.RawMessage `json:"old"`
				New json.RawMessage `json:"new"`
			} `json:"changes"`
		}
		requireOK(t, json.Unmarshal(edited[0].Payload, &payload))
		if payload.Reason != request.Reason || payload.RequestID != request.RequestID ||
			!slices.Equal(payload.Fields, []string{"base_branch", "body", "requirement_ids", "title"}) {
			t.Fatalf("audit payload = %+v", payload)
		}
		var oldTitle, newTitle string
		requireOK(t, json.Unmarshal(payload.Changes["title"].Old, &oldTitle))
		requireOK(t, json.Unmarshal(payload.Changes["title"].New, &newTitle))
		if oldTitle != before.Title || newTitle != "Edited title" {
			t.Fatalf("title change = %q -> %q", oldTitle, newTitle)
		}
		var newBody map[string]any
		requireOK(t, json.Unmarshal(payload.Changes["body"].New, &newBody))
		if newBody["bytes"] != float64(len("Edited body\n")) || newBody["sha256"] == nil {
			t.Fatalf("body change names %v, want a digest and size", newBody)
		}
		if strings.Contains(string(edited[0].Payload), "Edited body") {
			t.Fatal("the audit event holds the body text")
		}

		// A retry returns the first result and writes nothing.
		again, committed, err := edit(ctx, st, request)
		requireOK(t, err)
		if committed || again.RequestID != result.RequestID || again.Task.Title != "Edited title" {
			t.Fatalf("replay = %+v committed=%v", again, committed)
		}
		if n := len(editedEvents(t, st, ctx, taskID)); n != 1 {
			t.Fatalf("a replay wrote an edit event; events = %d", n)
		}
		// The same request ID with other input is refused.
		other := request
		other.Title = text("Another title")
		if _, _, err := edit(ctx, st, other); !errors.Is(err, store.ErrSetupChangeConflict) {
			t.Fatalf("reused request ID err = %v, want a setup change conflict", err)
		}

		// A replacement list moves the links to exactly the named set.
		replaced, _, err := edit(ctx, st, store.EditTaskRequest{TaskID: taskID, RequestID: "replace-" + taskID, Reason: "Serve the other requirement.", RequirementIDs: &[]string{second}})
		requireOK(t, err)
		if _, ok := replaced.Changes["requirement_ids"]; !ok {
			t.Fatalf("replacement changes = %+v", replaced.Changes)
		}
		contextNow, err = store.TaskContextForTask(ctx, st, taskID)
		requireOK(t, err)
		if len(contextNow.Requirements) != 1 || contextNow.Requirements[0].ID != second {
			t.Fatalf("context after the replacement = %+v", contextNow)
		}

		// An edit that changes no value writes nothing.
		eventsBefore, err := st.ListEvents(ctx, taskID)
		requireOK(t, err)
		unchanged, committed, err := edit(ctx, st, store.EditTaskRequest{TaskID: taskID, RequestID: "same-" + taskID, Reason: "No change.", Title: text("Edited title")})
		requireOK(t, err)
		if committed || len(unchanged.Changes) != 0 {
			t.Fatalf("an unchanged edit = %+v committed=%v", unchanged, committed)
		}
		current, err := st.GetTask(ctx, taskID)
		requireOK(t, err)
		requireUnchanged(t, st, ctx, current, len(eventsBefore))

		// The unchanged edit keeps its replay record. After a newer edit, a
		// retry under its request ID returns its first answer and leaves the
		// newer value in place, and other input under that ID is refused.
		_, committed, err = edit(ctx, st, store.EditTaskRequest{TaskID: taskID, RequestID: "newer-" + taskID, Reason: "Newer title.", Title: text("Newer title")})
		requireOK(t, err)
		if !committed {
			t.Fatal("the newer edit noted no mutation")
		}
		retried, committed, err := edit(ctx, st, store.EditTaskRequest{TaskID: taskID, RequestID: "same-" + taskID, Reason: "No change.", Title: text("Edited title")})
		requireOK(t, err)
		if committed || len(retried.Changes) != 0 || retried.Task.Title != "Edited title" {
			t.Fatalf("retry of the unchanged edit = %+v committed=%v, want its first answer", retried, committed)
		}
		newer, err := st.GetTask(ctx, taskID)
		requireOK(t, err)
		if newer.Title != "Newer title" {
			t.Fatalf("a retry of the unchanged edit moved the title to %q", newer.Title)
		}
		if _, committed, err := edit(ctx, st, store.EditTaskRequest{TaskID: taskID, RequestID: "same-" + taskID, Reason: "No change.", Title: text("Other title")}); !errors.Is(err, store.ErrSetupChangeConflict) || committed {
			t.Fatalf("other input under the unchanged edit's request ID err = %v committed=%v, want a setup change conflict", err, committed)
		}
		final, err := st.GetTask(ctx, taskID)
		requireOK(t, err)
		if final.Title != "Newer title" {
			t.Fatalf("a refused retry moved the title to %q", final.Title)
		}
	})

	t.Run("repository move checks the open branch and defaults the base", func(t *testing.T) {
		// Tasks reference configured repositories, so the fixture names every
		// repository a task moves to.
		x := factory.fresh(t, []config.Repo{
			{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"},
			{Name: "edit-target", URL: "https://example.test/edit-target", Base: "trunk"},
			{Name: "edit-busy", URL: "https://example.test/edit-busy", Base: "main"},
		})
		st, ctx := x.Backend, x.Context
		mover := createTask(t, st, ctx, x.Workspace, core.TaskQueued, core.StageTriage)
		moved, _, err := edit(ctx, st, store.EditTaskRequest{TaskID: mover, RequestID: "move-" + mover, Reason: "Wrong repository.", Repo: text("edit-target"), RepoBaseBranch: "trunk"})
		requireOK(t, err)
		if moved.Task.Repo != "edit-target" || moved.Task.BaseBranch != "trunk" {
			t.Fatalf("moved task = %+v", moved.Task)
		}

		holder := createTask(t, st, ctx, x.Workspace, core.TaskQueued, core.StageTriage)
		_, err = st.EditTaskCommand(ctx, store.EditTaskRequest{TaskID: holder, RequestID: "hold-" + holder, Reason: "Move.", Repo: text("edit-busy")})
		requireOK(t, err)
		_, err = st.AttachTaskBranch(ctx, holder, "feature/shared-"+holder)
		requireOK(t, err)
		blocked := createTask(t, st, ctx, x.Workspace, core.TaskQueued, core.StageTriage)
		_, err = st.AttachTaskBranch(ctx, blocked, "feature/shared-"+holder)
		requireOK(t, err)
		before, err := st.GetTask(ctx, blocked)
		requireOK(t, err)
		events, err := st.ListEvents(ctx, blocked)
		requireOK(t, err)
		_, committed, err := edit(ctx, st, store.EditTaskRequest{TaskID: blocked, RequestID: "blocked-" + blocked, Reason: "Move.", Title: text("Moved"), Repo: text("edit-busy")})
		var inUse *store.BranchInUseError
		if !errors.As(err, &inUse) || inUse.OtherTaskID != holder || committed {
			t.Fatalf("move onto a held branch err = %v committed=%v, want the branch held by %s", err, committed, holder)
		}
		requireUnchanged(t, st, ctx, before, len(events))
	})

	t.Run("refusals change nothing", func(t *testing.T) {
		x := factory.fresh(t, nil)
		st, ctx := x.Backend, x.Context
		check := func(t *testing.T, taskID string, request store.EditTaskRequest, want func(error) bool) {
			t.Helper()
			before, err := st.GetTask(ctx, taskID)
			requireOK(t, err)
			events, err := st.ListEvents(ctx, taskID)
			requireOK(t, err)
			_, committed, err := edit(ctx, st, request)
			if !want(err) || committed {
				t.Fatalf("err = %v committed=%v", err, committed)
			}
			requireUnchanged(t, st, ctx, before, len(events))
		}
		code := func(code string) func(error) bool {
			return func(err error) bool {
				var refusal *store.TaskEditError
				return errors.As(err, &refusal) && refusal.Code == code
			}
		}
		reference := func(err error) bool {
			var refusal *store.TaskContextReferenceError
			return errors.As(err, &refusal)
		}

		open := createTask(t, st, ctx, x.Workspace, core.TaskQueued, core.StageTriage)
		check(t, open, store.EditTaskRequest{TaskID: open, RequestID: "missing-" + open, Reason: "Link.", Title: text("Linked"), AddRequirementIDs: []string{"req-missing-" + open}}, reference)
		check(t, open, store.EditTaskRequest{TaskID: open, RequestID: "detach-" + open, Reason: "Unlink.", RemoveRequirementIDs: []string{"req-absent-" + open}}, reference)
		check(t, open, store.EditTaskRequest{TaskID: open, RequestID: "self-" + open, Reason: "Base.", BaseBranch: text("conveyor/task-" + open)}, code(store.TaskEditInvalidBaseBranch))
		check(t, open, store.EditTaskRequest{TaskID: open, RequestID: "blank-" + open, Reason: " ", Title: text("x")}, code(store.TaskEditInvalid))
		_, err := st.EditTaskCommand(ctx, store.EditTaskRequest{TaskID: "task-absent", RequestID: "absent", Reason: "x", Title: text("x")})
		if !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("missing task err = %v", err)
		}

		pr := createTask(t, st, ctx, x.Workspace, core.TaskQueued, core.StageTriage)
		requireOK(t, st.AppendEvent(ctx, core.Event{TaskID: pr, Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"number": 1})}))
		check(t, pr, store.EditTaskRequest{TaskID: pr, RequestID: "pr-" + pr, Reason: "x", Title: text("x")}, code(store.TaskEditPullRequestRecorded))

		closed := createTask(t, st, ctx, x.Workspace, core.TaskClosed, core.StageTriage)
		check(t, closed, store.EditTaskRequest{TaskID: closed, RequestID: "closed-" + closed, Reason: "x", Title: text("x")}, code(store.TaskEditTerminal))

		// A claimed implement order ends the edit window, and a release
		// does not reopen it.
		claimed := createTask(t, st, ctx, x.Workspace, core.TaskRunning, core.StageImplement)
		orderID, now := claimed+"-implement-1", time.Now().UTC().Truncate(time.Microsecond)
		requireOK(t, st.CreateJob(ctx, core.Job{ID: orderID, TaskID: claimed, Stage: core.StageImplement, State: core.JobPending}))
		requireOK(t, CreateWorkOrder(ctx, st, core.WorkOrder{ID: orderID, TaskID: claimed, JobID: orderID, Stage: core.StageImplement, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now}))
		if _, committed, err := edit(ctx, st, store.EditTaskRequest{TaskID: claimed, RequestID: "queued-" + claimed, Reason: "Before the claim.", Title: text("Before the claim")}); err != nil || !committed {
			t.Fatalf("edit of a queued order's task err = %v committed=%v", err, committed)
		}
		_, err = ClaimWorkOrder(ctx, st, orderID, core.WorkOrderClaim{ClaimantID: "run:task-edit", SessionID: "session-" + orderID, ClientToken: "token-" + orderID,
			Agent: "claude-code", Model: "task-edit-model", Lease: time.Hour, ExecutionTimeout: time.Hour})
		requireOK(t, err)
		check(t, claimed, store.EditTaskRequest{TaskID: claimed, RequestID: "claimed-" + claimed, Reason: "x", Title: text("x")}, code(store.TaskEditWorkStarted))
		_, err = ReleaseWorkerClaim(ctx, st, orderID, "", core.WorkOrderRelease{SessionID: "session-" + orderID, Reason: "stopped for the edit test"})
		requireOK(t, err)
		check(t, claimed, store.EditTaskRequest{TaskID: claimed, RequestID: "released-" + claimed, Reason: "x", Title: text("x")}, code(store.TaskEditWorkStarted))
		requireCode(t, func() error {
			_, err := st.EditTaskCommand(ctx, store.EditTaskRequest{TaskID: claimed, RequestID: "released-again-" + claimed, Reason: "x", Body: text("x")})
			return err
		}(), store.TaskEditWorkStarted)
	})
}
