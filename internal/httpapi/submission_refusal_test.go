package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

// refusalDeliveryServer serves a claimed implement order whose branch pull
// request has the observed head. Each adjust changes the service first.
func refusalDeliveryServer(t *testing.T, observedHead string, adjust ...func(*workorder.Service)) (http.Handler, string) {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	task := core.Task{ID: "refusal-delivery", Workspace: "demo", Repo: "app", Title: "Deliver", Branch: "conveyor/task-refusal-delivery", BaseBranch: "main", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	job := core.Job{ID: "refusal-delivery-implement", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "app", URL: "https://github.com/acme/app.git", GitHub: "acme/app", Base: "main"}}, Routing: config.Routing{Stages: map[string]config.StageRoute{"review": {Execution: config.ExecutionMCP}}}}
	dispatcher := dispatch.New(st, cfg, nil)
	dispatcher.DisableMemoryQueueForTest()
	orders := &workorder.Service{Store: st, Dispatcher: dispatcher, PublicURL: "https://conveyor.example", ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil },
		DiscoverDocumentationPolicy: func(_ context.Context, _, revision string) githubtrigger.DocumentationPolicyDiscovery {
			return githubtrigger.DocumentationPolicyDiscovery{Revision: revision, State: "absent"}
		},
		SubmissionPR: func(context.Context, string, string) (githubtrigger.SubmissionPullRequest, error) {
			pr := githubtrigger.SubmissionPullRequest{Number: 7, URL: "https://github.com/acme/app/pull/7"}
			pr.Head.SHA, pr.Head.Ref = observedHead, task.Branch
			pr.Base.SHA, pr.Base.Ref = "base-sha", "main"
			return pr, nil
		},
		SubmissionPRWait: func(context.Context, time.Duration) error { return nil },
		ReconcileSubmissionPR: func(context.Context, string, githubtrigger.SubmissionPullRequest, string) error {
			return errors.New("unexpected write")
		},
	}
	for _, change := range adjust {
		change(orders)
	}
	claim := core.WorkOrderClaim{SessionID: "session", ClientToken: "claim-token", ClaimantID: core.TaskRunClaimantID("owner"), OwnerUserID: "owner", Lease: time.Minute}
	if _, err := storetest.For(st).ClaimWorkOrder(ctx, job.ID, claim); err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.Workspace = "demo"
	server.WorkOrders = orders
	server.Credentials = staticCredentialVerifier{"agent-bearer": {ID: "owner-pat", OwnerUserID: "owner", Kind: core.CredentialUser}}
	return server.Handler(), job.ID
}

func refusalSubmit(t *testing.T, handler http.Handler, channel, orderID string, args map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	args["workspace_id"], args["work_order_id"], args["session_id"] = "demo", orderID, "session"
	endpoint, payload := "/v1/work-orders/"+orderID+"/submit-for-review", any(args)
	if channel == "mcp" {
		endpoint = "/mcp"
		payload = map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "submit_for_review", "arguments": args}}
	}
	raw, _ := json.Marshal(payload)
	request := httptest.NewRequest(http.MethodPost, endpoint, bytes.NewReader(raw))
	request.Header.Set("Authorization", "Bearer agent-bearer")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

// TestRefusalNextStepSubmissionTransports submits refused changes through
// REST and MCP. REST keeps the status the refusal answered before and adds
// the shared body and code header. MCP keeps one complete text item, and its
// structured content is the REST body (req-refusal-next-step AC-1.1, AC-1.4;
// feature-refusal-next-step change 3).
func TestRefusalNextStepSubmissionTransports(t *testing.T) {
	for _, tc := range []struct {
		name, code, step, observed string
		args                       map[string]any
		status                     int
	}{
		{"head required", "head_required", "You: Supply the pushed commit ID in head_sha.", "named-head", map[string]any{"head_sha": ""}, http.StatusBadRequest},
		{"seat count shape", "submission_seats", "You: Supply an integer review_seats from 1 to", "named-head", map[string]any{"head_sha": "named-head", "review_seats": "two"}, http.StatusBadRequest},
		{"preview flag shape", "preview_type", "You: Send governance_preview as a boolean.", "named-head", map[string]any{"head_sha": "named-head", "governance_preview": "yes"}, http.StatusBadRequest},
		{"rationale outside escalation", "rationale_unexpected", "You: Omit dispute_rationale when you do not escalate a dispute.", "named-head", map[string]any{"head_sha": "named-head", "dispute_rationale": "why"}, http.StatusBadRequest},
		{"preview dispute", "preview_dispute", "You: Omit dispute_escalation from the preview.", "named-head", map[string]any{"head_sha": "named-head", "governance_preview": true, "dispute_escalation": true, "dispute_rationale": "not a bug"}, http.StatusBadRequest},
		{"preview dispositions", "preview_dispositions", "You: Omit governance_dispositions from the preview.", "named-head", map[string]any{"head_sha": "named-head", "governance_preview": true, "governance_dispositions": []any{map[string]any{"design_id": "d", "disposition": "attach"}}}, http.StatusBadRequest},
		{"head mismatch", "pull_request_head_mismatch", "You: Push head named-head to branch conveyor/task-refusal-delivery of the pull request.", "observed-head", map[string]any{"head_sha": "named-head"}, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler, orderID := refusalDeliveryServer(t, tc.observed)
			rest := refusalSubmit(t, handler, "rest", orderID, tc.args)
			body, ok := core.ParseRefusalBody(rest.Body.Bytes())
			if rest.Code != tc.status || !ok || body.Error != tc.code || rest.Header().Get(refusalErrorCodeHeader) != tc.code || body.NextStep == nil || body.NextStep.Actor != core.RefusalThisAgent {
				t.Fatalf("REST: %d %v %s", rest.Code, rest.Header(), rest.Body)
			}
			handler, orderID = refusalDeliveryServer(t, tc.observed)
			mcp := refusalSubmit(t, handler, "mcp", orderID, tc.args)
			var envelope struct {
				Result struct {
					Content           []map[string]string `json:"content"`
					StructuredContent json.RawMessage     `json:"structuredContent"`
					IsError           bool                `json:"isError"`
				} `json:"result"`
			}
			if err := json.Unmarshal(mcp.Body.Bytes(), &envelope); err != nil || !envelope.Result.IsError || len(envelope.Result.Content) != 1 {
				t.Fatalf("MCP: %s", mcp.Body)
			}
			text := envelope.Result.Content[0]["text"]
			if !strings.HasPrefix(text, tc.code+": ") || !strings.Contains(text, body.Unchanged) || !strings.Contains(text, "Next: "+tc.step) {
				t.Fatalf("MCP text %q", text)
			}
			structured, ok := core.ParseRefusalBody(envelope.Result.StructuredContent)
			if !ok || !reflect.DeepEqual(structured, body) {
				t.Fatalf("MCP structured %s, REST %s", envelope.Result.StructuredContent, rest.Body)
			}
		})
	}
}

// TestSubmissionLimitTransports submits one head through REST and MCP while
// GitHub refuses the pull request read for a used-up request limit. REST keeps
// 409 and carries the reset time as after, or no after when GitHub gave none.
// The one MCP text item holds the cause, what did not change, the step and the
// time by itself, and the command text holds the same
// (req-refusal-next-step AC-1.3, AC-1.4; DEC-255).
func TestSubmissionLimitTransports(t *testing.T) {
	const (
		token  = "ghs_limit-token-sentinel"
		answer = "github-response-sentinel"
		text   = "The workspace's GitHub App has used up its GitHub request limit. Conveyor did not hand this change to review. Next: You: "
		head   = `{"error":"submission_github_rate_limited","message":"The workspace's GitHub App has used up its GitHub request limit.","unchanged":"Conveyor did not hand this change to review.","next_step":{"actor":"this_agent","text":`
	)
	for _, tc := range []struct {
		name string
		at   time.Time
		body string
		step string
	}{
		{"timed", time.Date(2026, 12, 23, 7, 7, 36, int(time.Millisecond), time.UTC), head + `"Submit the same head again.","after":"2026-12-23T07:07:37Z"}}`, "Submit the same head again. Not before 2026-12-23T07:07:37Z."},
		{"untimed", time.Time{}, head + `"Wait for the limit to reset. Submit the same head again."}}`, "Wait for the limit to reset. Submit the same head again."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, channel := range []string{"rest", "mcp"} {
				var served []error
				handler, orderID := refusalDeliveryServer(t, "named-head", func(service *workorder.Service) {
					service.SubmissionPR = func(context.Context, string, string) (githubtrigger.SubmissionPullRequest, error) {
						served = append(served, githubtrigger.RateLimitedError(tc.at, errors.New(answer+" for "+token)))
						return githubtrigger.SubmissionPullRequest{}, served[0]
					}
				})
				response := refusalSubmit(t, handler, channel, orderID, map[string]any{"head_sha": "named-head"})
				if len(served) != 1 || !strings.Contains(served[0].Error(), answer) || !strings.Contains(served[0].Error(), token) {
					t.Fatalf("%s: the pull request read returned %v", channel, served)
				}
				if raw := response.Body.String(); strings.Contains(raw, answer) || strings.Contains(raw, token) {
					t.Errorf("%s shows GitHub text: %s", channel, raw)
				}
				raw := bytes.TrimSpace(response.Body.Bytes())
				if channel == "rest" {
					if response.Code != http.StatusConflict || response.Header().Get(refusalErrorCodeHeader) != "submission_github_rate_limited" {
						t.Errorf("REST: %d %v", response.Code, response.Header())
					}
				} else {
					var envelope struct {
						Result struct {
							Content           []map[string]string `json:"content"`
							StructuredContent json.RawMessage     `json:"structuredContent"`
							IsError           bool                `json:"isError"`
						} `json:"result"`
					}
					if err := json.Unmarshal(raw, &envelope); err != nil || response.Code != http.StatusOK || !envelope.Result.IsError {
						t.Fatalf("MCP: %d %s", response.Code, raw)
					}
					want := []map[string]string{{"type": "text", "text": "submission_github_rate_limited: " + text + tc.step}}
					if !reflect.DeepEqual(envelope.Result.Content, want) {
						t.Errorf("MCP content\n got %q\nwant %q", envelope.Result.Content, want)
					}
					raw = envelope.Result.StructuredContent
				}
				if string(raw) != tc.body {
					t.Errorf("%s body\n got %s\nwant %s", channel, raw, tc.body)
				}
				body, ok := core.ParseRefusalBody(raw)
				if !ok || body.CommandText() != text+tc.step {
					t.Errorf("%s command text %q, want %q", channel, body.CommandText(), text+tc.step)
				}
			}
		})
	}
}

// TestSubmissionAddressTransports reads the template and submits through REST,
// and submits through MCP, while the server's public address is missing or
// unusable. Every answer is one complete refusal with the operator's step and
// without any part of the address, and GitHub is not asked. The same requests
// pass the check once the address is right.
func TestSubmissionAddressTransports(t *testing.T) {
	const sentinel = "private-address-sentinel"
	step := "The person who runs the server must set CONVEYOR_PUBLIC_URL on the daemon to a safe public HTTP or HTTPS dashboard address and restart it."
	for _, tc := range []struct{ name, publicURL, reason string }{
		{"missing", "", "CONVEYOR_PUBLIC_URL is not set"},
		{"credentials", "https://user:" + sentinel + "@conveyor.example", "CONVEYOR_PUBLIC_URL contains credentials"},
		{"unreadable", "https://conveyor.example/%zz" + sentinel, "CONVEYOR_PUBLIC_URL is not an HTTP or HTTPS address with a host"},
		{"unsafe in Markdown", "https://conveyor.example/" + sentinel + ")", "CONVEYOR_PUBLIC_URL is unsafe in a Markdown link"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := core.RefusalBody{Error: "submission_public_url", Message: "Conveyor cannot link this pull request to its task because " + tc.reason + ".",
				Unchanged: "This request changed nothing.", NextStep: &core.RefusalStep{Actor: core.RefusalOperator, Text: step}}
			text := want.Message + " This request changed nothing. Next: The operator: " + step
			reads := 0
			var orders *workorder.Service
			handler, orderID := refusalDeliveryServer(t, "observed-head", func(service *workorder.Service) {
				lookup := service.SubmissionPR
				service.SubmissionPR = func(ctx context.Context, repo, branch string) (githubtrigger.SubmissionPullRequest, error) {
					reads++
					return lookup(ctx, repo, branch)
				}
				orders = service
			})
			template := func() *httptest.ResponseRecorder {
				request := httptest.NewRequest(http.MethodGet, "/v1/work-orders/"+orderID+"/pull-request-template?workspace_id=demo&session_id=session", nil)
				request.Header.Set("Authorization", "Bearer agent-bearer")
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, request)
				return response
			}
			submit := func(channel string) *httptest.ResponseRecorder {
				return refusalSubmit(t, handler, channel, orderID, map[string]any{"head_sha": "named-head"})
			}
			configured := orders.PublicURL
			orders.PublicURL = tc.publicURL
			for name, response := range map[string]*httptest.ResponseRecorder{"template": template(), "submission": submit("rest")} {
				body, ok := core.ParseRefusalBody(response.Body.Bytes())
				if response.Code != http.StatusConflict || response.Header().Get(refusalErrorCodeHeader) != want.Error || !ok || !reflect.DeepEqual(body, want) || body.CommandText() != text {
					t.Errorf("%s: %d %v %s", name, response.Code, response.Header(), response.Body)
				}
				if strings.Contains(response.Body.String(), sentinel) {
					t.Errorf("%s shows the address", name)
				}
			}
			mcp := submit("mcp")
			var envelope struct {
				Result struct {
					Content           []map[string]string `json:"content"`
					StructuredContent json.RawMessage     `json:"structuredContent"`
					IsError           bool                `json:"isError"`
				} `json:"result"`
			}
			if err := json.Unmarshal(mcp.Body.Bytes(), &envelope); err != nil || mcp.Code != http.StatusOK || !envelope.Result.IsError {
				t.Fatalf("MCP: %d %s", mcp.Code, mcp.Body)
			}
			structured, ok := core.ParseRefusalBody(envelope.Result.StructuredContent)
			if wantContent := []map[string]string{{"type": "text", "text": want.Error + ": " + text}}; !ok || !reflect.DeepEqual(envelope.Result.Content, wantContent) || !reflect.DeepEqual(structured, want) {
				t.Errorf("MCP: %s", mcp.Body)
			}
			if strings.Contains(mcp.Body.String(), sentinel) || reads != 0 {
				t.Errorf("MCP shows the address, or a refusal read GitHub %d times", reads)
			}
			// With the address, the template answers and a submission reaches
			// the pull request, whose head differs in this fixture.
			orders.PublicURL = configured
			if response := template(); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), configured+"/w/demo/tasks/refusal-delivery") {
				t.Errorf("template: %d %s", response.Code, response.Body)
			}
			for i, channel := range []string{"rest", "mcp"} {
				before := reads
				if response := submit(channel); !strings.Contains(response.Body.String(), "pull_request_head_mismatch") || reads == before {
					t.Errorf("%s %d: %d reads, %s", channel, i, reads-before, response.Body)
				}
			}
		})
	}
}

// TestRefusalNextStepRouteStatuses pins the status of each refusal kind on the
// work order routes. A verdict refusal whose cause answered the generic 500
// keeps 500 and gains the shared body. A Refuse-marked or sentinel cause
// keeps 409. An invalid argument keeps 400. The seat floor keeps 422 with its
// counts. A store failure stays the generic 500 with no refusal text
// (req-refusal-next-step AC-1.1; DEC-105(1); feature-refusal-next-step
// change 3).
func TestRefusalNextStepRouteStatuses(t *testing.T) {
	stale := core.RefuseWithoutStep(store.ErrVerificationState, "review_verification_unavailable", "Conveyor cannot read the sealed verification for this review.", core.RefusalUnchangedVerdict, "task-1")
	for _, tc := range []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"plain verdict validation", core.BlockingFindingRequired(), http.StatusInternalServerError, "blocking_finding_required"},
		{"wrapped plain verdict validation", fmt.Errorf("submit verdict: %w", core.ApprovalBlocked()), http.StatusInternalServerError, "approval_blocked"},
		{"refuse-marked verdict validation", store.Refuse(core.BlockingFindingRequired()), http.StatusConflict, "blocking_finding_required"},
		{"sentinel verdict refusal", stale, http.StatusConflict, "review_verification_unavailable"},
		{"invalid verdict argument", invalidToolArgument(mcpArgumentRefusal("verdict_risk", "Omit risk_tier from the verdict.", core.RefusalUnchangedVerdict, errors.New("A risk agent rates the change, so omit risk_tier."))), http.StatusBadRequest, "verdict_risk"},
	} {
		response := httptest.NewRecorder()
		writeVerdictError(response, httptest.NewRequest(http.MethodPost, "/", nil), tc.err)
		body, ok := core.ParseRefusalBody(response.Body.Bytes())
		if response.Code != tc.status || !ok || body.Error != tc.code || response.Header().Get(refusalErrorCodeHeader) != tc.code {
			t.Fatalf("%s: %d %v %s", tc.name, response.Code, response.Header(), response.Body)
		}
	}
	if body, _ := core.ParseRefusalBody(func() []byte {
		response := httptest.NewRecorder()
		writeVerdictError(response, httptest.NewRequest(http.MethodPost, "/", nil), stale)
		return response.Body.Bytes()
	}()); body.NextStep != nil || !strings.HasSuffix(body.Unchanged, "There is no next step. Read the task status with conveyor task status task-1.") {
		t.Fatalf("no-step verdict body %+v", body)
	}
	for _, failure := range []error{errors.New("driver detail"), core.NewRefusal(store.ErrBackendOperation, "c", "Driver detail.", "U.", nil)} {
		response := httptest.NewRecorder()
		writeVerdictError(response, httptest.NewRequest(http.MethodPost, "/", nil), failure)
		if response.Code != http.StatusInternalServerError || response.Body.String() != "internal server error\n" || response.Header().Get(refusalErrorCodeHeader) != "" {
			t.Fatalf("store failure %v: %d %s", failure, response.Code, response.Body)
		}
	}
	// A refusal of another family on the verdict route, such as a claim
	// refusal with a plain cause, keeps the 409 the shared writer gives it.
	response0 := httptest.NewRecorder()
	writeVerdictError(response0, httptest.NewRequest(http.MethodPost, "/", nil), core.NewRefusal(errors.New("claim lost"), "work_order_claim_lost", "The claim ended.", "U.", nil))
	if response0.Code != http.StatusConflict || response0.Header().Get(refusalErrorCodeHeader) != "work_order_claim_lost" {
		t.Fatalf("claim refusal on the verdict route: %d %s", response0.Code, response0.Body)
	}
	// A plain refusal from the submission route keeps the 409 the shared
	// writer gives every typed refusal.
	response := httptest.NewRecorder()
	writeWorkOrderToolError(response, httptest.NewRequest(http.MethodPost, "/", nil), core.BlockingFindingRequired())
	if response.Code != http.StatusConflict {
		t.Fatalf("tool route status %d", response.Code)
	}
	floor := &workorder.ReviewSeatsBelowFloorError{ReviewSeats: 1, SeatFloor: 3, MinimumSeatCount: 2, PlannedSeatCount: 3}
	response = httptest.NewRecorder()
	writeWorkOrderToolError(response, httptest.NewRequest(http.MethodPost, "/", nil), core.RefuseInput(floor, workorder.ReviewSeatsBelowFloorCode, floor.Error(), core.RefusalUnchangedChange, "Raise review_seats to at least 3, or omit it."))
	var seats map[string]any
	if json.Unmarshal(response.Body.Bytes(), &seats) != nil || response.Code != http.StatusUnprocessableEntity || seats["error"] != workorder.ReviewSeatsBelowFloorCode ||
		seats["seat_floor"] != float64(3) || seats["planned_seat_count"] != float64(3) || seats["unchanged"] != core.RefusalUnchangedChange || seats["next_step"] == nil ||
		response.Header().Get(refusalErrorCodeHeader) != workorder.ReviewSeatsBelowFloorCode {
		t.Fatalf("seat floor: %d %s", response.Code, response.Body)
	}
}

func verificationRawCall(s *Server, ctx context.Context, method, id, operation, query string, body []byte) *httptest.ResponseRecorder {
	return verificationRawReaderCall(s, ctx, method, id, operation, query, bytes.NewReader(body))
}

func verificationRawReaderCall(s *Server, ctx context.Context, method, id, operation, query string, body io.Reader) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "/v1/work-orders/"+id+"/verification/"+operation+query, body).WithContext(ctx)
	r.Header.Set("X-Workspace-ID", "demo")
	route := chi.NewRouteContext()
	route.URLParams.Add("id", id)
	route.URLParams.Add("operation", operation)
	r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, route))
	w := httptest.NewRecorder()
	s.verificationOrder(w, r)
	return w
}

// TestRefusalNextStepVerificationRequests lists the verification answers that
// were contentless sentences. A request the caller can correct keeps its 400
// and states a code and one step. Access refusals keep the exact 404 text,
// and an unknown order and a foreign session answer identically, with no
// field, header, or ID that shows the order exists (req-refusal-next-step
// AC-1.1, AC-1.6; DEC-19; component-verification-service).
func TestRefusalNextStepVerificationRequests(t *testing.T) {
	s, ctx, id := verificationHTTPFixture(t)
	for _, tc := range []struct {
		name, method, operation, query, code string
		body                                 []byte
	}{
		// The repeated key is untrusted caller text; it never enters the
		// response (finding 2 of review round 1).
		{"repeated query field", http.MethodGet, "get-verification-context", "?" + untrustedKey + "=a&" + untrustedKey + "=b", "verification_query_once", nil},
		{"offset", http.MethodGet, "read-verification-evidence", "?offset=x", "verification_offset", nil},
		{"not one object", http.MethodPost, "prepare-verification", "", "verification_json", []byte(`{"request_key":"a"} {}`)},
		{"field type", http.MethodPost, "prepare-verification", "", "verification_invalid", []byte(`{"workspace_id":"demo","session_id":7,"request_key":"a"}`)},
		// Authenticated prepare input (finding 1 of review round 1).
		{"empty request key", http.MethodPost, "prepare-verification", "", "verification_request_key", []byte(`{"workspace_id":"demo","session_id":"session","client_token":"token","request_key":""}`)},
		{"revision limit", http.MethodPost, "prepare-verification", "", "verification_revision_limit", tooManyRevisions},
	} {
		response := verificationRawCall(s, ctx, tc.method, id, tc.operation, tc.query, tc.body)
		body, ok := core.ParseRefusalBody(response.Body.Bytes())
		if response.Code != http.StatusBadRequest || !ok || body.Error != tc.code || body.NextStep == nil || body.NextStep.Actor != core.RefusalThisAgent ||
			body.Unchanged != verificationRefusalUnchanged || response.Header().Get(refusalErrorCodeHeader) != tc.code {
			t.Fatalf("%s: %d %v %s", tc.name, response.Code, response.Header(), response.Body)
		}
		if strings.Contains(response.Body.String(), "ghs_") || strings.Contains(response.Body.String(), "untrusted") {
			t.Fatalf("%s: response echoes caller text: %s", tc.name, response.Body)
		}
	}
	// A body past the bound answers 413 like every other route. Only a body
	// that cannot be read keeps the typed refusal.
	if response := verificationRawCall(s, ctx, http.MethodPost, id, "prepare-verification", "", bytes.Repeat([]byte(" "), 8<<20+1)); response.Code != http.StatusRequestEntityTooLarge ||
		response.Body.String() != "request body exceeds the size limit\n" || response.Header().Get(refusalErrorCodeHeader) != "" {
		t.Fatalf("body too large: %d %v %s", response.Code, response.Header(), response.Body)
	}
	unreadable := verificationRawReaderCall(s, ctx, http.MethodPost, id, "prepare-verification", "", failingBodyReader{})
	if body, ok := core.ParseRefusalBody(unreadable.Body.Bytes()); unreadable.Code != http.StatusBadRequest || !ok || body.Error != "verification_body" ||
		body.NextStep == nil || unreadable.Header().Get(refusalErrorCodeHeader) != "verification_body" || strings.Contains(unreadable.Body.String(), "connection reset") {
		t.Fatalf("unreadable body: %d %v %s", unreadable.Code, unreadable.Header(), unreadable.Body)
	}
	// MCP carries the same prepare refusals as one complete text item and
	// the same structured content (AC-1.4).
	request := httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(ctx)
	for _, tc := range []struct {
		code, step string
		args       map[string]any
	}{
		{"verification_request_key", "Supply a nonblank request_key.", map[string]any{"request_key": ""}},
		{"verification_revision_limit", "Send at most 99 additional revisions.", map[string]any{"request_key": "limit", "additional_revisions": revisions(100)}},
	} {
		tc.args["workspace_id"], tc.args["work_order_id"], tc.args["session_id"], tc.args["client_token"] = "demo", id, "session", "token"
		_, err := s.callMCPTool(request, "prepare_verification", tc.args)
		if !errors.Is(err, store.ErrVerificationInvalid) {
			t.Fatalf("%s: lost the invalid class: %v", tc.code, err)
		}
		result := mcpToolErrorResult("", "prepare_verification", err)
		content := result["content"].([]map[string]string)
		text := content[0]["text"]
		raw, _ := json.Marshal(result["structuredContent"])
		body, ok := core.ParseRefusalBody(raw)
		if !ok || body.Error != tc.code || body.NextStep == nil || body.NextStep.Text != tc.step || len(content) != 1 ||
			!strings.HasPrefix(text, tc.code+": "+body.Message) || !strings.Contains(text, verificationRefusalUnchanged) || !strings.HasSuffix(text, "Next: You: "+tc.step) {
			t.Fatalf("%s MCP: %q %s", tc.code, text, raw)
		}
	}
	// Unknown and foreign scope stay indistinguishable and bare.
	unknown := verificationRESTCall(s, ctx, "missing-order", "prepare_verification", map[string]any{"workspace_id": "demo", "work_order_id": "missing-order", "session_id": "session", "client_token": "token", "request_key": "k"})
	foreign := verificationRESTCall(s, ctx, id, "prepare_verification", map[string]any{"workspace_id": "demo", "work_order_id": id, "session_id": "another-session", "client_token": "token", "request_key": "k"})
	mismatched := verificationRESTCall(s, ctx, id, "prepare_verification", map[string]any{"workspace_id": "demo", "work_order_id": "other-order", "session_id": "session", "client_token": "token", "request_key": "k"})
	// A safe prepare input error behind a hidden scope stays masked.
	foreignEmptyKey := verificationRESTCall(s, ctx, id, "prepare_verification", map[string]any{"workspace_id": "demo", "work_order_id": id, "session_id": "another-session", "client_token": "token", "request_key": ""})
	unknownEmptyKey := verificationRESTCall(s, ctx, "missing-order", "prepare_verification", map[string]any{"workspace_id": "demo", "work_order_id": "missing-order", "session_id": "session", "client_token": "token", "request_key": ""})
	for name, response := range map[string]*httptest.ResponseRecorder{"foreign": foreign, "mismatched": mismatched, "foreign empty key": foreignEmptyKey, "unknown empty key": unknownEmptyKey} {
		if response.Code != unknown.Code || response.Body.String() != unknown.Body.String() || !reflect.DeepEqual(response.Header(), unknown.Header()) {
			t.Fatalf("%s differs from unknown: %d %v %q vs %d %v %q", name, response.Code, response.Header(), response.Body, unknown.Code, unknown.Header(), unknown.Body)
		}
	}
	if unknown.Code != http.StatusNotFound || unknown.Body.String() != "verification access refused\n" || unknown.Header().Get(refusalErrorCodeHeader) != "" {
		t.Fatalf("unknown order: %d %v %q", unknown.Code, unknown.Header(), unknown.Body)
	}
}

// TestRefusalNextStepVerificationAdapterActors reads each verification
// refusal whose remedy names several actors through the shared adapter: the
// one applicable step replaces the remedy as next_step, and the remedy field
// stays as it was. A refusal without such a step keeps the code's actor and
// its remedy (req-refusal-next-step AC-1.1; feature-refusal-next-step
// change 3).
func TestRefusalNextStepVerificationAdapterActors(t *testing.T) {
	withStep := &store.VerificationRefusal{Code: store.VerificationCodeOperationHeldByAnotherTask, Field: "step_id", Rule: "Held.", Remedy: "Long remedy.", Class: store.ErrVerificationState,
		Step: &core.RefusalStep{Actor: core.RefusalThisAgent, Text: "Report this attempt blocked and submit operator_action_required."}}
	refusal, ok := refusalFromError(withStep)
	if !ok || refusal.body.NextStep.Actor != core.RefusalThisAgent || refusal.body.NextStep.Text != withStep.Step.Text || refusal.verification.Remedy != "Long remedy." {
		t.Fatalf("stepped refusal = %+v", refusal)
	}
	text := refusal.toolText()
	if !strings.HasPrefix(text, store.VerificationCodeOperationHeldByAnotherTask+": Held. Field: step_id.") || !strings.HasSuffix(text, "Next: You: Report this attempt blocked and submit operator_action_required.") {
		t.Fatalf("tool text %q", text)
	}
	plain := &store.VerificationRefusal{Code: store.VerificationCodeOperationBindingMissing, Rule: "Missing.", Remedy: "Stop and ask an operator to investigate the missing record.", Class: store.ErrVerificationConflict}
	refusal, _ = refusalFromError(plain)
	if refusal.body.NextStep.Actor != core.RefusalOperator || refusal.body.NextStep.Text != plain.Remedy {
		t.Fatalf("unstepped refusal = %+v", refusal.body.NextStep)
	}
}

// TestRefusalNextStepSealedReviewChecks reads a sealed review state and
// checks the two verdict refusals that the review's own order can correct.
// The reviewed head differs from the verified head, or the verdict's scope
// differs from the seat. An order of another task stays the bare refusal, so
// it shows nothing about that task (req-refusal-next-step AC-1.1, AC-1.6;
// DEC-19; component-verification-service).
func TestRefusalNextStepSealedReviewChecks(t *testing.T) {
	s, request, review, sealedID, _ := reviewClaimFixture(t)
	ctx := request.Context()
	task, err := s.Store.GetTask(ctx, review.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	state, err := s.Store.(store.VerificationReviewReader).ReadVerificationReview(ctx, task.ID, review.ID)
	if err != nil {
		t.Fatal(err)
	}
	decision := func() core.ReviewDecision {
		return core.ReviewDecision{Verdict: "approve", ReviewedCommitSHA: review.HeadSHA, HeadSHA: review.HeadSHA, ReviewScope: review.ReviewScope, BaselineSHA: review.BaselineSHA,
			VerificationAssessment: &core.VerificationAssessment{ContextIDs: []string{sealedID}, RunIDs: []string{}, EvidenceIDs: []string{},
				Mappings: []core.VerificationAssessmentMapping{{DocumentID: "req-fixture", Version: 1, AcceptanceCriterionID: "AC-1.1", EvidenceIDs: []string{}, Assessment: "Assessed."}}}}
	}
	accepted := decision()
	if err = store.ValidateSealedVerificationReview(task, &accepted, state); err != nil {
		t.Fatalf("fixture verdict refused: %v", err)
	}
	moved := task
	moved.ReviewedHeadSHA = strings.Repeat("c", 40)
	headDecision := decision()
	headErr := store.ValidateSealedVerificationReview(moved, &headDecision, state)
	scopeDecision := decision()
	scopeDecision.BaselineSHA = strings.Repeat("d", 40)
	scopeErr := store.ValidateSealedVerificationReview(task, &scopeDecision, state)
	for _, tc := range []struct {
		code, step string
		err        error
	}{
		{"review_verify_head", "Check the verified head in the task status.", headErr},
		{"review_verify_scope", "Check the current seat scope in the work order.", scopeErr},
	} {
		var refusal *core.Refusal
		if !errors.As(tc.err, &refusal) || refusal.Code != tc.code || refusal.NextStep == nil || refusal.NextStep.Actor != core.RefusalThisAgent ||
			refusal.NextStep.Text != tc.step || refusal.Unchanged != core.RefusalUnchangedVerdict || !errors.Is(tc.err, store.ErrVerificationState) {
			t.Fatalf("%s: %v %+v", tc.code, tc.err, refusal)
		}
	}
	foreign := state
	foreign.Order.TaskID = "another-task"
	foreignDecision := decision()
	err = store.ValidateSealedVerificationReview(task, &foreignDecision, foreign)
	if _, typed := refusalFromError(err); typed || err != store.ErrVerificationState {
		t.Fatalf("foreign order refusal = %v", err)
	}
}

// TestRefusalNextStepMCPArguments lists the argument refusals of
// submit_for_review that the MCP decoder raises before the service runs.
// Each keeps its text and states the one correction the agent makes
// (req-refusal-next-step AC-1.1, AC-1.3).
func TestRefusalNextStepMCPArguments(t *testing.T) {
	_, _, disputeType := disputeEscalationArgs(map[string]any{"dispute_escalation": "yes"})
	_, _, rationaleType := disputeEscalationArgs(map[string]any{"dispute_rationale": 7})
	_, _, disputeReason := disputeEscalationArgs(map[string]any{"dispute_escalation": true})
	_, findingsShape := findingDispositionsArg(map[string]any{"finding_dispositions": map[string]any{"x": 1}})
	_, findingsID := findingDispositionsArg(map[string]any{"finding_dispositions": []any{map[string]any{"status": "fixed"}}})
	_, governanceShape := governanceDispositionsArg(map[string]any{"governance_dispositions": "attach"})
	_, seats := reviewSeatsArg(map[string]any{"review_seats": json.Number("0")})
	_, _, notesType := submissionNotesArg(map[string]any{"submission_notes": []any{"not", "text"}})
	_, _, notesLong := submissionNotesArg(map[string]any{"submission_notes": strings.Repeat("n", store.MaxSubmissionNotesBytes+1)})
	_, _, notesInvalid := submissionNotesArg(map[string]any{"submission_notes": "bell \a"})
	for _, tc := range []struct {
		code, message string
		err           error
	}{
		{"dispute_type", "dispute_escalation must be a boolean", disputeType},
		{"rationale_type", "dispute_rationale must be a string", rationaleType},
		{"dispute_reason", "dispute_rationale is required when dispute_escalation is true", disputeReason},
		{"findings_shape", "invalid finding_dispositions: json: cannot unmarshal object into Go value of type []core.FindingDisposition", findingsShape},
		{"disposition_id", "finding_dispositions[0]: finding_id is required", findingsID},
		{"governance_shape", "governance_dispositions is invalid", governanceShape},
		{"submission_seats", fmt.Sprintf("review_seats must be an integer from 1 to %d", maxReviewSeats), seats},
		{"submission_notes_type", "submission_notes must be a string", notesType},
		{"submission_notes_too_long", fmt.Sprintf("submission_notes is %d bytes; the limit is %d bytes", store.MaxSubmissionNotesBytes+1, store.MaxSubmissionNotesBytes), notesLong},
		{"submission_notes_invalid", "submission_notes must not contain control characters other than tab and line breaks", notesInvalid},
	} {
		refusal, ok := refusalFromError(tc.err)
		if !ok || refusal.body.Error != tc.code || tc.err.Error() != tc.message || refusal.body.NextStep == nil || refusal.body.NextStep.Actor != core.RefusalThisAgent ||
			refusal.body.Unchanged != core.RefusalUnchangedChange {
			t.Fatalf("%s: err=%v refusal=%+v", tc.code, tc.err, refusal.body)
		}
	}
}

func refusalToolCall(t *testing.T, handler http.Handler, tool string, args map[string]any) (string, core.RefusalBody) {
	t.Helper()
	payload := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}}
	raw, _ := json.Marshal(payload)
	request := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(raw))
	request.Header.Set("Authorization", "Bearer agent-bearer")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	var envelope struct {
		Result struct {
			Content           []map[string]string `json:"content"`
			StructuredContent json.RawMessage     `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil || len(envelope.Result.Content) != 1 {
		t.Fatalf("%s: %s", tool, response.Body)
	}
	body, _ := core.ParseRefusalBody(envelope.Result.StructuredContent)
	return envelope.Result.Content[0]["text"], body
}

// TestRefusalNextStepDecodedArguments sends a plan and a verdict whose
// fields have the wrong JSON type. MCP answers the plan_shape and
// verdict_shape refusals, and the REST verdict route keeps the 500 that the
// decode error answered before, now with the shared body and code header
// (req-refusal-next-step AC-1.1, AC-1.4; feature-refusal-next-step change 3).
func TestRefusalNextStepDecodedArguments(t *testing.T) {
	handler, orderID := refusalDeliveryServer(t, "named-head")
	base := func() map[string]any {
		return map[string]any{"workspace_id": "demo", "work_order_id": orderID, "session_id": "session"}
	}
	plan := base()
	plan["markdown"] = 7
	text, body := refusalToolCall(t, handler, "submit_plan", plan)
	if body.Error != "plan_shape" || body.Unchanged != core.RefusalUnchangedPlan || !strings.HasPrefix(text, "plan_shape: invalid structured plan: ") || !strings.Contains(text, "Next: You: Supply the plan fields with their declared types.") {
		t.Fatalf("plan shape: %q %+v", text, body)
	}
	verdict := base()
	verdict["verdict"] = 7
	text, body = refusalToolCall(t, handler, "submit_review_verdict", verdict)
	if body.Error != "verdict_shape" || body.Unchanged != core.RefusalUnchangedVerdict || !strings.HasPrefix(text, "verdict_shape: invalid review verdict: ") {
		t.Fatalf("verdict shape: %q %+v", text, body)
	}
	raw, _ := json.Marshal(map[string]any{"workspace_id": "demo", "session_id": "session", "verdict": 7})
	request := httptest.NewRequest(http.MethodPost, "/v1/work-orders/"+orderID+"/verdict", bytes.NewReader(raw))
	request.Header.Set("Authorization", "Bearer agent-bearer")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	rest, ok := core.ParseRefusalBody(response.Body.Bytes())
	if response.Code != http.StatusInternalServerError || !ok || !reflect.DeepEqual(rest, body) || response.Header().Get(refusalErrorCodeHeader) != "verdict_shape" {
		t.Fatalf("REST verdict: %d %v %s", response.Code, response.Header(), response.Body)
	}
}

// untrustedKey is a query key shaped like a token, which no refusal may echo.
var untrustedKey = "ghs_untrusted" + strings.Repeat("x", 2048)

// revisions lists n additional prepare revisions.
func revisions(n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = map[string]any{"repository": fmt.Sprintf("extra-%d", i), "sha": strings.Repeat("b", 40)}
	}
	return out
}

// tooManyRevisions is a prepare body whose revisions pass 100 with the task
// head.
var tooManyRevisions = func() []byte {
	raw, _ := json.Marshal(map[string]any{"workspace_id": "demo", "session_id": "session", "client_token": "token", "request_key": "limit", "additional_revisions": revisions(100)})
	return raw
}()
