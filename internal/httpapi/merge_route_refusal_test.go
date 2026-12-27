package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// mergeRouteCase drives POST /v1/tasks/{id}/merge through the real
// dispatcher with a fake forge: views answers each pull request read in
// order (the last answer repeats), and request answers the merge request.
type mergeRouteCase struct {
	name    string
	task    core.Task
	views   []func() (githubtrigger.PullRequest, error)
	request error
	code    string
	actor   core.RefusalActor
	// reason is the merge.failed reason the act records, or empty when it
	// records none.
	reason string
	// approver records a person's approval, which a gated task's merge
	// names as its author.
	approver bool
	// gate runs the one-act merge at the merge_approval gate.
	gate bool
}

func openPR(head, mergeable string) func() (githubtrigger.PullRequest, error) {
	return func() (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 12, URL: "https://github.com/acme/app/pull/12", State: "open", Mergeable: mergeable, BaseSHA: "base", HeadSHA: head, HeadRef: "merge-route"}, nil
	}
}

func mergedPR(head, commit string) func() (githubtrigger.PullRequest, error) {
	return func() (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 12, URL: "https://github.com/acme/app/pull/12", State: "closed", Merged: true, BaseSHA: "base", HeadSHA: head, HeadRef: "merge-route", MergeCommitSHA: commit}, nil
	}
}

func failedRead() (githubtrigger.PullRequest, error) {
	return githubtrigger.PullRequest{}, errors.New("bad gateway")
}

// runMergeRoute answers one case: the route's status, decoded refusal body,
// and the merge.failed reasons the store recorded.
func runMergeRoute(t *testing.T, tc mergeRouteCase) (int, core.RefusalBody, bool, []string, string) {
	t.Helper()
	server, base := failureClassesFixture(t)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	task := tc.task
	task.ID, task.Workspace, task.Repo, task.Branch, task.CreatedAt = "merge-route", "demo", "conveyor", "merge-route", time.Now().UTC()
	if err := base.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := base.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"repository": "acme/app", "number": 12, "head_sha": "approved-head"})}); err != nil {
		t.Fatal(err)
	}
	if tc.approver {
		if err := base.CreateIntervention(ctx, core.Intervention{TaskID: task.ID, Action: core.InterventionApprove, ActorID: store.UserActorID("usr-approver"), ActorRole: core.ActorUser}); err != nil {
			t.Fatal(err)
		}
	}
	d := dispatch.New(base, &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "conveyor", GitHub: "acme/app"}}}, nil)
	d.DiscoverDocumentationPolicy = func(_ context.Context, _, revision string) githubtrigger.DocumentationPolicyDiscovery {
		return githubtrigger.DocumentationPolicyDiscovery{Revision: revision, State: "absent"}
	}
	if tc.approver || tc.gate {
		d.Store = routeIdentityStore{base}
	}
	d.PublishPolicyStatus = func(context.Context, githubtrigger.PolicyStatusPublication) (githubtrigger.PolicyStatusResult, error) {
		return githubtrigger.PolicyStatusResult{Written: true}, nil
	}
	d.ReadCommitChecks = func(context.Context, string, string) (githubtrigger.CheckStatus, error) {
		return githubtrigger.CheckStatus{}, nil
	}
	reads := 0
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		view := tc.views[min(reads, len(tc.views)-1)]
		reads++
		return view()
	}
	d.RequestMerge = func(context.Context, string, int) error { return tc.request }
	server.OnMerge = func(ctx context.Context, task core.Task, _ core.Actor) error {
		return d.MergeApprovedTaskAutomatically(ctx, task)
	}
	server.OnGateMerge = d.MergeAtGate
	response := failureRequest(t, server, http.MethodPost, "/v1/tasks/"+task.ID+"/merge", "")
	body, ok := core.ParseRefusalBody(response.Body.Bytes())
	var reasons []string
	events, err := base.ListEvents(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Kind == "merge.failed" {
			var payload struct {
				Reason string `json:"reason_code"`
			}
			_ = json.Unmarshal(event.Payload, &payload)
			reasons = append(reasons, payload.Reason)
		}
	}
	return response.Code, body, ok, reasons, response.Header().Get(refusalErrorCodeHeader)
}

// The merge route answers each cause the review named with its typed
// refusal, its 409, its next step, and the real task ID, through the real
// dispatcher; an uncertain merge keeps the reason it records
// (req-refusal-next-step AC-1.1, AC-1.3, AC-1.5).
func TestMergeRouteRefusalsThroughTheDispatcher(t *testing.T) {
	approved := core.Task{State: core.TaskApproved, ApprovedHeadSHA: "approved-head", ReviewedHeadSHA: "approved-head"}
	stale := approved
	stale.ApprovalStale = true
	gated := approved
	gated.MergeApproval = true
	gateTask := core.Task{State: core.TaskQueued}
	cases := []mergeRouteCase{
		{name: "not approved", task: gateTask, views: []func() (githubtrigger.PullRequest, error){openPR("approved-head", "MERGEABLE")}, code: dispatch.MergeNotApprovedCode, actor: core.RefusalOperator},
		{name: "stale approval of a merged pull request", task: stale, views: []func() (githubtrigger.PullRequest, error){mergedPR("approved-head", "merge-commit")}, code: dispatch.MergeStaleReconciliationCode, actor: core.RefusalOperator},
		{name: "merged at another head", task: approved, views: []func() (githubtrigger.PullRequest, error){mergedPR("outside-head", "merge-commit")}, code: dispatch.MergeMergedHeadMismatchCode, actor: core.RefusalOperator},
		{name: "head changed, review started", task: approved, views: []func() (githubtrigger.PullRequest, error){openPR("new-head", "MERGEABLE")}, code: dispatch.MergeHeadChangedCode, actor: core.RefusalFactory},
		{name: "conflict fix started", task: gated, views: []func() (githubtrigger.PullRequest, error){openPR("approved-head", "CONFLICTING")}, code: dispatch.MergeFixDispatchedCode, actor: core.RefusalFactory, approver: true},
		// A failed merge request and the one read that settles it.
		{name: "request failed, read failed", task: approved, views: []func() (githubtrigger.PullRequest, error){openPR("approved-head", "MERGEABLE"), failedRead}, request: errors.New("gateway timeout"),
			code: dispatch.MergeConfirmationUnreadCode, actor: core.RefusalOperator, reason: "merge_unconfirmed"},
		{name: "request failed, not merged", task: approved, views: []func() (githubtrigger.PullRequest, error){openPR("approved-head", "MERGEABLE"), openPR("approved-head", "MERGEABLE")}, request: errors.New("gateway timeout"),
			code: dispatch.MergeUnconfirmedCode, actor: core.RefusalOperator, reason: "merge_unconfirmed"},
		{name: "request failed, merged at another head", task: approved, views: []func() (githubtrigger.PullRequest, error){openPR("approved-head", "MERGEABLE"), mergedPR("other-head", "merge-commit")}, request: errors.New("gateway timeout"),
			code: dispatch.MergeMergedHeadMismatchCode, actor: core.RefusalOperator, reason: "merge_verification_failed"},
		{name: "request failed, no merge commit", task: approved, views: []func() (githubtrigger.PullRequest, error){openPR("approved-head", "MERGEABLE"), mergedPR("approved-head", "")}, request: errors.New("gateway timeout"),
			code: dispatch.MergeCommitMissingCode, actor: core.RefusalOperator, reason: "merge_verification_failed"},
	}
	gateTaskAtMerge := core.Task{State: core.TaskAwaiting, GateKind: core.GateKindMergeApproval, MergeApproval: true, ReviewedHeadSHA: "approved-head"}
	cases = append(cases,
		// The one-act gate merge: GitHub accepted the request, then the read
		// names another head or no merge commit.
		mergeRouteCase{name: "gate merged at another head", task: gateTaskAtMerge, gate: true, views: []func() (githubtrigger.PullRequest, error){openPR("approved-head", "MERGEABLE"), mergedPR("other-head", "merge-commit")},
			code: dispatch.MergeMergedHeadMismatchCode, actor: core.RefusalOperator, reason: "merge_verification_failed"},
		mergeRouteCase{name: "gate merged with no merge commit", task: gateTaskAtMerge, gate: true, views: []func() (githubtrigger.PullRequest, error){openPR("approved-head", "MERGEABLE"), mergedPR("approved-head", "")},
			code: dispatch.MergeCommitMissingCode, actor: core.RefusalOperator, reason: "merge_verification_failed"},
	)
	messages := map[string]string{}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, body, ok, reasons, header := runMergeRoute(t, tc)
			if status != http.StatusConflict || !ok || body.Error != tc.code || header != tc.code || body.NextStep.Actor != tc.actor {
				t.Fatalf("status=%d ok=%v body=%+v header=%q", status, ok, body, header)
			}
			if tc.actor == core.RefusalOperator && body.NextStep.Command != "conveyor task status merge-route" {
				t.Fatalf("step = %+v, want the status read of the real task", body.NextStep)
			}
			for _, leak := range []string{"acme/app#12", "approved-head", "outside-head", "gateway timeout", "bad gateway"} {
				if strings.Contains(body.Message, leak) {
					t.Fatalf("message %q prints diagnostic %q", body.Message, leak)
				}
			}
			if tc.reason != "" {
				// Uncertain merges record the same reason as before, and none
				// says that Conveyor recorded the merge.
				if len(reasons) != 1 || reasons[0] != tc.reason || body.Unchanged != "Conveyor did not record the merge." || strings.Contains(body.Message, "accepted") {
					t.Fatalf("reasons=%v body=%+v", reasons, body)
				}
				if other, seen := messages[body.Message]; seen && !tc.gate {
					t.Fatalf("%s and %s share one message", tc.name, other)
				}
				messages[body.Message] = tc.name
			}
			logRefusalRow(t, "route "+tc.name, body)
		})
	}
}

// routeIdentityStore names the approving person, so a gated task's merge
// resolves its author.
type routeIdentityStore struct{ store.Store }

func (s routeIdentityStore) GetCallerIdentity(context.Context, string, string) (core.CallerIdentity, error) {
	return core.CallerIdentity{ID: "usr-approver", DisplayName: "Approving Operator", Email: "approver@example.com"}, nil
}

func (s routeIdentityStore) AuthorizeWorkspace(_ context.Context, userID, _ string, capability core.Capability) (bool, error) {
	return userID != "" && capability == core.CapabilityOperateGates, nil
}

func (s routeIdentityStore) AuthorizeWorkspaceUsers(_ context.Context, userIDs []string, _ string, capability core.Capability) (map[string]bool, error) {
	out := make(map[string]bool, len(userIDs))
	for _, userID := range userIDs {
		out[userID] = userID != "" && capability == core.CapabilityOperateGates
	}
	return out, nil
}
