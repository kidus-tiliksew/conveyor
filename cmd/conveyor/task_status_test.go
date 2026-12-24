package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/httpapi"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// Tests for conveyor task status. It must print what the server states and
// nothing of its own.

const taskStatusTestTask = "261011-aaaaaa"

func serveTaskStatus(t *testing.T, body string) *client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/tasks/"+taskStatusTestTask+"/next-action" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return &client{base: server.URL, token: "t"}
}

const taskStatusFixture = `{
  "label": "Plan approval pending",
  "actor": "operator",
  "kind": "plan_approval",
  "judgment": true,
  "summary": "Plan v2 awaits your decision.",
  "question": "Approve plan v2?",
  "choices": [
    {"id": "approve", "label": "Approve", "effect": "Accepts the gate.", "method": "POST", "path": "/v1/tasks/261011-aaaaaa/review", "capability": "operate_gates", "allowed": true},
    {"id": "redirect", "label": "Redirect", "effect": "Sends the task back with guidance.", "method": "POST", "path": "/v1/tasks/261011-aaaaaa/review", "capability": "operate_gates", "allowed": true},
    {"id": "reject", "label": "Reject", "effect": "Closes the task.", "method": "POST", "path": "/v1/tasks/261011-aaaaaa/review", "capability": "operate_gates", "allowed": false}
  ],
  "if_ignored": "The task stays parked at the plan gate.",
  "deadline": "2026-10-13T08:00:00Z",
  "blocked_by": [{"task_id": "261011-bbbbbb", "title": "Schema migration", "state": "running"}],
  "current_order": {"id": "261011-aaaaaa-spec-2", "stage": "spec", "state": "submitted", "queue_deadline": null, "execution_deadline": null, "lease_expires_at": null},
  "attempt": {"harness": "claude", "model": "opus", "user": "kidus", "claimed_at": null, "last_check_in": null, "lease_expires_at": null, "progress": "drafting", "elapsed_seconds": 42},
  "details": {"gate_kind": "spec", "reason_code": "plan_pending", "refusals": [{"choice": "close", "text": "A spec order is in flight."}]}
}`

func TestTaskStatusPrintsNextAction(t *testing.T) {
	var out bytes.Buffer
	if err := runTaskStatus(serveTaskStatus(t, taskStatusFixture), &out, taskStatusTestTask, false); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	ordered := []string{
		"Plan approval pending\nPlan v2 awaits your decision.\n",
		"actor:         operator (judgment required)",
		"question:      Approve plan v2?",
		"  - Approve: Accepts the gate.",
		"  - Redirect: Sends the task back with guidance.",
		"  - Reject: Closes the task.",
		"if ignored:    The task stays parked at the plan gate.",
		"deadline:      2026-10-13T08:00:00Z",
		"blocked by:    261011-bbbbbb Schema migration (running)",
		"current order: 261011-aaaaaa-spec-2 (spec, submitted)",
		"attempt:       harness=claude model=opus user=kidus progress=drafting elapsed=42s",
		"refused:       close: A spec order is in flight.",
		"kind:          plan_approval",
		"gate kind:     spec",
		"reason code:   plan_pending",
	}
	at := 0
	for _, want := range ordered {
		index := strings.Index(text[at:], want)
		if index < 0 {
			t.Fatalf("missing or out of order %q after offset %d in:\n%s", want, at, text)
		}
		at += index + len(want)
	}
	if !strings.HasPrefix(text, "Plan approval pending\n") {
		t.Fatalf("label must print first:\n%s", text)
	}
}

func TestTaskStatusChoiceEquivalents(t *testing.T) {
	const task = taskStatusTestTask
	const order = "261011-aaaaaa-implement-1"
	taskPath := "/v1/tasks/" + task
	orderPath := "/v1/work-orders/" + order
	cases := []struct {
		id, method, path string
		want             string
	}{
		{"approve", "POST", taskPath + "/review", "cli: conveyor task approve " + task},
		{"redirect", "POST", taskPath + "/review", "cli: conveyor task redirect " + task + " --reason changes-requested -m <direction>"},
		{"approve_revision", "POST", taskPath + "/review", "cli: conveyor task plan-revision approve " + task},
		{"decline", "POST", taskPath + "/review", "cli: conveyor task plan-revision decline " + task + " -m <direction>"},
		{"reject", "POST", taskPath + "/review", "cli: conveyor task reject " + task + " --reason <reason>"},
		{"request_changes", "POST", taskPath + "/request-changes", "cli: conveyor task request-changes " + task + " -f <feedback>"},
		{"merge", "POST", taskPath + "/merge", "cli: conveyor task merge " + task},
		{"close", "POST", taskPath + "/close", "cli: conveyor task close " + task},
		{"fix_merge_conflict", "POST", taskPath + "/merge-conflict-fix", "no CLI command; use the dashboard: POST " + taskPath + "/merge-conflict-fix"},
		{"answer", "POST", orderPath + "/recover", "cli: conveyor order recover " + order + ` --direction "<answer>"`},
		{"record_dispositions", "POST", orderPath + "/recover", "cli: conveyor order recover " + order + ` --disposition <applied|not_applied> --reason "<reason>"`},
		{"confirm:system_design:design-x:3", "POST", "/v1/system-designs/design-x/versions/3/confirm", "no CLI command; use the dashboard: POST /v1/system-designs/design-x/versions/3/confirm"},
		{"dismiss:system_design:design-x:3", "POST", "/v1/system-designs/design-x/versions/3/dismiss", "no CLI command; use the dashboard: POST /v1/system-designs/design-x/versions/3/dismiss"},
		{"confirm:requirement:req-x:2", "POST", "/v1/requirements/req-x/versions/2/confirm", "no CLI command; use the dashboard: POST /v1/requirements/req-x/versions/2/confirm"},
		{"dismiss:requirement:req-x:2", "POST", "/v1/requirements/req-x/versions/2/dismiss", "no CLI command; use the dashboard: POST /v1/requirements/req-x/versions/2/dismiss"},
		{"recover", "POST", taskPath + "/redispatch", "cli: conveyor order redispatch 261011-aaaaaa-spec-9"},
		{"start_over", "POST", taskPath + "/restart", "cli: conveyor task restart " + task + " --reason <reason>"},
		{"recover", "POST", orderPath + "/recover", "cli: conveyor order recover " + order},
		{"redispatch", "POST", taskPath + "/redispatch", "cli: conveyor order redispatch 261011-aaaaaa-spec-9"},
		{"change_policy", "POST", taskPath + "/policy", "no CLI command; use the dashboard: POST " + taskPath + "/policy"},
		{"retry_round", "POST", taskPath + "/review-round/retry", "no CLI command; use the dashboard: POST " + taskPath + "/review-round/retry"},
		{"retry_delivery", "POST", taskPath + "/verification/deliveries/retry", "no CLI command; use the dashboard: POST " + taskPath + "/verification/deliveries/retry"},
		{"recover_round", "POST", taskPath + "/review-round/recover", "no CLI command; use the dashboard: POST " + taskPath + "/review-round/recover"},
		{"remove_dependency", "DELETE", taskPath + "/dependencies/261011-cccccc", "cli: conveyor task unlink " + task + " 261011-cccccc"},
	}
	for _, tc := range cases {
		t.Run(tc.id+" "+tc.path, func(t *testing.T) {
			action := nextActionView{
				Label: "L", Actor: "operator", Kind: "k", Summary: "S",
				CurrentOrder: &nextActionOrder{ID: "261011-aaaaaa-spec-9", Stage: "spec", State: "queued"},
				Choices:      []nextActionChoice{{ID: tc.id, Label: "Choice", Effect: "Effect.", Method: tc.method, Path: tc.path, Allowed: true}},
			}
			var out bytes.Buffer
			if err := writeTaskStatus(&out, task, action); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), "      "+tc.want+"\n") {
				t.Fatalf("want line %q in:\n%s", tc.want, out.String())
			}
			if strings.Contains(out.String(), "not permitted") {
				t.Fatalf("allowed choice printed as not permitted:\n%s", out.String())
			}
		})
	}

	t.Run("plan_revision reject prints plan-revision reject command", func(t *testing.T) {
		action := nextActionView{
			Label: "L", Actor: "operator", Kind: "k", Summary: "S",
			Details: nextActionDetails{GateKind: "plan_revision"},
			Choices: []nextActionChoice{{ID: "reject", Label: "Reject", Effect: "Reject.", Method: "POST", Path: taskPath + "/review", Allowed: true}},
		}
		var out bytes.Buffer
		_ = writeTaskStatus(&out, task, action)
		if !strings.Contains(out.String(), "cli: conveyor task plan-revision reject "+task+"\n") {
			t.Fatalf("output:\n%s", out.String())
		}
	})

	t.Run("redispatch without current order prints conveyor task redispatch", func(t *testing.T) {
		action := nextActionView{Choices: []nextActionChoice{{ID: "redispatch", Method: "POST", Path: taskPath + "/redispatch", Allowed: true}}}
		var out bytes.Buffer
		_ = writeTaskStatus(&out, task, action)
		if !strings.Contains(out.String(), "      cli: conveyor task redispatch "+task+"\n") {
			t.Fatalf("output:\n%s", out.String())
		}
	})
	t.Run("absent choices are never synthesized and disallowed ones are marked", func(t *testing.T) {
		action := nextActionView{Choices: []nextActionChoice{{ID: "close", Method: "POST", Path: taskPath + "/close", Allowed: false}}}
		var out bytes.Buffer
		_ = writeTaskStatus(&out, task, action)
		if strings.Contains(out.String(), "task merge") {
			t.Fatalf("merge printed without a merge choice:\n%s", out.String())
		}
		if !strings.Contains(out.String(), "      not permitted for this credential\n") {
			t.Fatalf("allowed=false not marked:\n%s", out.String())
		}
	})
}

const taskStatusAgentQuestionFixture = `{
  "label": "Cited revisions need a decision",
  "actor": "operator",
  "kind": "agent_question",
  "judgment": true,
  "summary": "The agent asks you to confirm or dismiss proposed revisions to cited documents, then recover the order with direction.",
  "question": "Will you confirm or dismiss the cited revisions, then recover the order with direction?",
  "choices": [
    {"id": "confirm:system_design:component-http-api:44", "label": "Confirm component-http-api v44", "effect": "Confirms this pending revision. The order stays released until you recover it.", "method": "POST", "path": "/v1/system-designs/component-http-api/versions/44/confirm", "capability": "confirm_documents", "allowed": true},
    {"id": "dismiss:system_design:component-http-api:44", "label": "Dismiss component-http-api v44", "effect": "Dismisses this pending revision. The order stays released until you recover it.", "method": "POST", "path": "/v1/system-designs/component-http-api/versions/44/dismiss", "capability": "confirm_documents", "allowed": true},
    {"id": "answer", "label": "Answer", "effect": "Recovers the order with direction.", "method": "POST", "path": "/v1/work-orders/261011-aaaaaa-implement-1/recover", "capability": "recover_work", "allowed": false}
  ],
  "if_ignored": "The order stays released.",
  "deadline": null,
  "details": {
    "release_outcome": "checkpoint",
    "checkpoint": "Confirm component-http-api v44, then recover this order.",
    "checkpoint_class": "authority_conflict",
    "citations": [{"document_id": "component-http-api", "cited_version": 43, "statement_or_section_id": "Route index"}, {"document_id": "req-checkpoints", "cited_version": 2}],
    "pending_proposals": [{"tier": "system_design", "id": "component-http-api", "version": 44}]
  }
}`

// The agent question prints the server's wording, choices, and checkpoint
// context; the class prints with the machine identifiers (AC-1.6, AC-1.8, AC-5.1).
func TestTaskStatusPrintsAgentQuestionCheckpoint(t *testing.T) {
	var out bytes.Buffer
	if err := runTaskStatus(serveTaskStatus(t, taskStatusAgentQuestionFixture), &out, taskStatusTestTask, false); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	ordered := []string{
		"Cited revisions need a decision\nThe agent asks you to confirm or dismiss proposed revisions to cited documents, then recover the order with direction.\n",
		"question:      Will you confirm or dismiss the cited revisions, then recover the order with direction?",
		"request:       Confirm component-http-api v44, then recover this order.",
		"cites:         component-http-api v43 (Route index)",
		"cites:         req-checkpoints v2\n",
		"proposal:      component-http-api v44 (system_design, pending)",
		"  - Confirm component-http-api v44: Confirms this pending revision. The order stays released until you recover it.",
		"      no CLI command; use the dashboard: POST /v1/system-designs/component-http-api/versions/44/confirm",
		"  - Dismiss component-http-api v44: Dismisses this pending revision. The order stays released until you recover it.",
		"      no CLI command; use the dashboard: POST /v1/system-designs/component-http-api/versions/44/dismiss",
		"  - Answer: Recovers the order with direction.",
		"      cli: conveyor order recover 261011-aaaaaa-implement-1 --direction \"<answer>\"",
		"      not permitted for this credential",
		"kind:          agent_question",
		"release:       checkpoint",
		"checkpoint:    authority_conflict",
	}
	at := 0
	for _, want := range ordered {
		index := strings.Index(text[at:], want)
		if index < 0 {
			t.Fatalf("missing or out of order %q after offset %d in:\n%s", want, at, text)
		}
		at += index + len(want)
	}
	var raw bytes.Buffer
	if err := runTaskStatus(serveTaskStatus(t, taskStatusAgentQuestionFixture), &raw, taskStatusTestTask, true); err != nil {
		t.Fatal(err)
	}
	if raw.String() != taskStatusAgentQuestionFixture+"\n" {
		t.Fatalf("--json did not print the server body verbatim:\n%s", raw.String())
	}

	// A decision has no version in any line: its citation names its
	// replacement, and its proposal names the decision it would replace.
	const decisions = `{"label": "Cited proposals need a decision", "actor": "operator", "kind": "agent_question", "judgment": true, "summary": "s", "deadline": null,
	  "choices": [{"id": "dismiss:decision:DEC-3", "label": "Dismiss DEC-3", "effect": "Dismisses DEC-3.", "method": "POST", "path": "/v1/decisions/DEC-3/dismiss", "capability": "confirm_documents", "allowed": true}],
	  "details": {"checkpoint": "Replace DEC-1.", "checkpoint_class": "authority_conflict",
	    "citations": [{"document_kind": "decision", "document_id": "DEC-1", "document_title": "Queue rule", "statement_or_section_id": "2", "confirmed_successor_id": "DEC-2", "newer_confirmed": true}, {"document_id": "req-checkpoints", "cited_version": 2}, {"document_kind": "decision", "document_id": "DEC-7", "document_title": "Other rule", "newer_confirmed": false}],
	    "pending_proposals": [{"tier": "decision", "id": "DEC-3", "supersedes": "DEC-1", "can_confirm": false, "confirm_withheld_reason": "DEC-1 was replaced by DEC-2. You can dismiss DEC-3."}, {"tier": "requirement", "id": "req-checkpoints", "version": 3}],
	    "refusals": [{"choice": "confirm:decision:DEC-3", "text": "DEC-1 was replaced by DEC-2. You can dismiss DEC-3."}]}}`
	out.Reset()
	if err := runTaskStatus(serveTaskStatus(t, decisions), &out, taskStatusTestTask, false); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"cites:         DEC-1 (2), replaced by DEC-2\n",
		"cites:         req-checkpoints v2\n",
		"cites:         DEC-7\n",
		"proposal:      DEC-3 in place of DEC-1 (decision, pending)\n",
		"proposal:      req-checkpoints v3 (requirement, pending)\n",
		"      no CLI command; use the dashboard: POST /v1/decisions/DEC-3/dismiss\n",
		"refused:       confirm:decision:DEC-3: DEC-1 was replaced by DEC-2. You can dismiss DEC-3.\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q in:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "v0") {
		t.Fatalf("a decision printed a version:\n%s", out.String())
	}
}

func TestTaskStatusJSONVerbatim(t *testing.T) {
	body := `{"label":"Running","actor":"agent","kind":"running","judgment":false,"summary":"s","choices":[],"deadline":null,"details":{},"future_field":{"nested":[1,2]}}`
	var out bytes.Buffer
	if err := runTaskStatus(serveTaskStatus(t, body), &out, taskStatusTestTask, true); err != nil {
		t.Fatal(err)
	}
	if out.String() != body+"\n" {
		t.Fatalf("stdout = %q, want %q", out.String(), body+"\n")
	}
	if !json.Valid(out.Bytes()) {
		t.Fatal("output is not JSON")
	}
}

// TestTaskStatusPrintsRealServerCitedProposal runs task status against the real
// handler for an authority-conflict checkpoint with a pending cited version:
// --json prints the statement GET /v1/tasks/{id}/next-action returns, and the
// text names the cited version and its version routes, never a /v1/documents/
// route (req-operator-next-action AC-1.4, AC-1.6, AC-5.1;
// feature-operator-next-action NA-8).
func TestTaskStatusPrintsRealServerCitedProposal(t *testing.T) {
	isolateLocalAuthTest(t)
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	const taskID = "261015-claimw"
	if err := st.CreateTask(ctx, core.Task{ID: taskID, Workspace: "demo", Repo: "conveyor", State: core.TaskRunning}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, core.Job{ID: taskID + "-implement-1", TaskID: taskID, Stage: core.StageImplement, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: taskID + "-implement-1", TaskID: taskID, JobID: taskID + "-implement-1", Stage: core.StageImplement, State: core.WorkOrderQueued, LastAttemptID: "attempt-claimw", LastAttemptOutcome: core.WorkOrderOutcomeReleased,
		Checkpoint: &core.WorkOrderCheckpoint{DecisionRequest: "Decide the cited revision.", Class: core.WorkOrderCheckpointClassAuthorityConflict, Citations: []core.WorkOrderAuthorityConflictCitation{{DocumentID: "component-claim-wait", CitedVersion: 1, StatementOrSectionID: "Claim"}}}}); err != nil {
		t.Fatal(err)
	}
	governs := "```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```"
	design, initial, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "component-claim-wait", Title: "Claim wait", Category: "Component design"}, core.SystemDesignVersion{Content: "# Claim wait\n\n" + governs, Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, initial.Version); err != nil {
		t.Fatal(err)
	}
	if _, err = st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: design.ID, Content: "# Claim wait\n\nRevised.\n\n" + governs, Origin: core.SystemDesignOriginImplementation, OriginTaskID: taskID}); err != nil {
		t.Fatal(err)
	}
	server := httpapi.NewServer(st)
	server.Workspace, server.BearerToken = "demo", "operator-secret-token"
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)
	t.Setenv("CONVEYOR_ADDR", httpServer.URL)
	t.Setenv("CONVEYOR_API_TOKEN", "operator-secret-token")
	t.Setenv("CONVEYOR_WORKSPACE", "demo")

	request, err := http.NewRequest(http.MethodGet, httpServer.URL+"/v1/tasks/"+taskID+"/next-action?workspace_id=demo", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer operator-secret-token")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var rest bytes.Buffer
	if _, err = rest.ReadFrom(response.Body); err != nil {
		t.Fatal(err)
	}
	var raw bytes.Buffer
	if err = runTaskStatus(newClient(), &raw, taskID, true); err != nil {
		t.Fatal(err)
	}
	var got, want any
	if err = json.Unmarshal(raw.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(rest.Bytes(), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("task status --json differs from REST:\ncli=%s\nrest=%s", raw.String(), rest.String())
	}

	var out bytes.Buffer
	if err = runTaskStatus(newClient(), &out, taskID, false); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	ordered := []string{
		"proposal:      component-claim-wait v2 (system_design, pending)",
		"  - Confirm component-claim-wait v2: Confirms this pending revision. The order stays released until you recover it.",
		"      no CLI command; use the dashboard: POST /v1/system-designs/component-claim-wait/versions/2/confirm",
		"  - Dismiss component-claim-wait v2: Dismisses this pending revision. The order stays released until you recover it.",
		"      no CLI command; use the dashboard: POST /v1/system-designs/component-claim-wait/versions/2/dismiss",
		"kind:          agent_question",
	}
	at := 0
	for _, line := range ordered {
		index := strings.Index(text[at:], line)
		if index < 0 {
			t.Fatalf("missing or out of order %q after offset %d in:\n%s", line, at, text)
		}
		at += index + len(line)
	}
	if strings.Contains(text, "/v1/documents/") {
		t.Fatalf("task status names /v1/documents/:\n%s", text)
	}

	// A historical pending proposal selects no context_proposal row
	// (component-next-action invariant 12).
	const contextTask = "261015-ctxonl"
	if err = st.CreateTask(ctx, core.Task{ID: contextTask, Workspace: "demo", Repo: "conveyor", State: core.TaskRunning}); err != nil {
		t.Fatal(err)
	}
	if _, suppressed, err := st.ProposeTaskContext(ctx, core.TaskContextProposalInput{TaskID: contextTask, TargetKind: core.TaskContextProposalSystemDesign, TargetID: design.ID, Source: core.TaskContextProposalTriage, Justification: "Triage suggests this design."}); err != nil || suppressed {
		t.Fatalf("suppressed=%t err=%v", suppressed, err)
	}
	var contextOut bytes.Buffer
	if err = runTaskStatus(newClient(), &contextOut, contextTask, false); err != nil {
		t.Fatal(err)
	}
	contextText := contextOut.String()
	if strings.Contains(contextText, "context_proposal") || strings.Contains(contextText, "conveyor task context confirm") || strings.Contains(contextText, "conveyor task context dismiss") {
		t.Fatalf("historical proposal still drives next action:\n%s", contextText)
	}
	if !strings.Contains(contextText, "kind:") {
		t.Fatalf("task status printed no kind:\n%s", contextText)
	}
}

// An answer choice that suggests a direction prints the recovery command with
// that direction shell-quoted, so the operator recovers with the confirmed
// versions as stated (feature-operator-next-action NA-4, NA-8;
// req-260820-394cac AC-2.4).
func TestTaskStatusPrintsSuggestedRecoveryDirection(t *testing.T) {
	const order = "261020-f4e5e6-implement-1"
	body := `{"label": "Cited revisions are confirmed", "actor": "operator", "kind": "agent_question", "judgment": true,
  "summary": "The cited documents have newer confirmed versions. Recover the order with direction to continue.",
  "question": "Recover the order with direction to continue under the confirmed versions?",
  "choices": [{"id": "answer", "label": "Recover with direction…",
    "effect": "Recovers the order. Suggested direction: Continue under the newly confirmed authority: req-installation-and-agent-guidance v8, component-agent-skill v9. Recovery also re-pins component-agent-skill from v5 to v9.",
    "method": "POST", "path": "/v1/work-orders/` + order + `/recover", "capability": "recover_work", "allowed": true,
    "direction": "Continue under the newly confirmed authority: req-installation-and-agent-guidance v8, component-agent-skill v9."}],
  "deadline": null, "blocks": [], "details": {"checkpoint_class": "authority_conflict"}}`
	var action nextActionView
	if err := json.Unmarshal([]byte(body), &action); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := writeTaskStatus(&out, taskStatusTestTask, action); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"  - Recover with direction…: Recovers the order. Suggested direction: Continue under the newly confirmed authority: req-installation-and-agent-guidance v8, component-agent-skill v9. Recovery also re-pins component-agent-skill from v5 to v9.",
		"      cli: conveyor order recover " + order + " --direction 'Continue under the newly confirmed authority: req-installation-and-agent-guidance v8, component-agent-skill v9.'",
	} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "<answer>") {
		t.Fatalf("suggested direction still prints the placeholder:\n%s", out.String())
	}
}

// TestTaskStatusPrintsTriageInvalidOutputFailure proves `conveyor task status`
// prints the server's statement for a triage whose output stayed invalid
// through the bounce limit: a job failure that names triage and its invalid
// output, never review, offers Retry and reject, and states the withheld
// Approve's refusal (component-triage invariant 26; component-next-action
// invariants 7, 8; req-intake-and-triage AC-3.4; req-operator-next-action
// AC-1.4, AC-1.8, AC-5.1).
func TestTaskStatusPrintsTriageInvalidOutputFailure(t *testing.T) {
	isolateLocalAuthTest(t)
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	const taskID = "261108-triage"
	if err := st.CreateTask(ctx, core.Task{ID: taskID, Workspace: "demo", Repo: "conveyor", State: core.TaskRunning, NextStage: core.StageTriage}); err != nil {
		t.Fatal(err)
	}
	for _, event := range []core.Event{
		{TaskID: taskID, Kind: "pipeline.bounce_limit", Payload: core.JSONPayload(map[string]any{"source": "triage.output_invalid", "window": 3, "max_bounces": 3})},
		{TaskID: taskID, Kind: "job.failed", Payload: core.JSONPayload(map[string]any{"error": "Triage output stayed invalid after 3 attempts, so triage has no outcome. Last validation error: triage summary is required", "source": "triage.output_invalid"})},
	} {
		if err := st.AppendEvent(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := taskops.New(st).Perform(ctx, taskID, taskops.Command{Kind: core.TaskJobFail, RecoveryStage: core.StageTriage, ProjectStages: true}); err != nil {
		t.Fatal(err)
	}
	server := httpapi.NewServer(st)
	server.Workspace, server.BearerToken = "demo", "operator-secret-token"
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)
	t.Setenv("CONVEYOR_ADDR", httpServer.URL)
	t.Setenv("CONVEYOR_API_TOKEN", "operator-secret-token")
	t.Setenv("CONVEYOR_WORKSPACE", "demo")
	var out bytes.Buffer
	if err := runTaskStatus(newClient(), &out, taskID, false); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	ordered := []string{
		"Retry triage\nTriage returned invalid output until the bounce limit, so it has no outcome.\n",
		"question:      Retry triage, or reject the task?",
		"  - Retry: Runs triage again with the guidance you give.",
		"  - Reject: Closes the task.",
		"if ignored:    The failure stays at the human gate.",
		"refused:       approve: Approve is refused because no review approved the task's current state.",
		"kind:          job_failure",
		"gate kind:     job_failure",
	}
	at := 0
	for _, want := range ordered {
		index := strings.Index(text[at:], want)
		if index < 0 {
			t.Fatalf("missing or out of order %q after offset %d in:\n%s", want, at, text)
		}
		at += index + len(want)
	}
	if strings.Contains(text, "  - Approve") || strings.Contains(text, "Ask for changes") {
		t.Fatalf("triage job failure status offers a review choice:\n%s", text)
	}
	// The choice routes keep their /review path, and the withheld Approve's
	// refusal names the review that never approved; the statement's sentences
	// never name review.
	for _, line := range strings.Split(text, "\n") {
		sentence := !strings.Contains(line, "/v1/") && !strings.Contains(line, "cli:") && !strings.HasPrefix(line, "refused:")
		if sentence && strings.Contains(strings.ToLower(line), "review") {
			t.Fatalf("triage job failure status names review in %q:\n%s", line, text)
		}
	}
}

// Both recovery stops print the server's summary, acts and commands, and
// --json carries the server's count and failure unchanged. The wait has no
// command, so the status names its route
// (req-bounded-automatic-recovery REQ-2, REQ-5; req-operator-next-action
// REQ-5).
func TestTaskStatusRecoveryStops(t *testing.T) {
	isolateLocalAuthTest(t)
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	server := httpapi.NewServer(st)
	server.Workspace, server.BearerToken = "demo", "operator-secret-token"
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)
	t.Setenv("CONVEYOR_ADDR", httpServer.URL)
	t.Setenv("CONVEYOR_API_TOKEN", "operator-secret-token")
	t.Setenv("CONVEYOR_WORKSPACE", "demo")
	for _, tc := range []struct {
		task, reason string
		lines        []string
		absent       []string
	}{
		{"261223-repeat", core.IdenticalFailureSuppressionReason, []string{
			"Repeated failure\nThe same failure happened again: the build failed.\n",
			"  - Retry once: Tries one more time. Stops again if the same failure repeats.",
			"      cli: conveyor order recover 261223-repeat-implement-1",
			"  - Wait for a task: Makes this task wait for the task you name. Work resumes when that task merges.",
			"      no CLI command; use the dashboard: POST /v1/work-orders/261223-repeat-implement-1/recover",
			"  - Close: Closes the task.",
			"      cli: conveyor task close 261223-repeat",
			"if ignored:    The order stays stopped.",
			"stall reason:  identical_failure",
		}, []string{"Redispatch", "Start over", "Change policy", "Conveyor waits"}},
		{"261223-spent", core.AutomaticRecoveryExhaustedReason, []string{
			"Recovery exhausted\nAutomatic recovery stopped after 2 recoveries. Last failure: the build failed.\n",
			"  - Recover: Puts this work order back in the queue.",
			"      cli: conveyor order recover 261223-spent-implement-1",
			"  - Start over: Cancels this task and creates a new task with a new branch.",
			"stall reason:  automatic_recovery_exhausted",
		}, []string{"Retry once", "Wait for a task"}},
	} {
		if err := st.CreateTask(ctx, core.Task{ID: tc.task, Workspace: "demo", Repo: "conveyor", Branch: tc.task, State: core.TaskRunning, NextStage: core.StageImplement}); err != nil {
			t.Fatal(err)
		}
		id := tc.task + "-implement-1"
		if err := st.CreateJob(ctx, core.Job{ID: id, TaskID: tc.task, Stage: core.StageImplement, State: core.JobPending}); err != nil {
			t.Fatal(err)
		}
		if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: id, TaskID: tc.task, JobID: id, Stage: core.StageImplement, State: core.WorkOrderQueued,
			RetrySuppressed: true, RetrySuppressionReason: tc.reason, AutomaticRecoveryCount: 2, LastAttemptOutcome: core.WorkOrderOutcomeChildFailure, LastFailureMessage: "the build failed"}); err != nil {
			t.Fatal(err)
		}
		var out, raw bytes.Buffer
		if err := runTaskStatus(newClient(), &out, tc.task, false); err != nil {
			t.Fatal(err)
		}
		text, at := out.String(), 0
		for _, line := range tc.lines {
			index := strings.Index(text[at:], line)
			if index < 0 {
				t.Fatalf("missing or out of order %q after offset %d in:\n%s", line, at, text)
			}
			at += index + len(line)
		}
		for _, phrase := range tc.absent {
			if strings.Contains(text, "- "+phrase) || strings.Contains(strings.SplitN(text, "choices:", 2)[0], phrase) {
				t.Fatalf("status of %s offers or promises %q:\n%s", tc.task, phrase, text)
			}
		}
		if err := runTaskStatus(newClient(), &raw, tc.task, true); err != nil {
			t.Fatal(err)
		}
		var body struct {
			Choices []struct {
				ID string `json:"id"`
			} `json:"choices"`
			Details struct {
				RecoveryCount *int    `json:"recovery_count"`
				LastFailure   *string `json:"last_failure"`
			} `json:"details"`
		}
		if err := json.Unmarshal(raw.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if len(body.Choices) != strings.Count(text, "\n  - ") || body.Details.RecoveryCount == nil || *body.Details.RecoveryCount != 2 || body.Details.LastFailure == nil || *body.Details.LastFailure != "the build failed" {
			t.Fatalf("--json body = %s", raw.String())
		}
	}
}
