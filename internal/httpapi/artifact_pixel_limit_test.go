package httpapi

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/testimage"
)

const pixelClaimReason = "the image claims 8000 x 8000 pixels, and the limit is 25,600,000 pixels"

func pixelClaimPNG() []byte { return testimage.PNGClaim(8000, 8000, 8, 0, 0) }

// requirePixelClaimAbsent proves that the workspace holds no file and no link.
func requirePixelClaimAbsent(t *testing.T, st store.Store, ctx context.Context, content []byte) {
	t.Helper()
	if _, stored, err := st.GetArtifact(ctx, contentHash(content)); !errors.Is(err, store.ErrNotFound) || len(stored) != 0 {
		t.Fatalf("the refused image is stored with %d bytes, %v", len(stored), err)
	}
	artifacts, err := st.ListArtifacts(ctx)
	requireOKHTTP(t, err)
	for _, artifact := range artifacts {
		if artifact.ID == contentHash(content) {
			t.Fatalf("the refused image has the link %+v", artifact)
		}
	}
}

func TestPixelClaimUpload(t *testing.T) {
	st := store.NewMemory()
	s := NewServer(st)
	s.BearerToken, s.Workspace = "token", "demo"
	ctx := store.WithWorkspace(t.Context(), "demo")
	upload := func(name string, content []byte) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, artifactUploadRequest(t, "", core.ArtifactRoleTaskContext, name, "image/png", content))
		return w
	}
	valid := testimage.PNG("pixel claim upload")
	// The bytes set the type, whatever the file name says.
	if w := upload("valid.txt", valid); w.Code != http.StatusCreated {
		t.Fatalf("valid image: %d %s", w.Code, w.Body)
	}
	if artifact, stored, err := st.GetArtifact(ctx, contentHash(valid)); err != nil || artifact.ContentType != "image/png" || !bytes.Equal(stored, valid) {
		t.Fatalf("the valid image changed: %q with %d bytes, %v", artifact.ContentType, len(stored), err)
	}
	if w := upload("claim.txt", pixelClaimPNG()); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), pixelClaimReason) {
		t.Fatalf("image over the limit: %d %s", w.Code, w.Body)
	}
	requirePixelClaimAbsent(t, st, ctx, pixelClaimPNG())
}

func TestPixelClaimTask(t *testing.T) {
	st := store.NewMemory()
	s := NewServer(st)
	s.BearerToken, s.Workspace, s.Repos = "token", "demo", []string{"api"}
	s.GenerateTaskTitle = func(context.Context, core.Task) (string, error) { return "Attachment task", nil }
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	create := func(key string, files map[string][]byte) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, attachmentTaskRequest(t, key, files))
		return w
	}
	requireStored := func(when string, tasks, files int) {
		t.Helper()
		gotTasks, err := st.ListTasks(ctx)
		requireOKHTTP(t, err)
		gotFiles, err := st.ListArtifacts(ctx)
		requireOKHTTP(t, err)
		if len(gotTasks) != tasks || len(gotFiles) != files {
			t.Fatalf("%s: %d tasks and %d files, want %d and %d", when, len(gotTasks), len(gotFiles), tasks, files)
		}
	}
	if w := create("pixel-first", map[string][]byte{"note.txt": []byte("note"), "first.png": testimage.PNG("pixel claim first")}); w.Code != http.StatusCreated {
		t.Fatalf("valid request: %d %s", w.Code, w.Body)
	}
	requireStored("after the valid request", 1, 2)

	files := map[string][]byte{"brief.txt": []byte("brief"), "design.png": pixelClaimPNG()}
	if w := create("pixel-second", files); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "attachment design.png: ") || !strings.Contains(w.Body.String(), pixelClaimReason) {
		t.Fatalf("image over the limit: %d %s", w.Code, w.Body)
	}
	requireStored("after the refused request", 1, 2)
	requirePixelClaimAbsent(t, st, ctx, pixelClaimPNG())

	files["design.png"] = testimage.PNG("pixel claim task")
	if w := create("pixel-second", files); w.Code != http.StatusCreated {
		t.Fatalf("corrected request: %d %s", w.Code, w.Body)
	}
	requireStored("after the corrected request", 2, 4)
}

func TestPixelClaimAgent(t *testing.T) {
	h := newImplementerEvidenceHarness(t)
	order, claim := h.implement(t), pixelClaimPNG()
	mcpToolText(t, h.handler, evidenceOwner, evidenceTool, order.chunk("claim", 0, claim, map[string]any{"content_type": "image/png"}))
	h.requireRefused(t, evidenceOwner, order.finalize("claim", evidenceFinal("claim.png", "image/png", claim)), "evidence_media",
		"Conveyor cannot open this image: "+pixelClaimReason+".", evidenceBytes{sent: [][]byte{claim}})
	// Every other fault keeps the general text.
	corrupt := testimage.PNG("pixel claim agent")
	corrupt = corrupt[:len(corrupt)-14]
	mcpToolText(t, h.handler, evidenceOwner, evidenceTool, order.chunk("corrupt", 0, corrupt, map[string]any{"content_type": "image/png"}))
	h.requireRefused(t, evidenceOwner, order.finalize("corrupt", evidenceFinal("corrupt.png", "image/png", corrupt)), "evidence_media",
		"The bytes do not match the file type.", evidenceBytes{sent: [][]byte{corrupt}})
}

func TestPixelClaimVerification(t *testing.T) {
	f := newFa2ddeVerification(t)
	args := func(uploadID string, extra map[string]any) map[string]any {
		return evidenceArgs(map[string]any{"workspace_id": "demo", "work_order_id": f.order.ID, "session_id": "session", "client_token": "token",
			"context_id": f.contextID, "run_id": f.runID, "upload_id": uploadID}, extra)
	}
	finalize := func(uploadID string, content []byte) map[string]any {
		final := evidenceFinal(uploadID+".png", "image/png", content)
		final["sanitation_record"], final["masking_attestation"] = "capture sanitized", "sensitive regions masked"
		return args(uploadID, map[string]any{"finalize": final})
	}
	stage := func(uploadID string, content []byte) {
		t.Helper()
		if w := verificationRESTCall(f.server, f.ctx, f.order.ID, "upload_verification_artifact", args(uploadID, map[string]any{"index": 0, "content": content})); w.Code != http.StatusOK {
			t.Fatalf("staged chunk: %d %s", w.Code, w.Body)
		}
	}
	request := httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(f.ctx)
	valid, claim := testimage.PNG("pixel claim verification"), pixelClaimPNG()
	stage("valid", valid)
	if w := verificationRESTCall(f.server, f.ctx, f.order.ID, "upload_verification_artifact", finalize("valid", valid)); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), contentHash(valid)) {
		t.Fatalf("valid image: %d %s", w.Code, w.Body)
	}

	stage("claim", claim)
	message := "Conveyor cannot open this image: " + pixelClaimReason + "."
	_, err := f.server.callMCPTool(request, "upload_verification_artifact", finalize("claim", claim))
	var refusal *core.Refusal
	if !errors.As(err, &refusal) || refusal.Code != "verification_invalid" || refusal.Message != message || refusal.Unchanged != verificationUnchanged || !errors.Is(err, store.ErrVerificationInvalid) {
		t.Fatalf("agent connection: %v, want the refusal with its numbers", err)
	}
	w := verificationRESTCall(f.server, f.ctx, f.order.ID, "upload_verification_artifact", finalize("claim", claim))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), message) || !strings.Contains(w.Body.String(), "verification_invalid") {
		t.Fatalf("REST: %d %s, want the refusal with its numbers", w.Code, w.Body)
	}
	requirePixelClaimAbsent(t, f.backend, f.ctx, claim)

	// A corrupt image keeps the general answer.
	corrupt := valid[:len(valid)-14]
	stage("corrupt", corrupt)
	if w := verificationRESTCall(f.server, f.ctx, f.order.ID, "upload_verification_artifact", finalize("corrupt", corrupt)); w.Code != http.StatusBadRequest || strings.TrimSpace(w.Body.String()) != "invalid verification request" {
		t.Fatalf("corrupt image: %d %s", w.Code, w.Body)
	}
}
