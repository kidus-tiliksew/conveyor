package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
)

type failingKitChangeStore struct{ Store }

var errKitChangesDown = errors.New("the event store is down")

func (failingKitChangeStore) ListVerificationKitChangeEvents(context.Context, []string) (map[string][]core.Event, error) {
	return nil, errKitChangesDown
}

// A failed read never reads as "nothing waits for you", in any form of the
// answer. A batch without an approved task asks nothing.
func TestKitChangeReadFailureFailsTheAnswer(t *testing.T) {
	ctx := WithWorkspace(WithActor(t.Context(), SystemActor()), "kits")
	st := failingKitChangeStore{NewMemory()}
	create := func(id string, state core.TaskState) core.Task {
		task := core.Task{ID: id, Workspace: "kits", Repo: "app", State: state, ReviewedHeadSHA: "head", ApprovedHeadSHA: "head", CreatedAt: time.Now().UTC()}
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		return task
	}
	running := create("running", core.TaskRunning)
	if _, err := ReadNextActions(ctx, st, []core.Task{running}, NextActionOptions{}); err != nil {
		t.Fatalf("a batch without an approved task: %v", err)
	}
	approved := create("approved", core.TaskApproved)
	for _, compact := range []bool{false, true} {
		if _, err := ReadNextActions(ctx, st, []core.Task{running, approved}, NextActionOptions{CompactOnly: compact}); !errors.Is(err, errKitChangesDown) {
			t.Errorf("compact %t: %v", compact, err)
		}
	}
	if _, err := CountOperatorAttention(ctx, st); !errors.Is(err, errKitChangesDown) {
		t.Errorf("attention count: %v", err)
	}
}

// Only a record that names this exact pull request, head, and repository
// waits, and events count in time order.
func TestPendingKitChangeMatchesTheApprovedHead(t *testing.T) {
	at := time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC)
	good := VerificationKitChangeObservation{Repository: "app", PullRequest: 7, BaseSHA: "base", HeadSHA: "head", ChangeDigest: "digest", Kits: []string{"checkout"}}
	task := core.Task{ID: "t", Repo: "app", State: core.TaskApproved, ApprovedHeadSHA: "head", ReviewedHeadSHA: "older"}
	held := func(edit func(*VerificationKitChangeObservation)) core.Event {
		found := good
		edit(&found)
		return core.Event{TaskID: "t", Kind: VerificationKitChangeHeldEvent, At: at, Payload: core.JSONPayload(found)}
	}
	keep := func(*VerificationKitChangeObservation) {}
	pending := func(task core.Task, pull int, events ...core.Event) *nextaction.KitChange {
		return PendingVerificationKitChange(events, task, pull)
	}
	if got := pending(task, 7, held(keep)); got == nil || got.ChangeDigest != "digest" {
		t.Fatalf("the exact record: %+v", got)
	}
	if pending(task, 0, held(keep)) == nil {
		t.Fatal("a task without a recorded pull request hides the change")
	}
	legacy := task
	legacy.ApprovedHeadSHA, legacy.ReviewedHeadSHA = "", "head"
	if pending(legacy, 7, held(keep)) == nil {
		t.Fatal("a task that recorded only its reviewed head hides the change")
	}
	for name, edit := range map[string]func(*VerificationKitChangeObservation){
		"other repository":   func(o *VerificationKitChangeObservation) { o.Repository = "other" },
		"other pull request": func(o *VerificationKitChangeObservation) { o.PullRequest = 8 },
		"other head":         func(o *VerificationKitChangeObservation) { o.HeadSHA = "older" },
		"no base":            func(o *VerificationKitChangeObservation) { o.BaseSHA = "" },
		"no digest":          func(o *VerificationKitChangeObservation) { o.ChangeDigest = "" },
		"no kit":             func(o *VerificationKitChangeObservation) { o.Kits = nil },
	} {
		if got := pending(task, 7, held(edit)); got != nil {
			t.Errorf("%s waits: %+v", name, got)
		}
	}
	queued := task
	queued.State = core.TaskQueued
	if pending(queued, 7, held(keep)) != nil {
		t.Error("a queued task asks for a decision")
	}
}
