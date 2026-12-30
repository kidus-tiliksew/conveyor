package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// settledRound is the payload of a settled round with one seat per verdict,
// each with review text that no evidence read may return.
func settledRound(head, verdict string, seats ...string) json.RawMessage {
	reviews := []map[string]any{}
	for i, seat := range seats {
		reviews = append(reviews, map[string]any{"review_seat": i + 1, "verdict": seat, "reviewed_commit_sha": head, "summary": "review text", "findings": []string{"review text"}})
	}
	round := map[string]any{"review_round": 1, "verdict": verdict, "reviewed_commit_sha": head, "summary": "review text", "reviews": reviews}
	if verdict == "approve" {
		round["approved_head_sha"] = head
	}
	return core.JSONPayload(round)
}

// runAgentReviewFixtures reads, on every backend, the statement and the route's
// predicate of tasks at a review bounce limit. Under an enforced risk policy
// Approve needs the agent approvals that the merge policy counts at the
// reviewed head. Under any other mode it does not.
func runAgentReviewFixtures(t *testing.T, st store.Store, ctx context.Context, workspace string, now time.Time, read func(string, string) nextaction.NextAction) {
	t.Helper()
	table := riskpolicy.Table{
		Low:    riskpolicy.Requirement{AgentReviews: 1},
		Medium: riskpolicy.Requirement{AgentReviews: 1, HumanApprovals: 1},
		High:   riskpolicy.Requirement{AgentReviews: 2, HumanApprovals: 2},
	}
	gate := func(mode riskpolicy.Mode, mergeApproval bool, head string, events ...core.Event) string {
		t.Helper()
		id := core.NewTaskID()
		requireOK(t, st.CreateTask(ctx, core.Task{ID: id, Workspace: workspace, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-" + id,
			State: core.TaskRunning, ReviewedHeadSHA: head, MergeApproval: mergeApproval, CreatedAt: now,
			SetupContract: config.PolicyContract{MaxBounces: 3, Risk: &riskpolicy.Policy{Mode: mode, Tiers: table}}}))
		events = append(events, core.Event{Kind: "pipeline.bounce_limit", Payload: core.JSONPayload(map[string]any{"source": core.ReviewOutputInvalidSource, "window": 3, "max_bounces": 3})})
		for i, event := range events {
			event.TaskID, event.ActorRole, event.At = id, core.ActorSystem, now.Add(time.Duration(i-len(events))*time.Second)
			requireOK(t, st.AppendEvent(ctx, event))
		}
		if _, err := taskops.New(st).Perform(ctx, id, taskops.Command{Kind: core.TaskStageBounceLimit, RecoveryStage: core.StageImplement, ProjectStages: true}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	round := func(payload json.RawMessage) core.Event {
		return core.Event{Kind: "review.round_completed", Payload: payload}
	}
	rebase := func(reason, from, to string) core.Event {
		return store.RefreshSkippedEvent("test", "task", reason, from, to)
	}
	approved := round(settledRound("head-a", "approve", "approve"))
	for _, tc := range []struct {
		name     string
		mode     riskpolicy.Mode
		merge    bool
		head     string
		events   []core.Event
		withheld bool
	}{
		{"no round", riskpolicy.ModeEnforce, false, "head-a", nil, true},
		{"no head", riskpolicy.ModeEnforce, false, "", nil, true},
		{"changes requested with a positive vote", riskpolicy.ModeEnforce, false, "head-a", []core.Event{round(settledRound("head-a", "changes_requested", "approve", "changes_requested"))}, true},
		{"changes requested with the merge gate on", riskpolicy.ModeEnforce, true, "head-a", []core.Event{round(settledRound("head-a", "changes_requested", "changes_requested"))}, true},
		{"approval of another head", riskpolicy.ModeEnforce, false, "head-b", []core.Event{approved}, true},
		{"older approval under a later rejection", riskpolicy.ModeEnforce, false, "head-a", []core.Event{approved, round(settledRound("head-a", "changes_requested", "changes_requested"))}, true},
		{"approval of the head", riskpolicy.ModeEnforce, false, "head-a", []core.Event{approved}, false},
		{"approval of the head with only people missing", riskpolicy.ModeEnforce, true, "head-a", []core.Event{approved}, false},
		{"approval of the fallback head", riskpolicy.ModeEnforce, false, "", []core.Event{approved}, false},
		{"approval carried by a clean rebase", riskpolicy.ModeEnforce, false, "head-b", []core.Event{approved, rebase(store.RefreshReasonCleanRebase, "head-a", "head-b")}, false},
		{"approval ended by a bounce", riskpolicy.ModeEnforce, false, "head-b", []core.Event{approved, rebase(store.RefreshReasonCleanRebase, "head-a", "head-b"), {Kind: "pipeline.bounced", Payload: json.RawMessage(`{}`)}}, true},
		{"record mode", riskpolicy.ModeRecord, false, "head-a", []core.Event{round(settledRound("head-a", "changes_requested", "changes_requested"))}, false},
		{"off mode", riskpolicy.ModeOff, false, "head-a", []core.Event{round(settledRound("head-a", "changes_requested", "changes_requested"))}, false},
	} {
		id := gate(tc.mode, tc.merge, tc.head, tc.events...)
		got := read(id, nextaction.KindReviewBounceLimit)
		if !tc.withheld {
			if got.Question != "Review bounced 3 times. Approve, ask for changes, or reject?" {
				t.Fatalf("%s: question=%q", tc.name, got.Question)
			}
			requireApproveOffered(t, st, ctx, id, got)
			continue
		}
		requireAgentApprovalNeeded(t, st, ctx, id, got)
	}

	// The requirement comes from the ratings stored at the read: a raise to
	// high needs a second agent review, so an offer made before it is refused.
	raised := gate(riskpolicy.ModeEnforce, false, "head-a", approved)
	requireApproveOffered(t, st, ctx, raised, read(raised, nextaction.KindReviewBounceLimit))
	if _, err := st.RaiseTaskRiskTier(ctx, core.RiskRating{TaskID: raised, Tier: riskpolicy.TierHigh, Reason: "wider effect", ActorID: "user:operator"}, store.RiskSeatSettings{}); err != nil {
		t.Fatal(err)
	}
	requireAgentApprovalNeeded(t, st, ctx, raised, read(raised, nextaction.KindReviewBounceLimit))
}

// requireAgentApprovalNeeded checks that the statement withholds Approve for
// the missing agent approval, keeps the two other choices, and that the route's
// predicate refuses the approve on this backend without a write.
func requireAgentApprovalNeeded(t *testing.T, st store.Store, ctx context.Context, id string, got nextaction.NextAction) {
	t.Helper()
	if labels := choiceLabels(got.Choices); !reflect.DeepEqual(labels, []string{"Ask for changes…", "Reject"}) {
		t.Fatalf("task %s choices=%v, want ask for changes and reject", id, labels)
	}
	want := []nextaction.Refusal{{Choice: "approve", Text: core.AgentApprovalNeededRefusal, Code: core.AgentApprovalNeededCode}}
	if !reflect.DeepEqual(got.Details.Refusals, want) || strings.Contains(got.Question, "Approve") {
		t.Fatalf("task %s refusals=%+v question=%q, want %+v", id, got.Details.Refusals, got.Question, want)
	}
	before, err := st.GetTask(ctx, id)
	requireOK(t, err)
	if err := store.ApproveRefusal(ctx, st, before); !errors.Is(err, store.ErrAgentApprovalNeeded) {
		t.Fatalf("task %s route refusal=%v, want ErrAgentApprovalNeeded", id, err)
	}
	after, err := st.GetTask(ctx, id)
	if err != nil || after.State != core.TaskAwaiting || after.GateKind != before.GateKind || after.ApprovedHeadSHA != "" {
		t.Fatalf("task %s after a refused approve=%+v err=%v, want it at its gate", id, after, err)
	}
}

// runAgentReviewEvidence compares the bounded evidence read with the selection
// over each task's full history: the same rows, the same projected payloads,
// and the same answers of both folds. Values of the wrong JSON type stay
// undecodable, and no review text crosses the boundary.
func runAgentReviewEvidence(t *testing.T, x Fixture, ctx context.Context, newTask func(string, string, core.TaskState, ...string) core.Task) {
	st := x.Backend
	base := time.Now().UTC().Add(-30 * time.Minute).Truncate(time.Second)
	type event struct{ kind, payload string }
	roundEvent := func(head, verdict string, seats ...string) event {
		return event{"review.round_completed", string(settledRound(head, verdict, seats...))}
	}
	skip := event{"review.refresh_skipped", `{"reason_code":"` + store.RefreshReasonCleanRebase + `","approved_head":"a","new_head":"b","note":"review text"}`}
	bounced := event{"pipeline.bounced", `{"feedback":"review text"}`}
	noise := event{"task.created", `{"body":"review text"}`}
	for _, tc := range []struct {
		name   string
		events []event
		// counts are the approving reviews at each named head.
		counts map[string]int
		latest string
		rows   int
	}{
		{"none", []event{noise, bounced, skip}, map[string]int{"a": 0, "b": 0}, "", 0},
		{"long history", []event{roundEvent("z", "approve", "approve"), bounced, roundEvent("a", "changes_requested", "approve"), bounced, roundEvent("a", "approve", "approve", "approve"), noise}, map[string]int{"a": 2, "z": 0}, "a", 1},
		{"clean rebase", []event{roundEvent("a", "approve", "approve"), skip, noise}, map[string]int{"a": 0, "b": 1}, "a", 2},
		{"polish close", []event{roundEvent("a", "approve", "approve"), {"review.advisory_polish_fast_closed", `{"baseline_sha":"a","head_sha":"c"}`}}, map[string]int{"c": 1}, "a", 2},
		{"bounce after a rebase", []event{roundEvent("a", "approve", "approve"), skip, bounced}, map[string]int{"b": 0}, "a", 3},
		{"carried seats", []event{{"review.round_completed", `{"verdict":"approve","approved_head_sha":"a","reviews":[{"review_seat":2,"verdict":"approve"},null],"carried_seats":[{"seat_index":1,"approved_head_sha":"y","covered_paths":["review text"]},{"seat_index":2,"approved_head_sha":"y"},{"seat_index":0,"approved_head_sha":"y"}]}`}}, map[string]int{"a": 2}, "a", 1},
		{"later seat names the head", []event{roundEvent("a", "approve", "approve"), {"review.completed", `{"reviewed_commit_sha":"d","summary":"review text"}`}}, map[string]int{"a": 1}, "d", 2},
		{"round without a head", []event{{"review.completed", `{"approved_head_sha":"e"}`}, {"review.round_completed", `{"verdict":"changes_requested","reviewed_commit_sha":""}`}}, map[string]int{"e": 0}, "e", 2},
		{"wrong head type", []event{roundEvent("a", "approve", "approve"), {"review.round_completed", `{"verdict":"approve","approved_head_sha":7,"reviewed_commit_sha":"a"}`}}, map[string]int{"a": 0}, "a", 2},
		{"wrong reviews type", []event{{"review.round_completed", `{"verdict":"approve","approved_head_sha":"a","reviews":{"note":"review text"}}`}}, map[string]int{"a": 0}, "a", 1},
		{"wrong seat type", []event{{"review.round_completed", `{"verdict":"approve","approved_head_sha":"a","reviews":[{"verdict":"approve"},"review text"]}`}}, map[string]int{"a": 0}, "a", 1},
		{"null and empty seats", []event{{"review.round_completed", `{"verdict":"approve","approved_head_sha":"a","reviews":null,"carried_seats":[]}`}}, map[string]int{"a": 0}, "a", 1},
		{"undecodable skip", []event{roundEvent("a", "approve", "approve"), {"review.refresh_skipped", `["review text"]`}}, map[string]int{"a": 0}, "a", 2},
		{"null skip", []event{roundEvent("a", "approve", "approve"), {"review.refresh_skipped", `null`}}, map[string]int{"a": 1}, "a", 2},
	} {
		task := newTask("agent reviews "+tc.name, "conveyor", core.TaskAwaiting)
		for i, item := range tc.events {
			// Pairs of events share an instant, so the ID breaks the tie.
			requireOK(t, st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: item.kind, ActorRole: core.ActorSystem, At: base.Add(time.Duration(i/2) * time.Second), Payload: json.RawMessage(item.payload)}))
		}
		all, err := st.ListEvents(ctx, task.ID)
		requireOK(t, err)
		read, err := st.ListAgentReviewEvidence(ctx, []string{"missing-task", task.ID})
		requireOK(t, err)
		got, want := read[task.ID], store.SelectAgentReviewEvidence(all)
		if len(got) != tc.rows || len(want) != tc.rows || len(read) != min(tc.rows, 1) {
			t.Fatalf("%s: read %d rows and selected %d of %d tasks, want %d", tc.name, len(got), len(want), len(read), tc.rows)
		}
		for i := range got {
			var gotValue, wantValue any
			requireOK(t, json.Unmarshal(got[i].Payload, &gotValue))
			requireOK(t, json.Unmarshal(want[i].Payload, &wantValue))
			if got[i].ID != want[i].ID || got[i].Kind != want[i].Kind || !got[i].At.Equal(want[i].At) || !reflect.DeepEqual(gotValue, wantValue) {
				t.Fatalf("%s: row %d=%s %s, want %s %s", tc.name, i, got[i].Kind, got[i].Payload, want[i].Kind, want[i].Payload)
			}
			if strings.Contains(string(got[i].Payload), "review text") {
				t.Fatalf("%s: row %d carries review text: %s", tc.name, i, got[i].Payload)
			}
		}
		for head, count := range tc.counts {
			if bounded, full := store.ApprovingAgentReviewsAt(got, head), store.ApprovingAgentReviewsAt(all, head); bounded != count || full != count {
				t.Fatalf("%s: reviews at %s bounded=%d full=%d, want %d", tc.name, head, bounded, full, count)
			}
		}
		if bounded, full := store.LatestReviewedHead(got), store.LatestReviewedHead(all); bounded != tc.latest || full != tc.latest {
			t.Fatalf("%s: latest head bounded=%q full=%q, want %q", tc.name, bounded, full, tc.latest)
		}
		foreign, err := st.ListAgentReviewEvidence(store.WithWorkspace(ctx, x.Workspace+"-reviews-foreign"), []string{task.ID})
		if err != nil || len(foreign) != 0 {
			t.Fatalf("%s: foreign evidence=%+v err=%v", tc.name, foreign, err)
		}
	}
	empty, err := st.ListAgentReviewEvidence(ctx, nil)
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty evidence=%+v err=%v", empty, err)
	}
}
