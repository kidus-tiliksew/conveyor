package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/pack"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

func TestRequestChangesBouncesThroughSharedContextAndAttention(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	task := core.Task{
		ID: "merge-gate-request", Workspace: "demo", Repo: "conveyor", BaseBranch: "main",
		Branch: "conveyor/task-merge-gate-request", State: core.TaskRunning,
		NextStage: core.StageReview, RecoveryStage: core.StageImplement, CreatedAt: time.Now().UTC(),
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	reviewJob := core.Job{ID: task.ID + "-review-1-seat-1", TaskID: task.ID, Stage: core.StageReview, State: core.JobDone, StartedAt: time.Now().UTC()}
	if err := st.CreateJob(ctx, reviewJob); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "work_order.claimed", Payload: core.JSONPayload(core.WorkOrder{ID: task.ID + "-implement-1", Stage: core.StageImplement, ClaimantID: "worker-1"})}); err != nil {
		t.Fatal(err)
	}
	if _, err := taskops.New(st).Perform(ctx, task.ID, taskops.Command{Kind: core.TaskGateMerge, RecoveryStage: core.StageImplement, ProjectStages: true}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Workspace: "demo", MaxBounces: 3, WorkOrderQueueTimeout: time.Hour,
		Routing: config.Routing{Stages: map[string]config.StageRoute{
			"implement": {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"},
		}},

		Repos: []config.Repo{{Name: "conveyor", Base: "main"}},
	}
	dispatcher := dispatch.New(st, cfg, nil)
	server := NewServer(st)
	server.BearerToken, server.Workspace = "user-token", "demo"
	server.InvitationSessions = &invitationSessionFixture{credential: core.AuthenticatedCredential{
		ID: "session_local", OwnerUserID: "local-operator", Kind: core.CredentialUser,
		Scope: core.CredentialScopeOperator, Method: core.CredentialMethodSession,
	}}
	server.ConfigProvider = func(context.Context) (*config.Config, error) { return cfg, nil }
	var dispatchErr error
	server.OnCreate = func(callCtx context.Context, id string) { dispatchErr = dispatcher.DispatchNow(callCtx, id) }
	activityRequest := httptest.NewRequest(http.MethodGet, "/v1/tasks/"+task.ID+"/activity", nil)
	authenticatedMemoryRead(server, activityRequest)
	activityResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(activityResponse, activityRequest)
	if activityResponse.Code != http.StatusOK || !strings.Contains(activityResponse.Body.String(), `"at_merge_gate":true`) {
		t.Fatalf("activity status=%d body=%s", activityResponse.Code, activityResponse.Body.String())
	}

	feedback := "Keep this line exactly.\n\n  Preserve the indentation too."
	body, _ := json.Marshal(map[string]string{"feedback": feedback})
	missingProof := httptest.NewRequest(http.MethodPost, "/v1/tasks/"+task.ID+"/request-changes", bytes.NewReader(body))
	missingProof.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: "session-secret"})
	missingProofResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(missingProofResponse, missingProof)
	if missingProofResponse.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF proof status=%d body=%s", missingProofResponse.Code, missingProofResponse.Body.String())
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/tasks/"+task.ID+"/request-changes", bytes.NewReader(body))
	request.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: "session-secret"})
	request.Header.Set("X-Conveyor-CSRF", "1")
	request.Header.Set("Origin", "http://example.com")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusAccepted || dispatchErr != nil {
		t.Fatalf("status=%d body=%s dispatch=%v", response.Code, response.Body.String(), dispatchErr)
	}
	updated, err := st.GetTask(ctx, task.ID)
	if err != nil || updated.State != core.TaskQueued || updated.NextStage != core.StageImplement || updated.Hold {
		t.Fatalf("task=%+v err=%v", updated, err)
	}
	orders, err := st.ListTaskWorkOrders(ctx, task.ID)
	if err != nil || len(orders) != 1 || orders[0].Stage != core.StageImplement || orders[0].State != core.WorkOrderQueued || !orders[0].Claimable {
		t.Fatalf("orders=%+v err=%v", orders, err)
	}
	// The bounce re-queues an ordinary eligible order and writes no hold
	// (DEC-125(3)).
	events, err := st.ListEvents(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if strings.HasPrefix(event.Kind, "task.hold") {
			t.Fatalf("bounce appended a hold event: %+v", event)
		}
	}
	interventions, err := st.ListInterventions(ctx, task.ID)
	if err != nil || len(interventions) != 1 || interventions[0].ActorID != "user:local-operator" || interventions[0].Comment != feedback {
		t.Fatalf("interventions=%+v err=%v", interventions, err)
	}
	markers, err := st.ListActivityMarkers(ctx)
	action, actionErr := store.ReadNextAction(ctx, st, updated.ID, store.NextActionOptions{})
	if err != nil || actionErr != nil || len(markers) != 1 || !markers[0].UserChangesRequested || action.Label == "" || store.TaskNeedsAttention(action) != (action.Actor == "operator") {
		t.Fatalf("markers=%+v action=%+v err=%v actionErr=%v", markers, action, err, actionErr)
	}
	bundle, err := pack.Load("../../pack")
	if err != nil {
		t.Fatal(err)
	}
	assembled, err := (&workorder.Service{Store: st, Pack: bundle, ConfigProvider: server.ConfigProvider}).GetVisible(ctx, orders[0].ID)
	if err != nil || len(assembled.PriorFeedback) != 1 || assembled.PriorFeedback[0] != feedback {
		t.Fatalf("prior feedback=%q err=%v", assembled.PriorFeedback, err)
	}
	claimed, err := storetest.For(st).ClaimWorkOrder(ctx, orders[0].ID, core.WorkOrderClaim{
		ClaimantID: "worker-1", SessionID: "worker-session", ClientToken: "worker-secret", Agent: "codex", Model: "implementer", Lease: time.Minute,
	})
	if err != nil || claimed.State != core.WorkOrderClaimed {
		t.Fatalf("worker claim=%+v err=%v", claimed, err)
	}
	markers, err = st.ListActivityMarkers(ctx)
	if err != nil || len(markers) != 1 || markers[0].UserChangesRequested {
		t.Fatalf("markers after worker claim=%+v err=%v", markers, err)
	}
	if err = storetest.For(st).UpdateWorkOrder(ctx, claimed, core.WorkOrderCmdSubmitForReview); err != nil {
		t.Fatal(err)
	}
	duplicate := httptest.NewRequest(http.MethodPost, "/v1/tasks/"+task.ID+"/request-changes", bytes.NewReader(body))
	duplicate.Header.Set("Authorization", "Bearer user-token")
	duplicateResponse := httptest.NewRecorder()
	server.Handler().ServeHTTP(duplicateResponse, duplicate)
	if duplicateResponse.Code != http.StatusConflict {
		t.Fatalf("duplicate status=%d body=%s", duplicateResponse.Code, duplicateResponse.Body.String())
	}
}

// Off the gate the refusal names what the state allows, from the route's own
// check and from the store's (req-task-lifecycle-and-queue AC-1.1).
func TestRequestChangesOffGateNamesAllowedChanges(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	for _, test := range []struct {
		name      string
		reviewJob bool
	}{{name: "no review job", reviewJob: false}, {name: "store refusal", reviewJob: true}} {
		t.Run(test.name, func(t *testing.T) {
			st := store.NewMemory()
			task := core.Task{ID: "off-gate", Workspace: "demo", Repo: "conveyor", State: core.TaskRunning, NextStage: core.StageReview, CreatedAt: time.Now().UTC()}
			if err := st.CreateTask(ctx, task); err != nil {
				t.Fatal(err)
			}
			if test.reviewJob {
				if err := st.CreateJob(ctx, core.Job{ID: "off-gate-review-1-seat-1", TaskID: task.ID, Stage: core.StageReview, State: core.JobPending}); err != nil {
					t.Fatal(err)
				}
			}
			server := NewServer(st)
			server.BearerToken, server.Workspace = "token", "demo"
			request := httptest.NewRequest(http.MethodPost, "/v1/tasks/"+task.ID+"/request-changes", strings.NewReader(`{"feedback":"fix it"}`))
			request.Header.Set("Authorization", "Bearer token")
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, request)
			body := response.Body.String()
			if response.Code != http.StatusConflict || !strings.Contains(body, "not at the merge gate") {
				t.Fatalf("status=%d body=%s", response.Code, body)
			}
			for _, alternative := range core.TaskTransitionAlternatives(core.TaskRunning) {
				if !strings.Contains(body, alternative.Command+"->"+alternative.To) {
					t.Fatalf("body=%s does not name %s", body, alternative.Command)
				}
			}
		})
	}
}

func TestApprovedTaskDetailIsNotAtMergeGate(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	task := core.Task{ID: "approved-not-merge-gate", Workspace: "demo", Repo: "conveyor", State: core.TaskApproved, CreatedAt: time.Now().UTC()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	request := httptest.NewRequest(http.MethodGet, "/v1/tasks/"+task.ID+"/activity", nil)
	authenticatedMemoryRead(server, request)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"at_merge_gate":false`) {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestRequestChangesAssignmentAllowsAssigneeAndOperatorOnly(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	if err := store.SetMemoryWorkspaceMember(st, "demo", "usr-assignee", true); err != nil {
		t.Fatal(err)
	}
	fixture := &membershipFixture{
		workspaces: []core.Workspace{{ID: "demo"}},
		roles: map[string]map[string]core.WorkspaceRole{
			"usr-assignee": {"demo": core.WorkspaceRoleContributor},
			"usr-member":   {"demo": core.WorkspaceRoleContributor},
			"usr-operator": {"demo": core.WorkspaceRoleOperator},
		},
	}
	server := NewServer(st)
	server.Workspaces, server.Memberships = fixture, fixture
	server.Credentials = staticCredentialVerifier{
		"assignee-token": {ID: "pat-assignee", OwnerUserID: "usr-assignee", Kind: core.CredentialUser, Scope: core.CredentialScopeUser},
		"member-token":   {ID: "pat-member", OwnerUserID: "usr-member", Kind: core.CredentialUser, Scope: core.CredentialScopeUser},
		"operator-token": {ID: "pat-operator", OwnerUserID: "usr-operator", Kind: core.CredentialUser, Scope: core.CredentialScopeUser},
	}

	for _, test := range []struct {
		name, slug, token string
		want              int
	}{
		{name: "assignee", slug: "assignee", token: "assignee-token", want: http.StatusAccepted},
		{name: "operator", slug: "operator", token: "operator-token", want: http.StatusAccepted},
		{name: "plain non-assignee", slug: "plain-non-assignee", token: "member-token", want: http.StatusNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			task := core.Task{ID: "assigned-merge-gate-" + test.slug, Workspace: "demo", Repo: "conveyor", State: core.TaskRunning, NextStage: core.StageReview, RecoveryStage: core.StageImplement, CreatedAt: time.Now().UTC()}
			if err := st.CreateTask(ctx, task); err != nil {
				t.Fatal(err)
			}
			if _, err := taskops.New(st).SetAssignee(ctx, task.ID, "usr-assignee"); err != nil {
				t.Fatal(err)
			}
			if err := st.CreateJob(ctx, core.Job{ID: task.ID + "-review", TaskID: task.ID, Stage: core.StageReview, State: core.JobDone}); err != nil {
				t.Fatal(err)
			}
			if _, err := taskops.New(st).Perform(ctx, task.ID, taskops.Command{Kind: core.TaskGateMerge, RecoveryStage: core.StageImplement, ProjectStages: true}); err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequest(http.MethodPost, "/v1/tasks/"+task.ID+"/request-changes?workspace_id=demo", bytes.NewBufferString(`{"feedback":"fix it"}`))
			request.Header.Set("Authorization", "Bearer "+test.token)
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, request)
			if response.Code != test.want {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

// TestRequestChangesConnectionAssignmentNeedsSetAssignee proves that on a
// task assigned to a Companion connection, request changes at the merge gate
// is open only to a set_assignee holder: no member is the assignee, so an
// ordinary member and the connection's owner without the grant are refused
// (component-task-lifecycle invariant 40).
func TestRequestChangesConnectionAssignmentNeedsSetAssignee(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	fixture := &membershipFixture{
		workspaces: []core.Workspace{{ID: "demo"}},
		roles: map[string]map[string]core.WorkspaceRole{
			"usr-owner":    {"demo": core.WorkspaceRoleContributor},
			"usr-member":   {"demo": core.WorkspaceRoleContributor},
			"usr-operator": {"demo": core.WorkspaceRoleOperator},
		},
	}
	server := NewServer(st)
	server.Workspaces, server.Memberships = fixture, fixture
	server.Credentials = staticCredentialVerifier{
		"owner-token":    {ID: "pat-owner", OwnerUserID: "usr-owner", Kind: core.CredentialUser, Scope: core.CredentialScopeUser},
		"member-token":   {ID: "pat-member", OwnerUserID: "usr-member", Kind: core.CredentialUser, Scope: core.CredentialScopeUser},
		"operator-token": {ID: "pat-operator", OwnerUserID: "usr-operator", Kind: core.CredentialUser, Scope: core.CredentialScopeUser},
	}
	for _, test := range []struct {
		name, token string
		want        int
	}{
		{name: "set_assignee holder", token: "operator-token", want: http.StatusAccepted},
		{name: "ordinary member", token: "member-token", want: http.StatusNotFound},
		{name: "connection owner without the grant", token: "owner-token", want: http.StatusNotFound},
	} {
		t.Run(test.name, func(t *testing.T) {
			// The plain memory store keeps no connections, so the fixture
			// stores the connection assignee on the task directly.
			task := core.Task{ID: "connection-merge-gate-" + strings.ReplaceAll(test.name, " ", "-"), Workspace: "demo", Repo: "conveyor", State: core.TaskRunning, NextStage: core.StageReview, RecoveryStage: core.StageImplement,
				Assignee: &core.TaskAssignee{CompanionID: "cmp_owned"}, CreatedAt: time.Now().UTC()}
			if err := st.CreateTask(ctx, task); err != nil {
				t.Fatal(err)
			}
			if stored, err := st.GetTask(ctx, task.ID); err != nil || !stored.Assignee.IsCompanion() {
				t.Fatalf("fixture assignee = %+v, %v", stored.Assignee, err)
			}
			if err := st.CreateJob(ctx, core.Job{ID: task.ID + "-review", TaskID: task.ID, Stage: core.StageReview, State: core.JobDone}); err != nil {
				t.Fatal(err)
			}
			if _, err := taskops.New(st).Perform(ctx, task.ID, taskops.Command{Kind: core.TaskGateMerge, RecoveryStage: core.StageImplement, ProjectStages: true}); err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequest(http.MethodPost, "/v1/tasks/"+task.ID+"/request-changes?workspace_id=demo", bytes.NewBufferString(`{"feedback":"fix it"}`))
			request.Header.Set("Authorization", "Bearer "+test.token)
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, request)
			if response.Code != test.want {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}
