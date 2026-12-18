package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5/middleware"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

// refusalClaimFixture claims an order through the real MCP tool and returns
// the server, the credential context, and the order.
func refusalClaimFixture(t *testing.T) (*Server, context.Context, core.WorkOrder) {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	task := core.Task{ID: "refusal-claim", Workspace: "demo", State: core.TaskRunning, CreatedAt: time.Now()}
	job := core.Job{ID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement}); err != nil {
		t.Fatal(err)
	}
	provider := func(context.Context) (*config.Config, error) {
		return &config.Config{Workspace: "demo", Routing: config.Routing{Stages: map[string]config.StageRoute{"implement": {Timeout: time.Hour}}}}, nil
	}
	server := NewServer(st)
	server.Workspace = "demo"
	server.WorkOrders = &workorder.Service{Store: st, ConfigProvider: provider}
	credentialCtx := withCredentialActor(t.Context(), core.AuthenticatedCredential{ID: "pat-token", OwnerUserID: "usr-owner", Kind: core.CredentialUser, Scope: core.CredentialScopeUser})
	request := httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(credentialCtx)
	if _, err := server.callMCPTool(request, "claim_work_order", refusalClaimArgs(job.ID, "holder-session", "holder-token")); err != nil {
		t.Fatal(err)
	}
	order, err := st.GetWorkOrder(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	return server, credentialCtx, order
}

func refusalClaimArgs(order, session, token string) map[string]any {
	return map[string]any{"workspace_id": "demo", "work_order_id": order, "session_id": session, "client_token": token, "agent": "codex", "model": "gpt"}
}

// refusalMCPResult is one tools/call result. refusalMCPCall posts the call
// through the real handler and returns its result.
type refusalMCPResult struct {
	IsError bool `json:"isError"`
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	StructuredContent json.RawMessage `json:"structuredContent"`
}

func refusalMCPCall(t *testing.T, server *Server, ctx context.Context, tool string, args map[string]any) refusalMCPResult {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}})
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	server.handleMCP(response, httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(payload)).WithContext(ctx))
	var envelope struct {
		Result refusalMCPResult `json:"result"`
	}
	if err = json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("%s response %s: %v", tool, response.Body, err)
	}
	return envelope.Result
}

// claimRefusalBody is the live-claim refusal as every surface carries it.
func claimRefusalBody(order core.WorkOrder) string {
	return `{"error":"work_order_already_claimed","message":"Work order ` + order.ID + ` already has a live claim.","unchanged":"The current agent keeps the lease.",` +
		`"next_step":{"actor":"this_agent","text":"Read the task status.","tool":"get_task_status({\"task_id\":\"` + order.TaskID + `\"})","command":"conveyor task status ` + order.TaskID + `"}}`
}

// A second claim on an order under a live lease answers the live-claim
// refusal through the real MCP tool: one text item that holds every part by
// itself, isError, and the same object as REST in structured content. It
// names no holder session or token (req-refusal-next-step AC-1.1, AC-1.3 to
// AC-1.5; DEC-184(2); feature-refusal-next-step change 1).
func TestClaimRefusalOverMCP(t *testing.T) {
	server, ctx, order := refusalClaimFixture(t)
	result := refusalMCPCall(t, server, ctx, "claim_work_order", refusalClaimArgs(order.ID, "second-session", "second-token"))
	wantText := "work_order_already_claimed: Work order " + order.ID + " already has a live claim. The current agent keeps the lease. Next: You: Read the task status. " +
		`(tool get_task_status({"task_id":"` + order.TaskID + `"}); command conveyor task status ` + order.TaskID + ")"
	if !result.IsError || len(result.Content) != 1 || result.Content[0].Type != "text" || result.Content[0].Text != wantText {
		t.Fatalf("MCP result=%+v\nwant text %s", result, wantText)
	}
	if string(result.StructuredContent) != claimRefusalBody(order) {
		t.Fatalf("structured content=%s\nwant %s", result.StructuredContent, claimRefusalBody(order))
	}
	if strings.Contains(result.Content[0].Text+string(result.StructuredContent), "holder-session") || strings.Contains(result.Content[0].Text+string(result.StructuredContent), "holder-token") {
		t.Fatal("the refusal disclosed the holder")
	}
}

// refusalMergeServer wires the real dispatcher behind the merge route, with a
// pull request the forge reports as BLOCKED.
func refusalMergeServer(t *testing.T) (*Server, string) {
	t.Helper()
	server, base := failureClassesFixture(t)
	seedApprovedTask(t, base)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	if err := base.AppendEvent(ctx, core.Event{TaskID: "failure-approved", Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"repository": "acme/app", "number": 12, "head_sha": "approved-head"})}); err != nil {
		t.Fatal(err)
	}
	d := dispatch.New(base, &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "conveyor", GitHub: "acme/app"}}}, nil)
	d.PublishPolicyStatus = func(context.Context, githubtrigger.PolicyStatusPublication) (githubtrigger.PolicyStatusResult, error) {
		return githubtrigger.PolicyStatusResult{Written: true}, nil
	}
	d.ViewPullRequest = func(context.Context, string, string) (githubtrigger.PullRequest, error) {
		return githubtrigger.PullRequest{Number: 12, URL: "https://github.com/acme/app/pull/12", State: "open", Mergeable: "BLOCKED", BaseSHA: "base", HeadSHA: "approved-head", HeadRef: "failure-approved"}, nil
	}
	d.RequestMerge = func(context.Context, string, int) error {
		t.Fatal("a refused merge reached the forge")
		return nil
	}
	server.OnMerge = func(ctx context.Context, task core.Task, _ core.Actor) error {
		return d.MergeApprovedTaskAutomatically(ctx, task)
	}
	return server, "failure-approved"
}

// mergeRefusalBody is the not-mergeable refusal as every surface carries it.
func mergeRefusalBody(taskID string) string {
	return `{"error":"pull_request_not_mergeable","message":"The forge reports BLOCKED for pull request acme/app#12.","unchanged":"Conveyor did not merge the pull request.",` +
		`"next_step":{"actor":"this_agent","text":"Read the task status.","tool":"get_task_status({\"task_id\":\"` + taskID + `\"})","command":"conveyor task status ` + taskID + `"}}`
}

// The merge route answers a pull request the forge reports in a state other
// than mergeable with the refusal body, its code header, and the 409 it
// answered before (req-refusal-next-step AC-1.1; DEC-184(2)).
func TestMergeRefusalOverREST(t *testing.T) {
	server, taskID := refusalMergeServer(t)
	response := failureRequest(t, server, http.MethodPost, "/v1/tasks/"+taskID+"/merge", "")
	if response.Code != http.StatusConflict || strings.TrimSpace(response.Body.String()) != mergeRefusalBody(taskID) ||
		response.Header().Get("X-Conveyor-Error-Code") != dispatch.PullRequestNotMergeableCode || response.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("status=%d header=%v body=%s", response.Code, response.Header(), response.Body)
	}
}

// Each REST writer and the MCP result carry both converted refusals with the
// status the writer answers today, and an unconverted error answers byte for
// byte as before (feature-refusal-next-step change 1).
func TestRefusalWriters(t *testing.T) {
	server, ctx, order := refusalClaimFixture(t)
	_, claimErr := server.callMCPTool(httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(ctx), "claim_work_order", refusalClaimArgs(order.ID, "second-session", "second-token"))
	mergeServer, taskID := refusalMergeServer(t)
	var mergeErr error
	mergeServer.OnMerge = func(next func(context.Context, core.Task, core.Actor) error) func(context.Context, core.Task, core.Actor) error {
		return func(ctx context.Context, task core.Task, actor core.Actor) error {
			mergeErr = next(ctx, task, actor)
			return mergeErr
		}
	}(mergeServer.OnMerge)
	failureRequest(t, mergeServer, http.MethodPost, "/v1/tasks/"+taskID+"/merge", "")
	if claimErr == nil || mergeErr == nil {
		t.Fatalf("claim=%v merge=%v", claimErr, mergeErr)
	}
	writers := map[string]func(http.ResponseWriter, *http.Request, error) int{
		"writeOperationError": func(w http.ResponseWriter, r *http.Request, err error) int {
			writeOperationError(w, r, err, http.StatusConflict)
			return http.StatusConflict
		},
		"writeWorkOrderToolError": func(w http.ResponseWriter, r *http.Request, err error) int {
			writeWorkOrderToolError(w, r, err)
			return http.StatusConflict
		},
		"writeMergeRouteError": func(w http.ResponseWriter, r *http.Request, err error) int {
			writeMergeRouteError(w, r, err, "task-1", dispatch.MergeActMerge)
			return http.StatusConflict
		},
	}
	for _, tc := range []struct {
		name, code, body string
		err              error
	}{
		{"claim", store.WorkOrderAlreadyClaimedCode, claimRefusalBody(order), claimErr},
		{"merge", dispatch.PullRequestNotMergeableCode, mergeRefusalBody(taskID), mergeErr},
	} {
		for _, err := range []error{tc.err, fmt.Errorf("wrapped: %w", tc.err)} {
			for name, write := range writers {
				response := httptest.NewRecorder()
				status := write(response, httptest.NewRequest(http.MethodPost, "/", nil), err)
				if response.Code != status || strings.TrimSpace(response.Body.String()) != tc.body || response.Header().Get(refusalErrorCodeHeader) != tc.code {
					t.Fatalf("%s %s: %d %v %s", tc.name, name, response.Code, response.Header(), response.Body)
				}
			}
			result := mcpToolErrorResult("req-1", "tool", err)
			raw, _ := json.Marshal(result["structuredContent"])
			content := result["content"].([]map[string]string)
			if result["isError"] != true || len(content) != 1 || string(raw) != tc.body || !strings.HasPrefix(content[0]["text"], tc.code+": ") || !strings.Contains(content[0]["text"], "Next: You: Read the task status.") {
				t.Fatalf("%s MCP: %+v", tc.name, result)
			}
		}
	}
}

// maskedRefusal answers generic text over a refusal cause, as a scope mask
// does. The mask must stay generic on every surface.
type maskedRefusal struct{ cause error }

func (e maskedRefusal) Error() string { return "work order not found" }
func (e maskedRefusal) Unwrap() error { return e.cause }

// An error that is not a typed refusal answers as before on each surface:
// status, headers, and body byte for byte. A masked refusal, a store failure
// that wraps a refusal, a visibility refusal, an invalid argument, and a seat
// floor refusal keep their answers (req-refusal-next-step AC-1.6; DEC-19;
// DEC-105(1)).
func TestUnconvertedErrorsAnswerAsBefore(t *testing.T) {
	refusal := store.WorkOrderAlreadyClaimed(core.WorkOrder{ID: "o-1", TaskID: "t-1"})
	plainRefusal := fmt.Errorf("%w: o-1", store.ErrWorkOrderClaimLost)
	for _, tc := range []struct {
		name, body, contentType string
		status                  int
		err                     error
		write                   func(http.ResponseWriter, *http.Request, error)
	}{
		{"operation refusal", plainRefusal.Error() + "\n", "text/plain; charset=utf-8", http.StatusConflict, plainRefusal, func(w http.ResponseWriter, r *http.Request, err error) {
			writeOperationError(w, r, err, http.StatusConflict)
		}},
		{"tool refusal", plainRefusal.Error() + "\n", "text/plain; charset=utf-8", http.StatusConflict, plainRefusal, writeWorkOrderToolError},
		// A merge refusal that no merge cause names keeps its plain answer;
		// readiness pending now has its typed refusal (261218-075ca4).
		{"merge refusal", store.ErrDispatchJobConflict.Error() + "\n", "text/plain; charset=utf-8", http.StatusConflict, store.ErrDispatchJobConflict, func(w http.ResponseWriter, r *http.Request, err error) {
			writeMergeRouteError(w, r, err, "task-1", dispatch.MergeActMerge)
		}},
		{"masked refusal", "", "", 0, maskedRefusal{refusal}, nil},
		{"store failure over a refusal", "internal server error\n", "text/plain; charset=utf-8", http.StatusInternalServerError, core.NewRefusal(store.ErrBackendOperation, "c", "M.", "U.", nil), func(w http.ResponseWriter, r *http.Request, err error) {
			writeOperationError(w, r, err, http.StatusConflict)
		}},
		{"untyped error", "internal server error\n", "text/plain; charset=utf-8", http.StatusInternalServerError, errors.New("driver detail"), func(w http.ResponseWriter, r *http.Request, err error) {
			writeMergeRouteError(w, r, err, "task-1", dispatch.MergeActMerge)
		}},
		{"workspace not visible", "", "", http.StatusNotFound, fmt.Errorf("x: %w", errWorkspaceNotVisible), writeWorkOrderToolError},
		{"invalid argument", "missing session_id\n", "text/plain; charset=utf-8", http.StatusBadRequest, invalidToolArgument(errors.New("missing session_id")), writeWorkOrderToolError},
		{"seat floor", "", "application/json", http.StatusUnprocessableEntity, &workorder.ReviewSeatsBelowFloorError{ReviewSeats: 1, SeatFloor: 2, MinimumSeatCount: 2, PlannedSeatCount: 0}, writeWorkOrderToolError},
	} {
		if tc.write == nil {
			// A masked refusal is no refusal to any writer or to MCP.
			if _, ok := refusalFromError(tc.err); ok {
				t.Fatal("a masked refusal was read as a refusal")
			}
			result := mcpToolErrorResult("", "tool", tc.err)
			raw, _ := json.Marshal(result)
			if string(raw) != `{"content":[{"text":"work order not found","type":"text"}],"isError":true}` {
				t.Fatalf("masked MCP %s", raw)
			}
			continue
		}
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodPost, "/", nil)
		request = request.WithContext(context.WithValue(request.Context(), middleware.RequestIDKey, "req-1"))
		tc.write(response, request, tc.err)
		// The workspace answer is now the one shared visibility refusal
		// (261218-075ca4), compared below with writeWorkspaceNotFound.
		if response.Code != tc.status || response.Header().Get(refusalErrorCodeHeader) != "" && tc.name != "workspace not visible" || response.Header().Get("Content-Type") != tc.contentType && tc.name != "workspace not visible" {
			t.Fatalf("%s: %d %v %q", tc.name, response.Code, response.Header(), response.Body)
		}
		if tc.body != "" && response.Body.String() != tc.body {
			t.Fatalf("%s: body %q, want %q", tc.name, response.Body, tc.body)
		}
		if tc.name == "seat floor" && !strings.Contains(response.Body.String(), `"error":"`+workorder.ReviewSeatsBelowFloorCode+`"`) {
			t.Fatalf("seat floor body %s", response.Body)
		}
		if tc.name == "workspace not visible" {
			want := httptest.NewRecorder()
			writeWorkspaceNotFound(want)
			if response.Body.String() != want.Body.String() || !reflect.DeepEqual(response.Header(), want.Header()) {
				t.Fatalf("visibility answer changed: %v %q", response.Header(), response.Body)
			}
		}
	}
	// Untyped MCP errors keep their one text item, with no structured content.
	for _, err := range []error{plainRefusal, fmt.Errorf("PostgreSQL %w", store.ErrBackendOperation)} {
		raw, _ := json.Marshal(mcpToolErrorResult("req-1", "tool", err))
		text := err.Error()
		if errors.Is(err, store.ErrBackendOperation) {
			text += " (request_id req-1)"
		}
		want, _ := json.Marshal(map[string]any{"content": []map[string]string{{"type": "text", "text": text}}, "isError": true})
		if !bytes.Equal(raw, want) {
			t.Fatalf("untyped MCP %s, want %s", raw, want)
		}
	}
}

// A verification refusal reads as the shared shape: its rule is the message,
// its remedy is the next step unchanged, the field is in the MCP text, and
// the calling agent takes the step unless the code's remedy assigns a person
// an act (feature-refusal-next-step change 1; component-verification-service).
func TestVerificationRefusalAdapter(t *testing.T) {
	for code, actor := range map[string]core.RefusalActor{
		store.VerificationCodeFieldRequired:              core.RefusalThisAgent,
		store.VerificationCodeOperationUnresolved:        core.RefusalThisAgent,
		store.VerificationCodeActionsUncovered:           core.RefusalThisAgent,
		store.VerificationCodeRetryAuthorizationRequired: core.RefusalOperator,
		store.VerificationCodeOperationHeldByAnotherTask: core.RefusalOperator,
		store.VerificationCodeOperationBindingMissing:    core.RefusalOperator,
		store.VerificationCodeOperationOutcomeUnresolved: core.RefusalOperator,
	} {
		v := &store.VerificationRefusal{Code: code, Field: "outcome", Rule: "The rule.", Remedy: "The remedy.", Class: store.ErrVerificationState}
		refusal, ok := refusalFromError(fmt.Errorf("call: %w", v))
		if !ok || refusal.verification != v || refusal.body.NextStep == nil || refusal.body.NextStep.Actor != actor {
			t.Fatalf("%s: %+v", code, refusal)
		}
		want := code + ": The rule. Field: outcome. Conveyor did not accept this verification request. Next: " + actor.Words() + ": The remedy."
		if refusal.toolText() != want {
			t.Fatalf("%s text %q, want %q", code, refusal.toolText(), want)
		}
		raw, _ := json.Marshal(refusal.restBody())
		wantBody := `{"error":"` + code + `","message":"The rule.","unchanged":"Conveyor did not accept this verification request.","next_step":{"actor":"` + string(actor) + `","text":"The remedy."},"code":"` + code + `","field":"outcome","rule":"The rule.","remedy":"The remedy."}`
		if string(raw) != wantBody {
			t.Fatalf("%s body %s\nwant %s", code, raw, wantBody)
		}
		if !errors.Is(v, store.ErrVerificationState) || v.HTTPStatus() != http.StatusConflict {
			t.Fatalf("%s: class or status changed", code)
		}
	}
}
