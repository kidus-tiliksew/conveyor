package httpapi

import (
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestDecisionScopeOnWorkOrderContract proves that a work order lists the
// decisions that govern its task, cited or not, and that this list changes no
// list of citations.
func TestDecisionScopeOnWorkOrderContract(t *testing.T) {
	t.Parallel()
	f := newDeliveryFixture(t, "delivery-scope")
	const record = "SCOPED-RECORD-SENTINEL"
	confirm := func(summary string, change func(*core.Decision)) string {
		t.Helper()
		decision := core.Decision{Statement: summary + " " + record, Context: record, AlternativesRejected: record, Summary: summary, Origin: core.DecisionOriginOperator}
		change(&decision)
		stored, err := f.store.ProposeDecision(f.ctx, decision)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.store.ConfirmDecision(f.ctx, stored.ID); err != nil {
			t.Fatal(err)
		}
		return stored.ID
	}
	governs := func(repository, path string) func(*core.Decision) {
		return func(d *core.Decision) {
			d.Governs = []core.GovernedScope{{Repository: repository, Paths: []string{path}}}
		}
	}
	byRequirement := confirm("Governs the served requirement.", func(d *core.Decision) { d.RequirementIDs = []string{"req-delivery-fixture"} })
	byPlan := confirm("Governs a planned file.", governs("conveyor", "internal/pack/**"))
	confirm("Governs another repository.", governs("elsewhere", "**"))
	otherPath := confirm("Governs another path.", governs("conveyor", "cmd/**"))
	active := len(f.decision) + 4

	order := f.order(t, core.StageImplement)
	const session = "scope-session"
	_, claimText := f.call(t, "claim_work_order", deliveryArgs(order, session, map[string]any{"client_token": "scope-token", "agent": "claude-code", "model": "claude-opus-5-6", "lease_seconds": 3600}))
	requireDeliveredList(t, "claim_work_order", claimText).requireDecisions(t, "claim_work_order", []string{"DEC-11", "DEC-2"}, active-2, core.ClaimDecisionReadNote)
	_, renewText := f.call(t, "renew_work_order", deliveryArgs(order, session, map[string]any{"lease_seconds": 3600}))
	_, refreshText := f.call(t, "refresh_work_order_context", deliveryArgs(order, session, nil))
	for tool, text := range map[string]string{"claim": claimText, "renewal": renewText, "refresh": refreshText} {
		if strings.Contains(text, "decision_scope") {
			t.Fatalf("the %s response carries decision_scope", tool)
		}
	}

	type contract struct {
		RolePrompt string `json:"role_prompt"`
		Task       struct {
			Context struct {
				DecisionScope *core.DecisionScope `json:"decision_scope"`
			} `json:"context"`
		} `json:"task"`
	}
	read := func(order, session string) contract {
		t.Helper()
		_, text := f.call(t, "get_work_order", deliveryArgs(order, session, nil))
		if strings.Contains(text, record) {
			t.Fatal("the contract carries a decision's full record")
		}
		var got contract
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatal(err)
		}
		if got.Task.Context.DecisionScope == nil {
			t.Fatalf("no decision_scope in %s", text)
		}
		return got
	}
	got := read(order, session)
	scope := got.Task.Context.DecisionScope
	if !scope.Complete || len(scope.Matches) != 2 || scope.OmittedDecisionCount != active-2 || scope.DecisionListNote != core.ClaimDecisionReadNote {
		t.Fatalf("scope=%+v", scope)
	}
	if first := scope.Matches[0]; first.ID != byRequirement || first.Summary != "Governs the served requirement." || !slices.Equal(first.RequirementIDs, []string{"req-delivery-fixture"}) || first.GovernedPaths != nil {
		t.Fatalf("requirement match=%+v", first)
	}
	if second := scope.Matches[1]; second.ID != byPlan || second.Repository != "conveyor" || !slices.Equal(second.GovernedPaths, []string{"internal/pack/**"}) || !slices.Equal(second.MatchingPaths, []string{"internal/pack/pack.go"}) || second.MatchingPathCount != 1 {
		t.Fatalf("path match=%+v", second)
	}
	if strings.Contains(got.RolePrompt, "- "+byRequirement+":") || strings.Contains(got.RolePrompt, "- "+byPlan+":") {
		t.Fatal("the role lists a decision that no text cites")
	}

	// The list is worked out for the response and never stored.
	task, err := f.store.GetTask(f.ctx, f.task.ID)
	if err != nil || task.Context.DecisionScope != nil {
		t.Fatalf("stored task context=%+v err=%v", task.Context, err)
	}
	attached, err := store.TaskContextForTask(f.ctx, f.store, f.task.ID)
	if err != nil || attached.DecisionScope != nil {
		t.Fatalf("attached context=%+v err=%v", attached, err)
	}

	planOrder := f.order(t, core.StageSpec)
	if _, err = f.server.WorkOrders.GetVisible(f.ctx, planOrder); err != nil {
		t.Fatal(err)
	}
	planned, err := f.server.WorkOrders.GetVisible(f.ctx, planOrder)
	if err != nil {
		t.Fatal(err)
	}
	if scope := planned.Outbound().Task.Context.DecisionScope; scope == nil || !slices.ContainsFunc(scope.Matches, func(m core.DecisionScopeMatch) bool { return m.ID == byRequirement }) {
		t.Fatalf("a plan order lists %+v", scope)
	}

	// A person's link change shows in the next read. One decision gains the
	// planned file, and another loses the served requirement.
	person := store.WithActor(f.ctx, store.Actor{ID: "user:linker", Role: core.ActorUser})
	if _, err = f.store.SetDecisionScope(person, otherPath, core.DecisionLinks{Governs: []core.GovernedScope{{Repository: "conveyor", Paths: []string{"internal/pack/*.go"}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err = f.store.SetDecisionScope(person, byRequirement, core.DecisionLinks{Governs: []core.GovernedScope{{Repository: "conveyor", Paths: []string{"web/**"}}}}); err != nil {
		t.Fatal(err)
	}
	want := []string{byPlan, otherPath}
	core.SortDecisionIDs(want)
	var matched []string
	for _, match := range read(order, session).Task.Context.DecisionScope.Matches {
		matched = append(matched, match.ID)
		if match.ID == otherPath && !slices.Equal(match.MatchingPaths, []string{"internal/pack/pack.go"}) {
			t.Fatalf("relinked match=%+v", match)
		}
	}
	if !slices.Equal(matched, want) {
		t.Fatalf("matches after the link change=%v, want %v", matched, want)
	}

	response := httptest.NewRecorder()
	f.server.handleMCP(response, httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)).WithContext(f.ctx))
	if !strings.Contains(response.Body.String(), "task.context.decision_scope lists every active decision") {
		t.Fatal("the tool description does not name decision_scope")
	}
}
