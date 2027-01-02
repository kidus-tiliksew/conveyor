package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/pack"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

const (
	// Stricter than the live corpus on purpose (req-design-delivery AC-1.1).
	deliveryDesignCount   = 37
	deliveryDecisionCount = 103
	deliveryResponseBound = 65536
	deliveryPlanMinBytes  = 12 << 10
	deliveryDesignBytes   = 30 << 10
	deliveryPlanSentinel  = "PLAN-BODY-SENTINEL"
	deliveryDoneSentinel  = "DONE-CRITERION-SENTINEL"
	deliveryBodySentinel  = "DESIGN-BODY-SENTINEL"
	deliveryRecordMarker  = "DECISION-RECORD-SENTINEL"
	deliveryOverSentinel  = "SUPERSEDED-STATEMENT-SENTINEL"
	deliveryStatementMark = "SERVED-STATEMENT-SENTINEL"
)

type deliveryFixture struct {
	server   *Server
	store    store.Store
	ctx      context.Context
	task     core.Task
	plan     string
	designs  []string
	decision []string
}

// Designs attached out of ID order, one reached by a submission's diff, one
// covered only by the review diff's paths, and the rest governing elsewhere.
const (
	deliveryAttachedSecond = "component-delivery-fixture-30"
	deliveryAttachedFirst  = "component-delivery-fixture-31"
	deliverySubmissionDiff = "component-delivery-fixture-20"
	deliveryReviewDiff     = "component-delivery-fixture-21"
)

// deliveryPlainDiff is the comparison a fixture serves unless its test sets
// another one. No design of the fixture covers its path.
const deliveryPlainDiff = "diff --git a/plain/a.go b/plain/a.go\n--- a/plain/a.go\n+++ b/plain/a.go\n@@ -1 +1 @@\n-old\n+new\n"

func deliveryDesignID(index int) string {
	return fmt.Sprintf("component-delivery-fixture-%02d", index)
}

// The fixture's decision IDs follow from its fresh store: they count up from 1,
// and the retired decision and its replacement come last.
const (
	deliveryRetired     = "DEC-103"
	deliveryReplacement = "DEC-104"
)

// deliveryCites names the decisions that each text of the fixture cites.
// Design 00 always cites the ninth decision, and it only governs the
// repository.
type deliveryCites struct {
	body, plan string
	designs    map[string]string
}

func newDeliveryFixture(t *testing.T, id string, configure ...func(*core.Task)) *deliveryFixture {
	t.Helper()
	return newCitedDeliveryFixture(t, id, deliveryCites{body: "DEC-2", plan: "DEC-11"}, configure...)
}

func newCitedDeliveryFixture(t *testing.T, id string, cites deliveryCites, configure ...func(*core.Task)) *deliveryFixture {
	t.Helper()
	st := store.NewMemory()
	ctx := store.WithWorkspace(withCredentialActor(t.Context(), core.AuthenticatedCredential{ID: "pat-delivery", OwnerUserID: "usr-delivery", Kind: core.CredentialUser, Scope: core.CredentialScopeUser}), "demo")
	// The body is filler outside the documented bound's inputs (a 12 KiB plan,
	// 37 designs, and 103 long decisions). Nine sentences leave room for the
	// contract's progress_report_interval_seconds field (component-work-orders
	// invariant 67).
	body := strings.Repeat("Deliver this task against the confirmed requirements and record the evidence the reviewer reads. ", 9) + cites.body
	task := core.Task{ID: id, Workspace: "demo", Repo: "conveyor", Title: "Work orders name governing documents", Body: body, BaseBranch: "main", Branch: "conveyor/task-" + id, State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}
	for _, apply := range configure {
		apply(&task)
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	f := &deliveryFixture{store: st, ctx: ctx, task: task}
	for index := range deliveryDesignCount {
		designID := deliveryDesignID(index)
		paths := "    - nowhere/" + designID + "/**\n"
		switch designID {
		case deliverySubmissionDiff:
			paths = "    - internal/submitted/**\n"
		case deliveryReviewDiff:
			paths = "    - internal/reviewed/**\n"
		}
		title := fmt.Sprintf("Delivery fixture component number %02d", index)
		cited := cites.designs[designID]
		if index == 0 {
			cited = "DEC-9"
		}
		content := fmt.Sprintf("# %s\n\n%s-%s\n\n%s "+cited+"\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n%s```\n", title, deliveryBodySentinel, designID, strings.Repeat("Mechanism prose the session reads by section. ", deliveryDesignBytes/46), paths)
		design, version, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: designID, Title: title, Category: "Component design"}, core.SystemDesignVersion{Content: content, Origin: core.SystemDesignOriginOperator})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, version.Version); err != nil {
			t.Fatal(err)
		}
		f.designs = append(f.designs, designID)
	}
	// The last long statement replaces a retired decision, so the fixture holds
	// deliveryDecisionCount confirmed statements over the summary bound.
	longStatement := func(index int) string {
		statement := fmt.Sprintf("Decision %03d\n\nkeeps every delivered list bounded across lines, ", index) + strings.Repeat("and the operator reads the whole record elsewhere ", 8)
		if index%10 == 0 {
			statement = fmt.Sprintf("Decision %03d は", index) + strings.Repeat("決定の本文をここに長く記す。", 40)
		}
		return statement
	}
	for index := range deliveryDecisionCount - 1 {
		decision, err := st.ProposeDecision(ctx, core.Decision{Statement: longStatement(index), Context: deliveryRecordMarker + " context", AlternativesRejected: deliveryRecordMarker + " alternatives", Origin: core.DecisionOriginOperator})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = st.ConfirmDecision(ctx, decision.ID); err != nil {
			t.Fatal(err)
		}
		f.decision = append(f.decision, decision.ID)
	}
	superseded, err := st.ProposeDecision(ctx, core.Decision{Statement: deliveryOverSentinel, Context: "Retired.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.ConfirmDecision(ctx, superseded.ID); err != nil {
		t.Fatal(err)
	}
	replacement, err := st.ProposeDecision(ctx, core.Decision{Statement: longStatement(deliveryDecisionCount - 1), Context: "Current.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator, Supersedes: superseded.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.ConfirmDecision(ctx, replacement.ID); err != nil {
		t.Fatal(err)
	}
	f.decision = append(f.decision, replacement.ID)
	if superseded.ID != deliveryRetired || replacement.ID != deliveryReplacement {
		t.Fatalf("fixture decisions are %s and %s", superseded.ID, replacement.ID)
	}

	statements := make([]core.RequirementStatement, 0, 3)
	var yaml strings.Builder
	for index := range 3 {
		statement := fmt.Sprintf("%s %d says a work order shall carry the instructions of the session and name its governing documents.", deliveryStatementMark, index)
		criterion := fmt.Sprintf("When a session reads work order %d over MCP, the response shall carry the role instructions and no System Design body.", index)
		statements = append(statements, core.RequirementStatement{ID: fmt.Sprintf("REQ-%d", index+1), Statement: statement, AcceptanceCriteria: []core.AcceptanceCriterion{{ID: fmt.Sprintf("AC-%d.1", index+1), Statement: criterion}}})
		fmt.Fprintf(&yaml, "- id: REQ-%d\n  statement: %s\n  acceptance_criteria:\n    - id: AC-%d.1\n      statement: %s\n", index+1, statement, index+1, criterion)
	}
	requirement, version, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-delivery-fixture", Title: "Delivery fixture"}, core.RequirementVersion{Content: "# Delivery fixture\n\nProse beside the statements.\n\n```conveyor:requirements\n" + yaml.String() + "```", Statements: statements, Origin: core.RequirementOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, version.Version); err != nil {
		t.Fatal(err)
	}
	if _, err = st.UpdateTaskContext(ctx, task.ID, store.TaskContextChange{Add: store.TaskContextInput{RequirementIDs: []string{requirement.ID}, DesignIDs: []string{deliveryAttachedFirst}}}); err != nil {
		t.Fatal(err)
	}
	if _, err = st.UpdateTaskContext(ctx, task.ID, store.TaskContextChange{Add: store.TaskContextInput{DesignIDs: []string{deliveryAttachedSecond}}}); err != nil {
		t.Fatal(err)
	}

	var plan strings.Builder
	plan.WriteString("## Approach\n" + deliveryPlanSentinel + " opens the approach. " + cites.plan + "\n")
	for plan.Len() < deliveryPlanMinBytes-2048 {
		plan.WriteString("Keep the complete snapshot on the server and deliver one compact list of references to each session.\n")
	}
	plan.WriteString("\n## Files touched\n- internal/pack/pack.go\n\n## Ordering\n1. Project.\n\n## Risks\n- Size.\n\n## Done criteria\n")
	for index := 1; plan.Len() < deliveryPlanMinBytes; index++ {
		fmt.Fprintf(&plan, "%d. %s %d holds for the whole serialized response.\n", index, deliveryDoneSentinel, index)
	}
	f.plan = plan.String()
	spec, err := st.CreateSpecVersion(ctx, core.SpecVersion{TaskID: task.ID, Content: f.plan})
	if err != nil {
		t.Fatal(err)
	}
	if err = st.ApproveSpecVersion(ctx, task.ID, spec.Version); err != nil {
		t.Fatal(err)
	}

	// The exit's corpus: every design and decision the fixture stored counts.
	corpusBytes := 0
	for _, id := range f.designs {
		version, err := st.GetSystemDesignVersion(ctx, id, 1)
		if err != nil {
			t.Fatal(err)
		}
		corpusBytes += len(version.Content)
	}
	if len(f.designs) != deliveryDesignCount || corpusBytes <= 1<<20 {
		t.Fatalf("fixture has %d designs totalling %d bytes", len(f.designs), corpusBytes)
	}
	for _, id := range f.decision {
		decision, err := st.GetDecision(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if decision.Status != core.DecisionConfirmed || utf8.RuneCountInString(decision.Statement) <= core.DecisionSummaryMaxRunes {
			t.Fatalf("decision %s is %s with a %d-rune statement", id, decision.Status, utf8.RuneCountInString(decision.Statement))
		}
	}
	if len(f.decision) < deliveryDecisionCount || len(f.plan) < deliveryPlanMinBytes {
		t.Fatalf("fixture has %d decisions and a %d-byte plan", len(f.decision), len(f.plan))
	}

	bundle, err := pack.Load("../../pack")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Workspace: "demo", MaxBounces: 2, Repos: []config.Repo{{Name: "conveyor", URL: "https://github.com/org/conveyor", GitHub: "org/conveyor", Base: "main"}},
		Routing: config.Routing{Stages: map[string]config.StageRoute{
			"implement": {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"},
			"review":    {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"},
			"verify":    {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"},
		}}}
	dispatcher := dispatch.New(st, cfg, nil)
	dispatcher.DisableMemoryQueueForTest()
	f.server = NewServer(st)
	f.server.Workspace = "demo"
	f.server.WorkOrders = &workorder.Service{Store: st, Pack: bundle, Dispatcher: dispatcher, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil }}
	f.server.WorkOrders.ReviewDiffBetween = func(context.Context, string, string, string) (string, error) { return deliveryPlainDiff, nil }
	f.server.WorkOrders.ReviewPRDescription = func(context.Context, string, string) (string, error) { return "", nil }
	return f
}

// order creates a queued order of stage for the fixture's task.
func (f *deliveryFixture) order(t *testing.T, stage core.Stage) string {
	t.Helper()
	job := core.Job{ID: f.task.ID + "-" + string(stage) + "-1", TaskID: f.task.ID, Stage: stage, State: core.JobPending}
	if err := f.store.CreateJob(f.ctx, job); err != nil {
		t.Fatal(err)
	}
	order := core.WorkOrder{ID: job.ID, TaskID: f.task.ID, JobID: job.ID, Stage: stage}
	if stage != core.StageImplement {
		order.ReviewRound, order.ReviewSeat, order.BaselineSHA, order.HeadSHA = 1, 1, strings.Repeat("a", 40), strings.Repeat("b", 40)
	}
	if err := storetest.For(f.store).CreateWorkOrder(f.ctx, order); err != nil {
		t.Fatal(err)
	}
	return job.ID
}

// call posts one tools/call through the real handler and returns the whole
// JSON-RPC body and the tool result's text.
func (f *deliveryFixture) call(t *testing.T, tool string, arguments map[string]any) ([]byte, string) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": arguments}})
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	f.server.handleMCP(response, httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(payload)).WithContext(f.ctx))
	var envelope struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err = json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("%s response: %v", tool, err)
	}
	if envelope.Result.IsError || len(envelope.Result.Content) != 1 {
		t.Fatalf("%s result=%s", tool, response.Body.Bytes())
	}
	return response.Body.Bytes(), envelope.Result.Content[0].Text
}

// rawCall posts one tools/call and returns the body, whether the result is an
// error, and its text, so a refusal can be asserted.
func (f *deliveryFixture) rawCall(t *testing.T, tool string, arguments map[string]any) ([]byte, bool, string) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": arguments}})
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	f.server.handleMCP(response, httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(payload)).WithContext(f.ctx))
	var envelope struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err = json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("%s response: %v", tool, err)
	}
	text := ""
	if len(envelope.Result.Content) == 1 {
		text = envelope.Result.Content[0].Text
	}
	return response.Body.Bytes(), envelope.Result.IsError, text
}

// callWithID posts one tools/call with an explicit JSON-RPC id so a page's
// envelope budget is measured against the real id.
func (f *deliveryFixture) callWithID(t *testing.T, id any, tool string, arguments map[string]any) ([]byte, string) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": arguments}})
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	f.server.handleMCP(response, httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(payload)).WithContext(f.ctx))
	var envelope struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err = json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("%s response: %v", tool, err)
	}
	if envelope.Result.IsError || len(envelope.Result.Content) != 1 {
		t.Fatalf("%s result=%s", tool, response.Body.Bytes())
	}
	return response.Body.Bytes(), envelope.Result.Content[0].Text
}

func deliveryArgs(order, session string, extra map[string]any) map[string]any {
	arguments := map[string]any{"workspace_id": "demo", "work_order_id": order, "session_id": session}
	for key, value := range extra {
		arguments[key] = value
	}
	return arguments
}

// requireNoGovernanceBodies refuses any body or full-record sentinel anywhere
// in the serialized response (req-design-delivery AC-1.1).
func requireNoGovernanceBodies(t *testing.T, tool, text string) {
	t.Helper()
	for _, forbidden := range []string{deliveryBodySentinel, deliveryRecordMarker, deliveryOverSentinel, `"governance_snapshot":`, `"served_requirement_snapshot":`, `"alternatives_rejected"`} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("%s response carries %q", tool, forbidden)
		}
	}
}

// deliveryReviewDiffText builds a 40-file comparison whose text exceeds the
// 32 KiB inline limit. One path stays under internal/reviewed/ so the
// diff-covering design group still matches.
func deliveryReviewDiffText() string {
	var text strings.Builder
	for index := range 40 {
		path := fmt.Sprintf("internal/elsewhere/f%02d.go", index)
		if index == 0 {
			path = "internal/reviewed/f00.go"
		}
		fmt.Fprintf(&text, "diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n@@ -1 +1,40 @@\n-old\n", path, path, path, path)
		for line := range 40 {
			fmt.Fprintf(&text, "+new change line %02d that grows the comparison past the inline limit\n", line)
		}
	}
	return text.String()
}

var deliveryDecisionLine = regexp.MustCompile(`(?m)^- (DEC-\d+): (.*)$`)

// requireDecisionLines checks that the role lists exactly the wanted decisions
// in order, confirmed ones as lines and superseded ones as not active, that
// each summary keeps its bounds, and that the count and the note are there.
func requireDecisionLines(t *testing.T, role string, want []string, omitted int, note string) {
	t.Helper()
	got := []string{}
	for _, match := range deliveryDecisionLine.FindAllStringSubmatch(role, -1) {
		got = append(got, match[1])
		if utf8.RuneCountInString(match[2]) > core.DecisionSummaryMaxRunes || len(match[2]) > core.DecisionSummaryMaxBytes || !utf8.ValidString(match[2]) {
			t.Fatalf("%s summary out of bounds: %d runes, %d bytes", match[1], utf8.RuneCountInString(match[2]), len(match[2]))
		}
		if !strings.HasSuffix(match[2], "…") {
			t.Fatalf("long statement of %s lost its visible ellipsis: %q", match[1], match[2])
		}
	}
	if inactive := regexp.MustCompile(`(?m)^Not active authority: (.*)$`).FindStringSubmatch(role); inactive != nil {
		got = append(got, core.DecisionTokens(regexp.MustCompile(` \[[^\]]*\]`).ReplaceAllString(inactive[1], ""))...)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("role lists decisions %v, want %v", got, want)
	}
	if line := fmt.Sprintf("\nConfirmed decisions left out of this list: %d. %s\n", omitted, note); strings.Count(role, line) != 1 {
		t.Fatalf("role lacks %q: %s", line, role)
	}
}

// deliveredList is the JSON of one governance_references field, field by field,
// so a check sees a value that is missing or null.
type deliveredList map[string]json.RawMessage

func requireDeliveredList(t *testing.T, tool, text string) deliveredList {
	t.Helper()
	var response struct {
		References deliveredList   `json:"governance_references"`
		Error      json.RawMessage `json:"governance_references_error"`
	}
	if err := json.Unmarshal([]byte(text), &response); err != nil {
		t.Fatal(err)
	}
	if response.References == nil || response.Error != nil {
		t.Fatalf("%s carries no document list: error=%s", tool, response.Error)
	}
	return response.References
}

// requireDecisions checks the exact ordered decision IDs, the count, and the
// note of one list. No wanted ID means a present empty array.
func (l deliveredList) requireDecisions(t *testing.T, tool string, want []string, omitted int, note string) {
	t.Helper()
	if len(want) == 0 && string(l["decisions"]) != "[]" {
		t.Fatalf("%s decisions = %q, want a present []", tool, l["decisions"])
	}
	var decisions []core.GovernanceDecisionReference
	if err := json.Unmarshal(l["decisions"], &decisions); err != nil {
		t.Fatalf("%s decisions: %v", tool, err)
	}
	got := []string{}
	for _, decision := range decisions {
		got = append(got, decision.ID)
		if (decision.Status == core.DecisionConfirmed) != (decision.Summary != "") || (decision.Status == core.DecisionSuperseded) != (decision.SupersededBy != "") {
			t.Fatalf("%s decision = %+v", tool, decision)
		}
	}
	if !slices.Equal(got, append([]string{}, want...)) {
		t.Fatalf("%s lists decisions %v, want %v", tool, got, want)
	}
	if string(l["omitted_decision_count"]) != strconv.Itoa(omitted) {
		t.Fatalf("%s omitted_decision_count = %q, want %d", tool, l["omitted_decision_count"], omitted)
	}
	var gotNote string
	if err := json.Unmarshal(l["decision_list_note"], &gotNote); err != nil || gotNote != note {
		t.Fatalf("%s decision_list_note = %s, want %q", tool, l["decision_list_note"], note)
	}
}

// editedTaskStore serves another task body, because no act edits a stored one.
type editedTaskStore struct {
	store.Store
	store.ContextObservationStore
	body string
}

func (s editedTaskStore) GetTask(ctx context.Context, id string) (core.Task, error) {
	task, err := s.Store.GetTask(ctx, id)
	task.Body = s.body
	return task, err
}

// requireOrderedRoleGroups asserts each design appears once, at its version,
// under its group, with the groups in AC-1.2 order.
func requireOrderedRoleGroups(t *testing.T, role string, wantDiff []string) {
	t.Helper()
	attached := strings.Index(role, "## Attached to the task")
	diff := strings.Index(role, "## Covering the task's diff")
	repository := strings.Index(role, "## Governing the repository")
	if attached < 0 || repository < attached {
		t.Fatalf("group order attached=%d diff=%d repository=%d", attached, diff, repository)
	}
	if len(wantDiff) == 0 && diff >= 0 {
		t.Fatal("no-diff order has a diff group")
	}
	if len(wantDiff) > 0 && (diff < attached || repository < diff) {
		t.Fatalf("group order attached=%d diff=%d repository=%d", attached, diff, repository)
	}
	first, second := strings.Index(role, "- "+deliveryAttachedFirst+" v1:"), strings.Index(role, "- "+deliveryAttachedSecond+" v1:")
	if first < attached || second < first {
		t.Fatalf("attachment order lost: first=%d second=%d attached=%d", first, second, attached)
	}
	for _, id := range wantDiff {
		if at := strings.Index(role, "- "+id+" v1:"); at < diff || at > repository {
			t.Fatalf("%s at %d, want inside the diff group %d..%d", id, at, diff, repository)
		}
	}
	for index := range deliveryDesignCount {
		id := deliveryDesignID(index)
		if count := strings.Count(role, "- "+id+" v1: Delivery fixture component"); count != 1 {
			t.Fatalf("design %s listed %d times", id, count)
		}
	}
}

// TestWorkOrderDeliveryMCPResponses walks claim, renewal, get_work_order, and
// refresh over the real handler with a corpus stricter than the live one
// (req-design-delivery REQ-1; req-260802-72fc68 AC-2.2; req-task-centric-delivery AC-1.2).
func TestWorkOrderDeliveryMCPResponses(t *testing.T) {
	t.Parallel()
	f := newCitedDeliveryFixture(t, "delivery-implement", deliveryCites{body: "DEC-2 " + deliveryRetired, plan: "DEC-11", designs: map[string]string{deliveryAttachedSecond: "DEC-21"}})
	order := f.order(t, core.StageImplement)
	const session = "delivery-session"

	claimBody, claimText := f.call(t, "claim_work_order", deliveryArgs(order, session, map[string]any{"client_token": "delivery-token", "agent": "claude-code", "model": "claude-opus-5-5", "lease_seconds": 3600}))
	_, renewText := f.call(t, "renew_work_order", deliveryArgs(order, session, map[string]any{"lease_seconds": 3600}))
	contractBody, contractText := f.call(t, "get_work_order", deliveryArgs(order, session, nil))
	_, refreshText := f.call(t, "refresh_work_order_context", deliveryArgs(order, session, nil))

	for tool, text := range map[string]string{"claim_work_order": claimText, "renew_work_order": renewText, "get_work_order": contractText, "refresh_work_order_context": refreshText} {
		requireNoGovernanceBodies(t, tool, text)
		if len(text) >= deliveryResponseBound {
			t.Fatalf("%s result is %d bytes", tool, len(text))
		}
	}
	t.Logf("get_work_order: %d-byte JSON-RPC body (%d under the bound), %d-byte tool result (%d under)", len(contractBody), deliveryResponseBound-len(contractBody), len(contractText), deliveryResponseBound-len(contractText))
	t.Logf("claim_work_order: %d-byte JSON-RPC body (%d under the bound), %d-byte tool result (%d under)", len(claimBody), deliveryResponseBound-len(claimBody), len(claimText), deliveryResponseBound-len(claimText))
	if len(contractBody) >= deliveryResponseBound {
		t.Fatalf("get_work_order body is %d bytes, bound %d", len(contractBody), deliveryResponseBound)
	}
	if len(claimBody) >= deliveryResponseBound {
		t.Fatalf("claim_work_order body is %d bytes, bound %d", len(claimBody), deliveryResponseBound)
	}

	// The compact responses that carry no role hold the list once at the root.
	// Only the claim lists decisions, and every list names the same designs.
	want := []string{"DEC-11", "DEC-2", "DEC-21", deliveryRetired}
	claimDesigns := requireDeliveredList(t, "claim_work_order", claimText)["designs"]
	for tool, text := range map[string]string{"claim_work_order": claimText, "renew_work_order": renewText, "refresh_work_order_context": refreshText} {
		list := requireDeliveredList(t, tool, text)
		if tool == "claim_work_order" {
			list.requireDecisions(t, tool, want, len(f.decision)-3, core.ClaimDecisionReadNote)
		} else {
			list.requireDecisions(t, tool, nil, len(f.decision), core.UnlistedDecisionNote)
		}
		var designs []core.GovernanceDesignReference
		if err := json.Unmarshal(list["designs"], &designs); err != nil {
			t.Fatal(err)
		}
		if string(list["designs"]) != string(claimDesigns) || len(designs) != deliveryDesignCount {
			t.Fatalf("%s lists %d designs %s, want the claim's %s", tool, len(designs), list["designs"], claimDesigns)
		}
		if designs[0].ID != deliveryAttachedFirst || designs[0].Group != core.GovernanceDesignAttached || designs[1].ID != deliveryAttachedSecond || designs[2].Group != core.GovernanceDesignRepository || designs[0].Version != 1 || designs[0].Title == "" {
			t.Fatalf("%s design order=%+v", tool, designs[:3])
		}
		if strings.Count(text, deliveryAttachedFirst) != 1 {
			t.Fatalf("%s lists a design %d times", tool, strings.Count(text, deliveryAttachedFirst))
		}
		if strings.Contains(text, "role_prompt") {
			t.Fatalf("%s carries a role prompt", tool)
		}
	}

	var contract map[string]json.RawMessage
	if err := json.Unmarshal([]byte(contractText), &contract); err != nil {
		t.Fatal(err)
	}
	var role string
	if err := json.Unmarshal(contract["role_prompt"], &role); err != nil {
		t.Fatal(err)
	}
	if _, listed := contract["governance_references"]; listed {
		t.Fatal("get_work_order carries a structured list beside its role prompt")
	}
	if _, listed := contract["served_requirements"]; listed {
		t.Fatal("get_work_order repeats the served requirements outside its role prompt")
	}
	shipped, err := pack.Load("../../pack")
	if err != nil {
		t.Fatal(err)
	}
	shippedRole, err := shipped.Role(core.StageImplement)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(role, strings.TrimSpace(shippedRole)) {
		t.Fatal("role prompt does not open with the shipped implement role")
	}
	requireOrderedRoleGroups(t, role, nil)
	requireDecisionLines(t, role, want, len(f.decision)-3, core.ClaimDecisionReadNote)

	// The whole plan, its done criteria, and each statement stay, once each.
	var spec core.SpecVersion
	if err := json.Unmarshal(contract["approved_spec"], &spec); err != nil {
		t.Fatal(err)
	}
	if spec.Content != f.plan || len(f.plan) < deliveryPlanMinBytes {
		t.Fatalf("plan changed: %d bytes, want %d", len(spec.Content), len(f.plan))
	}
	if !strings.Contains(role, "`approved_spec.content`") {
		t.Fatal("role does not point at the plan's done criteria")
	}
	for sentinel, want := range map[string]int{deliveryPlanSentinel: 1, deliveryDoneSentinel + " 1 ": 1, deliveryStatementMark + " 0": 1, deliveryStatementMark + " 2": 1} {
		if got := strings.Count(contractText, sentinel); got != want {
			t.Fatalf("%q appears %d times, want %d", sentinel, got, want)
		}
	}
	if !strings.Contains(role, "When a session reads work order 2 over MCP") {
		t.Fatal("acceptance criterion missing from role")
	}

	// The list is the claimed one after the body, the plan, and an attached
	// design cite another decision, each on its own. The contract shows each new
	// text, so the list did not stay only because the edit was missed.
	reread := func(edit, visible string) {
		t.Helper()
		_, text := f.call(t, "get_work_order", deliveryArgs(order, session, nil))
		var again struct {
			RolePrompt string `json:"role_prompt"`
		}
		if err := json.Unmarshal([]byte(text), &again); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(text, visible) {
			t.Fatalf("the contract does not show the edited %s", edit)
		}
		requireDecisionLines(t, again.RolePrompt, want, len(f.decision)-3, core.ClaimDecisionReadNote)
	}
	f.server.WorkOrders.Store = editedTaskStore{Store: f.store, ContextObservationStore: f.store.(store.ContextObservationStore), body: "EDITED-BODY cites DEC-31."}
	reread("task body", "EDITED-BODY cites DEC-31.")
	f.server.WorkOrders.Store = f.store
	revised, err := f.store.CreateSpecVersion(f.ctx, core.SpecVersion{TaskID: f.task.ID, Content: "EDITED-PLAN cites DEC-32.\n\n" + f.plan})
	if err != nil {
		t.Fatal(err)
	}
	if err = f.store.ApproveSpecVersion(f.ctx, f.task.ID, revised.Version); err != nil {
		t.Fatal(err)
	}
	reread("plan", "EDITED-PLAN cites DEC-32.")
	next, err := f.store.ProposeSystemDesignVersion(f.ctx, core.SystemDesignVersion{DocumentID: deliveryAttachedSecond, Content: "# Next\n\nDEC-33\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - nowhere/**\n```\n", Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = f.store.ConfirmSystemDesignVersion(f.ctx, deliveryAttachedSecond, next.Version); err != nil {
		t.Fatal(err)
	}
	if _, err = f.store.UpdateTaskContext(f.ctx, f.task.ID, store.TaskContextChange{Remove: store.TaskContextInput{DesignIDs: []string{deliveryAttachedSecond}}}); err != nil {
		t.Fatal(err)
	}
	if _, err = f.store.UpdateTaskContext(f.ctx, f.task.ID, store.TaskContextChange{Add: store.TaskContextInput{DesignIDs: []string{deliveryAttachedSecond}}}); err != nil {
		t.Fatal(err)
	}
	reread("attached design", "- "+deliveryAttachedSecond+" v2:")

	// Naming a document is not reading it: delivering the list records no
	// consultation for any listed design (req-design-delivery AC-5.2).
	events, err := f.store.ListEvents(f.ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Kind == "system_design.consulted" {
			t.Fatalf("delivery recorded a consultation: %s", event.Payload)
		}
	}
}

// TestWorkOrderDeliveryReviewListsPinsAndOrdersTheDiff pins authority at claim,
// moves the live corpus, and proves the list and the freshness comparison each
// keep their meaning (req-design-delivery AC-1.2, AC-1.4, AC-6.1).
func TestWorkOrderDeliveryReviewListsPinsAndOrdersTheDiff(t *testing.T) {
	t.Parallel()
	f := newCitedDeliveryFixture(t, "delivery-review", deliveryCites{plan: "DEC-11", designs: map[string]string{deliveryReviewDiff: "DEC-31"}})
	want := []string{"DEC-11", "DEC-31"}
	if _, err := f.store.AttachSubmissionGovernance(f.ctx, f.task.ID, "conveyor", []string{"internal/submitted/a.go"}, store.SubmissionGovernanceAttribution{WorkOrderID: "delivery-implement", SessionID: "implement-session"}); err != nil {
		t.Fatal(err)
	}
	diff := deliveryReviewDiffText()
	f.server.WorkOrders.ReviewDiffBetween = func(context.Context, string, string, string) (string, error) { return diff, nil }
	f.server.WorkOrders.ReviewPRDescription = func(context.Context, string, string) (string, error) { return "Pull request description.", nil }
	order := f.order(t, core.StageReview)
	const session = "delivery-review-session"
	_, reviewClaimText := f.call(t, "claim_work_order", deliveryArgs(order, session, map[string]any{"client_token": "delivery-review-token", "agent": "codex", "model": "gpt-6.1-sol", "lease_seconds": 3600}))
	requireNoGovernanceBodies(t, "claim_work_order", reviewClaimText)
	if !strings.Contains(reviewClaimText, `"governance_snapshot_digest":`) || !strings.Contains(reviewClaimText, `"governance_references":`) {
		t.Fatalf("review claim lost its pin identity or list: %d bytes", len(reviewClaimText))
	}
	claimList := requireDeliveredList(t, "claim_work_order", reviewClaimText)
	claimList.requireDecisions(t, "claim_work_order", want, len(f.decision)-2, core.ClaimDecisionReadNote)
	// Every other lifecycle response of a pinned order stays free of bodies too.
	_, progressText := f.call(t, "report_progress", deliveryArgs(order, session, map[string]any{"message": "Reading the pinned designs."}))
	requireNoGovernanceBodies(t, "report_progress", progressText)
	_, usageText := f.call(t, "report_usage", deliveryArgs(order, session, map[string]any{"tokens_in": 10, "tokens_out": 5}))
	requireNoGovernanceBodies(t, "report_usage", usageText)

	before, err := f.store.GetWorkOrder(f.ctx, order)
	if err != nil {
		t.Fatal(err)
	}
	if before.GovernanceSnapshot == nil || len(before.GovernanceSnapshot.Designs) != deliveryDesignCount || len(before.GovernanceSnapshot.Decisions) <= deliveryDecisionCount || !strings.Contains(before.GovernanceSnapshot.Designs[0].Content, deliveryBodySentinel) {
		t.Fatal("review claim did not pin complete authority")
	}
	digest := before.GovernanceSnapshotDigest

	baselineContext, err := f.server.WorkOrders.Get(f.ctx, order, session)
	if err != nil {
		t.Fatal(err)
	}
	baseline := struct{ ContextFreshness core.ContextFreshness }{ContextFreshness: baselineContext.ContextFreshness}

	// Move the live corpus past the pin.
	for _, id := range []string{deliveryAttachedFirst, deliveryDesignID(0)} {
		next, err := f.store.ProposeSystemDesignVersion(f.ctx, core.SystemDesignVersion{DocumentID: id, Content: "# Newer\n\nNEWER-BODY-SENTINEL\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - nowhere/**\n```\n", Origin: core.SystemDesignOriginOperator})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = f.store.ConfirmSystemDesignVersion(f.ctx, id, next.Version); err != nil {
			t.Fatal(err)
		}
	}
	later, err := f.store.ProposeDecision(f.ctx, core.Decision{Statement: "A decision confirmed after the pin.", Context: "Later.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.store.ConfirmDecision(f.ctx, later.ID); err != nil {
		t.Fatal(err)
	}

	contractContext, err := f.server.WorkOrders.Get(f.ctx, order, session)
	if err != nil {
		t.Fatal(err)
	}
	contract := contractContext.Outbound()
	if contract.Diff != "" || contract.ChangeSummary == nil || contract.ChangeSummary.DiffInline || contract.ChangeSummary.FileCount != 40 || contract.ChangeSummary.TotalBytes != len(diff) {
		t.Fatalf("bounded review change: diff=%d bytes summary=%+v", len(contract.Diff), contract.ChangeSummary)
	}
	if contract.Order.GovernanceSnapshotDigest != digest {
		t.Fatalf("digest=%q, want the pinned digest %q", contract.Order.GovernanceSnapshotDigest, digest)
	}
	requireOrderedRoleGroups(t, contract.RolePrompt, []string{deliverySubmissionDiff, deliveryReviewDiff})
	requireDecisionLines(t, contract.RolePrompt, want, len(f.decision)-2, core.ClaimDecisionReadNote)
	if strings.Contains(contract.RolePrompt, "- "+later.ID+":") || strings.Contains(contract.RolePrompt, "NEWER-BODY-SENTINEL") || strings.Contains(contract.RolePrompt, deliveryAttachedFirst+" v2") {
		t.Fatal("review role names authority newer than its pin")
	}
	if !strings.Contains(contract.RolePrompt, "read every section, including every page of a large one, of each design listed as attached to the task or covering the diff") {
		t.Fatal("review role does not require reading governing designs in full")
	}
	// The plan, role prompt, and 103 long decisions stay inline and are not
	// refused for size. The 40-file comparison is paged out.
	body, isError, contractText := f.rawCall(t, "get_work_order", deliveryArgs(order, session, nil))
	if isError {
		t.Fatalf("review contract refused: %q", contractText)
	}
	if !strings.Contains(contractText, "change_summary") || strings.Contains(contractText, "CLAIM-CHANGE-SENTINEL") {
		t.Fatalf("review contract missing summary or still inlining the diff: %d bytes", len(body))
	}
	var delivered struct {
		Diff          string `json:"diff"`
		ChangeSummary struct {
			Files      []struct{ Path string } `json:"files"`
			FileCount  int                     `json:"file_count"`
			DiffInline bool                    `json:"diff_inline"`
		} `json:"change_summary"`
	}
	if err := json.Unmarshal([]byte(contractText), &delivered); err != nil {
		t.Fatal(err)
	}
	if delivered.Diff != "" || delivered.ChangeSummary.DiffInline || delivered.ChangeSummary.FileCount != 40 || len(delivered.ChangeSummary.Files) != 40 {
		t.Fatalf("paged review change: diff=%d summary=%+v", len(delivered.Diff), delivered.ChangeSummary)
	}
	t.Logf("review get_work_order: %d-byte tools/call body", len(body))

	// Compact responses name the same pins, and freshness still sees the move.
	_, renewText := f.call(t, "renew_work_order", deliveryArgs(order, session, map[string]any{"lease_seconds": 3600}))
	_, refreshText := f.call(t, "refresh_work_order_context", deliveryArgs(order, session, map[string]any{"prior_revision": baseline.ContextFreshness.SelectionRevision}))
	for tool, text := range map[string]string{"renew_work_order": renewText, "refresh_work_order_context": refreshText} {
		requireNoGovernanceBodies(t, tool, text)
		// The count is the pin's, so the later decision does not change it. The
		// designs are the claim's, also the one that only the diff reached.
		list := requireDeliveredList(t, tool, text)
		list.requireDecisions(t, tool, nil, len(f.decision), core.UnlistedDecisionNote)
		if string(list["designs"]) != string(claimList["designs"]) {
			t.Fatalf("%s designs = %s, want the claim's %s", tool, list["designs"], claimList["designs"])
		}
		var response struct {
			References core.GovernanceReferences `json:"governance_references"`
		}
		if err = json.Unmarshal([]byte(text), &response); err != nil {
			t.Fatal(err)
		}
		if response.References.Designs[0].ID != deliveryAttachedFirst || response.References.Designs[0].Version != 1 {
			t.Fatalf("%s lists %+v, want the pinned version", tool, response.References.Designs[0])
		}
		for _, decision := range response.References.Decisions {
			if decision.ID == later.ID {
				t.Fatalf("%s lists a decision newer than its pin", tool)
			}
		}
	}

	after, err := f.store.GetWorkOrder(f.ctx, order)
	if err != nil {
		t.Fatal(err)
	}
	if after.GovernanceSnapshotDigest != digest || !strings.Contains(after.GovernanceSnapshot.Designs[0].Content, deliveryBodySentinel) {
		t.Fatal("delivery changed the stored pin")
	}
}

// TestWorkOrderDeliveryVerifyListsPinsAndReportsDivergence keeps verify's
// pinned list and its live comparison apart (req-design-delivery AC-1.4;
// component-context-freshness, Pinned verify authority).
func TestWorkOrderDeliveryVerifyListsPinsAndReportsDivergence(t *testing.T) {
	t.Parallel()
	f := newCitedDeliveryFixture(t, "delivery-verify", deliveryCites{plan: "DEC-11", designs: map[string]string{deliveryAttachedFirst: "DEC-21", deliveryReviewDiff: "DEC-31"}}, func(task *core.Task) {
		task.SetupContract.VerifyStage = true
		task.NextStage = core.StageVerify
		task.ReviewedHeadSHA = strings.Repeat("b", 40)
	})
	order := f.order(t, core.StageVerify)
	const session = "delivery-verify-session"
	want := []string{"DEC-11", "DEC-21"}
	f.server.WorkOrders.ReviewDiffBetween = func(context.Context, string, string, string) (string, error) {
		t.Error("a verify claim read the review diff")
		return "", nil
	}
	_, claimText := f.call(t, "claim_work_order", deliveryArgs(order, session, map[string]any{"client_token": "delivery-verify-token", "agent": "codex", "model": "gpt-6.1-sol", "lease_seconds": 3600}))
	requireDeliveredList(t, "claim_work_order", claimText).requireDecisions(t, "claim_work_order", want, len(f.decision)-2, core.ClaimDecisionReadNote)
	next, err := f.store.ProposeSystemDesignVersion(f.ctx, core.SystemDesignVersion{DocumentID: deliveryDesignID(0), Content: "# Newer\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - nowhere/**\n```\n", Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = f.store.ConfirmSystemDesignVersion(f.ctx, deliveryDesignID(0), next.Version); err != nil {
		t.Fatal(err)
	}
	_, contractText := f.call(t, "get_work_order", deliveryArgs(order, session, nil))
	requireNoGovernanceBodies(t, "get_work_order", contractText)
	var contract struct {
		RolePrompt string `json:"role_prompt"`
	}
	if err = json.Unmarshal([]byte(contractText), &contract); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(contract.RolePrompt, "- "+deliveryDesignID(0)+" v1:") || strings.Contains(contract.RolePrompt, "- "+deliveryDesignID(0)+" v2:") {
		t.Fatal("verify role does not name the pinned version")
	}
	requireDecisionLines(t, contract.RolePrompt, want, len(f.decision)-2, core.ClaimDecisionReadNote)
	_, refreshText := f.call(t, "refresh_work_order_context", deliveryArgs(order, session, nil))
	var refreshed workorder.FreshnessDelivery
	if err = json.Unmarshal([]byte(refreshText), &refreshed); err != nil {
		t.Fatal(err)
	}
	if refreshed.AuthorityDivergenceCount == 0 || refreshed.GovernanceReferences == nil {
		t.Fatalf("verify refresh lost its divergence or its list: count=%d", refreshed.AuthorityDivergenceCount)
	}
	requireDeliveredList(t, "refresh_work_order_context", refreshText).requireDecisions(t, "refresh_work_order_context", nil, len(f.decision), core.UnlistedDecisionNote)
	for _, design := range refreshed.GovernanceReferences.Designs {
		if design.ID == deliveryDesignID(0) && design.Version != 1 {
			t.Fatalf("verify refresh lists %+v, want the pinned version", design)
		}
	}
}

// TestWorkOrderDeliveryFreshnessStillDetectsLiveChange proves an implement
// session still learns the live authority moved, with the changed reference
// named but not the whole list again.
func TestWorkOrderDeliveryFreshnessStillDetectsLiveChange(t *testing.T) {
	t.Parallel()
	f := newDeliveryFixture(t, "delivery-freshness")
	order := f.order(t, core.StageImplement)
	const session = "delivery-freshness-session"
	f.call(t, "claim_work_order", deliveryArgs(order, session, map[string]any{"client_token": "delivery-freshness-token", "agent": "claude-code", "model": "claude-opus-5-5", "lease_seconds": 3600}))
	_, baselineText := f.call(t, "get_work_order", deliveryArgs(order, session, nil))
	var baseline struct {
		ContextFreshness core.ContextFreshness `json:"context_freshness"`
	}
	if err := json.Unmarshal([]byte(baselineText), &baseline); err != nil {
		t.Fatal(err)
	}
	if len(baseline.ContextFreshness.Snapshot.AuthorityReferences) != 0 || baseline.ContextFreshness.Snapshot.AuthorityDigest == "" {
		t.Fatalf("freshness envelope snapshot=%+v, want the digest without a second list", baseline.ContextFreshness.Snapshot)
	}
	next, err := f.store.ProposeSystemDesignVersion(f.ctx, core.SystemDesignVersion{DocumentID: deliveryDesignID(0), Content: "# Newer\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - nowhere/**\n```\n", Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = f.store.ConfirmSystemDesignVersion(f.ctx, deliveryDesignID(0), next.Version); err != nil {
		t.Fatal(err)
	}
	_, refreshText := f.call(t, "refresh_work_order_context", deliveryArgs(order, session, map[string]any{"prior_revision": baseline.ContextFreshness.SelectionRevision}))
	var refreshed workorder.FreshnessDelivery
	if err = json.Unmarshal([]byte(refreshText), &refreshed); err != nil {
		t.Fatal(err)
	}
	if !refreshed.AuthorityReferenceChanged || refreshed.PriorAuthorityDigest == "" || refreshed.PriorAuthorityDigest == refreshed.Snapshot.AuthorityDigest {
		t.Fatalf("refresh did not detect the live change: %+v", refreshed.ContextFreshness)
	}
	if len(refreshed.PriorAuthorityReferences) != 1 || refreshed.PriorAuthorityReferences[0] != "system_design:"+deliveryDesignID(0)+":v1" {
		t.Fatalf("prior references=%v, want only the changed one", refreshed.PriorAuthorityReferences)
	}
	if refreshed.GovernanceReferences == nil {
		t.Fatal("refresh carries no list")
	}
	found := false
	for _, design := range refreshed.GovernanceReferences.Designs {
		if design.ID == deliveryDesignID(0) {
			found = design.Version == 2
		}
	}
	if !found {
		t.Fatal("implement refresh does not list the new live version")
	}
}

// get_work_order states the workspace's progress report interval at each
// read: 600 for a workspace that never set it, 300 after a write of 5m, and an
// explicit 0 when no interval applies (req-delegated-execution AC-6.1;
// component-work-orders invariant 67).
func TestWorkOrderDeliveryStatesProgressReportInterval(t *testing.T) {
	t.Parallel()
	f := newDeliveryFixture(t, "delivery-interval")
	var mu sync.Mutex
	interval := ""
	fixtureConfig := f.server.WorkOrders.ConfigProvider
	f.server.WorkOrders.ConfigProvider = func(ctx context.Context) (*config.Config, error) {
		cfg, err := fixtureConfig(ctx)
		if err != nil {
			return nil, err
		}
		next := *cfg
		mu.Lock()
		defer mu.Unlock()
		next.Execution.ProgressReportIntervalText = interval
		return &next, nil
	}
	order := f.order(t, core.StageImplement)
	const session = "interval-session"
	f.call(t, "claim_work_order", deliveryArgs(order, session, map[string]any{"client_token": "interval-token", "agent": "claude-code", "model": "claude-opus-5-5", "lease_seconds": 3600}))
	for _, tc := range []struct {
		text string
		want string
	}{
		{"", "600"},
		{"5m", "300"},
		{"0", "0"},
	} {
		mu.Lock()
		interval = tc.text
		mu.Unlock()
		_, text := f.call(t, "get_work_order", deliveryArgs(order, session, nil))
		var contract map[string]json.RawMessage
		if err := json.Unmarshal([]byte(text), &contract); err != nil {
			t.Fatal(err)
		}
		if got := string(contract["progress_report_interval_seconds"]); got != tc.want {
			t.Fatalf("interval %q: progress_report_interval_seconds = %q, want %s", tc.text, got, tc.want)
		}
	}
}

// newBoundedReviewFixture serves a review order on a small corpus, so a
// review contract carrying change_summary stays well under the response
// bound. It reuses the delivery fixture shape.
func newBoundedReviewFixture(t *testing.T, id string, configure ...func(*core.Task)) *deliveryFixture {
	t.Helper()
	st := store.NewMemory()
	ctx := store.WithWorkspace(withCredentialActor(t.Context(), core.AuthenticatedCredential{ID: "pat-bounded", OwnerUserID: "usr-bounded", Kind: core.CredentialUser, Scope: core.CredentialScopeUser}), "demo")
	task := core.Task{ID: id, Workspace: "demo", Repo: "conveyor", Title: "Bounded review material", Body: "Read the change.", BaseBranch: "main", Branch: "conveyor/task-" + id, State: core.TaskRunning, NextStage: core.StageReview, CreatedAt: time.Now().UTC()}
	for _, apply := range configure {
		apply(&task)
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	f := &deliveryFixture{store: st, ctx: ctx, task: task}
	bundle, err := pack.Load("../../pack")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Workspace: "demo", MaxBounces: 2, Repos: []config.Repo{{Name: "conveyor", URL: "https://github.com/org/conveyor", GitHub: "org/conveyor", Base: "main"}},
		Routing: config.Routing{Stages: map[string]config.StageRoute{
			"review": {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"},
			"verify": {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"},
		}}}
	dispatcher := dispatch.New(st, cfg, nil)
	dispatcher.DisableMemoryQueueForTest()
	f.server = NewServer(st)
	f.server.Workspace = "demo"
	f.server.WorkOrders = &workorder.Service{Store: st, Pack: bundle, Dispatcher: dispatcher, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil }}
	f.server.WorkOrders.ReviewDiffBetween = func(context.Context, string, string, string) (string, error) { return deliveryPlainDiff, nil }
	f.server.WorkOrders.ReviewPRDescription = func(context.Context, string, string) (string, error) { return "", nil }
	return f
}

// TestWorkOrderDeliveryReviewMaterialBounds delivers an inline comparison and
// a cut description on a corpus that fits, and proves the digest and summary
// name the same bytes the order carries (component-work-orders invariant 27;
// req-review-gates-evidence AC-13.1, AC-13.2, AC-13.4).
func TestWorkOrderDeliveryReviewMaterialBounds(t *testing.T) {
	t.Parallel()
	f := newBoundedReviewFixture(t, "bounded-review")
	diff := "diff --git a/internal/reviewed/a.go b/internal/reviewed/a.go\n--- a/internal/reviewed/a.go\n+++ b/internal/reviewed/a.go\n@@ -1 +1,3 @@\n-old\n+one\n+two\n"
	description := "a" + strings.Repeat("é", 9000)
	f.server.WorkOrders.ReviewDiffBetween = func(context.Context, string, string, string) (string, error) { return diff, nil }
	f.server.WorkOrders.ReviewPRDescription = func(context.Context, string, string) (string, error) { return description, nil }
	order := f.order(t, core.StageReview)
	const session = "bounded-session"
	f.call(t, "claim_work_order", deliveryArgs(order, session, map[string]any{"client_token": "bounded-token", "agent": "codex", "model": "gpt-6.1-sol", "lease_seconds": 3600}))
	body, text := f.call(t, "get_work_order", deliveryArgs(order, session, nil))
	if len(body) >= deliveryResponseBound {
		t.Fatalf("bounded review body is %d bytes", len(body))
	}
	var contract struct {
		Diff                   string `json:"diff"`
		PullRequestDescription string `json:"pull_request_description"`
		Truncated              bool   `json:"pull_request_description_truncated"`
		Digest                 string `json:"pull_request_description_sha256"`
		ChangeSummary          struct {
			Files      []struct{ Path string } `json:"files"`
			FileCount  int                     `json:"file_count"`
			DiffInline bool                    `json:"diff_inline"`
		} `json:"change_summary"`
	}
	if err := json.Unmarshal([]byte(text), &contract); err != nil {
		t.Fatal(err)
	}
	if contract.Diff != diff || !contract.ChangeSummary.DiffInline {
		t.Fatalf("inline diff=%d bytes diff_inline=%v", len(contract.Diff), contract.ChangeSummary.DiffInline)
	}
	paths := core.DiffChangedPaths(diff)
	if contract.ChangeSummary.FileCount != len(paths) || len(contract.ChangeSummary.Files) != len(paths) {
		t.Fatalf("summary files=%+v want %v", contract.ChangeSummary.Files, paths)
	}
	for index, path := range paths {
		if contract.ChangeSummary.Files[index].Path != path {
			t.Fatalf("summary path[%d]=%q, want %q", index, contract.ChangeSummary.Files[index].Path, path)
		}
	}
	if !contract.Truncated || contract.PullRequestDescription != core.TruncateUTF8Bytes(description, 16<<10) || !utf8.ValidString(contract.PullRequestDescription) || !strings.HasPrefix(description, contract.PullRequestDescription) {
		t.Fatalf("description prefix=%d truncated=%v", len(contract.PullRequestDescription), contract.Truncated)
	}
	sum := sha256.Sum256([]byte(description))
	if contract.Digest != hex.EncodeToString(sum[:]) {
		t.Fatalf("digest=%q", contract.Digest)
	}
}

// TestWorkOrderDeliveryReadReviewMaterial pages the change and description
// through the MCP handler and proves every page advances, reassembles byte for
// byte, stays within the response bound, and refuses with no text
// (component-work-orders invariant 68; req-review-gates-evidence AC-13.3 to
// AC-13.5).
func TestWorkOrderDeliveryReadReviewMaterial(t *testing.T) {
	t.Parallel()
	f := newBoundedReviewFixture(t, "paged-review")
	multiPage := "diff --git a/internal/reviewed/a.go b/internal/reviewed/a.go\n--- a/internal/reviewed/a.go\n+++ b/internal/reviewed/a.go\n@@ -1,4000 +1,4000 @@\n"
	for index := range 4000 {
		multiPage += fmt.Sprintf("-old line %04d\n+new line %04d\n", index, index)
	}
	diffText := multiPage
	description := "Pull request description. " + strings.Repeat("body ", 2000)
	var diffFetches int
	f.server.WorkOrders.ReviewDiffBetween = func(context.Context, string, string, string) (string, error) {
		diffFetches++
		return diffText, nil
	}
	f.server.WorkOrders.ReviewPRDescription = func(context.Context, string, string) (string, error) { return description, nil }
	order := f.order(t, core.StageReview)
	const session = "paged-session"
	f.call(t, "claim_work_order", deliveryArgs(order, session, map[string]any{"client_token": "paged-token", "agent": "codex", "model": "gpt-6.1-sol", "lease_seconds": 3600}))
	// The claim reads the comparison once to find the designs it covers.
	if diffFetches != 1 {
		t.Fatalf("the claim fetched the diff %d times, want 1", diffFetches)
	}
	diffFetches = 0

	pages := func(part, path, digest string) (string, int) {
		t.Helper()
		var assembled strings.Builder
		offset := 0
		count := 0
		for {
			arguments := deliveryArgs(order, session, map[string]any{"part": part, "byte_offset": offset})
			if path != "" {
				arguments["path"] = path
			}
			if digest != "" {
				arguments["pull_request_description_sha256"] = digest
			}
			body, text := f.call(t, "read_review_material", arguments)
			if len(body) > deliveryResponseBound {
				t.Fatalf("%s page body is %d bytes", part, len(body))
			}
			var page struct {
				BaselineSHA    string `json:"baseline_sha"`
				HeadSHA        string `json:"head_sha"`
				Text           string `json:"text"`
				TotalBytes     int    `json:"total_bytes"`
				NextByteOffset *int   `json:"next_byte_offset"`
			}
			if err := json.Unmarshal([]byte(text), &page); err != nil {
				t.Fatal(err)
			}
			if page.BaselineSHA != strings.Repeat("a", 40) || page.HeadSHA != strings.Repeat("b", 40) {
				t.Fatalf("%s page comparison=%s...%s", part, page.BaselineSHA, page.HeadSHA)
			}
			if !utf8.ValidString(page.Text) {
				t.Fatalf("%s page splits a UTF-8 character", part)
			}
			assembled.WriteString(page.Text)
			count++
			if page.NextByteOffset == nil {
				if assembled.Len() != page.TotalBytes {
					t.Fatalf("%s reassembled %d bytes, want %d", part, assembled.Len(), page.TotalBytes)
				}
				break
			}
			if *page.NextByteOffset <= offset {
				t.Fatalf("%s page did not advance from %d", part, offset)
			}
			offset = *page.NextByteOffset
		}
		return assembled.String(), count
	}

	text, count := pages("diff", "", "")
	if text != diffText || count < 2 {
		t.Fatalf("diff reassembled %d bytes in %d pages, want %d", len(text), count, len(diffText))
	}
	if diffFetches != 1 {
		t.Fatalf("multi-page diff read fetched %d times, want 1", diffFetches)
	}
	if text, _ := pages("pull_request_description", "", digestOf(description)); text != description {
		t.Fatalf("description reassembled %d bytes", len(text))
	}
	// A long JSON-RPC id shrinks the page: the budget covers the envelope
	// handleMCP writes, so the body never exceeds the bound
	// (component-mcp-protocol invariant 19).
	longIDBody, longIDText := f.callWithID(t, strings.Repeat("9", 4096), "read_review_material", deliveryArgs(order, session, map[string]any{"part": "diff", "byte_offset": 0}))
	if len(longIDBody) > deliveryResponseBound {
		t.Fatalf("long-id page body is %d bytes", len(longIDBody))
	}
	var longIDPage struct {
		Text           string `json:"text"`
		NextByteOffset *int   `json:"next_byte_offset"`
	}
	if err := json.Unmarshal([]byte(longIDText), &longIDPage); err != nil {
		t.Fatal(err)
	}
	if longIDPage.Text == "" || longIDPage.NextByteOffset == nil {
		t.Fatalf("long-id page text=%d next=%v", len(longIDPage.Text), longIDPage.NextByteOffset)
	}

	// A single line longer than one page advances and reassembles.
	f.server.WorkOrders.ForgetCachedReviewDiff()
	diffText = strings.Repeat("é", 100000)
	if text, count := pages("diff", "", ""); text != diffText || count < 2 {
		t.Fatalf("long line reassembled %d bytes in %d pages", len(text), count)
	}
	// JSON-escaped characters keep every page within the bound.
	f.server.WorkOrders.ForgetCachedReviewDiff()
	diffText = strings.Repeat(`"\\`+"\t\n"+`é`, 30000)
	if text, _ := pages("diff", "", ""); text != diffText {
		t.Fatalf("escaped text reassembled %d bytes, want %d", len(text), len(diffText))
	}

	// Path selection by new path, unique previous path, and refusals.
	f.server.WorkOrders.ForgetCachedReviewDiff()
	diffText = "diff --git a/old/a.go b/new/a.go\nsimilarity index 80%\nrename from old/a.go\nrename to new/a.go\n--- a/old/a.go\n+++ b/new/a.go\n@@ -1 +1 @@\n-old\n+new\n" +
		"diff --git a/shared.txt b/one.txt\nsimilarity index 100%\ncopy from shared.txt\ncopy to one.txt\n" +
		"diff --git a/shared.txt b/two.txt\nsimilarity index 100%\ncopy from shared.txt\ncopy to two.txt\n"
	page, _ := pages("diff", "new/a.go", "")
	if !strings.Contains(page, "+new") || strings.Contains(page, "one.txt") {
		t.Fatalf("new path page=%q", page)
	}
	page, _ = pages("diff", "old/a.go", "")
	if !strings.Contains(page, "+new") {
		t.Fatalf("previous path page=%q", page)
	}
	if _, isError, errorText := f.rawCall(t, "read_review_material", deliveryArgs(order, session, map[string]any{"part": "diff", "path": "shared.txt"})); !isError || !strings.Contains(errorText, "one.txt") || !strings.Contains(errorText, "two.txt") {
		t.Fatalf("shared previous path isError=%v text=%q", isError, errorText)
	}
	if _, isError, errorText := f.rawCall(t, "read_review_material", deliveryArgs(order, session, map[string]any{"part": "diff", "path": "absent.go"})); !isError || !strings.Contains(errorText, "change_summary") {
		t.Fatalf("absent path isError=%v text=%q", isError, errorText)
	}

	// A description that changed between pages refuses the next page.
	first := digestOf(description)
	if _, isError, _ := f.rawCall(t, "read_review_material", deliveryArgs(order, session, map[string]any{"part": "pull_request_description", "pull_request_description_sha256": first, "byte_offset": 0})); isError {
		t.Fatal("description first page refused")
	}
	description = "Changed description."
	if _, isError, errorText := f.rawCall(t, "read_review_material", deliveryArgs(order, session, map[string]any{"part": "pull_request_description", "pull_request_description_sha256": first})); !isError || !strings.Contains(errorText, "pull request description changed: restart read") {
		t.Fatalf("changed description isError=%v text=%q", isError, errorText)
	}
}

func digestOf(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// TestWorkOrderDeliveryReadReviewMaterialRefusals refuses a reader with no
// live claim of the served order and changes nothing durable on success
// (component-work-orders invariant 68; req-review-gates-evidence AC-13.5).
func TestWorkOrderDeliveryReadReviewMaterialRefusals(t *testing.T) {
	t.Parallel()
	f := newBoundedReviewFixture(t, "refuse-review", func(task *core.Task) { task.SetupContract.VerifyStage = true })
	f.server.WorkOrders.ReviewDiffBetween = func(context.Context, string, string, string) (string, error) {
		return "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1 +1 @@\n-a\n+b\n", nil
	}
	f.server.WorkOrders.ReviewPRDescription = func(context.Context, string, string) (string, error) { return "", nil }
	order := f.order(t, core.StageReview)
	const session = "refuse-session"
	f.call(t, "claim_work_order", deliveryArgs(order, session, map[string]any{"client_token": "refuse-token", "agent": "codex", "model": "gpt-6.1-sol", "lease_seconds": 3600}))

	before, err := f.store.ListEvents(f.ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	f.call(t, "read_review_material", deliveryArgs(order, session, map[string]any{"part": "diff"}))
	after, err := f.store.ListEvents(f.ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("a page recorded %d events", len(after)-len(before))
	}

	if _, isError, errorText := f.rawCall(t, "read_review_material", deliveryArgs(order, "another-session", map[string]any{"part": "diff"})); !isError || errorText == "" {
		t.Fatalf("another session isError=%v text=%q", isError, errorText)
	}
	verifyFixture := newBoundedReviewFixture(t, "refuse-verify", func(task *core.Task) {
		task.SetupContract.VerifyStage = true
		task.NextStage = core.StageVerify
		task.ReviewedHeadSHA = strings.Repeat("b", 40)
	})
	verify := verifyFixture.order(t, core.StageVerify)
	const verifySession = "refuse-verify-session"
	verifyFixture.call(t, "claim_work_order", deliveryArgs(verify, verifySession, map[string]any{"client_token": "refuse-verify-token", "agent": "codex", "model": "gpt-6.1-sol", "lease_seconds": 3600}))
	if _, isError, errorText := verifyFixture.rawCall(t, "read_review_material", deliveryArgs(verify, verifySession, map[string]any{"part": "diff"})); !isError || !strings.Contains(errorText, "review or head-risk") {
		t.Fatalf("verify order isError=%v text=%q", isError, errorText)
	}
	if _, isError, _ := f.rawCall(t, "read_review_material", deliveryArgs(order, session, map[string]any{"part": "other"})); !isError {
		t.Fatal("unknown part accepted")
	}
	f.call(t, "release_work_order", deliveryArgs(order, session, map[string]any{"reason": "done reading"}))
	if _, isError, _ := f.rawCall(t, "read_review_material", deliveryArgs(order, session, map[string]any{"part": "diff"})); !isError {
		t.Fatal("released claim served a page")
	}

	expiredFixture := newBoundedReviewFixture(t, "expired-review")
	expired := expiredFixture.order(t, core.StageReview)
	const expiredSession = "expired-session"
	expiredFixture.call(t, "claim_work_order", deliveryArgs(expired, expiredSession, map[string]any{"client_token": "expired-token", "agent": "codex", "model": "gpt-6.1-sol", "lease_seconds": 3600}))
	claimed, err := expiredFixture.store.GetWorkOrder(expiredFixture.ctx, expired)
	if err != nil {
		t.Fatal(err)
	}
	claimed.LeaseExpiresAt = time.Now().Add(-time.Minute)
	requireOKHTTP(t, storetest.For(expiredFixture.store).UpdateWorkOrder(expiredFixture.ctx, claimed))
	if _, isError, errorText := expiredFixture.rawCall(t, "read_review_material", deliveryArgs(expired, expiredSession, map[string]any{"part": "diff"})); !isError || !strings.Contains(errorText, store.ErrWorkOrderClaimLost.Error()) {
		t.Fatalf("expired lease isError=%v text=%q", isError, errorText)
	}
}

// TestWorkOrderDeliveryReadReviewMaterialRefusesClaimChangeDuringRead changes
// the claim while the forge read is in flight: a release, a replacement claim,
// and a submitted verdict must each leave the reader with an error and no page
// text (component-work-orders invariant 68; req-review-gates-evidence AC-13.5).
func TestWorkOrderDeliveryReadReviewMaterialRefusesClaimChangeDuringRead(t *testing.T) {
	t.Parallel()
	const diff = "diff --git a/internal/reviewed/a.go b/internal/reviewed/a.go\n--- a/internal/reviewed/a.go\n+++ b/internal/reviewed/a.go\n@@ -1 +1 @@\n-old\n+CLAIM-CHANGE-SENTINEL\n"
	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, f *deliveryFixture, order, session string)
	}{
		{
			name: "release",
			mutate: func(t *testing.T, f *deliveryFixture, order, session string) {
				f.call(t, "release_work_order", deliveryArgs(order, session, map[string]any{"reason": "released during read"}))
			},
		},
		{
			name: "replacement claim",
			mutate: func(t *testing.T, f *deliveryFixture, order, session string) {
				claimed, err := f.store.GetWorkOrder(f.ctx, order)
				if err != nil {
					t.Fatal(err)
				}
				claimed.AttemptID = "replacement-attempt"
				requireOKHTTP(t, storetest.For(f.store).UpdateWorkOrder(f.ctx, claimed))
			},
		},
		{
			name: "submit",
			mutate: func(t *testing.T, f *deliveryFixture, order, session string) {
				claimed, err := f.store.GetWorkOrder(f.ctx, order)
				if err != nil {
					t.Fatal(err)
				}
				claimed.State = core.WorkOrderCompleted
				requireOKHTTP(t, storetest.For(f.store).UpdateWorkOrder(f.ctx, claimed))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newBoundedReviewFixture(t, "claim-change-"+strings.ReplaceAll(tc.name, " ", "-"))
			order := f.order(t, core.StageReview)
			const session = "claim-change-session"
			f.call(t, "claim_work_order", deliveryArgs(order, session, map[string]any{"client_token": "claim-change-token", "agent": "codex", "model": "gpt-6.1-sol", "lease_seconds": 3600}))
			mutated := false
			f.server.WorkOrders.ReviewDiffBetween = func(context.Context, string, string, string) (string, error) {
				if !mutated {
					mutated = true
					tc.mutate(t, f, order, session)
				}
				return diff, nil
			}
			f.server.WorkOrders.ReviewPRDescription = func(context.Context, string, string) (string, error) { return "", nil }
			page, err := f.server.WorkOrders.ReadReviewMaterial(f.ctx, order, session, workorder.ReviewMaterialRequest{Part: "diff"})
			if err == nil {
				t.Fatal("reader served a page after its claim changed")
			}
			if page.Text != "" || page.Part != "" || page.BaselineSHA != "" || page.HeadSHA != "" {
				t.Fatalf("refusal carried page text: %+v", page)
			}
		})
	}
}

// TestWorkOrderDeliveryPersonClaimCarriesNoCompanionAttribution proves that a
// person's claim, renewal, contract, and refresh over MCP serialize none of
// the three Companion claim attribution keys, so a person's order reads
// exactly as before they existed (component-companions; component-work-orders).
// The shared store round trip proves the same after a Companion-to-person
// reclaim on every backend.
func TestWorkOrderDeliveryPersonClaimCarriesNoCompanionAttribution(t *testing.T) {
	t.Parallel()
	f := newDeliveryFixture(t, "delivery-person-claim")
	order := f.order(t, core.StageImplement)
	const session = "person-claim-session"
	_, claimText := f.call(t, "claim_work_order", deliveryArgs(order, session, map[string]any{"client_token": "person-claim-token", "agent": "claude-code", "model": "claude-opus-5-5", "lease_seconds": 600}))
	_, renewText := f.call(t, "renew_work_order", deliveryArgs(order, session, map[string]any{"lease_seconds": 600}))
	_, contractText := f.call(t, "get_work_order", deliveryArgs(order, session, nil))
	for tool, text := range map[string]string{"claim_work_order": claimText, "renew_work_order": renewText, "get_work_order": contractText} {
		for _, key := range []string{`"companion_id"`, `"owner_user_id"`, `"agent_handle"`} {
			if strings.Contains(text, key) {
				t.Fatalf("%s serializes %s for a person's claim", tool, key)
			}
		}
	}
	stored, err := f.store.GetWorkOrder(f.ctx, order)
	if err != nil {
		t.Fatal(err)
	}
	if stored.CompanionID != "" || stored.OwnerUserID != "" || stored.AgentHandle != "" {
		t.Fatalf("a person's claim stored attribution %q %q %q", stored.CompanionID, stored.OwnerUserID, stored.AgentHandle)
	}
}

// TestCitedClaimListsEveryCitation claims an order whose plan cites every
// decision. The list holds all of them and stays inside the response bound, so
// nothing is cut to fit.
func TestCitedClaimListsEveryCitation(t *testing.T) {
	t.Parallel()
	all := make([]string, 0, deliveryDecisionCount+1)
	for index := 1; index <= deliveryDecisionCount+1; index++ {
		all = append(all, fmt.Sprintf("DEC-%d", index))
	}
	f := newCitedDeliveryFixture(t, "delivery-all-cited", deliveryCites{plan: strings.Join(all, ", ")})
	order := f.order(t, core.StageImplement)
	body, text := f.call(t, "claim_work_order", deliveryArgs(order, "all-cited-session", map[string]any{"client_token": "all-cited-token", "agent": "claude-code", "model": "claude-opus-5-6"}))
	want := slices.DeleteFunc(slices.Clone(all), func(id string) bool { return id == deliveryRetired })
	slices.Sort(want)
	requireDeliveredList(t, "claim_work_order", text).requireDecisions(t, "claim_work_order", append(want, deliveryRetired), 0, core.ClaimDecisionReadNote)
	t.Logf("claim_work_order with every decision cited: %d-byte JSON-RPC body (%d under the bound)", len(body), deliveryResponseBound-len(body))
	if len(body) >= deliveryResponseBound {
		t.Fatalf("claim body is %d bytes, bound %d", len(body), deliveryResponseBound)
	}
}

// concludedOrderStore answers a renewal with the completed order.
type concludedOrderStore struct{ store.Store }

func (s concludedOrderStore) RenewWorkerClaimCommand(ctx context.Context, lease taskops.TaskLease, id string, claim core.WorkOrderClaimIdentity, duration time.Duration) (core.WorkOrder, error) {
	order, err := s.Store.RenewWorkerClaimCommand(ctx, lease, id, claim, duration)
	order.State = core.WorkOrderCompleted
	return order, err
}

// TestCitedCompactReplies reads the raw JSON of every reply that lists no
// decision: a renewal, the acknowledgements of a submitted and a completed
// order, and a refresh, for each stage. decisions, omitted_decision_count, and
// decision_list_note are present in each, and the designs are the claim's.
func TestCitedCompactReplies(t *testing.T) {
	t.Parallel()
	type reply struct {
		stage core.Stage
		state core.WorkOrderState
	}
	replies := []reply{}
	for _, stage := range []core.Stage{core.StageImplement, core.StageReview, core.StageVerify} {
		replies = append(replies, reply{stage, core.WorkOrderSubmitted}, reply{stage, core.WorkOrderCompleted})
	}
	for _, tc := range replies {
		stage, state := tc.stage, tc.state
		t.Run(string(stage)+" "+string(state), func(t *testing.T) {
			t.Parallel()
			f := newCitedDeliveryFixture(t, "compact-"+string(stage), deliveryCites{plan: "DEC-11"}, func(task *core.Task) {
				if stage == core.StageVerify {
					task.SetupContract.VerifyStage = true
					task.NextStage = core.StageVerify
					task.ReviewedHeadSHA = strings.Repeat("b", 40)
				}
			})
			// The submission found one design, so an entry carries its source
			// and its matching paths.
			if _, err := f.store.AttachSubmissionGovernance(f.ctx, f.task.ID, "conveyor", []string{"internal/submitted/a.go"}, store.SubmissionGovernanceAttribution{WorkOrderID: "earlier", SessionID: "earlier-session"}); err != nil {
				t.Fatal(err)
			}
			order, session := f.order(t, stage), "compact-"+string(stage)+"-session"
			_, claimText := f.call(t, "claim_work_order", deliveryArgs(order, session, map[string]any{"client_token": session + "-token", "agent": "codex", "model": "gpt-6.1-sol", "lease_seconds": 3600}))
			claimed := requireDeliveredList(t, "claim_work_order", claimText)
			claimed.requireDecisions(t, "claim_work_order", []string{"DEC-11"}, len(f.decision)-1, core.ClaimDecisionReadNote)
			if !strings.Contains(string(claimed["designs"]), `"matching_paths":["internal/submitted/a.go"]`) {
				t.Fatalf("claim designs carry no matching path: %s", claimed["designs"])
			}
			requireReply := func(label, tool string, extra map[string]any) string {
				t.Helper()
				_, text := f.call(t, tool, deliveryArgs(order, session, extra))
				list := requireDeliveredList(t, label, text)
				list.requireDecisions(t, label, nil, len(f.decision), core.UnlistedDecisionNote)
				if string(list["designs"]) != string(claimed["designs"]) {
					t.Fatalf("%s designs = %s, want the claim's %s", label, list["designs"], claimed["designs"])
				}
				return text
			}
			requireReply("renewal", "renew_work_order", map[string]any{"lease_seconds": 3600})
			requireReply("refresh", "refresh_work_order_context", nil)
			stored, err := f.store.GetWorkOrder(f.ctx, order)
			if err != nil {
				t.Fatal(err)
			}
			stored.State = state
			if stage == core.StageImplement {
				stored.State = core.WorkOrderSubmitted
			}
			requireOKHTTP(t, storetest.For(f.store).UpdateWorkOrder(f.ctx, stored))
			if stored.State != state {
				// No single act of a session completes an implement order, so
				// the store answers the renewal as it does after the review.
				f.server.WorkOrders.Store = concludedOrderStore{f.store}
			}
			text := requireReply(string(state)+" acknowledgement", "renew_work_order", nil)
			if !strings.Contains(text, `"state":"`+string(state)+`"`) {
				t.Fatalf("%s acknowledgement answered another state", state)
			}
		})
	}

	// A workspace without decisions states a count of zero. Its order cites
	// nothing and still carries both fields.
	t.Run("zero", func(t *testing.T) {
		t.Parallel()
		f := newBoundedReviewFixture(t, "compact-zero")
		order := f.order(t, core.StageReview)
		_, claimText := f.call(t, "claim_work_order", deliveryArgs(order, "zero-session", map[string]any{"client_token": "zero-token", "agent": "codex", "model": "gpt-6.1-sol"}))
		requireDeliveredList(t, "claim_work_order", claimText).requireDecisions(t, "claim_work_order", nil, 0, core.ClaimDecisionReadNote)
		for tool, note := range map[string]string{"renew_work_order": core.UnlistedDecisionNote, "refresh_work_order_context": core.UnlistedDecisionNote} {
			_, text := f.call(t, tool, deliveryArgs(order, "zero-session", nil))
			requireDeliveredList(t, tool, text).requireDecisions(t, tool, nil, 0, note)
		}
	})

	// A claim of an older server saved no list. Its texts differ from those of
	// a claim that saved an empty list.
	t.Run("older claim", func(t *testing.T) {
		t.Parallel()
		roles := map[bool]string{}
		for _, saved := range []bool{true, false} {
			f := newCitedDeliveryFixture(t, "compact-older", deliveryCites{})
			order, session := f.order(t, core.StageImplement), "older-session"
			if saved {
				_, text := f.call(t, "claim_work_order", deliveryArgs(order, session, map[string]any{"client_token": "saved-token", "agent": "codex", "model": "gpt-6.1-sol"}))
				requireDeliveredList(t, "claim_work_order", text).requireDecisions(t, "claim_work_order", nil, len(f.decision), core.ClaimDecisionReadNote)
			} else {
				if _, err := storetest.For(f.store).ClaimWorkOrder(f.ctx, order, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("usr-delivery"), SessionID: session, ClientToken: "older-token", Agent: "codex", Model: "gpt-6.1-sol", Lease: time.Hour, OwnerUserID: "usr-delivery"}); err != nil {
					t.Fatal(err)
				}
			}
			_, contractText := f.call(t, "get_work_order", deliveryArgs(order, session, nil))
			var contract struct {
				RolePrompt string `json:"role_prompt"`
			}
			if err := json.Unmarshal([]byte(contractText), &contract); err != nil {
				t.Fatal(err)
			}
			note, renewNote := core.ClaimDecisionReadNote, core.UnlistedDecisionNote
			if !saved {
				note, renewNote = core.UnsavedDecisionNote, core.UnsavedDecisionNote
			}
			requireDecisionLines(t, contract.RolePrompt, []string{}, len(f.decision), note)
			_, renewText := f.call(t, "renew_work_order", deliveryArgs(order, session, nil))
			requireDeliveredList(t, "renew_work_order", renewText).requireDecisions(t, "renew_work_order", nil, len(f.decision), renewNote)
			roles[saved] = contract.RolePrompt
		}
		if !strings.Contains(roles[true], "cite none of them") || strings.Contains(roles[true], "no saved list") || !strings.Contains(roles[false], "no saved list") || strings.Contains(roles[false], "cite none of them") {
			t.Fatal("a saved empty list and a missing list read the same")
		}
	})
}

// backendFailureStore fails the claim command as a broken database does.
type backendFailureStore struct{ store.Store }

func (backendFailureStore) ClaimWorkOrderCommand(context.Context, taskops.TaskLease, string, core.WorkOrderClaim) (core.WorkOrder, error) {
	return core.WorkOrder{}, fmt.Errorf("claim write failed: %w", store.ErrBackendOperation)
}

// savedClaimLists returns the attempts of one order that hold a saved decision
// list. A refused claim returns no attempt to read by, so the test walks the
// memory store's own records.
func savedClaimLists(t *testing.T, st store.Store, order string) []string {
	t.Helper()
	records := reflect.Indirect(reflect.ValueOf(st)).FieldByName("claimDeliveries")
	if records.Kind() != reflect.Map {
		t.Fatalf("%T keeps no saved lists", st)
	}
	attempts := []string{}
	for _, key := range records.MapKeys() {
		if key.FieldByName("workOrderID").String() == order {
			attempts = append(attempts, key.FieldByName("attemptID").String())
		}
	}
	return attempts
}

// TestCitedClaimSkipsUnclaimableOrder claims a review order that waits for a
// retry or that no claim may take. GitHub is down and is not called, and the
// store's own refusal arrives with its retry time. An order that a claim can
// take does read the diff.
func TestCitedClaimSkipsUnclaimableOrder(t *testing.T) {
	t.Parallel()
	retryAt := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	for _, tc := range []struct {
		name    string
		prepare func(*core.WorkOrder)
		code    string
		after   *time.Time
		reads   int
	}{
		{"backoff", func(o *core.WorkOrder) { o.NextRetryAt = retryAt }, store.RefusalRetryBackoff, &retryAt, 0},
		{"suppressed retries", func(o *core.WorkOrder) {
			o.RetrySuppressed, o.RetrySuppressionReason = true, core.AttemptRetriesExhaustedReason
		}, store.RefusalAttemptRetriesExhausted, nil, 0},
		{"backoff that ended", func(o *core.WorkOrder) { o.NextRetryAt = time.Now().UTC().Add(-time.Second) }, "review_diff_unavailable", nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newBoundedReviewFixture(t, "diff-skip-"+strings.ReplaceAll(tc.name, " ", "-"))
			order := f.order(t, core.StageReview)
			stored, err := f.store.GetWorkOrder(f.ctx, order)
			if err != nil {
				t.Fatal(err)
			}
			tc.prepare(&stored)
			requireOKHTTP(t, storetest.For(f.store).UpdateWorkOrder(f.ctx, stored))
			reads, down := 0, true
			f.server.WorkOrders.ReviewDiffBetween = func(context.Context, string, string, string) (string, error) {
				reads++
				if down {
					return "", github.StatusError(503, errors.New("GitHub is down"))
				}
				return deliveryPlainDiff, nil
			}
			arguments := deliveryArgs(order, "skip-session", map[string]any{"client_token": "skip-token", "agent": "codex", "model": "gpt-6.1-sol"})
			body, isError, text := f.rawCall(t, "claim_work_order", arguments)
			var envelope struct {
				Result struct {
					Structured json.RawMessage `json:"structuredContent"`
				} `json:"result"`
			}
			if err := json.Unmarshal(body, &envelope); err != nil {
				t.Fatal(err)
			}
			got, ok := core.ParseRefusalBody(envelope.Result.Structured)
			if !isError || !ok || got.Error != tc.code || got.NextStep == nil || reads != tc.reads {
				t.Fatalf("claim refused as %q after %d diff reads, want %q after %d: %s", got.Error, reads, tc.code, tc.reads, text)
			}
			if tc.after != nil && (got.NextStep.After == nil || !got.NextStep.After.Equal(*tc.after)) {
				t.Fatalf("refusal after = %v, want %s", got.NextStep.After, tc.after)
			}
			if lists := savedClaimLists(t, f.store, order); len(lists) != 0 {
				t.Fatalf("the refused claim saved a list for %q", lists)
			}
			// The answer does not depend on GitHub while the claim reads nothing.
			down = false
			_, isError, again := f.rawCall(t, "claim_work_order", arguments)
			if tc.reads == 0 && (!isError || again != text || reads != 0) {
				t.Fatalf("with GitHub back the claim answers %q after %d diff reads, want %q", again, reads, text)
			}
			if tc.reads == 1 && (isError || reads != 2) {
				t.Fatalf("with GitHub back the claim fails after %d diff reads: %s", reads, again)
			}
		})
	}
}

// TestCitedReviewDiffRefusal claims a review order while GitHub cannot serve
// its diff. The claim is refused with the reason and the next step, writes
// nothing, and is not counted as a failed claim. The same order then claims
// once GitHub answers.
func TestCitedReviewDiffRefusal(t *testing.T) {
	t.Parallel()
	reset := time.Date(2030, 1, 2, 3, 4, 5, int(time.Millisecond), time.UTC)
	for _, tc := range []struct {
		name  string
		cause error
		want  core.RefusalBody
	}{
		{"failure", github.StatusError(503, errors.New("GITHUB-ANSWER-SENTINEL")), core.RefusalBody{Error: "review_diff_unavailable", NextStep: &core.RefusalStep{Text: "Claim the order again. If that fails too, ask the operator to check the GitHub connection of the workspace."}}},
		{"limit with a reset", github.RateLimitedError(reset, errors.New("GITHUB-ANSWER-SENTINEL")), core.RefusalBody{Error: "review_diff_rate_limited", NextStep: &core.RefusalStep{Text: "Claim the order again after the limit resets."}}},
		{"limit without a reset", github.RateLimitedError(time.Time{}, errors.New("GITHUB-ANSWER-SENTINEL")), core.RefusalBody{Error: "review_diff_rate_limited", NextStep: &core.RefusalStep{Text: "Wait for the limit to reset. Then claim the order again."}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newBoundedReviewFixture(t, "diff-refusal-"+strings.ReplaceAll(tc.name, " ", "-"))
			order := f.order(t, core.StageReview)
			arguments := deliveryArgs(order, "refused-session", map[string]any{"client_token": "refused-token", "agent": "codex", "model": "gpt-6.1-sol"})
			type state struct {
				Order    core.WorkOrder
				Task     core.Task
				Events   []core.Event
				Failures []core.WorkOrderClaimFailure
			}
			observe := func() string {
				t.Helper()
				var got state
				var err error
				if got.Order, err = f.store.GetWorkOrder(f.ctx, order); err != nil {
					t.Fatal(err)
				}
				if got.Task, err = f.store.GetTask(f.ctx, f.task.ID); err != nil {
					t.Fatal(err)
				}
				if got.Events, err = f.store.ListEvents(f.ctx, f.task.ID); err != nil {
					t.Fatal(err)
				}
				if got.Failures, err = f.store.ListWorkOrderClaimFailures(f.ctx, []string{order}); err != nil {
					t.Fatal(err)
				}
				return string(core.JSONPayload(got))
			}
			before := observe()
			served := 0
			f.server.WorkOrders.ReviewDiffBetween = func(context.Context, string, string, string) (string, error) {
				served++
				return "", tc.cause
			}
			body, isError, text := f.rawCall(t, "claim_work_order", arguments)
			if !isError || served != 1 {
				t.Fatalf("claim isError=%t after %d diff reads: %s", isError, served, body)
			}
			if strings.Contains(string(body), "GITHUB-ANSWER-SENTINEL") {
				t.Fatalf("the refusal shows the GitHub answer: %s", body)
			}
			var envelope struct {
				Result struct {
					Structured json.RawMessage `json:"structuredContent"`
				} `json:"result"`
			}
			if err := json.Unmarshal(body, &envelope); err != nil {
				t.Fatal(err)
			}
			got, ok := core.ParseRefusalBody(envelope.Result.Structured)
			if !ok || got.Error != tc.want.Error || !strings.Contains(got.Message, "review diff") || got.Unchanged != "This call did not grant a claim." || got.NextStep == nil ||
				got.NextStep.Actor != core.RefusalThisAgent || got.NextStep.Text != tc.want.NextStep.Text || !strings.HasPrefix(got.NextStep.Tool, "claim_work_order(") {
				t.Fatalf("refusal = %+v step %+v (text %q)", got, got.NextStep, text)
			}
			if tc.name == "limit with a reset" {
				// The half-shown millisecond rounds up, so the step is not early.
				if want := time.Date(2030, 1, 2, 3, 4, 6, 0, time.UTC); got.NextStep.After == nil || !got.NextStep.After.Equal(want) {
					t.Fatalf("refusal after = %v, want %s", got.NextStep.After, want)
				}
			} else if got.NextStep.After != nil {
				t.Fatalf("refusal names a time that GitHub did not give: %s", got.NextStep.After)
			}
			if after := observe(); after != before {
				t.Fatalf("the refused claim changed the stored state:\n%s\nwant\n%s", after, before)
			}
			if lists := savedClaimLists(t, f.store, order); len(lists) != 0 {
				t.Fatalf("the refused claim saved a list for %q", lists)
			}

			// The same recorder does count a real store failure.
			f.server.WorkOrders.ReviewDiffBetween = func(context.Context, string, string, string) (string, error) { return deliveryPlainDiff, nil }
			f.server.WorkOrders.Store = backendFailureStore{f.store}
			if _, isError, _ := f.rawCall(t, "claim_work_order", arguments); !isError {
				t.Fatal("a failed store command granted a claim")
			}
			if failures, err := f.store.ListWorkOrderClaimFailures(f.ctx, []string{order}); err != nil || len(failures) != 1 || failures[0].ConsecutiveFailures != 1 {
				t.Fatalf("claim failures after a store failure = %+v, %v", failures, err)
			}
			f.server.WorkOrders.Store = f.store
			_, claimText := f.call(t, "claim_work_order", arguments)
			requireDeliveredList(t, "claim_work_order", claimText)
			stored, err := f.store.GetWorkOrder(f.ctx, order)
			if err != nil {
				t.Fatal(err)
			}
			if _, found, err := f.store.GetClaimDelivery(f.ctx, order, stored.AttemptID); err != nil || !found {
				t.Fatalf("the successful claim saved no list: found=%t err=%v", found, err)
			}
			if lists := savedClaimLists(t, f.store, order); !slices.Equal(lists, []string{stored.AttemptID}) {
				t.Fatalf("the order holds lists for %q, want only %q", lists, stored.AttemptID)
			}
		})
	}
}

// submittedNotes returns the submission_notes recorded on the order's
// submitted work_order.updated event, and whether the key is present.
func submittedNotes(t *testing.T, h *implementerEvidenceHarness, order evidenceOrder) (string, bool) {
	t.Helper()
	events, err := h.st.ListCompactEvents(h.ctx, order.task)
	requireOKHTTP(t, err)
	for _, event := range events {
		var payload map[string]json.RawMessage
		if event.Kind != "work_order.updated" || json.Unmarshal(event.Payload, &payload) != nil || string(payload["id"]) != strconv.Quote(order.id) || string(payload["state"]) != `"submitted"` {
			continue
		}
		raw, present := payload["submission_notes"]
		var notes string
		if present && json.Unmarshal(raw, &notes) != nil {
			t.Fatalf("submission_notes=%s", raw)
		}
		return notes, present
	}
	t.Fatalf("order %s has no submitted event", order.id)
	return "", false
}

// MCP submit_for_review and the REST submit route accept optional
// submission_notes, store them with the submission, and write the old event
// shape when the notes are omitted. A non-string value, oversized notes, and
// notes with governance_preview are refused before any write.
func TestSubmitForReviewSubmissionNotesTransports(t *testing.T) {
	h := newImplementerEvidenceHarness(t)
	args := func(order evidenceOrder, extra map[string]any) map[string]any {
		values := map[string]any{"workspace_id": "demo", "work_order_id": order.id, "session_id": order.session, "head_sha": evidenceHead}
		for key, value := range extra {
			values[key] = value
		}
		return values
	}
	rest := func(order evidenceOrder, extra map[string]any) (int, string) {
		t.Helper()
		request := map[string]any{"session_id": order.session, "head_sha": evidenceHead}
		for key, value := range extra {
			request[key] = value
		}
		body, err := json.Marshal(request)
		requireOKHTTP(t, err)
		call := httptest.NewRequest(http.MethodPost, "/v1/work-orders/"+order.id+"/submit-for-review", bytes.NewReader(body))
		call.Header.Set("Authorization", "Bearer "+evidenceOwner)
		call.Header.Set("X-Workspace-ID", "demo")
		response := httptest.NewRecorder()
		h.handler.ServeHTTP(response, call)
		return response.Code, response.Body.String()
	}

	refused := h.implement(t)
	for name, extra := range map[string]map[string]any{
		"preview_notes":             {"governance_preview": true, "submission_notes": "Notes for the preview."},
		"submission_notes_type":     {"submission_notes": map[string]any{"text": "notes"}},
		"submission_notes_too_long": {"submission_notes": strings.Repeat("n", store.MaxSubmissionNotesBytes+1)},
	} {
		text, isError := mcpToolCall(t, h.handler, evidenceOwner, "submit_for_review", args(refused, extra))
		if !isError || !strings.Contains(text, name) {
			t.Fatalf("MCP %s: isError=%t text=%s", name, isError, text)
		}
		if code, body := rest(refused, extra); code < 400 || code >= 500 || !strings.Contains(body, name) {
			t.Fatalf("REST %s: status=%d body=%s", name, code, body)
		}
	}
	if stored, err := h.st.GetWorkOrder(h.ctx, refused.id); err != nil || stored.State != core.WorkOrderClaimed {
		t.Fatalf("refused notes left order %s err=%v", stored.State, err)
	}

	notes := "Done criteria:\n1. MCP stores notes.\n2. REST stores notes."
	viaMCP := h.implement(t)
	if text, isError := mcpToolCall(t, h.handler, evidenceOwner, "submit_for_review", args(viaMCP, map[string]any{"submission_notes": "  " + notes + "\n"})); isError {
		t.Fatalf("MCP submission: %s", text)
	}
	if got, present := submittedNotes(t, h, viaMCP); !present || got != notes {
		t.Fatalf("MCP notes=%q present=%t", got, present)
	}
	viaREST := h.implement(t)
	if code, body := rest(viaREST, map[string]any{"submission_notes": notes}); code != http.StatusOK {
		t.Fatalf("REST submission: status=%d body=%s", code, body)
	}
	if got, present := submittedNotes(t, h, viaREST); !present || got != notes {
		t.Fatalf("REST notes=%q present=%t", got, present)
	}
	for name, extra := range map[string]map[string]any{"omitted": nil, "null": {"submission_notes": nil}} {
		order := h.implement(t)
		if code, body := rest(order, extra); code != http.StatusOK {
			t.Fatalf("REST %s: status=%d body=%s", name, code, body)
		}
		if got, present := submittedNotes(t, h, order); present {
			t.Fatalf("REST %s recorded notes %q", name, got)
		}
	}
}

// rawNotesCall sends a submit_for_review body whose submission_notes literal
// is written byte for byte, so invalid bytes reach the server unchanged.
// It returns the HTTP status and body.
func rawNotesCall(t *testing.T, h *implementerEvidenceHarness, order evidenceOrder, mcp bool, literal []byte) (int, string) {
	t.Helper()
	fields := fmt.Sprintf(`"session_id":%q,"head_sha":%q,"workspace_id":"demo","work_order_id":%q,"submission_notes":`, order.session, evidenceHead, order.id)
	var body []byte
	path := "/v1/work-orders/" + order.id + "/submit-for-review"
	if mcp {
		body = append([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"submit_for_review","arguments":{`+fields), literal...)
		body = append(body, []byte(`}}}`)...)
		path = "/mcp"
	} else {
		body = append([]byte(`{`+fields), literal...)
		body = append(body, '}')
	}
	request := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+evidenceOwner)
	request.Header.Set("X-Workspace-ID", "demo")
	response := httptest.NewRecorder()
	h.handler.ServeHTTP(response, request)
	return response.Code, response.Body.String()
}

// Invalid UTF-8 bytes and unpaired surrogate escapes inside the JSON
// submission_notes string decode to U+FFFD, so both transports check the raw
// literal first. A refused call leaves the order claimed and writes no
// event. A U+FFFD that the client sent, as text or as an escape, is stored
// unchanged.
func TestSubmitForReviewRefusesRawInvalidNotes(t *testing.T) {
	h := newImplementerEvidenceHarness(t)
	for _, mcp := range []bool{true, false} {
		transport := map[bool]string{true: "MCP", false: "REST"}[mcp]
		refused := h.implement(t)
		before, err := h.st.ListEvents(h.ctx, refused.task)
		requireOKHTTP(t, err)
		for name, literal := range map[string][]byte{
			"invalid byte":    []byte("\"bad \xff byte\""),
			"truncated rune":  []byte("\"cut \xe2\x82 rune\""),
			"lone high":       []byte(`"high \ud800 alone"`),
			"lone low":        []byte(`"low \udc00 alone"`),
			"reversed pair":   []byte(`"\udc00\ud800"`),
			"high then ascii": []byte(`"\ud83dx"`),
		} {
			code, body := rawNotesCall(t, h, refused, mcp, literal)
			if !strings.Contains(body, "submission_notes_invalid") || (!mcp && (code < 400 || code >= 500)) {
				t.Fatalf("%s %s: status=%d body=%s", transport, name, code, body)
			}
		}
		after, err := h.st.ListEvents(h.ctx, refused.task)
		requireOKHTTP(t, err)
		stored, err := h.st.GetWorkOrder(h.ctx, refused.id)
		requireOKHTTP(t, err)
		if len(after) != len(before) || stored.State != core.WorkOrderClaimed || stored.HeadSHA != "" {
			t.Fatalf("%s refused notes wrote %d events, order %s at %q", transport, len(after)-len(before), stored.State, stored.HeadSHA)
		}

		accepted := h.implement(t)
		want := "kept \ufffd and \ufffd and \U0001F600"
		if code, body := rawNotesCall(t, h, accepted, mcp, []byte(`"kept �`+` and \ufffd and \ud83d\ude00"`)); (!mcp && code != http.StatusOK) || strings.Contains(body, "submission_notes_invalid") || strings.Contains(body, `"isError":true`) {
			t.Fatalf("%s valid notes: status=%d body=%s", transport, code, body)
		}
		if got, present := submittedNotes(t, h, accepted); !present || got != want {
			t.Fatalf("%s valid notes=%q present=%t, want %q", transport, got, present, want)
		}
	}
}

// TestHasUnpairedSurrogateEscape checks the escape scan on its own, with
// escaped backslashes that look like escapes but are not.
func TestHasUnpairedSurrogateEscape(t *testing.T) {
	for literal, want := range map[string]bool{
		`"plain"`:                false,
		`"\ud83d\ude00"`:         false,
		`"\ufffd"`:               false,
		`"\\ud800"`:              false,
		`"\\\ud800"`:             true,
		`"\ud800"`:               true,
		`"\udfff"`:               true,
		`"\ud800\u0041"`:         true,
		`"\ud800\\udc00"`:        true,
		`"\n\t\"\/\u00e9\ud800"`: true,
		`"ok\u00e9"`:             false,
	} {
		if got := hasUnpairedSurrogateEscape([]byte(literal)); got != want {
			t.Fatalf("hasUnpairedSurrogateEscape(%s)=%t, want %t", literal, got, want)
		}
	}
}
