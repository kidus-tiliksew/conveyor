package httpapi

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

const factoryPlan = "## What changes\nOne reader.\n\n## Approach\nReuse it.\n\n## Files touched\n- internal/a.go\n\n## Ordering\n1. Move.\n\n## Risks\n- None.\n\n## Done criteria\n- One reader stays."

func factoryChoice(extra map[string]any) map[string]any {
	choice := map[string]any{"kind": "standard", "summary": "One reader parses every file.", "statement": "Use one reader.", "alternatives_rejected": "Two readers.",
		"context":         "## Effects\n\n- Requirements: None. No confirmed requirement changes for req-choice.\n- Cost: None. No money is spent for req-choice.\n- Data access: None. Nobody gains or loses access to data for req-choice.\n- Irreversible acts: None. A later commit restores the present state without loss for req-choice.",
		"requirement_ids": []string{"req-choice"}}
	maps.Copy(choice, extra)
	return choice
}

// newFactoryDecisionHarness serves a store that keeps decision modes, with one
// confirmed requirement. The returned function sets a task's mode.
func newFactoryDecisionHarness(t *testing.T) (*implementerEvidenceHarness, func(taskID string, mode core.DecisionMode)) {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	backend := store.NewVolatileBackend()
	st, _, handler := newReviewEvidenceServerOn(t, ctx, backend)
	h := &implementerEvidenceHarness{t: t, ctx: ctx, st: st, handler: handler}
	document, version, err := backend.CreateRequirement(h.ctx, core.Requirement{ID: "req-choice", Title: "Choice"}, core.RequirementVersion{
		Content: "# Choice", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Keep choices."}}, Origin: core.RequirementOriginOperator})
	requireOKHTTP(t, err)
	_, _, err = backend.ConfirmRequirementVersion(h.ctx, document.ID, version.Version)
	requireOKHTTP(t, err)
	return h, func(taskID string, mode core.DecisionMode) {
		t.Helper()
		person := store.WithActor(h.ctx, store.Actor{ID: "user:mode", Role: core.ActorHuman})
		_, err := backend.SetDecisionMode(person, store.DecisionModeTarget{Scope: store.DecisionModeTask, ID: taskID}, mode)
		requireOKHTTP(t, err)
	}
}

func (h *implementerEvidenceHarness) requireNoDecision(t *testing.T, taskID string) {
	t.Helper()
	pending, err := h.st.ListTaskPendingDecisions(h.ctx, taskID)
	requireOKHTTP(t, err)
	if len(pending) != 0 {
		t.Fatalf("a refused call recorded %+v", pending)
	}
}

func TestMCPFactoryDecisionsRefuseOtherToolsAndForgedFields(t *testing.T) {
	h, setMode := newFactoryDecisionHarness(t)
	for _, stage := range []core.Stage{core.StageReview, core.StageVerify} {
		order := h.claim(t, stage, "owner", time.Hour, time.Hour)
		setMode(order.task, core.DecisionModeProductOnly)
		tools := []string{"submit_plan", "submit_for_review", "submit_review_verdict", "report_progress", "get_work_order", "submit_risk_rating"}
		for _, tool := range tools {
			args := map[string]any{"workspace_id": "demo", "work_order_id": order.id, "session_id": order.session, "head_sha": evidenceHead,
				"markdown": "## What changes\nA.", "decomposition": []any{}, "message": "Working.", "factory_decisions": []any{factoryChoice(nil)}}
			if text, isError := mcpToolCall(t, h.handler, evidenceOwner, tool, args); !isError {
				t.Errorf("%s order: %s took a decision: %s", stage, tool, text)
			}
		}
		h.requireNoDecision(t, order.task)
	}

	order := h.implement(t)
	setMode(order.task, core.DecisionModeProductOnly)
	submit := func(extra map[string]any) map[string]any {
		args := map[string]any{"workspace_id": "demo", "work_order_id": order.id, "session_id": order.session, "head_sha": evidenceHead}
		maps.Copy(args, extra)
		return args
	}
	for name, args := range map[string]map[string]any{
		"preview":       submit(map[string]any{"governance_preview": true, "factory_decisions": []any{factoryChoice(nil)}}),
		"null":          submit(map[string]any{"factory_decisions": nil}),
		"object":        submit(map[string]any{"factory_decisions": factoryChoice(nil)}),
		"no kind":       submit(map[string]any{"factory_decisions": []any{factoryChoice(map[string]any{"kind": ""})}}),
		"forged owner":  submit(map[string]any{"factory_decisions": []any{factoryChoice(map[string]any{"owner_kind": "human"})}}),
		"forged author": submit(map[string]any{"factory_decisions": []any{factoryChoice(map[string]any{"author_kind": "human"})}}),
		"forged status": submit(map[string]any{"factory_decisions": []any{factoryChoice(map[string]any{"status": "confirmed"})}}),
		"forged task":   submit(map[string]any{"factory_decisions": []any{factoryChoice(map[string]any{"origin_task_id": "other"})}}),
		"cleared":       submit(map[string]any{"factory_decisions": []any{factoryChoice(map[string]any{"safety_assessed": true})}}),
	} {
		if text, isError := mcpToolCall(t, h.handler, evidenceOwner, "submit_for_review", args); !isError {
			t.Errorf("%s was accepted: %s", name, text)
		}
	}
	h.requireNoDecision(t, order.task)
	if stored, err := h.st.GetWorkOrder(h.ctx, order.id); err != nil || stored.State != core.WorkOrderClaimed {
		t.Fatalf("order=%s err=%v", stored.State, err)
	}
}

func TestFactoryDecisionsThroughBothSubmissionPaths(t *testing.T) {
	h, setMode := newFactoryDecisionHarness(t)
	rest := func(order evidenceOrder) (int, string) {
		body, err := json.Marshal(map[string]any{"session_id": order.session, "head_sha": evidenceHead, "factory_decisions": []any{factoryChoice(nil)}})
		requireOKHTTP(t, err)
		request := httptest.NewRequest(http.MethodPost, "/v1/work-orders/"+order.id+"/submit-for-review", bytes.NewReader(body))
		request.Header.Set("Authorization", "Bearer "+evidenceOwner)
		request.Header.Set("X-Workspace-ID", "demo")
		response := httptest.NewRecorder()
		h.handler.ServeHTTP(response, request)
		return response.Code, response.Body.String()
	}
	asked := h.implement(t)
	if code, body := rest(asked); code < 400 || code >= 500 || !strings.Contains(body, "factory_decision_person") {
		t.Fatalf("Ask mode: status=%d body=%s", code, body)
	}
	h.requireNoDecision(t, asked.task)
	setMode(asked.task, core.DecisionModeAuto)
	if code, body := rest(asked); code != http.StatusOK || !strings.Contains(body, `"factory_decisions":[{"id":"DEC-`) || !strings.Contains(body, `"lifecycle":"pending"`) {
		t.Fatalf("Auto mode: status=%d body=%s", code, body)
	}

	planned := h.claim(t, core.StageSpec, "owner", time.Hour, time.Hour)
	setMode(planned.task, core.DecisionModeAuto)
	text := mcpToolText(t, h.handler, evidenceOwner, "submit_plan", map[string]any{"workspace_id": "demo", "work_order_id": planned.id, "session_id": planned.session, "decomposition": []any{},
		"markdown":          factoryPlan,
		"factory_decisions": []any{factoryChoice(map[string]any{"statement": "Plan for one reader."})}})
	if !strings.Contains(text, `"lifecycle":"pending"`) {
		t.Fatalf("plan result=%s", text)
	}
	pending, err := h.st.ListTaskPendingDecisions(h.ctx, planned.task)
	if err != nil || len(pending) != 1 || pending[0].AuthorKind != core.DecisionFactory || pending[0].OriginTaskID != planned.task {
		t.Fatalf("pending=%+v err=%v", pending, err)
	}
}

// Both submissions refuse a choice whose stated effects are no evidence, and a
// choice that replaces a decision a person owns. The refusal holds the question
// in the terms of the task's mode, and nothing is written.
func TestBothSubmissionsRefuseChoiceWithoutWrites(t *testing.T) {
	h, setMode := newFactoryDecisionHarness(t)
	backend := h.st.(store.Backend)
	person := store.WithActor(h.ctx, store.Actor{ID: "user:owner", Role: core.ActorUser})
	owned, err := backend.ProposeDecision(person, core.Decision{Statement: "Keep two readers.", Context: "Asked.", AlternativesRejected: "One.", Origin: core.DecisionOriginOperator})
	requireOKHTTP(t, err)
	owned, err = backend.ConfirmDecision(person, owned.ID)
	requireOKHTTP(t, err)
	effects := factoryChoice(nil)["context"].(string)
	replaced := func(claim, line string) map[string]any {
		context := strings.Replace(effects, claim, line, 1)
		if context == effects {
			t.Fatalf("the fixture has no line %q to replace", claim)
		}
		return map[string]any{"context": context}
	}
	const cost, access = "None. No money is spent for req-choice.", "None. Nobody gains or loses access to data for req-choice."
	const product, technical = "Effect of the choice: One reader parses every file.", "Technical choice: Use one reader. Alternatives rejected: Two readers."
	for _, test := range []struct {
		name   string
		extra  map[string]any
		mode   core.DecisionMode
		want   []string
		absent string
	}{
		{"contradiction", replaced(cost, "None. Use a paid subscription at $50 per month."), core.DecisionModeProductOnly, []string{"it can spend money", product}, technical},
		{"spending after None", replaced(cost, "None. The reader costs 500 USD annually."), core.DecisionModeProductOnly, []string{"it can spend money", product}, technical},
		{"access after None", replaced(access, "None. Guests can now read every file."), core.DecisionModeAuto, []string{"it can change who reaches data", product, technical}, ""},
		{"not sure", replaced(cost, "None. Not sure."), core.DecisionModeAuto, []string{"Cost", "not the accepted statement"}, ""},
		{"unfamiliar reason", replaced(cost, "None. The reader stays as it is today."), core.DecisionModeProductOnly, []string{"Cost", "not the accepted statement"}, ""},
		{"effect outside the lines", map[string]any{"context": "The reader costs 500 USD annually.\n\n" + effects}, core.DecisionModeAuto, []string{"it can spend money"}, ""},
		{"person's decision in Auto", map[string]any{"supersedes": owned.ID}, core.DecisionModeAuto, []string{owned.ID, product, technical}, ""},
		{"person's decision in Product-only", map[string]any{"supersedes": owned.ID}, core.DecisionModeProductOnly, []string{owned.ID, product}, technical},
	} {
		for _, stage := range []core.Stage{core.StageSpec, core.StageImplement} {
			t.Run(test.name+" "+string(stage), func(t *testing.T) {
				order := h.claim(t, stage, "owner", time.Hour, time.Hour)
				setMode(order.task, test.mode)
				args := map[string]any{"workspace_id": "demo", "work_order_id": order.id, "session_id": order.session, "factory_decisions": []any{factoryChoice(test.extra)}}
				tool := "submit_for_review"
				if stage == core.StageSpec {
					tool = "submit_plan"
					args["markdown"], args["decomposition"] = factoryPlan, []any{}
				} else {
					args["head_sha"] = evidenceHead
				}
				text, isError := mcpToolCall(t, h.handler, evidenceOwner, tool, args)
				if !isError || (test.absent != "" && strings.Contains(text, test.absent)) {
					t.Fatalf("error=%t text=%s", isError, text)
				}
				for _, want := range test.want {
					if !strings.Contains(text, want) {
						t.Errorf("refusal %q lacks %q", text, want)
					}
				}
				h.requireNoDecision(t, order.task)
				stored, err := h.st.GetWorkOrder(h.ctx, order.id)
				_, planned, planErr := h.st.GetLatestSpecVersion(h.ctx, order.task)
				if err != nil || planErr != nil || stored.State != core.WorkOrderClaimed || planned {
					t.Fatalf("order=%s plan recorded=%t err=%v %v", stored.State, planned, err, planErr)
				}
			})
		}
	}
	if kept, err := backend.GetDecision(h.ctx, owned.ID); err != nil || !kept.IsActive() {
		t.Fatalf("the person's decision=%+v err=%v", kept, err)
	}
}

// A stopped session of each stage hands over a plain question with the fixed
// reason and no class. The release tool states the stops and both forms.
func TestSafetyStopQuestionReleasesWithoutClass(t *testing.T) {
	h, setMode := newFactoryDecisionHarness(t)
	const question = "I stopped before sharing reports and need your choice. Should guests see reports, or must reports stay private to members?"
	for _, stage := range []core.Stage{core.StageSpec, core.StageImplement, core.StageReview, core.StageVerify} {
		order := h.claim(t, stage, "owner", time.Hour, time.Hour)
		setMode(order.task, core.DecisionModeProductOnly)
		release := func(checkpoint map[string]any) (string, bool) {
			return mcpToolCall(t, h.handler, evidenceOwner, "release_work_order", map[string]any{"workspace_id": "demo", "work_order_id": order.id, "session_id": order.session,
				"reason": core.WorkOrderReleaseReasonOperatorCheckpointReached, "checkpoint": checkpoint})
		}
		for name, refused := range map[string]map[string]any{
			"blank question":    {"decision_request": " "},
			"long question":     {"decision_request": strings.Repeat("é", core.WorkOrderDecisionRequestLimit+1)},
			"conflict, no cite": {"decision_request": question, "class": core.WorkOrderCheckpointClassAuthorityConflict},
		} {
			if text, isError := release(refused); !isError {
				t.Errorf("%s: %s was accepted: %s", stage, name, text)
			}
		}
		if text, isError := release(map[string]any{"decision_request": question}); isError {
			t.Errorf("%s: the question was refused: %s", stage, text)
		}
		stored, err := h.st.GetWorkOrder(h.ctx, order.id)
		if err != nil || stored.State == core.WorkOrderClaimed {
			t.Errorf("%s: order=%s err=%v", stage, stored.State, err)
		}
	}
	for _, tool := range mcpTools() {
		if tool["name"] != "release_work_order" {
			continue
		}
		description := tool["description"].(string)
		for _, want := range []string{"change a confirmed requirement, spend money, change who can access data, take an action that cannot be undone, or override a decision that a person owns", "authority_conflict with citations only"} {
			if !strings.Contains(description, want) {
				t.Errorf("the release description lacks %q", want)
			}
		}
	}
	for _, want := range []string{"In Product-only mode, ask only about what people who use the product see or can do", "In Ask and Auto modes, also name a specific alternative and its engineering cost or benefit before the question"} {
		if !strings.Contains(decisionRequestSchema["description"].(string), want) {
			t.Errorf("the question field lacks %q", want)
		}
	}
}
