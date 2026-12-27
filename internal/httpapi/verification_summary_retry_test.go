package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// summaryHTTP is the server with one task whose summaries a test stops, and
// people of every role that matters to the retry route.
type summaryHTTP struct {
	*companionHarness
	seed *storetest.SummarySeed
}

func newSummaryHTTP(t *testing.T, numbers ...int) *summaryHTTP {
	t.Helper()
	h := newCompanionHarness(t)
	return &summaryHTTP{companionHarness: h, seed: storetest.NewSummarySeed(t, h.st, h.ctx, numbers...)}
}

func (h *summaryHTTP) path(taskID string) string {
	return "/v1/tasks/" + taskID + "/verification/deliveries/retry?workspace_id=alpha"
}

func (h *summaryHTTP) maintainer() string { return h.tokens[core.WorkspaceRoleMaintainer] }

// member adds a person of role to the first workspace.
func (h *summaryHTTP) member(email string, role core.WorkspaceRole) string {
	h.t.Helper()
	user, err := h.st.ProvisionIdentityUser(h.ownerTx, email, "Name "+string(role))
	if err != nil {
		h.t.Fatal(err)
	}
	if _, err := h.st.GrantWorkspaceRole(h.ownerTx, email, "alpha", role); err != nil {
		h.t.Fatal(err)
	}
	token, err := h.st.IssueOwnPersonalAccessToken(store.WithActor(h.t.Context(), store.Actor{ID: store.UserActorID(user.ID), Role: core.ActorUser}), user.ID, "summary test")
	if err != nil {
		h.t.Fatal(err)
	}
	return token.Value
}

func (h *summaryHTTP) retried(body []byte) []string {
	h.t.Helper()
	var answer struct {
		TaskID      string   `json:"task_id"`
		DeliveryIDs []string `json:"delivery_ids"`
	}
	if err := json.Unmarshal(body, &answer); err != nil || answer.TaskID != h.seed.TaskID {
		h.t.Fatalf("answer %s: %v", body, err)
	}
	return answer.DeliveryIDs
}

func (h *summaryHTTP) retryEvents() []core.Event {
	h.t.Helper()
	events, err := h.st.ListEvents(h.ctx, h.seed.TaskID)
	if err != nil {
		h.t.Fatal(err)
	}
	var out []core.Event
	for _, event := range events {
		if event.Kind == store.VerificationDeliveryRetryEvent {
			out = append(out, event)
		}
	}
	return out
}

// Only a person who can recover work in the task's workspace retries a stopped
// summary. Everyone else gets the answer they get for a task that does not
// exist, and nothing changes. The recorded person is the signed-in caller,
// whoever the body names.
func TestSummaryRights(t *testing.T) {
	h := newSummaryHTTP(t, 7001)
	h.seed.Stop(t, 7001, "forge", true)
	_, companion := h.create(`{"name":"Summary","capabilities":["forum_participate","claim_work","request_changes"],"allowed_stages":["plan","implement","verify","review","risk"]}`)
	before := h.seed.Snapshot(t)
	for _, caller := range []struct {
		name, token string
		status      int
	}{
		{"viewer", h.tokens[core.WorkspaceRoleViewer], http.StatusNotFound},
		{"executor", h.member("executor@example.test", core.WorkspaceRoleExecutor), http.StatusNotFound},
		{"contributor", h.member("contributor@example.test", core.WorkspaceRoleContributor), http.StatusNotFound},
		{"person of another workspace", h.foreign, http.StatusNotFound},
		{"Companion connection", companion, http.StatusUnauthorized},
		{"nobody", "", http.StatusUnauthorized},
	} {
		t.Run(caller.name, func(t *testing.T) {
			response := h.do(caller.token, http.MethodPost, h.path(h.seed.TaskID), `{"request_id":"rights-1"}`)
			missing := h.do(caller.token, http.MethodPost, h.path("no-such-task"), `{"request_id":"rights-1"}`)
			if response.Code != caller.status || missing.Code != caller.status || response.Body.String() != missing.Body.String() {
				t.Fatalf("status=%d body=%q, for a missing task status=%d body=%q, want %d alike", response.Code, response.Body, missing.Code, missing.Body, caller.status)
			}
			if caller.status == http.StatusNotFound && response.Body.String() != canonicalWorkspaceNotFoundBody() {
				t.Fatalf("body=%q", response.Body)
			}
			if after := h.seed.Snapshot(t); after != before {
				t.Fatalf("a refused caller changed\n%s\nto\n%s", before, after)
			}
		})
	}
	// The same task through another workspace's name stays hidden from a person
	// who may recover work there.
	hidden := h.do(h.foreign, http.MethodPost, "/v1/tasks/"+h.seed.TaskID+"/verification/deliveries/retry?workspace_id=beta", `{"request_id":"rights-1"}`)
	if hidden.Code != http.StatusNotFound || h.seed.Snapshot(t) != before {
		t.Fatalf("a task of another workspace: status=%d body=%q", hidden.Code, hidden.Body)
	}
	response := h.do(h.maintainer(), http.MethodPost, h.path(h.seed.TaskID), `{"request_id":"rights-1","actor_id":"user:someone-else","repository":"other/repo","pull_request_number":1,"summary":"injected"}`)
	if response.Code != http.StatusOK || !reflect.DeepEqual(h.retried(response.Body.Bytes()), []string{h.seed.Delivery(t, 7001).ID}) {
		t.Fatalf("maintainer status=%d body=%q", response.Code, response.Body)
	}
	delivery := h.seed.Delivery(t, 7001)
	if delivery.State != "pending" || delivery.PullRequestNumber != 7001 || strings.Contains(delivery.Summary, "injected") || !h.seed.Job(t, 7001).Active() {
		t.Fatalf("after the retry: %+v", delivery)
	}
	events := h.retryEvents()
	if len(events) != 1 || events[0].ActorID != store.UserActorID(h.users[core.WorkspaceRoleMaintainer]) || events[0].ActorRole != core.ActorUser || strings.Contains(string(events[0].Payload), "someone-else") {
		t.Fatalf("recorded acts: %+v", events)
	}
}

// One retry covers every failed summary of the task, a moved head included, and
// leaves a running and a published one alone.
func TestSummaryTargets(t *testing.T) {
	h := newSummaryHTTP(t, 7001, 7002, 7003, 7004)
	h.seed.Stop(t, 7001, "forge", true)
	h.seed.Stop(t, 7002, "head_mismatch", true)
	h.seed.Publish(t, 7003)
	untouched := map[int]core.VerificationDelivery{7003: h.seed.Delivery(t, 7003), 7004: h.seed.Delivery(t, 7004)}
	response := h.do(h.maintainer(), http.MethodPost, h.path(h.seed.TaskID), `{"request_id":"targets-1"}`)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%q", response.Code, response.Body)
	}
	ids := h.retried(response.Body.Bytes())
	got := map[string]bool{}
	for _, id := range ids {
		got[id] = true
	}
	for _, number := range []int{7001, 7002} {
		d := h.seed.Delivery(t, number)
		if !got[d.ID] || d.State != "pending" || d.CycleAttempts != 0 || !h.seed.Job(t, number).Active() {
			t.Fatalf("pull request %d after the retry: %+v, answered %v", number, d, ids)
		}
	}
	if len(ids) != 2 || len(h.retryEvents()) != 2 {
		t.Fatalf("answered %v with %d recorded acts, want 2 of each", ids, len(h.retryEvents()))
	}
	for number, before := range untouched {
		if after := h.seed.Delivery(t, number); !reflect.DeepEqual(after, before) {
			t.Fatalf("pull request %d changed from %+v to %+v", number, before, after)
		}
	}
	// The header can carry the request ID, and the same request answers the
	// same and records nothing more.
	request := httptest.NewRequest(http.MethodPost, h.path(h.seed.TaskID), nil)
	request.Header.Set("Authorization", "Bearer "+h.maintainer())
	request.Header.Set("X-Idempotency-Key", "targets-1")
	again := httptest.NewRecorder()
	h.handler.ServeHTTP(again, request)
	if again.Code != http.StatusOK || !reflect.DeepEqual(h.retried(again.Body.Bytes()), ids) || len(h.retryEvents()) != 2 {
		t.Fatalf("repeated request status=%d body=%q acts=%d", again.Code, again.Body, len(h.retryEvents()))
	}
}

// A refusal states what happened, that nothing changed and the next step, and
// writes nothing.
func TestSummaryRefusal(t *testing.T) {
	h := newSummaryHTTP(t, 7001)
	path := h.path(h.seed.TaskID)
	refused := func(t *testing.T, code, message, step string) {
		t.Helper()
		before := h.seed.Snapshot(t)
		response := h.do(h.maintainer(), http.MethodPost, path, `{"request_id":"refusal-1"}`)
		var body core.RefusalBody
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
			t.Fatalf("status=%d body=%q: %v", response.Code, response.Body, err)
		}
		if response.Code != http.StatusConflict || body.Error != code || body.Message != message || body.Unchanged != "Conveyor changed nothing." {
			t.Fatalf("status=%d refusal=%+v", response.Code, body)
		}
		if body.NextStep == nil || body.NextStep.Text != step || body.NextStep.Command != "conveyor task status "+h.seed.TaskID {
			t.Fatalf("next step: %+v", body.NextStep)
		}
		if after := h.seed.Snapshot(t); after != before {
			t.Fatalf("a refused retry changed\n%s\nto\n%s", before, after)
		}
	}
	t.Run("nothing failed", func(t *testing.T) {
		refused(t, store.VerificationDeliveryNotFailedCode, "No current verification summary failed.", "Read the task status.")
	})
	h.seed.Stop(t, 7001, "forge", false)
	t.Run("the old job still finishes", func(t *testing.T) {
		refused(t, store.VerificationDeliveryBusyCode, "Conveyor is finishing a summary job.", "Wait for it to finish, then read the task status.")
	})
	h.seed.Settle(t, 7001)
	before := h.seed.Snapshot(t)
	for name, body := range map[string]string{"no body": "", "no request ID": `{}`, "blank request ID": `{"request_id":"  "}`, "no JSON": `{`} {
		t.Run(name, func(t *testing.T) {
			if response := h.do(h.maintainer(), http.MethodPost, path, body); response.Code != http.StatusBadRequest || h.seed.Snapshot(t) != before {
				t.Fatalf("status=%d body=%q", response.Code, response.Body)
			}
		})
	}
	t.Run("missing task", func(t *testing.T) {
		if response := h.do(h.maintainer(), http.MethodPost, h.path("no-such-task"), `{"request_id":"refusal-1"}`); response.Code != http.StatusNotFound {
			t.Fatalf("status=%d body=%q", response.Code, response.Body)
		}
	})
	h.want(http.StatusOK, h.maintainer(), http.MethodPost, path, `{"request_id":"refusal-1"}`)
}

// The task's status states a stop, its error class and the retry, a warm read
// answers "unchanged", and the retry ends both.
func TestSummaryStatus(t *testing.T) {
	h := newSummaryHTTP(t, 7001)
	path := "/v1/tasks/" + h.seed.TaskID + "/next-action?workspace_id=alpha"
	read := func(token, tag string) (*httptest.ResponseRecorder, map[string]any) {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, path, nil)
		request.Header.Set("Authorization", "Bearer "+token)
		if tag != "" {
			request.Header.Set("If-None-Match", tag)
		}
		response := httptest.NewRecorder()
		h.handler.ServeHTTP(response, request)
		var body map[string]any
		if response.Code == http.StatusOK {
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
		}
		return response, body
	}
	// fresh reads with the last tag: the answer must be new, and a second read
	// with the new tag must be unchanged.
	fresh := func(label, tag string) (string, map[string]any) {
		t.Helper()
		response, body := read(h.maintainer(), tag)
		next := response.Header().Get("ETag")
		if response.Code != http.StatusOK || next == "" || next == tag {
			t.Fatalf("%s: status=%d tag=%q after %q", label, response.Code, next, tag)
		}
		if again, _ := read(h.maintainer(), next); again.Code != http.StatusNotModified {
			t.Fatalf("%s: a warm read answered %d", label, again.Code)
		}
		return next, body
	}
	tag, body := fresh("before the stop", "")
	if body["kind"] == "forge_failure" {
		t.Fatalf("a pending summary: %v", body)
	}
	h.seed.Stop(t, 7001, "auth", true)
	tag, body = fresh("after the stop", tag)
	details, _ := body["details"].(map[string]any)
	stopped, _ := details["verification_delivery"].(map[string]any)
	if body["kind"] != "forge_failure" || body["judgment"] != true || stopped["error_class"] != "auth" || stopped["error_message"] != "Workspace GitHub App access is unavailable." || stopped["automatic_rounds"] != float64(0) {
		t.Fatalf("stopped summary: %v", body)
	}
	allowed := func(body map[string]any) (bool, bool) {
		choices, _ := body["choices"].([]any)
		if len(choices) != 1 {
			t.Fatalf("a stopped summary offers %v, want only its retry", choices)
		}
		for _, item := range choices {
			choice, _ := item.(map[string]any)
			if choice["id"] == "retry_delivery" {
				if choice["method"] != http.MethodPost || choice["path"] != "/v1/tasks/"+h.seed.TaskID+"/verification/deliveries/retry" || choice["capability"] != string(core.CapabilityRecoverWork) {
					t.Fatalf("retry choice: %v", choice)
				}
				return true, choice["allowed"] == true
			}
		}
		return false, false
	}
	if offered, may := allowed(body); !offered || !may {
		t.Fatalf("a maintainer's choices: %v", body["choices"])
	}
	_, viewed := read(h.tokens[core.WorkspaceRoleViewer], "")
	if offered, may := allowed(viewed); !offered || may {
		t.Fatalf("a viewer's choices: %v", viewed["choices"])
	}
	h.want(http.StatusOK, h.maintainer(), http.MethodPost, h.path(h.seed.TaskID), `{"request_id":"status-1"}`)
	_, body = fresh("after the retry", tag)
	if body["kind"] == "forge_failure" {
		t.Fatalf("a retried summary still asks: %v", body)
	}
}

// A task can have a stopped summary and another forge failure. The stop comes
// first and offers only its retry, though the other failure is newer. The retry
// uncovers the other failure, which has no review round to retry and says so.
// The stop sends its notice, and the notice leaves the Inbox's decision as it
// was.
func TestSummaryBesideAnotherFailure(t *testing.T) {
	harness := newCompanionHarness(t)
	collected, collector := store.WithOccurrenceCollector(harness.ctx)
	h := &summaryHTTP{companionHarness: harness, seed: storetest.NewSummarySeed(t, harness.st, collected, 7001)}
	fail := func() {
		t.Helper()
		if err := h.st.AppendEvent(h.ctx, core.Event{TaskID: h.seed.TaskID, Kind: "review.publication_failed", Payload: core.JSONPayload(map[string]any{"review_work_order_id": "r-1", "forge_error_category": "transport", "last_error": "comment refused"})}); err != nil {
			t.Fatal(err)
		}
	}
	type answer struct {
		Kind    string `json:"kind"`
		Summary string `json:"summary"`
		Choices []struct {
			ID string `json:"id"`
		} `json:"choices"`
		Details struct {
			Refusals             []map[string]string `json:"refusals"`
			VerificationDelivery map[string]any      `json:"verification_delivery"`
		} `json:"details"`
	}
	read := func() answer {
		t.Helper()
		response := h.do(h.maintainer(), http.MethodGet, "/v1/tasks/"+h.seed.TaskID+"/next-action?workspace_id=alpha", "")
		var body answer
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != http.StatusOK || body.Choices == nil {
			t.Fatalf("next action status=%d body=%s: %v", response.Code, response.Body, err)
		}
		return body
	}
	requireOther := func(label string) {
		t.Helper()
		body := read()
		refusals := []map[string]string{
			{"choice": "retry_round", "text": "There is no review round to retry."},
			{"choice": "recover_round", "text": "review-round recover is refused without an interrupted round"},
		}
		if body.Kind != "forge_failure" || body.Summary != "A forge write failed. There is no review round to retry." || len(body.Choices) != 0 || body.Details.VerificationDelivery != nil || !reflect.DeepEqual(body.Details.Refusals, refusals) {
			t.Fatalf("%s: %+v", label, body)
		}
	}
	// stopped is the task's whole Inbox item among the decisions.
	stopped := func() map[string]any {
		t.Helper()
		page := h.want(http.StatusOK, h.maintainer(), http.MethodGet, "/v1/next-actions?workspace_id=alpha&band=decisions", "")
		items, _ := page["items"].([]any)
		for _, row := range items {
			item, _ := row.(map[string]any)
			if task, _ := item["task"].(map[string]any); task["id"] == h.seed.TaskID {
				return item
			}
		}
		t.Fatalf("no decision band item for the stopped summary: %v", items)
		return nil
	}

	fail()
	requireOther("before the stop")
	h.seed.Stop(t, 7001, "forge", true)
	fail()
	if body := read(); body.Kind != "forge_failure" || !strings.HasPrefix(body.Summary, "The verification summary did not reach the pull request.") || len(body.Choices) != 1 || body.Choices[0].ID != "retry_delivery" || body.Details.VerificationDelivery == nil {
		t.Fatalf("with both: %+v", body)
	}

	var stop store.CommittedTaskEvent
	for _, event := range collector.Events() {
		if event.Kind == store.VerificationDeliveryFailedEvent {
			stop = event
		}
	}
	if stop.ID == 0 || stop.TaskID != h.seed.TaskID {
		t.Fatalf("the seed committed %+v, want the stop", collector.Events())
	}
	if err := h.st.EnsureTaskSubscription(h.ctx, "alpha", h.seed.TaskID, h.users[core.WorkspaceRoleOperator], true, time.Now()); err != nil {
		t.Fatal(err)
	}
	notifier, recorder := hookNotifier(h.st)
	before := stopped()
	watched, done := notifier.WatchTasks(h.ctx, h.seed.TaskID)
	store.NoteCommittedTaskEvent(watched, core.Event{ID: stop.ID, TaskID: stop.TaskID, Kind: stop.Kind, JobID: stop.JobID, ActorID: stop.ActorID, ActorRole: stop.Role})
	done(nil)
	if want := fmt.Sprintf(":task:%s:forge_failure:event-%d:%s", h.seed.TaskID, stop.ID, h.users[core.WorkspaceRoleOperator]); recorder.count() != 1 || recorder.ofKind("email_send") != 1 || !strings.HasSuffix(recorder.jobs[0].key, want) {
		t.Fatalf("jobs %+v, want one email for %s", recorder.jobs, want)
	}
	if after := stopped(); !reflect.DeepEqual(after, before) {
		t.Fatalf("the notice changed the Inbox item from %v to %v", before, after)
	}

	h.want(http.StatusOK, h.maintainer(), http.MethodPost, h.path(h.seed.TaskID), `{"request_id":"beside-1"}`)
	requireOther("after the retry")
}

// No MCP tool retries a summary. The list is read through the real endpoint and
// holds a tool that exists.
func TestSummaryNoTool(t *testing.T) {
	h := newSummaryHTTP(t, 7001)
	response := h.do(h.operator(), http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	var listed struct {
		Result struct {
			Tools []struct {
				Name        string `json:"name"`
				Description string `json:"description"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &listed); err != nil {
		t.Fatalf("status=%d: %v", response.Code, err)
	}
	known := false
	for _, tool := range listed.Result.Tools {
		known = known || tool.Name == "get_verification_publication"
		if strings.Contains(tool.Name, "deliver") || strings.Contains(tool.Name, "retry") && strings.Contains(tool.Description, "summar") {
			t.Fatalf("tool %s retries a verification summary", tool.Name)
		}
	}
	if !known {
		t.Fatalf("the list lacks get_verification_publication: %d tools", len(listed.Result.Tools))
	}
}
