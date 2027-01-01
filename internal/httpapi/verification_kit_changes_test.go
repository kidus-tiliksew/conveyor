package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/pack"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

// The routes run over the real dispatcher and discovery. headA holds the
// approved kit, and headB changes its description.
//
// case: req-verification-kits AC-12.1
func TestVerificationKitChangeRoutes(t *testing.T) {
	h := newKitProposalHarness(t)
	manager := h.tokens[core.WorkspaceRoleMaintainer]
	digest := h.inventory()["k-current"].Digest
	proposal := h.decode(h.do(manager, http.MethodPost, kitProposalsPath, h.request("k-current", digest)), http.StatusCreated)
	h.decode(h.do(manager, http.MethodPost, kitProposalsPath+"/"+proposal.ID+"/decision", `{"decision":"approve","kit_digest":"`+digest+`"}`), http.StatusOK)

	task := core.Task{ID: "kit-task", Workspace: "alpha", Repo: "app", BaseBranch: "main", Branch: "conveyor/kit-task", State: core.TaskRunning, MergeApproval: true, CreatedAt: time.Now().UTC()}
	requireOKHTTP(t, h.st.CreateTask(h.ctx, task))
	d := dispatch.New(h.st, nil, nil)
	d.ConfigProvider = func(ctx context.Context) (*config.Config, error) { return h.server.ConfigProvider(ctx) }
	d.WorkspaceGitHubApps, d.GitHubApps = h.st, h.server.GitHubApps
	d.MergeBase = func(_ context.Context, _, base, _ string) (string, error) { return base, nil }
	d.CommitParents = func(context.Context, string, string) ([]string, error) { return []string{h.headA, h.headB}, nil }
	d.ViewPullRequest = func(context.Context, string, string) (github.PullRequest, error) {
		return github.PullRequest{Number: 9, State: "open", BaseSHA: h.headA, MergeCommitSHA: h.headB, HeadSHA: h.headB}, nil
	}
	h.server.OnReadKitChanges, h.server.OnApproveKitChanges = d.ReadVerificationKitChanges, d.ApproveVerificationKitChanges

	const path = "/v1/workspaces/alpha/tasks/kit-task/verification-kit-changes"
	read := func() dispatch.VerificationKitChanges {
		t.Helper()
		var changes dispatch.VerificationKitChanges
		response := h.do(h.tokens[core.WorkspaceRoleViewer], http.MethodGet, path, "")
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &changes) != nil {
			t.Fatalf("%d %s", response.Code, response.Body)
		}
		return changes
	}
	changes := read()
	if changes.State != dispatch.KitChangesApprovalRequired || changes.PullRequest != 9 || changes.BaseSHA != h.headA || changes.HeadSHA != h.headB || len(changes.Kits) != 1 || changes.Kits[0].KitID != "k-current" ||
		changes.Kits[0].Changes[0].Name != "description" || len(changes.ApprovalIDs) != 1 || changes.ApprovalIDs[0] != proposal.ID || changes.NextStep == nil {
		t.Fatalf("comparison %+v", changes)
	}

	body := func(changes dispatch.VerificationKitChanges, edits ...string) string {
		fields := map[string]string{"decision": "approve", "base_sha": changes.BaseSHA, "head_sha": changes.HeadSHA, "change_digest": changes.ChangeDigest}
		for i := 0; i < len(edits); i += 2 {
			fields[edits[i]] = edits[i+1]
		}
		raw, _ := json.Marshal(fields)
		return string(raw)
	}
	approvals := func() (found []core.Event) {
		t.Helper()
		events, err := h.st.ListEvents(h.ctx, task.ID)
		requireOKHTTP(t, err)
		for _, event := range events {
			if event.Kind == store.VerificationKitChangeApprovedEvent {
				found = append(found, event)
			}
		}
		return found
	}
	refused := func(name string, response *httptest.ResponseRecorder, status int, code string) {
		t.Helper()
		if response.Code != status || !strings.Contains(response.Body.String(), code) {
			t.Errorf("%s: %d %s, want %d %s", name, response.Code, response.Body, status, code)
		}
		if len(approvals()) != 0 {
			t.Fatalf("%s recorded an approval", name)
		}
	}
	post := path + "/approval"
	for name, token := range map[string]string{"viewer": h.tokens[core.WorkspaceRoleViewer], "contributor": h.tokens[core.WorkspaceRoleContributor], "other workspace": h.foreign} {
		refused(name, h.do(token, http.MethodPost, post, body(changes)), http.StatusNotFound, "")
	}
	refused("no credential", h.do("unknown", http.MethodPost, post, body(changes)), http.StatusUnauthorized, "")
	refused("foreign read", h.do(h.foreign, http.MethodGet, path, ""), http.StatusNotFound, "")
	refused("missing task", h.do(manager, http.MethodPost, strings.Replace(post, "kit-task", "none", 1), body(changes)), http.StatusNotFound, "")
	for field, value := range map[string]string{"work_order_id": "order", "session_id": "session", "client_token": "token", "approved_by": "user:other"} {
		refused(field, h.do(manager, http.MethodPost, post, body(changes, field, value)), http.StatusBadRequest, "invalid_request")
	}
	refused("reject", h.do(manager, http.MethodPost, post, body(changes, "decision", "reject")), http.StatusBadRequest, "invalid_request")
	refused("no digest", h.do(manager, http.MethodPost, post, `{"decision":"approve","base_sha":"a","head_sha":"b"}`), http.StatusBadRequest, "invalid_request")
	refused("stale digest", h.do(manager, http.MethodPost, post, body(changes, "change_digest", strings.Repeat("0", 64))), http.StatusConflict, dispatch.KitChangeStaleCode)
	refused("long reason", h.do(manager, http.MethodPost, post, body(changes, "reason", strings.Repeat("r", store.VerificationKitReasonMax+1))), http.StatusBadRequest, "invalid_kit_proposal")
	claim := httptest.NewRequest(http.MethodPost, post, strings.NewReader(body(changes)))
	claim.Header.Set("Authorization", "Bearer "+manager)
	claim.Header.Set("X-Conveyor-Client-Token", "claim")
	recorder := httptest.NewRecorder()
	h.handler.ServeHTTP(recorder, claim)
	refused("claim header", recorder, http.StatusForbidden, "person_required")

	secret := "ghp_" + strings.Repeat("a1B2", 9)
	for range 2 {
		response := h.do(manager, http.MethodPost, post, body(changes, "reason", "Checked with "+secret))
		var approved dispatch.VerificationKitChanges
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &approved) != nil || approved.State != dispatch.KitChangesApproved || approved.Approval == nil || !strings.HasPrefix(approved.Approval.ApprovedBy, "user:") {
			t.Fatalf("approval: %d %s", response.Code, response.Body)
		}
	}
	if recorded := approvals(); len(recorded) != 1 || strings.Contains(string(recorded[0].Payload), secret) || recorded[0].ActorRole != core.ActorHuman {
		t.Fatalf("recorded %+v", recorded)
	}
	if after := read(); after.State != dispatch.KitChangesApproved || after.ChangeDigest != changes.ChangeDigest {
		t.Fatalf("after the approval: %+v", after)
	}
}

// A person follows the paths that the next action states, without the merge
// gate. Nobody else decides, a refusal changes nothing, and the next
// implementation order carries the reason.
//
// case: req-verification-kits AC-12.1
func TestVerificationKitChangeRejectionRoute(t *testing.T) {
	h := newKitProposalHarness(t)
	manager, viewer := h.tokens[core.WorkspaceRoleMaintainer], h.tokens[core.WorkspaceRoleViewer]
	digest := h.inventory()["k-current"].Digest
	proposal := h.decode(h.do(manager, http.MethodPost, kitProposalsPath, h.request("k-current", digest)), http.StatusCreated)
	h.decode(h.do(manager, http.MethodPost, kitProposalsPath+"/"+proposal.ID+"/decision", `{"decision":"approve","kit_digest":"`+digest+`"}`), http.StatusOK)
	task := core.Task{ID: "kit-auto", Workspace: "alpha", Repo: "app", BaseBranch: "main", Branch: "conveyor/kit-auto", State: core.TaskApproved, ReviewedHeadSHA: h.headB, ApprovedHeadSHA: h.headB, SetupContract: config.PolicyContract{MaxBounces: 3}, CreatedAt: time.Now().UTC()}
	requireOKHTTP(t, h.st.CreateTask(h.ctx, task))
	d := dispatch.New(h.st, nil, nil)
	d.DisableMemoryQueueForTest()
	d.ConfigProvider = func(ctx context.Context) (*config.Config, error) { return h.server.ConfigProvider(ctx) }
	d.WorkspaceGitHubApps, d.GitHubApps = h.st, h.server.GitHubApps
	d.MergeBase = func(_ context.Context, _, base, _ string) (string, error) { return base, nil }
	d.CommitParents = func(context.Context, string, string) ([]string, error) { return []string{h.headA, h.headB}, nil }
	forgeReads := 0
	d.ViewPullRequest = func(context.Context, string, string) (github.PullRequest, error) {
		forgeReads++
		return github.PullRequest{Number: 9, State: "open", BaseSHA: h.headA, MergeCommitSHA: h.headB, HeadSHA: h.headB}, nil
	}
	h.server.OnReadKitChanges, h.server.OnApproveKitChanges, h.server.OnRejectKitChanges = d.ReadVerificationKitChanges, d.ApproveVerificationKitChanges, d.RejectVerificationKitChanges

	type statement struct {
		NextAction nextaction.NextAction `json:"next_action"`
	}
	const observation = "/v1/tasks/kit-auto/observation"
	first := h.do(viewer, http.MethodGet, observation, "")
	etag := first.Header().Get("ETag")
	if first.Code != http.StatusOK || etag == "" || strings.Contains(first.Body.String(), `"kit_change"`) {
		t.Fatalf("before the comparison: %d %q %s", first.Code, etag, first.Body)
	}
	if held := d.SubmittedKitChanges(h.ctx, task.ID); held == nil {
		t.Fatal("the submission is not held")
	}
	reads, events := forgeReads, func() []core.Event {
		t.Helper()
		found, err := h.st.ListEvents(h.ctx, task.ID)
		requireOKHTTP(t, err)
		return found
	}
	written := len(events())

	// The same validator no longer admits the old answer.
	request := httptest.NewRequest(http.MethodGet, observation, nil)
	request.Header.Set("Authorization", "Bearer "+viewer)
	request.Header.Set("X-Workspace-ID", "alpha")
	request.Header.Set("If-None-Match", etag)
	again := httptest.NewRecorder()
	h.handler.ServeHTTP(again, request)
	if again.Code != http.StatusOK || !strings.Contains(again.Body.String(), `"kit_change"`) {
		t.Fatalf("conditional read: %d %s", again.Code, again.Body)
	}
	action := func(token string) nextaction.NextAction {
		t.Helper()
		var body statement
		response := h.do(token, http.MethodGet, "/v1/tasks/kit-auto", "")
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &body) != nil {
			t.Fatalf("%d %s", response.Code, response.Body)
		}
		return body.NextAction
	}
	inbox := h.do(manager, http.MethodGet, "/v1/next-actions?band=decisions", "")
	if inbox.Code != http.StatusOK || !strings.Contains(inbox.Body.String(), `"kind":"kit_change"`) || !strings.Contains(inbox.Body.String(), "k-current") {
		t.Fatalf("inbox: %d %s", inbox.Code, inbox.Body)
	}
	// Every other reader states the same kind.
	bundle, err := pack.Load("../../pack")
	requireOKHTTP(t, err)
	orders := &workorder.Service{Store: h.st, Pack: bundle, ConfigProvider: h.server.ConfigProvider}
	h.server.WorkOrders = orders
	for name, response := range map[string]*httptest.ResponseRecorder{
		"task list":  h.do(manager, http.MethodGet, "/v1/tasks", ""),
		"board":      h.do(manager, http.MethodGet, "/v1/board", ""),
		"agent tool": h.do(manager, http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_task_status","arguments":{"task_id":"kit-auto","workspace_id":"alpha"}}}`),
	} {
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "kit_change") || !strings.Contains(response.Body.String(), "k-current") {
			t.Errorf("%s: %d %s", name, response.Code, response.Body)
		}
	}
	seen := action(viewer)
	if seen.Kind != nextaction.KindKitChange || seen.Details.KitChange == nil || !slices.Equal(seen.Details.KitChange.Kits, []string{"k-current"}) {
		t.Fatalf("next action %+v", seen)
	}
	for _, choice := range seen.Choices {
		if choice.Allowed {
			t.Fatalf("a viewer holds %s", choice.ID)
		}
	}
	if forgeReads != reads || len(events()) != written {
		t.Fatalf("the reads asked GitHub %d times and wrote %d events", forgeReads-reads, len(events())-written)
	}

	paths := map[string]string{}
	for _, choice := range action(manager).Choices {
		if !choice.Allowed {
			t.Fatalf("a person who decides gates lacks %s", choice.ID)
		}
		paths[choice.ID] = choice.Path
	}
	change := seen.Details.KitChange
	body := func(edits ...string) string {
		fields := map[string]string{"decision": "reject", "base_sha": change.BaseSHA, "head_sha": change.HeadSHA, "change_digest": change.ChangeDigest, "reason": "Keep the old check."}
		for i := 0; i < len(edits); i += 2 {
			if fields[edits[i]] = edits[i+1]; edits[i+1] == "-" {
				delete(fields, edits[i])
			}
		}
		raw, _ := json.Marshal(fields)
		return string(raw)
	}
	post := paths["reject_kit_change"]
	refused := func(name string, response *httptest.ResponseRecorder, status int, code string) {
		t.Helper()
		if response.Code != status || !strings.Contains(response.Body.String(), code) {
			t.Errorf("%s: %d %s, want %d %s", name, response.Code, response.Body, status, code)
		}
		if now, err := h.st.GetTask(h.ctx, task.ID); err != nil || now.State != core.TaskApproved || len(events()) != written {
			t.Fatalf("%s changed the task: %s, %d new events, %v", name, now.State, len(events())-written, err)
		}
	}
	for name, token := range map[string]string{"viewer": viewer, "contributor": h.tokens[core.WorkspaceRoleContributor], "other workspace": h.foreign} {
		refused(name, h.do(token, http.MethodPost, post, body()), http.StatusNotFound, "")
	}
	refused("no credential", h.do("unknown", http.MethodPost, post, body()), http.StatusUnauthorized, "")
	refused("missing task", h.do(manager, http.MethodPost, strings.Replace(post, "kit-auto", "none", 1), body()), http.StatusNotFound, "")
	for _, field := range []string{"work_order_id", "session_id", "client_token", "rejected_by"} {
		refused(field, h.do(manager, http.MethodPost, post, body(field, "x")), http.StatusBadRequest, "invalid_request")
	}
	refused("approve", h.do(manager, http.MethodPost, post, body("decision", "approve")), http.StatusBadRequest, "invalid_request")
	refused("reject on the approval route", h.do(manager, http.MethodPost, paths["approve_kit_change"], body()), http.StatusBadRequest, "invalid_request")
	refused("no reason", h.do(manager, http.MethodPost, post, body("reason", "-")), http.StatusBadRequest, "invalid_request")
	refused("blank reason", h.do(manager, http.MethodPost, post, body("reason", " ")), http.StatusBadRequest, "invalid_kit_proposal")
	refused("long reason", h.do(manager, http.MethodPost, post, body("reason", strings.Repeat("r", store.VerificationKitReasonMax+1))), http.StatusBadRequest, "invalid_kit_proposal")
	refused("stale digest", h.do(manager, http.MethodPost, post, body("change_digest", strings.Repeat("0", 64))), http.StatusConflict, dispatch.KitChangeStaleCode)
	claim := httptest.NewRequest(http.MethodPost, post, strings.NewReader(body()))
	claim.Header.Set("Authorization", "Bearer "+manager)
	claim.Header.Set("X-Conveyor-Client-Token", "claim")
	recorder := httptest.NewRecorder()
	h.handler.ServeHTTP(recorder, claim)
	refused("claim header", recorder, http.StatusForbidden, "person_required")

	woken := []string{}
	h.server.OnCreate = func(_ context.Context, id string) { woken = append(woken, id) }
	secret := "ghp_" + strings.Repeat("a1B2", 9)
	response := h.do(manager, http.MethodPost, post, body("reason", "Keep the old check, not "+secret))
	var result struct {
		Task     core.Task `json:"task"`
		Feedback string    `json:"feedback"`
	}
	if response.Code != http.StatusAccepted || json.Unmarshal(response.Body.Bytes(), &result) != nil || result.Task.State != core.TaskQueued || result.Task.NextStage != core.StageImplement ||
		!strings.HasPrefix(result.Feedback, "Keep the old check, not ") || strings.Contains(response.Body.String(), secret) || !slices.Equal(woken, []string{task.ID}) {
		t.Fatalf("rejection: %d %s, woken %v", response.Code, response.Body, woken)
	}
	for _, event := range events() {
		if strings.Contains(string(event.Payload), secret) {
			t.Fatalf("%s holds the secret", event.Kind)
		}
	}
	written = len(events())
	if repeat := h.do(manager, http.MethodPost, post, body()); repeat.Code != http.StatusConflict || len(events()) != written {
		t.Fatalf("a repeat: %d %s", repeat.Code, repeat.Body)
	}
	now := time.Now().UTC()
	requireOKHTTP(t, h.st.CreateJob(h.ctx, core.Job{ID: "kit-next", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}))
	requireOKHTTP(t, storetest.For(h.st).CreateWorkOrder(h.ctx, core.WorkOrder{ID: "kit-next", TaskID: task.ID, JobID: "kit-next", Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now}))
	next, err := orders.GetVisible(h.ctx, "kit-next")
	if err != nil || !slices.Equal(next.PriorFeedback, []string{result.Feedback}) || len(next.BounceHistory) != 1 {
		t.Fatalf("the next order carries %q and %d corrections, %v", next.PriorFeedback, len(next.BounceHistory), err)
	}
}
