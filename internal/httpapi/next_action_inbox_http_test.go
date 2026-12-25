package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

func TestNextActionInboxBandsPagingAndActs(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	now := time.Now().UTC().Truncate(time.Second)
	parent := core.Task{ID: "z-parent", Workspace: "demo", Repo: "conveyor", Branch: "parent", State: core.TaskAwaiting, GateKind: core.GateKindPlanApproval, CreatedAt: now.Add(time.Hour)}
	child := core.Task{ID: "a-child", Workspace: "demo", Repo: "conveyor", Branch: "child", State: core.TaskAwaiting, GateKind: core.GateKindPlanApproval, CreatedAt: now}
	running := core.Task{ID: "m-running", Workspace: "demo", Repo: "conveyor", Branch: "running", State: core.TaskRunning, CreatedAt: now}
	otherRepo := core.Task{ID: "other-repo", Workspace: "demo", Repo: "other", Branch: "other", State: core.TaskAwaiting, GateKind: core.GateKindPlanApproval, CreatedAt: now}
	for _, task := range []core.Task{parent, child, running, otherRepo} {
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.AddTaskDependency(ctx, store.DependencyAdditionRequest{TaskID: child.ID, DependsOnTaskID: parent.ID, Reason: "parent first", RequestID: "dep-1"}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, core.Job{ID: "stall-job", TaskID: running.ID, Stage: core.StageImplement, State: core.JobRunning}); err != nil {
		t.Fatal(err)
	}
	order := core.WorkOrder{ID: "stall-order", TaskID: running.ID, JobID: "stall-job", Stage: core.StageImplement, State: core.WorkOrderQueued, QueueDeadline: now.Add(time.Hour), RetrySuppressed: true}
	if err := storetest.For(st).CreateWorkOrder(ctx, order); err != nil {
		t.Fatal(err)
	}
	plain := core.Task{ID: "plain-running", Workspace: "demo", Repo: "conveyor", Branch: "plain", State: core.TaskRunning, CreatedAt: now.Add(2 * time.Hour)}
	if err := st.CreateTask(ctx, plain); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendEvent(ctx, core.Event{TaskID: parent.ID, Kind: "task.noted", ActorRole: core.ActorSystem, At: now}); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendEvent(ctx, core.Event{TaskID: child.ID, Kind: "task.noted", ActorRole: core.ActorSystem, At: now.Add(3 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendEvent(ctx, core.Event{TaskID: otherRepo.ID, Kind: "task.noted", ActorRole: core.ActorSystem, At: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	recent := core.Event{TaskID: plain.ID, Kind: "pipeline.bounced", ActorID: "dispatcher", ActorRole: core.ActorSystem, At: now, Payload: core.JSONPayload(map[string]any{"source": "mcp-review"})}
	old := core.Event{TaskID: plain.ID, Kind: "merge.conflict_fix_dispatched", ActorID: "dispatcher", ActorRole: core.ActorSystem, At: now.Add(-25 * time.Hour)}
	// A stopped verification summary asks for a person's decision, and Conveyor's
	// own round before it is one of its acts.
	summary := core.Task{ID: "stopped-summary", Workspace: "demo", Repo: "conveyor", Branch: "summary", State: core.TaskRunning, CreatedAt: now}
	if err := st.CreateTask(ctx, summary); err != nil {
		t.Fatal(err)
	}
	round := core.Event{TaskID: summary.ID, Kind: store.VerificationDeliveryRetryEvent, ActorID: "dispatcher", ActorRole: core.ActorSystem, At: now, Payload: core.JSONPayload(map[string]any{"pr_key": "pr", "generation": 1, "automatic": true})}
	stop := core.Event{TaskID: summary.ID, Kind: store.VerificationDeliveryFailedEvent, ActorID: "dispatcher", ActorRole: core.ActorSystem, At: now.Add(time.Second), Payload: core.JSONPayload(map[string]any{"pr_key": "pr", "generation": 1, "error_class": "forge", "automatic_rounds": 1})}
	for _, event := range []core.Event{recent, old, round, stop} {
		if err := st.AppendEvent(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	requirement, _, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-inbox", Title: "Inbox requirement"}, core.RequirementVersion{
		Content: "# Inbox", Origin: core.RequirementOriginOperator,
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Show the inbox."}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.ProposeRequirementVersion(ctx, core.RequirementVersion{
		RequirementID: requirement.ID, Content: "# Inbox revised", Origin: core.RequirementOriginOperator,
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Show the revised inbox."}},
	}); err != nil {
		t.Fatal(err)
	}
	confirmed, version, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-context", Title: "Context requirement"}, core.RequirementVersion{
		Content: "# Context", Origin: core.RequirementOriginOperator,
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Attach context."}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, confirmed.ID, version.Version); err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ProposeTaskContext(ctx, core.TaskContextProposalInput{TaskID: parent.ID, TargetKind: core.TaskContextProposalRequirement, TargetID: confirmed.ID, Source: core.TaskContextProposalTriage, Justification: "The task implements REQ-1."}); err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.BearerToken, server.Workspace = "token", "demo"
	call := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, path, nil)))
		return response
	}
	invalid := call("/v1/next-actions?workspace_id=demo&band=nope")
	if invalid.Code != http.StatusBadRequest {
		t.Fatalf("invalid band status=%d body=%s", invalid.Code, invalid.Body.String())
	}
	badFilter := call("/v1/next-actions?workspace_id=demo&state=not-a-state")
	if badFilter.Code != http.StatusBadRequest {
		t.Fatalf("invalid filter status=%d body=%s", badFilter.Code, badFilter.Body.String())
	}

	body := call("/v1/next-actions?workspace_id=demo")
	if body.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", body.Code, body.Body.String())
	}
	if body.Header().Get("X-Conveyor-Total") == "" || body.Header().Get("X-Conveyor-Limit") == "" || body.Header().Get("X-Conveyor-Offset") != "0" {
		t.Fatalf("paging headers=%v", body.Header())
	}
	var payload struct {
		Items []struct {
			Band     string `json:"band"`
			Kind     string `json:"kind"`
			Sentence string `json:"sentence"`
			Task     *struct {
				ID string `json:"id"`
			} `json:"task"`
			NextAction *struct {
				Label string `json:"label"`
			} `json:"next_action"`
			Proposal *struct {
				Tier string `json:"tier"`
				ID   string `json:"id"`
			} `json:"proposal"`
		} `json:"items"`
		Acts []struct {
			Kind string `json:"kind"`
		} `json:"acts"`
	}
	if err = json.Unmarshal(body.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(body.Body.String(), `"tier":"task_context"`) {
		t.Fatal("task_context proposal leaked into the inbox")
	}
	if !strings.Contains(body.Body.String(), dismissEarlierVersions) {
		t.Fatalf("missing multi-version sentence: %s", body.Body.String())
	}
	ids := make([]string, 0)
	for _, item := range payload.Items {
		if item.Task != nil {
			ids = append(ids, item.Task.ID)
			if item.NextAction == nil || item.NextAction.Label == "" {
				t.Fatalf("item %s missing compact label", item.Task.ID)
			}
		}
	}
	parentAt, childAt, otherAt := indexOf(ids, parent.ID), indexOf(ids, child.ID), indexOf(ids, otherRepo.ID)
	// The child waits at its own plan gate with no queued order, so it names
	// no edge in blocks; the parent leads on its older last_event_at.
	if parentAt < 0 || childAt < 0 || parentAt > childAt {
		t.Fatalf("last_event_at order=%v", ids)
	}
	if otherAt < 0 || childAt < 0 || otherAt > childAt {
		t.Fatalf("older last_event_at first order=%v", ids)
	}
	stallAt, plainAt := indexOf(ids, running.ID), indexOf(ids, plain.ID)
	if stallAt < 0 || plainAt < 0 || stallAt > plainAt {
		t.Fatalf("deadline-before-nil order=%v", ids)
	}
	summaryBand := ""
	for _, item := range payload.Items {
		if item.Task != nil && item.Task.ID == summary.ID {
			summaryBand = item.Band
		}
	}
	sawRound := false
	for _, act := range payload.Acts {
		sawRound = sawRound || act.Kind == store.VerificationDeliveryRetryEvent
	}
	if summaryBand != "decisions" || !sawRound {
		t.Fatalf("stopped summary band=%q automatic round listed=%t", summaryBand, sawRound)
	}
	var sawOld bool
	for _, act := range payload.Acts {
		if act.Kind == "merge.conflict_fix_dispatched" {
			sawOld = true
		}
	}
	if sawOld || len(payload.Acts) == 0 {
		t.Fatalf("acts=%+v", payload.Acts)
	}

	page := call("/v1/next-actions?workspace_id=demo&limit=1&offset=0")
	if page.Header().Get("X-Conveyor-Limit") != "1" || page.Header().Get("X-Conveyor-Offset") != "0" || page.Header().Get("X-Conveyor-Total") != body.Header().Get("X-Conveyor-Total") {
		t.Fatalf("page headers=%v", page.Header())
	}
	for _, band := range []string{"decisions", "feedback", "blocked", "automatic"} {
		response := call("/v1/next-actions?workspace_id=demo&band=" + band)
		if response.Code != http.StatusOK {
			t.Fatalf("band %s status=%d", band, response.Code)
		}
		var filtered struct {
			Items []struct {
				Band string `json:"band"`
			} `json:"items"`
		}
		if err = json.Unmarshal(response.Body.Bytes(), &filtered); err != nil {
			t.Fatal(err)
		}
		for _, item := range filtered.Items {
			if item.Band != band {
				t.Fatalf("band %s item=%s", band, item.Band)
			}
		}
	}
	filtered := call("/v1/next-actions?workspace_id=demo&repository=other")
	if filtered.Code != http.StatusOK || strings.Contains(filtered.Body.String(), `"id":"`+parent.ID+`"`) || !strings.Contains(filtered.Body.String(), `"id":"`+otherRepo.ID+`"`) {
		t.Fatalf("repository filter body=%s", filtered.Body.String())
	}
}

// GET /v1/next-actions serializes blocks on each task item's compact next
// action and orders an item with dependents ahead of one with an earlier
// deadline, also when the request's filter excludes the dependent
// (feature-operator-next-action NA-5; req-operator-next-action AC-2.1).
func TestNextActionInboxOrdersDependentsFirst(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	now := time.Now().UTC().Truncate(time.Second)
	// Each fixture order lost its lease and has an automatic recovery
	// scheduled, so its statement carries the recovery time as its deadline.
	// A queued order's stored queue deadline is no deadline
	// (component-next-action invariant 14), so these fixtures replace the
	// retired retry-suppressed orders whose queue deadlines ordered the band.
	stalled := func(id, repo string, deadline time.Time) {
		t.Helper()
		if err := st.CreateTask(ctx, core.Task{ID: id, Workspace: "demo", Title: "Task " + id, Repo: repo, Branch: id, State: core.TaskRunning, CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
		if err := st.CreateJob(ctx, core.Job{ID: id + "-job", TaskID: id, Stage: core.StageImplement, State: core.JobPending}); err != nil {
			t.Fatal(err)
		}
		if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: id + "-order", TaskID: id, JobID: id + "-job", Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: now, QueueDeadline: now.Add(24 * time.Hour), LastAttemptID: id + "-attempt", LastAttemptOutcome: core.WorkOrderOutcomeExpired, NextAutomaticRecoveryAt: deadline}); err != nil {
			t.Fatal(err)
		}
	}
	stalled("z-blocker", "conveyor", now.Add(2*time.Hour))
	stalled("a-earlier", "conveyor", now.Add(time.Hour))
	if err := st.CreateTask(ctx, core.Task{ID: "m-dependent", Workspace: "demo", Title: "Dependent", Repo: "other", Branch: "dependent", State: core.TaskRunning, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, core.Job{ID: "m-dependent-job", TaskID: "m-dependent", Stage: core.StageImplement, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: "m-dependent-order", TaskID: "m-dependent", JobID: "m-dependent-job", Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: now, QueueDeadline: now.Add(3 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddTaskDependency(ctx, store.DependencyAdditionRequest{TaskID: "m-dependent", DependsOnTaskID: "z-blocker", Reason: "blocker first", RequestID: "inbox-dependents"}); err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.BearerToken, server.Workspace = "token", "demo"
	type item struct {
		Band string `json:"band"`
		Task *struct {
			ID string `json:"id"`
		} `json:"task"`
		NextAction *struct {
			Deadline *time.Time              `json:"deadline"`
			Blocks   []nextaction.BlockerRef `json:"blocks"`
		} `json:"next_action"`
	}
	read := func(path string) ([]item, string) {
		t.Helper()
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, path, nil)))
		if response.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", path, response.Code, response.Body.String())
		}
		var payload struct {
			Items []item `json:"items"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		return payload.Items, response.Body.String()
	}
	want := []nextaction.BlockerRef{{TaskID: "m-dependent", Title: "Dependent", State: string(core.TaskRunning)}}
	for _, path := range []string{"/v1/next-actions?workspace_id=demo&band=automatic", "/v1/next-actions?workspace_id=demo&band=automatic&repository=conveyor"} {
		items, body := read(path)
		var order []string
		byID := map[string]item{}
		for _, it := range items {
			if it.Task != nil {
				order = append(order, it.Task.ID)
				byID[it.Task.ID] = it
			}
		}
		blocker, earlier := byID["z-blocker"], byID["a-earlier"]
		if blocker.NextAction == nil || earlier.NextAction == nil || earlier.NextAction.Deadline == nil || blocker.NextAction.Deadline == nil || !earlier.NextAction.Deadline.Before(*blocker.NextAction.Deadline) {
			t.Fatalf("%s fixture deadlines: %s", path, body)
		}
		if indexOf(order, "z-blocker") < 0 || indexOf(order, "z-blocker") > indexOf(order, "a-earlier") {
			t.Fatalf("%s order=%v, want the blocker before the earlier deadline", path, order)
		}
		if !reflect.DeepEqual(blocker.NextAction.Blocks, want) {
			t.Fatalf("%s blocker blocks=%+v, want %+v", path, blocker.NextAction.Blocks, want)
		}
		if earlier.NextAction.Blocks == nil || len(earlier.NextAction.Blocks) != 0 || !strings.Contains(body, `"blocks":[]`) {
			t.Fatalf("%s earlier blocks=%#v body=%s", path, earlier.NextAction.Blocks, body)
		}
	}
}

func indexOf(ids []string, want string) int {
	for i, id := range ids {
		if id == want {
			return i
		}
	}
	return -1
}

// GET /v1/next-actions states each pending requirement, System Design, and
// decision proposal with its read-time age and the NA-4 inbox copy
// (feature-operator-next-action NA-5; req-operator-next-action AC-2.6).
func TestNextActionInboxDocumentProposalsCarryAgeAndCopy(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	if _, _, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-age", Title: "Age requirement"}, core.RequirementVersion{
		Content: "# Age", Origin: core.RequirementOriginOperator,
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "State the age."}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-age", Title: "Age design", Category: "Architecture"}, core.SystemDesignVersion{
		Content: "# Age design\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/httpapi/**\n```", Origin: core.SystemDesignOriginOperator,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ProposeDecision(ctx, core.Decision{Statement: "Age decision", Context: "Inbox", AlternativesRejected: "None", Origin: core.DecisionOriginOperator}); err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.BearerToken, server.Workspace = "token", "demo"
	before := time.Now().UTC()
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/next-actions?workspace_id=demo", nil)))
	elapsed := int64(time.Since(before)/time.Second) + 1
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var payload struct {
		Items []struct {
			Kind      string `json:"kind"`
			Label     string `json:"label"`
			Question  string `json:"question"`
			IfIgnored string `json:"if_ignored"`
			Proposal  *struct {
				Tier       string    `json:"tier"`
				ProposedAt time.Time `json:"proposed_at"`
				AgeSeconds *int64    `json:"age_seconds"`
			} `json:"proposal"`
		} `json:"items"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	labels := map[string]string{"requirement": "Requirement proposal", "system_design": "System Design proposal", "decision": "Decision proposal"}
	seen := map[string]bool{}
	for _, item := range payload.Items {
		if item.Kind != "document_proposal" || item.Proposal == nil {
			continue
		}
		tier := item.Proposal.Tier
		seen[tier] = true
		if item.Proposal.ProposedAt.IsZero() || item.Proposal.AgeSeconds == nil || *item.Proposal.AgeSeconds < 0 || *item.Proposal.AgeSeconds > elapsed+int64(time.Since(item.Proposal.ProposedAt)/time.Second) {
			t.Fatalf("%s age=%v proposed_at=%v", tier, item.Proposal.AgeSeconds, item.Proposal.ProposedAt)
		}
		if item.Label != labels[tier] || item.Question == "" || item.IfIgnored != "The proposal stays pending." {
			t.Fatalf("%s copy=%q %q %q", tier, item.Label, item.Question, item.IfIgnored)
		}
	}
	if len(seen) != 3 {
		t.Fatalf("tiers=%v body=%s", seen, response.Body.String())
	}
}

// A task item's pull_request is the recorded pull request from its latest
// pull_request.opened, never the task's GitHub issue mirror, even when the
// issue number differs; a task with only an issue carries none
// (feature-operator-next-action NA-5; task 261021-cd3bf8).
func TestNextActionInboxPullRequestIsTheRecordedPullRequest(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	now := time.Now().UTC().Truncate(time.Second)
	merge := core.Task{ID: "merge-task", Workspace: "demo", Repo: "conveyor", Branch: "merge", State: core.TaskAwaiting, GateKind: core.GateKindMergeApproval, CreatedAt: now}
	issueOnly := core.Task{ID: "issue-only", Workspace: "demo", Repo: "conveyor", Branch: "issue", State: core.TaskAwaiting, GateKind: core.GateKindPlanApproval, CreatedAt: now}
	for _, task := range []core.Task{merge, issueOnly} {
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		if err := st.QueueGitHubLifecycle(ctx, core.GitHubLifecycle{TaskID: task.ID, Repository: "acme/runtime", IssueNumber: 1671, IssueURL: "https://github.com/acme/runtime/issues/1671"}); err != nil {
			t.Fatal(err)
		}
	}
	for i, number := range []int{1700, 1709} {
		if err := st.AppendEvent(ctx, core.Event{TaskID: merge.ID, Kind: "pull_request.opened", ActorRole: core.ActorSystem, At: now.Add(time.Duration(i) * time.Minute), Payload: core.JSONPayload(map[string]any{
			"url": "https://github.com/acme/runtime/pull/" + strconv.Itoa(number), "number": number, "repository": "acme/runtime", "head_sha": "abc",
		})}); err != nil {
			t.Fatal(err)
		}
	}
	server := NewServer(st)
	server.BearerToken, server.Workspace = "token", "demo"
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/next-actions?workspace_id=demo&band=decisions", nil)))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var payload struct {
		Items []struct {
			Task *struct {
				ID string `json:"id"`
			} `json:"task"`
			PullRequest json.RawMessage `json:"pull_request"`
		} `json:"items"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, item := range payload.Items {
		if item.Task != nil {
			got[item.Task.ID] = string(item.PullRequest)
		}
	}
	if want := `{"url":"https://github.com/acme/runtime/pull/1709","number":1709,"repository":"acme/runtime"}`; got[merge.ID] != want {
		t.Fatalf("merge pull_request = %s, want %s", got[merge.ID], want)
	}
	if pr, listed := got[issueOnly.ID]; !listed || pr != "" {
		t.Fatalf("issue-only pull_request = %q (listed %v), want none", pr, listed)
	}
}

// The Inbox items of feedback reports (component-feedback-reports v5
// invariants 19, 21; component-next-action invariants 21, 22, 24;
// feature-production-feedback-listening FR-5). The memo clock is the
// harness clock, so a memo entry ends only when a notice drops it or the
// test moves the clock past readMemoLifetime.

type feedbackInboxRead struct {
	items []map[string]json.RawMessage
	total string
	etag  string
}

func (h *reportRoutesHarness) inbox(query string) feedbackInboxRead {
	h.t.Helper()
	response := h.want(http.StatusOK, http.MethodGet, "/v1/next-actions"+query, "")
	var body struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		h.t.Fatalf("decode inbox %s: %v", response.Body, err)
	}
	return feedbackInboxRead{items: body.Items, total: response.Header().Get("X-Conveyor-Total"), etag: response.Header().Get("ETag")}
}

// reportIDs lists the report IDs of the read's feedback_report items in
// order, and checks each item's shape.
func (r feedbackInboxRead) reportIDs(t *testing.T) []string {
	t.Helper()
	ids := []string{}
	for _, item := range r.items {
		var kind, band string
		_ = json.Unmarshal(item["kind"], &kind)
		_ = json.Unmarshal(item["band"], &band)
		if kind != feedbackReportInboxKind {
			continue
		}
		var report servedFeedbackReport
		if err := json.Unmarshal(item["report"], &report); err != nil {
			t.Fatalf("decode report of %v: %v", item, err)
		}
		if band != "feedback" || !report.InInbox || report.State != store.FeedbackReportOpen || item["task"] != nil || item["proposal"] != nil {
			t.Fatalf("report item band=%s in_inbox=%v state=%s task=%s proposal=%s", band, report.InInbox, report.State, item["task"], item["proposal"])
		}
		ids = append(ids, report.ID)
	}
	return ids
}

// count is the number of the read's items in one band.
func (r feedbackInboxRead) count(band string) int {
	count := 0
	for _, item := range r.items {
		var got string
		_ = json.Unmarshal(item["band"], &got)
		if got == band {
			count++
		}
	}
	return count
}

// attention reads the attention summary of GET /v1/pending-proposals.
func (h *reportRoutesHarness) attention() attentionSummary {
	h.t.Helper()
	response := h.want(http.StatusOK, http.MethodGet, "/v1/pending-proposals", "")
	var body pendingProposalsResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		h.t.Fatalf("decode pending proposals %s: %v", response.Body, err)
	}
	return body.Attention
}

// servedInInbox reads in_inbox of every open and closed report from the
// list route, by ID.
func (h *reportRoutesHarness) servedInInbox() map[string]bool {
	h.t.Helper()
	out := map[string]bool{}
	for _, state := range []string{"open", "closed"} {
		response := h.want(http.StatusOK, http.MethodGet, "/v1/feedback-reports?limit=200&state="+state, "")
		var reports []servedFeedbackReport
		if err := json.Unmarshal(response.Body.Bytes(), &reports); err != nil {
			h.t.Fatal(err)
		}
		for _, report := range reports {
			out[report.ID] = report.InInbox
		}
	}
	return out
}

// requireFeedbackInbox checks that the Inbox lists exactly want, in order,
// that the attention count is the sum of the Inbox's decisions and feedback
// bands, and that every served report's in_inbox agrees with the Inbox.
func (h *reportRoutesHarness) requireFeedbackInbox(want []string) feedbackInboxRead {
	h.t.Helper()
	read := h.inbox("")
	if got := read.reportIDs(h.t); !slices.Equal(got, want) {
		h.t.Fatalf("inbox reports = %v, want %v", got, want)
	}
	attention := h.attention()
	decisions, feedback := read.count("decisions"), read.count("feedback")
	if feedback != len(want) || attention.OperatorDecisions != decisions+feedback || attention.Total != attention.OperatorDecisions {
		h.t.Fatalf("attention = %+v, inbox decisions = %d and feedback = %d", attention, decisions, feedback)
	}
	if attention.TaskCount+attention.PendingProposalCount != decisions {
		h.t.Fatalf("attention = %+v, want its tasks and proposals to sum to %d decisions", attention, decisions)
	}
	listed := map[string]bool{}
	for _, id := range want {
		listed[id] = true
	}
	for id, inInbox := range h.servedInInbox() {
		if inInbox != listed[id] {
			h.t.Fatalf("report %s: served in_inbox=%v, listed in the Inbox=%v", id, inInbox, listed[id])
		}
	}
	return read
}

func TestFeedbackInboxMembershipAndCountAgree(t *testing.T) {
	h := newReportRoutesHarness(t)
	h.server.UseReadMemoClock(h.clock)
	h.requireFeedbackInbox([]string{})
	tasksBefore := h.want(http.StatusOK, http.MethodGet, "/v1/attention/tasks", "").Body.String()

	never := h.storeReport("never", nil)
	confirmed := h.storeReport("confirmed", nil)
	added := h.storeReport("added", nil)
	removed := h.storeReport("removed", nil)
	closedReport := h.storeReport("closed", nil)
	fixed := h.storeReport("fixed", nil)
	unchanged := h.storeReport("unchanged", nil)
	userReopened := h.storeReport("user-reopened", nil)
	reportReopened := h.storeReport("report-reopened", nil)
	// The end of linking, with possible links, before any read asks the
	// linking job.
	cause := h.mergedTask("")
	h.endLinking(confirmed, []store.FeedbackReportLinkCandidate{{TaskID: cause.ID, Evidence: []store.FeedbackReportEvidence{{Kind: store.FeedbackEvidenceLine, File: "a.go", Line: 1, Commit: readsCommit("ab")}}}}, nil)
	h.endLinking(removed, []store.FeedbackReportLinkCandidate{{TaskID: cause.ID, Evidence: []store.FeedbackReportEvidence{{Kind: store.FeedbackEvidenceLine, File: "b.go", Line: 2, Commit: readsCommit("cd")}}}}, nil)
	staging := h.create(`{"name":"Staging"}`)
	stagingKey := h.issue(staging.ID)
	h.advance(time.Second)
	if err := ingestErr(h.st.RecordFeedbackReports(h.ctx, store.FeedbackReportBatch{EnvironmentID: staging.ID, KeyID: stagingKey.ID, ArrivedAt: h.clock(), Entries: []store.FeedbackReportEntry{{Kind: store.FeedbackReportAlert, Key: "staging", Summary: "Staging queue is deep"}}})); err != nil {
		t.Fatal(err)
	}
	stagingReports, err := h.st.ListEnvironmentFeedbackReports(h.ctx, staging.ID)
	if err != nil || len(stagingReports) != 1 {
		t.Fatalf("staging reports = %v, %v", stagingReports, err)
	}
	// A report of another workspace is never an Inbox item here.
	foreignEnvironment, err := h.st.CreateEnvironment(h.betaCtx, store.EnvironmentInput{Name: "Beta"})
	if err != nil {
		t.Fatal(err)
	}
	foreignKey, err := h.st.IssueEnvironmentKey(h.betaCtx, foreignEnvironment.ID, "watcher")
	if err != nil {
		t.Fatal(err)
	}
	if err := ingestErr(h.st.RecordFeedbackReports(h.betaCtx, store.FeedbackReportBatch{EnvironmentID: foreignEnvironment.ID, KeyID: foreignKey.ID, ArrivedAt: h.clock(), Entries: []store.FeedbackReportEntry{{Kind: store.FeedbackReportError, Key: "foreign", Summary: "Foreign"}}})); err != nil {
		t.Fatal(err)
	}
	all := []string{never.ID, confirmed.ID, added.ID, removed.ID, closedReport.ID, fixed.ID, unchanged.ID, userReopened.ID, reportReopened.ID, stagingReports[0].ID}
	// Every new report is in the Inbox, oldest entry first.
	h.requireFeedbackInbox(all)

	// The end of linking is not a person's act: both stay in the Inbox.
	h.requireFeedbackInbox(all)

	// Each act of a person takes its report out of the Inbox, through the
	// routes, so the act's notice drops the memo.
	h.want(http.StatusOK, http.MethodPost, "/v1/feedback-reports/"+confirmed.ID+"/links", `{"task_id":"`+cause.ID+`"}`)
	h.want(http.StatusOK, http.MethodPost, "/v1/feedback-reports/"+added.ID+"/links", `{"crate_id":"`+h.crate("Checkout").ID+`"}`)
	links, err := h.st.ListFeedbackReportLinks(h.ctx, removed.ID)
	if err != nil || len(links) != 1 {
		t.Fatalf("links = %v, %v", links, err)
	}
	h.want(http.StatusOK, http.MethodDelete, "/v1/feedback-reports/"+removed.ID+"/links/"+links[0].ID, "")
	h.want(http.StatusOK, http.MethodPost, "/v1/feedback-reports/"+closedReport.ID+"/close", `{"reason":"Fixed by the last deploy."}`)
	h.want(http.StatusOK, http.MethodPut, "/v1/feedback-reports/"+fixed.ID+"/fix-task", `{"task_id":"`+h.openTask().ID+`"}`)
	// An act that changes nothing records nothing and leaves the report in
	// the Inbox.
	h.want(http.StatusOK, http.MethodPost, "/v1/feedback-reports/"+unchanged.ID+"/reopen", "")
	// Closed and reopened by a person: open, and out of the Inbox.
	h.want(http.StatusOK, http.MethodPost, "/v1/feedback-reports/"+userReopened.ID+"/close", `{"reason":"Not a bug."}`)
	h.want(http.StatusOK, http.MethodPost, "/v1/feedback-reports/"+userReopened.ID+"/reopen", "")
	h.want(http.StatusOK, http.MethodPost, "/v1/feedback-reports/"+reportReopened.ID+"/close", `{"reason":"Gone."}`)
	h.requireFeedbackInbox([]string{never.ID, unchanged.ID, stagingReports[0].ID})

	// A later entry after the close reopens the report: it is back once, at
	// the time of the reopening, so it is now the newest entry.
	again := h.storeReport("report-reopened", nil)
	if again.ReopenedAt == nil || again.State != store.FeedbackReportOpen || !again.InInbox {
		t.Fatalf("reopened by a report = %+v", again)
	}
	read := h.requireFeedbackInbox([]string{never.ID, unchanged.ID, stagingReports[0].ID, reportReopened.ID})
	for _, item := range read.items {
		var report struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(item["report"], &report)
		var at time.Time
		_ = json.Unmarshal(item["last_event_at"], &at)
		switch report.ID {
		case reportReopened.ID:
			if !at.Equal(again.ReopenedAt.UTC()) {
				t.Fatalf("reopened report entered at %s, want its reopening %s", at, again.ReopenedAt)
			}
		case never.ID:
			if !at.Equal(never.CreatedAt.UTC()) {
				t.Fatalf("new report entered at %s, want its creation %s", at, never.CreatedAt)
			}
		}
	}
	// A later entry that only updates an open report changes neither the
	// membership nor the entry time.
	h.storeReport("never", nil)
	h.requireFeedbackInbox([]string{never.ID, unchanged.ID, stagingReports[0].ID, reportReopened.ID})

	// Reports change no task's attention (req-production-feedback AC-11.1).
	if tasksAfter := h.want(http.StatusOK, http.MethodGet, "/v1/attention/tasks", "").Body.String(); tasksAfter != tasksBefore {
		t.Fatalf("attention tasks changed: %s then %s", tasksBefore, tasksAfter)
	}
	if attention := h.attention(); attention.TaskCount != 0 || attention.PendingProposalCount != 0 || attention.OperatorDecisions != 4 {
		t.Fatalf("attention = %+v, want 4 reports and no task or proposal", attention)
	}
}

// Reports keep the Inbox order inside the feedback band: entry time ascending
// with the sort key breaking a tie. A read of another band lists none, and a
// task filter keeps them, because a report belongs to no task.
func TestFeedbackInboxOrderPagingAndFilters(t *testing.T) {
	h := newReportRoutesHarness(t)
	h.server.UseReadMemoClock(h.clock)
	ids := []string{}
	for i := range 5 {
		ids = append(ids, h.storeReport(fmt.Sprintf("paged-%d", i), nil).ID)
	}
	h.requireFeedbackInbox(ids)
	// Pages of two: every report once, in order, with the same total.
	seen := []string{}
	for offset := 0; offset < 6; offset += 2 {
		read := h.inbox(fmt.Sprintf("?limit=2&offset=%d", offset))
		if read.total != "5" {
			t.Fatalf("page at %d total=%s, want 5", offset, read.total)
		}
		seen = append(seen, read.reportIDs(t)...)
	}
	if !slices.Equal(seen, ids) {
		t.Fatalf("paged reports = %v, want %v", seen, ids)
	}
	if got := h.inbox("?band=feedback").reportIDs(t); !slices.Equal(got, ids) {
		t.Fatalf("feedback band = %v", got)
	}
	for _, band := range []string{"decisions", "blocked", "automatic"} {
		if got := h.inbox("?band=" + band).reportIDs(t); len(got) != 0 {
			t.Fatalf("%s band lists reports %v", band, got)
		}
	}
	// A task filter does not remove a report.
	if got := h.inbox("?repo=elsewhere").reportIDs(t); !slices.Equal(got, ids) {
		t.Fatalf("task-filtered inbox = %v, want %v", got, ids)
	}

	// Two reports stored by one request enter at one time. A page boundary
	// between them still lists each once, in sort-key order.
	h.advance(time.Second)
	if err := ingestErr(h.st.RecordFeedbackReports(h.ctx, store.FeedbackReportBatch{EnvironmentID: h.environment.ID, KeyID: h.key.ID, ArrivedAt: h.clock(), Entries: []store.FeedbackReportEntry{
		{Kind: store.FeedbackReportError, Key: "tie-b", Summary: "Tie B"},
		{Kind: store.FeedbackReportError, Key: "tie-a", Summary: "Tie A"},
	}})); err != nil {
		t.Fatal(err)
	}
	tieA, tieB := h.reportByKey("tie-a"), h.reportByKey("tie-b")
	if !tieA.CreatedAt.Equal(tieB.CreatedAt) {
		t.Fatalf("one request stored two entry times %s and %s", tieA.CreatedAt, tieB.CreatedAt)
	}
	tied := []string{tieA.ID, tieB.ID}
	slices.Sort(tied)
	want := append(slices.Clone(ids), tied...)
	h.requireFeedbackInbox(want)
	seen = []string{}
	for offset := 0; offset < 7; offset += 3 {
		read := h.inbox(fmt.Sprintf("?limit=3&offset=%d", offset))
		if read.total != "7" {
			t.Fatalf("page at %d total=%s, want 7", offset, read.total)
		}
		seen = append(seen, read.reportIDs(t)...)
	}
	if !slices.Equal(seen, want) {
		t.Fatalf("paged reports across a tie = %v, want %v", seen, want)
	}

	// Items sort by band first, so the oldest report follows the newest
	// decision. A tie at one entry time inside a band orders by the sort
	// keys, the same way on every sort.
	at := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	task := inboxItem{Band: "decisions", LastEventAt: at, SortID: "261128-aaaaaa"}
	proposal := inboxItem{Kind: "document_proposal", Band: "decisions", LastEventAt: at, SortID: "component-x"}
	first := inboxItem{Kind: feedbackReportInboxKind, Band: "feedback", LastEventAt: at, SortID: inboxFeedbackReportSortPrefix + "rpt-261128-000001"}
	second := inboxItem{Kind: feedbackReportInboxKind, Band: "feedback", LastEventAt: at, SortID: inboxFeedbackReportSortPrefix + "rpt-261128-000002"}
	earlier := inboxItem{Kind: feedbackReportInboxKind, Band: "feedback", LastEventAt: at.Add(-time.Nanosecond), SortID: inboxFeedbackReportSortPrefix + "rpt-261128-ffffff"}
	deadline := at.Add(time.Hour)
	due := inboxItem{Band: "decisions", LastEventAt: at.Add(time.Hour), Deadline: &deadline, SortID: "261128-zzzzzz"}
	blocked := inboxItem{Band: "blocked", LastEventAt: at.Add(-time.Hour), SortID: "261128-bbbbbb"}
	automatic := inboxItem{Band: "automatic", LastEventAt: at.Add(-2 * time.Hour), SortID: "261128-cccccc"}
	sorted := []string{due.SortID, task.SortID, proposal.SortID, earlier.SortID, first.SortID, second.SortID, blocked.SortID, automatic.SortID}
	for _, order := range [][]inboxItem{{automatic, second, first, blocked, proposal, task, earlier, due}, {first, task, due, automatic, second, earlier, blocked, proposal}} {
		sortInbox(order)
		got := make([]string, len(order))
		for i, item := range order {
			got[i] = item.SortID
		}
		if !slices.Equal(got, sorted) {
			t.Fatalf("sorted = %v, want %v", got, sorted)
		}
	}
}

// The MCP inbox returns the report item as the route does.
func TestFeedbackInboxMCPItemIsTheRouteItem(t *testing.T) {
	h := newReportRoutesHarness(t)
	report := h.storeReport("mcp", nil)
	h.endLinking(report, nil, nil)
	route := h.inbox("")
	page := readAs(t, h.handler, h.manager(), "list_operator_inbox", map[string]any{"workspace_id": "alpha"})
	if len(page.Items) != 1 || len(route.items) != 1 {
		t.Fatalf("mcp items=%d route items=%d", len(page.Items), len(route.items))
	}
	mcp := decodeFields(t, page.Items[0])
	var fromMCP, fromRoute servedFeedbackReport
	if err := json.Unmarshal(mcp["report"], &fromMCP); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(route.items[0]["report"], &fromRoute); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(fromMCP, fromRoute) || fromMCP.ID != report.ID || string(mcp["kind"]) != `"feedback_report"` || string(mcp["last_event_at"]) != string(route.items[0]["last_event_at"]) {
		t.Fatalf("mcp item %s, route item %s", page.Items[0], route.items[0]["report"])
	}
}

// feedbackInboxStepStore runs a hook once at one step of the Inbox read.
type feedbackInboxStepStore struct {
	store.Backend
	beforeProposals, beforeActs func()
}

func (s *feedbackInboxStepStore) ListPendingProposals(ctx context.Context) ([]core.PendingProposal, error) {
	if hook := s.beforeProposals; hook != nil {
		s.beforeProposals = nil
		hook()
	}
	return s.Backend.ListPendingProposals(ctx)
}

func (s *feedbackInboxStepStore) ListFactoryActs(ctx context.Context, since time.Time, limit int) ([]nextaction.Act, error) {
	if hook := s.beforeActs; hook != nil {
		s.beforeActs = nil
		hook()
	}
	return s.Backend.ListFactoryActs(ctx, since, limit)
}

// An act, a close, or a reopening between two steps of the Inbox read
// changes the state the read started from, so its answer is sent once with
// no tag and is not kept; the next read builds again. Every answer's items,
// total, and page come from one built list, so they agree
// (component-next-action invariant 58).
func TestFeedbackInboxChangeBetweenReadStepsIsNotKept(t *testing.T) {
	for _, step := range []string{"before the report read", "after the report read"} {
		t.Run(step, func(t *testing.T) {
			h := newReportRoutesHarness(t)
			h.server.UseReadMemoClock(h.clock)
			h.server.Changes = nil
			first := h.storeReport("first", nil)
			second := h.storeReport("second", nil)
			h.endLinking(first, nil, nil)
			h.endLinking(second, nil, nil)
			steps := &feedbackInboxStepStore{Backend: h.st}
			h.server.Store = steps
			closeFirst := func() {
				h.storeAct(store.FeedbackReportAct{Kind: store.FeedbackReportActClose, ReportID: first.ID, Reason: "Done."})
			}
			if step == "before the report read" {
				steps.beforeProposals = closeFirst
			} else {
				steps.beforeActs = closeFirst
			}
			changed := h.inbox("?limit=1")
			if changed.etag != "" {
				t.Fatalf("an answer read across a change carries tag %q", changed.etag)
			}
			ids := changed.reportIDs(t)
			want := map[string][]string{"before the report read": {second.ID}, "after the report read": {first.ID}}[step]
			if !slices.Equal(ids, want) {
				t.Fatalf("changed read = %v, want %v", ids, want)
			}
			wantTotal := map[string]string{"before the report read": "1", "after the report read": "2"}[step]
			if changed.total != wantTotal {
				t.Fatalf("changed read total=%s, want %s from the same list", changed.total, wantTotal)
			}
			// Nothing was kept: the next read builds from the state after
			// the close and is tagged.
			next := h.inbox("?limit=1")
			if next.etag == "" || !slices.Equal(next.reportIDs(t), []string{second.ID}) || next.total != "1" {
				t.Fatalf("next read etag=%q items=%v total=%s", next.etag, next.reportIDs(t), next.total)
			}
		})
	}
}

// inboxWithoutReports drops the feedback_report items from an Inbox body.
// A report's Inbox item is its one call on attention, so a check that a
// report changes no delivery read compares the Inbox without it
// (component-feedback-reports invariant 1).
func inboxWithoutReports(t *testing.T, body string) string {
	t.Helper()
	var page map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &page); err != nil {
		t.Fatalf("decode inbox %s: %v", body, err)
	}
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(page["items"], &items); err != nil {
		t.Fatalf("decode inbox items %s: %v", page["items"], err)
	}
	kept := make([]map[string]json.RawMessage, 0, len(items))
	for _, item := range items {
		if string(item["kind"]) != `"`+feedbackReportInboxKind+`"` {
			kept = append(kept, item)
		}
	}
	encoded, err := json.Marshal(kept)
	if err != nil {
		t.Fatal(err)
	}
	page["items"] = encoded
	out, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// More than 1,000 open reports that people already acted on, across six
// environments each under the open-report limit, no longer fail the Inbox:
// REST and MCP list the task and proposal decisions, the count holds them,
// and a valid new report is listed and counted once (review finding 1;
// req-production-feedback AC-6.5; req-operator-next-action AC-2.7, AC-2.12).
func TestFeedbackInboxAboveOneThousandOpenReportsActedOn(t *testing.T) {
	h := newReportRoutesHarness(t)
	h.server.UseReadMemoClock(h.clock)
	crate := h.crate("Acted on")
	const environments, perEnvironment = 6, 170
	for e := range environments {
		environment := h.create(fmt.Sprintf(`{"name":"Region %d"}`, e))
		key := h.issue(environment.ID)
		for batch := 0; batch*store.MaxFeedbackReportEntries < perEnvironment; batch++ {
			entries := []store.FeedbackReportEntry{}
			for i := batch * store.MaxFeedbackReportEntries; i < min((batch+1)*store.MaxFeedbackReportEntries, perEnvironment); i++ {
				entries = append(entries, store.FeedbackReportEntry{Kind: store.FeedbackReportError, Key: fmt.Sprintf("region-%d-%03d", e, i), Summary: "Acted on"})
			}
			h.advance(time.Second)
			if err := ingestErr(h.st.RecordFeedbackReports(h.ctx, store.FeedbackReportBatch{EnvironmentID: environment.ID, KeyID: key.ID, ArrivedAt: h.clock(), Entries: entries})); err != nil {
				t.Fatal(err)
			}
		}
		reports, err := h.st.ListEnvironmentFeedbackReports(h.ctx, environment.ID)
		if err != nil || len(reports) != perEnvironment {
			t.Fatalf("environment %d holds %d reports, %v", e, len(reports), err)
		}
		for _, report := range reports {
			// Linking a crate is a person's act that keeps the report open.
			h.storeAct(store.FeedbackReportAct{Kind: store.FeedbackReportActLink, ReportID: report.ID, CrateID: crate.ID})
		}
	}
	open, err := h.st.ListFeedbackReports(h.ctx, store.FeedbackReportQuery{State: store.FeedbackReportOpen, Limit: 1, RefuseAbove: store.MaxFeedbackReportQueryLimit})
	if err != nil || open.Total != environments*perEnvironment || open.Total <= store.MaxFeedbackReportQueryLimit {
		t.Fatalf("open reports = %d, %v; the case needs more than %d", open.Total, err, store.MaxFeedbackReportQueryLimit)
	}
	// One task decision and one document proposal.
	if err := h.st.CreateTask(h.ctx, core.Task{ID: "261128-decide", Workspace: "alpha", Repo: "app", Branch: "decide", Title: "Approve the plan", State: core.TaskAwaiting, GateKind: core.GateKindPlanApproval, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	_, err = h.st.ProposeDecision(h.userCtx, core.Decision{Statement: "Keep the Inbox whole.", Context: "Test.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	kinds := func(read feedbackInboxRead) (tasks, proposals int) {
		for _, item := range read.items {
			switch {
			case item["task"] != nil:
				var band string
				_ = json.Unmarshal(item["band"], &band)
				if band == "decisions" {
					tasks++
				}
			case item["proposal"] != nil:
				proposals++
			}
		}
		return tasks, proposals
	}
	read := h.requireFeedbackInbox([]string{})
	if tasks, proposals := kinds(read); tasks != 1 || proposals != 1 {
		t.Fatalf("inbox lists %d task and %d proposal decisions, want 1 and 1", tasks, proposals)
	}
	if attention := h.attention(); attention.OperatorDecisions != 2 || attention.TaskCount != 1 || attention.PendingProposalCount != 1 {
		t.Fatalf("attention = %+v, want 2 decisions", attention)
	}
	page := readAs(t, h.handler, h.manager(), "list_operator_inbox", map[string]any{"workspace_id": "alpha"})
	if len(page.Items) != 2 {
		t.Fatalf("MCP inbox lists %d items, want the task and the proposal", len(page.Items))
	}
	// A valid new report is listed and counted once.
	fresh := h.storeReport("fresh", nil)
	read = h.requireFeedbackInbox([]string{fresh.ID})
	if tasks, proposals := kinds(read); tasks != 1 || proposals != 1 {
		t.Fatalf("after a new report the inbox lists %d task and %d proposal decisions", tasks, proposals)
	}
	if attention := h.attention(); attention.OperatorDecisions != 3 {
		t.Fatalf("attention after a new report = %+v, want 3", attention)
	}
	page = readAs(t, h.handler, h.manager(), "list_operator_inbox", map[string]any{"workspace_id": "alpha"})
	if len(page.Items) != 3 {
		t.Fatalf("MCP inbox lists %d items after a new report, want 3", len(page.Items))
	}
}

// storeInboxReports stores perEnvironment new reports in each of
// environments new environments, under the open-report limit of each, with
// a summary of the given length.
func (h *reportRoutesHarness) storeInboxReports(environments, perEnvironment, summaryLength int) {
	h.t.Helper()
	for e := range environments {
		environment := h.create(fmt.Sprintf(`{"name":"Inbox region %d"}`, e))
		key := h.issue(environment.ID)
		for batch := 0; batch*store.MaxFeedbackReportEntries < perEnvironment; batch++ {
			entries := []store.FeedbackReportEntry{}
			for i := batch * store.MaxFeedbackReportEntries; i < min((batch+1)*store.MaxFeedbackReportEntries, perEnvironment); i++ {
				entries = append(entries, store.FeedbackReportEntry{Kind: store.FeedbackReportError, Key: fmt.Sprintf("inbox-%d-%03d", e, i), Summary: strings.Repeat("s", summaryLength)})
			}
			h.advance(time.Second)
			if err := ingestErr(h.st.RecordFeedbackReports(h.ctx, store.FeedbackReportBatch{EnvironmentID: environment.ID, KeyID: key.ID, ArrivedAt: h.clock(), Entries: entries})); err != nil {
				h.t.Fatal(err)
			}
		}
	}
}

// The limits of the reads at their largest valid state: more than 1,000
// reports in the Inbox, across six environments under the open-report
// limit. REST lists every one through its pages with one total, and the
// count equals the membership. The MCP read framework's limits of 1,000
// items and 1 MiB for one read are the framework's own: above them
// list_operator_inbox answers its in-band refusal and asks for a narrower
// read, and a band other than feedback still answers.
func TestFeedbackInboxLimitsAboveOneThousandReportsInTheInbox(t *testing.T) {
	h := newReportRoutesHarness(t)
	h.server.UseReadMemoClock(h.clock)
	const environments, perEnvironment = 6, 168
	h.storeInboxReports(environments, perEnvironment, 20)
	total := environments * perEnvironment
	if err := h.st.CreateTask(h.ctx, core.Task{ID: "261128-decide", Workspace: "alpha", Repo: "app", Branch: "decide", Title: "Approve the plan", State: core.TaskAwaiting, GateKind: core.GateKindPlanApproval, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if attention := h.attention(); attention.OperatorDecisions != total+1 {
		t.Fatalf("attention = %+v, want %d", attention, total+1)
	}
	// REST pages through every decision: 200 at a time, one total, each
	// report once, and the task decision listed.
	seen := map[string]bool{}
	task := false
	for offset := 0; offset < total+1; offset += 200 {
		read := h.inbox(fmt.Sprintf("?limit=200&offset=%d", offset))
		if read.total != strconv.Itoa(total+1) {
			t.Fatalf("page at %d total=%s, want %d", offset, read.total, total+1)
		}
		for _, id := range read.reportIDs(t) {
			if seen[id] {
				t.Fatalf("report %s listed twice", id)
			}
			seen[id] = true
		}
		for _, item := range read.items {
			if item["task"] != nil {
				task = true
			}
		}
	}
	if len(seen) != total || !task {
		t.Fatalf("REST listed %d reports and task=%v, want %d and the task", len(seen), task, total)
	}
	// MCP: above 1,000 items the framework refuses the read in band.
	if refusal := refusalAs(t, h.handler, h.manager(), "list_operator_inbox", map[string]any{"workspace_id": "alpha"}); !strings.Contains(refusal, "read exceeds 1000 items") {
		t.Fatalf("MCP refusal = %q", refusal)
	}
	if refusal := refusalAs(t, h.handler, h.manager(), "list_operator_inbox", map[string]any{"workspace_id": "alpha", "band": "feedback"}); !strings.Contains(refusal, "read exceeds 1000 items") {
		t.Fatalf("MCP refusal of the feedback band = %q", refusal)
	}
	for band, want := range map[string]int{"decisions": 1, "automatic": 0} {
		if page := readAs(t, h.handler, h.manager(), "list_operator_inbox", map[string]any{"workspace_id": "alpha", "band": band}); len(page.Items) != want {
			t.Fatalf("MCP %s band lists %d items, want %d", band, len(page.Items), want)
		}
	}
}

// Under 1,000 items, the reports' size can pass the MCP read's 1 MiB
// snapshot budget: the framework refuses in band, and REST still lists them.
func TestFeedbackInboxLimitsMCPSnapshotBytes(t *testing.T) {
	h := newReportRoutesHarness(t)
	h.server.UseReadMemoClock(h.clock)
	h.storeInboxReports(4, 175, 1000) // the longest summary, 1,000 characters
	if refusal := refusalAs(t, h.handler, h.manager(), "list_operator_inbox", map[string]any{"workspace_id": "alpha"}); !strings.Contains(refusal, "snapshot byte budget") {
		t.Fatalf("MCP refusal = %q", refusal)
	}
	if read := h.inbox("?limit=200"); read.total != "700" || len(read.reportIDs(t)) != 200 {
		t.Fatalf("REST total=%s first page=%d", read.total, len(read.reportIDs(t)))
	}
	if attention := h.attention(); attention.OperatorDecisions != 700 {
		t.Fatalf("attention = %+v, want 700", attention)
	}
}

// One MCP page holds at most 64 KiB: a page of 100 reports with the longest
// summary passes it and the framework asks for a smaller limit, and a page
// of 25 answers.
func TestFeedbackInboxLimitsMCPPageOutput(t *testing.T) {
	h := newReportRoutesHarness(t)
	h.server.UseReadMemoClock(h.clock)
	h.storeInboxReports(1, 60, 1000) // the longest summary, 1,000 characters
	if refusal := refusalAs(t, h.handler, h.manager(), "list_operator_inbox", map[string]any{"workspace_id": "alpha", "limit": 100}); !strings.Contains(refusal, "output budget") {
		t.Fatalf("MCP refusal = %q", refusal)
	}
	if page := readAs(t, h.handler, h.manager(), "list_operator_inbox", map[string]any{"workspace_id": "alpha", "limit": 25}); len(page.Items) != 25 {
		t.Fatalf("MCP page of 25 lists %d items", len(page.Items))
	}
	if attention := h.attention(); attention.OperatorDecisions != 60 {
		t.Fatalf("attention = %+v, want 60", attention)
	}
}

// A returned report is one item of the feedback band whose last_event_at is
// its in_inbox_since, the time of the return, so the existing comparator
// orders it by that time among the other reports. The attention count follows
// the return, and a person's act takes the report out again.
func TestFeedbackInboxReturnedReport(t *testing.T) {
	h := newReportRoutesHarness(t)
	h.server.UseReadMemoClock(h.clock)
	first := h.storeReport("first", nil)
	// The returned report is created before second, so before its return it
	// would sort before second by its creation. Its fix task is recorded
	// after its first entry, and the answer that the stated commit contains
	// the fix is stored for that entry, so nothing returns yet.
	stated := func(entry *store.FeedbackReportEntry) { entry.Repository, entry.Commit = "app", "abcdef0" }
	returned := h.storeReport("returned", stated)
	merge := readsCommit("d00d")
	fix := h.merged(h.ctx, merge, "")
	h.advance(time.Second)
	h.storeAct(store.FeedbackReportAct{Kind: store.FeedbackReportActFixTask, ReportID: returned.ID, TaskID: fix.ID})
	if applied, err := h.st.SaveFeedbackFixCheck(h.ctx, store.FeedbackFixCheckSave{ReportID: returned.ID, Latest: returned.Latest, FixTaskID: fix.ID, MergeCommit: merge, Answer: store.FeedbackFixContains, At: h.clock()}); err != nil || !applied {
		t.Fatalf("save the answer: applied=%v err=%v", applied, err)
	}
	second := h.storeReport("second", nil)
	h.requireFeedbackInbox([]string{first.ID, second.ID})
	before := h.attention()

	returned = h.storeReport("returned", stated)
	if returned.CameBackAt == nil || !returned.CameBackAt.After(second.CreatedAt) {
		t.Fatalf("returned=%+v, want a return after %v", returned, second.CreatedAt)
	}
	read := h.requireFeedbackInbox([]string{first.ID, second.ID, returned.ID})
	if after := h.attention(); after.OperatorDecisions != before.OperatorDecisions+1 {
		t.Fatalf("attention after a return=%+v, before=%+v", after, before)
	}
	item := read.items[len(read.items)-1]
	var lastEventAt time.Time
	var report servedFeedbackReport
	if err := json.Unmarshal(item["last_event_at"], &lastEventAt); err != nil {
		t.Fatalf("last_event_at=%s: %v", item["last_event_at"], err)
	}
	if err := json.Unmarshal(item["report"], &report); err != nil {
		t.Fatal(err)
	}
	if !lastEventAt.Equal(*returned.CameBackAt) || report.InInboxSince == nil || !report.InInboxSince.Equal(lastEventAt) || report.InInboxReason != "came_back" {
		t.Fatalf("item last_event_at=%v in_inbox_since=%v reason=%q, want the return %v", lastEventAt, report.InInboxSince, report.InInboxReason, *returned.CameBackAt)
	}
	// The other items keep their creation as their time.
	for i, want := range []store.FeedbackReport{first, second} {
		var at time.Time
		if err := json.Unmarshal(read.items[i]["last_event_at"], &at); err != nil || !at.Equal(want.CreatedAt) {
			t.Fatalf("item %d last_event_at=%s, want %v", i, read.items[i]["last_event_at"], want.CreatedAt)
		}
	}
	// A person's act takes it out again.
	h.storeAct(store.FeedbackReportAct{Kind: store.FeedbackReportActClose, ReportID: returned.ID, Reason: "done"})
	h.requireFeedbackInbox([]string{first.ID, second.ID})
	if after := h.attention(); after.OperatorDecisions != before.OperatorDecisions {
		t.Fatalf("attention after the act=%+v, before the return=%+v", after, before)
	}
}

// inboxReportFixture answers a report store that holds two linked reports of
// ctx's workspace. The fixtures that build on the plain memory store keep no
// reports of their own, so they pair their store with this one. The first
// report entered the Inbox a day before at, which is older than every task the
// callers store, and no linking work waits for either.
func inboxReportFixture(t *testing.T, ctx context.Context, at time.Time) store.ReportStore {
	t.Helper()
	backend := store.NewVolatileBackend()
	t.Cleanup(backend.Close)
	workspace, _ := store.WorkspaceFromContext(ctx)
	if _, err := backend.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	environment, err := backend.CreateEnvironment(ctx, store.EnvironmentInput{Name: "Production"})
	if err != nil {
		t.Fatal(err)
	}
	key, err := backend.IssueEnvironmentKey(ctx, environment.ID, "watcher")
	if err != nil {
		t.Fatal(err)
	}
	for i, summary := range []string{"Checkout timed out", "Queue is deep"} {
		if err := ingestErr(backend.RecordFeedbackReports(ctx, store.FeedbackReportBatch{EnvironmentID: environment.ID, KeyID: key.ID, ArrivedAt: at.Add(time.Duration(i)*time.Minute - 24*time.Hour),
			Entries: []store.FeedbackReportEntry{{Kind: store.FeedbackReportError, Key: fmt.Sprintf("fixture-%d", i), Summary: summary}}})); err != nil {
			t.Fatal(err)
		}
	}
	reports, err := backend.ListEnvironmentFeedbackReports(ctx, environment.ID)
	if err != nil || len(reports) != 2 {
		t.Fatalf("fixture reports = %v, %v", reports, err)
	}
	for _, report := range reports {
		if _, claimed, err := backend.ClaimFeedbackReportLinking(ctx, report.ID, at); err != nil || !claimed {
			t.Fatalf("claim linking of %s: %v %v", report.ID, claimed, err)
		}
		if finished, err := backend.FinishFeedbackReportLinking(ctx, store.FeedbackReportLinking{ReportID: report.ID, EndedAt: at, AttemptAt: at}); err != nil || !finished {
			t.Fatalf("finish linking of %s: %v %v", report.ID, finished, err)
		}
	}
	return backend
}

// inboxKeys names each item of a read by its band and its task, proposal, or
// report ID, in the served order, and checks that only the feedback band
// carries reports and that it carries nothing else.
func inboxKeys(t *testing.T, items []map[string]json.RawMessage) []string {
	t.Helper()
	keys := make([]string, 0, len(items))
	for _, item := range items {
		var band string
		if err := json.Unmarshal(item["band"], &band); err != nil {
			t.Fatalf("band of %v: %v", item, err)
		}
		if (band == "feedback") != (item["report"] != nil) || (item["report"] != nil && (item["task"] != nil || item["proposal"] != nil || string(item["kind"]) != `"feedback_report"`)) {
			raw, _ := json.Marshal(item)
			t.Fatalf("band %s item = %s", band, raw)
		}
		for _, member := range []string{"task", "proposal", "report"} {
			if item[member] == nil {
				continue
			}
			var identity struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(item[member], &identity); err != nil {
				t.Fatal(err)
			}
			keys = append(keys, band+" "+identity.ID)
		}
	}
	return keys
}

// inboxFaultStore fails the Inbox report read and counts it.
type inboxFaultStore struct {
	store.Backend
	fail  bool
	reads int
}

func (s *inboxFaultStore) ListInboxFeedbackReports(ctx context.Context, countOnly bool) (store.FeedbackReportPage, error) {
	s.reads++
	if s.fail {
		return store.FeedbackReportPage{}, errors.New("report read failed")
	}
	return s.Backend.ListInboxFeedbackReports(ctx, countOnly)
}

// The mixed Inbox: a day-old report never precedes a new decision, each band
// alone lists its own items, and the route and the agent tool answer the same
// items, order, and totals for every band, filter, and page.
func TestInboxFeedbackBandMixed(t *testing.T) {
	h := newReportRoutesHarness(t)
	h.server.UseReadMemoClock(h.clock)
	st := &inboxFaultStore{Backend: h.st}
	h.server.Store = st
	h.server.attention.clock = h.clock

	// Linking has ended, so no background job changes the report between the
	// two reads that the cases below compare.
	watcher := h.storeReport("oldest", nil)
	h.endLinking(watcher, nil, nil)
	reply, _ := h.storeReplyMessage(h.crate("Spring"), store.ReplyMessageProblem, "The export button does nothing")
	later := h.clock().Add(24 * time.Hour)
	create := func(id, title string, state core.TaskState, gate core.GateKind) {
		t.Helper()
		later = later.Add(time.Minute)
		if err := h.st.CreateTask(h.ctx, core.Task{ID: id, Workspace: "alpha", Repo: "app", Branch: id, Title: title, State: state, GateKind: gate, CreatedAt: later}); err != nil {
			t.Fatal(err)
		}
	}
	create("z-gate", "Approve the export plan", core.TaskAwaiting, core.GateKindPlanApproval)
	create("a-gate", "Approve the import plan", core.TaskAwaiting, core.GateKindPlanApproval)
	create("m-blocked", "Waits for the export", core.TaskRunning, "")
	if err := h.st.CreateJob(h.ctx, core.Job{ID: "m-blocked-job", TaskID: "m-blocked", Stage: core.StageImplement, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(h.st).CreateWorkOrder(h.ctx, core.WorkOrder{ID: "m-blocked-order", TaskID: "m-blocked", JobID: "m-blocked-job", Stage: core.StageImplement, State: core.WorkOrderQueued}); err != nil {
		t.Fatal(err)
	}
	create("m-merging", "Merge the import", core.TaskApproved, "")
	if _, err := h.st.AddTaskDependency(h.ctx, store.DependencyAdditionRequest{TaskID: "m-blocked", DependsOnTaskID: "z-gate", Reason: "export first", RequestID: "mixed-1"}); err != nil {
		t.Fatal(err)
	}
	decision, err := h.st.ProposeDecision(h.userCtx, core.Decision{Statement: "Keep feedback apart.", Context: "Test.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator})
	if err != nil {
		t.Fatal(err)
	}

	// The one item that blocks another task leads its band, although its ID
	// sorts last. The reports are older than every task.
	all := h.inbox("")
	allKeys := inboxKeys(t, all.items)
	inBand := func(band string) []string {
		keys := []string{}
		for _, key := range allKeys {
			if band == "" || strings.HasPrefix(key, band+" ") {
				keys = append(keys, key)
			}
		}
		return keys
	}
	if got := inBand("decisions"); len(got) != 3 || got[0] != "decisions z-gate" || !slices.Contains(got, "decisions a-gate") || !slices.Contains(got, "decisions "+decision.ID) {
		t.Fatalf("decisions = %v", got)
	}
	want := slices.Concat(inBand("decisions"), []string{"feedback " + watcher.ID, "feedback " + reply.ID, "blocked m-blocked", "automatic m-merging"})
	if !slices.Equal(allKeys, want) {
		t.Fatalf("mixed inbox = %v, want %v", allKeys, want)
	}

	// Each case reads twice, so the second answer comes from the kept one. A
	// kept answer of one band never serves another.
	for _, c := range []struct {
		query string
		args  map[string]any
		want  []string
	}{
		{"", nil, want},
		{"band=decisions", map[string]any{"band": "decisions"}, inBand("decisions")},
		{"band=feedback", map[string]any{"band": "feedback"}, inBand("feedback")},
		{"band=blocked", map[string]any{"band": "blocked"}, inBand("blocked")},
		{"band=automatic", map[string]any{"band": "automatic"}, inBand("automatic")},
		// A task filter narrows tasks. Reports belong to no task and stay.
		{"q=import&band=feedback", map[string]any{"query": "import", "band": "feedback"}, inBand("feedback")},
		{"repository=elsewhere&band=automatic", map[string]any{"repository": "elsewhere", "band": "automatic"}, []string{}},
	} {
		for _, phase := range []string{"cold", "warm"} {
			read := h.inbox("?" + c.query)
			if got := inboxKeys(t, read.items); !slices.Equal(got, c.want) || read.total != strconv.Itoa(len(c.want)) {
				t.Fatalf("%s %q = %v total=%s, want %v", phase, c.query, got, read.total, c.want)
			}
			page := readAs(t, h.handler, h.manager(), "list_operator_inbox", withArgs(map[string]any{"workspace_id": "alpha"}, flatArgs(c.args)...))
			items := make([]map[string]json.RawMessage, len(page.Items))
			for i := range page.Items {
				items[i] = decodeFields(t, page.Items[i])
			}
			if got := inboxKeys(t, items); !slices.Equal(got, c.want) || page.Total != len(c.want) {
				t.Fatalf("%s %q agent tool = %v total=%d, want the route's items %v", phase, c.query, got, page.Total, c.want)
			}
			for i := range items {
				for member := range read.items[i] {
					if got, want := decodeJSON(t, items[i][member]), decodeJSON(t, read.items[i][member]); !reflect.DeepEqual(got, want) {
						t.Fatalf("%s %q agent tool item %d %s = %v, want the route's %v", phase, c.query, i, member, got, want)
					}
				}
				if len(items[i]) != len(read.items[i]) {
					t.Fatalf("%s %q agent tool item %d = %v, want the route's %v", phase, c.query, i, items[i], read.items[i])
				}
			}
		}
	}

	// Pages of two cross each band boundary and list each item once, in order.
	paged := []string{}
	for offset := 0; offset < len(want); offset += 2 {
		read := h.inbox(fmt.Sprintf("?limit=2&offset=%d", offset))
		if read.total != strconv.Itoa(len(want)) {
			t.Fatalf("page at %d total=%s, want %d", offset, read.total, len(want))
		}
		paged = append(paged, inboxKeys(t, read.items)...)
	}
	if !slices.Equal(paged, want) {
		t.Fatalf("paged inbox = %v, want %v", paged, want)
	}

	// An unknown band is refused by both and names no item.
	if response := h.do(h.manager(), http.MethodGet, "/v1/next-actions?band=reports", ""); response.Code != http.StatusBadRequest {
		t.Fatalf("unknown band status=%d body=%s", response.Code, response.Body)
	}
	if refusal := refusalAs(t, h.handler, h.manager(), "list_operator_inbox", map[string]any{"workspace_id": "alpha", "band": "reports"}); refusal == "" {
		t.Fatal("the agent tool accepted an unknown band")
	}

	// The badge counts the two review bands alone, whatever page the caller
	// asks for, and follows a new report and a new decision within five
	// seconds.
	count := func(query string, tasks, reports int) {
		t.Helper()
		var body pendingProposalsResponse
		response := h.want(http.StatusOK, http.MethodGet, "/v1/pending-proposals"+query, "")
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if want := (attentionSummary{TaskCount: tasks, PendingProposalCount: 1, OperatorDecisions: tasks + 1 + reports, Total: tasks + 1 + reports}); body.Attention != want {
			t.Fatalf("attention%s = %+v, want %+v", query, body.Attention, want)
		}
		read := h.inbox("")
		if read.count("decisions") != tasks+1 || read.count("feedback") != reports {
			t.Fatalf("inbox has %d decisions and %d reports, want %d and %d", read.count("decisions"), read.count("feedback"), tasks+1, reports)
		}
	}
	count("", 2, 2)
	count("?limit=1&offset=1", 2, 2)
	h.storeReport("newest", nil)
	create("n-gate", "Approve the new plan", core.TaskAwaiting, core.GateKindPlanApproval)
	h.advance(attentionCountReuse)
	count("", 3, 3)
}

// A report read that fails must never look like an empty band: the reads that
// list reports fail, and the reads that list none do not depend on it. The
// other bands also ask no linking work.
func TestInboxReportReadFailure(t *testing.T) {
	h := newReportRoutesHarness(t)
	h.server.UseReadMemoClock(h.clock)
	st := &inboxFaultStore{Backend: h.st}
	h.server.Store = st
	report := h.storeReport("pending", nil)
	if err := h.st.CreateTask(h.ctx, core.Task{ID: "a-gate", Workspace: "alpha", Repo: "app", Branch: "a-gate", Title: "Approve", State: core.TaskAwaiting, GateKind: core.GateKindPlanApproval, CreatedAt: h.clock()}); err != nil {
		t.Fatal(err)
	}
	asks := h.recordAsks()
	for _, band := range []string{"decisions", "blocked", "automatic"} {
		h.inbox("?band=" + band)
		if got := asks(); st.reads != 0 || len(got) != 0 {
			t.Fatalf("band %s read reports %d times and asked for %v", band, st.reads, got)
		}
	}
	// The feedback band does both, so the zero counts above mean something.
	if got := h.inbox("?band=feedback").reportIDs(t); !slices.Equal(got, []string{report.ID}) {
		t.Fatalf("feedback band = %v, want %s", got, report.ID)
	}
	if got := asks(); st.reads == 0 || !slices.Contains(got, "link:"+report.ID) {
		t.Fatalf("the feedback band read reports %d times and asked for %v", st.reads, got)
	}

	st.fail = true
	h.advance(readMemoLifetime)
	for _, c := range []struct {
		band  string
		fails bool
		items int
	}{{"", true, 0}, {"feedback", true, 0}, {"decisions", false, 1}, {"blocked", false, 0}, {"automatic", false, 0}} {
		query, args := "", map[string]any{"workspace_id": "alpha"}
		if c.band != "" {
			query, args["band"] = "?band="+c.band, c.band
		}
		if !c.fails {
			if read := h.inbox(query); len(read.items) != c.items {
				t.Fatalf("band %q lists %d items during a report failure, want %d", c.band, len(read.items), c.items)
			}
			if page := readAs(t, h.handler, h.manager(), "list_operator_inbox", args); len(page.Items) != c.items {
				t.Fatalf("agent tool band %q lists %d items during a report failure, want %d", c.band, len(page.Items), c.items)
			}
			continue
		}
		if response := h.do(h.manager(), http.MethodGet, "/v1/next-actions"+query, ""); response.Code != http.StatusInternalServerError || strings.Contains(response.Body.String(), `"items"`) {
			t.Fatalf("band %q status=%d body=%s, want the failure", c.band, response.Code, response.Body)
		}
		refusalAs(t, h.handler, h.manager(), "list_operator_inbox", args)
	}
}

// flatArgs lists a map's keys and values in turn, as withArgs takes them.
func flatArgs(args map[string]any) []any {
	out := []any{}
	for key, value := range args {
		out = append(out, key, value)
	}
	return out
}
