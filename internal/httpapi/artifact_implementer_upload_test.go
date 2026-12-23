package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/testimage"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

const evidenceTool = "upload_implementer_evidence"

// implementerEvidenceHarness serves one workspace and makes claims in it. The
// tests name the tool, its codes, and its messages by hand, so a changed
// production value has something to disagree with.
type implementerEvidenceHarness struct {
	t       *testing.T
	ctx     context.Context
	st      store.Store
	handler http.Handler
	orders  int
}

func newImplementerEvidenceHarness(t *testing.T) *implementerEvidenceHarness {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st, _, handler := newReviewEvidenceServer(t, ctx)
	return &implementerEvidenceHarness{t: t, ctx: ctx, st: st, handler: handler}
}

// evidenceOrder is one claimed order and the session that claimed it.
type evidenceOrder struct {
	h                       *implementerEvidenceHarness
	id, task, session, user string
}

func (h *implementerEvidenceHarness) claim(t *testing.T, stage core.Stage, owner string, lease, timeout time.Duration) evidenceOrder {
	t.Helper()
	h.orders++
	task := fmt.Sprintf("evidence-%s-%d", stage, h.orders)
	id := task + "-" + string(stage) + "-1"
	requireOKHTTP(t, h.st.CreateTask(h.ctx, core.Task{ID: task, Workspace: "demo", Repo: "app", Title: task, Branch: "conveyor/task-" + task, BaseBranch: "main",
		State: core.TaskRunning, NextStage: stage, PolicyVersion: 1, ReviewedHeadSHA: evidenceHead, CreatedAt: time.Now(),
		SetupContract: config.PolicyContract{MaxBounces: 2, VerifyStage: stage == core.StageVerify, Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)}}}))
	requireOKHTTP(t, h.st.CreateJob(h.ctx, core.Job{ID: id, TaskID: task, Stage: stage, State: core.JobPending}))
	order := core.WorkOrder{ID: id, TaskID: task, JobID: id, Stage: stage}
	if stage == core.StageVerify {
		order.HeadSHA = evidenceHead
	}
	if stage == core.StageReview {
		order.ReviewRound, order.ReviewSeat = 1, 1
		order.ServedRequirementSnapshot = []core.ServedRequirementContext{}
		order.GovernanceSnapshot = &core.GovernanceSnapshot{Designs: []core.GovernanceDesignContext{}, Decisions: []core.Decision{}, PendingDesignProposals: []core.PendingSystemDesignProposal{}}
	}
	requireOKHTTP(t, storetest.For(h.st).CreateWorkOrder(h.ctx, order))
	_, err := storetest.For(h.st).ClaimWorkOrder(h.ctx, id, core.WorkOrderClaim{SessionID: id + "-session", ClientToken: id + "-secret", OwnerUserID: owner,
		ClaimantID: core.TaskRunClaimantID(owner), Lease: lease, ExecutionTimeout: timeout})
	requireOKHTTP(t, err)
	return evidenceOrder{h: h, id: id, task: task, session: id + "-session", user: owner}
}

func (h *implementerEvidenceHarness) implement(t *testing.T) evidenceOrder {
	t.Helper()
	return h.claim(t, core.StageImplement, "owner", time.Hour, time.Hour)
}

func (o evidenceOrder) args(uploadID string, extra map[string]any) map[string]any {
	return evidenceArgs(map[string]any{"workspace_id": "demo", "work_order_id": o.id, "session_id": o.session, "upload_id": uploadID}, extra)
}

func (o evidenceOrder) chunk(uploadID string, index int, content []byte, extra map[string]any) map[string]any {
	args := o.args(uploadID, map[string]any{"index": index, "content": base64.StdEncoding.EncodeToString(content)})
	maps.Copy(args, extra)
	return args
}

func evidenceFinal(name, contentType string, content []byte) map[string]any {
	return map[string]any{"name": name, "content_type": contentType, "size_bytes": len(content), "sha256": contentHash(content)}
}

func (o evidenceOrder) finalize(uploadID string, final map[string]any) map[string]any {
	return o.args(uploadID, map[string]any{"finalize": final})
}

// upload sends content in chunks of at most 3 MiB, checks each reply, and
// returns the artifact that finalize answers.
func (o evidenceOrder) upload(t *testing.T, uploadID, name, contentType string, content []byte) core.Artifact {
	t.Helper()
	received := 0
	for index := 0; received < len(content); index++ {
		part := content[received:min(received+3<<20, len(content))]
		extra := map[string]any{}
		if index == 0 {
			extra = map[string]any{"content_type": contentType, "size_bytes": len(content)}
		}
		received += len(part)
		text := mcpToolText(t, o.h.handler, evidenceOwner, evidenceTool, o.chunk(uploadID, index, part, extra))
		if want := fmt.Sprintf(`{"upload_id":%q,"next_index":%d,"received_bytes":%d}`, uploadID, index+1, received); text != want {
			t.Fatalf("chunk %d reply=%s, want %s", index, text, want)
		}
	}
	var artifact core.Artifact
	requireOKHTTP(t, json.Unmarshal([]byte(mcpToolText(t, o.h.handler, evidenceOwner, evidenceTool, o.finalize(uploadID, evidenceFinal(name, contentType, content)))), &artifact))
	return artifact
}

type evidenceAnswer struct {
	text       string
	structured core.RefusalBody
	isError    bool
}

func (h *implementerEvidenceHarness) call(t *testing.T, token string, args map[string]any) evidenceAnswer {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": evidenceTool, "arguments": args}})
	requireOKHTTP(t, err)
	request := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(payload))
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	h.handler.ServeHTTP(response, request)
	var envelope struct {
		Error  *rpcError `json:"error"`
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			Structured core.RefusalBody `json:"structuredContent"`
			IsError    bool             `json:"isError"`
		} `json:"result"`
	}
	requireOKHTTP(t, json.Unmarshal(response.Body.Bytes(), &envelope))
	if response.Code != http.StatusOK || envelope.Error != nil || len(envelope.Result.Content) != 1 {
		t.Fatalf("status=%d body=%s", response.Code, response.Body)
	}
	return evidenceAnswer{envelope.Result.Content[0].Text, envelope.Result.Structured, envelope.Result.IsError}
}

// evidenceSnapshot is every artifact link and staging row of one workspace.
func (h *implementerEvidenceHarness) snapshot(t *testing.T, workspace string) []string {
	t.Helper()
	artifacts, err := h.st.ListArtifacts(store.WithWorkspace(h.ctx, workspace))
	requireOKHTTP(t, err)
	rows := []string{}
	for _, artifact := range artifacts {
		rows = append(rows, artifact.ID+"|"+artifact.TaskID+"|"+string(artifact.Role))
	}
	slices.Sort(rows)
	return append(rows, store.ImplementerUploadStagingForTest(h.st, workspace)...)
}

// evidenceBytes states what one refused call could wrongly store. sent holds
// the bytes that the call sends, and the bytes that it would publish together
// with the chunks before it: no workspace may hold a file of them, before or
// after the call. kept holds the files that exist before the call: their bytes
// and links must stay the same. A call with nothing in sent says why in none.
type evidenceBytes struct {
	sent, kept [][]byte
	none       string
}

// file reads the file of content by its own digest, linked or not, and the
// links that name it. It returns "" when workspace holds no such file.
func (h *implementerEvidenceHarness) file(t *testing.T, workspace string, content []byte) string {
	t.Helper()
	ctx, id := store.WithWorkspace(h.ctx, workspace), contentHash(content)
	artifact, stored, err := h.st.GetArtifact(ctx, id)
	if errors.Is(err, store.ErrNotFound) && len(stored) == 0 {
		return ""
	}
	requireOKHTTP(t, err)
	artifacts, err := h.st.ListArtifacts(ctx)
	requireOKHTTP(t, err)
	links := []string{}
	for _, link := range artifacts {
		if link.ID == id {
			links = append(links, link.TaskID+"|"+string(link.Role))
		}
	}
	slices.Sort(links)
	return fmt.Sprintf("file %s of %d bytes with hash %s, %s, %s, links %q", id, len(stored), contentHash(stored), artifact.Name, artifact.ContentType, links)
}

var evidenceWorkspaces = []string{"demo", "other"}

// requireRefused publishes a control file, sends args, and requires the exact
// refusal. It then looks up the bytes of the call by their own digest in both
// workspaces, and requires unchanged links and staging there.
func (h *implementerEvidenceHarness) requireRefused(t *testing.T, token string, args map[string]any, code, message string, about evidenceBytes) {
	t.Helper()
	if (len(about.sent) == 0) != (about.none != "") {
		t.Fatalf("the case must name the bytes of its call or say why there are none: %d byte strings, reason %q", len(about.sent), about.none)
	}
	control := testimage.PNG("control of " + t.Name() + fmt.Sprint(h.orders))
	h.implement(t).upload(t, "control", "control.png", "image/png", control)
	if _, stored, err := h.st.GetArtifact(h.ctx, contentHash(control)); err != nil || !bytes.Equal(stored, control) {
		t.Fatalf("control file: %d bytes err=%v", len(stored), err)
	}
	about.kept = append([][]byte{control}, about.kept...)
	before, files := map[string][]string{}, map[string]string{}
	for _, workspace := range evidenceWorkspaces {
		before[workspace] = h.snapshot(t, workspace)
		for _, content := range about.sent {
			if found := h.file(t, workspace, content); found != "" {
				t.Fatalf("workspace %s holds the bytes of the call before the call: %s", workspace, found)
			}
		}
		for _, content := range about.kept {
			files[workspace+contentHash(content)] = h.file(t, workspace, content)
		}
	}
	for _, content := range about.kept {
		if files["demo"+contentHash(content)] == "" {
			t.Fatalf("file %s does not exist before the call", contentHash(content))
		}
	}

	answer := h.call(t, token, args)
	if !answer.isError || answer.structured.Error != code || answer.structured.Message != message {
		t.Fatalf("answer isError=%v code=%q message=%q text=%q, want %s %q", answer.isError, answer.structured.Error, answer.structured.Message, answer.text, code, message)
	}
	if answer.structured.Unchanged != "This request changed nothing." || answer.structured.NextStep == nil || strings.TrimSpace(answer.structured.NextStep.Text) == "" {
		t.Fatalf("refusal=%+v, want the unchanged text and a next step", answer.structured)
	}
	if !strings.Contains(answer.text, code) || !strings.Contains(answer.text, message) || strings.Contains(answer.text, "unknown tool") {
		t.Fatalf("refusal text=%q", answer.text)
	}
	for _, workspace := range evidenceWorkspaces {
		for _, content := range about.sent {
			if found := h.file(t, workspace, content); found != "" {
				t.Fatalf("the refused call left its bytes in workspace %s: %s", workspace, found)
			}
		}
		for _, content := range about.kept {
			if found := h.file(t, workspace, content); found != files[workspace+contentHash(content)] {
				t.Fatalf("the refused call changed a stored file in workspace %s:\nbefore=%s\nafter=%s", workspace, files[workspace+contentHash(content)], found)
			}
		}
	}
	for _, workspace := range evidenceWorkspaces {
		if after := h.snapshot(t, workspace); !slices.Equal(after, before[workspace]) {
			t.Fatalf("the refused call changed the links or the staging of workspace %s:\nbefore=%v\nafter=%v", workspace, before[workspace], after)
		}
	}
}

// requireStatedBytes compares what a case states with the calls it makes, so a
// row cannot name other bytes than it sends. The bytes of a call are its own
// chunk, and the accepted chunks of its upload with that chunk behind them.
func requireStatedBytes(t *testing.T, setup []map[string]any, refused map[string]any, about evidenceBytes) {
	t.Helper()
	content := func(args map[string]any) []byte {
		encoded, _ := args["content"].(string)
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return nil
		}
		return decoded
	}
	var chunks [][]byte
	for _, args := range setup {
		if args["upload_id"] != refused["upload_id"] {
			continue
		}
		if _, final := args["finalize"]; final {
			chunks = nil
		} else if args["index"] == len(chunks) {
			chunks = append(chunks, content(args))
		}
	}
	joined := bytes.Join(chunks, nil)
	var want [][]byte
	if own := content(refused); len(own) > 0 {
		want = append(want, own)
		if index, ok := refused["index"].(int); ok && index >= len(chunks) && len(joined) > 0 {
			want = append(want, append(slices.Clone(joined), own...))
		}
	} else if len(joined) > 0 {
		want = append(want, joined)
	}
	if len(want) == 0 && about.none == "" {
		t.Fatal("the call has no bytes, and the case does not say so")
	}
	for _, content := range want {
		if !slices.ContainsFunc(about.sent, func(stated []byte) bool { return bytes.Equal(stated, content) }) {
			t.Fatalf("the call can store %d bytes with hash %s that the case does not name", len(content), contentHash(content))
		}
	}
}

// largeRecording returns an MP4 of exactly size bytes.
func largeRecording(size int) []byte {
	return testimage.MP4(strings.Repeat("r", size-len(testimage.MP4("x"))+1))
}

// paddedPNG returns a complete PNG of exactly size bytes.
func paddedPNG(seed string, size int) []byte {
	image := testimage.PNG(seed)
	return append(image, make([]byte, size-len(image))...)
}

// TestImplementerEvidenceDelivery follows a screenshot and a recording over
// 6 MiB from a live implement claim to the review order, the task activity,
// and the reviewer's file read (DEC-268; req-review-gates-evidence REQ-7;
// component-artifacts).
func TestImplementerEvidenceDelivery(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st, dispatcher, handler := newReviewEvidenceServer(t, ctx)
	h := &implementerEvidenceHarness{t: t, ctx: ctx, st: st, handler: handler}
	order := evidenceOrder{h: h, id: evidenceTask + "-implement", task: evidenceTask, session: "implement-session", user: "owner"}
	mcpToolText(t, handler, evidenceOwner, "claim_work_order", map[string]any{"workspace_id": "demo", "work_order_id": order.id, "session_id": order.session,
		"client_token": "implement-secret", "agent": "claude-code", "model": "implement-model"})

	files := map[string][]byte{}
	for _, file := range []struct {
		name, contentType string
		content           []byte
	}{
		{"screenshot.png", "image/png", testimage.PNG("delivery screenshot")},
		{"recording.mp4", "video/mp4", largeRecording(7 << 20)},
	} {
		got := order.upload(t, "upload-"+file.name, file.name, file.contentType, file.content)
		if got.ID != contentHash(file.content) || got.Name != file.name || got.ContentType != file.contentType || got.SizeBytes != int64(len(file.content)) ||
			got.TaskID != evidenceTask || got.Role != core.ArtifactRoleVerificationEvidence || got.Workspace != "demo" || got.CreatedAt.IsZero() {
			t.Fatalf("finalize answered %+v", got)
		}
		files[got.ID] = file.content
	}
	want := slices.Sorted(maps.Keys(files))

	mcpToolText(t, handler, evidenceOwner, "submit_for_review", map[string]any{"workspace_id": "demo", "work_order_id": order.id, "session_id": order.session, "head_sha": evidenceHead})
	requireOKHTTP(t, dispatcher.DispatchNow(ctx, evidenceTask))
	review := queuedReviewOrder(t, handler)
	mcpToolText(t, handler, evidenceOwner, "claim_work_order", map[string]any{"workspace_id": "demo", "work_order_id": review, "session_id": "review-session",
		"client_token": "review-secret", "agent": "codex", "model": "review-model"})

	var contract struct {
		VerificationEvidence []core.Artifact `json:"verification_evidence"`
	}
	requireOKHTTP(t, json.Unmarshal([]byte(mcpToolText(t, handler, evidenceOwner, "get_work_order", map[string]any{"workspace_id": "demo", "work_order_id": review, "session_id": "review-session"})), &contract))
	if got := slices.Sorted(slices.Values(artifactIDs(contract.VerificationEvidence))); !slices.Equal(got, want) {
		t.Fatalf("review order verification_evidence=%v, want exactly %v", got, want)
	}
	request := httptest.NewRequest(http.MethodGet, "/v1/tasks/"+evidenceTask+"/activity?workspace_id=demo", nil)
	request.Header.Set("Authorization", "Bearer "+evidenceOwner)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	var activity struct {
		VerificationEvidence []core.Artifact `json:"verification_evidence"`
	}
	requireOKHTTP(t, json.Unmarshal(response.Body.Bytes(), &activity))
	if got := slices.Sorted(slices.Values(artifactIDs(activity.VerificationEvidence))); response.Code != http.StatusOK || !slices.Equal(got, want) {
		t.Fatalf("task activity status=%d verification_evidence=%v, want exactly %v", response.Code, got, want)
	}
	for id, content := range files {
		var file workorder.ArtifactContent
		requireOKHTTP(t, json.Unmarshal([]byte(mcpToolText(t, handler, evidenceOwner, "read_artifact", map[string]any{"workspace_id": "demo", "work_order_id": review, "session_id": "review-session", "artifact_id": id})), &file))
		read, err := base64.StdEncoding.DecodeString(file.Data)
		if err != nil || !bytes.Equal(read, content) {
			t.Fatalf("read_artifact %s returned %d bytes err=%v, want the %d uploaded", id, len(read), err, len(content))
		}
	}
}

// TestImplementerEvidenceRefusals holds each refused request to its own code
// and message, never the unknown-tool answer, and to an unchanged store.
func TestImplementerEvidenceRefusals(t *testing.T) {
	t.Run("claims", func(t *testing.T) {
		h := newImplementerEvidenceHarness(t)
		stored := func(t *testing.T, o evidenceOrder) core.WorkOrder {
			order, err := h.st.GetWorkOrder(h.ctx, o.id)
			requireOKHTTP(t, err)
			return order
		}
		// other claims an order of a stage that cannot stage a chunk.
		other := func(stage core.Stage) func(*testing.T) evidenceOrder {
			return func(t *testing.T) evidenceOrder { return h.claim(t, stage, "owner", time.Hour, time.Hour) }
		}
		for _, tc := range []struct {
			name, code, message string
			// order claims the order. end then ends the claim of an implement
			// order, after the case staged the chunk of its final request.
			order  func(t *testing.T) evidenceOrder
			end    func(t *testing.T, o evidenceOrder)
			args   func(args map[string]any)
			staged bool
		}{
			{name: "review claim", code: "evidence_review", message: "Review claims cannot upload this evidence.", order: other(core.StageReview)},
			{name: "verify claim", code: "evidence_verify", message: "Verification claims cannot upload this evidence.", order: other(core.StageVerify)},
			{name: "plan claim", code: "evidence_plan", message: "Plan claims cannot upload this evidence.", order: other(core.StageSpec)},
			{name: "risk claim", code: "evidence_risk", message: "Risk claims cannot upload this evidence.", order: other(core.StageRisk)},
			{name: "submitted order", code: "evidence_submitted", message: "The implementer already submitted this order.", order: h.implement, staged: true, end: func(t *testing.T, o evidenceOrder) {
				order := stored(t, o)
				order.State = core.WorkOrderSubmitted
				requireOKHTTP(t, storetest.For(h.st).UpdateWorkOrder(h.ctx, order, core.WorkOrderCmdSubmitForReview))
			}},
			{name: "expired lease", code: "evidence_lease", message: "The claim lease expired.", order: h.implement, staged: true, end: func(t *testing.T, o evidenceOrder) {
				order := stored(t, o)
				order.LeaseExpiresAt = time.Now().UTC().Add(-time.Second)
				requireOKHTTP(t, storetest.For(h.st).UpdateWorkOrder(h.ctx, order))
			}},
			{name: "passed execution deadline", code: "evidence_deadline", message: "The execution deadline passed.", order: h.implement, staged: true, end: func(t *testing.T, o evidenceOrder) {
				order := stored(t, o)
				order.ExecutionDeadline = time.Now().UTC().Add(-time.Second)
				requireOKHTTP(t, storetest.For(h.st).UpdateWorkOrder(h.ctx, order))
			}},
			{name: "released claim", code: "evidence_released", message: "The implementer released this claim.", order: h.implement, staged: true, end: func(t *testing.T, o evidenceOrder) {
				_, err := storetest.For(h.st).ReleaseWorkerClaim(h.ctx, o.id, "", core.WorkOrderRelease{SessionID: o.session, Reason: "stopped", Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased})
				requireOKHTTP(t, err)
			}},
			{name: "foreign session", code: "evidence_session", message: "This session does not hold the claim.", order: h.implement, staged: true,
				args: func(args map[string]any) { args["session_id"] = "foreign-session" }},
			{name: "session of another order", code: "evidence_session", message: "This session does not hold the claim.", order: h.implement, staged: true,
				args: func(args map[string]any) { args["session_id"] = h.implement(t).session }},
			{name: "foreign workspace", code: "workspace_not_found", message: "Conveyor cannot open this workspace.", order: h.implement, staged: true,
				args: func(args map[string]any) { args["workspace_id"] = "other" }},
		} {
			for _, shape := range []string{"chunk", "finalize"} {
				t.Run(tc.name+"/"+shape, func(t *testing.T) {
					o := tc.order(t)
					candidate := testimage.PNG("refused " + tc.name + shape)
					first := o.chunk("refused", 0, candidate, map[string]any{"content_type": "image/png"})
					args, about, setup := first, evidenceBytes{sent: [][]byte{candidate}}, []map[string]any{}
					if shape == "finalize" {
						args = o.finalize("refused", evidenceFinal("refused.png", "image/png", candidate))
						if tc.staged {
							// The final request must have bytes to publish.
							mcpToolText(t, h.handler, evidenceOwner, evidenceTool, first)
							setup = append(setup, first)
						} else {
							about = evidenceBytes{none: "a claim of this stage cannot stage a chunk, so there are no bytes to publish"}
						}
					}
					if tc.end != nil {
						tc.end(t, o)
					}
					if tc.args != nil {
						tc.args(args)
					}
					requireStatedBytes(t, setup, args, about)
					h.requireRefused(t, evidenceOwner, args, tc.code, tc.message, about)
				})
			}
		}

		// An order the caller may not see answers as every claim tool does.
		t.Run("another person's claim stays private", func(t *testing.T) {
			mine, theirs := h.implement(t), h.claim(t, core.StageReview, "executor", time.Hour, time.Hour)
			candidate := testimage.PNG("private claim")
			before := h.snapshot(t, "demo")
			for name, order := range map[string]evidenceOrder{
				"their session":  theirs,
				"my session":     {h: h, id: theirs.id, session: mine.session},
				"unknown order":  {h: h, id: "evidence-missing", session: "nobody"},
				"unknown order2": {h: h, id: "evidence-missing", session: mine.session},
			} {
				got := h.call(t, evidenceOwner, order.chunk("private", 0, candidate, map[string]any{"content_type": "image/png"}))
				want, isError := mcpToolCall(t, h.handler, evidenceOwner, "report_usage", map[string]any{"workspace_id": "demo", "work_order_id": order.id, "session_id": order.session, "tokens_in": 1, "tokens_out": 1})
				if !got.isError || !isError || got.text != want || got.structured.Error != "" {
					t.Errorf("%s: answer=%+v, want the generic answer %q", name, got, want)
				}
			}
			for _, workspace := range evidenceWorkspaces {
				if found := h.file(t, workspace, candidate); found != "" {
					t.Fatalf("a refused call left its bytes in workspace %s: %s", workspace, found)
				}
			}
			if after := h.snapshot(t, "demo"); !slices.Equal(after, before) {
				t.Fatalf("a refused call changed the store: %v→%v", before, after)
			}
			mine.upload(t, "private", "private.png", "image/png", candidate)
			if h.file(t, "demo", candidate) == "" {
				t.Fatal("the accepted upload of the same bytes stored no file")
			}
		})
	})

	// Each upload case sends valid setup calls and then the refused one, and
	// names the bytes that the refused call could store.
	type step = map[string]any
	png := map[string]any{"content_type": "image/png"}
	big := make([]byte, 3<<20)
	sends := func(contents ...[]byte) evidenceBytes { return evidenceBytes{sent: contents} }
	for _, group := range []struct {
		name  string
		cases []evidenceUploadCase
	}{
		{"chunks", []evidenceUploadCase{
			{"unsupported type", "evidence_type", "This file type is not supported.", func(o evidenceOrder, file []byte) ([]step, step, evidenceBytes) {
				gif := testimage.GIF("chunk type")
				return nil, o.chunk("u", 0, gif, step{"content_type": "image/gif"}), sends(gif)
			}},
			{"declared size over the limit", "evidence_limit", "The declared size exceeds the media limit.", func(o evidenceOrder, file []byte) ([]step, step, evidenceBytes) {
				return nil, o.chunk("u", 0, file, step{"content_type": "image/png", "size_bytes": 10<<20 + 1}), sends(file)
			}},
			{"running total over the limit", "evidence_total", "The chunks exceed the media limit.", func(o evidenceOrder, file []byte) ([]step, step, evidenceBytes) {
				return []step{o.chunk("u", 0, big, png), o.chunk("u", 1, big, nil), o.chunk("u", 2, big, nil)}, o.chunk("u", 3, big, nil), sends(big, bytes.Repeat(big, 4))
			}},
			{"no first chunk", "evidence_missing", "The upload lacks a chunk.", func(o evidenceOrder, file []byte) ([]step, step, evidenceBytes) {
				return nil, o.chunk("u", 1, file, nil), sends(file)
			}},
			{"skipped index", "evidence_order", "Send the next chunk in order.", func(o evidenceOrder, file []byte) ([]step, step, evidenceBytes) {
				return []step{o.chunk("u", 0, file[:10], png)}, o.chunk("u", 2, file[10:], nil), sends(file[10:], file)
			}},
			{"changed retry bytes", "evidence_conflict", "This chunk already has different bytes.", func(o evidenceOrder, file []byte) ([]step, step, evidenceBytes) {
				return []step{o.chunk("u", 0, file[:10], png), o.chunk("u", 0, file[:10], png)}, o.chunk("u", 0, file[:11], png), sends(file[:11])
			}},
			{"changed retry declaration", "evidence_conflict", "This chunk already has different bytes.", func(o evidenceOrder, file []byte) ([]step, step, evidenceBytes) {
				return []step{o.chunk("u", 0, file, png)}, o.chunk("u", 0, file, step{"content_type": "image/jpeg"}), sends(file)
			}},
			{"past the declared size", "evidence_overrun", "The chunk exceeds the declared file size.", func(o evidenceOrder, file []byte) ([]step, step, evidenceBytes) {
				return []step{o.chunk("u", 0, file[:10], step{"content_type": "image/png", "size_bytes": 11})}, o.chunk("u", 1, file[10:12], nil), sends(file[10:12], file[:12])
			}},
			{"later chunk of a discarded upload", "evidence_target", "The upload ID does not match.", func(o evidenceOrder, file []byte) ([]step, step, evidenceBytes) {
				return []step{o.chunk("u", 0, file[:10], png), o.chunk("next", 0, file[:5], png)}, o.chunk("u", 1, file[10:], nil), sends(file[10:], file)
			}},
			{"invalid base64", "evidence_base64", "The chunk is not valid base64.", func(o evidenceOrder, file []byte) ([]step, step, evidenceBytes) {
				return nil, o.args("u", step{"index": 0, "content": "not base64!", "content_type": "image/png"}), evidenceBytes{none: "the content does not decode to any bytes"}
			}},
			{"base64 with a line break", "evidence_base64", "The chunk is not valid base64.", func(o evidenceOrder, file []byte) ([]step, step, evidenceBytes) {
				encoded := base64.StdEncoding.EncodeToString(file)
				return nil, o.args("u", step{"index": 0, "content": encoded[:8] + "\n" + encoded[8:], "content_type": "image/png"}), sends(file)
			}},
			{"one byte over 3 MiB", "evidence_chunk", "The chunk exceeds 3 MiB.", func(o evidenceOrder, file []byte) ([]step, step, evidenceBytes) {
				oversized := paddedPNG("oversized chunk", 3<<20+1)
				return nil, o.chunk("u", 0, oversized, png), sends(oversized)
			}},
			{"33rd chunk", "evidence_count", "The upload exceeds 32 chunks.", func(o evidenceOrder, file []byte) ([]step, step, evidenceBytes) {
				setup := []step{o.chunk("u", 0, file[:1], png)}
				for index := 1; index < 32; index++ {
					setup = append(setup, o.chunk("u", index, file[index:index+1], nil))
				}
				return setup, o.chunk("u", 32, file[32:], nil), sends(file[32:], file)
			}},
			{"chunk of a finished upload", "evidence_replay", "This upload already finished with different details.", func(o evidenceOrder, file []byte) ([]step, step, evidenceBytes) {
				done := testimage.PNG("finished before a chunk")
				return []step{o.chunk("u", 0, done, png), o.finalize("u", evidenceFinal("done.png", "image/png", done))}, o.chunk("u", 0, file, png), evidenceBytes{sent: [][]byte{file}, kept: [][]byte{done}}
			}},
		}},
		{"finalize", []evidenceUploadCase{
			{"unsupported type", "evidence_type", "This file type is not supported.", func(o evidenceOrder, file []byte) ([]step, step, evidenceBytes) {
				return []step{o.chunk("u", 0, file, png)}, o.finalize("u", evidenceFinal("a.txt", "text/plain", file)), sends(file)
			}},
			{"size over the limit", "evidence_limit", "The declared size exceeds the media limit.", func(o evidenceOrder, file []byte) ([]step, step, evidenceBytes) {
				return []step{o.chunk("u", 0, file, png)}, o.finalize("u", evidenceArgs(evidenceFinal("a.png", "image/png", file), step{"size_bytes": 10<<20 + 1})), sends(file)
			}},
			{"nothing sent", "evidence_missing", "The upload lacks a chunk.", func(o evidenceOrder, file []byte) ([]step, step, evidenceBytes) {
				return nil, o.finalize("u", evidenceFinal("a.png", "image/png", file)), evidenceBytes{none: "the upload has no chunk, so there are no bytes to publish"}
			}},
			{"incomplete declared file", "evidence_missing", "The upload lacks a chunk.", func(o evidenceOrder, file []byte) ([]step, step, evidenceBytes) {
				return []step{o.chunk("u", 0, file[:20], step{"content_type": "image/png", "size_bytes": len(file)})}, o.finalize("u", evidenceFinal("a.png", "image/png", file)), sends(file[:20], file)
			}},
			{"wrong size", "evidence_size", "The final size differs from the upload.", func(o evidenceOrder, file []byte) ([]step, step, evidenceBytes) {
				return []step{o.chunk("u", 0, file, png)}, o.finalize("u", evidenceArgs(evidenceFinal("a.png", "image/png", file), step{"size_bytes": len(file) + 1})), sends(file)
			}},
			{"another size than declared", "evidence_size", "The final size differs from the upload.", func(o evidenceOrder, file []byte) ([]step, step, evidenceBytes) {
				return []step{o.chunk("u", 0, file, step{"content_type": "image/png", "size_bytes": len(file) + 1})}, o.finalize("u", evidenceFinal("a.png", "image/png", file)), sends(file)
			}},
			{"wrong hash", "evidence_hash", "The file hash differs from the upload.", func(o evidenceOrder, file []byte) ([]step, step, evidenceBytes) {
				return []step{o.chunk("u", 0, file, png)}, o.finalize("u", evidenceArgs(evidenceFinal("a.png", "image/png", file), step{"sha256": contentHash([]byte("another file"))})), sends(file, []byte("another file"))
			}},
			{"another upload finished", "evidence_target", "The upload ID does not match.", func(o evidenceOrder, file []byte) ([]step, step, evidenceBytes) {
				done := testimage.PNG("finished before another ID")
				return []step{o.chunk("u", 0, done, png), o.finalize("u", evidenceFinal("done.png", "image/png", done))}, o.finalize("v", evidenceFinal("a.png", "image/png", file)), evidenceBytes{kept: [][]byte{done}, none: "the named upload has no chunk, so there are no bytes to publish"}
			}},
			{"changed repeat", "evidence_replay", "This upload already finished with different details.", func(o evidenceOrder, file []byte) ([]step, step, evidenceBytes) {
				done := testimage.PNG("finished before a change")
				final := evidenceFinal("done.png", "image/png", done)
				return []step{o.chunk("u", 0, done, png), o.finalize("u", final), o.finalize("u", final)}, o.finalize("u", evidenceArgs(final, step{"name": "renamed.png"})), evidenceBytes{kept: [][]byte{done}, none: "the upload already finished, so its bytes are the kept file"}
			}},
			{"corrupt image", "evidence_media", "The bytes do not match the file type.", func(o evidenceOrder, file []byte) ([]step, step, evidenceBytes) {
				corrupt := file[:len(file)-14]
				return []step{o.chunk("u", 0, corrupt, png)}, o.finalize("u", evidenceFinal("a.png", "image/png", corrupt)), sends(corrupt)
			}},
			{"another image type", "evidence_media", "The bytes do not match the file type.", func(o evidenceOrder, file []byte) ([]step, step, evidenceBytes) {
				return []step{o.chunk("u", 0, file, step{"content_type": "image/jpeg"})}, o.finalize("u", evidenceFinal("a.jpg", "image/jpeg", file)), sends(file)
			}},
			{"false recording", "evidence_media", "The bytes do not match the file type.", func(o evidenceOrder, file []byte) ([]step, step, evidenceBytes) {
				return []step{o.chunk("u", 0, file, step{"content_type": "video/mp4"})}, o.finalize("u", evidenceFinal("a.mp4", "video/mp4", file)), sends(file)
			}},
			{"another type than the first chunk", "evidence_media", "The bytes do not match the file type.", func(o evidenceOrder, file []byte) ([]step, step, evidenceBytes) {
				return []step{o.chunk("u", 0, file, step{"content_type": "image/webp"})}, o.finalize("u", evidenceFinal("a.png", "image/png", file)), sends(file)
			}},
		}},
		{"shape", evidenceShapeCases()},
	} {
		t.Run(group.name, func(t *testing.T) {
			h := newImplementerEvidenceHarness(t)
			for _, tc := range group.cases {
				t.Run(tc.name, func(t *testing.T) {
					o := h.implement(t)
					file := testimage.PNG("candidate " + group.name + tc.name)
					setup, refused, about := tc.build(o, file)
					requireStatedBytes(t, setup, refused, about)
					for _, args := range setup {
						mcpToolText(t, h.handler, evidenceOwner, evidenceTool, args)
					}
					h.requireRefused(t, evidenceOwner, refused, tc.code, tc.message, about)
				})
			}
		})
	}

	// A bad upload never blocks the claim, and the good chunks of a refused
	// finalize stay for a correction.
	t.Run("a new upload follows a corrupt one", func(t *testing.T) {
		h := newImplementerEvidenceHarness(t)
		o := h.implement(t)
		corrupt := testimage.PNG("corrupt before good")
		corrupt = corrupt[:len(corrupt)-14]
		mcpToolText(t, h.handler, evidenceOwner, evidenceTool, o.chunk("bad", 0, corrupt, png))
		h.requireRefused(t, evidenceOwner, o.finalize("bad", evidenceFinal("bad.png", "image/png", corrupt)), "evidence_media", "The bytes do not match the file type.", evidenceBytes{sent: [][]byte{corrupt}})
		good := testimage.PNG("good after corrupt")
		o.upload(t, "good", "good.png", "image/png", good)
		h.requireRefused(t, evidenceOwner, o.finalize("bad", evidenceFinal("bad.png", "image/png", corrupt)), "evidence_target", "The upload ID does not match.", evidenceBytes{sent: [][]byte{corrupt}, kept: [][]byte{good}})
		artifacts, err := h.st.ListArtifactsForOwners(h.ctx, store.ArtifactOwners{TaskIDs: []string{o.task}})
		requireOKHTTP(t, err)
		if got := artifactIDs(artifacts); !slices.Equal(got, []string{contentHash(good)}) {
			t.Fatalf("task files=%v, want only the good file", got)
		}
	})
	t.Run("a corrected finalize succeeds", func(t *testing.T) {
		h := newImplementerEvidenceHarness(t)
		o := h.implement(t)
		file := testimage.PNG("corrected finalize")
		mcpToolText(t, h.handler, evidenceOwner, evidenceTool, o.chunk("u", 0, file, png))
		wrong := evidenceArgs(evidenceFinal("a.png", "image/png", file), map[string]any{"sha256": contentHash([]byte("wrong"))})
		h.requireRefused(t, evidenceOwner, o.finalize("u", wrong), "evidence_hash", "The file hash differs from the upload.", evidenceBytes{sent: [][]byte{file, []byte("wrong")}})
		first := mcpToolText(t, h.handler, evidenceOwner, evidenceTool, o.finalize("u", evidenceFinal("a.png", "image/png", file)))
		if again := mcpToolText(t, h.handler, evidenceOwner, evidenceTool, o.finalize("u", evidenceFinal("a.png", "image/png", file))); again != first {
			t.Fatalf("repeated finalize=%s, want %s", again, first)
		}
	})
}

type evidenceUploadCase struct {
	name, code, message string
	build               func(o evidenceOrder, file []byte) (setup []map[string]any, refused map[string]any, about evidenceBytes)
}

// evidenceShapeCases are the requests that are neither one chunk nor one
// finalize. A malformed final request follows an accepted chunk, so its upload
// has bytes that a wrong acceptance would publish.
func evidenceShapeCases() []evidenceUploadCase {
	var cases []evidenceUploadCase
	add := func(name, none string, build func(o evidenceOrder, chunk map[string]any) map[string]any) {
		cases = append(cases, evidenceUploadCase{name, "evidence_input", "Send one chunk or one final request.", func(o evidenceOrder, file []byte) ([]map[string]any, map[string]any, evidenceBytes) {
			about := evidenceBytes{none: none}
			if none == "" {
				about.sent = [][]byte{file}
			}
			return nil, build(o, o.chunk("u", 0, file, map[string]any{"content_type": "image/png"})), about
		}})
	}
	addFinal := func(name string, change func(final map[string]any)) {
		cases = append(cases, evidenceUploadCase{name, "evidence_input", "Send one chunk or one final request.", func(o evidenceOrder, file []byte) ([]map[string]any, map[string]any, evidenceBytes) {
			final := evidenceFinal("a.png", "image/png", file)
			change(final)
			return []map[string]any{o.chunk("u", 0, file, map[string]any{"content_type": "image/png"})}, o.finalize("u", final), evidenceBytes{sent: [][]byte{file}}
		}})
	}
	set := func(name string, key string, value any) {
		add(name, "", func(_ evidenceOrder, chunk map[string]any) map[string]any {
			return evidenceArgs(chunk, map[string]any{key: value})
		})
	}
	setFinal := func(name string, key string, value any) {
		addFinal(name, func(final map[string]any) { final[key] = value })
	}
	drop := func(name string, key string) {
		add(name, "", func(_ evidenceOrder, chunk map[string]any) map[string]any {
			delete(chunk, key)
			return chunk
		})
	}
	cases = append(cases, evidenceUploadCase{"both shapes", "evidence_input", "Send one chunk or one final request.", func(o evidenceOrder, file []byte) ([]map[string]any, map[string]any, evidenceBytes) {
		return nil, o.chunk("u", 0, file, map[string]any{"content_type": "image/png", "finalize": evidenceFinal("a.png", "image/png", file)}), evidenceBytes{sent: [][]byte{file}}
	}})
	add("neither shape", "the call has no content", func(o evidenceOrder, _ map[string]any) map[string]any { return o.args("u", nil) })
	add("no content", "the call has no content", func(_ evidenceOrder, chunk map[string]any) map[string]any {
		delete(chunk, "content")
		return chunk
	})
	add("empty content", "the content is empty", func(_ evidenceOrder, chunk map[string]any) map[string]any {
		return evidenceArgs(chunk, map[string]any{"content": ""})
	})
	set("content type at a later index", "index", 1)
	addFinal("finalize without a hash", func(final map[string]any) { delete(final, "sha256") })
	drop("no content type at index 0", "content_type")
	drop("no index", "index")
	drop("no upload ID", "upload_id")
	drop("no workspace", "workspace_id")
	set("caller target", "task_id", evidenceOtherTask)
	set("caller role", "role", "task_context")
	set("null index", "index", nil)
	set("fractional index", "index", 0.5)
	set("negative index", "index", -1)
	set("text index", "index", "0")
	set("zero size", "size_bytes", 0)
	set("fractional size", "size_bytes", 10.5)
	set("upload ID with a slash", "upload_id", "a/b")
	set("upload ID over 64 characters", "upload_id", strings.Repeat("u", 65))
	set("finalize that is text", "finalize", "done")
	setFinal("unknown final field", "task_id", evidenceOtherTask)
	setFinal("uppercase hash", "sha256", strings.Repeat("A", 64))
	setFinal("short hash", "sha256", "abc")
	setFinal("final size of zero", "size_bytes", 0)
	setFinal("name with a control character", "name", "a\x07.png")
	setFinal("name over 255 bytes", "name", strings.Repeat("n", 256))
	return cases
}

// TestImplementerEvidenceMedia holds the upload to the formats, sizes, and
// name rules of review evidence, and its diagnostics to no caller text.
func TestImplementerEvidenceMedia(t *testing.T) {
	h := newImplementerEvidenceHarness(t)
	stored := func(t *testing.T, content []byte, want core.Artifact) {
		t.Helper()
		artifact, bytesStored, err := h.st.GetArtifact(h.ctx, contentHash(content))
		requireOKHTTP(t, err)
		if !bytes.Equal(bytesStored, content) || artifact.ContentType != want.ContentType || artifact.Name != want.Name || artifact.TaskID != want.TaskID {
			t.Fatalf("stored artifact=%+v with %d bytes, want %+v with %d", artifact, len(bytesStored), want, len(content))
		}
	}
	for _, tc := range []struct {
		name, contentType, normalized string
		content                       []byte
	}{
		{"PNG", "image/png", "image/png", testimage.PNG("media png")},
		{"JPEG with a parameter", "IMAGE/JPEG; q=1", "image/jpeg", testimage.JPEG("media jpeg")},
		{"WebP", "image/webp", "image/webp", testimage.WebP("media webp")},
		{"MP4", "video/mp4", "video/mp4", testimage.MP4("media mp4")},
		{"WebM", "video/webm", "video/webm", testimage.WebM("media webm")},
		{"image of exactly 10 MiB", "image/png", "image/png", paddedPNG("exact image", 10<<20)},
		{"recording of exactly 25 MiB", "video/mp4", "video/mp4", largeRecording(25 << 20)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := h.implement(t)
			got := o.upload(t, "media", "file", tc.contentType, tc.content)
			if got.ContentType != tc.normalized {
				t.Fatalf("content type=%q, want %q", got.ContentType, tc.normalized)
			}
			stored(t, tc.content, core.Artifact{Name: "file", ContentType: tc.normalized, TaskID: o.task})
		})
	}
	t.Run("one byte over the limit", func(t *testing.T) {
		for contentType, limit := range map[string]int{"image/png": 10 << 20, "image/webp": 10 << 20, "video/mp4": 25 << 20} {
			o := h.implement(t)
			h.requireRefused(t, evidenceOwner, o.chunk("over", 0, []byte("x"), map[string]any{"content_type": contentType, "size_bytes": limit + 1}), "evidence_limit", "The declared size exceeds the media limit.", evidenceBytes{sent: [][]byte{[]byte("x")}})
			// The limit itself is accepted.
			mcpToolText(t, h.handler, evidenceOwner, evidenceTool, o.chunk("over", 0, []byte("x"), map[string]any{"content_type": contentType, "size_bytes": limit}))
		}
	})
	t.Run("names", func(t *testing.T) {
		for sent, want := range map[string]string{
			`..\..\private/shots/ after.png `: "after.png",
			"/":                               "artifact",
			"  ":                              "artifact",
			"after ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ012345.png": "",
			strings.Repeat("n", 255):                         strings.Repeat("n", 255),
		} {
			content := testimage.PNG("name " + sent)
			got := h.implement(t).upload(t, "name", sent, "image/png", content)
			if want != "" && got.Name != want || strings.Contains(got.Name, "ghp_ABCDEF") || strings.ContainsAny(got.Name, `/\`) || got.Name == "" {
				t.Errorf("name %q stored as %q, want %q", sent, got.Name, want)
			}
		}
	})
	t.Run("diagnostics hold no caller text", func(t *testing.T) {
		var logged bytes.Buffer
		previous := log.Writer()
		log.SetOutput(&logged)
		t.Cleanup(func() { log.SetOutput(previous) })
		o := h.implement(t)
		secret := "caller-marker-7f3a"
		for _, args := range []map[string]any{
			o.args("u", map[string]any{"index": 0, "content": "%" + secret, "content_type": "image/png"}),
			o.chunk("u", 0, []byte("x"), map[string]any{"content_type": secret + "/" + secret}),
			o.finalize("u", evidenceFinal(secret+"\x07", "image/png", []byte(secret))),
			o.args(secret+"/", map[string]any{"index": 0}),
		} {
			if answer := h.call(t, evidenceOwner, args); !answer.isError || strings.Contains(answer.text, secret) {
				t.Errorf("answer=%q", answer.text)
			}
		}
		if text := logged.String(); strings.Contains(text, secret) || strings.Count(text, `tool="`+evidenceTool+`"`) != 4 {
			t.Errorf("log=%q, want four lines of the tool and no caller text", text)
		}
	})
}

// TestImplementerEvidenceOperatorBoundary: the claim upload does not open the
// operator upload. An executor who holds the live claim uploads through the
// tool, and POST /v1/artifacts still refuses the executor and serves the
// operator (DEC-268).
func TestImplementerEvidenceOperatorBoundary(t *testing.T) {
	h := newImplementerEvidenceHarness(t)
	o := h.claim(t, core.StageImplement, "executor", time.Hour, time.Hour)
	post := func(token string, content []byte) *httptest.ResponseRecorder {
		request := artifactUploadRequest(t, o.task, core.ArtifactRoleVerificationEvidence, "proof.png", "image/png", content)
		request.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		h.handler.ServeHTTP(response, request)
		return response
	}
	refused, operator, claimed := testimage.PNG("boundary executor post"), testimage.PNG("boundary operator post"), testimage.PNG("boundary executor claim")
	if response := post(evidenceExecutor, refused); response.Code != http.StatusNotFound || !strings.Contains(response.Body.String(), "workspace_not_found") {
		t.Fatalf("executor POST status=%d body=%s, want 404 workspace_not_found", response.Code, response.Body)
	}
	if _, stored, err := h.st.GetArtifact(h.ctx, contentHash(refused)); !errors.Is(err, store.ErrNotFound) || len(stored) != 0 {
		t.Fatalf("the refused POST stored %d bytes, err=%v", len(stored), err)
	}
	requireStoredUpload(t, h.ctx, h.st, post(evidenceOwner, operator), o.task, core.ArtifactRoleVerificationEvidence, operator)
	mcpToolText(t, h.handler, evidenceExecutor, evidenceTool, o.chunk("claimed", 0, claimed, map[string]any{"content_type": "image/png"}))
	mcpToolText(t, h.handler, evidenceExecutor, evidenceTool, o.finalize("claimed", evidenceFinal("claimed.png", "image/png", claimed)))
	artifacts, err := h.st.ListArtifacts(h.ctx)
	requireOKHTTP(t, err)
	if got, want := slices.Sorted(slices.Values(artifactIDs(artifacts))), slices.Sorted(slices.Values([]string{contentHash(operator), contentHash(claimed)})); !slices.Equal(got, want) {
		t.Fatalf("stored files=%v, want exactly %v", got, want)
	}
}
