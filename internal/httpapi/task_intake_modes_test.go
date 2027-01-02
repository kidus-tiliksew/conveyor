package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// modeIntake files tasks through the whole server over a workspace whose
// ordinary defaults ask for both approvals.
type modeIntake struct {
	*decisionModeHarness
	cfg   *config.Config
	crate string
}

func newModeIntake(t *testing.T) *modeIntake {
	t.Helper()
	h := &modeIntake{decisionModeHarness: newDecisionModeHarness(t), cfg: &config.Config{
		Workspace: "alpha",
		Execution: config.ExecutionPolicy{DefaultPlanState: "needed", MergeApproval: true},
		Repos:     []config.Repo{{Name: "app", Base: "main"}},
	}}
	h.crate = strings.Split(h.decisionModeHarness.crate, "/")[3]
	h.server.ConfigProvider = func(context.Context) (*config.Config, error) { copied := *h.cfg; return &copied, nil }
	h.server.GenerateTaskTitle = func(context.Context, core.Task) (string, error) { return "Mode defaults", nil }
	return h
}

func (h *modeIntake) set(path, mode string) {
	h.t.Helper()
	h.want(http.StatusOK, http.MethodPut, path, `{"mode":`+mode+`}`)
}

// file creates a task with the given fields and reads it back from the store.
func (h *modeIntake) file(fields string) core.Task {
	h.t.Helper()
	response := h.want(http.StatusCreated, http.MethodPost, "/v1/tasks", `{"body":"Change one thing","repo":"app"`+fields+`}`)
	return h.stored(response)
}

func (h *modeIntake) stored(response *httptest.ResponseRecorder) core.Task {
	h.t.Helper()
	var created core.Task
	if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil {
		h.t.Fatal(err)
	}
	task, err := h.st.GetTask(h.ctx, created.ID)
	if err != nil {
		h.t.Fatal(err)
	}
	return task
}

func (h *modeIntake) expectTask(step string, task core.Task, plan core.PlanState, merge bool) {
	h.t.Helper()
	if task.PlanState != plan || task.MergeApproval != merge {
		h.t.Errorf("%s: plan state %s and merge approval %t, want %s and %t", step, task.PlanState, task.MergeApproval, plan, merge)
	}
}

func TestIntakeDefaultsFollowTheDecisionMode(t *testing.T) {
	t.Parallel()
	h := newModeIntake(t)
	inCrate := `,"crate_id":"` + h.crate + `"`
	for _, tc := range []struct {
		name, workspace, crate, fields string
		plan, merge                    bool
	}{
		{name: "nothing set", plan: true, merge: true},
		{name: "ask", workspace: `"ask"`, plan: true, merge: true},
		{name: "auto", workspace: `"auto"`},
		{name: "product-only", workspace: `"product_only"`},
		{name: "crate alone is auto", workspace: `"ask"`, crate: `"auto"`, fields: inCrate},
		{name: "crate asks under auto", workspace: `"auto"`, crate: `"ask"`, fields: inCrate, plan: true, merge: true},
		{name: "crate follows auto", workspace: `"auto"`, crate: `null`, fields: inCrate},
		{name: "crate follows its workspace", workspace: `"product_only"`, crate: `null`, fields: inCrate},
		{name: "crate asks", workspace: `"product_only"`, crate: `"ask"`, fields: inCrate, plan: true, merge: true},
		{name: "crate alone is product-only", workspace: `"ask"`, crate: `"product_only"`, fields: inCrate},
		{name: "task outside the crate", workspace: `"ask"`, crate: `"product_only"`, plan: true, merge: true},
	} {
		if tc.workspace != "" {
			h.set(h.workspace, tc.workspace)
		}
		if tc.crate != "" {
			h.set(h.decisionModeHarness.crate, tc.crate)
		}
		plan := core.PlanNotRequired
		if tc.plan {
			plan = core.PlanNeeded
		}
		task := h.file(tc.fields)
		h.expectTask(tc.name, task, plan, tc.merge)

		// The defaults that the page shows are the ones that intake applies.
		path := h.workspace
		if tc.fields != "" {
			path = h.decisionModeHarness.crate
		}
		var served decisionModeView
		if err := json.Unmarshal(h.want(http.StatusOK, http.MethodGet, path, "").Body.Bytes(), &served); err != nil {
			t.Fatal(err)
		}
		if served.TaskDefaults == nil || *served.TaskDefaults != (store.TaskApprovalDefaults{PlanState: task.PlanState, MergeApproval: task.MergeApproval}) {
			t.Errorf("%s: the read serves %+v, and the task took %s and %t", tc.name, served.TaskDefaults, task.PlanState, task.MergeApproval)
		}
	}
}

// modeChoices points at the two choices of the mode under test and the two of
// the other mode whose approvals start off, so a case can set the other mode
// to the contrasting values.
func modeChoices(execution *config.ExecutionPolicy, mode string) (plan, merge, otherPlan, otherMerge *bool) {
	if mode == `"auto"` {
		return &execution.AutoPlanApproval, &execution.AutoMergeApproval, &execution.ProductOnlyPlanApproval, &execution.ProductOnlyMergeApproval
	}
	return &execution.ProductOnlyPlanApproval, &execution.ProductOnlyMergeApproval, &execution.AutoPlanApproval, &execution.AutoMergeApproval
}

// Auto and Product-only each file with their own two choices, and a filer's
// explicit choice wins over them. The other mode's choices are the opposite
// of the case's, so a case that read the wrong mode fails.
func TestModeIntakeChoices(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{`"auto"`, `"product_only"`} {
		h := newModeIntake(t)
		h.set(h.workspace, mode)
		runModeIntakeChoices(t, h, mode)
	}
}

func runModeIntakeChoices(t *testing.T, h *modeIntake, mode string) {
	plan, err := json.Marshal(intakeTestPlan)
	if err != nil {
		t.Fatal(err)
	}
	filed := `,"plan":` + string(plan)
	for _, tc := range []struct {
		name, fields    string
		planOn, mergeOn bool
		wantPlan        core.PlanState
		wantMerge       bool
	}{
		{"defaults", "", false, false, core.PlanNotRequired, false},
		{"plan turned on", "", true, false, core.PlanNeeded, false},
		{"merge turned on", "", false, true, core.PlanNotRequired, true},
		{"both turned on", "", true, true, core.PlanNeeded, true},
		{"plan state asked for", `,"plan_state":"needed"`, false, false, core.PlanNeeded, false},
		{"plan state refused", `,"plan_state":"not_required"`, true, true, core.PlanNotRequired, true},
		{"legacy plan field", `,"spec_approval":true`, false, false, core.PlanNeeded, false},
		{"merge asked for", `,"merge_approval":true`, false, false, core.PlanNotRequired, true},
		{"merge refused", `,"merge_approval":false`, true, true, core.PlanNeeded, false},
		{"both asked for", `,"plan_state":"needed","merge_approval":true`, false, false, core.PlanNeeded, true},
		{"L0", `,"level":"L0"`, true, true, core.PlanNotRequired, false},
		{"L1", `,"level":"L1"`, false, false, core.PlanNotRequired, true},
		{"L2", `,"level":"L2"`, false, false, core.PlanNeeded, true},
		{"L3", `,"level":"L3"`, false, false, core.PlanNeeded, true},
		{"level with its merge changed", `,"level":"L2","merge_approval":false`, false, false, core.PlanNeeded, false},
		{"filed plan starts ready", filed, false, false, core.PlanCompleted, false},
		{"filed plan starts ready with plan approval on", filed, true, false, core.PlanCompleted, false},
		{"filed plan paused", filed + `,"pause_plan":true`, false, false, core.PlanAwaitingApproval, false},
		{"filed plan paused with plan approval on", filed + `,"pause_plan":true`, true, false, core.PlanAwaitingApproval, false},
		{"filed plan left unapproved", filed + `,"plan_approved":false`, false, false, core.PlanAwaitingApproval, false},
		{"filed plan approved by its filer", filed + `,"plan_approved":true`, false, false, core.PlanCompleted, false},
	} {
		planOn, mergeOn, otherPlan, otherMerge := modeChoices(&h.cfg.Execution, mode)
		*planOn, *mergeOn, *otherPlan, *otherMerge = tc.planOn, tc.mergeOn, !tc.planOn, !tc.mergeOn
		// Ask's own defaults are the opposite too.
		h.cfg.Execution.MergeApproval = !tc.mergeOn
		h.cfg.Execution.DefaultPlanState = map[bool]string{true: "not_required", false: "needed"}[tc.planOn]
		task := h.file(tc.fields)
		h.expectTask(mode+" "+tc.name, task, tc.wantPlan, tc.wantMerge)
		// Leaving an approval out is never recorded as somebody's approval.
		acts, err := h.st.ListInterventions(h.ctx, task.ID)
		if err != nil || (len(acts) != 0) != (tc.wantPlan == core.PlanCompleted) {
			t.Errorf("%s %s: recorded approvals %+v, err %v", mode, tc.name, acts, err)
		}
	}

	// Neither mode gives anybody the right to approve a filed plan.
	if refused := h.do(h.tokens[core.WorkspaceRoleContributor], http.MethodPost, "/v1/tasks", `{"body":"x","repo":"app"`+filed+`,"plan_approved":true}`); refused.Code < 400 {
		t.Errorf("a person without the right approved a plan: %d %s", refused.Code, refused.Body)
	}

	// Agents file through the same path.
	planOn, mergeOn, _, _ := modeChoices(&h.cfg.Execution, mode)
	*planOn, *mergeOn = false, true
	call := h.do(h.manager(), http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"create_task","arguments":{"workspace_id":"alpha","body":"From an agent","repo":"app","idempotency_key":"agent"}}}`)
	if body := call.Body.String(); !strings.Contains(body, `\"plan_state\":\"not_required\"`) || !strings.Contains(body, `\"merge_approval\":true`) {
		t.Errorf("%s create_task: %s", mode, body)
	}
}

// Each mode takes its own two choices, in all four pairs, while the other two
// modes hold the opposite pair. The mode read serves what intake applies.
func TestEachModeTakesOnlyItsOwnApprovals(t *testing.T) {
	t.Parallel()
	h := newModeIntake(t)
	set := func(mode string, plan, merge bool) {
		execution := &h.cfg.Execution
		switch mode {
		case `"ask"`:
			execution.DefaultPlanState, execution.MergeApproval = map[bool]string{true: "needed", false: "not_required"}[plan], merge
		default:
			planOn, mergeOn, _, _ := modeChoices(execution, mode)
			*planOn, *mergeOn = plan, merge
		}
	}
	modes := []string{`"ask"`, `"auto"`, `"product_only"`}
	for _, mode := range modes {
		h.set(h.workspace, mode)
		for _, pair := range [][2]bool{{false, false}, {true, false}, {false, true}, {true, true}} {
			for _, other := range modes {
				set(other, !pair[0], !pair[1])
			}
			set(mode, pair[0], pair[1])
			want := core.PlanNotRequired
			if pair[0] {
				want = core.PlanNeeded
			}
			step := fmt.Sprintf("%s plan %t merge %t", mode, pair[0], pair[1])
			h.expectTask(step, h.file(""), want, pair[1])
			var served decisionModeView
			if err := json.Unmarshal(h.want(http.StatusOK, http.MethodGet, h.workspace, "").Body.Bytes(), &served); err != nil {
				t.Fatal(err)
			}
			if served.TaskDefaults == nil || *served.TaskDefaults != (store.TaskApprovalDefaults{PlanState: want, MergeApproval: pair[1]}) {
				t.Errorf("%s: the read serves %+v", step, served.TaskDefaults)
			}
		}
	}

	// A server without configuration asks in Ask alone.
	for mode, want := range map[core.DecisionMode]store.TaskApprovalDefaults{
		core.DecisionModeAsk:         {PlanState: core.PlanNeeded, MergeApproval: true},
		core.DecisionModeAuto:        {PlanState: core.PlanNotRequired},
		core.DecisionModeProductOnly: {PlanState: core.PlanNotRequired},
	} {
		if got := store.TaskApprovalDefaultsFor(nil, mode); got != want {
			t.Errorf("%s without configuration: %+v, want %+v", mode, got, want)
		}
	}
	// A document written before the Auto keys existed gives Auto both off,
	// whatever Ask asks for.
	legacy := &config.Config{Execution: config.ExecutionPolicy{DefaultPlanState: "needed", MergeApproval: true}}
	if got := store.TaskApprovalDefaultsFor(legacy, core.DecisionModeAuto); got != (store.TaskApprovalDefaults{PlanState: core.PlanNotRequired}) {
		t.Errorf("Auto under an older document: %+v", got)
	}
}

func TestIntakeDefaultsStayWithTheTask(t *testing.T) {
	t.Parallel()
	h := newModeIntake(t)
	waiting := h.file("")
	h.set(h.workspace, `"product_only"`)
	h.set("/v1/tasks/"+waiting.ID+"/decision-mode", `"product_only"`)
	if _, err := h.st.SetTaskCrate(h.ctx, waiting.ID, h.crate, nil); err != nil {
		t.Fatal(err)
	}
	after, err := h.st.GetTask(h.ctx, waiting.ID)
	if err != nil {
		t.Fatal(err)
	}
	h.expectTask("a mode and a crate set later", after, core.PlanNeeded, true)

	// A task filed under Auto keeps its choices when Auto's settings change.
	h.set(h.workspace, `"auto"`)
	filed := h.file("")
	h.cfg.Execution.AutoPlanApproval, h.cfg.Execution.AutoMergeApproval = true, true
	later, err := h.st.GetTask(h.ctx, filed.ID)
	if err != nil {
		t.Fatal(err)
	}
	h.expectTask("auto settings turned on later", later, core.PlanNotRequired, false)
	h.expectTask("a task filed after the change", h.file(""), core.PlanNeeded, true)
	h.cfg.Execution.AutoPlanApproval, h.cfg.Execution.AutoMergeApproval = false, false
	h.set(h.workspace, `"product_only"`)

	// A keyed retry answers with the first task, whatever the mode is by then.
	args := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"create_task","arguments":{"workspace_id":"alpha","body":"Once","repo":"app","idempotency_key":"once"}}}`
	first := h.do(h.manager(), http.MethodPost, "/mcp", args)
	h.set(h.workspace, `"ask"`)
	tasks, err := h.st.ListTasks(h.ctx)
	if err != nil {
		t.Fatal(err)
	}
	second := h.do(h.manager(), http.MethodPost, "/mcp", args)
	again, err := h.st.ListTasks(h.ctx)
	if err != nil || len(again) != len(tasks) {
		t.Fatalf("the retry left %d tasks, want %d, err %v", len(again), len(tasks), err)
	}
	for step, response := range map[string]*httptest.ResponseRecorder{"first": first, "retry": second} {
		if body := response.Body.String(); !strings.Contains(body, `\"plan_state\":\"not_required\"`) || !strings.Contains(body, `\"merge_approval\":false`) {
			t.Errorf("%s: %s", step, body)
		}
	}
}

// unreadableModes fails every decision mode read.
type unreadableModes struct{ store.Backend }

func (unreadableModes) GetDecisionMode(context.Context, store.DecisionModeTarget) (store.DecisionModeSetting, error) {
	return store.DecisionModeSetting{}, errors.New("connection lost")
}

func TestIntakeRefusesAnUnreadableMode(t *testing.T) {
	t.Parallel()
	h := newModeIntake(t)
	h.server.Store = unreadableModes{h.st}
	count := func() int {
		tasks, err := h.st.ListTasks(h.ctx)
		if err != nil {
			t.Fatal(err)
		}
		return len(tasks)
	}
	before := count()
	for _, fields := range []string{"", `,"plan_state":"needed"`, `,"merge_approval":true`} {
		if response := h.do(h.manager(), http.MethodPost, "/v1/tasks", `{"body":"x","repo":"app"`+fields+`}`); response.Code != http.StatusInternalServerError || strings.Contains(response.Body.String(), "connection lost") {
			t.Errorf("%q: %d %s", fields, response.Code, response.Body)
		}
	}
	if after := count(); after != before {
		t.Fatalf("a refused creation left %d tasks, want %d", after, before)
	}
	// A request that states both choices takes no default, so it needs no read.
	h.want(http.StatusCreated, http.MethodPost, "/v1/tasks", `{"body":"x","repo":"app","plan_state":"needed","merge_approval":true}`)
}

// A task that Auto or Product-only files without a merge approval still stops
// for each person that an enforced risk policy requires, and a recorded policy
// adds no hold. The approval tests of the routes and the stores file their
// tasks the same way, with that gate off.
func TestModesWithoutApprovalsKeepEnforcedRiskApprovals(t *testing.T) {
	t.Parallel()
	for _, decisionMode := range []string{`"auto"`, `"product_only"`} {
		h := newModeIntake(t)
		h.set(h.workspace, decisionMode)
		runEnforcedRiskApprovals(t, h, decisionMode)
	}
}

func runEnforcedRiskApprovals(t *testing.T, h *modeIntake, decisionMode string) {
	for _, mode := range []riskpolicy.Mode{riskpolicy.ModeRecord, riskpolicy.ModeEnforce} {
		policy := riskpolicy.Policy{Mode: mode, Tiers: riskpolicy.DefaultTable()}
		h.cfg.RiskPolicy = riskpolicy.SettingsFor(policy)
		task := h.file("")
		h.expectTask(decisionMode+" "+string(mode), task, core.PlanNotRequired, false)
		if task.SetupContract.Risk == nil || !reflect.DeepEqual(*task.SetupContract.Risk, policy) {
			t.Fatalf("%s %s: the task froze %+v", decisionMode, mode, task.SetupContract.Risk)
		}
		for _, tc := range []struct {
			name    string
			ratings []core.RiskRating
			author  string
			people  int
		}{
			{"low", []core.RiskRating{{Seq: 1, Source: core.RiskSourcePathRule, Tier: riskpolicy.TierLow}}, "", 0},
			{"medium", []core.RiskRating{{Seq: 1, Source: core.RiskSourcePathRule, Tier: riskpolicy.TierMedium}}, "", 1},
			{"high", []core.RiskRating{{Seq: 1, Source: core.RiskSourcePathRule, Tier: riskpolicy.TierHigh}}, "", 2},
			{"path rule", []core.RiskRating{{Seq: 1, Source: core.RiskSourcePathRule, Tier: riskpolicy.TierLow, HumanApprovals: 3}}, "", 3},
			{"untrusted author", nil, "usr_outside", 1},
		} {
			reads := store.RiskAcceptanceReads{
				Claims: func() ([]core.Event, []core.WorkOrder, error) {
					if tc.author == "" {
						return nil, nil, nil
					}
					return nil, []core.WorkOrder{{Stage: core.StageImplement, ClaimantID: core.TaskRunClaimantID(tc.author)}}, nil
				},
				TrustedAuthors: func() ([]string, error) { return nil, nil },
				OperateGates:   func(string) (bool, error) { return false, nil },
			}
			want := tc.people
			if mode == riskpolicy.ModeRecord {
				want = 0
			}
			people, hold, err := store.RiskAcceptanceHold(task, tc.ratings, reads)
			if err != nil || people != want || hold != (want > 0) {
				t.Errorf("%s %s %s: %d people and hold %t, want %d, err %v", decisionMode, mode, tc.name, people, hold, want, err)
			}
		}
	}
}

// The six mode choices are ordinary workspace settings: a manager saves them,
// a read serves them, and nobody else can change them. Each save flips one
// choice, and the other five keep their values.
func TestWorkspaceConfigKeepsEachModeApprovals(t *testing.T) {
	f := newRiskConfigFixture(t)
	type choices struct{ askPlan, askMerge, autoPlan, autoMerge, productPlan, productMerge bool }
	read := func(execution config.ExecutionPolicy) choices {
		return choices{
			execution.DefaultPlanState != "not_required", execution.MergeApproval,
			execution.AutoPlanApproval, execution.AutoMergeApproval,
			execution.ProductOnlyPlanApproval, execution.ProductOnlyMergeApproval,
		}
	}
	body := func(c choices) string {
		document := f.backend.record.Document
		execution := &document.Execution
		execution.DefaultPlanState, execution.SpecApproval = map[bool]string{true: "needed", false: "not_required"}[c.askPlan], nil
		execution.MergeApproval = c.askMerge
		execution.AutoPlanApproval, execution.AutoMergeApproval = c.autoPlan, c.autoMerge
		execution.ProductOnlyPlanApproval, execution.ProductOnlyMergeApproval = c.productPlan, c.productMerge
		data, err := json.Marshal(map[string]any{"document": document})
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	served := func() choices {
		return read(decodeRiskConfig(t, f.call(t, "viewer", http.MethodGet, "", "")).Document.Execution)
	}
	start := served()
	all := choices{true, true, true, true, true, true}
	for _, user := range []string{"viewer", "contributor", "maintainer"} {
		if write := f.call(t, user, http.MethodPut, body(all), ""); write.Code != http.StatusNotFound || f.backend.updates != 0 || served() != start {
			t.Fatalf("%s saved the choices: %d", user, write.Code)
		}
	}
	current := start
	flips := []func(*choices){
		func(c *choices) { c.askPlan = !c.askPlan }, func(c *choices) { c.askMerge = !c.askMerge },
		func(c *choices) { c.autoPlan = !c.autoPlan }, func(c *choices) { c.autoMerge = !c.autoMerge },
		func(c *choices) { c.productPlan = !c.productPlan }, func(c *choices) { c.productMerge = !c.productMerge },
	}
	// Two rounds turn each choice on and then off again.
	for round := 0; round < 2; round++ {
		for i, flip := range flips {
			next := current
			flip(&next)
			if write := f.call(t, "operator", http.MethodPut, body(next), ""); write.Code != http.StatusOK {
				t.Fatalf("round %d choice %d: %d %s", round, i, write.Code, write.Body)
			}
			if got := served(); got != next {
				t.Errorf("round %d choice %d: the read serves %+v, want %+v", round, i, got, next)
			}
			current = next
		}
	}
	// A save against an older version changes nothing.
	updates := f.backend.updates
	if stale := f.call(t, "operator", http.MethodPut, body(all), "1"); stale.Code != http.StatusPreconditionFailed || f.backend.updates != updates || served() != current {
		t.Fatalf("a stale save: %d, served %+v", stale.Code, served())
	}
}

// The impact preview reads two lists beside the document. Reading them,
// proposing, a refused confirm and the confirm itself all file no task.
func TestRequirementEditFilesNoTask(t *testing.T) {
	t.Parallel()
	h := newModeIntake(t)
	content := func(criterion string) string {
		body, err := json.Marshal(map[string]string{"content": "# Export\n\n```conveyor:requirements\n- id: REQ-1\n  statement: A person can export a report.\n  user_story:\n    as_a: reader\n    i_want: an export\n    so_that: I can share it\n  acceptance_criteria:\n    - id: AC-1.1\n      statement: " + criterion + "\n```\n"})
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	first := strings.Replace(content("The export holds every row."), "{", `{"id":"req-export","title":"Export",`, 1)
	h.want(http.StatusCreated, http.MethodPost, "/v1/requirements", first)
	confirm := func(token, version, expected string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/v1/requirements/req-export/versions/"+version+"/confirm", nil)
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("X-Workspace-ID", "alpha")
		request.Header.Set("If-Match", expected)
		return h.serve(request)
	}
	if response := confirm(h.manager(), "1", `"0"`); response.Code != http.StatusOK {
		t.Fatalf("first confirm: %d %s", response.Code, response.Body)
	}
	tasks := func() int {
		all, err := h.st.ListTasks(h.ctx)
		if err != nil {
			t.Fatal(err)
		}
		return len(all)
	}
	before := tasks()

	proposer := h.tokens[core.WorkspaceRoleContributor]
	if response := h.do(proposer, http.MethodPost, "/v1/requirements/req-export/versions", content("The export holds each selected row.")); response.Code != http.StatusCreated {
		t.Fatalf("propose: %d %s", response.Code, response.Body)
	}
	viewer := h.tokens[core.WorkspaceRoleViewer]
	var documents struct {
		Decisions          []json.RawMessage `json:"decisions"`
		AcceptanceCriteria []struct {
			ID            string   `json:"id"`
			CitingTaskIDs []string `json:"citing_task_ids"`
		} `json:"acceptance_criteria"`
	}
	read := h.do(viewer, http.MethodGet, "/v1/requirements/req-export/insights/documents", "")
	if err := json.Unmarshal(read.Body.Bytes(), &documents); err != nil || read.Code != http.StatusOK || documents.Decisions == nil ||
		len(documents.AcceptanceCriteria) != 1 || documents.AcceptanceCriteria[0].ID != "AC-1.1" || documents.AcceptanceCriteria[0].CitingTaskIDs == nil {
		t.Fatalf("documents: %d %s, err %v", read.Code, read.Body, err)
	}
	if list := h.do(viewer, http.MethodGet, "/v1/decisions?limit=100&offset=0", ""); list.Code != http.StatusOK || list.Header().Get("X-Conveyor-Total") != "0" {
		t.Fatalf("decisions: %d %s, total %q", list.Code, list.Body, list.Header().Get("X-Conveyor-Total"))
	}
	if refused := confirm(proposer, "2", `"1"`); refused.Code < 400 {
		t.Fatalf("a person without the right confirmed the edit: %d", refused.Code)
	}
	if stale := confirm(h.manager(), "2", `"7"`); stale.Code < 400 {
		t.Fatalf("a confirm from another current version landed: %d", stale.Code)
	}
	if response := confirm(h.manager(), "2", `"1"`); response.Code != http.StatusOK {
		t.Fatalf("confirm: %d %s", response.Code, response.Body)
	}
	if after := tasks(); after != before {
		t.Fatalf("the edit left %d tasks, want %d", after, before)
	}
}
