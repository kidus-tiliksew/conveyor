package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/pack"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/testimage"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

const (
	evidenceTask      = "evidence-target"
	evidenceOtherTask = "evidence-other"
	evidenceHead      = "evidence-head"
	evidenceBase      = "evidence-base"
	evidenceOwner     = "owner-token"
	evidenceOutsider  = "outsider-token"
	evidenceExecutor  = "executor-token"
)

// TestReviewEvidenceSource follows two screenshots to the review seat, the
// task activity read, and the accepted verdict: one from the operator upload,
// and one that the implementer uploads under its live claim. Files from every
// other source are uploaded in the same run, and none of them reaches any of
// the three reads
// (req-review-gates-evidence REQ-7; component-artifacts; component-review).
func TestReviewEvidenceSource(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st, dispatcher, handler := newReviewEvidenceServer(t, ctx)
	implementOrder := evidenceTask + "-implement"

	mcpToolText(t, handler, evidenceOwner, "claim_work_order", map[string]any{
		"workspace_id": "demo", "work_order_id": implementOrder, "session_id": "implement-session",
		"client_token": "implement-secret", "agent": "claude-code", "model": "implement-model",
	})

	upload := func(token, taskID string, role core.ArtifactRole, contentType string, content []byte) *httptest.ResponseRecorder {
		t.Helper()
		request := artifactUploadRequest(t, taskID, role, "proof", contentType, content)
		request.Header.Del("Authorization")
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}

	proof := testimage.PNG("evidence source: target proof")
	proofID := contentHash(proof)
	requireStoredUpload(t, ctx, st, upload(evidenceOwner, evidenceTask, core.ArtifactRoleVerificationEvidence, "image/png", proof),
		evidenceTask, core.ArtifactRoleVerificationEvidence, proof)

	claimProof := testimage.PNG("evidence source: claim proof")
	claimProofID := contentHash(claimProof)
	claimUpload := map[string]any{"workspace_id": "demo", "work_order_id": implementOrder, "session_id": "implement-session", "upload_id": "claim-proof"}
	mcpToolText(t, handler, evidenceOwner, "upload_implementer_evidence", evidenceArgs(claimUpload, map[string]any{
		"index": 0, "content": base64.StdEncoding.EncodeToString(claimProof), "content_type": "image/png",
	}))
	mcpToolText(t, handler, evidenceOwner, "upload_implementer_evidence", evidenceArgs(claimUpload, map[string]any{
		"finalize": map[string]any{"name": "claim-proof.png", "content_type": "image/png", "size_bytes": len(claimProof), "sha256": claimProofID},
	}))
	proofIDs := []string{proofID, claimProofID}
	slices.Sort(proofIDs)

	// Every case has its own bytes, so its content hash names it alone.
	cases := []struct {
		name        string
		token       string
		taskID      string
		role        core.ArtifactRole
		contentType string
		content     []byte
		status      int
		errorText   string
		challenge   bool
	}{
		{name: "no credential", taskID: evidenceTask, role: core.ArtifactRoleVerificationEvidence, contentType: "image/png",
			content: testimage.PNG("evidence source: no credential"), status: http.StatusUnauthorized, errorText: "unauthorized", challenge: true},
		{name: "invalid credential", token: "unknown-token", taskID: evidenceTask, role: core.ArtifactRoleVerificationEvidence, contentType: "image/png",
			content: testimage.PNG("evidence source: invalid credential"), status: http.StatusUnauthorized, errorText: "unauthorized", challenge: true},
		{name: "no workspace access", token: evidenceOutsider, taskID: evidenceTask, role: core.ArtifactRoleVerificationEvidence, contentType: "image/png",
			content: testimage.PNG("evidence source: no workspace access"), status: http.StatusNotFound, errorText: "workspace_not_found"},
		{name: "another task", token: evidenceOwner, taskID: evidenceOtherTask, role: core.ArtifactRoleVerificationEvidence, contentType: "image/png",
			content: testimage.PNG("evidence source: another task"), status: http.StatusCreated},
		{name: "task context role", token: evidenceOwner, taskID: evidenceTask, role: core.ArtifactRoleTaskContext, contentType: "image/png",
			content: testimage.PNG("evidence source: task context role"), status: http.StatusCreated},
		{name: "unsupported content type", token: evidenceOwner, taskID: evidenceTask, role: core.ArtifactRoleVerificationEvidence, contentType: "image/gif",
			content: testimage.GIF("evidence source: unsupported content type"), status: http.StatusBadRequest, errorText: "unsupported"},
	}
	caseNames := map[string]string{}
	storedIDs := slices.Clone(proofIDs)
	contextID := ""
	for _, tc := range cases {
		id := contentHash(tc.content)
		if prior, repeated := caseNames[id]; repeated || slices.Contains(proofIDs, id) {
			t.Fatalf("case %q repeats the bytes of %q", tc.name, prior)
		}
		caseNames[id] = tc.name
		if tc.role == core.ArtifactRoleTaskContext {
			contextID = id
		}
		t.Run(tc.name, func(t *testing.T) {
			response := upload(tc.token, tc.taskID, tc.role, tc.contentType, tc.content)
			if tc.status == http.StatusCreated {
				requireStoredUpload(t, ctx, st, response, tc.taskID, tc.role, tc.content)
				return
			}
			if response.Code != tc.status || !strings.Contains(response.Body.String(), tc.errorText) {
				t.Errorf("status=%d body=%s, want %d with %q", response.Code, response.Body, tc.status, tc.errorText)
			}
			if challenge := response.Header().Get("WWW-Authenticate"); tc.challenge && challenge != "Bearer" {
				t.Errorf("WWW-Authenticate=%q, want Bearer", challenge)
			}
			if _, stored, err := st.GetArtifact(ctx, id); !errors.Is(err, store.ErrNotFound) || len(stored) != 0 {
				t.Errorf("refused upload stored %d bytes, err=%v, want ErrNotFound", len(stored), err)
			}
		})
		if tc.status == http.StatusCreated {
			storedIDs = append(storedIDs, id)
		}
	}
	inventory, err := st.ListArtifacts(ctx)
	requireOKHTTP(t, err)
	inventoryIDs := artifactIDs(inventory)
	slices.Sort(inventoryIDs)
	slices.Sort(storedIDs)
	if !slices.Equal(inventoryIDs, storedIDs) {
		t.Errorf("stored artifacts=%v, want exactly the accepted uploads %v", inventoryIDs, storedIDs)
	}

	mcpToolText(t, handler, evidenceOwner, "submit_for_review", map[string]any{
		"workspace_id": "demo", "work_order_id": implementOrder, "session_id": "implement-session", "head_sha": evidenceHead,
	})
	// The factory's own queue opens the review round, not a person or session.
	requireOKHTTP(t, dispatcher.DispatchNow(ctx, evidenceTask))
	reviewOrder := queuedReviewOrder(t, handler)
	mcpToolText(t, handler, evidenceOwner, "claim_work_order", map[string]any{
		"workspace_id": "demo", "work_order_id": reviewOrder, "session_id": "review-session",
		"client_token": "review-secret", "agent": "codex", "model": "review-model",
	})

	requireOnlyProof := func(read string, got []string) {
		t.Helper()
		got = slices.Sorted(slices.Values(got))
		if slices.Equal(got, proofIDs) {
			return
		}
		for source, id := range map[string]string{"operator upload": proofID, "claim upload": claimProofID} {
			if !slices.Contains(got, id) {
				t.Errorf("%s: missing the %s %s", read, source, id)
			}
		}
		for _, id := range got {
			if name, ok := caseNames[id]; ok {
				t.Errorf("%s: extra evidence %s from case %q", read, id, name)
			}
		}
		t.Errorf("%s: evidence=%v, want exactly %v", read, got, proofIDs)
	}

	var contract struct {
		VerificationEvidence []core.Artifact `json:"verification_evidence"`
	}
	requireOKHTTP(t, json.Unmarshal([]byte(mcpToolText(t, handler, evidenceOwner, "get_work_order", map[string]any{
		"workspace_id": "demo", "work_order_id": reviewOrder, "session_id": "review-session",
	})), &contract))
	requireOnlyProof("review order verification_evidence", artifactIDs(contract.VerificationEvidence))

	request := httptest.NewRequest(http.MethodGet, "/v1/tasks/"+evidenceTask+"/activity?workspace_id=demo", nil)
	request.Header.Set("Authorization", "Bearer "+evidenceOwner)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("activity status=%d body=%s", response.Code, response.Body)
	}
	var activity struct {
		Attachments          []core.Artifact `json:"attachments"`
		VerificationEvidence []core.Artifact `json:"verification_evidence"`
	}
	requireOKHTTP(t, json.Unmarshal(response.Body.Bytes(), &activity))
	requireOnlyProof("task activity verification_evidence", artifactIDs(activity.VerificationEvidence))
	if got := artifactIDs(activity.Attachments); !slices.Equal(got, []string{contextID}) {
		t.Errorf("task activity attachments=%v, want exactly the task context upload %s", got, contextID)
	}

	mcpToolText(t, handler, evidenceOwner, "submit_review_verdict", map[string]any{
		"workspace_id": "demo", "work_order_id": reviewOrder, "session_id": "review-session",
		"verdict": "approve", "reason_code": "approved", "summary": "The screenshot shows the change.",
		"requirement_citations":  map[string]any{"applicable": false, "cited_ids": []string{}, "unknown_ids": []string{}, "unserved_ids": []string{}, "conflicts": []string{}},
		"done_criteria_coverage": map[string]any{"applicable": false, "summary": "no plan", "satisfied": []string{}, "unsatisfied": []string{}, "unverified": []string{}, "conflicts": []string{}},
		"governance_assessment":  map[string]any{"design_applicable": false, "decision_citable": false, "cited_ids": []string{}, "unknown_ids": []string{}, "ungoverned_ids": []string{}, "superseded_ids": []string{}, "conflicts": []string{}},
	})
	requireOnlyProof("accepted verdict evidence_ids", acceptedVerdictEvidence(t, ctx, st, reviewOrder))
}

// newReviewEvidenceServer seeds two tasks and one pending implement order, and
// serves them behind a workspace registry with an operator, an executor, and
// one outsider.
func newReviewEvidenceServer(t *testing.T, ctx context.Context) (store.Store, *dispatch.Dispatcher, http.Handler) {
	t.Helper()
	return newReviewEvidenceServerOn(t, ctx, store.NewMemory())
}

func newReviewEvidenceServerOn(t *testing.T, ctx context.Context, st store.Store) (store.Store, *dispatch.Dispatcher, http.Handler) {
	t.Helper()
	oneSeat := config.PolicyContract{MaxBounces: 2, Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)}}
	for _, id := range []string{evidenceTask, evidenceOtherTask} {
		requireOKHTTP(t, st.CreateTask(ctx, core.Task{
			ID: id, Workspace: "demo", Repo: "app", Title: id, Branch: "conveyor/task-" + id, BaseBranch: "main",
			State: core.TaskRunning, NextStage: core.StageImplement, PolicyVersion: 1, SetupContract: oneSeat, MergeApproval: true, CreatedAt: time.Now(),
		}))
	}
	job := core.Job{ID: evidenceTask + "-implement", TaskID: evidenceTask, Stage: core.StageImplement, State: core.JobPending}
	requireOKHTTP(t, st.CreateJob(ctx, job))
	requireOKHTTP(t, storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: evidenceTask, JobID: job.ID, Stage: core.StageImplement}))

	cfg := &config.Config{
		Workspace: "demo", MaxBounces: 2,
		Repos: []config.Repo{{Name: "app", URL: "https://github.com/acme/app.git", GitHub: "acme/app", Base: "main"}},
		Routing: config.Routing{Stages: map[string]config.StageRoute{
			"implement": {Execution: config.ExecutionMCP, Timeout: time.Hour},
			"review":    {Execution: config.ExecutionMCP, Timeout: time.Hour},
		}},
	}
	provideConfig := func(context.Context) (*config.Config, error) { return cfg, nil }
	bundle, err := pack.Load("../../pack")
	requireOKHTTP(t, err)
	dispatcher := dispatch.New(st, cfg, nil)
	dispatcher.DisableMemoryQueueForTest()

	members := &membershipFixture{
		workspaces: []core.Workspace{{ID: "demo", Name: "Demo"}},
		roles:      map[string]map[string]core.WorkspaceRole{"owner": {"demo": core.WorkspaceRoleOperator}, "executor": {"demo": core.WorkspaceRoleExecutor}},
	}
	server := NewServer(st)
	server.Workspace = "demo"
	server.Workspaces, server.Memberships = members, members
	server.Credentials = staticCredentialVerifier{
		evidenceOwner:    {ID: "owner-pat", OwnerUserID: "owner", Kind: core.CredentialUser},
		evidenceExecutor: {ID: "executor-pat", OwnerUserID: "executor", Kind: core.CredentialUser},
		evidenceOutsider: {ID: "outsider-pat", OwnerUserID: "outsider", Kind: core.CredentialUser},
	}
	server.WorkOrders = &workorder.Service{
		Store: st, Pack: bundle, Dispatcher: dispatcher, PublicURL: "https://conveyor.example", ConfigProvider: provideConfig,
		DiscoverDocumentationPolicy: func(_ context.Context, _, revision string) githubtrigger.DocumentationPolicyDiscovery {
			return githubtrigger.DocumentationPolicyDiscovery{Revision: revision, State: "absent"}
		},
		SubmissionPR: func(_ context.Context, _, branch string) (githubtrigger.SubmissionPullRequest, error) {
			pr := githubtrigger.SubmissionPullRequest{Number: 7, URL: "https://github.com/acme/app/pull/7"}
			pr.Head.SHA, pr.Head.Ref = evidenceHead, branch
			pr.Base.SHA, pr.Base.Ref = evidenceBase, "main"
			return pr, nil
		},
		SubmissionChangedPaths: func(context.Context, *config.Config, core.Task) ([]string, error) {
			return []string{"internal/change.go"}, nil
		},
		ReconcileSubmissionPR: func(context.Context, string, githubtrigger.SubmissionPullRequest, string) error { return nil },
		SubmissionPRWait:      func(context.Context, time.Duration) error { return nil },
		ReviewDiffBetween:     func(context.Context, string, string, string) (string, error) { return "diff", nil },
		ReviewPRDescription:   func(context.Context, string, string) (string, error) { return "description", nil },
	}
	return st, dispatcher, server.Handler()
}

// evidenceArgs returns base with every entry of extra added.
func evidenceArgs(base, extra map[string]any) map[string]any {
	args := maps.Clone(base)
	maps.Copy(args, extra)
	return args
}

func contentHash(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

func artifactIDs(artifacts []core.Artifact) []string {
	ids := make([]string, 0, len(artifacts))
	for _, artifact := range artifacts {
		ids = append(ids, artifact.ID)
	}
	return ids
}

// requireStoredUpload checks that an accepted upload returned and stored the
// artifact that its bytes, task, and role name.
func requireStoredUpload(t *testing.T, ctx context.Context, st store.Store, response *httptest.ResponseRecorder, taskID string, role core.ArtifactRole, content []byte) {
	t.Helper()
	if response.Code != http.StatusCreated {
		t.Fatalf("upload status=%d body=%s, want 201", response.Code, response.Body)
	}
	var returned core.Artifact
	requireOKHTTP(t, json.Unmarshal(response.Body.Bytes(), &returned))
	stored, storedContent, err := st.GetArtifact(ctx, contentHash(content))
	requireOKHTTP(t, err)
	for source, artifact := range map[string]core.Artifact{"returned": returned, "stored": stored} {
		if artifact.ID != contentHash(content) || artifact.TaskID != taskID || artifact.Role != role {
			t.Errorf("%s artifact id=%s task=%s role=%s, want %s %s %s", source, artifact.ID, artifact.TaskID, artifact.Role, contentHash(content), taskID, role)
		}
	}
	if !slices.Equal(storedContent, content) {
		t.Errorf("stored %d bytes that differ from the %d uploaded", len(storedContent), len(content))
	}
}

// queuedReviewOrder returns the one review order that the submission opened.
func queuedReviewOrder(t *testing.T, handler http.Handler) string {
	t.Helper()
	text := mcpToolText(t, handler, evidenceOwner, "list_work_orders", map[string]any{"workspace_id": "demo", "stage": "review", "state": "queued"})
	var page struct {
		Items []core.WorkOrder `json:"items"`
	}
	requireOKHTTP(t, json.Unmarshal([]byte(text), &page))
	if len(page.Items) != 1 || page.Items[0].TaskID != evidenceTask || page.Items[0].Stage != core.StageReview {
		t.Fatalf("queued review orders=%s, want one for %s", text, evidenceTask)
	}
	return page.Items[0].ID
}

// acceptedVerdictEvidence decodes the evidence IDs that the one persisted
// approval of the review order recorded.
func acceptedVerdictEvidence(t *testing.T, ctx context.Context, st store.Store, reviewOrder string) []string {
	t.Helper()
	events, err := st.ListEvents(ctx, evidenceTask)
	requireOKHTTP(t, err)
	var recorded []core.Event
	for _, event := range events {
		if event.Kind == "review.completed" {
			recorded = append(recorded, event)
		}
	}
	if len(recorded) != 1 || recorded[0].TaskID != evidenceTask {
		t.Fatalf("review.completed events=%+v, want one for %s", recorded, evidenceTask)
	}
	var verdict struct {
		ReviewWorkOrderID string   `json:"review_work_order_id"`
		Verdict           string   `json:"verdict"`
		ReviewedCommitSHA string   `json:"reviewed_commit_sha"`
		EvidenceIDs       []string `json:"evidence_ids"`
	}
	requireOKHTTP(t, json.Unmarshal(recorded[0].Payload, &verdict))
	if verdict.ReviewWorkOrderID != reviewOrder || verdict.Verdict != "approve" || verdict.ReviewedCommitSHA != evidenceHead {
		t.Fatalf("verdict=%s, want approve of %s by %s", recorded[0].Payload, evidenceHead, reviewOrder)
	}
	return verdict.EvidenceIDs
}
