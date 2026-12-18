package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

func gateMergeServer(t *testing.T) *Server {
	t.Helper()
	st := store.NewMemory()
	if err := st.CreateTask(store.WithActor(context.Background(), store.SystemActor()), core.Task{ID: "gate", State: core.TaskAwaiting, GateKind: core.GateKindMergeApproval, ReviewedHeadSHA: "reviewed-head"}); err != nil {
		t.Fatal(err)
	}
	s := NewServer(st)
	s.BearerToken = "token"
	s.OnMerge = func(context.Context, core.Task, core.Actor) error {
		t.Error("approved-task merge used at the gate")
		return nil
	}
	return s
}

// TestMergeTaskAtGateRoutesToGateMerge pins DEC-64(1): a merge POST at the
// merge_approval gate runs the one-act merge as the authenticated operator and
// answers readiness refusals as 409 {error, readiness}.
func TestMergeTaskAtGateRoutesToGateMerge(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		answer     error
		wantStatus int
		wantBody   string
	}{
		{name: "merged", wantStatus: http.StatusOK, wantBody: `"merged"`},
		// Each readiness state answers the shared refusal body with its own
		// code and next step, and keeps the readiness state at the top level
		// (req-refusal-next-step AC-1.1, AC-1.3; DEC-64(2,3)).
		{name: "not ready", answer: &dispatch.ErrGateMergeNotReady{State: "STALE"}, wantStatus: http.StatusConflict,
			wantBody: `{"error":"merge_head_changed","message":"New commits need review. Conveyor will review them and bring this card back when they pass.","unchanged":"Conveyor did not merge the pull request.","next_step":{"actor":"factory","text":"Conveyor reviews the new commits and brings the merge card back after the review passes."},"readiness":"STALE"}`},
		// A moved head started the review of the new commits
		// (req-review-gates-evidence AC-4.7; DEC-185(3)).
		{name: "review started", answer: &dispatch.ErrGateMergeNotReady{State: "STALE", Refresh: dispatch.GateRefreshStarted}, wantStatus: http.StatusConflict,
			wantBody: `{"error":"merge_review_started","message":"The pull request changed. Conveyor started reviewing the new commits. The merge card will return after review passes.","unchanged":"Conveyor recorded no approval and did not merge.","next_step":{"actor":"factory","text":"Conveyor reviews the new commits and brings the merge card back after the review passes."},"readiness":"STALE"}`},
		{name: "reviewed head updated", answer: &dispatch.ErrGateMergeNotReady{State: "STALE", Refresh: dispatch.GateRefreshSkipped}, wantStatus: http.StatusConflict,
			wantBody: `{"error":"merge_review_updated","message":"The pull request changed. Conveyor updated the reviewed head without another review. Check the merge card again.","unchanged":"Conveyor recorded no approval and did not merge.","next_step":{"actor":"operator","text":"There is no action to take here. Check the task status.","tool":"get_task_status({\"task_id\":\"gate\"})","command":"conveyor task status gate"},"readiness":"STALE"}`},
		{name: "conflicting", answer: &dispatch.ErrGateMergeNotReady{State: "CONFLICTING"}, wantStatus: http.StatusConflict,
			wantBody: `{"error":"merge_conflicting","message":"The pull request has a merge conflict with its base branch.","unchanged":"Conveyor did not merge the pull request.","next_step":{"actor":"operator","text":"Request changes on the task, so that an agent resolves the conflict.","command":"conveyor task request-changes gate -f \u003cfeedback\u003e"},"readiness":"CONFLICTING"}`},
		{name: "unknown", answer: &dispatch.ErrGateMergeNotReady{State: "UNKNOWN"}, wantStatus: http.StatusConflict, wantBody: `"error":"merge_readiness_unknown"`},
		{name: "unknown fix pending", answer: &dispatch.ErrGateMergeNotReady{State: "UNKNOWN", Cause: dispatch.GateUnknownFixPending}, wantStatus: http.StatusConflict, wantBody: `"error":"merge_fix_pending"`},
		{name: "merged head mismatch", answer: &dispatch.ErrGateMergeNotReady{State: "MERGED_HEAD_MISMATCH"}, wantStatus: http.StatusConflict, wantBody: `"error":"merge_merged_head_mismatch","message":"GitHub merged the pull request at a commit that is not the reviewed commit.","unchanged":"Conveyor did not record the merge."`},
		{name: "unconfirmed", answer: dispatch.ErrGateMergeUnconfirmed, wantStatus: http.StatusConflict, wantBody: `"error":"merge_unconfirmed"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := gateMergeServer(t)
			var actors []core.Actor
			s.OnGateMerge = func(_ context.Context, task core.Task, actor core.Actor) (core.Task, error) {
				actors = append(actors, actor)
				if tc.answer != nil {
					return task, tc.answer
				}
				task.State = core.TaskMerged
				return task, nil
			}
			request := httptest.NewRequest(http.MethodPost, "/v1/tasks/gate/merge", nil)
			request.Header.Set("Authorization", "Bearer token")
			response := httptest.NewRecorder()
			s.Handler().ServeHTTP(response, request)
			if response.Code != http.StatusOK {
				t.Logf("REFUSAL-ROW gate %s %d %s", tc.name, response.Code, strings.TrimSpace(response.Body.String()))
			}
			if response.Code != tc.wantStatus || !strings.Contains(response.Body.String(), tc.wantBody) || len(actors) != 1 || actors[0].ID == "" {
				t.Fatalf("status=%d body=%s actors=%+v", response.Code, response.Body.String(), actors)
			}
		})
	}
	s := gateMergeServer(t)
	s.OnGateMerge = func(context.Context, core.Task, core.Actor) (core.Task, error) {
		t.Error("unauthenticated merge reached the dispatcher")
		return core.Task{}, nil
	}
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/v1/tasks/gate/merge", nil))
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status=%d", response.Code)
	}
}

// TestNextActionMergeChoiceUsesLastKnownReadiness pins DEC-64(3): the
// next-action read offers merge from the cached gate peek and never calls the
// forge itself.
func TestNextActionMergeChoiceUsesLastKnownReadiness(t *testing.T) {
	t.Parallel()
	s := gateMergeServer(t)
	reads := 0
	s.OnMergeReadiness = func(context.Context, core.Task) (dispatch.MergeReadiness, error) {
		reads++
		return dispatch.MergeReadiness{State: "MERGEABLE", HeadSHA: "head", Number: 7}, nil
	}
	s.Workspace = "demo"
	ctx := store.WithWorkspace(context.Background(), "demo")
	task, err := s.Store.GetTask(store.WithActor(ctx, store.SystemActor()), "gate")
	if err != nil {
		t.Fatal(err)
	}
	refusal := func() string {
		opts := store.NextActionOptions{MergeReadiness: s.mergeReadiness.lastKnown}
		action, err := store.ReadNextAction(store.WithActor(ctx, store.SystemActor()), s.Store, "gate", opts)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range action.Details.Refusals {
			if r.Choice == "merge" {
				return r.Text
			}
		}
		return ""
	}
	if got := refusal(); got != "merge readiness UNKNOWN" || reads != 0 {
		t.Fatalf("before peek refusal=%q reads=%d", got, reads)
	}
	// A run-gate peek at the reviewed head is reused by next-action; a
	// replaced reviewed head misses.
	if _, err := s.mergeReadiness.read(ctx, task, s.OnMergeReadiness); err != nil {
		t.Fatal(err)
	}
	if got := refusal(); got != "" || reads != 1 {
		t.Fatalf("reused refusal=%q reads=%d", got, reads)
	}
	replaced := task
	replaced.ReviewedHeadSHA = "replaced-head"
	if got := s.mergeReadiness.lastKnown(ctx, replaced); got != nil {
		t.Fatalf("replaced head reused %+v", got)
	}
	if got := s.mergeReadiness.lastKnown(ctx, task); got == nil || got.State != "MERGEABLE" {
		t.Fatalf("reviewed head miss %+v", got)
	}
	s.mergeReadiness.forget(ctx, task.ID)
	// The task detail read caches the gate peek for the next-action read.
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, authenticatedMemoryRead(s, httptest.NewRequest(http.MethodGet, "/v1/tasks/gate/activity", nil)))
	if response.Code != http.StatusOK {
		t.Fatalf("detail status=%d body=%s", response.Code, response.Body.String())
	}
	if got := refusal(); got != "" || reads != 2 {
		t.Fatalf("after peek refusal=%q reads=%d", got, reads)
	}
}

// TestTaskRunReadinessKeyFollowsReviewedHeadAtGate: at merge_approval a
// leftover approved head never masks a replaced reviewed head (DEC-64(3)).
func TestTaskRunReadinessKeyFollowsReviewedHeadAtGate(t *testing.T) {
	gate := core.Task{State: core.TaskAwaiting, GateKind: core.GateKindMergeApproval, ApprovedHeadSHA: "old-approval", ReviewedHeadSHA: "a"}
	replaced := gate
	replaced.ReviewedHeadSHA = "b"
	if mergeReadinessKey(gate) == mergeReadinessKey(replaced) {
		t.Fatal("replaced reviewed head reused the gate cache key")
	}
	approved := core.Task{State: core.TaskApproved, ApprovedHeadSHA: "approved", ReviewedHeadSHA: "a"}
	moved := approved
	moved.ReviewedHeadSHA = "b"
	if mergeReadinessKey(approved) != mergeReadinessKey(moved) {
		t.Fatal("approved task key must follow the approved head")
	}
}

// TestApproveAtGateOnAMovedHeadAnswersTheStartedReview: an approve
// intervention at the merge gate whose head moved answers 409 with the
// dispatcher's message in the ordinary intervention envelope and records no
// intervention (req-review-gates-evidence AC-4.7; DEC-185(3)).
func TestApproveAtGateOnAMovedHeadAnswersTheStartedReview(t *testing.T) {
	t.Parallel()
	s := gateMergeServer(t)
	s.OnIntervention = func(context.Context, core.Task, core.Job, core.Intervention) error {
		return &dispatch.ErrGateMergeNotReady{State: "STALE", Refresh: dispatch.GateRefreshStarted}
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/tasks/gate/review", strings.NewReader(`{"action":"approve","reason_code":"approved"}`))
	request.Header.Set("Authorization", "Bearer token")
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, request)
	if body, ok := core.ParseRefusalBody(response.Body.Bytes()); response.Code != http.StatusConflict || !ok || body.Error != dispatch.MergeReviewStartedCode || body.Message != dispatch.GateRefreshStartedMessage || body.NextStep.Actor != core.RefusalFactory {
		t.Fatalf("status=%d body=%q", response.Code, response.Body.String())
	}
	items, err := s.Store.ListInterventions(store.WithActor(context.Background(), store.SystemActor()), "gate")
	if err != nil || len(items) != 0 {
		t.Fatalf("interventions=%+v err=%v", items, err)
	}
}
