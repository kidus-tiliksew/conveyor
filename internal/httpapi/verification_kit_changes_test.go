package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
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
