package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

const kitChangePull = 7

// heldKitChange records that the approved head of the task changes two kits.
func heldKitChange(t *testing.T, x Fixture, task core.Task) store.VerificationKitChange {
	t.Helper()
	change := store.VerificationKitChange{WorkspaceID: x.Workspace, Repository: task.Repo, TaskID: task.ID, PullRequest: kitChangePull, BaseSHA: "kit-base", MergeBaseSHA: "kit-fork", HeadSHA: store.CheckStatusHead(task), ApprovalIDs: []string{"vkp_1"}, Changes: []verification.KitChange{}}
	recordKitChange(t, x, change)
	return change
}

func recordKitChange(t *testing.T, x Fixture, change store.VerificationKitChange) {
	t.Helper()
	requireOK(t, x.Backend.AppendEvent(x.Context, core.Event{TaskID: change.TaskID, Kind: store.VerificationKitChangeHeldEvent, Payload: core.JSONPayload(store.VerificationKitChangeObservation{
		Repository: change.Repository, PullRequest: change.PullRequest, BaseSHA: change.BaseSHA, HeadSHA: change.HeadSHA, ChangeDigest: change.Digest(), Kits: []string{"refund", "checkout", "refund"},
	})}))
}

func kitRejection(change store.VerificationKitChange, limit int) taskops.KitChangeRejection {
	return taskops.KitChangeRejection{TaskID: change.TaskID, PullRequest: change.PullRequest, BaseSHA: change.BaseSHA, HeadSHA: change.HeadSHA, ChangeDigest: change.Digest(), Reason: "Keep the receipt check.", MaxBounces: limit}
}

// runVerificationKitChanges is the shared contract of a change to approved
// kits that waits for a person: what every reader sees, and the rejection that
// sends the task back.
func runVerificationKitChanges(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	person := store.WithActor(ctx, store.Actor{ID: store.UserActorID("kit-person"), Role: core.ActorHuman})
	newTask := func(t *testing.T) core.Task {
		t.Helper()
		task, err := st.GetTask(ctx, flowApprovedGateOff(t, st, ctx, x.Workspace))
		requireOK(t, err)
		return task
	}
	project := func(t *testing.T, id string, compact bool) nextaction.NextAction {
		t.Helper()
		action, err := store.ReadNextAction(ctx, st, id, store.NextActionOptions{CompactOnly: compact})
		requireOK(t, err)
		return action
	}
	count := func(t *testing.T) int {
		t.Helper()
		n, err := store.CountOperatorAttention(ctx, st)
		requireOK(t, err)
		return n
	}
	kinds := func(t *testing.T, id string) []string {
		t.Helper()
		events, err := st.ListEvents(ctx, id)
		requireOK(t, err)
		var out []string
		for _, event := range events {
			out = append(out, event.Kind)
		}
		return out
	}

	t.Run("every reader sees the latest comparison", func(t *testing.T) {
		task, other := newTask(t), newTask(t)
		before := count(t)
		change := heldKitChange(t, x, task)
		written := len(kinds(t, task.ID))
		for _, compact := range []bool{false, true} {
			action := project(t, task.ID, compact)
			want := &nextaction.KitChange{Kits: []string{"checkout", "refund"}, BaseSHA: change.BaseSHA, HeadSHA: change.HeadSHA, ChangeDigest: change.Digest()}
			if action.Kind != nextaction.KindKitChange || !reflect.DeepEqual(action.Details.KitChange, want) {
				t.Fatalf("compact %t: %+v", compact, action)
			}
		}
		if got := count(t); got != before+1 {
			t.Fatalf("attention count %d, want %d", got, before+1)
		}
		if got := len(kinds(t, task.ID)); got != written {
			t.Fatalf("reads appended %d events", got-written)
		}
		if action := project(t, other.ID, true); action.Kind == nextaction.KindKitChange {
			t.Fatal("another task shows the change")
		}
		events, err := st.ListVerificationKitChangeEvents(ctx, []string{task.ID, other.ID, "missing-task"})
		requireOK(t, err)
		if len(events) != 1 || len(events[task.ID]) != 1 || events[task.ID][0].Kind != store.VerificationKitChangeHeldEvent {
			t.Fatalf("batch read %+v", events)
		}
		foreign, err := st.ListVerificationKitChangeEvents(store.WithWorkspace(ctx, x.Workspace+"-foreign"), []string{task.ID})
		if err != nil || len(foreign) != 0 {
			t.Fatalf("foreign read %+v, %v", foreign, err)
		}
		if empty, err := st.ListVerificationKitChangeEvents(ctx, nil); err != nil || len(empty) != 0 {
			t.Fatalf("empty read %+v, %v", empty, err)
		}

		// A system event is no decision, whatever it says.
		event, err := store.VerificationKitChangeApprovalEvent(person, change, "")
		requireOK(t, err)
		requireOK(t, st.AppendEvent(ctx, event))
		if action := project(t, task.ID, true); action.Kind != nextaction.KindKitChange {
			t.Fatalf("a system event approved the change: %s", action.Kind)
		}
		// The approval clears this change, and a later one waits again.
		requireOK(t, st.AppendEvent(person, event))
		if action := project(t, task.ID, true); action.Kind != nextaction.KindMerging {
			t.Fatalf("after the approval: %s", action.Kind)
		}
		second := change
		second.BaseSHA = "kit-base-2"
		recordKitChange(t, x, second)
		if action := project(t, task.ID, false); action.Kind != nextaction.KindKitChange || action.Details.KitChange.ChangeDigest != second.Digest() {
			t.Fatalf("a later change: %+v", action)
		}
		// A comparison without evidence hides the change until the next one.
		requireOK(t, st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: store.VerificationKitChangeUnreadEvent, Payload: core.JSONPayload(map[string]any{"change_digest": second.Digest()})}))
		for _, compact := range []bool{false, true} {
			if action := project(t, task.ID, compact); action.Kind != nextaction.KindMerging {
				t.Fatalf("without evidence, compact %t: %s", compact, action.Kind)
			}
		}
		recordKitChange(t, x, second)
		for _, compact := range []bool{false, true} {
			if action := project(t, task.ID, compact); action.Kind != nextaction.KindKitChange || action.Details.KitChange.ChangeDigest != second.Digest() {
				t.Fatalf("with evidence again, compact %t: %+v", compact, action)
			}
		}
		requireOK(t, st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: store.VerificationKitChangeClearedEvent, Payload: core.JSONPayload(map[string]any{"change_digest": second.Digest()})}))
		if action := project(t, task.ID, true); action.Kind != nextaction.KindMerging {
			t.Fatalf("after a clean comparison: %s", action.Kind)
		}
		if got := count(t); got != before {
			t.Fatalf("attention count %d at the end, want %d", got, before)
		}
	})

	t.Run("one rejection sends the task back with the reason", func(t *testing.T) {
		task := newTask(t)
		change := heldKitChange(t, x, task)
		jobs, err := st.ListJobs(ctx, task.ID)
		requireOK(t, err)
		request := kitRejection(change, 3)
		request.JobID = jobs[len(jobs)-1].ID
		written := kinds(t, task.ID)
		refused := func(name string, ctx context.Context, edit func(*taskops.KitChangeRejection), want error) {
			t.Helper()
			bad := request
			edit(&bad)
			if _, err := taskops.New(st).RejectKitChange(ctx, bad); err == nil || want != nil && !errors.Is(err, want) {
				t.Errorf("%s: %v, want %v", name, err, want)
			}
			if now, err := st.GetTask(x.Context, task.ID); err != nil || now.State != core.TaskApproved || !slices.Equal(kinds(t, task.ID), written) {
				t.Fatalf("%s wrote something: %s, %v", name, now.State, err)
			}
		}
		keep := func(*taskops.KitChangeRejection) {}
		refused("system actor", ctx, keep, store.ErrVerificationKitChangeActor)
		refused("agent actor", store.WithActor(ctx, store.Actor{ID: "run:agent", Role: core.ActorAgent}), keep, store.ErrVerificationKitChangeActor)
		refused("other workspace", store.WithWorkspace(person, x.Workspace+"-foreign"), keep, store.ErrNotFound)
		refused("blank reason", person, func(r *taskops.KitChangeRejection) { r.Reason = " \n" }, store.ErrVerificationKitProposalInvalid)
		refused("long reason", person, func(r *taskops.KitChangeRejection) { r.Reason = strings.Repeat("r", store.VerificationKitReasonMax+1) }, store.ErrVerificationKitProposalInvalid)
		refused("other base", person, func(r *taskops.KitChangeRejection) { r.BaseSHA = "x" }, store.ErrVerificationKitChangeNotPending)
		refused("other head", person, func(r *taskops.KitChangeRejection) { r.HeadSHA = "x" }, store.ErrVerificationKitChangeNotPending)
		refused("other digest", person, func(r *taskops.KitChangeRejection) { r.ChangeDigest = "x" }, store.ErrVerificationKitChangeNotPending)
		refused("other pull request", person, func(r *taskops.KitChangeRejection) { r.PullRequest++ }, store.ErrVerificationKitChangeNotPending)
		refused("unknown review job", person, func(r *taskops.KitChangeRejection) { r.JobID = "none" }, nil)
		if _, err := taskops.New(st).Perform(person, task.ID, taskops.Command{Kind: core.TaskInterventionRejectKitChange, NextStage: core.StageImplement, ProjectStages: true}); err == nil {
			t.Fatal("the plain command rejected the change without a decision")
		}
		if _, err := st.RejectKitChangeCommand(person, taskops.TaskLease{}, request); err == nil {
			t.Fatal("a forged lease rejected the change")
		}

		updated, err := taskops.New(st).RejectKitChange(person, request)
		requireOK(t, err)
		stored, err := st.GetTask(ctx, task.ID)
		requireOK(t, err)
		for _, got := range []core.Task{updated, stored} {
			if got.State != core.TaskQueued || got.NextStage != core.StageImplement || got.GateKind != "" || got.ApprovedHeadSHA != "" || got.ReviewedHeadSHA != task.ReviewedHeadSHA {
				t.Fatalf("after the rejection: %+v", got)
			}
		}
		interventions, err := st.ListInterventions(ctx, task.ID)
		requireOK(t, err)
		if last := interventions[len(interventions)-1]; last.Action != core.InterventionRedirect || last.Comment != request.Reason || last.ActorID != store.UserActorID("kit-person") || last.JobID != request.JobID {
			t.Fatalf("intervention %+v", last)
		}
		events, err := st.ListEvents(ctx, task.ID)
		requireOK(t, err)
		once := map[string]json.RawMessage{}
		for _, event := range events[len(written):] {
			if _, twice := once[event.Kind]; twice || event.ActorRole != core.ActorHuman {
				t.Fatalf("event %+v", event)
			}
			once[event.Kind] = event.Payload
		}
		for _, kind := range []string{store.VerificationKitChangeRejectedEvent, "intervention.redirect", "pipeline.bounced", "task.state_changed", "pipeline.transition_decided"} {
			if once[kind] == nil {
				t.Fatalf("no %s in %v", kind, once)
			}
		}
		var audit struct {
			store.VerificationKitChangeObservation
			Reason string `json:"reason"`
		}
		requireOK(t, json.Unmarshal(once[store.VerificationKitChangeRejectedEvent], &audit))
		if audit.Reason != request.Reason || audit.ChangeDigest != change.Digest() || audit.HeadSHA != change.HeadSHA || audit.BaseSHA != change.BaseSHA || !slices.Equal(audit.Kits, []string{"checkout", "refund"}) {
			t.Fatalf("audit %+v", audit)
		}

		// A repeat changes nothing, and the record asks nobody again.
		if _, err := taskops.New(st).RejectKitChange(person, request); !errors.Is(err, store.ErrVerificationKitChangeNotPending) {
			t.Fatalf("second rejection: %v", err)
		}
		if again := kinds(t, task.ID); len(again) != len(events) {
			t.Fatalf("a repeat appended events: %v", again[len(events):])
		}
		recorded, err := st.ListVerificationKitChangeEvents(ctx, []string{task.ID})
		requireOK(t, err)
		task.State = core.TaskApproved
		if pending := store.PendingVerificationKitChange(recorded[task.ID], task, kitChangePull); pending != nil {
			t.Fatalf("the rejected change waits again: %+v", pending)
		}
	})

	t.Run("a failed audit keeps the approval", func(t *testing.T) {
		if !st.IsDurable() {
			t.Skip("the volatile store checks everything before its first write")
		}
		task := newTask(t)
		change := heldKitChange(t, x, task)
		written := kinds(t, task.ID)
		// The actor passes every check. Each durable store refuses it at the
		// audit, after the transaction has cleared the approved head.
		bad := store.WithActor(ctx, store.Actor{ID: "user:bad\x00actor", Role: core.ActorHuman})
		if _, err := taskops.New(st).RejectKitChange(bad, kitRejection(change, 3)); err == nil {
			t.Fatal("a rejection without an audit succeeded")
		}
		now, err := st.GetTask(ctx, task.ID)
		requireOK(t, err)
		interventions, err := st.ListInterventions(ctx, task.ID)
		requireOK(t, err)
		if now.State != core.TaskApproved || now.ApprovedHeadSHA != task.ApprovedHeadSHA || len(interventions) != 0 || !slices.Equal(kinds(t, task.ID), written) {
			t.Fatalf("after the failure: %+v, %d interventions", now, len(interventions))
		}
		if _, err := taskops.New(st).RejectKitChange(person, kitRejection(change, 3)); err != nil {
			t.Fatalf("after the repair: %v", err)
		}
	})

	t.Run("an approved change takes no rejection", func(t *testing.T) {
		task := newTask(t)
		change := heldKitChange(t, x, task)
		event, err := store.VerificationKitChangeApprovalEvent(person, change, "")
		requireOK(t, err)
		requireOK(t, st.AppendEvent(person, event))
		if _, err := taskops.New(st).RejectKitChange(person, kitRejection(change, 3)); !errors.Is(err, store.ErrVerificationKitChangeNotPending) {
			t.Fatal(err)
		}
	})

	t.Run("the limit of repeat corrections stops at a person", func(t *testing.T) {
		task := newTask(t)
		change := heldKitChange(t, x, task)
		updated, err := taskops.New(st).RejectKitChange(person, kitRejection(change, 1))
		requireOK(t, err)
		if updated.State != core.TaskAwaiting || updated.GateKind != core.GateKindReviewBounceLimit || updated.RecoveryStage != core.StageImplement {
			t.Fatalf("at the limit: %+v", updated)
		}
		if action := project(t, task.ID, false); action.Kind != nextaction.KindReviewBounceLimit || !strings.Contains(action.Details.BounceFeedback, "Keep the receipt check.") {
			t.Fatalf("limit gate %+v", action)
		}
	})
}
