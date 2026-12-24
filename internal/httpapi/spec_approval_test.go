package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func TestSpecApprovalBypassMergeGateInterventions(t *testing.T) {
	for _, action := range []core.InterventionAction{core.InterventionApprove, core.InterventionRedirect} {
		t.Run(string(action), func(t *testing.T) {
			ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
			st := store.NewMemory()
			task := core.Task{
				ID: "spec-bypass-" + string(action), Workspace: "demo", Repo: "conveyor",
				PolicyVersion: 1, SpecApproval: false, MergeApproval: true,
				State: core.TaskRunning, NextStage: core.StageReview, ReviewedHeadSHA: "reviewed-head", CreatedAt: time.Now(),
			}
			if err := st.CreateTask(ctx, task); err != nil {
				t.Fatal(err)
			}
			job := core.Job{ID: task.ID + "-review", TaskID: task.ID, Stage: core.StageReview, State: core.JobDone}
			if err := st.CreateJob(ctx, job); err != nil {
				t.Fatal(err)
			}
			gate, err := taskops.New(st).Perform(ctx, task.ID, taskops.Command{
				Kind: core.TaskGateMerge, RecoveryStage: core.StageImplement, ProjectStages: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			task = gate.Task
			cfg := &config.Config{Workspace: "demo"}
			dispatcher := dispatch.New(st, cfg, nil)
			server := NewServer(st)
			server.Workspace, server.BearerToken = "demo", "token"
			server.OnIntervention = dispatcher.HandleIntervention
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, authenticatedSpecApprovalRequest(
				http.MethodPost, "/v1/tasks/"+task.ID+"/review",
				fmt.Sprintf(`{"action":%q,"reason_code":"operator-action"}`, action),
			))
			if response.Code != http.StatusAccepted {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
			current, err := st.GetTask(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if action == core.InterventionApprove {
				if current.State != core.TaskApproved || current.ApprovedHeadSHA != "reviewed-head" {
					t.Fatalf("approved task=%+v", current)
				}
			} else if current.State != core.TaskQueued || current.NextStage != core.StageImplement {
				t.Fatalf("redirected task=%+v", current)
			}
			if count, countErr := st.CountEvents(ctx, task.ID, "intervention."+string(action)); countErr != nil || count != 1 {
				t.Fatalf("intervention events=%d err=%v", count, countErr)
			}
		})
	}
}

func authenticatedSpecApprovalRequest(method, path, body string) *http.Request {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer token")
	request.Header.Set("Content-Type", "application/json")
	return request
}

// TestTriageRetryRouteOpensFreshBounceWindow proves the Retry at a triage job
// failure, a redirect posted to POST /v1/tasks/{id}/review, returns the task
// to triage and records a human intervention, so the invalid outputs before
// it no longer count toward the bounce limit (component-triage invariant 26;
// req-operator-next-action AC-2.2).
func TestTriageRetryRouteOpensFreshBounceWindow(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	task := core.Task{ID: "triage-retry", Workspace: "demo", Repo: "conveyor", PolicyVersion: 1, State: core.TaskRunning, NextStage: core.StageTriage, CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	job := core.Job{ID: task.ID + "-triage-2", TaskID: task.ID, Stage: core.StageTriage, State: core.JobDone}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	for _, event := range []core.Event{
		{TaskID: task.ID, JobID: job.ID, Kind: "triage.output_invalid", Payload: core.JSONPayload(map[string]string{"error": "triage summary is required"})},
		{TaskID: task.ID, JobID: job.ID, Kind: "triage.output_invalid", Payload: core.JSONPayload(map[string]string{"error": "triage summary is required"})},
		{TaskID: task.ID, JobID: job.ID, Kind: "pipeline.bounce_limit", Payload: core.JSONPayload(map[string]any{"source": "triage.output_invalid", "window": 2, "max_bounces": 2})},
		{TaskID: task.ID, JobID: job.ID, Kind: "job.failed", Payload: core.JSONPayload(map[string]any{"error": "Triage output stayed invalid after 2 attempts, so triage has no outcome. Last validation error: triage summary is required", "source": "triage.output_invalid"})},
	} {
		if err := st.AppendEvent(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := taskops.New(st).Perform(ctx, task.ID, taskops.Command{Kind: core.TaskJobFail, RecoveryStage: core.StageTriage, ProjectStages: true}); err != nil {
		t.Fatal(err)
	}
	if count, err := st.CountEventsSinceHumanIntervention(ctx, task.ID, "triage.output_invalid"); err != nil || count != 2 {
		t.Fatalf("window before retry=%d err=%v", count, err)
	}
	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	server.OnIntervention = dispatch.New(st, &config.Config{Workspace: "demo"}, nil).HandleIntervention
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, authenticatedSpecApprovalRequest(http.MethodPost, "/v1/tasks/"+task.ID+"/review",
		`{"action":"redirect","reason_code":"changes-requested","comment":"Retry triage from its recorded recovery stage after the failed attempt."}`))
	if response.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	current, err := st.GetTask(ctx, task.ID)
	if err != nil || current.State != core.TaskQueued || current.NextStage != core.StageTriage {
		t.Fatalf("after retry task=%+v err=%v", current, err)
	}
	if count, err := st.CountEventsSinceHumanIntervention(ctx, task.ID, "triage.output_invalid"); err != nil || count != 0 {
		t.Fatalf("window after retry=%d err=%v, want a fresh window", count, err)
	}
}

// TestApproveAtStageSourcedBounceLimit proves the review route refuses an
// approve at a gate no review reached with the predicate the next action uses
// to withhold it. A review_bounce_limit gate that planning reached with
// invalid output, and a job_failure gate, answer 409 with the
// approve_without_review code whether or not an earlier review round recorded
// a head. The task stays at its gate with no approved head, no intervention,
// and no event written, and the next action still withholds Approve and
// offers redirect and reject. A review-sourced limit, recorded without a
// source or from review's invalid output, keeps today's approve
// (component-next-action invariants 7, 18; component-task-lifecycle invariant
// 54; req-operator-next-action AC-1.4).
func TestApproveAtStageSourcedBounceLimit(t *testing.T) {
	for _, tc := range []struct {
		name     string
		gate     core.TaskCommand
		recovery core.Stage
		events   []core.Event
		head     string
		refused  bool
	}{
		{name: "planning limit without a reviewed head", gate: core.TaskStageBounceLimit, recovery: core.StageSpec, events: planningLimitEvents(), refused: true},
		{name: "planning limit with a head from an earlier review", gate: core.TaskStageBounceLimit, recovery: core.StageSpec, events: planningLimitEvents(), head: "earlier-reviewed-head", refused: true},
		{name: "job failure with a head from an earlier review", gate: core.TaskJobFail, recovery: core.StageImplement, events: []core.Event{{Kind: "job.failed", Payload: core.JSONPayload(map[string]any{"error": "implementation failed"})}}, head: "earlier-reviewed-head", refused: true},
		{name: "triage job failure", gate: core.TaskJobFail, recovery: core.StageTriage, events: []core.Event{{Kind: "job.failed", Payload: core.JSONPayload(map[string]any{"error": "invalid", "source": "triage.output_invalid"})}}, refused: true},
		{name: "review round limit without a source", gate: core.TaskStageBounceLimit, recovery: core.StageImplement, events: []core.Event{{Kind: "pipeline.bounce_limit", Payload: core.JSONPayload(map[string]any{"count": 3, "window": 3, "max_bounces": 3})}}, head: "reviewed-head"},
		{name: "review invalid output limit", gate: core.TaskStageBounceLimit, recovery: core.StageReview, events: []core.Event{{Kind: "pipeline.bounce_limit", Payload: core.JSONPayload(map[string]any{"source": core.ReviewOutputInvalidSource, "window": 3, "max_bounces": 3})}}, head: "reviewed-head"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
			st := store.NewMemory()
			task := core.Task{ID: "gate-approve", Workspace: "demo", Repo: "conveyor", PolicyVersion: 1, State: core.TaskRunning, NextStage: tc.recovery, ReviewedHeadSHA: tc.head, CreatedAt: time.Now()}
			if err := st.CreateTask(ctx, task); err != nil {
				t.Fatal(err)
			}
			job := core.Job{ID: task.ID + "-1", TaskID: task.ID, Stage: tc.recovery, State: core.JobDone}
			if err := st.CreateJob(ctx, job); err != nil {
				t.Fatal(err)
			}
			for _, event := range tc.events {
				event.TaskID, event.JobID = task.ID, job.ID
				if err := st.AppendEvent(ctx, event); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := taskops.New(st).Perform(ctx, task.ID, taskops.Command{Kind: tc.gate, RecoveryStage: tc.recovery, ProjectStages: true}); err != nil {
				t.Fatal(err)
			}
			action, err := store.ReadNextAction(ctx, st, task.ID, store.NextActionOptions{})
			if err != nil {
				t.Fatal(err)
			}
			offered := len(action.Choices) > 0 && action.Choices[0].ID == "approve"
			if offered == tc.refused {
				t.Fatalf("next action choices=%+v refusals=%+v, want approve offered=%t", action.Choices, action.Details.Refusals, !tc.refused)
			}
			eventsBefore, _ := st.ListEvents(ctx, task.ID)
			server := NewServer(st)
			server.Workspace, server.BearerToken = "demo", "token"
			server.OnIntervention = dispatch.New(st, &config.Config{Workspace: "demo"}, nil).HandleIntervention
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, authenticatedSpecApprovalRequest(http.MethodPost, "/v1/tasks/"+task.ID+"/review", `{"action":"approve","reason_code":"approved"}`))
			current, err := st.GetTask(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.refused {
				if response.Code != http.StatusAccepted || current.State != core.TaskApproved || current.ApprovedHeadSHA != tc.head {
					t.Fatalf("status=%d body=%s task=%+v, want today's approve", response.Code, response.Body.String(), current)
				}
				return
			}
			var body map[string]string
			if response.Code != http.StatusConflict || json.Unmarshal(response.Body.Bytes(), &body) != nil ||
				body["error"] != core.ApproveWithoutReviewCode || body["message"] != core.ApproveWithoutReviewRefusal {
				t.Fatalf("status=%d body=%s, want 409 %s", response.Code, response.Body.String(), core.ApproveWithoutReviewCode)
			}
			if strings.Contains(body["message"], task.ID) || (tc.head != "" && strings.Contains(body["message"], tc.head)) || strings.Contains(body["message"], core.ApproveWithoutReviewCode) {
				t.Fatalf("refusal %q interpolates an identifier", body["message"])
			}
			if current.State != core.TaskAwaiting || current.ApprovedHeadSHA != "" || current.GateKind == "" {
				t.Fatalf("after a refused approve task=%+v, want it at its gate", current)
			}
			if interventions, err := st.ListInterventions(ctx, task.ID); err != nil || len(interventions) != 0 {
				t.Fatalf("interventions=%+v err=%v, want none recorded", interventions, err)
			}
			if eventsAfter, _ := st.ListEvents(ctx, task.ID); len(eventsAfter) != len(eventsBefore) {
				t.Fatalf("events grew from %d to %d on a refused approve", len(eventsBefore), len(eventsAfter))
			}
			again, err := store.ReadNextAction(ctx, st, task.ID, store.NextActionOptions{})
			if err != nil || len(again.Choices) != 2 || again.Choices[0].ID != "redirect" || again.Choices[1].ID != "reject" {
				t.Fatalf("next action after the refusal=%+v err=%v, want redirect and reject still offered", again.Choices, err)
			}
		})
	}
}

func planningLimitEvents() []core.Event {
	return []core.Event{
		{Kind: "spec.output_invalid", Payload: core.JSONPayload(map[string]string{"error": "plan markdown is required"})},
		{Kind: "pipeline.bounce_limit", Payload: core.JSONPayload(map[string]any{"source": "spec.output_invalid", "window": 1, "max_bounces": 1})},
	}
}

// planGateRouteStore observes the move that a person's plan approval asks for,
// and can fail it once.
type planGateRouteStore struct {
	store.Store
	failOnce      bool
	moves         int
	approvedFirst bool
}

func (s *planGateRouteStore) ApplyTaskCommand(ctx context.Context, lease taskops.TaskLease, id string, command taskops.Command) (core.Task, error) {
	if command.Kind == core.TaskInterventionApproveSpec {
		s.moves++
		events, err := s.Store.ListEvents(ctx, id)
		if err != nil {
			return core.Task{}, err
		}
		s.approvedFirst = store.HasPersonPlanApproval(events, id, 1)
		if s.failOnce {
			s.failOnce = false
			return core.Task{}, errors.New("injected move failure")
		}
	}
	return s.Store.ApplyTaskCommand(ctx, lease, id, command)
}

// A person's approval through the review route records that person on the
// plan version and on the intervention, and moves the task to implementation.
// A move that fails after the approval committed answers an error, records no
// intervention, and is finished by the next dispatch.
func TestPersonGateApprovalRoute(t *testing.T) {
	const plan = "# Plan\n\n- AC-1: a person approves."
	for _, tc := range []struct {
		name     string
		stranded bool
		fail     bool
	}{
		{name: "waiting plan"},
		{name: "plan that only the retired path approved", stranded: true},
		{name: "failed move", fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
			st := &planGateRouteStore{Store: store.NewMemory()}
			task := core.Task{
				ID: core.NewTaskID(), Workspace: "demo", Repo: "conveyor", PolicyVersion: 1, State: core.TaskRunning, NextStage: core.StageSpec, PlanState: core.PlanNeeded,
				SetupContract: config.PolicyContract{Risk: &riskpolicy.Policy{Mode: riskpolicy.ModeEnforce, Tiers: riskpolicy.DefaultTable()}}, CreatedAt: time.Now(),
			}
			if err := st.CreateTask(ctx, task); err != nil {
				t.Fatal(err)
			}
			if _, err := taskops.New(st).Perform(ctx, task.ID, taskops.Command{Kind: core.TaskGateSpec, RecoveryStage: core.StageImplement, ProjectStages: true,
				PlanState:   &taskops.PlanStateMove{To: core.PlanAwaitingApproval, Cause: core.PlanCausePlanSubmitted},
				PlanVersion: &core.SpecVersion{Content: plan, Acceptance: []byte(`[]`), Decomposition: []byte(`[]`)}}); err != nil {
				t.Fatal(err)
			}
			orders, err := st.ListTaskRiskOrders(ctx, task.ID)
			if err != nil || len(orders) != 1 {
				t.Fatalf("risk orders=%+v err=%v", orders, err)
			}
			if _, err := taskops.ExecuteWorkOrder(ctx, st, task.ID, core.WorkOrderCmdCancel, func(lease taskops.TaskLease) (core.WorkOrder, error) {
				order, _, err := st.CancelRiskOrderCommand(ctx, lease, store.RiskOrderCancelRequest{WorkOrderID: orders[0].Order.ID, Reason: "cancelled"})
				return order, err
			}); err != nil {
				t.Fatal(err)
			}
			systemApprovals := 0
			if tc.stranded {
				if err := st.ApproveSpecVersion(ctx, task.ID, 1); err != nil {
					t.Fatal(err)
				}
				systemApprovals = 1
			}
			st.failOnce = tc.fail

			dispatcher := dispatch.New(st, &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "conveyor", Base: "main"}},
				Routing: config.Routing{Stages: map[string]config.StageRoute{string(core.StageImplement): {Execution: config.ExecutionMCP}}}}, nil)
			dispatcher.DisableMemoryQueueForTest()
			server := NewServer(st)
			server.Workspace, server.BearerToken = "demo", "token"
			server.OnIntervention = dispatcher.HandleIntervention
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, authenticatedSpecApprovalRequest(http.MethodPost, "/v1/tasks/"+task.ID+"/review", `{"action":"approve","reason_code":"approved"}`))

			person := store.UserActorID("local-operator")
			state := func() (current core.Task, people, others int, interventions []core.Intervention) {
				t.Helper()
				current, err := st.GetTask(ctx, task.ID)
				if err != nil {
					t.Fatal(err)
				}
				events, err := st.ListEvents(ctx, task.ID)
				if err != nil {
					t.Fatal(err)
				}
				for _, event := range events {
					if event.Kind != store.PlanApprovedEventKind || !store.PlanApprovedPayloadNames(event.Payload, 1) {
						continue
					}
					if event.ActorRole == core.ActorUser && event.ActorID == person {
						people++
					} else {
						others++
					}
				}
				if interventions, err = st.ListInterventions(ctx, task.ID); err != nil {
					t.Fatal(err)
				}
				return current, people, others, interventions
			}
			current, people, others, interventions := state()
			if people != 1 || others != systemApprovals || st.moves != 1 || !st.approvedFirst {
				t.Fatalf("person's approvals=%d others=%d moves=%d approval before the move=%t", people, others, st.moves, st.approvedFirst)
			}
			if !tc.fail {
				if response.Code != http.StatusAccepted || current.State != core.TaskQueued || current.NextStage != core.StageImplement {
					t.Fatalf("status=%d task=%+v body=%s", response.Code, current, response.Body)
				}
				if len(interventions) != 1 || interventions[0].Action != core.InterventionApprove || interventions[0].ActorID != person || interventions[0].ActorRole != core.ActorUser {
					t.Fatalf("interventions=%+v, want the person's approve", interventions)
				}
				return
			}
			if response.Code != http.StatusInternalServerError || len(interventions) != 0 || current.State != core.TaskAwaiting || current.GateKind != core.GateKindPlanApproval {
				t.Fatalf("failed move status=%d interventions=%+v task=%+v", response.Code, interventions, current)
			}
			if err := dispatcher.DispatchNow(ctx, task.ID); err != nil {
				t.Fatal(err)
			}
			current, people, others, _ = state()
			if current.State != core.TaskQueued || current.NextStage != core.StageImplement || people != 1 || others != 0 {
				t.Fatalf("recovered task=%+v people=%d others=%d", current, people, others)
			}
		})
	}
}
