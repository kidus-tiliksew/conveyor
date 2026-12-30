package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// rest serves one GET through the full handler with token and returns the body.
func (f *governanceAuthFixture) rest(token, path string) []byte {
	f.t.Helper()
	request := httptest.NewRequest(http.MethodGet, path, nil)
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	f.handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		f.t.Fatalf("GET %s status=%d body=%s", path, response.Code, response.Body.String())
	}
	return response.Body.Bytes()
}

func decodeJSON(t *testing.T, raw []byte) any {
	t.Helper()
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return value
}

// gateTask stores an awaiting plan-approval task with no work order.
func (f *governanceAuthFixture) gateTask(id string, createdAt time.Time) {
	f.t.Helper()
	if err := f.store.CreateTask(f.ctx, core.Task{ID: id, Workspace: governanceWorkspace, Repo: "conveyor", Branch: id, State: core.TaskAwaiting, GateKind: core.GateKindPlanApproval, CreatedAt: createdAt}); err != nil {
		f.t.Fatal(err)
	}
}

// dependentOrder stores a queued implement order whose task depends on
// dependency, so the store derives the blocker the projection reads.
func (f *governanceAuthFixture) dependentOrder(name, dependency string) {
	f.t.Helper()
	f.order(name, core.StageImplement)
	if _, err := f.store.AddTaskDependency(f.ctx, store.DependencyAdditionRequest{TaskID: "gov-task-" + name, DependsOnTaskID: dependency, Reason: "dependency first", RequestID: "dep-" + name}); err != nil {
		f.t.Fatal(err)
	}
}

// TestMCPGetTaskStatusAdmission pins who may read a task's next action over
// MCP (req-operator-next-action AC-5.3). With the agent branch gone, view_workspace
// on the owner's live binding decides: any member reads any task of the workspace
// with no order named, and anyone else is refused as if it did not exist (DEC-19).
func TestMCPGetTaskStatusAdmission(t *testing.T) {
	f := newGovernanceAuthFixture(t)
	f.order("status-other", core.StageImplement)
	claimed := f.order("status-claimed", core.StageImplement)
	f.claimRun(claimed, "usr_status_claimant", "claimed-session")
	read := func(token string, args map[string]any) (string, bool) {
		args["workspace_id"] = governanceWorkspace
		return f.call(token, "get_task_status", args)
	}
	for _, role := range []core.WorkspaceRole{core.WorkspaceRoleViewer, core.WorkspaceRoleExecutor, core.WorkspaceRoleContributor, core.WorkspaceRoleMaintainer, core.WorkspaceRoleOperator} {
		token := f.user("usr_status_"+string(role), role)
		for _, taskID := range []string{"gov-task-status-other", "gov-task-status-claimed"} {
			text, isErr := read(token, map[string]any{"task_id": taskID})
			if isErr {
				t.Fatalf("%s reading %s refused: %s", role, taskID, text)
			}
			var action nextaction.NextAction
			if err := json.Unmarshal([]byte(text), &action); err != nil || action.Kind == "" || action.Label == "" {
				t.Fatalf("%s reading %s result=%s err=%v", role, taskID, text, err)
			}
		}
		if text, isErr := read(token, map[string]any{"task_id": "gov-task-absent"}); !isErr || !strings.Contains(text, store.ErrNotFound.Error()) {
			t.Fatalf("%s reading an absent task isError=%v text=%q", role, isErr, text)
		}
	}
	// The workspace boundary decides, with one answer for an unknown workspace
	// and one the caller has no binding in. Removing a binding applies at once.
	f.credentials["pat-outsider"] = core.AuthenticatedCredential{ID: "pat_outsider", OwnerUserID: "usr_outsider", Kind: core.CredentialUser, Scope: core.CredentialScopeUser}
	outsider, isErr := read("pat-outsider", map[string]any{"task_id": "gov-task-status-other"})
	if !isErr || !strings.Contains(outsider, "workspace_not_found") {
		t.Fatalf("non-member isError=%v text=%q", isErr, outsider)
	}
	absentTask, isErr := read("pat-outsider", map[string]any{"task_id": "gov-task-absent"})
	if !isErr || absentTask != outsider {
		t.Fatalf("non-member naming an absent task isError=%v text=%q, want %q", isErr, absentTask, outsider)
	}
	removed := f.user("usr_status_removed", core.WorkspaceRoleViewer)
	if text, isErr := read(removed, map[string]any{"task_id": "gov-task-status-other"}); isErr {
		t.Fatalf("before removal: %s", text)
	}
	f.members.setRole("usr_status_removed", governanceWorkspace, "")
	if text, isErr := read(removed, map[string]any{"task_id": "gov-task-status-other"}); !isErr || text != outsider {
		t.Fatalf("removed member isError=%v text=%q, want %q", isErr, text, outsider)
	}
	// A member of another workspace cannot read through its own binding.
	f.members.setRole("usr_status_beta", "beta", core.WorkspaceRoleOperator)
	f.credentials["pat-beta"] = core.AuthenticatedCredential{ID: "pat_beta", OwnerUserID: "usr_status_beta", Kind: core.CredentialUser, Scope: core.CredentialScopeUser}
	if text, isErr := read("pat-beta", map[string]any{"task_id": "gov-task-status-other"}); !isErr || text != outsider {
		t.Fatalf("other workspace's member isError=%v text=%q, want %q", isErr, text, outsider)
	}
	if text, isErr := f.call("pat-beta", "get_task_status", map[string]any{"workspace_id": "beta", "task_id": "gov-task-status-other"}); !isErr || !strings.Contains(text, store.ErrNotFound.Error()) {
		t.Fatalf("task of another workspace isError=%v text=%q", isErr, text)
	}
}

// TestMCPGetTaskStatusParity pins one derivation (DEC-61) and a side-effect
// free read (AC-1.7): the MCP result equals GET /v1/tasks/{id}/next-action
// for the same credential, and a claimant's read neither renews the lease nor
// records an event.
func TestMCPGetTaskStatusParity(t *testing.T) {
	f := newGovernanceAuthFixture(t)
	userToken := f.user("usr_parity", core.WorkspaceRoleContributor)
	f.gateTask("gov-task-parity-gate", time.Now().UTC())
	text, isErr := f.call(userToken, "get_task_status", map[string]any{"workspace_id": governanceWorkspace, "task_id": "gov-task-parity-gate"})
	if isErr {
		t.Fatalf("user read refused: %s", text)
	}
	rest := f.rest(userToken, "/v1/tasks/gov-task-parity-gate/next-action?workspace_id="+governanceWorkspace)
	if got, want := decodeJSON(t, []byte(text)), decodeJSON(t, rest); !reflect.DeepEqual(got, want) {
		t.Fatalf("MCP and REST next actions differ:\nmcp=%s\nrest=%s", text, rest)
	}

	claimed := f.order("parity-claimed", core.StageImplement)
	f.claimRun(claimed, "usr_parity", "parity-session")
	before := f.snapshot(claimed)
	if text, isErr = f.call(userToken, "get_task_status", map[string]any{"workspace_id": governanceWorkspace, "task_id": "gov-task-parity-claimed", "work_order_id": claimed, "session_id": "parity-session"}); isErr {
		t.Fatalf("claimant read refused: %s", text)
	}
	after := f.snapshot(claimed)
	if !after.order.LeaseExpiresAt.Equal(before.order.LeaseExpiresAt) || after.events != before.events {
		t.Fatalf("status read mutated the claim: lease %v -> %v, events %d -> %d", before.order.LeaseExpiresAt, after.order.LeaseExpiresAt, before.events, after.events)
	}
}

// TestMCPGetTaskStatusTriageRetryParity pins the triage job failure statement
// over MCP: get_task_status returns the REST next action unchanged, its
// redirect choice reads Retry, its question uses no review words, and the
// withheld Approve carries the route's refusal code in details.refusals
// (component-next-action invariants 7, 8, 18; req-intake-and-triage AC-3.4;
// req-operator-next-action AC-1.4, AC-5.3).
func TestMCPGetTaskStatusTriageRetryParity(t *testing.T) {
	f := newGovernanceAuthFixture(t)
	userToken := f.user("usr_triage_retry", core.WorkspaceRoleOperator)
	const id = "gov-task-triage-retry"
	if err := f.store.CreateTask(f.ctx, core.Task{ID: id, Workspace: governanceWorkspace, Repo: "conveyor", Branch: id, State: core.TaskRunning, NextStage: core.StageTriage, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := f.store.AppendEvent(f.ctx, core.Event{TaskID: id, Kind: "job.failed", Payload: core.JSONPayload(map[string]any{"error": "invalid", "source": "triage.output_invalid"})}); err != nil {
		t.Fatal(err)
	}
	if _, err := taskops.New(f.store).Perform(f.ctx, id, taskops.Command{Kind: core.TaskJobFail, RecoveryStage: core.StageTriage, ProjectStages: true}); err != nil {
		t.Fatal(err)
	}
	text, isErr := f.call(userToken, "get_task_status", map[string]any{"workspace_id": governanceWorkspace, "task_id": id})
	if isErr {
		t.Fatalf("status read refused: %s", text)
	}
	rest := f.rest(userToken, "/v1/tasks/"+id+"/next-action?workspace_id="+governanceWorkspace)
	if got, want := decodeJSON(t, []byte(text)), decodeJSON(t, rest); !reflect.DeepEqual(got, want) {
		t.Fatalf("MCP and REST next actions differ:\nmcp=%s\nrest=%s", text, rest)
	}
	var action nextaction.NextAction
	if err := json.Unmarshal([]byte(text), &action); err != nil {
		t.Fatal(err)
	}
	if action.Kind != nextaction.KindJobFailure || action.Label != "Retry triage" || action.Question != "Retry triage, or reject the task?" {
		t.Fatalf("triage job failure=%+v", action)
	}
	if len(action.Choices) != 2 || action.Choices[0].ID != "redirect" || action.Choices[0].Label != "Retry" || action.Choices[1].ID != "reject" {
		t.Fatalf("choices=%+v, want Retry and Reject", action.Choices)
	}
	want := []nextaction.Refusal{{Choice: "approve", Text: core.ApproveWithoutReviewRefusal, Code: core.ApproveWithoutReviewCode}}
	if !reflect.DeepEqual(action.Details.Refusals, want) {
		t.Fatalf("refusals=%+v, want %+v", action.Details.Refusals, want)
	}
	if strings.Contains(strings.ToLower(action.Question), "review") || strings.Contains(strings.ToLower(action.Question), "changes") {
		t.Fatalf("question %q uses a review word", action.Question)
	}
}

// The agent tool, the task route, and the Inbox state one answer for an
// enforcing task that review sent back until the limit: two choices, and the
// refusal of the approve that the review route answers.
func TestMCPGetTaskStatusAgentApprovalNeededParity(t *testing.T) {
	f := newGovernanceAuthFixture(t)
	userToken := f.user("usr_limit", core.WorkspaceRoleContributor)
	id := "agent-approval-needed"
	requireOKHTTP(t, f.store.CreateTask(f.ctx, core.Task{ID: id, Workspace: governanceWorkspace, Repo: "conveyor", State: core.TaskRunning, NextStage: core.StageReview, ReviewedHeadSHA: "head", CreatedAt: time.Now().UTC(),
		SetupContract: config.PolicyContract{Risk: &riskpolicy.Policy{Mode: riskpolicy.ModeEnforce, Tiers: riskpolicy.DefaultTable()}}}))
	requireOKHTTP(t, f.store.AppendEvent(f.ctx, core.Event{TaskID: id, Kind: "pipeline.bounce_limit", Payload: core.JSONPayload(map[string]any{"window": 3, "max_bounces": 3})}))
	_, err := taskops.New(f.store).Perform(f.ctx, id, taskops.Command{Kind: core.TaskStageBounceLimit, RecoveryStage: core.StageImplement, ProjectStages: true})
	requireOKHTTP(t, err)
	text, isErr := f.call(userToken, "get_task_status", map[string]any{"workspace_id": governanceWorkspace, "task_id": id})
	if isErr {
		t.Fatalf("status read refused: %s", text)
	}
	rest := f.rest(userToken, "/v1/tasks/"+id+"/next-action?workspace_id="+governanceWorkspace)
	if got, want := decodeJSON(t, []byte(text)), decodeJSON(t, rest); !reflect.DeepEqual(got, want) {
		t.Fatalf("MCP and REST next actions differ:\nmcp=%s\nrest=%s", text, rest)
	}
	var action nextaction.NextAction
	requireOKHTTP(t, json.Unmarshal([]byte(text), &action))
	var inbox struct {
		Items []struct {
			Band       string              `json:"band"`
			Task       *core.Task          `json:"task"`
			NextAction *nextaction.Compact `json:"next_action"`
		} `json:"items"`
	}
	listed := f.rest(userToken, "/v1/next-actions?workspace_id="+governanceWorkspace)
	requireOKHTTP(t, json.Unmarshal(listed, &inbox))
	found := false
	for _, item := range inbox.Items {
		if item.Task != nil && item.Task.ID == id && item.NextAction != nil {
			found = item.Band == "decisions" && item.NextAction.Kind == action.Kind && item.NextAction.Label == action.Label
		}
	}
	if !found || strings.Contains(action.Question, "Approve") {
		t.Fatalf("inbox=%s status=%+v, want one statement without Approve", listed, action)
	}
	want := []nextaction.Refusal{{Choice: "approve", Text: core.AgentApprovalNeededRefusal, Code: core.AgentApprovalNeededCode}}
	if len(action.Choices) != 2 || action.Choices[0].ID != "redirect" || action.Choices[1].ID != "reject" || !reflect.DeepEqual(action.Details.Refusals, want) {
		t.Fatalf("choices=%+v refusals=%+v", action.Choices, action.Details.Refusals)
	}
}

// TestMCPGetTaskStatusAgentQuestionParity pins one statement for an
// authority_conflict checkpoint: GET /v1/tasks/{id}/next-action and MCP
// get_task_status return the same label, choices, and checkpoint details,
// including the cited pending proposal (req-operator-next-action AC-1.6,
// AC-1.7, AC-5.3; component-http-api, Next-action and task-flow reads).
func TestMCPGetTaskStatusAgentQuestionParity(t *testing.T) {
	f := newGovernanceAuthFixture(t)
	userToken := f.user("usr_question", core.WorkspaceRoleContributor)
	design, initial, err := f.store.CreateSystemDesign(f.ctx, core.SystemDesign{ID: "component-question", Title: "Question", Category: "Component design"}, core.SystemDesignVersion{Content: "# Question\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = f.store.ConfirmSystemDesignVersion(f.ctx, design.ID, initial.Version); err != nil {
		t.Fatal(err)
	}
	proposed, err := f.store.ProposeSystemDesignVersion(f.ctx, core.SystemDesignVersion{DocumentID: design.ID, Content: "# Question\n\nRevised.\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	order := f.order("question", core.StageImplement)
	f.claimRun(order, "usr_question", "question-session")
	if _, err = storetest.ReleaseWorkerClaim(f.ctx, f.store, order, "worker-question", core.WorkOrderRelease{
		SessionID: "question-session", Reason: core.WorkOrderReleaseReasonOperatorCheckpointReached, Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased,
		Checkpoint: &core.WorkOrderCheckpoint{DecisionRequest: "Confirm component-question.", Class: core.WorkOrderCheckpointClassAuthorityConflict, Citations: []core.WorkOrderAuthorityConflictCitation{{DocumentID: design.ID, CitedVersion: initial.Version, StatementOrSectionID: "Section"}}},
	}); err != nil {
		t.Fatal(err)
	}
	text, isErr := f.call(userToken, "get_task_status", map[string]any{"workspace_id": governanceWorkspace, "task_id": "gov-task-question"})
	if isErr {
		t.Fatalf("user read refused: %s", text)
	}
	rest := f.rest(userToken, "/v1/tasks/gov-task-question/next-action?workspace_id="+governanceWorkspace)
	if got, want := decodeJSON(t, []byte(text)), decodeJSON(t, rest); !reflect.DeepEqual(got, want) {
		t.Fatalf("MCP and REST next actions differ:\nmcp=%s\nrest=%s", text, rest)
	}
	var action nextaction.NextAction
	if err = json.Unmarshal(rest, &action); err != nil {
		t.Fatal(err)
	}
	wantProposals := []nextaction.ProposalRef{{Tier: "system_design", ID: design.ID, Version: proposed.Version}}
	if action.Kind != nextaction.KindAgentQuestion || action.Label != "Cited revisions need a decision" || !reflect.DeepEqual(action.Details.PendingProposals, wantProposals) ||
		action.Details.Checkpoint != "Confirm component-question." || action.Details.CheckpointClass != core.WorkOrderCheckpointClassAuthorityConflict || len(action.Details.Citations) != 1 {
		t.Fatalf("next action = %s %q details %+v", action.Kind, action.Label, action.Details)
	}
	if len(action.Choices) != 3 || action.Choices[0].Path != "/v1/system-designs/component-question/versions/2/confirm" || action.Choices[2].ID != "answer" {
		t.Fatalf("choices = %+v", action.Choices)
	}

	// The same two reads agree on a decision stop: the proposal that can no
	// longer be confirmed offers dismiss only, with the reason (DEC-199).
	human := store.WithActor(f.ctx, store.Actor{ID: "operator", Role: core.ActorHuman})
	propose := func(supersedes string) string {
		t.Helper()
		decision, err := f.store.ProposeDecision(human, core.Decision{Statement: "Question decision.", Context: "Fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator, Supersedes: supersedes})
		if err != nil {
			t.Fatal(err)
		}
		return decision.ID
	}
	confirm := func(id string) {
		t.Helper()
		if _, err := f.store.ConfirmDecision(human, id); err != nil {
			t.Fatal(err)
		}
	}
	cited := propose("")
	confirm(cited)
	won, left := propose(cited), propose(cited)
	decisionOrder := f.order("decision-question", core.StageImplement)
	f.claimRun(decisionOrder, "usr_question", "decision-session")
	if _, err = storetest.ReleaseWorkerClaim(f.ctx, f.store, decisionOrder, "worker-question", core.WorkOrderRelease{
		SessionID: "decision-session", Reason: core.WorkOrderReleaseReasonOperatorCheckpointReached, Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased,
		Checkpoint: &core.WorkOrderCheckpoint{DecisionRequest: "Replace the decision.", Class: core.WorkOrderCheckpointClassAuthorityConflict, Citations: []core.WorkOrderAuthorityConflictCitation{{DocumentID: cited, StatementOrSectionID: "1"}}},
	}); err != nil {
		t.Fatal(err)
	}
	read := func(label string) nextaction.NextAction {
		t.Helper()
		text, isErr := f.call(userToken, "get_task_status", map[string]any{"workspace_id": governanceWorkspace, "task_id": "gov-task-decision-question"})
		rest := f.rest(userToken, "/v1/tasks/gov-task-decision-question/next-action?workspace_id="+governanceWorkspace)
		if got, want := decodeJSON(t, []byte(text)), decodeJSON(t, rest); isErr || !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: MCP and REST next actions differ:\nmcp=%s\nrest=%s", label, text, rest)
		}
		if strings.Contains(text, `"cited_version"`) || strings.Contains(text, `"version"`) {
			t.Fatalf("%s: a decision carries a version: %s", label, text)
		}
		var action nextaction.NextAction
		if err := json.Unmarshal(rest, &action); err != nil {
			t.Fatal(err)
		}
		return action
	}
	paths := func(action nextaction.NextAction) []string {
		var out []string
		for _, choice := range action.Choices {
			out = append(out, choice.Path)
		}
		return out
	}
	recoverPath := "/v1/work-orders/" + decisionOrder + "/recover"
	both := read("two proposals")
	if want := []string{"/v1/decisions/" + won + "/confirm", "/v1/decisions/" + won + "/dismiss", "/v1/decisions/" + left + "/confirm", "/v1/decisions/" + left + "/dismiss", recoverPath}; !slices.Equal(paths(both), want) {
		t.Fatalf("two proposals offer %q, want %q", paths(both), want)
	}
	confirm(won)
	one := read("one won")
	reason := cited + " was replaced by " + won + ". You can dismiss " + left + "."
	if want := []string{"/v1/decisions/" + left + "/dismiss", recoverPath}; !slices.Equal(paths(one), want) || len(one.Details.Refusals) != 1 || one.Details.Refusals[0].Text != reason {
		t.Fatalf("one won offers %q refusals %+v, want %q and %q", paths(one), one.Details.Refusals, want, reason)
	}
	if refs := one.Details.PendingProposals; len(refs) != 1 || refs[0].ID != left || refs[0].CanConfirm == nil || *refs[0].CanConfirm || refs[0].ConfirmWithheldReason != reason {
		t.Fatalf("proposals = %+v, want %s withheld", refs, left)
	}
	if citation := one.Details.Citations[0]; citation.ConfirmedSuccessorID != won || citation.StatementOrSectionID != "1" || citation.DocumentTitle != "Question decision." {
		t.Fatalf("citation = %+v, want %s by %s", citation, cited, won)
	}
	if _, err = f.store.DismissDecision(human, left); err != nil {
		t.Fatal(err)
	}
	answered := read("answered")
	if want := "Continue under the newly confirmed authority: " + cited + " by " + won + "."; len(answered.Choices) != 1 || answered.Choices[0].Direction != want {
		t.Fatalf("answered choices = %+v, want the direction %q", answered.Choices, want)
	}
}

// TestMCPGetTaskStatusNoProposalWaitParity pins one statement for a task with a
// pending document proposal and for the 261015-676ea5 shape: GET
// /v1/tasks/{id}/next-action and MCP get_task_status agree, the proposal holds
// no row and stays one inbox decision, a triage task-context proposal keeps its
// own row, and no choice names /v1/documents/ (req-operator-next-action AC-1.4,
// AC-2.6, AC-5.3; req-260810-23b69f REQ-3).
func TestMCPGetTaskStatusNoProposalWaitParity(t *testing.T) {
	f := newGovernanceAuthFixture(t)
	userToken := f.user("usr_claim_wait", core.WorkspaceRoleOperator)
	governs := "```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```"
	design := func(id string) core.SystemDesign {
		t.Helper()
		created, initial, err := f.store.CreateSystemDesign(f.ctx, core.SystemDesign{ID: id, Title: id, Category: "Component design"}, core.SystemDesignVersion{Content: "# " + id + "\n\n" + governs, Origin: core.SystemDesignOriginOperator})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = f.store.ConfirmSystemDesignVersion(f.ctx, created.ID, initial.Version); err != nil {
			t.Fatal(err)
		}
		return created
	}
	propose := func(documentID, taskID string) int {
		t.Helper()
		proposed, err := f.store.ProposeSystemDesignVersion(f.ctx, core.SystemDesignVersion{DocumentID: documentID, Content: "# " + documentID + "\n\nRevised for " + taskID + ".\n\n" + governs, Origin: core.SystemDesignOriginImplementation, OriginTaskID: taskID})
		if err != nil {
			t.Fatal(err)
		}
		return proposed.Version
	}
	suggest := func(taskID, documentID string) {
		t.Helper()
		if _, suppressed, err := f.store.ProposeTaskContext(f.ctx, core.TaskContextProposalInput{TaskID: taskID, TargetKind: core.TaskContextProposalSystemDesign, TargetID: documentID, Source: core.TaskContextProposalTriage, Justification: "Triage suggests this design."}); err != nil || suppressed {
			t.Fatalf("suppressed=%t err=%v", suppressed, err)
		}
	}
	read := func(taskID string) nextaction.NextAction {
		t.Helper()
		text, isErr := f.call(userToken, "get_task_status", map[string]any{"workspace_id": governanceWorkspace, "task_id": taskID})
		if isErr {
			t.Fatalf("user read refused: %s", text)
		}
		rest := f.rest(userToken, "/v1/tasks/"+taskID+"/next-action?workspace_id="+governanceWorkspace)
		if got, want := decodeJSON(t, []byte(text)), decodeJSON(t, rest); !reflect.DeepEqual(got, want) {
			t.Fatalf("MCP and REST next actions differ:\nmcp=%s\nrest=%s", text, rest)
		}
		if strings.Contains(string(rest), "/v1/documents/") {
			t.Fatalf("next action names /v1/documents/: %s", rest)
		}
		var action nextaction.NextAction
		if err := json.Unmarshal(rest, &action); err != nil {
			t.Fatal(err)
		}
		return action
	}

	suggested := design("component-claim-wait-context")
	pending := design("component-claim-wait")
	f.order("claim-wait", core.StageReview)
	version := propose(pending.ID, "gov-task-claim-wait")
	action := read("gov-task-claim-wait")
	if action.Kind == "document_proposal" || action.Actor == nextaction.ActorOperator || len(action.Details.PendingProposals) != 0 || len(action.Choices) != 0 {
		t.Fatalf("pending proposal held the task: %s/%s details %+v choices %+v", action.Actor, action.Kind, action.Details, action.Choices)
	}

	// A context-only task keeps operator attention through the context row,
	// with task-context routes under operate_gates and no claim wait
	// (req-intake-and-triage AC-7.3).
	f.order("context-only", core.StageImplement)
	suggest("gov-task-context-only", suggested.ID)
	contextOnly := read("gov-task-context-only")
	if contextOnly.Kind == "context_proposal" {
		t.Fatalf("context-only kind = %s, historical proposal must not select a row", contextOnly.Kind)
	}
	inbox, isErr := f.call(userToken, "list_operator_inbox", map[string]any{"workspace_id": governanceWorkspace, "band": "decisions"})
	if isErr || strings.Contains(inbox, `"context_proposal"`) {
		t.Fatalf("inbox still carries context_proposal: err=%t %s", isErr, inbox)
	}
	// The pending version is one inbox decision that says only it stays pending
	// (feature-operator-next-action NA-4).
	if strings.Contains(inbox, "claim stays withheld") || !strings.Contains(inbox, `"label":"System Design proposal"`) || !strings.Contains(inbox, `"if_ignored":"The proposal stays pending."`) || !strings.Contains(inbox, fmt.Sprintf(`"version":%d`, version)) {
		t.Fatalf("inbox proposal copy: %s", inbox)
	}

	first, second := design("component-cited-a"), design("component-cited-b")
	order := f.order("context-question", core.StageImplement)
	suggest("gov-task-context-question", suggested.ID)
	firstVersion, secondVersion := propose(first.ID, "gov-task-context-question"), propose(second.ID, "gov-task-context-question")
	f.claimRun(order, "usr_claim_wait", "context-question-session")
	if _, err := storetest.ReleaseWorkerClaim(f.ctx, f.store, order, "worker-context-question", core.WorkOrderRelease{
		SessionID: "context-question-session", Reason: core.WorkOrderReleaseReasonOperatorCheckpointReached, Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased,
		Checkpoint: &core.WorkOrderCheckpoint{DecisionRequest: "Confirm or dismiss both revisions.", Class: core.WorkOrderCheckpointClassAuthorityConflict, Citations: []core.WorkOrderAuthorityConflictCitation{
			{DocumentID: first.ID, CitedVersion: 1, StatementOrSectionID: "Section A"},
			{DocumentID: second.ID, CitedVersion: 1, StatementOrSectionID: "Section B"},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	question := read("gov-task-context-question")
	wantCited := []nextaction.ProposalRef{{Tier: "system_design", ID: first.ID, Version: firstVersion}, {Tier: "system_design", ID: second.ID, Version: secondVersion}}
	if question.Kind != nextaction.KindAgentQuestion || !reflect.DeepEqual(question.Details.PendingProposals, wantCited) {
		t.Fatalf("676ea5 shape = %s details %+v", question.Kind, question.Details)
	}
	for _, secondary := range question.Details.Secondary {
		if secondary.Kind == "document_proposal" {
			t.Fatalf("task-context proposal recorded as document_proposal: %+v", question.Details.Secondary)
		}
	}
}

// TestMCPGetTaskStatusAfterAuthorityConfirmedRecovery confirms the cited
// revision, runs one order-clock tick, and reads the task through REST and MCP:
// both state the same ordinary queued work instead of the agent question, and
// GET /v1/inbox/acts lists the factory's recovery (feature-bounded-automatic-recovery
// AR-3a; req-260820-394cac AC-2.6; req-bounded-automatic-recovery AC-5.2).
func TestMCPGetTaskStatusAfterAuthorityConfirmedRecovery(t *testing.T) {
	f := newGovernanceAuthFixture(t)
	userToken := f.user("usr_answered", core.WorkspaceRoleContributor)
	design, initial, err := f.store.CreateSystemDesign(f.ctx, core.SystemDesign{ID: "component-answered", Title: "Answered", Category: "Component design"}, core.SystemDesignVersion{Content: "# Answered\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = f.store.ConfirmSystemDesignVersion(f.ctx, design.ID, initial.Version); err != nil {
		t.Fatal(err)
	}
	order := f.order("answered", core.StageImplement)
	f.claimRun(order, "usr_answered", "answered-session")
	if _, err = storetest.ReleaseWorkerClaim(f.ctx, f.store, order, "worker-answered", core.WorkOrderRelease{
		SessionID: "answered-session", Reason: core.WorkOrderReleaseReasonOperatorCheckpointReached, Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased,
		Checkpoint: &core.WorkOrderCheckpoint{DecisionRequest: "Confirm component-answered.", Class: core.WorkOrderCheckpointClassAuthorityConflict, Citations: []core.WorkOrderAuthorityConflictCitation{{DocumentID: design.ID, CitedVersion: initial.Version, StatementOrSectionID: "Section"}}},
	}); err != nil {
		t.Fatal(err)
	}
	proposed, err := f.store.ProposeSystemDesignVersion(f.ctx, core.SystemDesignVersion{DocumentID: design.ID, Content: "# Answered\n\nRevised.\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = f.store.ConfirmSystemDesignVersion(f.ctx, design.ID, proposed.Version); err != nil {
		t.Fatal(err)
	}
	if _, err = taskops.New(f.store).TickOrderClock(store.WithActor(f.ctx, store.SystemActor("queue:order-clock")), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	text, isErr := f.call(userToken, "get_task_status", map[string]any{"workspace_id": governanceWorkspace, "task_id": "gov-task-answered"})
	if isErr {
		t.Fatalf("user read refused: %s", text)
	}
	rest := f.rest(userToken, "/v1/tasks/gov-task-answered/next-action?workspace_id="+governanceWorkspace)
	if got, want := decodeJSON(t, []byte(text)), decodeJSON(t, rest); !reflect.DeepEqual(got, want) {
		t.Fatalf("MCP and REST next actions differ:\nmcp=%s\nrest=%s", text, rest)
	}
	var action nextaction.NextAction
	if err = json.Unmarshal(rest, &action); err != nil {
		t.Fatal(err)
	}
	if action.Kind == nextaction.KindAgentQuestion || action.Details.Checkpoint != "" || len(action.Details.Citations) != 0 {
		t.Fatalf("next action still states the checkpoint: %s", rest)
	}
	if action.CurrentOrder == nil || action.CurrentOrder.ID != order {
		t.Fatalf("next action order = %+v", action.CurrentOrder)
	}
	var acts struct {
		Acts []nextaction.Act `json:"acts"`
	}
	if err = json.Unmarshal(f.rest(userToken, "/v1/inbox/acts?workspace_id="+governanceWorkspace), &acts); err != nil {
		t.Fatal(err)
	}
	listed := false
	for _, act := range acts.Acts {
		if act.TaskID == "gov-task-answered" && act.Kind == "recovered" && act.Automatic {
			listed = true
		}
	}
	if !listed {
		t.Fatalf("inbox acts miss the recovery: %+v", acts.Acts)
	}
}

// TestMCPListOperatorInbox pins the MCP inbox to GET /v1/next-actions: the
// same items in the same server order for one filter and band, refused to
// agent and worker credentials.
func TestMCPListOperatorInbox(t *testing.T) {
	f := newGovernanceAuthFixture(t)
	userToken := f.user("usr_inbox", core.WorkspaceRoleContributor)
	now := time.Now().UTC().Truncate(time.Second)
	f.gateTask("z-gate", now.Add(-time.Hour))
	f.gateTask("a-gate", now)
	f.dependentOrder("inbox-dependent-b", "z-gate")
	f.dependentOrder("inbox-dependent-a", "a-gate")
	f.order("inbox-queued", core.StageImplement)
	if err := f.store.CreateTask(f.ctx, core.Task{ID: "inbox-merging", Workspace: governanceWorkspace, Repo: "conveyor", Branch: "inbox-merging", State: core.TaskApproved, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}

	f.server.Store = struct {
		store.Store
		store.ReportStore
	}{f.store, inboxReportFixture(t, f.ctx, now)}

	items := func(raw []byte) []any {
		t.Helper()
		var page struct {
			Items []any `json:"items"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			t.Fatalf("decode %s: %v", raw, err)
		}
		return page.Items
	}
	for _, tc := range []struct {
		query string
		args  map[string]any
	}{
		{"", map[string]any{}},
		{"&band=decisions", map[string]any{"band": "decisions"}},
		{"&band=feedback", map[string]any{"band": "feedback"}},
		{"&band=automatic", map[string]any{"band": "automatic"}},
		{"&band=blocked", map[string]any{"band": "blocked"}},
		{"&state=awaiting_human&query=gate", map[string]any{"state": "awaiting_human", "query": "gate"}},
	} {
		tc.args["workspace_id"] = governanceWorkspace
		text, isErr := f.call(userToken, "list_operator_inbox", tc.args)
		if isErr {
			t.Fatalf("%q refused: %s", tc.query, text)
		}
		got, want := items([]byte(text)), items(f.rest(userToken, "/v1/next-actions?workspace_id="+governanceWorkspace+tc.query))
		if len(want) == 0 || !reflect.DeepEqual(got, want) {
			t.Fatalf("%q MCP inbox differs from REST:\nmcp=%v\nrest=%v", tc.query, got, want)
		}
		if tc.query == "&band=feedback" && len(got) != 2 {
			t.Fatalf("feedback band lists %d items, want the two reports: %v", len(got), got)
		}
		if tc.query == "&band=decisions" {
			for _, item := range got {
				if fields, _ := item.(map[string]any); fields["report"] != nil {
					t.Fatalf("decisions list a report: %v", item)
				}
			}
			// z-gate gates a dependent, so server order puts it ahead of
			// a-gate; an alphabetical re-sort would not.
			first, _ := got[0].(map[string]any)["task"].(map[string]any)
			if first["id"] != "z-gate" {
				t.Fatalf("decisions lead with %v, want z-gate: %v", first["id"], got)
			}
			// The compact next action names the dependent the gate holds
			// back, read by MCP from the same projection as REST
			// (feature-operator-next-action NA-3, NA-8).
			action, _ := got[0].(map[string]any)["next_action"].(map[string]any)
			blocks, _ := action["blocks"].([]any)
			dependent, _ := func() (map[string]any, bool) {
				if len(blocks) != 1 {
					return nil, false
				}
				ref, ok := blocks[0].(map[string]any)
				return ref, ok
			}()
			if dependent["task_id"] != "gov-task-inbox-dependent-b" || action["label"] != "Approve plan" {
				t.Fatalf("z-gate next action = %v, want blocks naming gov-task-inbox-dependent-b and the Approve plan label", action)
			}
		}
	}
}
