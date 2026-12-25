package httpapi

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"net/url"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/testimage"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/inprocess"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/pack"
	"github.com/kidus-tiliksew/conveyor/internal/planning"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

func createMemoryWorkOrderInState(t *testing.T, st store.Store, ctx context.Context, order core.WorkOrder) core.WorkOrder {
	t.Helper()
	target := order.State
	order.State = core.WorkOrderQueued
	if target == core.WorkOrderTimedOut && order.ExecutionDeadline.IsZero() {
		order.ExecutionDeadline = time.Now().Add(-time.Minute)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, order); err != nil {
		t.Fatal(err)
	}
	switch target {
	case core.WorkOrderQueued:
		return order
	case core.WorkOrderClaimed, core.WorkOrderCompleted:
		lease := time.Minute
		if target == core.WorkOrderClaimed && order.LeaseExpiresAt.After(time.Now()) {
			lease = time.Until(order.LeaseExpiresAt)
		}
		claimed, err := storetest.For(st).ClaimWorkOrder(ctx, order.ID, core.WorkOrderClaim{SessionID: order.ID + "-session", ClientToken: "test-token", ClaimantID: "worker", Lease: lease})
		if err != nil {
			t.Fatal(err)
		}
		if target == core.WorkOrderClaimed {
			return claimed
		}
		claimed.State = core.WorkOrderCompleted
		if err = storetest.For(st).UpdateWorkOrder(ctx, claimed, core.WorkOrderCmdSubmitReviewVerdict); err != nil {
			t.Fatal(err)
		}
		return claimed
	case core.WorkOrderTimedOut:
		persisted, err := st.GetWorkOrder(ctx, order.ID)
		if err != nil || persisted.State != core.WorkOrderTimedOut {
			t.Fatalf("timed-out order=%+v err=%v", persisted, err)
		}
		return persisted
	default:
		t.Fatalf("unsupported work-order fixture state %q", target)
		return core.WorkOrder{}
	}
}

type notFoundRaceStore struct {
	store.Store
	failEnsure       bool
	failIntervention bool
}

func (s notFoundRaceStore) EnsureTaskEnqueued(context.Context, string) error {
	if s.failEnsure {
		return fmt.Errorf("enqueue race: %w", store.ErrNotFound)
	}
	return nil
}

func (s notFoundRaceStore) CreateIntervention(context.Context, core.Intervention) error {
	if s.failIntervention {
		return fmt.Errorf("intervention race: %w", store.ErrNotFound)
	}
	return nil
}

type staticCredentialVerifier map[string]core.AuthenticatedCredential

func (v staticCredentialVerifier) VerifyCredential(_ context.Context, token string) (core.AuthenticatedCredential, error) {
	credential, ok := v[token]
	if !ok {
		return core.AuthenticatedCredential{}, core.ErrInvalidCredential
	}
	return credential, nil
}

type failingCredentialVerifier struct{}

func (failingCredentialVerifier) VerifyCredential(context.Context, string) (core.AuthenticatedCredential, error) {
	return core.AuthenticatedCredential{}, errors.New("credential database unavailable")
}

func authenticatedMemoryRead(server *Server, request *http.Request) *http.Request {
	if server.BearerToken == "" {
		server.BearerToken = "memory-read-token"
	}
	request.Header.Set("Authorization", "Bearer "+server.BearerToken)
	return request
}

func authenticatedMemoryHandler(server *Server) http.Handler {
	handler := server.Handler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, authenticatedMemoryRead(server, r))
	})
}

func TestCredentialAuthDerivesTypedActorsAndIgnoresAssertedHeader(t *testing.T) {
	server := NewServer(store.NewMemory())
	server.Credentials = staticCredentialVerifier{
		"human-secret": {ID: "pat_1", OwnerUserID: "usr_1", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator},
		"agent-secret": {ID: "agt_1", OwnerUserID: "usr_1", Kind: retiredAgentKind, Scope: core.CredentialScopeUser},
	}
	capture := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(store.ActorFromContext(r.Context()))
	})
	call := func(handler http.Handler, token string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/", nil)
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("X-Conveyor-Actor", "attacker")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}

	for _, test := range []struct {
		name, token, actor string
		role               core.ActorRole
	}{
		{name: "user", token: "human-secret", actor: "user:usr_1", role: core.ActorUser},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := call(server.requireMCPAuth(capture), test.token)
			var actor store.Actor
			if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &actor) != nil || actor.ID != test.actor || actor.Role != test.role {
				t.Fatalf("status=%d actor=%+v body=%s", response.Code, actor, response.Body.String())
			}
		})
	}
	if response := call(server.requireMutationCapability(core.CapabilityOperateGates)(capture), "agent-secret"); response.Code != http.StatusUnauthorized {
		t.Fatalf("retired agent credential reached a mutation: status=%d body=%s", response.Code, response.Body.String())
	}
	if response := call(server.requireMCPAuth(capture), "agent-secret"); response.Code != http.StatusUnauthorized || response.Header().Get("WWW-Authenticate") != "Bearer" {
		t.Fatalf("retired agent credential reached MCP: status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestCredentialStoreFailureReturnsInternalServerError(t *testing.T) {
	server := NewServer(store.NewMemory())
	server.Credentials = failingCredentialVerifier{}
	request := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	request.Header.Set("Authorization", "Bearer secret-that-must-not-leak")
	response := httptest.NewRecorder()
	server.requireMCPAuth(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("request reached handler after credential-store failure")
	})).ServeHTTP(response, request)
	if response.Code != http.StatusInternalServerError || strings.Contains(response.Body.String(), "secret-that-must-not-leak") || strings.Contains(response.Body.String(), "database unavailable") {
		t.Fatalf("status=%d body=%q", response.Code, response.Body.String())
	}
}

func attachmentTaskRequest(t *testing.T, intakeKey string, files map[string][]byte) *http.Request {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("task", `{"body":"Use every file","repo":"api","spec_approval":true,"merge_approval":true,"source":"dashboard"}`); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteField("idempotency_key", intakeKey); err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		part, err := writer.CreateFormFile("attachments", name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = part.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/tasks", &body)
	request.Header.Set("Authorization", "Bearer token")
	request.Header.Set("Content-Type", writer.FormDataContentType())
	return request
}

func artifactUploadRequest(t *testing.T, taskID string, role core.ArtifactRole, filename, contentType string, content []byte) *http.Request {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("task_id", taskID); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteField("role", string(role)); err != nil {
		t.Fatal(err)
	}
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, filename))
	header.Set("Content-Type", contentType)
	part, err := writer.CreatePart(header)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = part.Write(content); err != nil {
		t.Fatal(err)
	}
	if err = writer.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/artifacts?workspace_id=demo", &body)
	request.Header.Set("Authorization", "Bearer token")
	request.Header.Set("Content-Type", writer.FormDataContentType())
	return request
}

func TestVerificationEvidenceUploadAndTaskActivityUseExplicitRole(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	task := core.Task{ID: "evidence-api", Workspace: "demo", State: core.TaskRunning, CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.BearerToken = "token"
	server.Workspace = "demo"

	valid := httptest.NewRecorder()
	server.Handler().ServeHTTP(valid, artifactUploadRequest(t, task.ID, core.ArtifactRoleVerificationEvidence, "proof.png", "IMAGE/PNG; charset=binary", testimage.PNG("evidence")))
	if valid.Code != http.StatusCreated ||
		!strings.Contains(valid.Body.String(), `"role":"verification_evidence"`) ||
		!strings.Contains(valid.Body.String(), `"content_type":"image/png"`) {
		t.Fatalf("valid upload status=%d body=%s", valid.Code, valid.Body)
	}

	unsupported := httptest.NewRecorder()
	server.Handler().ServeHTTP(unsupported, artifactUploadRequest(t, task.ID, core.ArtifactRoleVerificationEvidence, "proof.gif", "image/gif", []byte("gif evidence")))
	if unsupported.Code != http.StatusBadRequest || !strings.Contains(unsupported.Body.String(), "unsupported") {
		t.Fatalf("unsupported status=%d body=%s", unsupported.Code, unsupported.Body)
	}

	internalRole := httptest.NewRecorder()
	server.Handler().ServeHTTP(internalRole, artifactUploadRequest(t, task.ID, core.ArtifactRoleGeneratedAudit, "audit.txt", "text/plain", []byte("not operator-generated")))
	if internalRole.Code != http.StatusBadRequest || !strings.Contains(internalRole.Body.String(), "task_context or verification_evidence") {
		t.Fatalf("internal role status=%d body=%s", internalRole.Code, internalRole.Body)
	}

	activity := httptest.NewRecorder()
	server.Handler().ServeHTTP(activity, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/tasks/"+task.ID+"/activity?workspace_id=demo", nil)))
	if activity.Code != http.StatusOK ||
		!strings.Contains(activity.Body.String(), `"verification_evidence":[`) ||
		!strings.Contains(activity.Body.String(), `"role":"verification_evidence"`) ||
		!strings.Contains(activity.Body.String(), `"attachments":[]`) {
		t.Fatalf("activity status=%d body=%s", activity.Code, activity.Body)
	}
}

func TestAttachmentTaskCreationIsAtomicAndRetriesAfterInvalidInput(t *testing.T) {
	base := store.NewMemory()
	server := NewServer(base)
	server.BearerToken, server.Workspace, server.Repos = "token", "demo", []string{"api"}
	server.GenerateTaskTitle = func(context.Context, core.Task) (string, error) { return "Attachment task", nil }
	enqueued := 0
	server.OnCreate = func(ctx context.Context, id string) {
		enqueued++
		artifacts, err := base.ListArtifacts(ctx)
		if err != nil || len(artifacts) != 2 {
			t.Errorf("incomplete attachments at enqueue: %v %v", artifacts, err)
		}
	}
	files := map[string][]byte{"brief.txt": []byte("brief"), "design.png": []byte("\x89PNG\r\n\x1a\n")}
	first := httptest.NewRecorder()
	server.Handler().ServeHTTP(first, attachmentTaskRequest(t, "attachment-retry", files))
	if first.Code != http.StatusBadRequest || enqueued != 0 {
		t.Fatalf("invalid intake: %d %s", first.Code, first.Body)
	}
	tasks, err := base.ListTasks(store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo"))
	if err != nil || len(tasks) != 0 {
		t.Fatalf("partial tasks: %+v %v", tasks, err)
	}
	files["design.png"] = testimage.PNG("design")
	retry := httptest.NewRecorder()
	server.Handler().ServeHTTP(retry, attachmentTaskRequest(t, "attachment-retry", files))
	if retry.Code != http.StatusCreated || enqueued != 1 {
		t.Fatalf("retry: %d %s", retry.Code, retry.Body)
	}
	replay := httptest.NewRecorder()
	server.Handler().ServeHTTP(replay, attachmentTaskRequest(t, "attachment-retry", files))
	if replay.Code != http.StatusOK || enqueued != 1 {
		t.Fatalf("replay: %d %s", replay.Code, replay.Body)
	}
}

func TestWorkOrderRecoveryHTTPIsAuthorizedFailClosedAndIdempotent(t *testing.T) {
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	task := core.Task{ID: "recover-task", Workspace: "demo", State: core.TaskRunning, CreatedAt: time.Now().UTC()}
	job := core.Job{ID: "recover-order", TaskID: task.ID, Stage: core.StageReview, State: core.JobPending}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageReview, State: core.WorkOrderQueued}); err != nil {
		t.Fatal(err)
	}
	if _, err := storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{SessionID: "child", ClientToken: "secret", ClaimantID: "worker", Lease: time.Minute}); err != nil {
		t.Fatal(err)
	}
	if _, err := storetest.For(st).ReleaseWorkerClaim(ctx, job.ID, "worker", core.WorkOrderRelease{SessionID: "child", Outcome: core.WorkOrderOutcomeCancelled, Reason: "worker shutting down"}); err != nil {
		t.Fatal(err)
	}
	provider := func(context.Context) (*config.Config, error) {
		return &config.Config{Workspace: "demo", WorkOrderQueueTimeout: time.Hour}, nil
	}
	server := NewServer(st)
	server.BearerToken, server.Workspace = "token", "demo"
	server.ConfigProvider = provider
	server.WorkOrders = &workorder.Service{Store: st, ConfigProvider: provider}
	call := func(token, requestID, direction string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]string{"request_id": requestID, "direction": direction})
		request := httptest.NewRequest(http.MethodPost, "/v1/work-orders/"+job.ID+"/recover?workspace_id=demo", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		return response
	}
	if response := call("", "recover-1", "Proceed"); response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status=%d body=%s", response.Code, response.Body.String())
	}
	if response := call("token", "", "Proceed"); response.Code != http.StatusConflict {
		t.Fatalf("missing id status=%d body=%s", response.Code, response.Body.String())
	}
	if response := call("token", "too-long", strings.Repeat("x", core.MaxWorkOrderOperatorDirectionRunes+1)); response.Code != http.StatusBadRequest {
		t.Fatalf("over-limit status=%d body=%s", response.Code, response.Body.String())
	}
	first := call("token", "recover-1", "  Proceed with the amendment.  ")
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), `"claimable":true`) || !strings.Contains(first.Body.String(), `"operator_direction":"Proceed with the amendment."`) {
		t.Fatalf("first status=%d body=%s", first.Code, first.Body.String())
	}
	second := call("token", "recover-1", "replacement")
	if second.Code != http.StatusOK || !strings.Contains(second.Body.String(), `"operator_direction":"Proceed with the amendment."`) {
		t.Fatalf("duplicate status=%d body=%s", second.Code, second.Body.String())
	}
	if response := call("token", "recover-2", "Another direction"); response.Code != http.StatusConflict {
		t.Fatalf("new request after recovery status=%d body=%s", response.Code, response.Body.String())
	}
	count, _ := st.CountEvents(ctx, task.ID, "work_order.redispatched")
	if count != 1 {
		t.Fatalf("redispatch events=%d", count)
	}
}

func TestWorkOrderRecoveryHTTPConflictsWithPendingPlanRevisionDecision(t *testing.T) {
	ctx, st, server, _, orderID := newPlanRevisionReviewServer(t)
	provider := func(context.Context) (*config.Config, error) {
		return &config.Config{Workspace: "demo", WorkOrderQueueTimeout: time.Hour}, nil
	}
	server.WorkOrders = &workorder.Service{Store: st, ConfigProvider: provider}

	request := httptest.NewRequest(http.MethodPost, "/v1/work-orders/"+orderID+"/recover?workspace_id=demo", bytes.NewBufferString(`{"request_id":"recover-pending-plan"}`))
	request = request.WithContext(ctx)
	request.Header.Set("Authorization", "Bearer token")
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), core.OrderPlanRevisionPendingCode) {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	order, err := st.GetWorkOrder(ctx, orderID)
	if err != nil || order.State != core.WorkOrderQueued || !order.RetrySuppressed || order.Claimable {
		t.Fatalf("pending order changed: %+v err=%v", order, err)
	}
}

// TestTaskCloseAllowsOptionalReasonAndCancelsOutsideHumanGate covers the
// close route's optional reason: a blank or absent reason cancels the task and
// records the reason code `cancelled`, and a given reason or code is recorded
// unchanged (req-task-lifecycle-and-queue REQ-8, AC-8.1, AC-8.2;
// component-task-lifecycle invariants 31 and 32).
func TestTaskCloseAllowsOptionalReasonAndCancelsOutsideHumanGate(t *testing.T) {
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	server := NewServer(st)
	server.BearerToken, server.Workspace = "token", "demo"
	handler := server.Handler()
	call := func(taskID, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/v1/tasks/"+taskID+"/close?workspace_id=demo", strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer token")
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-Conveyor-Actor", "alice")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	payloadValue := func(t *testing.T, taskID, kind, key string) string {
		t.Helper()
		events, err := st.ListEvents(ctx, taskID)
		if err != nil {
			t.Fatal(err)
		}
		var values []string
		for _, event := range events {
			if event.Kind != kind {
				continue
			}
			var payload map[string]any
			if err := json.Unmarshal(event.Payload, &payload); err != nil {
				t.Fatalf("%s payload %s: %v", kind, event.Payload, err)
			}
			value, ok := payload[key].(string)
			if !ok {
				t.Fatalf("%s payload has no string %q: %s", kind, key, event.Payload)
			}
			values = append(values, value)
		}
		if len(values) != 1 {
			t.Fatalf("%s events=%d values=%q", kind, len(values), values)
		}
		return values[0]
	}

	for _, tc := range []struct {
		name, body, recorded string
	}{
		{"empty object", `{}`, "cancelled"},
		{"no body", ``, "cancelled"},
		{"blank fields", `{"reason":"  \t ","reason_code":" "}`, "cancelled"},
		{"blank reason string", `{"reason":""}`, "cancelled"},
		{"given reason", `{"reason":"Superseded by the new import plan."}`, "Superseded by the new import plan."},
		{"fallback code", `{"reason_code":"obsolete"}`, "obsolete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := core.Task{ID: "close-" + strings.ReplaceAll(tc.name, " ", "-"), Workspace: "demo", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}
			job := core.Job{ID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
			if err := st.CreateTask(ctx, task); err != nil {
				t.Fatal(err)
			}
			if err := st.CreateJob(ctx, job); err != nil {
				t.Fatal(err)
			}
			if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued}); err != nil {
				t.Fatal(err)
			}
			response := call(task.ID, tc.body)
			if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"state":"closed"`) {
				t.Fatalf("close status=%d body=%s", response.Code, response.Body.String())
			}
			stored, err := st.GetTask(ctx, task.ID)
			if err != nil || stored.State != core.TaskClosed {
				t.Fatalf("stored task=%+v err=%v", stored, err)
			}
			order, err := st.GetWorkOrder(ctx, job.ID)
			if err != nil || order.State != core.WorkOrderCancelled {
				t.Fatalf("order=%+v err=%v", order, err)
			}
			interventions, err := st.ListInterventions(ctx, task.ID)
			if err != nil || len(interventions) != 1 || interventions[0].ActorID != "user:local-operator" || interventions[0].Action != core.InterventionCancel || interventions[0].ReasonCode != tc.recorded {
				t.Fatalf("interventions=%+v err=%v", interventions, err)
			}
			if got := payloadValue(t, task.ID, "intervention.cancel", "reason_code"); got != tc.recorded {
				t.Fatalf("intervention.cancel reason_code=%q want %q", got, tc.recorded)
			}
			if got := payloadValue(t, task.ID, "task.cancelled", "reason"); got != tc.recorded {
				t.Fatalf("task.cancelled reason=%q want %q", got, tc.recorded)
			}
			if response := call(task.ID, `{"reason":"again"}`); response.Code != http.StatusConflict {
				t.Fatalf("terminal close status=%d body=%s", response.Code, response.Body.String())
			}
			for _, kind := range []string{"intervention.cancel", "task.cancelled"} {
				if events, _ := st.CountEvents(ctx, task.ID, kind); events != 1 {
					t.Fatalf("%s events after terminal close=%d", kind, events)
				}
			}
		})
	}

	for _, state := range []core.TaskState{core.TaskQueued, core.TaskAwaiting, core.TaskParked} {
		stateTask := core.Task{ID: "close-" + string(state), Workspace: "demo", State: state, CreatedAt: time.Now().UTC()}
		if err := st.CreateTask(ctx, stateTask); err != nil {
			t.Fatal(err)
		}
		response := call(stateTask.ID, `{"reason":"state coverage"}`)
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"state":"closed"`) {
			t.Fatalf("close %s status=%d body=%s", state, response.Code, response.Body.String())
		}
	}

	for _, state := range []core.TaskState{core.TaskMerged, core.TaskClosed} {
		terminalTask := core.Task{ID: "close-terminal-" + string(state), Workspace: "demo", State: state, CreatedAt: time.Now().UTC()}
		if err := st.CreateTask(ctx, terminalTask); err != nil {
			t.Fatal(err)
		}
		for _, body := range []string{`{"reason":"must conflict"}`, `{}`} {
			response := call(terminalTask.ID, body)
			if response.Code != http.StatusConflict {
				t.Fatalf("close %s body %s status=%d body=%s", state, body, response.Code, response.Body.String())
			}
		}
		terminalInterventions, _ := st.ListInterventions(ctx, terminalTask.ID)
		if len(terminalInterventions) != 0 {
			t.Fatalf("terminal %s cancellation mutated interventions=%+v", state, terminalInterventions)
		}
		for _, kind := range []string{"intervention.cancel", "task.cancelled"} {
			if events, _ := st.CountEvents(ctx, terminalTask.ID, kind); events != 0 {
				t.Fatalf("terminal %s %s events=%d", state, kind, events)
			}
		}
	}
}

func TestReviewEndpointRejectsLifecycleCancelAction(t *testing.T) {
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	task := core.Task{ID: "review-cannot-cancel", Workspace: "demo", State: core.TaskAwaiting, CreatedAt: time.Now().UTC()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.BearerToken, server.Workspace = "token", "demo"
	request := httptest.NewRequest(http.MethodPost, "/v1/tasks/"+task.ID+"/review?workspace_id=demo", strings.NewReader(`{"action":"cancel","reason_code":"obsolete"}`))
	request.Header.Set("Authorization", "Bearer token")
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("review cancel status=%d body=%s", response.Code, response.Body.String())
	}
	unchanged, err := st.GetTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	interventions, _ := st.ListInterventions(ctx, task.ID)
	if unchanged.State != core.TaskAwaiting || len(interventions) != 0 {
		t.Fatalf("task=%+v interventions=%+v", unchanged, interventions)
	}
}

func TestReviewRoundRetryHTTPIsAuthorizedActionableAndIdempotent(t *testing.T) {
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	task := core.Task{ID: "retry-review-http", Workspace: "demo", Repo: "api", Branch: "conveyor/task-retry-review-http", BaseBranch: "main", State: core.TaskRunning, NextStage: core.StageReview, CreatedAt: time.Now().UTC()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	for seat, state := range []core.WorkOrderState{core.WorkOrderCompleted, core.WorkOrderTimedOut} {
		id := fmt.Sprintf("%s-review-1-seat-%d", task.ID, seat+1)
		if err := st.CreateJob(ctx, core.Job{ID: id, TaskID: task.ID, Stage: core.StageReview, State: core.JobDone}); err != nil {
			t.Fatal(err)
		}
		deadline := time.Time{}
		if state == core.WorkOrderTimedOut {
			deadline = time.Now().Add(-time.Minute)
		}
		createMemoryWorkOrderInState(t, st, ctx, core.WorkOrder{ID: id, TaskID: task.ID, JobID: id, Stage: core.StageReview, State: state, ExecutionDeadline: deadline, ReviewRound: 1, ReviewSeat: seat + 1, LastFailureMessage: "worker retries exhausted"})
	}
	if err := st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"number": 9, "head_sha": "head-9"})}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		Workspace: "demo", WorkOrderQueueTimeout: time.Hour,
		Repos:   []config.Repo{{Name: "api", GitHub: "acme/api", Base: "main"}},
		Routing: config.Routing{Stages: map[string]config.StageRoute{"review": {Execution: config.ExecutionMCP, TimeoutText: "1h"}}},

		Review: config.ReviewPanel{Seats: []config.ReviewSeat{{}, {}}},
	}
	provider := func(context.Context) (*config.Config, error) { return cfg, nil }
	service := &workorder.Service{Store: st, ConfigProvider: provider, ReviewTarget: func(context.Context, string, string) (githubtrigger.ReviewTarget, error) {
		return githubtrigger.ReviewTarget{Number: 9, HeadSHA: "head-9"}, nil
	}}
	server := NewServer(st)
	server.BearerToken, server.Workspace, server.ConfigProvider, server.WorkOrders = "token", "demo", provider, service

	activity := httptest.NewRecorder()
	server.Handler().ServeHTTP(activity, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/tasks/"+task.ID+"/activity?workspace_id=demo", nil)))
	if activity.Code != http.StatusOK || !strings.Contains(activity.Body.String(), `"needs_attention":true`) || !strings.Contains(activity.Body.String(), `"review_recovery"`) || !strings.Contains(activity.Body.String(), `"prior_round":1`) {
		t.Fatalf("activity status=%d body=%s", activity.Code, activity.Body.String())
	}
	reviews := httptest.NewRecorder()
	server.Handler().ServeHTTP(reviews, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/reviews?workspace_id=demo", nil)))
	if reviews.Code != http.StatusOK || !strings.Contains(reviews.Body.String(), task.ID) || !strings.Contains(reviews.Body.String(), `"needs_attention":true`) {
		t.Fatalf("reviews status=%d body=%s", reviews.Code, reviews.Body.String())
	}
	call := func(token, requestID, reason string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/v1/tasks/"+task.ID+"/review-round/retry?workspace_id=demo", strings.NewReader(fmt.Sprintf(`{"request_id":%q,"reason":%q}`, requestID, reason)))
		request.Header.Set("Content-Type", "application/json")
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		return response
	}
	if response := call("", "retry-1", "review worker timed out"); response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status=%d body=%s", response.Code, response.Body.String())
	}
	if response := call("token", "retry-1", ""); response.Code != http.StatusBadRequest {
		t.Fatalf("missing reason status=%d body=%s", response.Code, response.Body.String())
	}
	first := call("token", "retry-1", "review worker timed out")
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), `"new_round":2`) || strings.Count(first.Body.String(), `"review_round":2`) != 2 {
		t.Fatalf("first status=%d body=%s", first.Code, first.Body.String())
	}
	if duplicate := call("token", "retry-1", "review worker timed out"); duplicate.Code != http.StatusOK || !strings.Contains(duplicate.Body.String(), `"new_round":2`) {
		t.Fatalf("duplicate status=%d body=%s", duplicate.Code, duplicate.Body.String())
	}
	if conflict := call("token", "retry-1", "different reason"); conflict.Code != http.StatusConflict {
		t.Fatalf("conflict status=%d body=%s", conflict.Code, conflict.Body.String())
	}
}

func TestInterruptedReviewRecoveryHTTPIsAuthorizedAtomicAndIdempotent(t *testing.T) {
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	task := core.Task{ID: "interrupted-review-http", Workspace: "demo", Repo: "api", State: core.TaskRunning, NextStage: core.StageReview, CreatedAt: time.Now().UTC()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	for seat, order := range []core.WorkOrder{
		{State: core.WorkOrderCompleted},
		{State: core.WorkOrderQueued, RetrySuppressed: true, LastAttemptOutcome: core.WorkOrderOutcomeExpired},
	} {
		id := fmt.Sprintf("%s-review-1-seat-%d", task.ID, seat+1)
		order.ID, order.TaskID, order.JobID, order.Stage, order.ReviewRound, order.ReviewSeat = id, task.ID, id, core.StageReview, 1, seat+1
		if err := st.CreateJob(ctx, core.Job{ID: id, TaskID: task.ID, Stage: core.StageReview, State: core.JobPending}); err != nil {
			t.Fatal(err)
		}
		createMemoryWorkOrderInState(t, st, ctx, order)
	}
	provider := func(context.Context) (*config.Config, error) {
		return &config.Config{Workspace: "demo", WorkOrderQueueTimeout: time.Hour}, nil
	}
	server := NewServer(st)
	server.BearerToken, server.Workspace, server.ConfigProvider = "token", "demo", provider
	server.WorkOrders = &workorder.Service{Store: st, ConfigProvider: provider}
	call := func(token, requestID string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/v1/tasks/"+task.ID+"/review-round/recover?workspace_id=demo", strings.NewReader(fmt.Sprintf(`{"request_id":%q}`, requestID)))
		request.Header.Set("Content-Type", "application/json")
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		return response
	}
	if response := call("", "recover-1"); response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status=%d", response.Code)
	}
	first := call("token", "recover-1")
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), `"review_round":1`) || !strings.Contains(first.Body.String(), `"recovered_orders"`) || !strings.Contains(first.Body.String(), `"retained_orders"`) {
		t.Fatalf("first status=%d body=%s", first.Code, first.Body.String())
	}
	if duplicate := call("token", "recover-1"); duplicate.Code != http.StatusOK || duplicate.Body.String() != first.Body.String() {
		t.Fatalf("duplicate status=%d body=%s", duplicate.Code, duplicate.Body.String())
	}
	if conflict := call("token", "recover-2"); conflict.Code != http.StatusConflict {
		t.Fatalf("conflict status=%d body=%s", conflict.Code, conflict.Body.String())
	}
	activity := httptest.NewRecorder()
	server.Handler().ServeHTTP(activity, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/tasks/"+task.ID+"/activity?workspace_id=demo", nil)))
	if activity.Code != http.StatusOK || strings.Contains(activity.Body.String(), `"interrupted_review_recovery"`) {
		t.Fatalf("recovery action remained visible status=%d body=%s", activity.Code, activity.Body.String())
	}
}

func TestTerminalTaskHTTPRetainsReviewWithoutInterruptedRecovery(t *testing.T) {
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	task := core.Task{ID: "merged-retained-review-http", Workspace: "demo", Repo: "api", State: core.TaskMerged, CreatedAt: time.Now().UTC()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	job := core.Job{ID: task.ID + "-review-1-seat-1", TaskID: task.ID, Stage: core.StageReview, State: core.JobPending}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	order := core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageReview, State: core.WorkOrderQueued, ReviewRound: 1, ReviewSeat: 1, RetrySuppressed: true}
	createMemoryWorkOrderInState(t, st, ctx, order)
	if err := st.AppendEvent(ctx, core.Event{TaskID: task.ID, JobID: job.ID, Kind: "review.completed", Payload: core.JSONPayload(map[string]any{
		"review_work_order_id": order.ID, "review_round": 1, "review_seat": 1, "verdict": "approve", "summary": "retained approval",
	})}); err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.Workspace = "demo"
	activity := httptest.NewRecorder()
	server.Handler().ServeHTTP(activity, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/tasks/"+task.ID+"/activity?workspace_id=demo", nil)))
	if activity.Code != http.StatusOK || strings.Contains(activity.Body.String(), `"interrupted_review_recovery"`) || !strings.Contains(activity.Body.String(), `"summary":"retained approval"`) {
		t.Fatalf("terminal review projection status=%d body=%s", activity.Code, activity.Body.String())
	}
}

// TestRetiredTaskHoldRouteAnswersGone proves the per-task hold route is a
// non-mutating tombstone (DEC-125(3); component-http-api): every admitted body
// answers 410 task_hold_retired with no task lookup, write, or event.
func TestRetiredTaskHoldRouteAnswersGone(t *testing.T) {
	st := store.NewMemory()
	server := NewServer(st)
	server.BearerToken, server.Workspace = "token", "demo"
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	if err := st.CreateTask(ctx, core.Task{ID: "hold-task", Workspace: "demo", Repo: "api", State: core.TaskQueued, NextStage: core.StageTriage, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	before, err := st.GetTask(ctx, "hold-task")
	if err != nil {
		t.Fatal(err)
	}
	beforeEvents, err := st.ListEvents(ctx, "hold-task")
	if err != nil {
		t.Fatal(err)
	}
	request := func(taskID, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPut, "/v1/tasks/"+taskID+"/hold", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer token")
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, req)
		return response
	}
	for _, call := range []struct{ taskID, body string }{
		{"hold-task", `{"hold":true}`}, {"hold-task", `{"hold":false}`}, {"hold-task", `{}`}, {"hold-task", `not json`}, {"absent-task", `{"hold":true}`},
	} {
		response := request(call.taskID, call.body)
		var body map[string]string
		if err := json.Unmarshal(response.Body.Bytes(), &body); response.Code != http.StatusGone || err != nil || body["error"] != "task_hold_retired" || !strings.Contains(body["message"], "DEC-125") {
			t.Fatalf("%s %s status=%d body=%s", call.taskID, call.body, response.Code, response.Body.String())
		}
	}
	after, err := st.GetTask(ctx, "hold-task")
	if err != nil || after.Hold || after.State != before.State {
		t.Fatalf("retired route changed the task: %+v err=%v", after, err)
	}
	afterEvents, err := st.ListEvents(ctx, "hold-task")
	if err != nil || len(afterEvents) != len(beforeEvents) {
		t.Fatalf("retired route appended events: before=%d after=%+v err=%v", len(beforeEvents), afterEvents, err)
	}
}

// TestTaskIntakeIsNotHealthGatedAndRefusesHold keeps intake open without a
// live worker and refuses the retired hold input (DEC-125(3)).
func TestTaskIntakeIsNotHealthGatedAndRefusesHold(t *testing.T) {
	st := store.NewMemory()
	cfg := &config.Config{Workspace: "demo", Execution: config.ExecutionPolicy{DefaultMode: "auto", DefaultPlanState: "needed", MergeApproval: true, ImplementConcurrency: 1, ReviewConcurrency: 1}, Routing: config.Routing{Stages: map[string]config.StageRoute{"implement": {}, "review": {Execution: config.ExecutionMCP}}}, Repos: []config.Repo{{Name: "api", Base: "main"}}}
	provider := func(context.Context) (*config.Config, error) { return cfg, nil }
	orders := &workorder.Service{Store: st, ConfigProvider: provider}
	server := NewServer(st)
	server.BearerToken, server.Workspace, server.ConfigProvider, server.WorkOrders = "token", "demo", provider, orders
	server.GenerateTaskTitle = func(_ context.Context, task core.Task) (string, error) { return task.Body, nil }
	historical, err := json.Marshal(core.Task{ID: "historical", Mode: core.TaskModeAuto})
	if err != nil || bytes.Contains(historical, []byte(`"mode"`)) {
		t.Fatalf("historical task leaked retired mode: %s err=%v", historical, err)
	}
	request := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/tasks", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer token")
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, req)
		return response
	}
	// No worker is enrolled, yet nothing is rejected at intake: serviceability
	// is advisory and orders queue openly. The retired mode input is rejected.
	for _, retired := range []string{"auto", "manual"} {
		response := request(`{"body":"retired input","repo":"api","mode":"` + retired + `"}`)
		if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "mode is retired") {
			t.Fatalf("retired mode %q status=%d body=%s", retired, response.Code, response.Body.String())
		}
	}

	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	countTasks := func() int {
		tasks, err := st.ListTasks(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return len(tasks)
	}
	before := countTasks()
	response := request(`{"body":"held with gates off","repo":"api","hold":true,"spec_approval":false,"merge_approval":false}`)
	var refusal map[string]string
	if err := json.Unmarshal(response.Body.Bytes(), &refusal); response.Code != http.StatusBadRequest || err != nil || refusal["error"] != "task_hold_retired" || !strings.Contains(refusal["message"], "hold is retired (DEC-125)") {
		t.Fatalf("hold status=%d body=%s", response.Code, response.Body.String())
	}
	if response := request(`{"body":"mistyped hold","repo":"api","hold":"yes"}`); response.Code != http.StatusBadRequest {
		t.Fatalf("mistyped hold status=%d body=%s", response.Code, response.Body.String())
	}
	if got := countTasks(); got != before {
		t.Fatalf("refused hold intake created tasks: before=%d after=%d", before, got)
	}
	for _, body := range []string{
		`{"body":"unheld with gates off","repo":"api","hold":false,"spec_approval":false,"merge_approval":false}`,
		`{"body":"omitted hold with gates off","repo":"api","spec_approval":false,"merge_approval":false}`,
	} {
		response := request(body)
		if response.Code != http.StatusCreated || bytes.Contains(response.Body.Bytes(), []byte(`"hold"`)) {
			t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
		}
		var explicit core.Task
		_ = json.Unmarshal(response.Body.Bytes(), &explicit)
		if explicit.SpecApproval || explicit.MergeApproval {
			t.Fatalf("gates task=%+v", explicit)
		}
	}

	if response := request(`{"body":"bad","repo":"api","mode":"turbo"}`); response.Code != http.StatusBadRequest {
		t.Fatalf("invalid mode status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestCreateTaskRequiresBearerToken(t *testing.T) {
	st := store.NewMemory()
	created := make(chan string, 1)
	s := NewServer(st)
	s.Repos = []string{"api"}
	s.Workspace = "test"
	s.BearerToken = "secret-token"
	s.GenerateTaskTitle = func(context.Context, core.Task) (string, error) { return "Fix it", nil }
	s.OnCreate = func(_ context.Context, id string) { created <- id }
	h := s.Handler()
	body := []byte(`{"body":"fix it","repo":"api"}`)

	for _, tc := range []struct {
		name   string
		header string
	}{
		{name: "missing"},
		{name: "wrong", header: "Bearer wrong-token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/tasks", bytes.NewReader(body))
			req.Header.Set("Authorization", tc.header)
			res := httptest.NewRecorder()
			h.ServeHTTP(res, req)
			if res.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want %d", res.Code, http.StatusUnauthorized)
			}
		})
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/tasks", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer secret-token")
	res := httptest.NewRecorder()
	h.ServeHTTP(res, req)
	if res.Code != http.StatusCreated {
		t.Fatalf("status = %d, want %d: %s", res.Code, http.StatusCreated, res.Body.String())
	}
	select {
	case <-created:
	default:
		t.Fatal("authorized task was not dispatched")
	}

	tasks, err := st.ListTasks(store.WithActor(context.Background(), store.SystemActor()))
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 {
		t.Fatalf("created tasks = %d, want 1", len(tasks))
	}
}

func TestCreateTaskDependencyValidationReturnsStructuredError(t *testing.T) {
	st := store.NewMemory()
	server := NewServer(st)
	server.BearerToken, server.Workspace = "token", "demo"
	server.Repos = []string{"api"}
	titleCalls := 0
	server.GenerateTaskTitle = func(context.Context, core.Task) (string, error) {
		titleCalls++
		return "unused", nil
	}
	request := httptest.NewRequest(
		http.MethodPost,
		"/v1/tasks?workspace_id=demo",
		strings.NewReader(`{"body":"dependent work","repo":"api","depends_on":["missing"]}`),
	)
	request.Header.Set("Authorization", "Bearer token")
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)

	if response.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if contentType := response.Header().Get("Content-Type"); contentType != "application/json" {
		t.Fatalf("content-type=%q", contentType)
	}
	var envelope struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode error envelope: %v body=%s", err, response.Body.String())
	}
	if envelope.Error != "invalid_dependencies" || !strings.Contains(envelope.Message, "invalid depends_on") {
		t.Fatalf("error envelope=%+v", envelope)
	}
	if titleCalls != 0 {
		t.Fatalf("dependency validation called title generation %d times", titleCalls)
	}
}

func TestRemoveTaskDependencyRESTIsAuditedAndIdempotent(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	dependency := core.Task{ID: "unlink-dependency", Workspace: "demo", Repo: "api", State: core.TaskRunning, CreatedAt: time.Now().UTC()}
	dependent := core.Task{ID: "unlink-dependent", Workspace: "demo", Repo: "ui", State: core.TaskRunning, CreatedAt: time.Now().UTC()}
	if err := st.CreateTask(ctx, dependency); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateTaskWithDependencies(ctx, dependent, []string{dependency.ID}); err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	call := func(token, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodDelete,
			"/v1/tasks/"+dependent.ID+"/dependencies/"+dependency.ID+"?workspace_id=demo",
			strings.NewReader(body))
		request.Header.Set("Authorization", token)
		request.Header.Set("X-Conveyor-Actor", "operator-1")
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		return response
	}
	if response := call("", `{"reason":"manual resolution","request_id":"unlink-rest"}`); response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status=%d body=%s", response.Code, response.Body.String())
	}
	if response := call("Bearer token", `{"reason":"manual resolution"}`); response.Code != http.StatusBadRequest {
		t.Fatalf("missing request_id status=%d body=%s", response.Code, response.Body.String())
	}
	response := call("Bearer token", `{"request_id":"unlink-rest"}`)
	if response.Code != http.StatusOK {
		t.Fatalf("unlink status=%d body=%s", response.Code, response.Body.String())
	}
	var result store.DependencyRemovalResult
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || !result.Removed {
		t.Fatalf("unlink result=%+v err=%v", result, err)
	}
	retry := call("Bearer token", `{"request_id":"unlink-rest"}`)
	if retry.Code != http.StatusOK || !strings.Contains(retry.Body.String(), `"removed":false`) {
		t.Fatalf("retry status=%d body=%s", retry.Code, retry.Body.String())
	}
	events, err := st.ListEvents(ctx, dependent.ID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, event := range events {
		if event.Kind == "task.dependency_removed" {
			found = event.ActorID == "user:local-operator" && strings.Contains(string(event.Payload), `"request_id":"unlink-rest"`) && strings.Contains(string(event.Payload), `"reason":""`)
		}
	}
	if !found {
		t.Fatalf("audited removal event missing: %+v", events)
	}
}

func TestAddTaskDependencyRESTMapsStatusesAndReturnsUpdatedTask(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	for _, task := range []core.Task{
		{ID: "link-rest-dependent", Workspace: "demo", State: core.TaskRunning, CreatedAt: time.Now().UTC()},
		{ID: "link-rest-dependency", Workspace: "demo", State: core.TaskRunning, CreatedAt: time.Now().UTC()},
		{ID: "link-rest-third", Workspace: "demo", State: core.TaskRunning, CreatedAt: time.Now().UTC()},
		{ID: "link-rest-terminal", Workspace: "demo", State: core.TaskClosed, CreatedAt: time.Now().UTC()},
	} {
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	server := NewServer(st)
	server.Workspace, server.BearerToken = "demo", "token"
	call := func(taskID, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/v1/tasks/"+taskID+"/dependencies?workspace_id=demo", strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer token")
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		return response
	}
	if response := call("link-rest-dependent", `{}`); response.Code != http.StatusBadRequest {
		t.Fatalf("missing fields status=%d body=%s", response.Code, response.Body.String())
	}
	response := call("link-rest-dependent", `{"depends_on_task_id":"link-rest-dependency","reason":"deliver first","request_id":"link-rest-1"}`)
	if response.Code != http.StatusOK {
		t.Fatalf("link status=%d body=%s", response.Code, response.Body.String())
	}
	var result store.DependencyAdditionResult
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || !result.Added || len(result.Task.Dependencies) != 1 || result.Task.Dependencies[0].ID != "link-rest-dependency" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if response = call("link-rest-dependent", `{"depends_on_task_id":"missing","reason":"missing","request_id":"link-rest-missing"}`); response.Code != http.StatusNotFound {
		t.Fatalf("missing task status=%d body=%s", response.Code, response.Body.String())
	}
	if response = call("link-rest-dependent", `{"depends_on_task_id":"link-rest-terminal","reason":"terminal","request_id":"link-rest-terminal"}`); response.Code != http.StatusConflict {
		t.Fatalf("terminal status=%d body=%s", response.Code, response.Body.String())
	}
	if response = call("link-rest-dependent", `{"depends_on_task_id":"link-rest-dependent","reason":"self","request_id":"link-rest-self"}`); response.Code != http.StatusConflict {
		t.Fatalf("self status=%d body=%s", response.Code, response.Body.String())
	}
	if response = call("link-rest-dependency", `{"depends_on_task_id":"link-rest-third","reason":"second","request_id":"link-rest-2"}`); response.Code != http.StatusOK {
		t.Fatalf("second link status=%d body=%s", response.Code, response.Body.String())
	}
	if response = call("link-rest-third", `{"depends_on_task_id":"link-rest-dependent","reason":"cycle","request_id":"link-rest-cycle"}`); response.Code != http.StatusConflict {
		t.Fatalf("cycle status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestCreateTaskAlwaysGeneratesTitleBeforePersistenceAndRejectsTitleInput(t *testing.T) {
	st := store.NewMemory()
	s := NewServer(st)
	s.Repos = []string{"api"}
	s.Workspace = "demo"
	s.BearerToken = "token"
	generated := 0
	s.GenerateTaskTitle = func(_ context.Context, task core.Task) (string, error) {
		generated++
		if task.Body != "Describe the requested change" || task.Repo != "api" || task.Source != "dashboard" {
			t.Fatalf("title input = %+v", task)
		}
		return "Generated task title", nil
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/tasks", strings.NewReader(`{"body":"Describe the requested change","repo":"api","source":"dashboard","spec_approval":false,"merge_approval":true}`))
	request.Header.Set("Authorization", "Bearer token")
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusCreated {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var task core.Task
	if err := json.Unmarshal(response.Body.Bytes(), &task); err != nil {
		t.Fatal(err)
	}
	if generated != 1 || task.Title != "Generated task title" || task.Body != "Describe the requested change" || task.Mode != "" || task.Hold || task.SpecApproval || !task.MergeApproval {
		t.Fatalf("generated=%d task=%+v", generated, task)
	}
	persisted, err := st.GetTask(store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo"), task.ID)
	if err != nil || persisted.Title != "Generated task title" {
		t.Fatalf("persisted=%+v err=%v", persisted, err)
	}

	explicit := httptest.NewRequest(http.MethodPost, "/v1/tasks", strings.NewReader(`{"title":"Keep this title","body":"Other context","repo":"api"}`))
	explicit.Header.Set("Authorization", "Bearer token")
	explicitResponse := httptest.NewRecorder()
	s.Handler().ServeHTTP(explicitResponse, explicit)
	var titled core.Task
	if explicitResponse.Code != http.StatusCreated || json.Unmarshal(explicitResponse.Body.Bytes(), &titled) != nil || titled.Title != "Keep this title" || titled.Body != "Other context" || generated != 1 {
		t.Fatalf("explicit status=%d body=%s generated=%d", explicitResponse.Code, explicitResponse.Body.String(), generated)
	}
}

func TestCreateTaskTitleGenerationFailsClosed(t *testing.T) {
	st := store.NewMemory()
	s := NewServer(st)
	s.Repos, s.Workspace, s.BearerToken = []string{"api"}, "demo", "token"
	s.GenerateTaskTitle = func(context.Context, core.Task) (string, error) { return "", fmt.Errorf("AI unavailable") }
	request := httptest.NewRequest(http.MethodPost, "/v1/tasks", strings.NewReader(`{"body":"Needs a generated title","repo":"api"}`))
	request.Header.Set("Authorization", "Bearer token")
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), "generate task title") {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	tasks, err := st.ListTasks(store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo"))
	if err != nil || len(tasks) != 0 {
		t.Fatalf("tasks=%+v err=%v", tasks, err)
	}
}

func TestGitHubLifecycleAppearsInTaskReadsButNotRetiredFeatureTree(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	task := core.Task{ID: "github-visible", Workspace: "demo", Repo: "api", Title: "Visible lifecycle", State: core.TaskRunning, CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	lifecycle := core.GitHubLifecycle{TaskID: task.ID, Repository: "acme/api", SpecVersion: 1}
	if err := st.QueueGitHubLifecycle(ctx, lifecycle); err != nil {
		t.Fatal(err)
	}
	lifecycle, _, _ = st.GetGitHubLifecycle(ctx, task.ID)
	lifecycle.State = core.GitHubPublicationPublished
	lifecycle.IssueNumber = 42
	lifecycle.IssueURL = "https://github.com/acme/api/issues/42"
	if err := st.UpdateGitHubLifecycle(ctx, lifecycle); err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.Workspace = "demo"
	for _, path := range []string{"/v1/tasks/github-visible", "/v1/tasks/github-visible/activity"} {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		authenticatedMemoryRead(server, request)
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), lifecycle.IssueURL) {
			t.Fatalf("path=%s status=%d body=%s", path, response.Code, response.Body.String())
		}
	}
	// The Requirements read model carries no retired feature hierarchy, and
	// tasks no longer carry a feature field (task 261007-9d50e0). Requirement/blueprint lineage is deposited by
	// planning and rendered from living documents instead.
	request := httptest.NewRequest(http.MethodGet, "/v1/requirements", nil)
	authenticatedMemoryRead(server, request)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK || strings.TrimSpace(response.Body.String()) != "[]" {
		t.Fatalf("requirements status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestRedispatchRequiresInactiveTaskAndAuth(t *testing.T) {
	t.Parallel()
	st := store.NewMemory()
	task := core.Task{ID: "task-1", State: core.TaskAwaiting, NextStage: core.StageImplement}
	if err := st.CreateTask(store.WithActor(context.Background(), store.SystemActor()), task); err != nil {
		t.Fatal(err)
	}
	dispatched := make(chan string, 1)
	s := NewServer(st)
	s.BearerToken = "secret-token"
	s.OnCreate = func(_ context.Context, id string) { dispatched <- id }
	h := s.Handler()

	unauthorized := httptest.NewRecorder()
	h.ServeHTTP(unauthorized, httptest.NewRequest(http.MethodPost, "/v1/tasks/task-1/redispatch", bytes.NewReader([]byte(`{}`))))
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status = %d", unauthorized.Code)
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/tasks/task-1/redispatch", bytes.NewReader([]byte(`{}`)))
	req.Header.Set("Authorization", "Bearer secret-token")
	res := httptest.NewRecorder()
	h.ServeHTTP(res, req)
	if res.Code != http.StatusAccepted {
		t.Fatalf("status = %d: %s", res.Code, res.Body.String())
	}
	updated, err := st.GetTask(store.WithActor(context.Background(), store.SystemActor()), "task-1")
	if err != nil {
		t.Fatal(err)
	}
	if updated.State != core.TaskQueued {
		t.Fatalf("state = %s", updated.State)
	}
	select {
	case id := <-dispatched:
		if id != "task-1" {
			t.Fatalf("dispatched %q", id)
		}
	default:
		t.Fatal("task was not enqueued")
	}
}

func TestRedispatchRepairsAlreadyQueuedTask(t *testing.T) {
	t.Parallel()
	st := store.NewMemory()
	if err := st.CreateTask(store.WithActor(context.Background(), store.SystemActor()), core.Task{ID: "queued-task", State: core.TaskQueued}); err != nil {
		t.Fatal(err)
	}
	dispatched := make(chan string, 1)
	s := NewServer(st)
	s.BearerToken = "token"
	s.OnCreate = func(_ context.Context, id string) { dispatched <- id }
	request := httptest.NewRequest(http.MethodPost, "/v1/tasks/queued-task/redispatch", bytes.NewReader([]byte(`{}`)))
	request.Header.Set("Authorization", "Bearer token")
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	select {
	case id := <-dispatched:
		if id != "queued-task" {
			t.Fatalf("dispatched %q", id)
		}
	default:
		t.Fatal("queued task was not re-enqueued")
	}
}

// A queued task held by a stale order is moved through the order, not a task
// redispatch: the endpoint answers 409 naming the order and enqueues nothing
// (component-durable-queue; DEC-62).
func TestRedispatchRejectsTaskHeldByWorkOrder(t *testing.T) {
	t.Parallel()
	ctx := store.WithActor(context.Background(), store.SystemActor())
	st := store.NewMemory()
	if err := st.CreateTask(ctx, core.Task{ID: "held-task", State: core.TaskQueued, NextStage: core.StageImplement}); err != nil {
		t.Fatal(err)
	}
	orderID := "held-task-implement-1"
	if err := st.CreateJob(ctx, core.Job{ID: orderID, TaskID: "held-task", Stage: core.StageImplement, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := storetest.CreateWorkOrder(ctx, st, core.WorkOrder{ID: orderID, TaskID: "held-task", JobID: orderID, Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: now.Add(-time.Hour), QueueDeadline: now.Add(-time.Second)}); err != nil {
		t.Fatal(err)
	}
	dispatched := make(chan string, 1)
	s := NewServer(st)
	s.BearerToken = "token"
	s.OnCreate = func(_ context.Context, id string) { dispatched <- id }
	request := httptest.NewRequest(http.MethodPost, "/v1/tasks/held-task/redispatch", bytes.NewReader([]byte(`{}`)))
	request.Header.Set("Authorization", "Bearer token")
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusConflict || response.Header().Get(refusalErrorCodeHeader) != core.TaskStageHeldCode || orderID == "" {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	select {
	case id := <-dispatched:
		t.Fatalf("held task %s was enqueued", id)
	default:
	}
}

func TestRedispatchMapsEnqueueRaceToNotFound(t *testing.T) {
	t.Parallel()
	base := store.NewMemory()
	if err := base.CreateTask(store.WithActor(t.Context(), store.SystemActor()), core.Task{ID: "raced-task", State: core.TaskQueued}); err != nil {
		t.Fatal(err)
	}
	server := NewServer(notFoundRaceStore{Store: base, failEnsure: true})
	server.BearerToken = "token"
	request := httptest.NewRequest(http.MethodPost, "/v1/tasks/raced-task/redispatch", bytes.NewReader([]byte(`{}`)))
	request.Header.Set("Authorization", "Bearer token")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusNotFound {
		t.Fatalf("status=%d body=%q", response.Code, response.Body.String())
	}
}

func TestRedispatchRecoversParkedTaskAtRecordedStage(t *testing.T) {
	t.Parallel()
	st := store.NewMemory()
	if err := st.CreateTask(store.WithActor(context.Background(), store.SystemActor()), core.Task{ID: "halted", State: core.TaskParked, RecoveryStage: core.StageImplement}); err != nil {
		t.Fatal(err)
	}
	dispatched := make(chan string, 1)
	s := NewServer(st)
	s.BearerToken = "token"
	s.OnCreate = func(_ context.Context, id string) { dispatched <- id }
	// The parked next action offers Recover on this exact route, with no
	// current order (feature-operator-next-action NA-3; task 261021-cd3bf8).
	if err := st.AppendEvent(store.WithActor(context.Background(), store.SystemActor()), core.Event{TaskID: "halted", Kind: "task.state_changed", Payload: core.JSONPayload(map[string]any{"command": "triage.park"})}); err != nil {
		t.Fatal(err)
	}
	read := httptest.NewRequest(http.MethodGet, "/v1/tasks/halted/next-action", nil)
	read.Header.Set("Authorization", "Bearer token")
	readResponse := httptest.NewRecorder()
	s.Handler().ServeHTTP(readResponse, read)
	var action nextaction.NextAction
	if err := json.Unmarshal(readResponse.Body.Bytes(), &action); err != nil || readResponse.Code != http.StatusOK {
		t.Fatalf("next action status=%d err=%v body=%s", readResponse.Code, err, readResponse.Body.String())
	}
	if action.Kind != nextaction.KindParked || len(action.Choices) == 0 || action.Choices[0].ID != "recover" || action.Choices[0].Method != http.MethodPost || action.Choices[0].Path != "/v1/tasks/halted/redispatch" {
		t.Fatalf("parked next action = %+v, want recover first on POST /v1/tasks/halted/redispatch", action)
	}
	request := httptest.NewRequest(action.Choices[0].Method, action.Choices[0].Path, bytes.NewReader([]byte(`{}`)))
	request.Header.Set("Authorization", "Bearer token")
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	persisted, _ := st.GetTask(store.WithActor(context.Background(), store.SystemActor()), "halted")
	if persisted.State != core.TaskQueued || persisted.NextStage != core.StageImplement || persisted.RecoveryStage != "" {
		t.Fatalf("halted task was not recovered: %+v", persisted)
	}
	select {
	case id := <-dispatched:
		if id != "halted" {
			t.Fatalf("dispatched %q", id)
		}
	default:
		t.Fatal("recovered task was not enqueued")
	}
}

func TestRedispatchReturnsConflictForTerminalTaskTransition(t *testing.T) {
	t.Parallel()
	for _, state := range []core.TaskState{core.TaskMerged, core.TaskClosed} {
		state := state
		t.Run(string(state), func(t *testing.T) {
			t.Parallel()
			st := store.NewMemory()
			id := "terminal-" + string(state)
			if err := st.CreateTask(store.WithActor(context.Background(), store.SystemActor()), core.Task{ID: id, State: state, NextStage: core.StageImplement}); err != nil {
				t.Fatal(err)
			}
			s := NewServer(st)
			s.BearerToken = "token"
			request := httptest.NewRequest(http.MethodPost, "/v1/tasks/"+id+"/redispatch", bytes.NewReader([]byte(`{}`)))
			request.Header.Set("Authorization", "Bearer token")
			response := httptest.NewRecorder()
			s.Handler().ServeHTTP(response, request)
			if response.Code != http.StatusConflict {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

func TestReadEndpointsRequireToken(t *testing.T) {
	s := NewServer(store.NewMemory())
	s.BearerToken = "secret-token"
	res := httptest.NewRecorder()
	s.Handler().ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/v1/tasks", nil))
	if res.Code != http.StatusUnauthorized || res.Header().Get("WWW-Authenticate") != "Bearer" {
		t.Fatalf("status = %d, want %d; headers=%v", res.Code, http.StatusUnauthorized, res.Header())
	}
	authorized := httptest.NewRecorder()
	s.Handler().ServeHTTP(authorized, authenticatedMemoryRead(s, httptest.NewRequest(http.MethodGet, "/v1/tasks", nil)))
	if authorized.Code != http.StatusOK {
		t.Fatalf("authorized status = %d, want %d", authorized.Code, http.StatusOK)
	}
}

func TestTaskActivityEnrichesAuthorityConflictCheckpoint(t *testing.T) {
	t.Parallel()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	task := core.Task{ID: "checkpoint-detail", Workspace: "demo", State: core.TaskRunning, CreatedAt: time.Now().UTC()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	job := core.Job{ID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	requirement, firstRequirement, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-checkpoint", Title: "Checkpoint requirement"}, core.RequirementVersion{
		Content: "# Checkpoint requirement", Origin: core.RequirementOriginOperator,
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Resolve authority conflicts."}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, firstRequirement.Version); err != nil {
		t.Fatal(err)
	}
	secondRequirement, err := st.ProposeRequirementVersion(ctx, core.RequirementVersion{
		RequirementID: requirement.ID, Content: "# Updated checkpoint requirement", Origin: core.RequirementOriginOperator,
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Resolve authority conflicts with current guidance."}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, secondRequirement.Version); err != nil {
		t.Fatal(err)
	}
	design, firstDesign, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-checkpoint", Title: "Checkpoint design", Category: "Architecture"}, core.SystemDesignVersion{
		Content: "# Checkpoint design\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/httpapi/**\n```", Origin: core.SystemDesignOriginOperator,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, firstDesign.Version); err != nil {
		t.Fatal(err)
	}
	pendingDesign, err := st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{
		DocumentID: design.ID, Content: "# Updated checkpoint design\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/httpapi/**\n```", Origin: core.SystemDesignOriginOperator,
	})
	if err != nil {
		t.Fatal(err)
	}
	// The same stable ID in another workspace must not affect either current
	// confirmation or pending-proposal state in this task detail response.
	siblingCtx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "sibling")
	siblingDesign, siblingFirst, err := st.CreateSystemDesign(siblingCtx, core.SystemDesign{ID: design.ID, Title: "Sibling checkpoint design", Category: "Architecture"}, core.SystemDesignVersion{
		Content: "# Sibling checkpoint design\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/httpapi/**\n```", Origin: core.SystemDesignOriginOperator,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmSystemDesignVersion(siblingCtx, siblingDesign.ID, siblingFirst.Version); err != nil {
		t.Fatal(err)
	}
	if _, err = st.ProposeSystemDesignVersion(siblingCtx, core.SystemDesignVersion{
		DocumentID: siblingDesign.ID, Content: "# Sibling proposal\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/httpapi/**\n```", Origin: core.SystemDesignOriginOperator,
	}); err != nil {
		t.Fatal(err)
	}
	order := core.WorkOrder{
		ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement, State: core.WorkOrderQueued,
		Checkpoint: &core.WorkOrderCheckpoint{
			DecisionRequest: "Confirm the governing revisions, then direct recovery.",
			Class:           core.WorkOrderCheckpointClassAuthorityConflict,
			Citations: []core.WorkOrderAuthorityConflictCitation{
				{DocumentID: requirement.ID, CitedVersion: firstRequirement.Version, StatementOrSectionID: "REQ-1"},
				{DocumentID: design.ID, CitedVersion: firstDesign.Version},
			},
		},
	}
	if err = storetest.For(st).CreateWorkOrder(ctx, order); err != nil {
		t.Fatal(err)
	}

	server := NewServer(st)
	server.Workspace = "demo"
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/tasks/"+task.ID+"/activity?workspace_id=demo", nil)))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var item struct {
		WorkOrders []struct {
			Checkpoint *checkpointActivityView `json:"checkpoint"`
		} `json:"work_orders"`
	}
	if err = json.Unmarshal(response.Body.Bytes(), &item); err != nil {
		t.Fatal(err)
	}
	if len(item.WorkOrders) != 1 || item.WorkOrders[0].Checkpoint == nil {
		t.Fatalf("work orders=%+v", item.WorkOrders)
	}
	checkpoint := item.WorkOrders[0].Checkpoint
	if checkpoint.DecisionRequest != order.Checkpoint.DecisionRequest || len(checkpoint.Citations) != 2 {
		t.Fatalf("checkpoint=%+v", checkpoint)
	}
	// Confirming version 2 renamed the requirement from its heading, so the
	// citation reads the live title (req-document-operating-surfaces AC-6.1).
	if got := checkpoint.Citations[0]; got.DocumentKind != "requirement" || got.DocumentTitle != "Updated checkpoint requirement" || requirement.Title != "Checkpoint requirement" ||
		got.CurrentConfirmedVersion != secondRequirement.Version || !got.NewerConfirmed || len(got.PendingProposals) != 0 {
		t.Fatalf("requirement citation=%+v", got)
	}
	if got := checkpoint.Citations[1]; got.DocumentKind != "system_design" || got.DocumentTitle != design.Title ||
		got.CurrentConfirmedVersion != firstDesign.Version || got.NewerConfirmed || len(got.PendingProposals) != 1 ||
		got.PendingProposals[0].Version != pendingDesign.Version || got.PendingProposals[0].OriginType != "operator" {
		t.Fatalf("system design citation=%+v", got)
	}
}

// Pending proposals keep their workspace projection and count as operator
// decisions, and their origin task carries no warning or attention of its own
// (req-260810-23b69f REQ-1, REQ-3, AC-1.1; req-operator-next-action AC-2.7).
func TestPendingProposalsProjectionAttentionWithoutATaskWarning(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	task := core.Task{ID: "proposal-origin", Workspace: "demo", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}
	attentionTask := core.Task{ID: "attention-task", Workspace: "demo", State: core.TaskAwaiting, GateKind: core.GateKindPlanApproval, CreatedAt: time.Now().UTC()}
	for _, candidate := range []core.Task{task, attentionTask} {
		if err := st.CreateTask(ctx, candidate); err != nil {
			t.Fatal(err)
		}
	}
	siblingCtx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "sibling")
	if err := st.CreateTask(siblingCtx, core.Task{ID: "sibling-attention", Workspace: "sibling", State: core.TaskParked, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	design, designVersion, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-pending", Title: "Pending design", Category: "Architecture"}, core.SystemDesignVersion{
		Content: "# Pending design\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/httpapi/**\n```", Origin: core.SystemDesignOriginImplementation, OriginTaskID: task.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	requirement, requirementVersion, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-pending", Title: "Pending requirement"}, core.RequirementVersion{
		Content: "# Pending requirement", Origin: core.RequirementOriginOperator,
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Surface pending authority."}},
	})
	if err != nil {
		t.Fatal(err)
	}
	decision, err := st.ProposeDecision(ctx, core.Decision{Statement: "Pending decision", Context: "Operator attention", AlternativesRejected: "Hidden proposals", Origin: core.DecisionOriginImplementation, OriginTaskID: task.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err = st.CreateJob(ctx, core.Job{ID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobRunning}); err != nil {
		t.Fatal(err)
	}
	order := core.WorkOrder{ID: task.ID + "-implement-1", TaskID: task.ID, JobID: task.ID + "-implement-1", Stage: core.StageImplement, State: core.WorkOrderQueued}
	if err = storetest.For(st).CreateWorkOrder(ctx, order); err != nil {
		t.Fatal(err)
	}
	claimed, err := storetest.For(st).ClaimWorkOrder(ctx, order.ID, core.WorkOrderClaim{SessionID: "proposal-session", ClientToken: "token", Lease: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	claimed.State = core.WorkOrderSubmitted
	if err = storetest.For(st).UpdateWorkOrder(ctx, claimed, core.WorkOrderCmdSubmitForReview); err != nil {
		t.Fatal(err)
	}

	server := NewServer(st)
	server.BearerToken, server.Workspace = "operator-token", "demo"
	request := httptest.NewRequest(http.MethodGet, "/v1/pending-proposals?workspace_id=demo", nil)
	request.Header.Set("Authorization", "Bearer operator-token")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var projection pendingProposalsResponse
	if err = json.Unmarshal(response.Body.Bytes(), &projection); err != nil {
		t.Fatal(err)
	}
	if len(projection.Items) != 3 || projection.Attention.TaskCount != 1 || projection.Attention.OperatorDecisions != 4 || projection.Attention.PendingProposalCount != 3 || projection.Attention.Total != projection.Attention.OperatorDecisions {
		t.Fatalf("projection=%+v", projection)
	}
	for _, item := range projection.Items {
		if item.ID == "" || item.Title == "" || item.Tier == "" || item.OriginType == "" || item.ProposedAt.IsZero() || item.AgeSeconds < 0 {
			t.Fatalf("incomplete projection item=%+v", item)
		}
	}
	for _, forbidden := range []string{`"href"`, `"route"`, `"hash"`} {
		if strings.Contains(response.Body.String(), forbidden) {
			t.Fatalf("projection leaked UI navigation field %s: %s", forbidden, response.Body.String())
		}
	}
	detail := httptest.NewRecorder()
	server.Handler().ServeHTTP(detail, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/tasks/"+task.ID+"/activity?workspace_id=demo", nil)))
	if detail.Code != http.StatusOK || strings.Contains(detail.Body.String(), `"pending_authority"`) || strings.Contains(detail.Body.String(), `"needs_attention":true`) ||
		strings.Contains(detail.Body.String(), `"proposal_claim_waiting"`) || strings.Contains(detail.Body.String(), `"waiting_proposals"`) {
		t.Fatalf("detail status=%d body=%s", detail.Code, detail.Body.String())
	}
	activity := httptest.NewRecorder()
	server.Handler().ServeHTTP(activity, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/activity?workspace_id=demo", nil)))
	if activity.Code != http.StatusOK || !strings.Contains(activity.Body.String(), `"id":"`+task.ID+`"`) || strings.Contains(activity.Body.String(), `"pending_authority"`) || strings.Contains(activity.Body.String(), `"proposal_claim_waiting"`) {
		t.Fatalf("activity status=%d body=%s", activity.Code, activity.Body.String())
	}
	reviews := httptest.NewRecorder()
	server.Handler().ServeHTTP(reviews, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/reviews?workspace_id=demo", nil)))
	if reviews.Code != http.StatusOK || strings.Contains(reviews.Body.String(), `"id":"`+task.ID+`"`) {
		t.Fatalf("reviews listed a task for its pending proposal: status=%d body=%s", reviews.Code, reviews.Body.String())
	}
	operations := httptest.NewRecorder()
	server.Handler().ServeHTTP(operations, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/task-operations?workspace_id=demo", nil)))
	if operations.Code != http.StatusOK || !strings.Contains(operations.Body.String(), `"id":"`+task.ID+`"`) {
		t.Fatalf("task operations status=%d body=%s", operations.Code, operations.Body.String())
	}

	if _, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, designVersion.Version); err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, requirementVersion.Version); err != nil {
		t.Fatal(err)
	}
	if _, err = st.DismissDecision(store.WithActor(ctx, store.Actor{ID: "operator", Role: "operator"}), decision.ID); err != nil {
		t.Fatal(err)
	}
	detail = httptest.NewRecorder()
	server.Handler().ServeHTTP(detail, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/tasks/"+task.ID+"/activity?workspace_id=demo", nil)))
	if detail.Code != http.StatusOK || strings.Contains(detail.Body.String(), `"pending_authority"`) ||
		strings.Contains(detail.Body.String(), `"proposal_claim_waiting"`) || strings.Contains(detail.Body.String(), `"waiting_proposals"`) {
		t.Fatalf("resolved detail status=%d body=%s", detail.Code, detail.Body.String())
	}
	activity = httptest.NewRecorder()
	server.Handler().ServeHTTP(activity, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/activity?workspace_id=demo", nil)))
	if activity.Code != http.StatusOK || !strings.Contains(activity.Body.String(), `"id":"`+task.ID+`"`) || strings.Contains(activity.Body.String(), `"pending_authority"`) {
		t.Fatalf("resolved activity status=%d body=%s", activity.Code, activity.Body.String())
	}
	reviews = httptest.NewRecorder()
	server.Handler().ServeHTTP(reviews, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/reviews?workspace_id=demo", nil)))
	if reviews.Code != http.StatusOK || strings.Contains(reviews.Body.String(), `"id":"`+task.ID+`"`) {
		t.Fatalf("resolved reviews status=%d body=%s", reviews.Code, reviews.Body.String())
	}
	remaining, err := st.ListPendingProposals(ctx)
	if err != nil || len(remaining) != 0 {
		t.Fatalf("remaining=%+v err=%v", remaining, err)
	}
	request = httptest.NewRequest(http.MethodGet, "/v1/pending-proposals?workspace_id=demo", nil)
	request.Header.Set("Authorization", "Bearer operator-token")
	response = httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if err = json.Unmarshal(response.Body.Bytes(), &projection); err != nil {
		t.Fatal(err)
	}
	if len(projection.Items) != 0 || projection.Attention.TaskCount != 1 || projection.Attention.PendingProposalCount != 0 || projection.Attention.Total != 1 {
		t.Fatalf("zero-proposal attention changed task count: %+v", projection)
	}
}

func TestTaskContextProposalSignalsAttention(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	task := core.Task{ID: "context-attention", Workspace: "demo", Repo: "conveyor", State: core.TaskRunning, CreatedAt: time.Now().UTC()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	requirement, version, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-context-attention", Title: "Context attention"}, core.RequirementVersion{
		Content: "# Context attention", Origin: core.RequirementOriginOperator,
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Surface proposed task context on the origin task."}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, version.Version); err != nil {
		t.Fatal(err)
	}
	if _, suppressed, proposeErr := st.ProposeTaskContext(ctx, core.TaskContextProposalInput{
		TaskID: task.ID, TargetKind: core.TaskContextProposalRequirement, TargetID: requirement.ID,
		Source: core.TaskContextProposalTriage, Justification: "This requirement governs the task outcome.",
	}); proposeErr != nil || suppressed {
		t.Fatalf("suppressed=%t err=%v", suppressed, proposeErr)
	}

	server := NewServer(st)
	server.BearerToken, server.Workspace = "operator-token", "demo"
	request := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, path+"?workspace_id=demo", nil)))
		return response
	}

	pending := request("/v1/pending-proposals")
	var projection pendingProposalsResponse
	if pending.Code != http.StatusOK || json.Unmarshal(pending.Body.Bytes(), &projection) != nil || len(projection.Items) != 0 ||
		projection.Attention.TaskCount != 0 || projection.Attention.PendingProposalCount != 0 || projection.Attention.Total != 0 {
		t.Fatalf("pending status=%d projection=%+v body=%s", pending.Code, projection, pending.Body.String())
	}
	detail := request("/v1/tasks/" + task.ID + "/activity")
	if detail.Code != http.StatusOK || strings.Contains(detail.Body.String(), `"needs_attention":true`) {
		t.Fatalf("detail status=%d body=%s", detail.Code, detail.Body.String())
	}
	// The attention comes from the context_proposal row, and nothing is withheld
	// (req-intake-and-triage AC-7.3; feature-operator-next-action NA-3).
	if strings.Contains(detail.Body.String(), `"proposal_claim_waiting"`) || strings.Contains(detail.Body.String(), `"pending_authority"`) {
		t.Fatalf("context proposal reported a claim wait: %s", detail.Body.String())
	}
	action := readNextActionKind(t, server, task.ID)
	if action.Kind == "context_proposal" {
		t.Fatalf("next action kind = %s, historical proposal must not select a row", action.Kind)
	}
	activity := request("/v1/activity")
	if activity.Code != http.StatusOK || strings.Contains(activity.Body.String(), `"needs_attention":true`) {
		t.Fatalf("activity status=%d body=%s", activity.Code, activity.Body.String())
	}
	operations := request("/v1/task-operations")
	if operations.Code != http.StatusOK || strings.Contains(operations.Body.String(), `"needs_attention":true`) {
		t.Fatalf("operations status=%d body=%s", operations.Code, operations.Body.String())
	}
	reviews := request("/v1/reviews")
	if reviews.Code != http.StatusOK || strings.Contains(reviews.Body.String(), `"id":"`+task.ID+`"`) {
		t.Fatalf("reviews status=%d body=%s", reviews.Code, reviews.Body.String())
	}
	jobID := task.ID + "-implement-1"
	if err = st.CreateJob(ctx, core.Job{ID: jobID, TaskID: task.ID, Stage: core.StageImplement, State: core.JobRunning}); err != nil {
		t.Fatal(err)
	}
	order := core.WorkOrder{ID: jobID, TaskID: task.ID, JobID: jobID, Stage: core.StageImplement, State: core.WorkOrderQueued}
	if err = storetest.For(st).CreateWorkOrder(ctx, order); err != nil {
		t.Fatal(err)
	}
	claimed, claimErr := storetest.For(st).ClaimWorkOrder(ctx, order.ID, core.WorkOrderClaim{SessionID: "context-attention-session", ClientToken: "token", Lease: time.Minute})
	if claimErr != nil {
		t.Fatal(claimErr)
	}
	claimed.State = core.WorkOrderSubmitted
	if err = storetest.For(st).UpdateWorkOrder(ctx, claimed, core.WorkOrderCmdSubmitForReview); err != nil {
		t.Fatal(err)
	}
	detail = request("/v1/tasks/" + task.ID + "/activity")
	if detail.Code != http.StatusOK || strings.Contains(detail.Body.String(), `"needs_attention":true`) {
		t.Fatalf("submitted detail status=%d body=%s", detail.Code, detail.Body.String())
	}

	if _, err = st.DismissTaskContextProposal(ctx, task.ID, core.TaskContextProposalRequirement, requirement.ID); err != nil {
		t.Fatal(err)
	}
	pending = request("/v1/pending-proposals")
	if json.Unmarshal(pending.Body.Bytes(), &projection) != nil || projection.Attention.TaskCount != 0 || projection.Attention.Total != 0 {
		t.Fatalf("resolved projection=%+v body=%s", projection, pending.Body.String())
	}
	if action := readNextActionKind(t, server, task.ID); action.Kind == "context_proposal" || action.Actor == nextaction.ActorOperator {
		t.Fatalf("dismissed context proposal still needs the operator: %s/%s", action.Actor, action.Kind)
	}
}

func TestActivityIncludesAllTasksWhileReviewsStayFiltered(t *testing.T) {
	st := store.NewMemory()
	for _, task := range []core.Task{
		{ID: "running", State: core.TaskRunning, CreatedAt: time.Now()},
		{ID: "awaiting", State: core.TaskAwaiting, CreatedAt: time.Now()},
	} {
		if err := st.CreateTask(store.WithActor(context.Background(), store.SystemActor()), task); err != nil {
			t.Fatal(err)
		}
	}
	handler := authenticatedMemoryHandler(NewServer(st))
	activity := httptest.NewRecorder()
	handler.ServeHTTP(activity, httptest.NewRequest(http.MethodGet, "/v1/activity", nil))
	if activity.Code != http.StatusOK || !bytes.Contains(activity.Body.Bytes(), []byte(`"id":"running"`)) {
		t.Fatalf("activity status=%d body=%s", activity.Code, activity.Body.String())
	}
	reviews := httptest.NewRecorder()
	handler.ServeHTTP(reviews, httptest.NewRequest(http.MethodGet, "/v1/reviews", nil))
	if reviews.Code != http.StatusOK || bytes.Contains(reviews.Body.Bytes(), []byte(`"id":"running"`)) {
		t.Fatalf("reviews status=%d body=%s", reviews.Code, reviews.Body.String())
	}
}

func TestActivityUsesHumanGateAfterSubmittedOrderRecoversFromRetries(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	task := core.Task{
		ID: "submitted-after-retries", Workspace: "demo", State: core.TaskAwaiting,
		NextStage: core.StageImplement, CreatedAt: time.Now().UTC(),
	}
	job := core.Job{
		ID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement,
		State: core.JobDone,
	}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	const failure = "harness exited before completing work order"
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{
		ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement,
		AutomaticRetryCount: 3, LastFailureMessage: failure,
	}); err != nil {
		t.Fatal(err)
	}
	claimed, err := storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{
		SessionID: "recovered-session", ClientToken: "test-token",
		Lease: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed.State = core.WorkOrderSubmitted
	if err = storetest.For(st).UpdateWorkOrder(ctx, claimed, core.WorkOrderCmdSubmitForReview); err != nil {
		t.Fatal(err)
	}
	if err = st.AppendEvent(ctx, core.Event{
		TaskID: task.ID, JobID: job.ID, Kind: "work_order.child_failed",
		Payload: core.JSONPayload(map[string]any{"reason": failure, "automatic_retry_count": 3}),
		At:      time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	handler := authenticatedMemoryHandler(NewServer(st))
	for _, path := range []string{
		"/v1/activity",
		"/v1/tasks/" + task.ID + "/activity",
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", path, response.Code, response.Body.String())
		}
		body := response.Body.String()
		if !strings.Contains(body, `"state":"awaiting_human"`) || !strings.Contains(body, `"needs_attention":true`) {
			t.Fatalf("%s omitted current human gate: %s", path, body)
		}
		if strings.Contains(body, `"stalled"`) {
			t.Fatalf("%s retained stale stalled projection: %s", path, body)
		}
		if strings.Contains(path, "/tasks/") && (!strings.Contains(body, `"kind":"work_order.child_failed"`) || !strings.Contains(body, failure)) {
			t.Fatalf("%s omitted historical failure event: %s", path, body)
		}
	}
}

func TestTaskActivityExposesLatestAgentProgressWithLabelAndTimestamp(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	task := core.Task{ID: "latest-agent-activity", Workspace: "demo", State: core.TaskRunning, CreatedAt: time.Now().UTC()}
	job := core.Job{ID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobRunning}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement}); err != nil {
		t.Fatal(err)
	}
	if _, err := storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{SessionID: "activity-session", ClientToken: "secret", Lease: time.Minute}); err != nil {
		t.Fatal(err)
	}
	service := &workorder.Service{Store: st}
	if _, err := service.Progress(ctx, job.ID, "activity-session", "Running focused worker tests"); err != nil {
		t.Fatal(err)
	}

	response := httptest.NewRecorder()
	authenticatedMemoryHandler(NewServer(st)).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/tasks/"+task.ID+"/activity", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	body := response.Body.String()
	if !strings.Contains(body, `"last_agent_activity_label":"Progress: Running focused worker tests"`) ||
		!strings.Contains(body, `"last_agent_activity_at":`) ||
		!strings.Contains(body, `"kind":"work_order.progress_reported"`) {
		t.Fatalf("latest agent activity missing: %s", body)
	}
}

func TestAgentActivityLabelTruncatesProgressOnRuneBoundary(t *testing.T) {
	message := strings.Repeat("a", 119) + "é" + " after the boundary"
	label := agentActivityLabel(core.Event{
		Kind:    "work_order.progress_reported",
		Payload: core.JSONPayload(map[string]any{"message": message}),
	})
	if !utf8.ValidString(label) {
		t.Fatalf("label is invalid UTF-8: %q", label)
	}
	want := "Progress: " + strings.Repeat("a", 119) + "…"
	if label != want {
		t.Fatalf("label=%q want=%q", label, want)
	}
}

func TestActivitySurfacesReviewClaimsWithoutTerminalVerdicts(t *testing.T) {
	now := time.Now().UTC()
	ctx := store.WithWorkspace(store.WithActor(context.Background(), store.SystemActor()), "demo")
	st := store.NewMemory()
	task := core.Task{ID: "missing-verdicts", Workspace: "demo", State: core.TaskRunning, CreatedAt: now.Add(-time.Hour)}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	for _, job := range []core.Job{
		{ID: "review-current-job", TaskID: task.ID, Stage: core.StageReview, State: core.JobRunning},
		{ID: "review-expired-job", TaskID: task.ID, Stage: core.StageReview, State: core.JobRunning},
	} {
		if err := st.CreateJob(ctx, job); err != nil {
			t.Fatal(err)
		}
	}
	current := core.WorkOrder{
		ID: "review-current", TaskID: task.ID, JobID: "review-current-job", Stage: core.StageReview,
		State: core.WorkOrderClaimed, ReviewRound: 1, ReviewSeat: 1,
		ExecutionStartedAt: now.Add(-2 * time.Minute), LeaseExpiresAt: now.Add(5 * time.Minute),
	}
	expiredClaim := core.WorkOrder{
		ID: "review-expired", TaskID: task.ID, JobID: "review-expired-job", Stage: core.StageReview,
		State: core.WorkOrderClaimed, ReviewRound: 1, ReviewSeat: 2,
		ExecutionStartedAt: now.Add(-10 * time.Minute), LeaseExpiresAt: now.Add(-5 * time.Minute),
	}
	expired := expiredClaim
	expired.State, expired.LeaseExpiresAt = core.WorkOrderQueued, time.Time{}
	createMemoryWorkOrderInState(t, st, ctx, current)
	createMemoryWorkOrderInState(t, st, ctx, expired)
	if err := st.AppendEvent(ctx, core.Event{
		TaskID: task.ID, JobID: expired.JobID, Kind: "work_order.claimed",
		Payload: core.JSONPayload(expiredClaim), At: now.Add(-10 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	handler := authenticatedMemoryHandler(NewServer(st))
	for _, path := range []string{"/v1/activity", "/v1/tasks/missing-verdicts/activity"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", path, response.Code, response.Body.String())
		}
		for _, expected := range []string{
			`"status":"claimed_without_verdict"`, `"work_order_id":"review-current"`, `"review_seat":1`,
			`"status":"expired_without_verdict"`, `"work_order_id":"review-expired"`, `"review_seat":2`,
		} {
			if !strings.Contains(response.Body.String(), expected) {
				t.Fatalf("%s missing %s: %s", path, expected, response.Body.String())
			}
		}
	}
}

func TestListJobsOmitsInProcessCostAndKeepsWorkerCost(t *testing.T) {
	t.Parallel()
	ctx := store.WithActor(context.Background(), store.SystemActor())
	st := store.NewMemory()
	task := core.Task{ID: "job-cost-wire", State: core.TaskRunning, CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	reportedCost := 1.25
	for _, job := range []core.Job{
		{ID: "in-process", TaskID: task.ID, Runner: "in-process", TokensIn: 17, TokensOut: 3, State: core.JobDone},
		{ID: "worker", TaskID: task.ID, Runner: "external", CostUSD: &reportedCost, State: core.JobDone},
	} {
		if err := st.CreateJob(ctx, job); err != nil {
			t.Fatal(err)
		}
	}
	response := httptest.NewRecorder()
	authenticatedMemoryHandler(NewServer(st)).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/tasks/"+task.ID+"/jobs", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var jobs []map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &jobs); err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 2 || jobs[0]["id"] != "in-process" || jobs[0]["cost_usd"] != nil || jobs[0]["tokens_in"] != float64(17) || jobs[0]["tokens_out"] != float64(3) {
		t.Fatalf("in-process wire job = %+v", jobs)
	}
	if jobs[1]["id"] != "worker" || jobs[1]["cost_usd"] != reportedCost {
		t.Fatalf("worker wire job = %+v", jobs)
	}
}

func TestDashboardIsEmbedded(t *testing.T) {
	response := httptest.NewRecorder()
	NewServer(store.NewMemory()).Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/tasks/example", nil))
	if response.Code != http.StatusOK || !bytes.Contains(response.Body.Bytes(), []byte("Conveyor")) {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

// TestDashboardServesEveryBuiltFile compares the embedded build with the
// committed folder through the handler. Go embed patterns can leave files out
// without an error, and the dev servers that Playwright uses read the files
// from disk (component-http-api v97 invariant 37; DEC-16).
func TestDashboardServesEveryBuiltFile(t *testing.T) {
	handler := NewServer(store.NewMemory()).Handler()
	disk := os.DirFS(".")
	assets := 0
	err := fs.WalkDir(disk, "dashboard", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		want, err := fs.ReadFile(disk, name)
		if err != nil {
			return err
		}
		if strings.HasPrefix(name, "dashboard/assets/") {
			assets++
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, strings.TrimPrefix(name, "dashboard"), nil))
		if response.Code != http.StatusOK {
			t.Errorf("%s: status=%d, want %d", name, response.Code, http.StatusOK)
		} else if !bytes.Equal(response.Body.Bytes(), want) {
			t.Errorf("%s: served %d bytes that differ from the %d bytes on disk", name, response.Body.Len(), len(want))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if assets == 0 {
		t.Fatal("found no file under dashboard/assets")
	}
}

func TestTaskActivityIncludesLatestSpecForHumanGate(t *testing.T) {
	t.Parallel()
	ctx := store.WithActor(context.Background(), store.SystemActor())
	st := store.NewMemory()
	task := core.Task{ID: "spec-gate", State: core.TaskAwaiting, CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	created, err := st.CreateSpecVersion(ctx, core.SpecVersion{
		TaskID: task.ID, Content: "# Proposed change\n\nReview this exact text.", AcceptanceCount: 2,
	})
	if err != nil {
		t.Fatal(err)
	}

	response := httptest.NewRecorder()
	authenticatedMemoryHandler(NewServer(st)).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/tasks/spec-gate/activity", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	for _, expected := range [][]byte{
		[]byte(`"needs_attention":true`),
		[]byte(`"work_orders":[]`),
		[]byte(`"checkout_available":true`),
		[]byte(`"checkout_command":"conveyor run spec-gate"`),
		[]byte(`"checkout_guidance":"Runs the task through its governed work-order lifecycle."`),
		[]byte(`"spec":{"task_id":"spec-gate"`),
		[]byte(`"version":` + fmt.Sprint(created.Version)),
		[]byte(`"content":"# Proposed change\n\nReview this exact text."`),
		[]byte(`"approved":false`),
	} {
		if !bytes.Contains(response.Body.Bytes(), expected) {
			t.Fatalf("activity body does not contain %s: %s", expected, response.Body.String())
		}
	}
}

func TestTaskActivitySurfacesAttachmentsExcludingAuditTranscripts(t *testing.T) {
	t.Parallel()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	task := core.Task{ID: "attach-task", Workspace: "demo", State: core.TaskRunning, CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	// Operator-supplied attachment (task_context role, defaulted from empty).
	if _, err := st.CreateArtifact(ctx, core.Artifact{Name: "design.png", ContentType: "image/png", TaskID: task.ID}, testimage.PNG("design")); err != nil {
		t.Fatal(err)
	}
	// Conveyor-generated audit transcript must never appear as an attachment.
	if _, err := st.CreateArtifact(ctx, core.Artifact{Name: "triage-transcript.json", ContentType: "application/json", TaskID: task.ID, Role: core.ArtifactRoleGeneratedAudit}, []byte("{}")); err != nil {
		t.Fatal(err)
	}

	server := NewServer(st)
	server.Workspace = "demo"
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/tasks/attach-task/activity?workspace_id=demo", nil)))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	for _, expected := range [][]byte{
		[]byte(`"attachments":[`),
		[]byte(`"name":"design.png"`),
		[]byte(`"content_type":"image/png"`),
		[]byte(`"download_url":"/v1/artifacts/`),
	} {
		if !bytes.Contains(response.Body.Bytes(), expected) {
			t.Fatalf("activity body does not contain %s: %s", expected, response.Body.String())
		}
	}
	if bytes.Contains(response.Body.Bytes(), []byte("triage-transcript.json")) {
		t.Fatalf("audit transcript leaked into attachments: %s", response.Body.String())
	}
}

func TestTaskActivityOmitsAttachmentsWhenNone(t *testing.T) {
	t.Parallel()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	if err := st.CreateTask(ctx, core.Task{ID: "bare-task", Workspace: "demo", State: core.TaskRunning, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.Workspace = "demo"
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/tasks/bare-task/activity?workspace_id=demo", nil)))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if !bytes.Contains(response.Body.Bytes(), []byte(`"attachments":[]`)) {
		t.Fatalf("expected empty attachments array: %s", response.Body.String())
	}
}

func TestTaskActivityFailsClosedWhenMergeReadinessCannotBeResolved(t *testing.T) {
	t.Parallel()
	ctx := store.WithActor(context.Background(), store.SystemActor())
	st := store.NewMemory()
	task := core.Task{ID: "readiness-error", State: core.TaskApproved, CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.OnMergeReadiness = func(context.Context, core.Task) (dispatch.MergeReadiness, error) {
		return dispatch.MergeReadiness{}, githubtrigger.CategorizeError(fmt.Errorf("github unavailable"))
	}

	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/tasks/readiness-error/activity", nil)))
	if response.Code != http.StatusServiceUnavailable || !strings.Contains(response.Body.String(), "resolve merge readiness") {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestTaskActivityProvidesRunCommandAfterPushedBranchEvent(t *testing.T) {
	t.Parallel()
	ctx := store.WithActor(context.Background(), store.SystemActor())
	st := store.NewMemory()
	task := core.Task{ID: "pushed-task", State: core.TaskAwaiting, CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendEvent(ctx, core.Event{
		TaskID: task.ID, Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]string{"url": "https://example.test/pr/1"}),
	}); err != nil {
		t.Fatal(err)
	}

	response := httptest.NewRecorder()
	authenticatedMemoryHandler(NewServer(st)).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/tasks/pushed-task/activity", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	for _, expected := range [][]byte{
		[]byte(`"checkout_available":true`),
		[]byte(`"checkout_command":"conveyor run pushed-task"`),
	} {
		if !bytes.Contains(response.Body.Bytes(), expected) {
			t.Fatalf("activity body does not contain %s: %s", expected, response.Body.String())
		}
	}
}

func TestPullToLocalProvidesRunCommandBeforePush(t *testing.T) {
	t.Parallel()
	ctx := store.WithActor(context.Background(), store.SystemActor())
	st := store.NewMemory()
	if err := st.CreateTask(ctx, core.Task{ID: "assigned-only", State: core.TaskAwaiting, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.BearerToken = "token"
	request := httptest.NewRequest(http.MethodPost, "/v1/tasks/assigned-only/review", bytes.NewReader([]byte(`{"action":"pull_to_local","reason_code":"needs-human"}`)))
	request.Header.Set("Authorization", "Bearer token")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusAccepted || !bytes.Contains(response.Body.Bytes(), []byte(`"checkout_command":"conveyor run assigned-only"`)) {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	interventions, err := st.ListInterventions(ctx, "assigned-only")
	if err != nil {
		t.Fatal(err)
	}
	if len(interventions) != 1 || interventions[0].Action != core.InterventionPull {
		t.Fatalf("pull-to-local interventions = %+v", interventions)
	}
}

func TestReviewMapsInterventionRacesToNotFound(t *testing.T) {
	t.Run("ordinary intervention", func(t *testing.T) {
		base := store.NewMemory()
		if err := base.CreateTask(store.WithActor(t.Context(), store.SystemActor()), core.Task{ID: "raced-review", State: core.TaskAwaiting, CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		server := NewServer(notFoundRaceStore{Store: base, failIntervention: true})
		server.BearerToken = "token"
		request := httptest.NewRequest(http.MethodPost, "/v1/tasks/raced-review/review", bytes.NewBufferString(`{"action":"pull_to_local","reason_code":"race"}`))
		request.Header.Set("Authorization", "Bearer token")
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		if response.Code != http.StatusNotFound {
			t.Fatalf("status=%d body=%q", response.Code, response.Body.String())
		}
	})

	t.Run("plan revision intervention", func(t *testing.T) {
		_, base, server, taskID, _ := newPlanRevisionReviewServer(t)
		server.Store = notFoundRaceStore{Store: base, failIntervention: true}
		request := httptest.NewRequest(http.MethodPost, "/v1/tasks/"+taskID+"/review", bytes.NewBufferString(`{"action":"redirect","reason_code":"plan-revision-approved","comment":"Proceed."}`))
		request.Header.Set("Authorization", "Bearer token")
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		if response.Code != http.StatusNotFound {
			t.Fatalf("status=%d body=%q", response.Code, response.Body.String())
		}
	})
}

func TestReviewRedirectRecordsReasonAndRequeues(t *testing.T) {
	st := store.NewMemory()
	task := core.Task{ID: "task-review", Workspace: "test", Repo: "api", State: core.TaskAwaiting, RecoveryStage: core.StageImplement, CreatedAt: time.Now()}
	if err := st.CreateTask(store.WithActor(context.Background(), store.SystemActor()), task); err != nil {
		t.Fatal(err)
	}
	requeued := make(chan string, 1)
	s := NewServer(st)
	s.BearerToken = "secret-token"
	s.OnIntervention = func(ctx context.Context, task core.Task, _ core.Job, intervention core.Intervention) error {
		if intervention.Action != core.InterventionRedirect {
			return nil
		}
		if _, err := taskops.New(st).Perform(ctx, task.ID, taskops.Command{Kind: core.TaskInterventionRedirect, NextStage: task.RecoveryStage, ProjectStages: true}); err != nil {
			return err
		}
		requeued <- task.ID
		return nil
	}
	h := s.Handler()

	request := httptest.NewRequest(http.MethodPost, "/v1/tasks/task-review/review", bytes.NewReader([]byte(`{
  "action": "redirect",
  "reason_code": "spec-wrong",
  "comment": "Clarify the boundary"
}`)))
	request.Header.Set("Authorization", "Bearer secret-token")
	request.Header.Set("X-Conveyor-Actor", "kidus")
	response := httptest.NewRecorder()
	h.ServeHTTP(response, request)
	if response.Code != http.StatusAccepted {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	select {
	case id := <-requeued:
		if id != task.ID {
			t.Fatalf("requeued = %q", id)
		}
	default:
		t.Fatal("redirect did not requeue task")
	}
	updated, err := st.GetTask(store.WithActor(context.Background(), store.SystemActor()), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.State != core.TaskQueued {
		t.Fatalf("state = %s", updated.State)
	}
	interventions, err := st.ListInterventions(store.WithActor(context.Background(), store.SystemActor()), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(interventions) != 1 || interventions[0].ReasonCode != "spec-wrong" || interventions[0].ActorID != "user:local-operator" {
		t.Fatalf("interventions = %+v", interventions)
	}
	events, err := st.ListEvents(store.WithActor(context.Background(), store.SystemActor()), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 5 || events[1].Kind != core.EventTaskPlanStateChanged || events[2].Kind != "task.state_changed" || events[3].Kind != "pipeline.transition_decided" || events[4].Kind != "intervention.redirect" {
		t.Fatalf("events = %+v", events)
	}
}

func TestPlanRevisionReviewDecisionsUseFixedAuditedContract(t *testing.T) {
	for _, test := range []struct {
		name       string
		body       string
		wantStatus int
		wantTask   core.TaskState
		wantOrder  core.WorkOrderState
		wantReason string
		wantDirect string
	}{
		{name: "approve revision", body: `{"action":"redirect","reason_code":"plan-revision-approved","comment":"Keep compatibility."}`, wantStatus: http.StatusAccepted, wantTask: core.TaskQueued, wantOrder: core.WorkOrderCancelled, wantReason: dispatch.PlanRevisionApprovedReasonCode},
		{name: "decline with direction", body: `{"action":"redirect","reason_code":"plan-revision-declined","comment":"Continue with plan v1."}`, wantStatus: http.StatusAccepted, wantTask: core.TaskQueued, wantOrder: core.WorkOrderQueued, wantReason: dispatch.PlanRevisionDeclinedReasonCode, wantDirect: "Continue with plan v1."},
		{name: "reject", body: `{"action":"reject","reason_code":"plan-revision-rejected"}`, wantStatus: http.StatusAccepted, wantTask: core.TaskClosed, wantOrder: core.WorkOrderCancelled, wantReason: dispatch.PlanRevisionRejectedReasonCode},
		{name: "generic reject is rejected", body: `{"action":"reject","reason_code":"rejected"}`, wantStatus: http.StatusBadRequest, wantTask: core.TaskAwaiting, wantOrder: core.WorkOrderQueued},
		{name: "decline requires direction", body: `{"action":"redirect","reason_code":"plan-revision-declined","comment":" "}`, wantStatus: http.StatusBadRequest, wantTask: core.TaskAwaiting, wantOrder: core.WorkOrderQueued},
		{name: "generic redirect is rejected", body: `{"action":"redirect","reason_code":"spec-wrong"}`, wantStatus: http.StatusBadRequest, wantTask: core.TaskAwaiting, wantOrder: core.WorkOrderQueued},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, st, server, taskID, orderID := newPlanRevisionReviewServer(t)
			request := httptest.NewRequest(http.MethodPost, "/v1/tasks/"+taskID+"/review", bytes.NewBufferString(test.body))
			request.Header.Set("Authorization", "Bearer token")
			request.Header.Set("X-Conveyor-Actor", "operator")
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, request)
			if response.Code != test.wantStatus {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
			task, _ := st.GetTask(ctx, taskID)
			order, _ := st.GetWorkOrder(ctx, orderID)
			if task.State != test.wantTask || order.State != test.wantOrder || order.OperatorDirection != test.wantDirect {
				t.Fatalf("task=%+v order=%+v", task, order)
			}
			interventions, _ := st.ListInterventions(ctx, taskID)
			if test.wantStatus == http.StatusBadRequest {
				if len(interventions) != 0 {
					t.Fatalf("rejected decision recorded interventions=%+v", interventions)
				}
				return
			}
			if len(interventions) != 1 || interventions[0].ReasonCode != test.wantReason || interventions[0].ActorID != "user:local-operator" {
				t.Fatalf("interventions=%+v", interventions)
			}
		})
	}
}

func postPlanRevisionClose(server *Server, taskID string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/v1/tasks/"+taskID+"/close", bytes.NewBufferString(`{"reason":"obsolete"}`))
	request.Header.Set("Authorization", "Bearer token")
	request.Header.Set("X-Conveyor-Actor", "operator")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	return response
}

// requirePlanRevisionCancelled proves cancel left the gate through the ordinary
// terminal sweep: the task closes, the contested queued order is cancelled, and
// the audit is the one any cancel writes (req-task-lifecycle-and-queue REQ-8,
// AC-8.1).
func requirePlanRevisionCancelled(t *testing.T, ctx context.Context, st store.Store, response *httptest.ResponseRecorder, taskID, orderID string) {
	t.Helper()
	// The close route answers 200 with the task on every success.
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"state":"closed"`) {
		t.Fatalf("close status=%d body=%s", response.Code, response.Body.String())
	}
	task, err := st.GetTask(ctx, taskID)
	if err != nil || task.State != core.TaskClosed {
		t.Fatalf("task=%+v err=%v", task, err)
	}
	order, err := st.GetWorkOrder(ctx, orderID)
	if err != nil || order.State != core.WorkOrderCancelled {
		t.Fatalf("contested order=%+v err=%v", order, err)
	}
	interventions, err := st.ListInterventions(ctx, taskID)
	if err != nil || len(interventions) != 1 || interventions[0].Action != core.InterventionCancel || interventions[0].ReasonCode != "obsolete" {
		t.Fatalf("interventions=%+v err=%v", interventions, err)
	}
	for _, kind := range []string{"intervention.cancel", "task.cancelled", "work_order.cancelled"} {
		if count, countErr := st.CountEvents(ctx, taskID, kind); countErr != nil || count != 1 {
			t.Fatalf("%s events=%d err=%v", kind, count, countErr)
		}
	}
}

func TestCloseAtPlanRevisionGateCancelsContestedOrder(t *testing.T) {
	ctx, st, server, taskID, orderID := newPlanRevisionReviewServer(t)
	order, err := st.GetWorkOrder(ctx, orderID)
	if err != nil || order.State != core.WorkOrderQueued {
		t.Fatalf("contested order=%+v err=%v", order, err)
	}
	if _, pending, gateErr := dispatch.PendingPlanRevisionGate(ctx, st, taskID); gateErr != nil || !pending {
		t.Fatalf("plan-revision gate pending=%t err=%v", pending, gateErr)
	}
	requirePlanRevisionCancelled(t, ctx, st, postPlanRevisionClose(server, taskID), taskID, orderID)
}

// An unreadable gate refuses recover, redispatch, and claims, and it does not
// refuse cancel, which is how an operator leaves it.
func TestCloseAtUnreadablePlanRevisionGateCancelsContestedOrder(t *testing.T) {
	ctx, st, server, taskID, orderID := newPlanRevisionReviewServer(t)
	if err := st.AppendEvent(ctx, core.Event{TaskID: taskID, Kind: "task.state_changed", At: time.Now().UTC().Add(time.Minute), Payload: []byte(`"not an object"`)}); err != nil {
		t.Fatal(err)
	}
	if _, _, gateErr := dispatch.PendingPlanRevisionGate(ctx, st, taskID); !errors.Is(gateErr, store.ErrPlanRevisionGateUnreadable) {
		t.Fatalf("gate err=%v, want ErrPlanRevisionGateUnreadable", gateErr)
	}
	requirePlanRevisionCancelled(t, ctx, st, postPlanRevisionClose(server, taskID), taskID, orderID)
}

func TestCloseMapsInvalidTransitionToConflictAndHidesOtherFailures(t *testing.T) {
	for _, test := range []struct {
		name       string
		failure    error
		wantStatus int
		wantBody   string
	}{
		{name: "invalid transition", failure: &core.ErrInvalidTransition{Space: core.TaskLifecycle, From: "running", Command: string(core.TaskCancel)}, wantStatus: http.StatusConflict, wantBody: "invalid"},
		{name: "wrapped invalid transition", failure: fmt.Errorf("cancel: %w", &core.ErrInvalidTransition{Space: core.TaskLifecycle, From: "running", Command: string(core.TaskCancel)}), wantStatus: http.StatusConflict, wantBody: "invalid"},
		{name: "terminal", failure: store.ErrTaskTerminal, wantStatus: http.StatusConflict, wantBody: core.TaskTerminalCode},
		{name: "store failure", failure: errors.New("connection detail"), wantStatus: http.StatusInternalServerError, wantBody: "internal server error"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, _, server, taskID, _ := newPlanRevisionReviewServer(t)
			server.OnIntervention = func(context.Context, core.Task, core.Job, core.Intervention) error { return test.failure }
			response := postPlanRevisionClose(server, taskID)
			if response.Code != test.wantStatus || !strings.Contains(response.Body.String(), test.wantBody) || strings.Contains(response.Body.String(), "connection detail") {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

func TestPlanRevisionApprovalIsDurableBeforeImmediatePlanClaim(t *testing.T) {
	_, st, server, taskID, _ := newPlanRevisionReviewServer(t)
	cfg := &config.Config{Workspace: "demo", WorkOrderQueueTimeout: time.Hour, Routing: config.Routing{Stages: map[string]config.StageRoute{
		"spec": {Execution: config.ExecutionMCP, Timeout: time.Hour},
	}}}
	dispatcher := dispatch.New(st, cfg, nil)
	dispatcher.DisableMemoryQueueForTest()
	bundle, err := pack.Load("../../pack")
	if err != nil {
		t.Fatal(err)
	}
	service := &workorder.Service{Store: st, Dispatcher: dispatcher, Pack: bundle, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil }}

	var immediate workorder.Context
	server.OnIntervention = func(ctx context.Context, task core.Task, latest core.Job, intervention core.Intervention) error {
		interventions, listErr := st.ListInterventions(ctx, task.ID)
		if listErr != nil || len(interventions) != 1 || interventions[0].ReasonCode != dispatch.PlanRevisionApprovedReasonCode {
			return fmt.Errorf("approval was not durable before dispatch: interventions=%+v err=%v", interventions, listErr)
		}
		if err := dispatcher.HandleIntervention(ctx, task, latest, intervention); err != nil {
			return err
		}
		if err := dispatcher.DispatchNow(ctx, task.ID); err != nil {
			return err
		}
		orders, err := st.ListTaskWorkOrders(ctx, task.ID)
		if err != nil {
			return err
		}
		planOrder := orders[len(orders)-1]
		claimed, err := storetest.For(st).ClaimWorkOrder(ctx, planOrder.ID, core.WorkOrderClaim{SessionID: "immediate-plan-session", ClientToken: "plan-token", Agent: "codex", Model: "planner", Lease: time.Minute, ExecutionTimeout: time.Hour})
		if err != nil {
			return err
		}
		immediate, err = service.Get(ctx, claimed.ID, claimed.SessionID)
		return err
	}

	request := httptest.NewRequest(http.MethodPost, "/v1/tasks/"+taskID+"/review", bytes.NewBufferString(`{"action":"redirect","reason_code":"plan-revision-approved","comment":"Keep compatibility."}`))
	request.Header.Set("Authorization", "Bearer token")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if immediate.PlanRevision == nil || immediate.PlanRevision.ContestedPlanVersion != 1 || immediate.PlanRevision.Rationale != "the API changed" || immediate.PlanRevision.OperatorDirection != "Keep compatibility." {
		t.Fatalf("immediate plan-revision context=%+v", immediate.PlanRevision)
	}
	for _, required := range []string{"# Plan revision context", "the API changed", "# Operator direction\n\nKeep compatibility."} {
		if !strings.Contains(immediate.RolePrompt, required) {
			t.Errorf("immediate plan prompt missing %q: %s", required, immediate.RolePrompt)
		}
	}
}

func newPlanRevisionReviewServer(t *testing.T) (context.Context, store.Store, *Server, string, string) {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	taskID := "plan-revision-review-" + core.NewTaskID()
	now := time.Now().UTC()
	if err := st.CreateTask(ctx, core.Task{ID: taskID, Workspace: "demo", Repo: "conveyor", PolicyVersion: 1, SpecApproval: true, State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	plan, err := st.CreateSpecVersion(ctx, core.SpecVersion{TaskID: taskID, Content: "approved v1"})
	if err != nil {
		t.Fatal(err)
	}
	if err = st.ApproveSpecVersion(ctx, taskID, plan.Version); err != nil {
		t.Fatal(err)
	}
	orderID := taskID + "-implement-1"
	job := core.Job{ID: orderID, TaskID: taskID, Stage: core.StageImplement, State: core.JobPending}
	order := core.WorkOrder{ID: orderID, TaskID: taskID, JobID: orderID, Stage: core.StageImplement, State: core.WorkOrderQueued, Claimable: true, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour)}
	if _, err = storetest.For(st).CreateStageWorkOrder(ctx, job, order); err != nil {
		t.Fatal(err)
	}
	claimed, err := storetest.For(st).ClaimWorkOrder(ctx, orderID, core.WorkOrderClaim{SessionID: "session", ClientToken: "token", Agent: "codex", Model: "model", Lease: time.Minute, ExecutionTimeout: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = taskops.ExecuteWorkOrder(ctx, st, taskID, core.WorkOrderCmdRequestPlanRevision, func(lease taskops.TaskLease) (store.PlanRevisionRequestResult, error) {
		return st.RequestPlanRevisionCommand(ctx, lease, orderID, core.WorkOrderClaimIdentity{ClaimantID: claimed.ClaimantID, SessionID: claimed.SessionID}, "the API changed")
	}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Workspace: "demo", WorkOrderQueueTimeout: time.Hour, Routing: config.Routing{Stages: map[string]config.StageRoute{
		"spec": {Execution: config.ExecutionMCP, Timeout: time.Hour}, "implement": {Execution: config.ExecutionMCP, Timeout: time.Hour},
	}}}
	dispatcher := dispatch.New(st, cfg, nil)
	dispatcher.DisableMemoryQueueForTest()
	server := NewServer(st)
	server.Workspace = "demo"
	server.BearerToken = "token"
	server.OnIntervention = dispatcher.HandleIntervention
	return ctx, st, server, taskID, orderID
}

func TestReviewApprovalWithoutReviewedHeadConflictsBeforeIntervention(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	task := core.Task{ID: "missing-reviewed-head", Workspace: "demo", Repo: "api", State: core.TaskRunning, NextStage: core.StageReview, CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	gate, err := taskops.New(st).Perform(ctx, task.ID, taskops.Command{Kind: core.TaskGateMerge, RecoveryStage: core.StageImplement, ProjectStages: true})
	if err != nil {
		t.Fatal(err)
	}
	job := core.Job{ID: task.ID + "-review", TaskID: task.ID, Stage: core.StageReview, State: core.JobDone}
	if err = st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	d := dispatch.New(st, &config.Config{Workspace: "demo"}, nil)
	s := NewServer(st)
	s.BearerToken = "token"
	s.OnIntervention = d.HandleIntervention
	request := httptest.NewRequest(http.MethodPost, "/v1/tasks/"+task.ID+"/review", bytes.NewReader([]byte(`{"action":"approve","reason_code":"approved"}`)))
	request.Header.Set("Authorization", "Bearer token")
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), dispatch.MergeHeadMissingCode) {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	current, err := st.GetTask(ctx, task.ID)
	if err != nil || current.State != gate.Task.State {
		t.Fatalf("task=%+v err=%v", current, err)
	}
	interventions, err := st.ListInterventions(ctx, task.ID)
	if err != nil || len(interventions) != 0 {
		t.Fatalf("interventions=%+v err=%v", interventions, err)
	}
}

func TestApprovedTaskRedirectAndRejectConflictWithoutIntervention(t *testing.T) {
	for _, action := range []core.InterventionAction{core.InterventionRedirect, core.InterventionReject} {
		t.Run(string(action), func(t *testing.T) {
			st := store.NewMemory()
			task := core.Task{ID: "approved-" + string(action), State: core.TaskApproved, CreatedAt: time.Now()}
			if err := st.CreateTask(store.WithActor(t.Context(), store.SystemActor()), task); err != nil {
				t.Fatal(err)
			}
			s := NewServer(st)
			s.BearerToken = "token"
			request := httptest.NewRequest(http.MethodPost, "/v1/tasks/"+task.ID+"/review", bytes.NewReader([]byte(fmt.Sprintf(`{"action":%q,"reason_code":"operator-decision"}`, action))))
			request.Header.Set("Authorization", "Bearer token")
			response := httptest.NewRecorder()
			s.Handler().ServeHTTP(response, request)
			if response.Code != http.StatusConflict {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
			interventions, err := st.ListInterventions(store.WithActor(t.Context(), store.SystemActor()), task.ID)
			if err != nil || len(interventions) != 0 {
				t.Fatalf("interventions=%+v err=%v", interventions, err)
			}
		})
	}
}

func TestConcurrentReviewApprovalReturnsConflictForLoser(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	task := core.Task{ID: "concurrent-approval", Workspace: "demo", Repo: "api", State: core.TaskRunning, NextStage: core.StageReview, ReviewedHeadSHA: "reviewed-head", CreatedAt: time.Now()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if _, err := taskops.New(st).Perform(ctx, task.ID, taskops.Command{Kind: core.TaskGateMerge, RecoveryStage: core.StageImplement, ProjectStages: true}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, core.Job{ID: task.ID + "-review", TaskID: task.ID, Stage: core.StageReview, State: core.JobDone}); err != nil {
		t.Fatal(err)
	}
	d := dispatch.New(st, &config.Config{Workspace: "demo"}, nil)
	s := NewServer(st)
	s.BearerToken = "token"
	s.OnIntervention = d.HandleIntervention
	handler := s.Handler()
	responses := make(chan int, 2)
	start := make(chan struct{})
	for range 2 {
		go func() {
			<-start
			request := httptest.NewRequest(http.MethodPost, "/v1/tasks/"+task.ID+"/review", bytes.NewReader([]byte(`{"action":"approve","reason_code":"approved"}`)))
			request.Header.Set("Authorization", "Bearer token")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			responses <- response.Code
		}()
	}
	close(start)
	statuses := []int{<-responses, <-responses}
	slices.Sort(statuses)
	if !slices.Equal(statuses, []int{http.StatusAccepted, http.StatusConflict}) {
		t.Fatalf("statuses=%v", statuses)
	}
	interventions, err := st.ListInterventions(ctx, task.ID)
	if err != nil || len(interventions) != 1 {
		t.Fatalf("interventions=%+v err=%v", interventions, err)
	}
}

func TestReviewRequiresReasonCodeAndHumanGate(t *testing.T) {
	st := store.NewMemory()
	if err := st.CreateTask(store.WithActor(context.Background(), store.SystemActor()), core.Task{ID: "running", State: core.TaskRunning, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateTask(store.WithActor(context.Background(), store.SystemActor()), core.Task{ID: "parked", State: core.TaskParked, RecoveryStage: core.StageTriage, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	s := NewServer(st)
	s.BearerToken = "token"
	h := s.Handler()

	request := httptest.NewRequest(http.MethodPost, "/v1/tasks/running/review", bytes.NewReader([]byte(`{"action":"approve","reason_code":"approved"}`)))
	request.Header.Set("Authorization", "Bearer token")
	response := httptest.NewRecorder()
	h.ServeHTTP(response, request)
	if response.Code != http.StatusConflict {
		t.Fatalf("running task status = %d", response.Code)
	}

	request = httptest.NewRequest(http.MethodPost, "/v1/tasks/parked/review", bytes.NewReader([]byte(`{"action":"approve","reason_code":"approved"}`)))
	request.Header.Set("Authorization", "Bearer token")
	response = httptest.NewRecorder()
	h.ServeHTTP(response, request)
	if response.Code != http.StatusConflict {
		t.Fatalf("parked task status = %d", response.Code)
	}
	parkedInterventions, err := st.ListInterventions(store.WithActor(context.Background(), store.SystemActor()), "parked")
	if err != nil || len(parkedInterventions) != 0 {
		t.Fatalf("parked interventions=%+v err=%v", parkedInterventions, err)
	}

	if _, err := taskops.New(st).Perform(store.WithActor(context.Background(), store.SystemActor()), "running", taskops.Command{Kind: core.TaskJobFail}); err != nil {
		t.Fatal(err)
	}
	request = httptest.NewRequest(http.MethodPost, "/v1/tasks/running/review", bytes.NewReader([]byte(`{"action":"approve"}`)))
	request.Header.Set("Authorization", "Bearer token")
	response = httptest.NewRecorder()
	h.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("missing reason status = %d", response.Code)
	}

	if _, err := taskops.New(st).Perform(store.WithActor(context.Background(), store.SystemActor()), "running", taskops.Command{Kind: core.TaskInterventionApproveReview}); err != nil {
		t.Fatal(err)
	}
	request = httptest.NewRequest(http.MethodPost, "/v1/tasks/running/review", bytes.NewReader([]byte(`{"action":"approve","reason_code":"approved"}`)))
	request.Header.Set("Authorization", "Bearer token")
	response = httptest.NewRecorder()
	h.ServeHTTP(response, request)
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "merge operation") {
		t.Fatalf("approved review status=%d body=%s", response.Code, response.Body.String())
	}
	interventions, err := st.ListInterventions(store.WithActor(context.Background(), store.SystemActor()), "running")
	if err != nil || len(interventions) != 0 {
		t.Fatalf("interventions=%+v err=%v", interventions, err)
	}
}

func TestMergeTaskRequiresAuthAndConfirmedMergedState(t *testing.T) {
	t.Parallel()
	st := store.NewMemory()
	ctx := store.WithActor(context.Background(), store.SystemActor())
	if err := st.CreateTask(ctx, core.Task{ID: "approved", State: core.TaskApproved, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	s := NewServer(st)
	s.BearerToken = "token"
	mergeCalls := 0
	s.OnMerge = func(ctx context.Context, task core.Task, _ core.Actor) error {
		mergeCalls++
		if task.State == core.TaskApproved {
			_, err := taskops.New(st).Perform(ctx, task.ID, taskops.Command{Kind: core.TaskMergeConfirm, ProjectStages: true})
			return err
		}
		return nil
	}
	h := s.Handler()

	unauthorized := httptest.NewRecorder()
	h.ServeHTTP(unauthorized, httptest.NewRequest(http.MethodPost, "/v1/tasks/approved/merge", nil))
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status=%d", unauthorized.Code)
	}
	for range 2 {
		request := httptest.NewRequest(http.MethodPost, "/v1/tasks/approved/merge", nil)
		request.Header.Set("Authorization", "Bearer token")
		response := httptest.NewRecorder()
		h.ServeHTTP(response, request)
		if response.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
		}
	}
	current, err := st.GetTask(ctx, "approved")
	if err != nil || current.State != core.TaskMerged || mergeCalls != 2 {
		t.Fatalf("task=%+v mergeCalls=%d err=%v", current, mergeCalls, err)
	}
}

func TestMergeTaskDoesNotReportUnconfirmedSuccess(t *testing.T) {
	t.Parallel()
	st := store.NewMemory()
	if err := st.CreateTask(store.WithActor(context.Background(), store.SystemActor()), core.Task{ID: "approved", State: core.TaskApproved}); err != nil {
		t.Fatal(err)
	}
	s := NewServer(st)
	s.BearerToken = "token"
	s.OnMerge = func(context.Context, core.Task, core.Actor) error { return nil }
	request := httptest.NewRequest(http.MethodPost, "/v1/tasks/approved/merge", nil)
	request.Header.Set("Authorization", "Bearer token")
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), dispatch.MergeUnconfirmedCode) {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

type observedStore struct {
	store.Store
	listTasksCalls           int
	listWorkOrdersCalls      int
	listScopedOrdersCalls    int
	lastScopedOrderTaskIDs   []string
	listPendingCalls         int
	pendingProjectionCalls   int
	listJobsCalls            int
	listEventsCalls          int
	listInterventionsCalls   int
	listActivityMarkersCalls int
	getLatestJobCalls        int
	listEventsAfterCalls     int
	readTaskEventStreamCalls int
	activityInputTaskIDs     []string
	afterHook                func()
}

func (s *observedStore) SupportsUnscopedActivity() bool { return true }

func (s *observedStore) ListTasks(ctx context.Context) ([]core.Task, error) {
	s.listTasksCalls++
	return s.Store.ListTasks(ctx)
}

func (s *observedStore) ListWorkOrders(ctx context.Context) ([]core.WorkOrder, error) {
	s.listWorkOrdersCalls++
	return s.Store.ListWorkOrders(ctx)
}

func (s *observedStore) ListWorkOrdersForTasks(ctx context.Context, taskIDs []string) ([]core.WorkOrder, error) {
	s.listScopedOrdersCalls++
	s.lastScopedOrderTaskIDs = append([]string(nil), taskIDs...)
	return s.Store.ListWorkOrdersForTasks(ctx, taskIDs)
}

func (s *observedStore) ListPendingProposals(ctx context.Context) ([]core.PendingProposal, error) {
	s.listPendingCalls++
	return s.Store.ListPendingProposals(ctx)
}

func (s *observedStore) PendingProposalsProjectionPage(ctx context.Context, page store.PageQuery) ([]core.PendingProposal, int, error) {
	s.pendingProjectionCalls++
	return s.Store.PendingProposalsProjectionPage(ctx, page)
}

func (s *observedStore) ListJobs(ctx context.Context, taskID string) ([]core.Job, error) {
	s.listJobsCalls++
	return s.Store.ListJobs(ctx, taskID)
}

func (s *observedStore) ListEvents(ctx context.Context, taskID string) ([]core.Event, error) {
	s.listEventsCalls++
	return s.Store.ListEvents(ctx, taskID)
}

// ListCompactEvents counts as a ledger read beside ListEvents.
func (s *observedStore) ListCompactEvents(ctx context.Context, taskID string) ([]core.Event, error) {
	s.listEventsCalls++
	return s.Store.ListCompactEvents(ctx, taskID)
}

func (s *observedStore) ListInterventions(ctx context.Context, taskID string) ([]core.Intervention, error) {
	s.listInterventionsCalls++
	return s.Store.ListInterventions(ctx, taskID)
}

func (s *observedStore) ListActivityMarkers(ctx context.Context) ([]store.ActivityMarker, error) {
	s.listActivityMarkersCalls++
	return s.Store.ListActivityMarkers(ctx)
}

func (s *observedStore) ListActivityMarkersForTasks(ctx context.Context, taskIDs []string) ([]store.ActivityMarker, error) {
	s.listActivityMarkersCalls++
	return s.Store.ListActivityMarkersForTasks(ctx, taskIDs)
}

// ReadActivityInputs is the activity marker read and its one order selection.
func (s *observedStore) ReadActivityInputs(ctx context.Context, taskIDs []string, now time.Time) (store.ActivityInputs, error) {
	s.listActivityMarkersCalls++
	s.activityInputTaskIDs = append([]string(nil), taskIDs...)
	return s.Store.ReadActivityInputs(ctx, taskIDs, now)
}

func (s *observedStore) GetLatestJob(ctx context.Context, taskID string) (core.Job, bool, error) {
	s.getLatestJobCalls++
	return s.Store.GetLatestJob(ctx, taskID)
}

func (s *observedStore) ListEventsAfter(ctx context.Context, taskID string, afterID int64) ([]core.Event, error) {
	s.listEventsAfterCalls++
	events, err := s.Store.ListEventsAfter(ctx, taskID, afterID)
	if s.afterHook != nil {
		s.afterHook()
	}
	return events, err
}

func (s *observedStore) ReadTaskEventStream(ctx context.Context, query store.TaskEventStreamQuery) (store.TaskEventStreamPage, error) {
	s.readTaskEventStreamCalls++
	page, err := s.Store.ReadTaskEventStream(ctx, query)
	if s.afterHook != nil {
		s.afterHook()
	}
	return page, err
}

func TestPendingProposalsEndpointUsesOnlyBoundedStoreProjection(t *testing.T) {
	base := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	if err := base.CreateTask(ctx, core.Task{ID: "attention", Workspace: "demo", State: core.TaskAwaiting, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	observed := &observedStore{Store: base}
	// One direct call of each read shows that its counter works.
	_, _, projectionErr := observed.PendingProposalsProjectionPage(ctx, store.PageQuery{Limit: 1})
	_, tasksErr := observed.ListTasks(ctx)
	_, markersErr := observed.ListActivityMarkers(ctx)
	_, ordersErr := observed.ListWorkOrders(ctx)
	_, proposalsErr := observed.ListPendingProposals(ctx)
	if err := errors.Join(projectionErr, tasksErr, markersErr, ordersErr, proposalsErr); err != nil {
		t.Fatal(err)
	}
	if observed.pendingProjectionCalls != 1 || observed.listTasksCalls != 1 || observed.listActivityMarkersCalls != 1 || observed.listWorkOrdersCalls != 1 || observed.listPendingCalls != 1 {
		t.Fatalf("direct calls: projection=%d tasks=%d markers=%d orders=%d proposals=%d", observed.pendingProjectionCalls,
			observed.listTasksCalls, observed.listActivityMarkersCalls, observed.listWorkOrdersCalls, observed.listPendingCalls)
	}
	*observed = observedStore{Store: base}
	server := NewServer(observed)
	server.Workspace = "demo"
	server.BearerToken = "token"
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/v1/pending-proposals?workspace_id=demo", nil)
	request.Header.Set("Authorization", "Bearer token")
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if observed.pendingProjectionCalls != 1 || observed.listTasksCalls != 0 || observed.listActivityMarkersCalls != 0 || observed.listWorkOrdersCalls != 0 || observed.listPendingCalls != 0 {
		t.Fatalf("projection=%d tasks=%d markers=%d orders=%d proposals=%d", observed.pendingProjectionCalls,
			observed.listTasksCalls, observed.listActivityMarkersCalls, observed.listWorkOrdersCalls, observed.listPendingCalls)
	}
}

func TestActivityIndexAvoidsPerTaskHistoryQueries(t *testing.T) {
	base := store.NewMemory()
	for _, id := range []string{"one", "two", "three"} {
		if err := base.CreateTask(store.WithActor(context.Background(), store.SystemActor()), core.Task{ID: id, State: core.TaskQueued}); err != nil {
			t.Fatal(err)
		}
	}
	observed := &observedStore{Store: base}
	response := httptest.NewRecorder()
	authenticatedMemoryHandler(NewServer(observed)).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/activity", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if observed.listActivityMarkersCalls != 1 || observed.listJobsCalls != 0 || observed.listEventsCalls != 0 || observed.listInterventionsCalls != 0 {
		t.Fatalf("activity query calls = markers:%d jobs:%d events:%d interventions:%d",
			observed.listActivityMarkersCalls, observed.listJobsCalls, observed.listEventsCalls, observed.listInterventionsCalls)
	}
	// The marker read returns its one order selection, so the page's orders
	// are never read a second time (component-web-task-surfaces invariant 17).
	if observed.listScopedOrdersCalls != 0 || len(observed.activityInputTaskIDs) != 3 {
		t.Fatalf("activity order scope calls=%d input task_ids=%v", observed.listScopedOrdersCalls, observed.activityInputTaskIDs)
	}
}

// TestInboxReadsActivityMarkersOnce pins GET /v1/next-actions to one marker
// read: the projection reuses the rows the inbox already read for LastEventAt
// (component-web-task-surfaces invariant 19).
func TestInboxReadsActivityMarkersOnce(t *testing.T) {
	base := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	for i := 0; i < 3; i++ {
		if err := base.CreateTask(ctx, core.Task{
			ID: fmt.Sprintf("inbox-%d", i), Workspace: "demo", State: core.TaskQueued,
			CreatedAt: time.Date(2026, 8, 1, 0, i, 0, 0, time.UTC),
		}); err != nil {
			t.Fatal(err)
		}
	}
	observed := &observedStore{Store: base}
	response := httptest.NewRecorder()
	authenticatedMemoryHandler(NewServer(observed)).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/next-actions", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%q", response.Code, response.Body.String())
	}
	if observed.listActivityMarkersCalls != 1 {
		t.Fatalf("marker reads = %d, want 1", observed.listActivityMarkersCalls)
	}
}

// The handler reads markers for the selected inbox page once. The memory
// store's internal attention projection is outside this wrapper's count.
func TestCallerInboxReadsPageActivityMarkersOnce(t *testing.T) {
	observed := &observedStore{Store: store.NewMemory()}
	server, _ := ownedRoutesFixture(t, observed)
	response := ownedRouteGet(t, server, withQuery("/v1/inbox", "limit=2"))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%q", response.Code, response.Body.String())
	}
	if observed.listActivityMarkersCalls != 1 {
		t.Fatalf("page marker reads = %d, want 1", observed.listActivityMarkersCalls)
	}
}

func TestActivityDefaultsToBoundedPageAndSupportsExplicitPaging(t *testing.T) {
	base := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	for i := 0; i < 205; i++ {
		id := fmt.Sprintf("activity-%03d", i)
		if err := base.CreateTask(ctx, core.Task{
			ID: id, Workspace: "demo", State: core.TaskQueued,
			CreatedAt: time.Date(2026, 8, 1, 0, i, 0, 0, time.UTC),
		}); err != nil {
			t.Fatal(err)
		}
	}
	handler := authenticatedMemoryHandler(NewServer(base))
	assertPage := func(path string, wantTotal, wantLimit, wantOffset, wantItems int) {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", path, response.Code, response.Body.String())
		}
		var items []activityItem
		if err := json.Unmarshal(response.Body.Bytes(), &items); err != nil {
			t.Fatal(err)
		}
		if len(items) != wantItems || response.Header().Get("X-Conveyor-Total") != strconv.Itoa(wantTotal) ||
			response.Header().Get("X-Conveyor-Limit") != strconv.Itoa(wantLimit) ||
			response.Header().Get("X-Conveyor-Offset") != strconv.Itoa(wantOffset) {
			t.Fatalf("%s items=%d total=%q limit=%q offset=%q", path, len(items), response.Header().Get("X-Conveyor-Total"), response.Header().Get("X-Conveyor-Limit"), response.Header().Get("X-Conveyor-Offset"))
		}
	}
	assertPage("/v1/activity", 205, 100, 0, 100)
	assertPage("/v1/activity?limit=25&offset=200", 205, 25, 200, 5)
	// Filtering precedes both the total and the slice. This is the combined
	// contract the Board relies on when it searches beyond its first page.
	assertPage("/v1/activity?q=activity-20&limit=2&offset=2", 5, 2, 2, 2)

	overLimit := httptest.NewRecorder()
	handler.ServeHTTP(overLimit, httptest.NewRequest(http.MethodGet, fmt.Sprintf(
		"/v1/activity?limit=%d", store.MaxTaskOperationsLimit+1), nil))
	if overLimit.Code != http.StatusBadRequest || !strings.Contains(overLimit.Body.String(), "limit must be between 1 and 200") {
		t.Fatalf("over-limit status=%d body=%s", overLimit.Code, overLimit.Body.String())
	}
}

func TestActivitySupportsSlimConditionalGzipDeltaReads(t *testing.T) {
	base := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	task := core.Task{
		ID: "activity-delta", Workspace: "demo", Title: "Visible title", Body: strings.Repeat("detail only ", 100),
		Repo: "conveyor", State: core.TaskQueued, CreatedAt: time.Date(2026, 8, 18, 12, 0, 0, 0, time.UTC),
	}
	if err := base.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := base.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "task.created", At: task.CreatedAt}); err != nil {
		t.Fatal(err)
	}
	handler := authenticatedMemoryHandler(NewServer(base))
	full := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/v1/activity", nil)
	request.Header.Set("Accept-Encoding", "gzip")
	handler.ServeHTTP(full, request)
	if full.Code != http.StatusOK || full.Header().Get("Content-Encoding") != "gzip" || full.Header().Get("ETag") == "" || full.Header().Get("X-Conveyor-Cursor") == "" {
		t.Fatalf("status=%d headers=%v", full.Code, full.Header())
	}
	reader, err := gzip.NewReader(full.Body)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	_ = reader.Close()
	if bytes.Contains(body, []byte(`"body"`)) || bytes.Contains(body, []byte(`"policy_contract"`)) || !bytes.Contains(body, []byte(`"title":"Visible title"`)) {
		t.Fatalf("activity summary is not slim: %s", body)
	}

	unchanged := httptest.NewRecorder()
	request = httptest.NewRequest(http.MethodGet, "/v1/activity?since="+full.Header().Get("X-Conveyor-Cursor"), nil)
	request.Header.Set("If-None-Match", full.Header().Get("ETag"))
	handler.ServeHTTP(unchanged, request)
	if unchanged.Code != http.StatusNotModified || unchanged.Body.Len() != 0 {
		t.Fatalf("unchanged status=%d body=%s", unchanged.Code, unchanged.Body.String())
	}

	if err := base.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "task.updated", At: task.CreatedAt.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	delta := httptest.NewRecorder()
	request = httptest.NewRequest(http.MethodGet, "/v1/activity?since="+full.Header().Get("X-Conveyor-Cursor"), nil)
	handler.ServeHTTP(delta, request)
	if delta.Code != http.StatusOK || !bytes.Contains(delta.Body.Bytes(), []byte(`"id":"activity-delta"`)) || delta.Header().Get("X-Conveyor-Cursor") == full.Header().Get("X-Conveyor-Cursor") {
		t.Fatalf("delta status=%d cursor=%q body=%s", delta.Code, delta.Header().Get("X-Conveyor-Cursor"), delta.Body.String())
	}
}

// activityConditionalStore counts every read a Board 304 must not issue and
// can inject a write during the input read or an error at the validation read.
// httptest serves each request on the test goroutine, so no lock is needed.
type activityConditionalStore struct {
	store.Store
	calls         map[string]int
	duringInputs  func()
	validationErr error
	// eventMask, when set, reports these event fields instead of the
	// stored ones: the state a reader sees after a row commit and before the
	// separately appended event becomes visible.
	eventMask *store.ActivityValidation
	// sequence records every counted read in call order.
	sequence []string
}

func (s *activityConditionalStore) count(name string) {
	s.calls[name]++
	s.sequence = append(s.sequence, name)
}

func (s *activityConditionalStore) reset() map[string]int {
	calls := s.calls
	s.calls = map[string]int{}
	return calls
}

// activityProjectionReads are the marker, order, proposal, and next-action
// reads a 304 must not issue.
var activityProjectionReads = []string{
	"ReadActivityInputs", "ListActivityMarkers", "ListActivityMarkersForTasks", "ListWorkOrders", "ListWorkOrdersForTasks",
	"ListPendingProposals", "ListNextActionHistory", "ListOpenDependents",
	"ListDependencyBlockers", "ListTaskHeads", "ListLatestSpecVersionNumbers", "ListTaskContextProposals",
	"MonitorOriginsForTasks", "ListDocumentHeads", "ListTaskContextDesignPins",
}

func (s *activityConditionalStore) ReadActivityValidation(ctx context.Context, now time.Time) (store.ActivityValidation, error) {
	s.count("ReadActivityValidation")
	if s.validationErr != nil {
		return store.ActivityValidation{}, s.validationErr
	}
	validation, err := s.Store.ReadActivityValidation(ctx, now)
	if err == nil && s.eventMask != nil {
		validation.EventCount, validation.EventMaxID = s.eventMask.EventCount, s.eventMask.EventMaxID
	}
	return validation, err
}

func (s *activityConditionalStore) ReadActivityInputs(ctx context.Context, taskIDs []string, now time.Time) (store.ActivityInputs, error) {
	s.count("ReadActivityInputs")
	if hook := s.duringInputs; hook != nil {
		s.duringInputs = nil
		hook()
	}
	return s.Store.ReadActivityInputs(ctx, taskIDs, now)
}

func (s *activityConditionalStore) ListActivityMarkers(ctx context.Context) ([]store.ActivityMarker, error) {
	s.count("ListActivityMarkers")
	return s.Store.ListActivityMarkers(ctx)
}

func (s *activityConditionalStore) ListActivityMarkersForTasks(ctx context.Context, ids []string) ([]store.ActivityMarker, error) {
	s.count("ListActivityMarkersForTasks")
	return s.Store.ListActivityMarkersForTasks(ctx, ids)
}

func (s *activityConditionalStore) ListWorkOrders(ctx context.Context) ([]core.WorkOrder, error) {
	s.count("ListWorkOrders")
	return s.Store.ListWorkOrders(ctx)
}

func (s *activityConditionalStore) ListWorkOrdersForTasks(ctx context.Context, ids []string) ([]core.WorkOrder, error) {
	s.count("ListWorkOrdersForTasks")
	return s.Store.ListWorkOrdersForTasks(ctx, ids)
}

func (s *activityConditionalStore) ListPendingProposals(ctx context.Context) ([]core.PendingProposal, error) {
	s.count("ListPendingProposals")
	return s.Store.ListPendingProposals(ctx)
}

func (s *activityConditionalStore) ListNextActionHistory(ctx context.Context, ids []string) (map[string]store.NextActionHistory, error) {
	s.count("ListNextActionHistory")
	return s.Store.ListNextActionHistory(ctx, ids)
}

func (s *activityConditionalStore) ListOpenDependents(ctx context.Context, ids []string) ([]store.TaskHead, error) {
	s.count("ListOpenDependents")
	return s.Store.ListOpenDependents(ctx, ids)
}

func (s *activityConditionalStore) ListDependencyBlockers(ctx context.Context, ids []string) (map[string]store.DependencyBlockers, error) {
	s.count("ListDependencyBlockers")
	return s.Store.ListDependencyBlockers(ctx, ids)
}

func (s *activityConditionalStore) ListTaskHeads(ctx context.Context, ids []string) (map[string]store.TaskHead, error) {
	s.count("ListTaskHeads")
	return s.Store.ListTaskHeads(ctx, ids)
}

func (s *activityConditionalStore) ListLatestSpecVersionNumbers(ctx context.Context, ids []string) (map[string]int, error) {
	s.count("ListLatestSpecVersionNumbers")
	return s.Store.ListLatestSpecVersionNumbers(ctx, ids)
}

func (s *activityConditionalStore) ListTaskContextProposals(ctx context.Context, taskID string, state core.TaskContextProposalState) ([]core.TaskContextProposal, error) {
	s.count("ListTaskContextProposals")
	return s.Store.ListTaskContextProposals(ctx, taskID, state)
}

func (s *activityConditionalStore) MonitorOriginsForTasks(ctx context.Context, ids []string) (map[string]monitor.ObservationRecord, error) {
	s.count("MonitorOriginsForTasks")
	return s.Store.MonitorOriginsForTasks(ctx, ids)
}

func (s *activityConditionalStore) ListDocumentHeads(ctx context.Context, ids []string) (map[string]store.DocumentHead, error) {
	s.count("ListDocumentHeads")
	return s.Store.ListDocumentHeads(ctx, ids)
}

func (s *activityConditionalStore) ListTaskContextDesignPins(ctx context.Context, taskIDs, documentIDs []string) (map[string]map[string]int, error) {
	s.count("ListTaskContextDesignPins")
	return s.Store.ListTaskContextDesignPins(ctx, taskIDs, documentIDs)
}

// activityConditionalFixture is one Board over a counting volatile store
// with an injected request clock.
type activityConditionalFixture struct {
	t         *testing.T
	base      store.Store
	counted   *activityConditionalStore
	ctx       context.Context
	server    *Server
	handler   http.Handler
	now       time.Time
	authorize func(*http.Request)
	etag      string
}

func newActivityConditionalFixture(t *testing.T) *activityConditionalFixture {
	t.Helper()
	base := store.NewMemory()
	counted := &activityConditionalStore{Store: base, calls: map[string]int{}}
	server := NewServer(counted)
	server.Workspace = "demo"
	f := &activityConditionalFixture{
		t: t, base: base, counted: counted, server: server,
		ctx: store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo"),
		// Five seconds into the next minute. The store stamps its own writes
		// with the wall clock, so every stamp the test makes is already
		// before the fixture clock and no creation time passes mid-test.
		now: time.Now().UTC().Truncate(time.Minute).Add(time.Minute + 5*time.Second),
	}
	previous := activityClock
	activityClock = func() time.Time { return f.now }
	t.Cleanup(func() { activityClock = previous })
	f.handler = authenticatedMemoryHandler(server)
	return f
}

func (f *activityConditionalFixture) task(id string, state core.TaskState) core.Task {
	f.t.Helper()
	task := core.Task{ID: id, Workspace: "demo", Title: "Title " + id, Repo: "conveyor", State: state, NextStage: core.StageImplement, CreatedAt: f.now.Add(-time.Hour)}
	if err := f.base.CreateTask(f.ctx, task); err != nil {
		f.t.Fatal(err)
	}
	if err := f.base.AppendEvent(f.ctx, core.Event{TaskID: id, Kind: "task.created", At: task.CreatedAt}); err != nil {
		f.t.Fatal(err)
	}
	return task
}

func (f *activityConditionalFixture) order(order core.WorkOrder) {
	f.t.Helper()
	if err := f.base.CreateJob(f.ctx, core.Job{ID: order.JobID, TaskID: order.TaskID, Stage: order.Stage, State: core.JobRunning}); err != nil {
		f.t.Fatal(err)
	}
	if err := storetest.For(f.base).CreateWorkOrder(f.ctx, order); err != nil {
		f.t.Fatal(err)
	}
}

func (f *activityConditionalFixture) read(path, etag string) *httptest.ResponseRecorder {
	f.t.Helper()
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, path, nil)
	if etag != "" {
		request.Header.Set("If-None-Match", etag)
	}
	if f.authorize != nil {
		f.authorize(request)
	}
	f.handler.ServeHTTP(response, request)
	return response
}

func projectionReadCount(calls map[string]int) map[string]int {
	out := map[string]int{}
	for _, name := range activityProjectionReads {
		if calls[name] > 0 {
			out[name] = calls[name]
		}
	}
	return out
}

func TestActivityConditionalAnswersBeforeProjection(t *testing.T) {
	f := newActivityConditionalFixture(t)
	f.task("conditional-a", core.TaskQueued)
	f.task("conditional-b", core.TaskQueued)
	f.order(core.WorkOrder{ID: "conditional-order", TaskID: "conditional-a", JobID: "conditional-order", Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: f.now.Add(-time.Minute), QueueDeadline: f.now.Add(time.Hour)})
	full := f.read("/v1/activity", "")
	calls := f.counted.reset()
	etag, cursor := full.Header().Get("ETag"), full.Header().Get("X-Conveyor-Cursor")
	if full.Code != http.StatusOK || !strings.HasPrefix(etag, `"a1.`) || cursor == "" || !bytes.Contains(full.Body.Bytes(), []byte(`"id":"conditional-a"`)) {
		t.Fatalf("cold status=%d etag=%q cursor=%q body=%s", full.Code, etag, cursor, full.Body.String())
	}
	// One order selection serves the markers and the projection, and the
	// validation is read before the page and again after projecting.
	if calls["ReadActivityInputs"] != 1 || calls["ListWorkOrdersForTasks"] != 0 || calls["ReadActivityValidation"] != 2 {
		t.Fatalf("cold read calls = %v", calls)
	}
	for _, test := range []struct {
		name, path string
		gzip       bool
	}{
		{name: "full", path: "/v1/activity"},
		{name: "full tag with returned cursor", path: "/v1/activity?since=" + cursor},
		{name: "gzip", path: "/v1/activity", gzip: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, test.path, nil)
			request.Header.Set("If-None-Match", etag)
			if test.gzip {
				request.Header.Set("Accept-Encoding", "gzip")
			}
			f.handler.ServeHTTP(response, request)
			calls := f.counted.reset()
			if response.Code != http.StatusNotModified || response.Body.Len() != 0 {
				t.Fatalf("status=%d body=%q", response.Code, response.Body.String())
			}
			if got := projectionReadCount(calls); len(got) != 0 || calls["ReadActivityValidation"] != 1 {
				t.Fatalf("304 issued projection reads %v (validation %d)", got, calls["ReadActivityValidation"])
			}
			headers := response.Header()
			if headers.Get("ETag") != etag || headers.Get("X-Conveyor-Cursor") != cursor || headers.Get("X-Conveyor-Total") != "2" ||
				headers.Get("X-Conveyor-Limit") != "100" || headers.Get("X-Conveyor-Offset") != "0" || headers.Get("Vary") != "Accept-Encoding" ||
				headers.Get("Content-Encoding") != "" {
				t.Fatalf("304 headers = %v", headers)
			}
		})
	}
	// A tag for another page or a forged valid_until never admits a 304.
	if paged := f.read("/v1/activity?limit=1", etag); paged.Code != http.StatusOK {
		t.Fatalf("other page status=%d", paged.Code)
	}
	fields := strings.Split(strings.Trim(etag, `"`), ".")
	forged := `"a1.` + strconv.FormatInt(f.now.Add(time.Hour).UnixMicro(), 10) + "." + fields[2] + "." + fields[3] + `"`
	if response := f.read("/v1/activity", forged); response.Code != http.StatusOK {
		t.Fatalf("forged valid_until status=%d", response.Code)
	}
	for _, malformed := range []string{"", "*", strings.Trim(etag, `"`), `"a1.x.y.z"`, `"a2.` + strings.TrimPrefix(etag, `"a1.`)} {
		if response := f.read("/v1/activity", malformed); response.Code != http.StatusOK {
			t.Fatalf("malformed tag %q status=%d", malformed, response.Code)
		}
	}
}

// TestActivityConditionalCursorCompatibility sends one Board tag with each
// kind of cursor. A full read and the tag's own returned frontier ask for a
// body the tag certifies; any other valid frontier gets the ordinary 200
// (component-web-task-surfaces invariant 17).
func TestActivityConditionalCursorCompatibility(t *testing.T) {
	f := newActivityConditionalFixture(t)
	f.task("cursor-a", core.TaskQueued)
	f.task("cursor-b", core.TaskQueued)
	if err := f.base.AppendEvent(f.ctx, core.Event{TaskID: "cursor-b", Kind: "task.updated", At: f.now.Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	full := f.read("/v1/activity", "")
	etag, cursor := full.Header().Get("ETag"), full.Header().Get("X-Conveyor-Cursor")
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Split(strings.TrimPrefix(string(raw), "v2:"), ":")
	micros, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	id, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || micros <= 0 || id <= 0 {
		t.Fatalf("returned cursor %q decodes to %s", cursor, raw)
	}
	v2 := func(micros, id int64) string {
		return base64.RawURLEncoding.EncodeToString([]byte("v2:" + strconv.FormatInt(micros, 10) + ":" + strconv.FormatInt(id, 10)))
	}
	for _, test := range []struct {
		name, since string
		admitted    bool
	}{
		{name: "empty since", since: "", admitted: true},
		{name: "zero v2 frontier", since: v2(0, 0), admitted: true},
		{name: "legacy v1 cursor", since: base64.RawURLEncoding.EncodeToString([]byte("v1:" + strconv.FormatInt(id, 10))), admitted: true},
		{name: "returned frontier", since: cursor, admitted: true},
		{name: "older time", since: v2(micros-1, id)},
		{name: "same time lower id", since: v2(micros, id-1)},
		{name: "same time higher id", since: v2(micros, id+1)},
		{name: "future frontier", since: v2(micros+time.Hour.Microseconds(), id)},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := "/v1/activity"
			if test.since != "" {
				path += "?since=" + test.since
			}
			f.counted.reset()
			response := f.read(path, etag)
			calls := f.counted.reset()
			if test.admitted {
				if response.Code != http.StatusNotModified || response.Body.Len() != 0 || len(projectionReadCount(calls)) != 0 {
					t.Fatalf("status=%d body=%q projection reads=%v", response.Code, response.Body.String(), projectionReadCount(calls))
				}
				return
			}
			// The incompatible cursor gets the same body as an unconditional
			// request with that cursor.
			ordinary := f.read(path, "")
			if response.Code != http.StatusOK || calls["ReadActivityInputs"] != 1 || response.Body.String() != ordinary.Body.String() ||
				response.Header().Get("X-Conveyor-Cursor") != ordinary.Header().Get("X-Conveyor-Cursor") {
				t.Fatalf("status=%d inputs=%d body=%s want %s", response.Code, calls["ReadActivityInputs"], response.Body.String(), ordinary.Body.String())
			}
			if again := f.read("/v1/activity?since="+cursor, etag); again.Code != http.StatusNotModified {
				t.Fatalf("returned frontier after an incompatible cursor status=%d", again.Code)
			}
		})
	}
}

func TestActivityConditionalInvalidation(t *testing.T) {
	for _, test := range []struct {
		name string
		// noEvent marks a change that appends no event, so only the row
		// fingerprint can invalidate the tag.
		noEvent bool
		change  func(*activityConditionalFixture)
	}{
		{name: "new event", change: func(f *activityConditionalFixture) {
			if err := f.base.AppendEvent(f.ctx, core.Event{TaskID: "inv-a", Kind: "task.updated", At: f.now.Add(-time.Second)}); err != nil {
				f.t.Fatal(err)
			}
		}},
		{name: "lower id event after higher", change: func(f *activityConditionalFixture) {
			if err := f.base.AppendEvent(f.ctx, core.Event{TaskID: "inv-a", Kind: "task.updated", At: f.now.Add(-2 * time.Hour)}); err != nil {
				f.t.Fatal(err)
			}
		}},
		{name: "task change", change: func(f *activityConditionalFixture) {
			if err := f.base.UpdateTaskClassification(f.ctx, "inv-a", "bugfix"); err != nil {
				f.t.Fatal(err)
			}
		}},
		{name: "new page member", change: func(f *activityConditionalFixture) { f.task("inv-new", core.TaskQueued) }},
		{name: "work-order transition", change: func(f *activityConditionalFixture) {
			if _, err := storetest.For(f.base).ClaimWorkOrder(f.ctx, "inv-order", core.WorkOrderClaim{SessionID: "inv-session", ClientToken: "secret", ClaimantID: "worker", Lease: time.Hour}); err != nil {
				f.t.Fatal(err)
			}
		}},
		{name: "lease renewal before its event", change: func(f *activityConditionalFixture) {
			claim := core.WorkOrderClaim{SessionID: "inv-session", ClientToken: "secret", ClaimantID: "worker", Lease: time.Hour}
			if _, err := storetest.For(f.base).ClaimWorkOrder(f.ctx, "inv-order", claim); err != nil {
				f.t.Fatal(err)
			}
			f.etag = f.read("/v1/activity", "").Header().Get("ETag")
			before := activityValidation(f.t, f)
			if _, err := storetest.For(f.base).RenewWorkerClaim(f.ctx, "inv-order", "worker", "inv-session", 2*time.Hour); err != nil {
				f.t.Fatal(err)
			}
			f.counted.eventMask = &before
		}},
		{name: "work-order row update before its event", change: func(f *activityConditionalFixture) {
			before := activityValidation(f.t, f)
			order, err := f.base.GetWorkOrder(f.ctx, "inv-order")
			if err != nil {
				f.t.Fatal(err)
			}
			order.QueueDeadline = order.QueueDeadline.Add(time.Hour)
			if err := storetest.For(f.base).UpdateWorkOrder(f.ctx, order); err != nil {
				f.t.Fatal(err)
			}
			f.counted.eventMask = &before
		}},
		{name: "proposal created", noEvent: true, change: func(f *activityConditionalFixture) {
			if _, err := f.base.ProposeRequirementVersion(f.ctx, core.RequirementVersion{RequirementID: "req-inv", Content: "# v2", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Second."}}}); err != nil {
				f.t.Fatal(err)
			}
		}},
		{name: "proposal confirmed", noEvent: true, change: func(f *activityConditionalFixture) {
			version, err := f.base.ProposeRequirementVersion(f.ctx, core.RequirementVersion{RequirementID: "req-inv", Content: "# v2", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Second."}}})
			if err != nil {
				f.t.Fatal(err)
			}
			f.etag = f.read("/v1/activity", "").Header().Get("ETag")
			if _, _, err := f.base.ConfirmRequirementVersion(f.ctx, "req-inv", version.Version); err != nil {
				f.t.Fatal(err)
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newActivityConditionalFixture(t)
			f.task("inv-a", core.TaskQueued)
			f.order(core.WorkOrder{ID: "inv-order", TaskID: "inv-a", JobID: "inv-order", Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: f.now.Add(-time.Minute), QueueDeadline: f.now.Add(time.Hour)})
			if _, _, err := f.base.CreateRequirement(f.ctx, core.Requirement{ID: "req-inv", Title: "Invalidation"}, core.RequirementVersion{Content: "# v1", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "First."}}}); err != nil {
				t.Fatal(err)
			}
			cold := f.read("/v1/activity", "")
			f.etag = cold.Header().Get("ETag")
			cursor := cold.Header().Get("X-Conveyor-Cursor")
			if unchanged := f.read("/v1/activity?since="+cursor, f.etag); unchanged.Code != http.StatusNotModified {
				t.Fatalf("unchanged status=%d", unchanged.Code)
			}
			eventsBefore := activityEventCount(t, f)
			test.change(f)
			if test.noEvent && activityEventCount(t, f) != eventsBefore {
				t.Fatalf("change appended events: %d -> %d", eventsBefore, activityEventCount(t, f))
			}
			changed := f.read("/v1/activity?since="+cursor, f.etag)
			fresh := changed.Header().Get("ETag")
			if changed.Code != http.StatusOK || fresh == "" || fresh == f.etag {
				t.Fatalf("changed status=%d etag %q -> %q", changed.Code, f.etag, fresh)
			}
			if again := f.read("/v1/activity", fresh); again.Code != http.StatusNotModified {
				t.Fatalf("fresh tag status=%d", again.Code)
			}
		})
	}
	t.Run("capability change", activityCapabilityChange)
}

// activityValidation reads the fixture workspace's validation state from
// the volatile store itself.
func activityValidation(t *testing.T, f *activityConditionalFixture) store.ActivityValidation {
	t.Helper()
	validation, err := f.base.ReadActivityValidation(f.ctx, f.now)
	if err != nil {
		t.Fatal(err)
	}
	return validation
}

// activityEventCount counts the fixture workspace's events.
func activityEventCount(t *testing.T, f *activityConditionalFixture) int64 {
	t.Helper()
	return activityValidation(t, f).EventCount
}

// activityCapabilityChange proves that a role change, which changes the
// caller's next-action capabilities, answers a fresh 200.
func activityCapabilityChange(t *testing.T) {
	f := newActivityConditionalFixture(t)
	f.task("capability-a", core.TaskAwaiting)
	bindings := map[string]map[string]core.WorkspaceRole{"usr-cap": {"demo": core.WorkspaceRoleViewer}}
	members := &membershipFixture{workspaces: []core.Workspace{{ID: "demo", Name: "demo"}}, roles: bindings}
	f.server.Workspaces, f.server.Memberships = members, members
	f.server.Credentials = staticCredentialVerifier{
		"viewer-secret": {ID: "pat-cap", OwnerUserID: "usr-cap", Kind: core.CredentialUser, Scope: core.CredentialScopeUser},
	}
	f.handler = f.server.Handler()
	f.authorize = func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer viewer-secret")
		r.URL.RawQuery = strings.TrimPrefix(r.URL.RawQuery+"&workspace_id=demo", "&")
	}
	viewer := f.read("/v1/activity", "")
	if viewer.Code != http.StatusOK {
		t.Fatalf("viewer status=%d body=%s", viewer.Code, viewer.Body.String())
	}
	etag := viewer.Header().Get("ETag")
	if again := f.read("/v1/activity", etag); again.Code != http.StatusNotModified {
		t.Fatalf("viewer repeat status=%d", again.Code)
	}
	bindings["usr-cap"]["demo"] = core.WorkspaceRoleOperator
	operator := f.read("/v1/activity", etag)
	if operator.Code != http.StatusOK || operator.Header().Get("ETag") == etag {
		t.Fatalf("capability change status=%d etag=%q", operator.Code, operator.Header().Get("ETag"))
	}
}

func TestActivityConditionalDeadlines(t *testing.T) {
	t.Run("minute rollover", func(t *testing.T) {
		f := newActivityConditionalFixture(t)
		f.task("minute-a", core.TaskQueued)
		etag := f.read("/v1/activity", "").Header().Get("ETag")
		f.now = f.now.Add(54 * time.Second)
		if response := f.read("/v1/activity", etag); response.Code != http.StatusNotModified {
			t.Fatalf("same minute status=%d", response.Code)
		}
		f.now = f.now.Add(2 * time.Second)
		if response := f.read("/v1/activity", etag); response.Code != http.StatusOK || response.Header().Get("ETag") == etag {
			t.Fatalf("next minute status=%d", response.Code)
		}
	})
	// A queued order's stored queue deadline is no deadline: the order waits
	// unchanged past it (component-work-orders invariant 5). The execution
	// deadline below replaces the retired queue-deadline fixture.
	t.Run("stored queue deadline changes nothing", func(t *testing.T) {
		f := newActivityConditionalFixture(t)
		f.task("waiting-a", core.TaskQueued)
		f.order(core.WorkOrder{ID: "waiting-order", TaskID: "waiting-a", JobID: "waiting-order", Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: f.now.Add(-time.Hour), QueueDeadline: f.now.Add(20 * time.Second)})
		nextAction := func() string {
			t.Helper()
			response := f.read("/v1/activity", "")
			if response.Code != http.StatusOK {
				t.Fatalf("activity status=%d body=%s", response.Code, response.Body.String())
			}
			var items []struct {
				NextAction json.RawMessage `json:"next_action"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &items); err != nil || len(items) != 1 {
				t.Fatalf("activity items=%s err=%v", response.Body.String(), err)
			}
			return string(items[0].NextAction)
		}
		before := nextAction()
		f.now = f.now.Add(25 * time.Second)
		if after := nextAction(); after != before || !strings.Contains(after, `"kind":"queued"`) || !strings.Contains(after, `"deadline":null`) {
			t.Fatalf("next action after the stored queue deadline=%s, want it unchanged from %s", after, before)
		}
	})
	t.Run("work-order deadline inside one minute", func(t *testing.T) {
		f := newActivityConditionalFixture(t)
		f.task("deadline-a", core.TaskQueued)
		f.order(core.WorkOrder{ID: "deadline-order", TaskID: "deadline-a", JobID: "deadline-order", Stage: core.StageImplement, State: core.WorkOrderQueued, QueueEnteredAt: f.now.Add(-time.Hour), QueueDeadline: f.now.Add(time.Hour), ExecutionStartedAt: f.now.Add(-time.Hour), ExecutionDeadline: f.now.Add(20 * time.Second)})
		cold := f.read("/v1/activity", "")
		etag := cold.Header().Get("ETag")
		f.now = f.now.Add(15 * time.Second)
		if response := f.read("/v1/activity", etag); response.Code != http.StatusNotModified {
			t.Fatalf("before deadline status=%d", response.Code)
		}
		f.now = f.now.Add(10 * time.Second)
		after := f.read("/v1/activity", etag)
		if after.Code != http.StatusOK || bytes.Equal(after.Body.Bytes(), cold.Body.Bytes()) {
			t.Fatalf("after deadline status=%d body=%s", after.Code, after.Body.String())
		}
	})
	t.Run("review lease from a claim event", func(t *testing.T) {
		f := newActivityConditionalFixture(t)
		f.task("lease-a", core.TaskRunning)
		f.order(core.WorkOrder{ID: "lease-review", TaskID: "lease-a", JobID: "lease-review", Stage: core.StageReview, State: core.WorkOrderQueued, QueueEnteredAt: f.now.Add(-time.Hour), QueueDeadline: f.now.Add(time.Hour), ExecutionStartedAt: f.now.Add(-time.Minute)})
		lease := f.now.Add(30 * time.Second)
		if err := f.base.AppendEvent(f.ctx, core.Event{TaskID: "lease-a", JobID: "lease-review", Kind: "work_order.claimed", At: f.now.Add(-time.Minute), Payload: core.JSONPayload(map[string]any{"id": "lease-review", "lease_expires_at": lease})}); err != nil {
			t.Fatal(err)
		}
		cold := f.read("/v1/activity", "")
		etag := cold.Header().Get("ETag")
		if bytes.Contains(cold.Body.Bytes(), []byte(store.ReviewExpiredWithoutVerdict)) {
			t.Fatalf("lease reported expired early: %s", cold.Body.String())
		}
		f.now = f.now.Add(25 * time.Second)
		if response := f.read("/v1/activity", etag); response.Code != http.StatusNotModified {
			t.Fatalf("before lease status=%d", response.Code)
		}
		f.now = f.now.Add(10 * time.Second)
		after := f.read("/v1/activity", etag)
		if after.Code != http.StatusOK || !bytes.Contains(after.Body.Bytes(), []byte(store.ReviewExpiredWithoutVerdict)) {
			t.Fatalf("after lease status=%d body=%s", after.Code, after.Body.String())
		}
	})
	t.Run("merge-conflict retry time", func(t *testing.T) {
		f := newActivityConditionalFixture(t)
		task := core.Task{ID: "retry-a", Workspace: "demo", Title: "Retry", Repo: "conveyor", State: core.TaskApproved, MergeApproval: true, NextStage: core.StageImplement, CreatedAt: f.now.Add(-time.Hour)}
		if err := f.base.CreateTask(f.ctx, task); err != nil {
			t.Fatal(err)
		}
		retry := f.now.Add(40 * time.Second)
		for _, event := range []core.Event{
			{TaskID: task.ID, Kind: "merge.blocked", At: f.now.Add(-time.Minute), Payload: core.JSONPayload(map[string]string{"approved_head": "aaa", "new_head": "bbb"})},
			{TaskID: task.ID, Kind: "merge.conflict_dispatch_failed", At: f.now.Add(-30 * time.Second), Payload: core.JSONPayload(map[string]any{"approved_head": "aaa", "new_head": "bbb", "next_retry_at": retry})},
		} {
			if err := f.base.AppendEvent(f.ctx, event); err != nil {
				t.Fatal(err)
			}
		}
		cold := f.read("/v1/activity", "")
		etag := cold.Header().Get("ETag")
		// The summary states a scheduled retry without its time, which the
		// statement carries as its deadline (component-next-action invariant 14).
		if !bytes.Contains(cold.Body.Bytes(), []byte("A retry is scheduled.")) || bytes.Contains(cold.Body.Bytes(), []byte("Next retry at")) {
			t.Fatalf("retrying summary missing: %s", cold.Body.String())
		}
		f.now = f.now.Add(35 * time.Second)
		if response := f.read("/v1/activity", etag); response.Code != http.StatusNotModified {
			t.Fatalf("before retry status=%d", response.Code)
		}
		f.now = f.now.Add(10 * time.Second)
		after := f.read("/v1/activity", etag)
		if after.Code != http.StatusOK || bytes.Contains(after.Body.Bytes(), []byte("A retry is scheduled.")) {
			t.Fatalf("after retry status=%d body=%s", after.Code, after.Body.String())
		}
	})
}

func TestActivityConditionalConcurrentWrite(t *testing.T) {
	f := newActivityConditionalFixture(t)
	f.task("race-a", core.TaskQueued)
	// The write lands after the first validation read and before the second,
	// as a concurrent request's commit would.
	f.counted.duringInputs = func() {
		if err := f.base.AppendEvent(f.ctx, core.Event{TaskID: "race-a", Kind: "task.updated", At: f.now.Add(-time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	raced := f.read("/v1/activity", "")
	racedTag := raced.Header().Get("ETag")
	if raced.Code != http.StatusOK || racedTag == "" {
		t.Fatalf("raced status=%d etag=%q", raced.Code, racedTag)
	}
	stable := f.read("/v1/activity", racedTag)
	if stable.Code != http.StatusOK {
		t.Fatalf("a tag published across a write admitted status=%d", stable.Code)
	}
	if again := f.read("/v1/activity", stable.Header().Get("ETag")); again.Code != http.StatusNotModified {
		t.Fatalf("stable tag status=%d", again.Code)
	}
}

func TestActivityConditionalErrorsNeverAnswer304(t *testing.T) {
	f := newActivityConditionalFixture(t)
	f.task("error-a", core.TaskQueued)
	cold := f.read("/v1/activity", "")
	etag := cold.Header().Get("ETag")
	f.counted.validationErr = errors.New("validation read failed")
	failed := f.read("/v1/activity", etag)
	if failed.Code != http.StatusInternalServerError || strings.TrimSpace(failed.Body.String()) != "internal server error" {
		t.Fatalf("validation error status=%d body=%q", failed.Code, failed.Body.String())
	}
	f.counted.validationErr = nil
	f.counted.reset()
	for _, cursor := range []string{"not-base64!", base64.RawURLEncoding.EncodeToString([]byte("v2:-1:0")), base64.RawURLEncoding.EncodeToString([]byte("v9:1"))} {
		response := f.read("/v1/activity?since="+cursor, etag)
		if response.Code != http.StatusBadRequest {
			t.Fatalf("cursor %q status=%d", cursor, response.Code)
		}
	}
	if calls := f.counted.reset(); len(calls) != 0 {
		t.Fatalf("an invalid cursor read the store: %v", calls)
	}
	if response := f.read("/v1/activity", etag); response.Code != http.StatusNotModified {
		t.Fatalf("recovered status=%d", response.Code)
	}
}

// markerStore serves controlled activity markers so a test can model event
// IDs that are not monotonic in commit order, as SingleStore and PostgreSQL
// produce them.
type markerStore struct {
	store.Store
	markers map[string]store.ActivityMarker
}

func (s *markerStore) ListActivityMarkersForTasks(_ context.Context, taskIDs []string) ([]store.ActivityMarker, error) {
	out := []store.ActivityMarker{}
	for _, id := range taskIDs {
		if marker, ok := s.markers[id]; ok {
			out = append(out, marker)
		}
	}
	return out, nil
}

// ReadActivityInputs serves the controlled markers with the stored orders.
func (s *markerStore) ReadActivityInputs(ctx context.Context, taskIDs []string, now time.Time) (store.ActivityInputs, error) {
	inputs, err := s.Store.ReadActivityInputs(ctx, taskIDs, now)
	if err != nil {
		return store.ActivityInputs{}, err
	}
	inputs.Markers, _ = s.ListActivityMarkersForTasks(ctx, taskIDs)
	return inputs, nil
}

func TestActivityCursorUsesEventTupleFrontier(t *testing.T) {
	base := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	created := time.Date(2026, 8, 18, 12, 0, 0, 0, time.UTC)
	for i, id := range []string{"tuple-a", "tuple-b", "tuple-c"} {
		if err := base.CreateTask(ctx, core.Task{ID: id, Workspace: "demo", Title: id, Repo: "conveyor", State: core.TaskQueued, CreatedAt: created.Add(time.Duration(i) * time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	t1 := created.Add(time.Hour).Add(123456 * time.Microsecond)
	t2 := t1.Add(time.Second)
	markers := &markerStore{Store: base, markers: map[string]store.ActivityMarker{
		"tuple-a": {TaskID: "tuple-a", LastEventAt: t1, LastEventID: 100},
		"tuple-b": {TaskID: "tuple-b", LastEventAt: t1, LastEventID: 50},
		"tuple-c": {TaskID: "tuple-c", LastEventAt: created, LastEventID: 900},
	}}
	server := NewServer(markers)
	server.Workspace = "demo"
	handler := authenticatedMemoryHandler(server)
	read := func(since string) (*httptest.ResponseRecorder, []string) {
		t.Helper()
		recorder := httptest.NewRecorder()
		target := "/v1/activity"
		if since != "" {
			target += "?since=" + since
		}
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, target, nil))
		if recorder.Code != http.StatusOK {
			return recorder, nil
		}
		var items []struct {
			Task struct {
				ID string `json:"id"`
			} `json:"task"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &items); err != nil {
			t.Fatalf("decode %s: %v", recorder.Body.String(), err)
		}
		ids := []string{}
		for _, item := range items {
			ids = append(ids, item.Task.ID)
		}
		slices.Sort(ids)
		return recorder, ids
	}
	cursorText := func(recorder *httptest.ResponseRecorder) string {
		t.Helper()
		raw, err := base64.RawURLEncoding.DecodeString(recorder.Header().Get("X-Conveyor-Cursor"))
		if err != nil {
			t.Fatalf("cursor is not base64url: %v", err)
		}
		return string(raw)
	}
	encode := func(text string) string { return base64.RawURLEncoding.EncodeToString([]byte(text)) }

	full, ids := read("")
	// The frontier is the maximum (at, id) tuple: tuple-c's ID 900 is the
	// largest number but its event is the oldest, so it never sets the frontier.
	if want := fmt.Sprintf("v2:%d:100", t1.UnixMicro()); cursorText(full) != want || !slices.Equal(ids, []string{"tuple-a", "tuple-b", "tuple-c"}) {
		t.Fatalf("full read cursor=%q ids=%v, want %q and every task", cursorText(full), ids, want)
	}
	cursor := full.Header().Get("X-Conveyor-Cursor")

	empty, ids := read(cursor)
	if len(ids) != 0 || empty.Header().Get("X-Conveyor-Cursor") != cursor {
		t.Fatalf("unchanged delta ids=%v cursor=%q", ids, cursorText(empty))
	}

	// A newer event with a lower ID than the frontier is still a change.
	markers.markers["tuple-b"] = store.ActivityMarker{TaskID: "tuple-b", LastEventAt: t2, LastEventID: 40}
	delta, ids := read(cursor)
	if !slices.Equal(ids, []string{"tuple-b"}) || cursorText(delta) != fmt.Sprintf("v2:%d:40", t2.UnixMicro()) {
		t.Fatalf("lower-ID newer event delta ids=%v cursor=%q", ids, cursorText(delta))
	}
	cursor = delta.Header().Get("X-Conveyor-Cursor")

	// At an equal timestamp the ID breaks the tie in both directions.
	markers.markers["tuple-a"] = store.ActivityMarker{TaskID: "tuple-a", LastEventAt: t2, LastEventID: 41}
	markers.markers["tuple-c"] = store.ActivityMarker{TaskID: "tuple-c", LastEventAt: t2, LastEventID: 30}
	tie, ids := read(cursor)
	if !slices.Equal(ids, []string{"tuple-a"}) || cursorText(tie) != fmt.Sprintf("v2:%d:41", t2.UnixMicro()) {
		t.Fatalf("timestamp-tie delta ids=%v cursor=%q", ids, cursorText(tie))
	}

	// A legacy numeric cursor cannot locate a time: it reads the full page once
	// and upgrades the client to v2. A zero v2 frontier also reads everything.
	for _, since := range []string{encode("v1:100"), encode("v1:0"), encode("v2:0:0")} {
		upgraded, ids := read(since)
		if !slices.Equal(ids, []string{"tuple-a", "tuple-b", "tuple-c"}) || !strings.HasPrefix(cursorText(upgraded), "v2:") {
			t.Fatalf("since %q ids=%v cursor=%q, want a full page and a v2 cursor", since, ids, cursorText(upgraded))
		}
	}

	for _, since := range []string{"not.base64", encode("v3:1:2"), encode("v2:-1:2"), encode("v2:1:-2"), encode("v2:1"), encode("v2:1:2:3"), encode("v2:x:1"), encode("v1:-1"), encode("v1:x"), encode("1:2")} {
		refused, _ := read(since)
		if refused.Code != http.StatusBadRequest {
			t.Fatalf("since %q status=%d, want 400", since, refused.Code)
		}
	}
}

func TestCallerAttentionPagesAfterSubjectAndAttentionFiltering(t *testing.T) {
	base := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	assignee := &core.TaskAssignee{UserID: "local-operator", Email: "operator@example.test"}
	older := core.Task{
		ID: "older-returned", Workspace: "demo", State: core.TaskAwaiting, Assignee: assignee,
		CreatedAt: time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC),
	}
	if err := base.CreateTask(ctx, older); err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 125; index++ {
		task := core.Task{
			ID: fmt.Sprintf("newer-%03d", index), Workspace: "demo", State: core.TaskQueued, Assignee: assignee,
			CreatedAt: older.CreatedAt.Add(time.Duration(index+1) * time.Minute),
		}
		if err := base.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	if err := base.CreateTask(ctx, core.Task{
		ID: "someone-elses", Workspace: "demo", State: core.TaskAwaiting,
		Assignee: &core.TaskAssignee{UserID: "another-user"}, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	server := NewServer(base)
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/v1/attention/tasks?limit=1&offset=0", nil)
	request = request.WithContext(withCredentialActor(ctx, core.AuthenticatedCredential{
		ID: "pat-local", OwnerUserID: "local-operator", Kind: core.CredentialUser, Scope: core.CredentialScopeUser,
	}))
	server.listCallerAttentionTasks(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if response.Header().Get("X-Conveyor-Total") != "1" || response.Header().Get("X-Conveyor-Limit") != "1" || response.Header().Get("X-Conveyor-Offset") != "0" {
		t.Fatalf("pagination headers = %+v", response.Header())
	}
	var items []activityItem
	if err := json.Unmarshal(response.Body.Bytes(), &items); err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Task.ID != older.ID || !items[0].NeedsAttention {
		t.Fatalf("caller attention items = %+v", items)
	}
}

func TestTaskActivityLoadsOneHistoryAndOmitsRunningEnd(t *testing.T) {
	base := store.NewMemory()
	task := core.Task{ID: "running-detail", State: core.TaskRunning}
	if err := base.CreateTask(store.WithActor(context.Background(), store.SystemActor()), task); err != nil {
		t.Fatal(err)
	}
	if err := base.CreateJob(store.WithActor(context.Background(), store.SystemActor()), core.Job{
		ID: "job-running", TaskID: task.ID, Stage: core.StageImplement, State: core.JobRunning,
	}); err != nil {
		t.Fatal(err)
	}
	observed := &observedStore{Store: base}
	response := httptest.NewRecorder()
	authenticatedMemoryHandler(NewServer(observed)).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/tasks/running-detail/activity", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if bytes.Contains(response.Body.Bytes(), []byte(`"ended_at"`)) {
		t.Fatalf("running detail contains ended_at: %s", response.Body.String())
	}
	if observed.listJobsCalls != 1 || observed.listEventsCalls != 1 || observed.listInterventionsCalls != 1 {
		t.Fatalf("detail query calls = jobs:%d events:%d interventions:%d",
			observed.listJobsCalls, observed.listEventsCalls, observed.listInterventionsCalls)
	}
}

func TestTaskActivityCarriesNoWorkerStatus(t *testing.T) {
	st := store.NewMemory()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	for _, task := range []core.Task{
		{ID: "queued-auto", Workspace: "demo", Mode: core.TaskModeAuto, State: core.TaskQueued},
		{ID: "awaiting-auto", Workspace: "demo", Mode: core.TaskModeAuto, State: core.TaskAwaiting},
		{ID: "approved-auto", Workspace: "demo", Mode: core.TaskModeAuto, State: core.TaskApproved},
		{ID: "merged-auto", Workspace: "demo", Mode: core.TaskModeAuto, State: core.TaskMerged},
	} {
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	for _, job := range []core.Job{
		{ID: "queued-auto-implement-1", TaskID: "queued-auto", Stage: core.StageImplement, State: core.JobPending},
		{ID: "awaiting-auto-review-1-seat-1", TaskID: "awaiting-auto", Stage: core.StageReview, State: core.JobRunning},
	} {
		if err := st.CreateJob(ctx, job); err != nil {
			t.Fatal(err)
		}
	}
	createMemoryWorkOrderInState(t, st, ctx, core.WorkOrder{
		ID: "queued-auto-implement-1", TaskID: "queued-auto", JobID: "queued-auto-implement-1",
		Stage: core.StageImplement, State: core.WorkOrderQueued, RequiredHarness: "codex",
	})
	createMemoryWorkOrderInState(t, st, ctx, core.WorkOrder{
		ID: "awaiting-auto-review-1-seat-1", TaskID: "awaiting-auto", JobID: "awaiting-auto-review-1-seat-1",
		Stage: core.StageReview, State: core.WorkOrderCompleted, RequiredHarness: "codex", ReviewRound: 1, ReviewSeat: 1,
	})
	if err := st.AppendEvent(ctx, core.Event{
		TaskID: "awaiting-auto", JobID: "awaiting-auto-review-1-seat-1", Kind: "review.publication_retry",
		Payload: core.JSONPayload(map[string]any{"review_work_order_id": "awaiting-auto-review-1-seat-1", "last_error": "GitHub unavailable"}),
	}); err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.Workspace = "demo"
	server.ConfigProvider = func(context.Context) (*config.Config, error) {
		return &config.Config{Workspace: "demo"}, nil
	}

	queued := httptest.NewRecorder()
	server.Handler().ServeHTTP(queued, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/tasks/queued-auto/activity?workspace_id=demo", nil)))
	if queued.Code != http.StatusOK || bytes.Contains(queued.Body.Bytes(), []byte(`"worker_status"`)) ||
		bytes.Contains(queued.Body.Bytes(), []byte(`"needs_attention":true`)) {
		t.Fatalf("pull-only queued activity status=%d body=%s", queued.Code, queued.Body.String())
	}
	for _, taskID := range []string{"awaiting-auto", "approved-auto"} {
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/tasks/"+taskID+"/activity?workspace_id=demo", nil)))
		if response.Code != http.StatusOK || bytes.Contains(response.Body.Bytes(), []byte(`"worker_status"`)) {
			t.Fatalf("%s activity status=%d body=%s", taskID, response.Code, response.Body.String())
		}
		if taskID == "awaiting-auto" && !bytes.Contains(response.Body.Bytes(), []byte(`"kind":"review.publication_retry"`)) {
			t.Fatalf("awaiting activity lost publication retry: %s", response.Body.String())
		}
	}

	merged := httptest.NewRecorder()
	server.Handler().ServeHTTP(merged, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/tasks/merged-auto/activity?workspace_id=demo", nil)))
	if merged.Code != http.StatusOK || bytes.Contains(merged.Body.Bytes(), []byte(`"worker_status"`)) {
		t.Fatalf("merged activity status=%d body=%s", merged.Code, merged.Body.String())
	}
}

func TestReviewUsesLatestJobWithoutLoadingHistory(t *testing.T) {
	base := store.NewMemory()
	task := core.Task{ID: "review-latest", State: core.TaskAwaiting}
	if err := base.CreateTask(store.WithActor(context.Background(), store.SystemActor()), task); err != nil {
		t.Fatal(err)
	}
	if err := base.CreateJob(store.WithActor(context.Background(), store.SystemActor()), core.Job{ID: "job-latest", TaskID: task.ID}); err != nil {
		t.Fatal(err)
	}
	observed := &observedStore{Store: base}
	server := NewServer(observed)
	server.BearerToken = "token"
	request := httptest.NewRequest(http.MethodPost, "/v1/tasks/review-latest/review", bytes.NewReader([]byte(`{"action":"approve","reason_code":"approved"}`)))
	request.Header.Set("Authorization", "Bearer token")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusAccepted {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if observed.getLatestJobCalls != 1 || observed.listJobsCalls != 0 {
		t.Fatalf("review query calls = latest:%d list:%d", observed.getLatestJobCalls, observed.listJobsCalls)
	}
}

func TestEventStreamUsesBoundedWindowReads(t *testing.T) {
	base := store.NewMemory()
	if err := base.CreateTask(store.WithActor(context.Background(), store.SystemActor()), core.Task{ID: "stream-task", State: core.TaskRunning}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(store.WithActor(context.Background(), store.SystemActor()))
	observed := &observedStore{Store: base, afterHook: cancel}
	request := httptest.NewRequest(http.MethodGet, "/v1/tasks/stream-task/events/stream", nil).WithContext(ctx)
	response := httptest.NewRecorder()
	authenticatedMemoryHandler(NewServer(observed)).ServeHTTP(response, request)
	if observed.readTaskEventStreamCalls != 1 || observed.listEventsAfterCalls != 0 || observed.listEventsCalls != 0 {
		t.Fatalf("stream query calls = bounded:%d cursor:%d full:%d", observed.readTaskEventStreamCalls, observed.listEventsAfterCalls, observed.listEventsCalls)
	}
	if !bytes.Contains(response.Body.Bytes(), []byte("event: activity")) {
		t.Fatalf("stream body = %s", response.Body.String())
	}
}

func TestEventStreamReturnsWhenServerBaseContextIsCancelled(t *testing.T) {
	st := store.NewMemory()
	if err := st.CreateTask(store.WithActor(context.Background(), store.SystemActor()), core.Task{ID: "shutdown-stream", State: core.TaskRunning}); err != nil {
		t.Fatal(err)
	}
	baseCtx, cancelBase := context.WithCancel(store.WithActor(context.Background(), store.SystemActor()))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	httpServer := &http.Server{
		Handler:     authenticatedMemoryHandler(server),
		BaseContext: func(net.Listener) context.Context { return baseCtx },
	}
	serveDone := make(chan error, 1)
	go func() { serveDone <- httpServer.Serve(listener) }()
	response, err := http.Get("http://" + listener.Addr().String() + "/v1/tasks/shutdown-stream/events/stream") //nolint:gosec
	if err != nil {
		t.Fatal(err)
	}
	readDone := make(chan error, 1)
	go func() {
		_, readErr := io.ReadAll(response.Body)
		readDone <- readErr
	}()
	cancelBase()
	select {
	case <-readDone:
	case <-time.After(time.Second):
		t.Fatal("SSE stream did not return after base-context cancellation")
	}
	_ = response.Body.Close()
	shutdownCtx, cancelShutdown := context.WithTimeout(store.WithActor(context.Background(), store.SystemActor()), time.Second)
	defer cancelShutdown()
	if err = httpServer.Shutdown(shutdownCtx); err != nil {
		t.Fatal(err)
	}
	<-serveDone
}

// taskOperationsResponse decodes the Tasks-view projection for assertions that
// walk REQ-1 and AC-1.1 through AC-1.5.
type taskOperationsResponse []struct {
	Task struct {
		ID              string   `json:"id"`
		Title           string   `json:"title"`
		Repo            string   `json:"repo"`
		State           string   `json:"state"`
		BlockingTaskIDs []string `json:"blocking_task_ids"`
		Dependencies    []struct {
			ID    string `json:"id"`
			State string `json:"state"`
		} `json:"dependencies"`
		Context struct {
			Requirements []struct {
				ID      string `json:"id"`
				Title   string `json:"title"`
				Version int    `json:"version"`
			} `json:"requirements"`
			Designs []struct {
				ID      string `json:"id"`
				Title   string `json:"title"`
				Version int    `json:"version"`
			} `json:"designs"`
		} `json:"context"`
	} `json:"task"`
	Stalled              *taskStalledSummary `json:"stalled"`
	NeedsAttention       bool                `json:"needs_attention"`
	UnsatisfiableTaskIDs []string            `json:"unsatisfiable_task_ids"`
	ChildRollup          *taskChildRollup    `json:"child_rollup"`
	Plan                 taskPlanStatus      `json:"plan"`
}

func taskOperations(t *testing.T, st store.Store) taskOperationsResponse {
	t.Helper()
	server := NewServer(st)
	server.Workspace = "demo"
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/task-operations?workspace_id=demo", nil)))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var items taskOperationsResponse
	if err := json.Unmarshal(response.Body.Bytes(), &items); err != nil {
		t.Fatalf("decode %s: %v", response.Body.String(), err)
	}
	return items
}

func taskOperationsRow(t *testing.T, items taskOperationsResponse, id string) int {
	t.Helper()
	for index := range items {
		if items[index].Task.ID == id {
			return index
		}
	}
	t.Fatalf("task %s missing from the operations list", id)
	return -1
}

type taskOperationsBoundedStore struct {
	store.Store
	listEventsCalls int
	latestPlanCalls int
}

func (st *taskOperationsBoundedStore) ListEvents(ctx context.Context, taskID string) ([]core.Event, error) {
	st.listEventsCalls++
	return nil, fmt.Errorf("per-task ListEvents forbidden for %s", taskID)
}

func (st *taskOperationsBoundedStore) ListCompactEvents(ctx context.Context, taskID string) ([]core.Event, error) {
	st.listEventsCalls++
	return nil, fmt.Errorf("per-task ListCompactEvents forbidden for %s", taskID)
}

func (st *taskOperationsBoundedStore) GetLatestSpecVersion(ctx context.Context, taskID string) (core.SpecVersion, bool, error) {
	st.latestPlanCalls++
	return core.SpecVersion{}, false, fmt.Errorf("per-task latest plan forbidden for %s", taskID)
}

func TestTaskOperationsPaginationFiltersAndBatchesProjectionReads(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	base := store.NewMemory()
	for index, task := range []core.Task{
		{ID: "first", Workspace: "demo", Repo: "conveyor", State: core.TaskQueued},
		{ID: "second", Workspace: "demo", Repo: "web", State: core.TaskRunning},
		{ID: "third", Workspace: "demo", Repo: "web", State: core.TaskRunning},
	} {
		task.CreatedAt = time.Date(2026, 8, 7, 10, index, 0, 0, time.UTC)
		if err := base.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	observed := &taskOperationsBoundedStore{Store: base}
	server := NewServer(observed)
	server.Workspace = "demo"
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet,
		"/v1/task-operations?workspace_id=demo&state=running&repository=web&limit=1&offset=1", nil)))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if response.Header().Get("X-Conveyor-Total") != "2" || response.Header().Get("X-Conveyor-Limit") != "1" || response.Header().Get("X-Conveyor-Offset") != "1" {
		t.Fatalf("pagination headers = %+v", response.Header())
	}
	var items taskOperationsResponse
	if err := json.Unmarshal(response.Body.Bytes(), &items); err != nil {
		t.Fatal(err)
	}
	// The filtered page is newest-created first: third is offset zero, so the
	// second-created task occupies offset one.
	if len(items) != 1 || items[0].Task.ID != "second" {
		t.Fatalf("paged rows = %+v", items)
	}
	if observed.listEventsCalls != 0 || observed.latestPlanCalls != 0 {
		t.Fatalf("per-task reads = events:%d plans:%d", observed.listEventsCalls, observed.latestPlanCalls)
	}

	bad := httptest.NewRecorder()
	server.Handler().ServeHTTP(bad, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet,
		"/v1/task-operations?workspace_id=demo&state=unknown&limit=1", nil)))
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("invalid filter status=%d body=%s", bad.Code, bad.Body.String())
	}

	// A caller that names no limit reads the default page, with all three
	// paging headers, instead of the whole workspace (DEC-105(4)).
	defaulted := httptest.NewRecorder()
	server.Handler().ServeHTTP(defaulted, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/task-operations?workspace_id=demo", nil)))
	if defaulted.Code != http.StatusOK {
		t.Fatalf("default page status=%d body=%s", defaulted.Code, defaulted.Body.String())
	}
	if defaulted.Header().Get("X-Conveyor-Total") != "3" || defaulted.Header().Get("X-Conveyor-Limit") != strconv.Itoa(defaultTaskListLimit) || defaulted.Header().Get("X-Conveyor-Offset") != "0" {
		t.Fatalf("default page headers = %+v", defaulted.Header())
	}
	var all taskOperationsResponse
	if err := json.Unmarshal(defaulted.Body.Bytes(), &all); err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 || all[0].Task.ID != "third" || all[2].Task.ID != "first" {
		t.Fatalf("default page rows = %+v", all)
	}

	// offset without limit is a caller error rather than a silent full read.
	orphan := httptest.NewRecorder()
	server.Handler().ServeHTTP(orphan, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/task-operations?workspace_id=demo&offset=1", nil)))
	if orphan.Code != http.StatusBadRequest {
		t.Fatalf("offset without limit status=%d body=%s", orphan.Code, orphan.Body.String())
	}

	// The largest representable offset is served — an empty page past the end,
	// with the total still reported so a client can correct itself.
	edge := httptest.NewRecorder()
	server.Handler().ServeHTTP(edge, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, fmt.Sprintf(
		"/v1/task-operations?workspace_id=demo&limit=1&offset=%d", store.MaxTaskOperationsOffset), nil)))
	if edge.Code != http.StatusOK {
		t.Fatalf("boundary offset status=%d body=%s", edge.Code, edge.Body.String())
	}
	if edge.Header().Get("X-Conveyor-Total") != "3" ||
		edge.Header().Get("X-Conveyor-Offset") != strconv.Itoa(store.MaxTaskOperationsOffset) {
		t.Fatalf("boundary pagination headers = %+v", edge.Header())
	}
	var beyond taskOperationsResponse
	if err := json.Unmarshal(edge.Body.Bytes(), &beyond); err != nil {
		t.Fatal(err)
	}
	if len(beyond) != 0 {
		t.Fatalf("boundary offset rows = %+v", beyond)
	}

	// Anything past that bound is rejected at the edge. Passed through, it
	// narrows to int32 in Postgres — 2^31 to a negative OFFSET Postgres
	// rejects, 2^32+5 to a page starting at row 5 — while memory returned an
	// empty page for both. The stores must agree, so neither sees it.
	for _, offset := range []string{
		strconv.FormatInt(int64(store.MaxTaskOperationsOffset)+1, 10),
		"4294967301",
		"9223372036854775808",
		"-1",
	} {
		overflow := httptest.NewRecorder()
		server.Handler().ServeHTTP(overflow, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet,
			"/v1/task-operations?workspace_id=demo&limit=1&offset="+offset, nil)))
		if overflow.Code != http.StatusBadRequest {
			t.Fatalf("offset=%s status=%d body=%s", offset, overflow.Code, overflow.Body.String())
		}
	}

	// The limit bound is the store's, not a second copy of it.
	overLimit := httptest.NewRecorder()
	server.Handler().ServeHTTP(overLimit, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, fmt.Sprintf(
		"/v1/task-operations?workspace_id=demo&limit=%d", store.MaxTaskOperationsLimit+1), nil)))
	if overLimit.Code != http.StatusBadRequest {
		t.Fatalf("over-limit status=%d body=%s", overLimit.Code, overLimit.Body.String())
	}
}

// pullRequestReadCountingStore counts the batched pull-request event read, on
// top of the per-task read guards.
type pullRequestReadCountingStore struct {
	taskOperationsBoundedStore
	pullRequestCalls int
}

func (st *pullRequestReadCountingStore) ListMonitorPullRequestEventsForTasks(ctx context.Context, taskIDs []string) (map[string][]core.Event, error) {
	st.pullRequestCalls++
	return st.Store.ListMonitorPullRequestEventsForTasks(ctx, taskIDs)
}

// TestTaskOperationsIgnoresGroupAndOmitsRowPullRequest proves that the retired
// group selector is ignored like any other unrecognized parameter, that rows
// carry no pull request and the read issues no pull-request event read, and
// that the bounded detail still names the task's pull request
// (component-http-api, Activity and attention reads).
func TestTaskOperationsIgnoresGroupAndOmitsRowPullRequest(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	base := store.NewMemory()
	created := time.Date(2026, 10, 25, 9, 0, 0, 0, time.UTC)
	states := map[string]core.TaskState{"opened": core.TaskMerged, "closed": core.TaskClosed, "queued": core.TaskQueued}
	for index, id := range []string{"opened", "closed", "queued"} {
		task := core.Task{ID: id, Workspace: "demo", Title: id, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-" + id, State: states[id], NextStage: core.StageImplement, CreatedAt: created.Add(time.Duration(index) * time.Minute)}
		if err := base.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	const pullRequestURL = "https://example.test/acme/app/pull/12"
	if err := base.AppendEvent(ctx, core.Event{TaskID: "opened", Kind: "pull_request.opened", At: created.Add(time.Hour), Payload: core.JSONPayload(map[string]any{"url": pullRequestURL, "number": 12, "repository": "acme/app"})}); err != nil {
		t.Fatal(err)
	}

	observed := &pullRequestReadCountingStore{taskOperationsBoundedStore: taskOperationsBoundedStore{Store: base}}
	server := NewServer(observed)
	server.Workspace = "demo"
	read := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, path, nil)))
		return response
	}
	// conveyorHeaders keeps the headers the handler states; middleware headers
	// such as the request ID differ per request by design.
	conveyorHeaders := func(path string, response *httptest.ResponseRecorder) map[string]string {
		t.Helper()
		out := map[string]string{"Content-Type": response.Header().Get("Content-Type")}
		for name, values := range response.Header() {
			if strings.HasPrefix(name, "X-Conveyor-Group-") {
				t.Fatalf("%s answered retired group header %s=%v", path, name, values)
			}
			if strings.HasPrefix(name, "X-Conveyor-") {
				out[name] = strings.Join(values, ",")
			}
		}
		return out
	}

	for _, plain := range []string{"/v1/task-operations?workspace_id=demo", "/v1/task-operations?workspace_id=demo&limit=2", "/v1/task-operations?workspace_id=demo&limit=2&offset=1"} {
		want := read(plain)
		if want.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", plain, want.Code, want.Body.String())
		}
		wantHeaders := conveyorHeaders(plain, want)
		if strings.Contains(plain, "limit=") && wantHeaders["X-Conveyor-Total"] != "3" {
			t.Fatalf("%s headers=%v, want X-Conveyor-Total 3", plain, wantHeaders)
		}
		for _, selector := range []string{"group=operator", "group=agent", "group=waiting", "group=terminal", "group=", "group=Operator", "group=bogus", "group=operator&group=agent"} {
			path := plain + "&" + selector
			got := read(path)
			if got.Code != http.StatusOK || got.Body.String() != want.Body.String() {
				t.Fatalf("%s status=%d body=%s\nwant body=%s", path, got.Code, got.Body.String(), want.Body.String())
			}
			if gotHeaders := conveyorHeaders(path, got); fmt.Sprint(gotHeaders) != fmt.Sprint(wantHeaders) {
				t.Fatalf("%s headers=%v want %v", path, gotHeaders, wantHeaders)
			}
		}
	}

	response := read("/v1/task-operations?workspace_id=demo&group=terminal")
	var rows []map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("rows=%d body=%s", len(rows), response.Body.String())
	}
	for _, row := range rows {
		if raw, present := row["pull_request"]; present {
			t.Fatalf("row %s carries pull_request %s", row["task"], raw)
		}
	}
	if observed.pullRequestCalls != 0 {
		t.Fatalf("task-operations reads issued %d pull-request event reads", observed.pullRequestCalls)
	}
	if observed.listEventsCalls != 0 || observed.latestPlanCalls != 0 {
		t.Fatalf("per-task reads = events:%d plans:%d", observed.listEventsCalls, observed.latestPlanCalls)
	}

	// The bounded detail view still states the task's pull request.
	detailServer := NewServer(base)
	detailServer.Workspace = "demo"
	detail := httptest.NewRecorder()
	detailServer.Handler().ServeHTTP(detail, authenticatedMemoryRead(detailServer, httptest.NewRequest(http.MethodGet, "/v1/tasks/opened/activity?view=bounded&workspace_id=demo", nil)))
	if detail.Code != http.StatusOK {
		t.Fatalf("detail status=%d body=%s", detail.Code, detail.Body.String())
	}
	var bounded struct {
		Summaries struct {
			PullRequest *struct {
				URL string `json:"url"`
			} `json:"pull_request"`
		} `json:"summaries"`
	}
	if err := json.Unmarshal(detail.Body.Bytes(), &bounded); err != nil {
		t.Fatal(err)
	}
	if bounded.Summaries.PullRequest == nil || bounded.Summaries.PullRequest.URL != pullRequestURL {
		t.Fatalf("detail summaries.pull_request = %+v, want %s", bounded.Summaries.PullRequest, pullRequestURL)
	}
}

// AC-1.1 and AC-1.2: the projection is one flat, filterable list carrying the
// state and repository every row filters on, plus the durable dependency and
// blocking authority — never a second derivation of it (REQ-1).
func TestTaskOperationsListsEveryTaskWithDependencyAndBlockingState(t *testing.T) {
	t.Parallel()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	for _, id := range []string{"dep-open", "dep-closed", "dep-merged"} {
		if err := st.CreateTask(ctx, core.Task{ID: id, Workspace: "demo", Title: id, Repo: "conveyor", State: core.TaskRunning}); err != nil {
			t.Fatal(err)
		}
	}
	blocked := core.Task{ID: "blocked", Workspace: "demo", Title: "Blocked work", Repo: "web", State: core.TaskQueued}
	if err := st.CreateTaskWithDependencies(ctx, blocked, []string{"dep-open", "dep-closed", "dep-merged"}); err != nil {
		t.Fatal(err)
	}
	plane := taskops.New(st)
	if _, err := plane.Perform(ctx, "dep-merged", taskops.Command{Kind: core.TaskMergeRecover}); err != nil {
		t.Fatal(err)
	}
	if _, err := plane.Perform(ctx, "dep-closed", taskops.Command{Kind: core.TaskCancel}); err != nil {
		t.Fatal(err)
	}

	items := taskOperations(t, st)
	if len(items) != 4 {
		t.Fatalf("operations list carries %d rows, want every task", len(items))
	}
	row := items[taskOperationsRow(t, items, "blocked")]
	if row.Task.Repo != "web" || row.Task.State != "queued" {
		t.Fatalf("row filter fields = repo:%q state:%q", row.Task.Repo, row.Task.State)
	}
	if len(row.Task.Dependencies) != 3 {
		t.Fatalf("dependencies = %+v", row.Task.Dependencies)
	}
	// A merged dependency is satisfied, so it is a dependency but not a
	// blocker; a closed one blocks and can never be satisfied.
	if !slices.Equal(row.Task.BlockingTaskIDs, []string{"dep-closed", "dep-open"}) {
		t.Fatalf("blocking_task_ids = %v", row.Task.BlockingTaskIDs)
	}
	if !slices.Equal(row.UnsatisfiableTaskIDs, []string{"dep-closed"}) {
		t.Fatalf("unsatisfiable_task_ids = %v", row.UnsatisfiableTaskIDs)
	}
	unblocked := items[taskOperationsRow(t, items, "dep-open")]
	if len(unblocked.Task.BlockingTaskIDs) != 0 || len(unblocked.UnsatisfiableTaskIDs) != 0 {
		t.Fatalf("independent task reports blockers: %+v", unblocked)
	}
}

// AC-1.2: a rollup exists only where children exist, so a childless task
// reports absence instead of a rollup of zeroes.
func TestTaskOperationsRollsUpChildrenOnlyWhenChildrenExist(t *testing.T) {
	t.Parallel()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	for _, task := range []core.Task{
		{ID: "anchor", Workspace: "demo", Title: "Historical anchor", Repo: "conveyor", State: core.TaskRunning},
		{ID: "child-merged", Workspace: "demo", Title: "Merged child", Repo: "conveyor", State: core.TaskMerged, ParentTaskID: "anchor", OriginSpecVersion: 1, OriginSubID: "SUB-1"},
		{ID: "child-closed", Workspace: "demo", Title: "Closed child", Repo: "conveyor", State: core.TaskClosed, ParentTaskID: "anchor", OriginSpecVersion: 1, OriginSubID: "SUB-2"},
		{ID: "child-open", Workspace: "demo", Title: "Open child", Repo: "conveyor", State: core.TaskQueued, ParentTaskID: "anchor", OriginSpecVersion: 1, OriginSubID: "SUB-3"},
		{ID: "solo", Workspace: "demo", Title: "Standalone task", Repo: "conveyor", State: core.TaskQueued},
	} {
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
	}

	items := taskOperations(t, st)
	rollup := items[taskOperationsRow(t, items, "anchor")].ChildRollup
	if rollup == nil || *rollup != (taskChildRollup{Total: 3, Merged: 1, Closed: 1, Open: 1}) {
		t.Fatalf("anchor rollup = %+v", rollup)
	}
	if solo := items[taskOperationsRow(t, items, "solo")].ChildRollup; solo != nil {
		t.Fatalf("childless task fabricated a rollup: %+v", solo)
	}
}

// AC-1.3: each row carries the task's attached served requirements and
// governing System Design documents by identity and version, and represents an
// unattached task as unattached.
func TestTaskOperationsLinksAttachedContextAndReportsItsAbsence(t *testing.T) {
	t.Parallel()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	requirement, requirementVersion, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-tasks-view", Title: "Task-centric operations view"}, core.RequirementVersion{
		Content: "# Task-centric operations view", Origin: core.RequirementOriginOperator,
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Operators shall manage delivery through a list-first Tasks view."}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, requirementVersion.Version); err != nil {
		t.Fatal(err)
	}
	design, designVersion, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: "design-lifecycle", Title: "Work-order lifecycle", Category: "Architecture"}, core.SystemDesignVersion{
		Content: "# Work-order lifecycle\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/**\n```", Origin: core.SystemDesignOriginOperator,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmSystemDesignVersion(ctx, design.ID, designVersion.Version); err != nil {
		t.Fatal(err)
	}
	attached := core.Task{ID: "attached", Workspace: "demo", Title: "Attached task", Repo: "conveyor", State: core.TaskQueued}
	if err = st.CreateTaskWithDependenciesAndContext(ctx, attached, nil, store.TaskContextInput{
		RequirementIDs: []string{requirement.ID}, DesignIDs: []string{design.ID},
	}); err != nil {
		t.Fatal(err)
	}
	if err = st.CreateTask(ctx, core.Task{ID: "bare", Workspace: "demo", Title: "Unattached task", Repo: "conveyor", State: core.TaskQueued}); err != nil {
		t.Fatal(err)
	}

	items := taskOperations(t, st)
	context := items[taskOperationsRow(t, items, "attached")].Task.Context
	if len(context.Requirements) != 1 || context.Requirements[0].ID != requirement.ID ||
		context.Requirements[0].Title != "Task-centric operations view" || context.Requirements[0].Version != 1 {
		t.Fatalf("attached requirements = %+v", context.Requirements)
	}
	if len(context.Designs) != 1 || context.Designs[0].ID != design.ID ||
		context.Designs[0].Title != "Work-order lifecycle" || context.Designs[0].Version != 1 {
		t.Fatalf("attached designs = %+v", context.Designs)
	}
	bare := items[taskOperationsRow(t, items, "bare")].Task.Context
	if len(bare.Requirements) != 0 || len(bare.Designs) != 0 {
		t.Fatalf("unattached task fabricated context: %+v", bare)
	}
}

// AC-1.4: every plan-status outcome is read off durable authority — the
// persisted plan version and the audited gate command that parked or resumed
// it (design-task-lifecycle).
func TestTaskOperationsDerivesEveryPlanStatusFromDurableAuthority(t *testing.T) {
	t.Parallel()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	plane := taskops.New(st)
	for _, id := range []string{"no-plan", "pending", "approved", "redirected"} {
		if err := st.CreateTask(ctx, core.Task{ID: id, Workspace: "demo", Title: id, Repo: "conveyor", State: core.TaskRunning}); err != nil {
			t.Fatal(err)
		}
	}
	plan := func(taskID string) core.SpecVersion {
		t.Helper()
		version, err := st.CreateSpecVersion(ctx, core.SpecVersion{TaskID: taskID, Content: "## Approach\n\n## Done criteria\n"})
		if err != nil {
			t.Fatal(err)
		}
		return version
	}
	perform := func(taskID string, command core.TaskCommand) {
		t.Helper()
		if _, err := plane.Perform(ctx, taskID, taskops.Command{Kind: command}); err != nil {
			t.Fatal(err)
		}
	}
	plan("pending")
	perform("pending", core.TaskGateSpec)
	approved := plan("approved")
	if err := st.ApproveSpecVersion(ctx, "approved", approved.Version); err != nil {
		t.Fatal(err)
	}
	plan("redirected")
	perform("redirected", core.TaskGateSpec)
	perform("redirected", core.TaskInterventionRedirect)

	items := taskOperations(t, st)
	for taskID, want := range map[string]taskPlanStatus{
		"no-plan":    {State: taskPlanNone},
		"pending":    {State: taskPlanPendingGate, Version: 1},
		"approved":   {State: taskPlanApproved, Version: 1},
		"redirected": {State: taskPlanRedirected, Version: 1},
	} {
		if got := items[taskOperationsRow(t, items, taskID)].Plan; got != want {
			t.Fatalf("task %s plan = %+v, want %+v", taskID, got, want)
		}
	}
}

// TestTaskListRoutesIgnorePlanTextParameter proves that GET /v1/task-operations
// and GET /v1/tasks no longer read a plan_text parameter. An absent, true,
// false, empty, or malformed value gets the same status, paging headers, and
// body, including each row's plan metadata, and never a boolean-validation
// error. Ordinary filter and paging validation still answers 400, and a tag
// that GET /v1/tasks served without the parameter still answers 304 for a
// request that sends it, because the parsed query is the same.
func TestTaskListRoutesIgnorePlanTextParameter(t *testing.T) {
	t.Parallel()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	for index, task := range []core.Task{
		{ID: "approved", Workspace: "demo", Title: "approved", Repo: "web", State: core.TaskRunning},
		{ID: "unplanned", Workspace: "demo", Title: "unplanned", Repo: "web", State: core.TaskRunning},
		{ID: "elsewhere", Workspace: "demo", Title: "elsewhere", Repo: "conveyor", State: core.TaskQueued},
	} {
		task.CreatedAt = time.Date(2026, 11, 18, 10, index, 0, 0, time.UTC)
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	plan, err := st.CreateSpecVersion(ctx, core.SpecVersion{TaskID: "approved", Content: "## Approach\n\nA plan body no list states.\n\n## Done criteria\n"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ApproveSpecVersion(ctx, "approved", plan.Version); err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.Workspace = "demo"
	get := func(path string, header http.Header) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, path, nil)
		for key, values := range header {
			request.Header[key] = values
		}
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, request))
		return response
	}
	variants := []string{"", "&plan_text=true", "&plan_text=false", "&plan_text=", "&plan_text=maybe", "&plan_text=1&plan_text=nope"}
	for _, route := range []string{"/v1/task-operations", "/v1/tasks"} {
		// Page two of the filtered rows: the filter keeps the two web tasks and
		// the page holds the older one.
		base := route + "?workspace_id=demo&state=running&repository=web&limit=1&offset=1"
		want := get(base, nil)
		if want.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", base, want.Code, want.Body.String())
		}
		if want.Header().Get("X-Conveyor-Total") != "2" || want.Header().Get("X-Conveyor-Limit") != "1" || want.Header().Get("X-Conveyor-Offset") != "1" {
			t.Fatalf("%s paging headers = %+v", base, want.Header())
		}
		for _, variant := range variants[1:] {
			got := get(base+variant, nil)
			if got.Code != http.StatusOK {
				t.Fatalf("%s%s status=%d body=%s", base, variant, got.Code, got.Body.String())
			}
			for _, name := range []string{"X-Conveyor-Total", "X-Conveyor-Limit", "X-Conveyor-Offset"} {
				if got.Header().Get(name) != want.Header().Get(name) {
					t.Fatalf("%s%s %s = %q, want %q", base, variant, name, got.Header().Get(name), want.Header().Get(name))
				}
			}
			if !bytes.Equal(got.Body.Bytes(), want.Body.Bytes()) {
				t.Fatalf("%s%s body changed:\n got %s\nwant %s", base, variant, got.Body.String(), want.Body.String())
			}
		}
		// The parameter never excuses another input: an unknown state and a
		// malformed limit still answer 400.
		for _, invalid := range []string{"&state=unknown", "&limit=none"} {
			for _, variant := range variants {
				path := route + "?workspace_id=demo" + invalid + variant
				if got := get(path, nil); got.Code != http.StatusBadRequest || strings.Contains(got.Body.String(), "plan_text") {
					t.Fatalf("%s status=%d body=%s", path, got.Code, got.Body.String())
				}
			}
		}
	}

	// Every variant states the approved row's plan as metadata and no plan
	// body, exactly as a request without the parameter does.
	for _, variant := range variants {
		path := "/v1/task-operations?workspace_id=demo" + variant
		response := get(path, nil)
		if response.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", path, response.Code, response.Body.String())
		}
		if strings.Contains(response.Body.String(), "A plan body no list states.") {
			t.Fatalf("%s carried plan text: %s", path, response.Body.String())
		}
		var items taskOperationsResponse
		if err := json.Unmarshal(response.Body.Bytes(), &items); err != nil {
			t.Fatal(err)
		}
		if len(items) != 3 {
			t.Fatalf("%s rows = %d, want 3", path, len(items))
		}
		if got := items[taskOperationsRow(t, items, "approved")].Plan; got != (taskPlanStatus{State: taskPlanApproved, Version: plan.Version}) {
			t.Fatalf("%s approved plan = %+v", path, got)
		}
		if got := items[taskOperationsRow(t, items, "unplanned")].Plan; got != (taskPlanStatus{State: taskPlanNone}) {
			t.Fatalf("%s unplanned plan = %+v", path, got)
		}
	}

	// A conditional task list read binds the parsed query, which no longer
	// holds a plan-text choice, so the tag served without the parameter
	// admits a request that sends any value of it.
	first := get("/v1/tasks?workspace_id=demo", nil)
	tag := first.Header().Get("ETag")
	if first.Code != http.StatusOK || tag == "" {
		t.Fatalf("task list status=%d etag=%q body=%s", first.Code, tag, first.Body.String())
	}
	for _, variant := range variants[1:] {
		path := "/v1/tasks?workspace_id=demo" + variant
		if got := get(path, http.Header{"If-None-Match": {tag}}); got.Code != http.StatusNotModified || got.Body.Len() != 0 {
			t.Fatalf("%s with the unparameterized tag: status=%d body=%s", path, got.Code, got.Body.String())
		}
	}
}

// AC-1.5: the projection exposes no priority or declared-phase field. Assignee
// is durable task authority and therefore belongs on the task projection.
func TestTaskOperationsExposesAssigneeButNoRetiredFields(t *testing.T) {
	t.Parallel()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	if err := st.CreateTask(ctx, core.Task{ID: "solo", Workspace: "demo", Title: "Standalone task", Repo: "conveyor", State: core.TaskQueued}); err != nil {
		t.Fatal(err)
	}
	if err := store.SetMemoryWorkspaceMember(st, "demo", "usr-assigned", true); err != nil {
		t.Fatal(err)
	}
	if _, err := taskops.New(st).SetAssignee(ctx, "solo", "usr-assigned"); err != nil {
		t.Fatal(err)
	}
	server := NewServer(st)
	server.Workspace = "demo"
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/task-operations?workspace_id=demo", nil)))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var rows []map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %d", len(rows))
	}
	var task map[string]json.RawMessage
	if err := json.Unmarshal(rows[0]["task"], &task); err != nil {
		t.Fatal(err)
	}
	if _, present := task["assignee"]; !present {
		t.Fatalf("task omits assignee: %s", response.Body.String())
	}
	for _, barred := range []string{"priority", "phase", "declared_phase"} {
		if _, present := rows[0][barred]; present {
			t.Fatalf("row carries barred field %q: %s", barred, response.Body.String())
		}
		if _, present := task[barred]; present {
			t.Fatalf("task carries barred field %q: %s", barred, response.Body.String())
		}
	}
}

// The shared Tasks/Board filter family reaches the store as query parameters on
// the same authenticated route (AC-2.4). What each member means is asserted
// once against both stores in storetest; what this covers is the edge: that the
// route reads every member, that both surfaces read it from the same parser, and
// that unusable input is refused rather than dropped — a silently ignored filter
// renders a workspace holding the wrong rows.
func TestTaskFilterParametersReachTheStoreOnBothSurfaces(t *testing.T) {
	t.Parallel()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	get := func(t *testing.T, target string) *httptest.ResponseRecorder {
		t.Helper()
		server := NewServer(st)
		server.Workspace = "demo"
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, target, nil)))
		return response
	}
	for index, seed := range []struct {
		id     string
		title  string
		repo   string
		branch string
		state  core.TaskState
		serves string
	}{
		{"ledger-sweep", "Ledger sweep", "conveyor", "conveyor/task-ledger-sweep", core.TaskQueued, "req-ledger"},
		{"rollout", "Rollout", "web", "web/hotfix-rollout", core.TaskRunning, ""},
	} {
		task := core.Task{
			ID: seed.id, Workspace: "demo", Title: seed.title, Repo: seed.repo, Source: "operator",
			Branch: seed.branch, State: seed.state,
			CreatedAt: time.Date(2026, 8, 1, 10, index, 0, 0, time.UTC),
		}
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		if seed.serves == "" {
			continue
		}
		if err := st.AppendEvent(ctx, core.Event{
			TaskID: seed.id, Kind: store.TaskContextRequirementAdded,
			At:      time.Date(2026, 8, 2, 10, 0, 0, 0, time.UTC),
			Payload: core.JSONPayload(map[string]any{"id": seed.serves, "version": 1}),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SetMemoryWorkspaceMember(st, "demo", "usr-ledger", true); err != nil {
		t.Fatal(err)
	}
	if _, err := taskops.New(st).SetAssignee(ctx, "ledger-sweep", "usr-ledger"); err != nil {
		t.Fatal(err)
	}

	// Each member narrows to exactly the seeded row that carries it. The
	// created-at bounds straddle the two creation instants. The later attachment
	// event must not move ledger-sweep across this boundary. The updated-at
	// bounds read last activity instead: assignment stamps ledger-sweep with a
	// current event, while rollout has none and stays at its creation instant.
	for _, applied := range []struct {
		name  string
		query string
		want  string
	}{
		{"free text", "q=LEDGER", "ledger-sweep"},
		{"free text on the assigned branch", "q=hotfix", "rollout"},
		{"served requirement", "serves_requirement=req-ledger", "ledger-sweep"},
		{"created from", "created_from=2026-08-01T10:00:30Z", "rollout"},
		{"created to", "created_to=2026-08-01T10:00:30Z", "ledger-sweep"},
		{"updated from", "updated_from=2026-08-02T10:00:01Z", "ledger-sweep"},
		{"updated to", "updated_to=2026-08-02T00:00:00Z", "rollout"},
		{"updated and created together", "updated_from=2026-08-02T10:00:01Z&created_to=2026-08-01T10:00:30Z", "ledger-sweep"},
		{"state and repository", "state=running&repository=web", "rollout"},
		{"assigned user", "assignee=usr-ledger", "ledger-sweep"},
		{"unassigned", "assignee=unassigned", "rollout"},
	} {
		t.Run(applied.name, func(t *testing.T) {
			for _, surface := range []string{"/v1/task-operations", "/v1/activity"} {
				response := get(t, surface+"?workspace_id=demo&"+applied.query)
				if response.Code != http.StatusOK {
					t.Fatalf("%s status=%d body=%s", surface, response.Code, response.Body.String())
				}
				var rows []struct {
					Task struct {
						ID string `json:"id"`
					} `json:"task"`
				}
				if err := json.Unmarshal(response.Body.Bytes(), &rows); err != nil {
					t.Fatalf("%s decode %s: %v", surface, response.Body.String(), err)
				}
				if len(rows) != 1 || rows[0].Task.ID != applied.want {
					t.Fatalf("%s rows = %s, want only %q", surface, response.Body.String(), applied.want)
				}
			}
		})
	}

	// A repeated parameter is a disjunction: both listed states match, so both
	// seeded rows come back through one filter member.
	several := get(t, "/v1/task-operations?workspace_id=demo&state=queued&state=running")
	if several.Code != http.StatusOK ||
		!strings.Contains(several.Body.String(), `"id":"ledger-sweep"`) ||
		!strings.Contains(several.Body.String(), `"id":"rollout"`) {
		t.Fatalf("repeated state filter status=%d body=%s", several.Code, several.Body.String())
	}

	// A governing-design filter no task carries is an empty result, not the
	// unfiltered workspace: an unread parameter would look like the latter.
	empty := get(t, "/v1/task-operations?workspace_id=demo&governing_design=design-nobody-attached")
	if empty.Code != http.StatusOK || strings.Contains(empty.Body.String(), `"id":"rollout"`) {
		t.Fatalf("unattached design filter status=%d body=%s", empty.Code, empty.Body.String())
	}
	unknownAssignee := get(t, "/v1/task-operations?workspace_id=demo&assignee=usr-nobody&limit=1&offset=0")
	if unknownAssignee.Code != http.StatusOK || unknownAssignee.Header().Get("X-Conveyor-Total") != "0" || unknownAssignee.Body.String() != "[]\n" {
		t.Fatalf("unknown assignee status=%d total=%q body=%s", unknownAssignee.Code, unknownAssignee.Header().Get("X-Conveyor-Total"), unknownAssignee.Body.String())
	}

	for _, rejected := range []struct {
		name  string
		query string
	}{
		{"unparseable instant", "created_from=last-tuesday"},
		{"non-RFC-3339 date", "created_to=2026-08-02"},
		{"inverted range", "created_from=2026-08-09T00:00:00Z&created_to=2026-08-02T00:00:00Z"},
		{"unparseable updated instant", "updated_from=yesterday"},
		{"inverted updated range", "updated_from=2026-08-09T00:00:00Z&updated_to=2026-08-02T00:00:00Z"},
	} {
		t.Run("rejects "+rejected.name, func(t *testing.T) {
			for _, surface := range []string{"/v1/task-operations", "/v1/activity"} {
				response := get(t, surface+"?workspace_id=demo&"+rejected.query)
				if response.Code != http.StatusBadRequest {
					t.Fatalf("%s status=%d body=%s", surface, response.Code, response.Body.String())
				}
			}
		})
	}

	// The review inbox is the whole outstanding queue by construction: an
	// operator narrowing a board must not also narrow what is waiting on them.
	reviews := get(t, "/v1/reviews?workspace_id=demo&q=nothing-matches-this")
	if reviews.Code != http.StatusOK {
		t.Fatalf("reviews status=%d body=%s", reviews.Code, reviews.Body.String())
	}
}

// TestUpdatedTaskFilterValidationAndPagination proves the Updated bounds on
// every surface that parses the shared filter (AC-2.4): last activity, not
// creation, selects a row; either bound may stand alone; offsets in RFC 3339
// instants are honored; malformed, equal, and inverted ranges answer 400; the
// Created family stays an independent predicate; and the page and its total
// share the predicate before paging (AC-2.3).
func TestUpdatedTaskFilterValidationAndPagination(t *testing.T) {
	t.Parallel()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	get := func(t *testing.T, target string) *httptest.ResponseRecorder {
		t.Helper()
		server := NewServer(st)
		server.Workspace = "demo"
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, target, nil)))
		return response
	}
	at := func(month, day int) time.Time { return time.Date(2026, time.Month(month), day, 12, 0, 0, 0, time.UTC) }
	// stale-start was created first but is the most recently active; fresh
	// was created last and never touched; middle sits between them.
	for _, seed := range []struct {
		id       string
		created  time.Time
		activity []time.Time
	}{
		{"stale-start", at(1, 1), []time.Time{at(6, 1), at(2, 1)}},
		{"middle", at(2, 1), []time.Time{at(4, 1)}},
		{"fresh", at(3, 1), nil},
	} {
		if err := st.CreateTask(ctx, core.Task{ID: seed.id, Workspace: "demo", Title: seed.id, Repo: "conveyor", Source: "operator", State: core.TaskQueued, CreatedAt: seed.created}); err != nil {
			t.Fatal(err)
		}
		for _, when := range seed.activity {
			if err := st.AppendEvent(ctx, core.Event{TaskID: seed.id, Kind: "task.state_changed", At: when, Payload: core.JSONPayload(map[string]any{"state": "queued"})}); err != nil {
				t.Fatal(err)
			}
		}
	}
	ids := func(t *testing.T, response *httptest.ResponseRecorder) []string {
		t.Helper()
		var rows []struct {
			Task struct {
				ID string `json:"id"`
			} `json:"task"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &rows); err != nil {
			t.Fatalf("decode %s: %v", response.Body.String(), err)
		}
		out := make([]string, 0, len(rows))
		for _, row := range rows {
			out = append(out, row.Task.ID)
		}
		return out
	}
	for _, applied := range []struct {
		name  string
		query string
		want  []string
	}{
		{"lower bound only", "updated_from=2026-03-15T00:00:00Z", []string{"middle", "stale-start"}},
		{"upper bound only", "updated_to=2026-03-15T00:00:00Z", []string{"fresh"}},
		// stale-start's February event was appended after June; June wins.
		{"window uses newest activity", "updated_from=2026-05-01T00:00:00Z&updated_to=2026-07-01T00:00:00Z", []string{"stale-start"}},
		{"older appended event does not count", "updated_from=2026-01-15T00:00:00Z&updated_to=2026-02-15T00:00:00Z", nil},
		{"lower bound is inclusive", "updated_from=2026-04-01T12:00:00Z&updated_to=2026-04-02T00:00:00Z", []string{"middle"}},
		{"upper bound is exclusive", "updated_from=2026-03-15T00:00:00Z&updated_to=2026-04-01T12:00:00Z", nil},
		// 14:00+02:00 is the 12:00Z instant middle's event carries.
		{"offset instant", "updated_from=2026-04-01T14:00:00%2B02:00&updated_to=2026-04-01T14:00:01%2B02:00", []string{"middle"}},
		{"created and updated intersect", "updated_from=2026-03-15T00:00:00Z&created_from=2026-01-15T00:00:00Z", []string{"middle"}},
	} {
		t.Run(applied.name, func(t *testing.T) {
			for _, surface := range []string{"/v1/task-operations", "/v1/activity"} {
				response := get(t, surface+"?workspace_id=demo&"+applied.query)
				if response.Code != http.StatusOK {
					t.Fatalf("%s status=%d body=%s", surface, response.Code, response.Body.String())
				}
				got := ids(t, response)
				slices.Sort(got)
				want := slices.Clone(applied.want)
				slices.Sort(want)
				if !slices.Equal(got, want) {
					t.Fatalf("%s rows=%v want %v", surface, got, want)
				}
			}
		})
	}

	// The page and its total share the predicate, across the 1-200 limit range.
	for offset, want := range []string{"middle", "stale-start"} {
		response := get(t, fmt.Sprintf("/v1/task-operations?workspace_id=demo&updated_from=2026-03-15T00:00:00Z&limit=1&offset=%d", offset))
		if response.Code != http.StatusOK || response.Header().Get("X-Conveyor-Total") != "2" {
			t.Fatalf("page %d status=%d total=%q body=%s", offset, response.Code, response.Header().Get("X-Conveyor-Total"), response.Body.String())
		}
		if got := ids(t, response); len(got) != 1 || got[0] != want {
			t.Fatalf("page %d rows=%v want [%s]", offset, got, want)
		}
	}
	for _, surface := range []string{"/v1/task-operations", "/v1/activity"} {
		full := get(t, surface+"?workspace_id=demo&updated_from=2026-03-15T00:00:00Z&limit=200")
		if full.Code != http.StatusOK || full.Header().Get("X-Conveyor-Total") != "2" {
			t.Fatalf("%s limit=200 status=%d total=%q body=%s", surface, full.Code, full.Header().Get("X-Conveyor-Total"), full.Body.String())
		}
		if over := get(t, surface+"?workspace_id=demo&updated_from=2026-03-15T00:00:00Z&limit=201"); over.Code != http.StatusBadRequest {
			t.Fatalf("%s limit=201 status=%d body=%s", surface, over.Code, over.Body.String())
		}
	}

	// Attention reads no filter, so it refuses an otherwise valid Updated bound
	// instead of ignoring it, and names the parameter. The refusal is not the
	// retired-spelling refusal (component-next-action invariant 24).
	refusedFilter := get(t, "/v1/attention/tasks?workspace_id=demo&updated_from=2026-03-15T00:00:00Z&updated_to=2026-07-01T00:00:00Z")
	if refusedFilter.Code != http.StatusBadRequest || !strings.Contains(refusedFilter.Body.String(), "updated_from") || strings.Contains(refusedFilter.Body.String(), "retired") {
		t.Fatalf("attention updated range status=%d body=%s", refusedFilter.Code, refusedFilter.Body.String())
	}
	for _, rejected := range []struct {
		name  string
		query string
	}{
		{"malformed lower", "updated_from=last-tuesday"},
		{"date without time", "updated_to=2026-08-02"},
		{"equal bounds", "updated_from=2026-04-01T12:00:00Z&updated_to=2026-04-01T12:00:00Z"},
		{"inverted bounds", "updated_from=2026-06-01T00:00:00Z&updated_to=2026-02-01T00:00:00Z"},
		// Each family is validated on its own: a valid Updated range cannot
		// rescue an inverted Created range.
		{"valid updated with inverted created", "updated_from=2026-01-01T00:00:00Z&created_from=2026-06-01T00:00:00Z&created_to=2026-02-01T00:00:00Z"},
	} {
		t.Run("rejects "+rejected.name, func(t *testing.T) {
			for _, surface := range []string{"/v1/task-operations", "/v1/activity", "/v1/attention/tasks"} {
				response := get(t, surface+"?workspace_id=demo&"+rejected.query)
				if response.Code != http.StatusBadRequest {
					t.Fatalf("%s status=%d body=%s", surface, response.Code, response.Body.String())
				}
				if strings.Contains(response.Body.String(), "retired") {
					t.Fatalf("%s refused updated bounds as retired: %s", surface, response.Body.String())
				}
			}
		})
	}
}

// Staleness renders from the task-level surface, so the
// row carries the derived staleness reason a task cannot move — "needs operator"
// alone does not say why. It travels as the list-scoped summary, never the work
// order the detail surfaces render. A terminal task carries none: there is
// nothing left to unstick.
func TestTaskOperationsProjectsStalledStateAndDropsItOnTerminalTasks(t *testing.T) {
	t.Parallel()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	const failure = "harness exited before completing work order"
	for _, task := range []core.Task{
		{ID: "stuck", Workspace: "demo", Title: "Stuck work", Repo: "conveyor", State: core.TaskQueued},
		{ID: "shipped", Workspace: "demo", Title: "Shipped work", Repo: "conveyor", State: core.TaskMerged},
	} {
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		jobID := task.ID + "-implement-1"
		if err := st.CreateJob(ctx, core.Job{ID: jobID, TaskID: task.ID, Stage: core.StageImplement}); err != nil {
			t.Fatal(err)
		}
		if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{
			ID: jobID, TaskID: task.ID, JobID: jobID,
			Stage: core.StageImplement, AutomaticRetryCount: 3, LastFailureMessage: failure,
		}); err != nil {
			t.Fatal(err)
		}
	}

	items := taskOperations(t, st)
	stuck := items[taskOperationsRow(t, items, "stuck")]
	if stuck.Stalled == nil || !stuck.Stalled.Needed {
		t.Fatalf("stalled row = %+v", stuck)
	}
	if stuck.Stalled.Reason != "dispatch is failing repeatedly" || stuck.Stalled.LastFailure != failure {
		t.Fatalf("stalled reason = %q failure = %q", stuck.Stalled.Reason, stuck.Stalled.LastFailure)
	}
	// Stalled and needs-attention are independent facts: a task can hold at a
	// gate and carry a stalled order at once, so the row states both.
	if !stuck.NeedsAttention {
		t.Fatalf("a stalled row must also read as needing an operator: %+v", stuck)
	}
	if shipped := items[taskOperationsRow(t, items, "shipped")]; shipped.Stalled != nil {
		t.Fatalf("terminal row retained stalled state: %+v", shipped.Stalled)
	}
}

func TestTaskDetailProjectionPreservesOperationalJSON(t *testing.T) {
	// Includes integers above JavaScript's exact range, nested arrays, and keys
	// whose names only resemble the two snapshot body keys.
	payload := json.RawMessage(`{"id":9007199254740993,"governance_snapshot_id":"pin","nested":[{"governance_snapshot":{"large":"body"},"served_requirement_snapshot":[],"url":"/evidence/1"}],"number":1.234567890123456789}`)
	item := reviewItem{Task: core.Task{ID: "projection", Body: "body"}, Events: []core.Event{{ID: 9007199254740993, TaskID: "projection", Payload: payload}}, WorkOrders: []workOrderActivityView{}, CheckoutAvailable: true, CheckoutCommand: "conveyor run projection", NeedsAttention: true, AtMergeGate: true, Spec: &core.SpecVersion{Content: "approved plan"}}
	before, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	projected, err := json.Marshal(taskDetailProjection{item})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`9007199254740993`, `1.234567890123456789`, `"audit_available":true`, `"governance_snapshot_id":"pin"`, `"url":"/evidence/1"`} {
		if !bytes.Contains(projected, []byte(want)) {
			t.Fatalf("missing %s: %s", want, projected)
		}
	}
	for _, unwanted := range []string{`"governance_snapshot":`, `"served_requirement_snapshot":`} {
		if bytes.Contains(projected, []byte(unwanted)) {
			t.Fatalf("snapshot leaked: %s", projected)
		}
	}
	var fullFields, projectedFields map[string]json.RawMessage
	_ = json.Unmarshal(before, &fullFields)
	_ = json.Unmarshal(projected, &projectedFields)
	for key, value := range fullFields {
		if key != "events" && !bytes.Equal(value, projectedFields[key]) {
			t.Fatalf("operational field %s changed", key)
		}
	}
	after, _ := json.Marshal(item)
	if !bytes.Equal(before, after) {
		t.Fatal("projection mutated its source")
	}
}

func TestTaskDetailAuditSnapshots(t *testing.T) {
	// Seed the reported event/order shape. All timing and size observations here
	// are memory-store tests, not live deployment performance measurements.
	t.Run("real clock without a fixture time", func(t *testing.T) {
		// Every other caller of the memory store must still get the real time.
		ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
		st := store.NewMemory()
		before := time.Now()
		if err := st.CreateTask(ctx, core.Task{ID: "clock-task", Workspace: "demo"}); err != nil {
			t.Fatal(err)
		}
		if err := st.CreateJob(ctx, core.Job{ID: "clock-job", TaskID: "clock-task", Stage: core.StageReview, State: core.JobPending}); err != nil {
			t.Fatal(err)
		}
		createMemoryWorkOrderInState(t, st, ctx, core.WorkOrder{ID: "clock-order", JobID: "clock-job", TaskID: "clock-task", Stage: core.StageReview, State: core.WorkOrderQueued})
		after := time.Now()
		order, err := st.GetWorkOrder(ctx, "clock-order")
		if err != nil {
			t.Fatal(err)
		}
		events, err := st.ListEvents(ctx, "clock-task")
		if err != nil || len(events) != 4 {
			t.Fatalf("real clock events: %v, count=%d, want 4", err, len(events))
		}
		written := map[string]time.Time{"order created": order.CreatedAt, "order updated": order.UpdatedAt, "order queued": order.QueueEnteredAt, "order deadline": order.QueueDeadline.Add(-24 * time.Hour)}
		for _, event := range events {
			written[event.Kind] = event.At
		}
		if len(written) != 8 {
			t.Fatalf("real clock fixture recorded %d times, want 8", len(written))
		}
		for name, at := range written {
			if at.Before(before) || at.After(after) {
				t.Fatalf("%s time %s is outside the real clock range %s to %s", name, at, before, after)
			}
		}
	})
	var smallProjectionSize int
	for _, snapshotSize := range []int{500_000, 1_000_000} {
		t.Run(strconv.Itoa(snapshotSize), func(t *testing.T) {
			ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
			st := store.NewMemory()
			// JSON drops the trailing zeros of a time. Both sizes must therefore
			// write the same times, or the clock alone changes the response size.
			task := core.Task{ID: "audit-task", Workspace: "demo", State: core.TaskRunning, Title: "Audit task", Body: "Keep task context", CreatedAt: time.Date(2026, 9, 16, 12, 0, 0, 0, time.UTC)}
			auditTime := task.CreatedAt.Add(123456789 * time.Nanosecond)
			ctx = store.WithMemoryAuditTimeForTest(ctx, auditTime)
			if err := st.CreateTask(ctx, task); err != nil {
				t.Fatal(err)
			}
			for _, foreign := range []core.Task{{ID: "other-task", Workspace: "demo"}, {ID: "foreign-task", Workspace: "foreign"}} {
				if err := st.CreateTask(store.WithWorkspace(ctx, foreign.Workspace), foreign); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := st.CreateSpecVersion(ctx, core.SpecVersion{TaskID: task.ID, Content: "Keep the plan", CreatedAt: auditTime}); err != nil {
				t.Fatal(err)
			}
			snapshot := &core.GovernanceSnapshot{ResolutionNotes: []string{strings.Repeat("s", snapshotSize)}}
			for i := 0; i < 7; i++ {
				order := core.WorkOrder{ID: fmt.Sprintf("audit-order-%d", i), TaskID: task.ID, JobID: fmt.Sprintf("audit-job-%d", i), Stage: core.StageReview, State: core.WorkOrderQueued, ClientTokenHash: "private-hash"}
				if i == 6 {
					order.GovernanceSnapshot = snapshot
				}
				if err := st.CreateJob(ctx, core.Job{ID: order.JobID, TaskID: task.ID, Stage: core.StageReview, State: core.JobPending}); err != nil {
					t.Fatal(err)
				}
				createMemoryWorkOrderInState(t, st, ctx, order)
			}
			if err := st.CreateJob(ctx, core.Job{ID: "other-job", TaskID: "other-task", Stage: core.StageReview, State: core.JobPending}); err != nil {
				t.Fatal(err)
			}
			createMemoryWorkOrderInState(t, st, ctx, core.WorkOrder{ID: "other-order", JobID: "other-job", TaskID: "other-task", Stage: core.StageReview, State: core.WorkOrderQueued})
			if err := st.CreateJob(store.WithWorkspace(ctx, "foreign"), core.Job{ID: "foreign-job", TaskID: "foreign-task", Stage: core.StageReview, State: core.JobPending}); err != nil {
				t.Fatal(err)
			}
			createMemoryWorkOrderInState(t, st, store.WithWorkspace(ctx, "foreign"), core.WorkOrder{ID: "foreign-order", JobID: "foreign-job", TaskID: "foreign-task", Stage: core.StageReview, State: core.WorkOrderQueued})
			foreignEvents, err := st.ListEvents(store.WithWorkspace(ctx, "foreign"), "foreign-task")
			if err != nil || len(foreignEvents) == 0 {
				t.Fatalf("foreign event fixture: %v, count=%d", err, len(foreignEvents))
			}
			foreignEventID := strconv.FormatInt(foreignEvents[0].ID, 10)
			// CreateWorkOrder may append its own events; bring the fixture to 482.
			existing, err := st.ListEvents(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			for i := len(existing); i < 482; i++ {
				payload := json.RawMessage(`{"message":"operational progress","evidence":"/v1/artifacts/proof"}`)
				if i >= 479 {
					payload, err = json.Marshal(map[string]any{"id": "audit-order-6", "governance_snapshot": snapshot, "nested": []any{map[string]any{"served_requirement_snapshot": []any{map[string]any{"content": "requirement authority"}}}}, "evidence": "/v1/artifacts/proof"})
					if err != nil {
						t.Fatal(err)
					}
				}
				if err := st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "work_order.updated", Payload: payload, At: task.CreatedAt.Add(time.Duration(i) * time.Second)}); err != nil {
					t.Fatal(err)
				}
			}
			beforeEvents, err := st.ListEvents(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			beforeOrder, err := st.GetWorkOrder(ctx, "audit-order-6")
			if err != nil {
				t.Fatal(err)
			}
			beforeBytes, err := json.Marshal(beforeEvents)
			if err != nil {
				t.Fatal(err)
			}
			orderBytes, err := json.Marshal(beforeOrder)
			if err != nil {
				t.Fatal(err)
			}
			if len(beforeEvents) != 482 {
				t.Fatalf("event fixture count=%d, want 482", len(beforeEvents))
			}
			// The store writes these times itself, so check that each one came
			// from the fixture. One missed time brings the clock back.
			spec, found, err := st.GetLatestSpecVersion(ctx, task.ID)
			if err != nil || !found || !spec.CreatedAt.Equal(auditTime) {
				t.Fatalf("wrong plan time %s, want %s: found=%t err=%v", spec.CreatedAt, auditTime, found, err)
			}
			checkOrderTimes := func(source string, order core.WorkOrder) {
				t.Helper()
				for _, field := range []struct {
					name     string
					at, want time.Time
				}{
					{"created", order.CreatedAt, auditTime},
					{"updated", order.UpdatedAt, auditTime},
					{"queued", order.QueueEnteredAt, auditTime},
					{"deadline", order.QueueDeadline, auditTime.Add(24 * time.Hour)},
				} {
					if !field.at.Equal(field.want) {
						t.Fatalf("wrong order time in %s: %s=%s, want %s", source, field.name, field.at, field.want)
					}
				}
			}
			setupEvents := map[string]int{}
			seededEvents := 0
			var orderCreated core.Event
			for _, event := range beforeEvents {
				if event.Kind == "work_order.updated" {
					want := task.CreatedAt.Add(time.Duration(len(existing)+seededEvents) * time.Second)
					if !event.At.Equal(want) {
						t.Fatalf("wrong event time for %s event %d: %s, want %s", event.Kind, event.ID, event.At, want)
					}
					seededEvents++
					continue
				}
				// The two events of the task itself take the task's own fixed time.
				want := auditTime
				if event.Kind == "task.created" || event.Kind == core.EventTaskPlanStateChanged {
					want = task.CreatedAt
				}
				if !event.At.Equal(want) {
					t.Fatalf("wrong event time for %s event %d: %s, want %s", event.Kind, event.ID, event.At, want)
				}
				setupEvents[event.Kind]++
				if event.Kind != "work_order.created" {
					continue
				}
				var recorded core.WorkOrder
				if err := json.Unmarshal(event.Payload, &recorded); err != nil {
					t.Fatal(err)
				}
				checkOrderTimes("event for "+event.JobID, recorded)
				if event.JobID == beforeOrder.JobID {
					orderCreated = event
				}
			}
			if len(existing) != 17 || setupEvents["task.created"] != 1 || setupEvents[core.EventTaskPlanStateChanged] != 1 || setupEvents["spec.version_created"] != 1 || setupEvents["job.created"] != 7 || setupEvents["work_order.created"] != 7 {
				t.Fatalf("fixture events before the seeded ones: count=%d kinds=%v", len(existing), setupEvents)
			}
			if orderCreated.ID == 0 {
				t.Fatal("the pinned order has no creation event")
			}
			for i := 0; i < 7; i++ {
				order, err := st.GetWorkOrder(ctx, fmt.Sprintf("audit-order-%d", i))
				if err != nil {
					t.Fatal(err)
				}
				checkOrderTimes(order.ID, order)
			}
			// The leak checks below mean something only when the stored records
			// really hold the snapshots and the private hash.
			selected := beforeEvents[len(beforeEvents)-1]
			var selectedPayload struct {
				GovernanceSnapshot *core.GovernanceSnapshot `json:"governance_snapshot"`
				Nested             []struct {
					ServedRequirementSnapshot []struct {
						Content string `json:"content"`
					} `json:"served_requirement_snapshot"`
				} `json:"nested"`
			}
			if err := json.Unmarshal(selected.Payload, &selectedPayload); err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(selected.Payload, []byte(`"governance_snapshot":`)) || !bytes.Contains(selected.Payload, []byte(`"served_requirement_snapshot":`)) || !bytes.Contains(orderBytes, []byte(`"governance_snapshot":`)) {
				t.Fatal("stored fixture is missing a snapshot key")
			}
			for name, stored := range map[string]*core.GovernanceSnapshot{"last event": selectedPayload.GovernanceSnapshot, "pinned order": beforeOrder.GovernanceSnapshot} {
				if stored == nil || len(stored.ResolutionNotes) != 1 || len(stored.ResolutionNotes[0]) != snapshotSize {
					t.Fatalf("%s does not hold the %d-byte snapshot", name, snapshotSize)
				}
			}
			if len(selectedPayload.Nested) != 1 || len(selectedPayload.Nested[0].ServedRequirementSnapshot) != 1 || selectedPayload.Nested[0].ServedRequirementSnapshot[0].Content != "requirement authority" {
				t.Fatalf("last event nested snapshot = %+v", selectedPayload.Nested)
			}
			if beforeOrder.ClientTokenHash != "private-hash" {
				t.Fatalf("stored private hash = %q", beforeOrder.ClientTokenHash)
			}
			// The memory store hands out records that share its own memory. Keep
			// separate copies, so that a changed record cannot change its copy too.
			detachedEvents := append([]core.Event(nil), beforeEvents...)
			for i := range detachedEvents {
				detachedEvents[i].Payload = bytes.Clone(detachedEvents[i].Payload)
			}
			var decodedOrder core.WorkOrder
			if err := json.Unmarshal(orderBytes, &decodedOrder); err != nil {
				t.Fatal(err)
			}
			detachedOrder := beforeOrder
			detachedOrder.GovernanceSnapshot = decodedOrder.GovernanceSnapshot
			if !reflect.DeepEqual(detachedEvents, beforeEvents) || !reflect.DeepEqual(detachedOrder, beforeOrder) {
				t.Fatal("detached copies differ from the stored records")
			}
			srv := NewServer(st)
			srv.Workspaces = &fakeWorkspaceControl{items: []core.Workspace{{ID: "demo"}, {ID: "foreign"}}}
			srv.Memberships = &membershipFixture{workspaces: []core.Workspace{{ID: "demo"}, {ID: "foreign"}}, roles: map[string]map[string]core.WorkspaceRole{"local-operator": {"demo": core.WorkspaceRoleOperator}}}
			h := authenticatedMemoryHandler(srv)
			read := func(path string) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
				return rec
			}
			start := time.Now()
			detail := read("/v1/tasks/audit-task/activity?workspace_id=demo")
			elapsed := time.Since(start)
			if detail.Code != 200 {
				t.Fatalf("detail: %d %s", detail.Code, detail.Body.String())
			}
			var projected map[string]json.RawMessage
			if err := json.Unmarshal(detail.Body.Bytes(), &projected); err != nil {
				t.Fatal(err)
			}
			// Restore only full records to compare identical response fields.
			full := map[string]json.RawMessage{}
			for key, value := range projected {
				full[key] = value
			}
			full["events"] = beforeBytes
			orders, err := st.ListTaskWorkOrders(ctx, task.ID)
			if err != nil || len(orders) != 7 {
				t.Fatalf("order fixture: %v, count=%d, want 7", err, len(orders))
			}
			if full["work_orders"], err = json.Marshal(orders); err != nil {
				t.Fatal(err)
			}
			fullBytes, err := json.Marshal(full)
			if err != nil {
				t.Fatal(err)
			}
			var fullView reviewItem
			if err := json.Unmarshal(fullBytes, &fullView); err != nil {
				t.Fatal(err)
			}
			for _, sample := range []struct {
				name  string
				value any
			}{{"full", fullView}, {"projected", taskDetailProjection{fullView}}} {
				start := time.Now()
				var size int
				for repeat := 0; repeat < 5; repeat++ {
					encoded, err := json.Marshal(sample.value)
					if err != nil {
						t.Fatal(err)
					}
					size = len(encoded)
				}
				t.Logf("seeded %s serialization: snapshot=%d bytes=%d mean=%s (same records, 5 samples)", sample.name, snapshotSize, size, time.Since(start)/5)
			}
			if snapshotSize == 500_000 {
				smallProjectionSize = detail.Body.Len()
			} else if delta := detail.Body.Len() - smallProjectionSize; delta < -64 || delta > 64 {
				t.Fatalf("doubling snapshot bodies changed initial response size by %d", delta)
			}
			// With equal fixture times, any difference at all is a real change.
			if delta := detail.Body.Len() - smallProjectionSize; delta != 0 {
				t.Fatalf("initial response size differs by %d bytes with equal fixture times", delta)
			}
			t.Logf("initial response: snapshot=%d bytes=%d small=%d delta=%d", snapshotSize, detail.Body.Len(), smallProjectionSize, detail.Body.Len()-smallProjectionSize)

			reduction := 1 - float64(detail.Body.Len())/float64(len(fullBytes))
			t.Logf("seeded snapshot=%d events=%d orders=%d full=%d projected=%d reduction=%.2f%% HTTP=%s", snapshotSize, len(beforeEvents), len(orders), len(fullBytes), detail.Body.Len(), 100*reduction, elapsed)
			if reduction < .85 {
				t.Fatalf("reduction %.2f%% below 85%%", 100*reduction)
			}
			if detail.Body.Len() > 200_000 {
				t.Fatalf("snapshot growth inflated projection: %d", detail.Body.Len())
			}
			if bytes.Contains(detail.Body.Bytes(), []byte(`"governance_snapshot":`)) || bytes.Contains(detail.Body.Bytes(), []byte(`"served_requirement_snapshot":`)) {
				t.Fatal("snapshot bodies leaked")
			}
			selectedBytes, err := json.Marshal(selected)
			if err != nil {
				t.Fatal(err)
			}
			orderCreatedBytes, err := json.Marshal(orderCreated)
			if err != nil {
				t.Fatal(err)
			}
			for _, audited := range []struct {
				selector, kind, key string
				want                []byte
			}{
				{"event/" + strconv.FormatInt(selected.ID, 10), "event", "event", selectedBytes},
				{"event/" + strconv.FormatInt(orderCreated.ID, 10), "event", "event", orderCreatedBytes},
				{"work-order/audit-order-6", "work-order", "work_order", orderBytes},
			} {
				rec := read("/v1/tasks/audit-task/audit/" + audited.selector + "?workspace_id=demo")
				if rec.Code != 200 {
					t.Fatalf("audit %s: %d", audited.selector, rec.Code)
				}
				if cache := rec.Header().Get("Cache-Control"); cache != "no-store" {
					t.Fatalf("audit header mismatch for %s: Cache-Control=%q", audited.selector, cache)
				}
				var audit map[string]json.RawMessage
				if err := json.Unmarshal(rec.Body.Bytes(), &audit); err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(audit[audited.key], audited.want) {
					t.Fatalf("incomplete %s audit", audited.selector)
				}
				if bytes.Contains(rec.Body.Bytes(), []byte("private-hash")) {
					t.Fatal("private credential leaked")
				}
				if len(audit) != 2 || string(audit["kind"]) != strconv.Quote(audited.kind) {
					t.Fatalf("audit %s has %d fields and kind %s", audited.selector, len(audit), audit["kind"])
				}
			}
			// A refusal proves nothing about scope unless the record exists there.
			if rec := read("/v1/tasks/other-task/audit/work-order/other-order?workspace_id=demo"); rec.Code != 200 {
				t.Fatalf("other order under its own task: %d %s", rec.Code, rec.Body.String())
			}
			if order, err := st.GetWorkOrder(store.WithWorkspace(ctx, "foreign"), "foreign-order"); err != nil || order.TaskID != "foreign-task" {
				t.Fatalf("foreign order under its own workspace: task=%q err=%v", order.TaskID, err)
			}
			missing := read("/v1/tasks/audit-task/audit/work-order/missing?workspace_id=demo")
			if missing.Code != 404 {
				t.Fatalf("missing order: %d %s", missing.Code, missing.Body.String())
			}
			for _, path := range []string{
				"/v1/tasks/audit-task/audit/work-order/other-order?workspace_id=demo",
				"/v1/tasks/audit-task/audit/work-order/foreign-order?workspace_id=demo",
				"/v1/tasks/other-task/audit/event/" + strconv.FormatInt(selected.ID, 10) + "?workspace_id=demo",
				"/v1/tasks/foreign-task/audit/work-order/foreign-order?workspace_id=demo",
				"/v1/tasks/foreign-task/audit/event/" + foreignEventID + "?workspace_id=demo",
				"/v1/tasks/audit-task/audit/event/" + foreignEventID + "?workspace_id=demo",
				"/v1/tasks/missing/audit/event/1?workspace_id=demo",
			} {
				rec := read(path)
				if rec.Code != 404 || rec.Body.String() != missing.Body.String() {
					t.Fatalf("nonuniform refusal %s: %d %s", path, rec.Code, rec.Body.String())
				}
			}
			if rec := read("/v1/tasks/foreign-task/audit/work-order/foreign-order?workspace_id=foreign"); rec.Code != 404 || !strings.Contains(rec.Body.String(), "workspace_not_found") {
				t.Fatalf("membership refusal: %d %s", rec.Code, rec.Body.String())
			}
			for _, selector := range []string{"event/nope", "event/-1", "event/01", "unknown/1"} {
				if rec := read("/v1/tasks/audit-task/audit/" + selector + "?workspace_id=demo"); rec.Code != 400 {
					t.Fatalf("invalid selector %s: %d", selector, rec.Code)
				}
			}
			unauthenticated := httptest.NewRecorder()
			srv.Handler().ServeHTTP(unauthenticated, httptest.NewRequest("GET", "/v1/tasks/audit-task/audit/work-order/audit-order-6?workspace_id=demo", nil))
			if unauthenticated.Code != http.StatusUnauthorized {
				t.Fatalf("unauthenticated read: %d", unauthenticated.Code)
			}
			for _, kind := range []core.CredentialKind{retiredAgentKind, core.CredentialKind("worker")} {
				readAs := func(kind core.CredentialKind) *httptest.ResponseRecorder {
					srv.Credentials = staticCredentialVerifier{"private-token": {ID: "execution", Kind: kind, OwnerUserID: "local-operator"}}
					rec := httptest.NewRecorder()
					req := httptest.NewRequest("GET", "/v1/tasks/audit-task/audit/work-order/audit-order-6?workspace_id=demo", nil)
					req.Header.Set("Authorization", "Bearer private-token")
					srv.Handler().ServeHTTP(rec, req)
					return rec
				}
				// The same token must work for a person first. Then only the kind
				// of credential can explain the refusal.
				if rec := readAs(core.CredentialUser); rec.Code != 200 {
					t.Fatalf("person refused before credential %s: %d %s", kind, rec.Code, rec.Body.String())
				}
				rec := readAs(kind)
				if rec.Code != 401 {
					t.Fatalf("credential %s admitted: %d", kind, rec.Code)
				}
			}
			afterEvents, err := st.ListEvents(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			afterBytes, err := json.Marshal(afterEvents)
			if err != nil {
				t.Fatal(err)
			}
			afterOrder, err := st.GetWorkOrder(ctx, "audit-order-6")
			if err != nil {
				t.Fatal(err)
			}
			afterOrderBytes, err := json.Marshal(afterOrder)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(beforeBytes, afterBytes) || !bytes.Equal(orderBytes, afterOrderBytes) {
				t.Fatal("dashboard reads changed stored/execution-facing audit evidence")
			}
			// JSON leaves out private fields, so compare the whole records too.
			if !reflect.DeepEqual(detachedEvents, afterEvents) || !reflect.DeepEqual(detachedOrder, afterOrder) {
				t.Fatal("dashboard reads changed a stored record or its private fields")
			}
		})
	}
}

// REQ-9/AC-9.5: activity exposes the review event's documentation judgment.
func TestTaskActivityDocumentationAssessment(t *testing.T) {
	assessment := &core.DocumentationAssessment{Applicable: true, Summary: "API docs verified", UpdatedPaths: []string{"docs/api.md"}, Unresolved: []string{}, Conflicts: []string{}}
	for _, tc := range []struct {
		name       string
		assessment *core.DocumentationAssessment
	}{
		{"present", assessment},
		{"no-config", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
			st := store.NewMemory()
			task := core.Task{ID: "documentation-activity-" + tc.name, Workspace: "demo", State: core.TaskRunning, NextStage: core.StageReview, CreatedAt: time.Now()}
			if err := st.CreateTask(ctx, task); err != nil {
				t.Fatal(err)
			}
			var jobs []core.Job
			var orders []core.WorkOrder
			for seat := 1; seat <= 2; seat++ {
				id := task.ID + fmt.Sprint(seat)
				jobs = append(jobs, core.Job{ID: id, TaskID: task.ID, Stage: core.StageReview, State: core.JobPending})
				orders = append(orders, core.WorkOrder{ID: id, JobID: id, TaskID: task.ID, Stage: core.StageReview, ReviewRound: 1, ReviewSeat: seat, QueueEnteredAt: time.Now().UTC(), QueueDeadline: time.Now().UTC().Add(time.Hour)})
			}
			if err := storetest.CreateReviewRound(ctx, st, task.ID, jobs, orders); err != nil {
				t.Fatal(err)
			}
			for i, order := range orders {
				if err := taskops.New(st).AcceptReviewDecision(ctx, core.ReviewDecision{TaskID: task.ID, JobID: order.JobID, ReviewWorkOrderID: order.ID, ReviewRound: 1, ReviewSeat: i + 1, Verdict: "approve", ReasonCode: "verified", Summary: "actual review decision", ReviewedCommitSHA: strings.Repeat("a", 40), MaxBounces: 3, DocumentationAssessment: tc.assessment}); err != nil {
					t.Fatal(err)
				}
			}
			server := NewServer(st)
			server.Workspace = "demo"
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, httptest.NewRequest(http.MethodGet, "/v1/tasks/"+task.ID+"/activity?workspace_id=demo", nil)))
			if response.Code != http.StatusOK {
				t.Fatalf("activity status=%d body=%s", response.Code, response.Body.String())
			}
			var activity struct {
				Events []core.Event `json:"events"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &activity); err != nil {
				t.Fatal(err)
			}
			completed := 0
			for _, event := range activity.Events {
				if event.Kind != "review.completed" {
					continue
				}
				completed++
				var payload map[string]json.RawMessage
				if err := json.Unmarshal(event.Payload, &payload); err != nil {
					t.Fatal(err)
				}
				value, exists := payload["documentation_assessment"]
				if tc.assessment == nil {
					if exists {
						t.Fatalf("no-config activity must omit assessment, including null: %s", event.Payload)
					}
					continue
				}
				var got core.DocumentationAssessment
				if !exists {
					t.Fatalf("activity lost assessment: %s", event.Payload)
				}
				if err := json.Unmarshal(value, &got); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(&got, tc.assessment) {
					t.Fatalf("activity assessment=%+v want=%+v", got, tc.assessment)
				}
			}
			if completed != 2 {
				t.Fatalf("activity review.completed events=%d", completed)
			}
		})
	}
}

// TestRetiredWorkerAndRunOrderRoutesAreNotMounted proves every retired worker,
// run-order, attempt-observability, worktree-handoff, and transcript-capture
// route answers what an unknown /v1/ path answers, with no store write
// (DEC-97(1); DEC-98; component-http-api, Route index).
func TestRetiredWorkerAndRunOrderRoutesAreNotMounted(t *testing.T) {
	st := store.NewMemory()
	server := NewServer(st)
	server.Workspace = "demo"
	server.BearerToken = "token"
	handler := server.Handler()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	before, err := st.ListEvents(ctx, "task")
	if err != nil {
		t.Fatal(err)
	}
	for _, route := range []struct{ method, path string }{
		{http.MethodPost, "/v1/worker/enroll"},
		{http.MethodPost, "/v1/worker/heartbeat"},
		{http.MethodGet, "/v1/worker/config"},
		{http.MethodGet, "/v1/worker/work-orders"},
		{http.MethodPost, "/v1/worker/work-orders/order/claim"},
		{http.MethodPost, "/v1/worker/work-orders/order/renew"},
		{http.MethodGet, "/v1/worker/work-orders/order/reconcile"},
		{http.MethodPost, "/v1/worker/work-orders/order/release"},
		{http.MethodPost, "/v1/worker/work-orders/order/attempt-checkpoint"},
		{http.MethodPost, "/v1/worker/work-orders/order/attempt-observability"},
		{http.MethodPost, "/v1/worker/work-orders/order/worktree-handoff"},
		{http.MethodPost, "/v1/worker/work-orders/order/verification-evidence"},
		{http.MethodPost, "/v1/worker/work-orders/order/submit-for-review"},
		{http.MethodGet, "/v1/worker/work-orders/order/pull-request-template"},
		{http.MethodPost, "/v1/worker/work-orders/order/context-refresh"},
		{http.MethodPost, "/v1/worker/work-orders/order/verification/prepare_verification"},
		{http.MethodGet, "/v1/worker/tasks/task/worktree-cleanup"},
		{http.MethodGet, "/v1/workers"},
		{http.MethodPost, "/v1/workers/pairings"},
		{http.MethodDelete, "/v1/workers/worker"},
		{http.MethodGet, "/v1/tasks/task/run-order"},
		{http.MethodPost, "/v1/tasks/task/run-orders/order/claim"},
		{http.MethodPost, "/v1/tasks/task/run-orders/order/agent-credential"},
		{http.MethodDelete, "/v1/tasks/task/run-orders/order/agent-credential"},
		{http.MethodPost, "/v1/tasks/task/run-orders/order/renew"},
		{http.MethodGet, "/v1/tasks/task/run-orders/order/reconcile"},
		{http.MethodPost, "/v1/tasks/task/run-orders/order/release"},
		{http.MethodPost, "/v1/tasks/task/run-orders/order/attempt-checkpoint"},
		{http.MethodPost, "/v1/tasks/task/run-orders/order/attempt-observability"},
		{http.MethodPost, "/v1/tasks/task/run-orders/order/worktree-handoff"},
		{http.MethodGet, "/v1/tasks/task/work-orders/order/transcript-captures/attempt"},
	} {
		request := httptest.NewRequest(route.method, route.path+"?workspace_id=demo", strings.NewReader(`{}`))
		request.Header.Set("Authorization", "Bearer token")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusNotFound && response.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s %s status=%d body=%s, want the unknown-path answer", route.method, route.path, response.Code, response.Body.String())
		}
		if strings.Contains(response.Body.String(), "<html") {
			t.Fatalf("%s %s served the dashboard", route.method, route.path)
		}
	}
	after, err := st.ListEvents(ctx, "task")
	if err != nil || len(after) != len(before) {
		t.Fatalf("retired routes wrote events: before=%d after=%d err=%v", len(before), len(after), err)
	}
}

// TestFormerWorkerCredentialIsUnauthenticated proves a bearer that matches no
// stored user or agent credential, as a former worker enrollment secret does,
// answers 401 on /mcp and on a user route (DEC-97(1); req-security-boundaries
// REQ-1).
func TestFormerWorkerCredentialIsUnauthenticated(t *testing.T) {
	server := NewServer(store.NewMemory())
	server.Workspace = "demo"
	server.Credentials = staticCredentialVerifier{"user-token": {ID: "pat_user", OwnerUserID: "user", Kind: core.CredentialUser, Scope: core.CredentialScopeUser}}
	handler := server.Handler()
	initialize := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	for _, request := range []*http.Request{
		httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(initialize)),
		httptest.NewRequest(http.MethodGet, "/v1/tasks?workspace_id=demo", nil),
		httptest.NewRequest(http.MethodGet, "/v1/tasks/task/worktree-cleanup?workspace_id=demo", nil),
	} {
		request.Header.Set("Authorization", "Bearer cv_wkr_former_worker_secret")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusUnauthorized || response.Header().Get("WWW-Authenticate") != "Bearer" {
			t.Fatalf("%s %s status=%d headers=%v, want 401 with a Bearer challenge", request.Method, request.URL.Path, response.Code, response.Header())
		}
	}
}

// Response compression matrix (task 261206-c8e22e; component-http-api v93
// invariant 37). Each row is one row of the approved plan's response table.
// Every exchange sends the same request twice, once without and once with
// Accept-Encoding: gzip, and inspects raw headers and wire bytes: the
// recorder never decompresses.

type codingPair struct{ identity, gzip *httptest.ResponseRecorder }

func exchangeCodings(serve func(acceptEncoding string) *httptest.ResponseRecorder) codingPair {
	return codingPair{identity: serve(""), gzip: serve("gzip")}
}

func varies(header http.Header) bool {
	for _, line := range header.Values("Vary") {
		for _, token := range strings.Split(line, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "Accept-Encoding") {
				return true
			}
		}
	}
	return false
}

// gunzipOnce decodes one gzip layer and fails when the decoded bytes are a
// second gzip stream.
func gunzipOnce(t *testing.T, body []byte) []byte {
	t.Helper()
	reader, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("gzip body: %v (% x)", err, body[:min(len(body), 16)])
	}
	decoded, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("gzip body: %v", err)
	}
	if bytes.HasPrefix(decoded, []byte{0x1f, 0x8b}) {
		t.Fatal("a second gzip layer")
	}
	return decoded
}

// requireSameHeaders compares every header except the coding headers.
func requireSameHeaders(t *testing.T, pair codingPair, skip ...string) {
	t.Helper()
	ignored := map[string]bool{"Content-Encoding": true, "Content-Length": true, "Vary": true, "Date": true}
	for _, key := range skip {
		ignored[http.CanonicalHeaderKey(key)] = true
	}
	for _, header := range []struct{ a, b http.Header }{{pair.identity.Result().Header, pair.gzip.Result().Header}, {pair.gzip.Result().Header, pair.identity.Result().Header}} {
		for key, values := range header.a {
			if !ignored[key] && !slices.Equal(values, header.b[key]) {
				t.Fatalf("header %s: %q against %q", key, values, header.b[key])
			}
		}
	}
}

// requireGzipJSON checks one eligible JSON answer: the same status and
// headers, the variation header on both codings, gzip with no length on the
// gzip answer, and the same bytes after one decode when sameBody is set.
func requireGzipJSON(t *testing.T, pair codingPair, status int, sameBody bool, skip ...string) []byte {
	t.Helper()
	if pair.identity.Code != status || pair.gzip.Code != status {
		t.Fatalf("status identity=%d gzip=%d, want %d; body=%s", pair.identity.Code, pair.gzip.Code, status, pair.identity.Body)
	}
	if got := pair.identity.Result().Header.Get("Content-Encoding"); got != "" {
		t.Fatalf("identity Content-Encoding = %q", got)
	}
	if got := pair.gzip.Result().Header.Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("gzip Content-Encoding = %q; body=%q", got, pair.gzip.Body)
	}
	if !varies(pair.identity.Result().Header) || !varies(pair.gzip.Result().Header) {
		t.Fatalf("Vary identity=%q gzip=%q", pair.identity.Result().Header.Values("Vary"), pair.gzip.Result().Header.Values("Vary"))
	}
	if got := pair.gzip.Result().Header.Get("Content-Length"); got != "" {
		t.Fatalf("gzip Content-Length = %q", got)
	}
	requireSameHeaders(t, pair, skip...)
	decoded := gunzipOnce(t, pair.gzip.Body.Bytes())
	if sameBody && !bytes.Equal(decoded, pair.identity.Body.Bytes()) {
		t.Fatalf("decoded body differs:\n%s\n%s", decoded, pair.identity.Body)
	}
	if !json.Valid(decoded) {
		t.Fatalf("decoded body is not JSON: %q", decoded)
	}
	return decoded
}

// requireIdentity checks a fixed identity answer: no coding, no added
// variation header, and the same status, headers, and (when sameBody is
// set) bytes as the identity request.
func requireIdentity(t *testing.T, pair codingPair, status int, sameBody bool, skip ...string) {
	t.Helper()
	if pair.identity.Code != status || pair.gzip.Code != status {
		t.Fatalf("status identity=%d gzip=%d, want %d; body=%s", pair.identity.Code, pair.gzip.Code, status, pair.gzip.Body)
	}
	if pair.identity.Result().Header.Get("Content-Encoding") != "" || pair.gzip.Result().Header.Get("Content-Encoding") != "" {
		t.Fatalf("Content-Encoding identity=%q gzip=%q", pair.identity.Result().Header.Get("Content-Encoding"), pair.gzip.Result().Header.Get("Content-Encoding"))
	}
	if !slices.Equal(pair.identity.Result().Header.Values("Vary"), pair.gzip.Result().Header.Values("Vary")) {
		t.Fatalf("Vary identity=%q gzip=%q", pair.identity.Result().Header.Values("Vary"), pair.gzip.Result().Header.Values("Vary"))
	}
	if bytes.HasPrefix(pair.gzip.Body.Bytes(), []byte{0x1f, 0x8b}) {
		t.Fatal("identity answer holds gzip bytes")
	}
	requireSameHeaders(t, pair, skip...)
	if pair.identity.Result().Header.Get("Content-Length") != pair.gzip.Result().Header.Get("Content-Length") && sameBody {
		t.Fatalf("Content-Length identity=%q gzip=%q", pair.identity.Result().Header.Get("Content-Length"), pair.gzip.Result().Header.Get("Content-Length"))
	}
	if sameBody && !bytes.Equal(pair.identity.Body.Bytes(), pair.gzip.Body.Bytes()) {
		t.Fatalf("body differs:\n%s\n%s", pair.identity.Body, pair.gzip.Body)
	}
}

// requireFreshSecretIdentity checks a fresh-secret answer: identity with no
// variation header on both codings, and the secret field in clear JSON.
func requireFreshSecretIdentity(t *testing.T, pair codingPair, status int, field string, skip ...string) {
	t.Helper()
	requireIdentity(t, pair, status, false, skip...)
	if varies(pair.gzip.Result().Header) {
		t.Fatalf("fresh-secret answer varies: %q", pair.gzip.Result().Header.Values("Vary"))
	}
	if field != "" && !strings.Contains(pair.gzip.Body.String(), `"`+field+`"`) {
		t.Fatalf("answer lacks %s: %s", field, pair.gzip.Body)
	}
}

func serveWith(handler http.Handler, method, target, body string, edit func(*http.Request)) func(string) *httptest.ResponseRecorder {
	return func(acceptEncoding string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, target, strings.NewReader(body))
		if acceptEncoding != "" {
			request.Header.Set("Accept-Encoding", acceptEncoding)
		}
		if edit != nil {
			edit(request)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
}

func bearer(token string) func(*http.Request) {
	return func(request *http.Request) {
		request.Header.Set("Authorization", "Bearer "+token)
		request.Header.Set("Content-Type", "application/json")
	}
}

// embeddedDashboardFile returns the first shipped file under prefix with
// suffix, so the matrix never hard-codes a build hash.
func embeddedDashboardFile(t *testing.T, prefix, suffix string) string {
	t.Helper()
	var found string
	_ = fs.WalkDir(dashboardAssets, "dashboard", func(name string, entry fs.DirEntry, err error) error {
		if err == nil && found == "" && !entry.IsDir() && strings.HasPrefix(name, "dashboard/"+prefix) && strings.HasSuffix(name, suffix) {
			found = strings.TrimPrefix(name, "dashboard")
		}
		return nil
	})
	if found == "" {
		t.Fatalf("no embedded %s*%s", prefix, suffix)
	}
	return found
}

// credentialSpy counts credential reads; the dashboard reads none.
type credentialSpy struct{ calls atomic.Int64 }

func (s *credentialSpy) VerifyCredential(context.Context, string) (core.AuthenticatedCredential, error) {
	s.calls.Add(1)
	return core.AuthenticatedCredential{}, core.ErrInvalidCredential
}

// acceptEncodingCases is the negotiation table. Each case lists the
// Accept-Encoding field lines and whether gzip is chosen.
var acceptEncodingCases = []struct {
	name   string
	fields []string
	gzip   bool
}{
	{"absent", nil, false},
	{"empty", []string{""}, false},
	{"plain gzip", []string{"gzip"}, true},
	{"case", []string{"GZip"}, true},
	{"browser list", []string{"gzip, deflate, br, zstd"}, true},
	{"weighted", []string{"gzip;q=0.5"}, true},
	{"weight spaces", []string{"gzip ; q=0.001"}, true},
	{"weight one", []string{"gzip;q=1.000"}, true},
	{"zero weight", []string{"gzip;q=0"}, false},
	{"zero with duplicate", []string{"gzip;q=0, gzip"}, false},
	{"zero with wildcard", []string{"*, gzip;q=0"}, false},
	{"invalid weight", []string{"gzip;q=abc"}, false},
	{"weight above one", []string{"gzip;q=1.5"}, false},
	{"four decimals", []string{"gzip;q=0.0001"}, false},
	{"unknown parameter", []string{"gzip;level=9"}, false},
	{"empty parameter", []string{"gzip;"}, false},
	{"substring x-gzip", []string{"x-gzip"}, false},
	{"substring gzipped", []string{"gzipped"}, false},
	{"unsupported only", []string{"br, deflate"}, false},
	{"identity only", []string{"identity"}, false},
	{"wildcard", []string{"*"}, true},
	{"wildcard zero", []string{"*;q=0"}, false},
	{"wildcard with explicit gzip zero", []string{"*;q=1, gzip;q=0"}, false},
	{"identity preferred", []string{"gzip;q=0.5, identity;q=0.8"}, false},
	{"identity tie", []string{"gzip;q=0.5, identity;q=0.5"}, true},
	{"identity zero", []string{"gzip, identity;q=0"}, true},
	{"nothing acceptable", []string{"identity;q=0, *;q=0"}, false},
	{"multi-field", []string{"br", "gzip;q=0.9"}, true},
	{"multi-field refusal", []string{"gzip", "gzip;q=0"}, false},
	{"duplicate positive", []string{"gzip;q=0.2, gzip;q=0.9, identity;q=0.5"}, true},
}

func negotiationRequest(method, target string, fields []string) *http.Request {
	request := httptest.NewRequest(method, target, nil)
	for _, field := range fields {
		request.Header.Add("Accept-Encoding", field)
	}
	return request
}

func TestHTTPResponseCompressionMatrix(t *testing.T) {
	jsFile := embeddedDashboardFile(t, "assets/", ".js")
	cssFile := embeddedDashboardFile(t, "assets/", ".css")
	svgFile := embeddedDashboardFile(t, "", ".svg")
	woffFile := embeddedDashboardFile(t, "assets/", ".woff2")
	fixtureFiles := fstest.MapFS{
		"dashboard/index.html":          {Data: []byte("<!doctype html><title>fixture</title>" + strings.Repeat("<p>shell</p>", 64))},
		"dashboard/manifest.json":       {Data: []byte(`{"name":"fixture","entries":[` + strings.Repeat(`"entry",`, 64) + `"end"]}`)},
		"dashboard/assets/picture.png":  {Data: bytes.Repeat([]byte{0x89, 'P', 'N', 'G'}, 64)},
		"dashboard/assets/picture.jpg":  {Data: bytes.Repeat([]byte{0xff, 0xd8, 0xff}, 64)},
		"dashboard/assets/notes.txt":    {Data: []byte(strings.Repeat("plain text ", 64))},
		"dashboard/assets/chunk-two.js": {Data: []byte(strings.Repeat("export const two = 2;\n", 64))},
	}
	rows := []struct {
		name string
		run  func(t *testing.T)
	}{
		{"embedded JS, CSS, HTML, SVG, JSON, including the SPA shell", func(t *testing.T) {
			spy := &credentialSpy{}
			server := NewServer(store.NewMemory())
			server.Credentials = spy
			handler := server.Handler()
			withCredentials := func(request *http.Request) {
				request.Header.Set("Authorization", "Bearer some-token")
				request.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: "some-session"})
			}
			for _, item := range []struct{ path, file, contentType, cache string }{
				{"/", "/index.html", "text/html; charset=utf-8", "no-cache"},
				{"/tasks/261206-c8e22e?view=map", "/index.html", "text/html; charset=utf-8", "no-cache"},
				{"/index.html", "/index.html", "text/html; charset=utf-8", "no-cache"},
				{svgFile, svgFile, "image/svg+xml", "no-cache"},
				{jsFile, jsFile, "text/javascript; charset=utf-8", "public, max-age=31536000, immutable"},
				{cssFile, cssFile, "text/css; charset=utf-8", "public, max-age=31536000, immutable"},
			} {
				identityBytes, err := fs.ReadFile(dashboardAssets, "dashboard"+item.file)
				if err != nil {
					t.Fatal(err)
				}
				pair := exchangeCodings(serveWith(handler, http.MethodGet, item.path, "", withCredentials))
				requireAsset(t, pair, identityBytes, item.contentType, item.cache)
			}
			if spy.calls.Load() != 0 {
				t.Fatalf("dashboard read %d credentials", spy.calls.Load())
			}
			fixture := newDashboardServer(fixtureFiles)
			pair := exchangeCodings(serveWith(http.HandlerFunc(fixture.serve), http.MethodGet, "/manifest.json", "", nil))
			requireAsset(t, pair, fixtureFiles["dashboard/manifest.json"].Data, "application/json", "no-cache")
			// Negotiation table on the shell.
			for _, tc := range acceptEncodingCases {
				response := httptest.NewRecorder()
				fixture.serve(response, negotiationRequest(http.MethodGet, "/", tc.fields))
				if got := response.Result().Header.Get("Content-Encoding") == "gzip"; got != tc.gzip || !varies(response.Result().Header) {
					t.Fatalf("%s: gzip=%v Vary=%q, want gzip=%v", tc.name, got, response.Result().Header.Values("Vary"), tc.gzip)
				}
			}
			// Concurrent misses coalesce into one encoding per file; a
			// failed encoding is not kept and serves identity.
			var encodes atomic.Int64
			release := make(chan struct{})
			counting := newDashboardServer(fixtureFiles)
			counting.encode = func(data []byte) ([]byte, error) {
				encodes.Add(1)
				<-release
				return gzipBytes(data)
			}
			bodies := make(chan []byte, 16)
			for range 16 {
				go func() {
					response := httptest.NewRecorder()
					request := httptest.NewRequest(http.MethodGet, "/assets/chunk-two.js", nil)
					request.Header.Set("Accept-Encoding", "gzip")
					counting.serve(response, request)
					bodies <- response.Body.Bytes()
				}()
			}
			// Hold the first encoding until the 15 other requests wait on
			// its in-flight entry, so a cache of finished results alone
			// fails. The wait is bounded, and the blocked workers are
			// released on failure too.
			var releaseOnce sync.Once
			releaseWorkers := func() { releaseOnce.Do(func() { close(release) }) }
			defer releaseWorkers()
			deadline := time.Now().Add(streamExchangeDeadline)
			for encodes.Load() != 1 || gzippedWaiters() != 15 {
				if time.Now().After(deadline) {
					releaseWorkers()
					t.Fatalf("encodes=%d waiters on the in-flight entry=%d, want 1 and 15", encodes.Load(), gzippedWaiters())
				}
				time.Sleep(time.Millisecond)
			}
			if len(bodies) != 0 {
				t.Fatal("a request finished before the in-flight encoding")
			}
			releaseWorkers()
			collected := make([][]byte, 0, 16)
			for range 16 {
				select {
				case body := <-bodies:
					collected = append(collected, body)
				case <-time.After(streamExchangeDeadline):
					t.Fatalf("%d of 16 concurrent answers arrived", len(collected))
				}
			}
			first := collected[0]
			for _, body := range collected[1:] {
				if !bytes.Equal(body, first) {
					t.Fatal("concurrent answers differ")
				}
			}
			if encodes.Load() != 1 || !bytes.Equal(gunzipOnce(t, first), fixtureFiles["dashboard/assets/chunk-two.js"].Data) {
				t.Fatalf("encodes=%d", encodes.Load())
			}
			failing := newDashboardServer(fixtureFiles)
			failures := 0
			failing.encode = func([]byte) ([]byte, error) { failures++; return nil, errors.New("encode failed") }
			for range 2 {
				pair := exchangeCodings(serveWith(http.HandlerFunc(failing.serve), http.MethodGet, "/assets/chunk-two.js", "", nil))
				requireIdentity(t, pair, http.StatusOK, true)
				if !varies(pair.gzip.Result().Header) || pair.gzip.Result().Header.Get("Cache-Control") != "public, max-age=31536000, immutable" {
					t.Fatalf("failed encoding headers = %v", pair.gzip.Result().Header)
				}
			}
			if failures != 2 {
				t.Fatalf("a failed encoding was kept: %d attempts", failures)
			}
		}},
		{"embedded WOFF2, PNG, JPG, and other types stay identity", func(t *testing.T) {
			handler := NewServer(store.NewMemory()).Handler()
			data, err := fs.ReadFile(dashboardAssets, "dashboard"+woffFile)
			if err != nil {
				t.Fatal(err)
			}
			pair := exchangeCodings(serveWith(handler, http.MethodGet, woffFile, "", nil))
			requireIdentity(t, pair, http.StatusOK, true)
			if varies(pair.gzip.Result().Header) || pair.gzip.Result().Header.Get("Content-Length") != strconv.Itoa(len(data)) || pair.gzip.Result().Header.Get("Content-Type") != "font/woff2" {
				t.Fatalf("woff2 headers = %v", pair.gzip.Result().Header)
			}
			fixture := http.HandlerFunc(newDashboardServer(fixtureFiles).serve)
			for _, name := range []string{"/assets/picture.png", "/assets/picture.jpg", "/assets/notes.txt"} {
				pair := exchangeCodings(serveWith(fixture, http.MethodGet, name, "", nil))
				requireIdentity(t, pair, http.StatusOK, true)
				if varies(pair.gzip.Result().Header) || pair.gzip.Result().Header.Get("Cache-Control") != "public, max-age=31536000, immutable" {
					t.Fatalf("%s headers = %v", name, pair.gzip.Result().Header)
				}
			}
		}},
		{"missing asset or unreadable shell", func(t *testing.T) {
			handler := NewServer(store.NewMemory()).Handler()
			requireIdentity(t, exchangeCodings(serveWith(handler, http.MethodGet, "/assets/missing-file.js", "", nil)), http.StatusNotFound, true)
			shellless := newDashboardServer(fstest.MapFS{"dashboard/assets/app.js": {Data: []byte("x")}})
			pair := exchangeCodings(serveWith(http.HandlerFunc(shellless.serve), http.MethodGet, "/tasks", "", nil))
			requireIdentity(t, pair, http.StatusInternalServerError, true)
			if varies(pair.gzip.Result().Header) {
				t.Fatal("an error answer varies")
			}
		}},
		{"asset with Range or Range plus If-Range", func(t *testing.T) {
			handler := NewServer(store.NewMemory()).Handler()
			data, err := fs.ReadFile(dashboardAssets, "dashboard"+jsFile)
			if err != nil {
				t.Fatal(err)
			}
			for _, headers := range []map[string]string{
				{"Range": "bytes=0-9"},
				{"Range": "bytes=0-9", "If-Range": `"anything"`},
				{"Range": "bytes=999999999-"},
			} {
				pair := exchangeCodings(serveWith(handler, http.MethodGet, jsFile, "", func(request *http.Request) {
					for key, value := range headers {
						request.Header.Set(key, value)
					}
				}))
				requireIdentity(t, pair, http.StatusOK, true)
				if !bytes.Equal(pair.gzip.Body.Bytes(), data) || pair.gzip.Result().Header.Get("Content-Length") != strconv.Itoa(len(data)) || !varies(pair.gzip.Result().Header) {
					t.Fatalf("%v: length=%q Vary=%q", headers, pair.gzip.Result().Header.Get("Content-Length"), pair.gzip.Result().Header.Values("Vary"))
				}
				for _, key := range []string{"Content-Range", "Accept-Ranges"} {
					if pair.gzip.Result().Header.Get(key) != "" {
						t.Fatalf("%s = %q", key, pair.gzip.Result().Header.Get(key))
					}
				}
			}
		}},
		{"writeJSON public version, signed webhook, feedback, and reply results", func(t *testing.T) {
			timed := timingServer(allMetrics).Handler()
			pair := exchangeCodings(serveWith(timed, http.MethodGet, "/v1/version", "", nil))
			requireGzipJSON(t, pair, http.StatusOK, true)
			if pair.gzip.Result().Header.Get("Server-Timing") == "" {
				t.Fatal("gzip answer lost the timing header")
			}
			for _, tc := range acceptEncodingCases {
				response := httptest.NewRecorder()
				timed.ServeHTTP(response, negotiationRequest(http.MethodGet, "/v1/version", tc.fields))
				if got := response.Result().Header.Get("Content-Encoding") == "gzip"; got != tc.gzip || !varies(response.Result().Header) {
					t.Fatalf("%s: gzip=%v Vary=%q, want gzip=%v", tc.name, got, response.Result().Header.Values("Vary"), tc.gzip)
				}
			}
			webhook, _, _ := newWebhookReceiverFixture(t)
			body := []byte(`{"action":"completed"}`)
			delivery := func(id string) func(string) *httptest.ResponseRecorder {
				return serveWith(webhook.Handler(), http.MethodPost, "/v1/github/webhook/demo", string(body), func(request *http.Request) {
					request.Header.Set("X-Hub-Signature-256", signWebhook(webhookTestSecret, body))
					request.Header.Set("X-GitHub-Delivery", id+request.Header.Get("Accept-Encoding"))
					request.Header.Set("X-GitHub-Event", "check_suite")
				})
			}
			requireGzipJSON(t, exchangeCodings(delivery("first")), http.StatusAccepted, true)
			requireGzipJSON(t, exchangeCodings(delivery("first")), http.StatusOK, true)
			feedback := newFeedbackHarness(t)
			signal := func(acceptEncoding string) *httptest.ResponseRecorder {
				feedback.advance(feedbackSignalWindow)
				request := httptest.NewRequest(http.MethodPost, environmentSignalPath, strings.NewReader(feedbackMinimalSignal))
				request.Header.Set("Authorization", "Bearer "+feedback.key.Value)
				request.Header.Set("X-Workspace-ID", "alpha")
				if acceptEncoding != "" {
					request.Header.Set("Accept-Encoding", acceptEncoding)
				}
				return feedback.serve(request)
			}
			requireGzipJSON(t, exchangeCodings(signal), http.StatusAccepted, false)
			reply := newReplyPublicHarness(t, 0, roomy)
			form := func(acceptEncoding string) *httptest.ResponseRecorder {
				return reply.post("/v1/reply/form", replyFormBody(reply.link.Value), "", func(request *http.Request) {
					if acceptEncoding != "" {
						request.Header.Set("Accept-Encoding", acceptEncoding)
					}
				})
			}
			requireGzipJSON(t, exchangeCodings(form), http.StatusOK, true)
			message := func(acceptEncoding string) *httptest.ResponseRecorder {
				return reply.post("/v1/reply/messages", replyMessageBody(reply.link.Value, store.ReplyMessageProblem, "it broke "+acceptEncoding), "198.51.100.7:1000", func(request *http.Request) {
					if acceptEncoding != "" {
						request.Header.Set("Accept-Encoding", acceptEncoding)
					}
				})
			}
			requireGzipJSON(t, exchangeCodings(message), http.StatusAccepted, true)
		}},
		{"writeJSON workspace and global user reads", func(t *testing.T) {
			h := newPushHarness(t, "compress-read")
			for _, target := range []string{
				"/v1/tasks/compress-read/activity?view=bounded&workspace_id=demo",
				"/v1/tasks/compress-read/activity?workspace_id=demo",
				"/v1/tasks/compress-read/jobs?workspace_id=demo",
				"/v1/requirements?workspace_id=demo",
				"/v1/system-designs?workspace_id=demo",
				"/v1/workspaces",
			} {
				requireGzipJSON(t, exchangeCodings(serveWith(h.handler, http.MethodGet, target, "", bearer(historyTokenA))), http.StatusOK, true)
			}
			// The flow read states its read instant, so its bodies compare
			// with as_of removed.
			pair := exchangeCodings(serveWith(h.handler, http.MethodGet, "/v1/tasks/compress-read/flow?workspace_id=demo", "", bearer(historyTokenA)))
			decoded := requireGzipJSON(t, pair, http.StatusOK, false)
			withoutReadInstant := func(body []byte) map[string]any {
				var value map[string]map[string]any
				if err := json.Unmarshal(body, &value); err != nil || value["flow"]["as_of"] == nil {
					t.Fatalf("flow body = %s (%v)", body, err)
				}
				delete(value["flow"], "as_of")
				return map[string]any{"flow": value["flow"]}
			}
			if !reflect.DeepEqual(withoutReadInstant(decoded), withoutReadInstant(pair.identity.Body.Bytes())) {
				t.Fatal("decoded flow differs")
			}
		}},
		{"writeJSON normal mutations and claim-bound delivery", func(t *testing.T) {
			h := newEnvironmentHarness(t)
			pair := exchangeCodings(func(acceptEncoding string) *httptest.ResponseRecorder {
				return serveWith(h.handler, http.MethodPost, "/v1/environments", `{"name":"Env `+acceptEncoding+`"}`, func(request *http.Request) {
					bearer(h.manager())(request)
					request.Header.Set("X-Workspace-ID", "alpha")
				})(acceptEncoding)
			})
			requireGzipJSON(t, pair, http.StatusCreated, false)
			// A saved stage-preference set: each coding saves on its own
			// fresh fixture at If-Match 0, so both answers are a 200.
			savePreferences := func(acceptEncoding string) *httptest.ResponseRecorder {
				header := map[string]string{"If-Match": "0"}
				if acceptEncoding != "" {
					header["Accept-Encoding"] = acceptEncoding
				}
				return newStagePreferenceHarness(t).call(stagePreferenceRequest{method: http.MethodPut, path: stagePreferencePath, token: stagePreferenceOwnerToken, header: header,
					body: `{"stages":{"plan":{"harness":"codex","model":"gpt-6.1-sol","effort":"medium"}}}`})
			}
			saved := exchangeCodings(savePreferences)
			decoded := requireGzipJSON(t, saved, http.StatusOK, false, "Server-Timing")
			if saved.gzip.Result().Header.Get("ETag") != `"1"` || !strings.Contains(string(decoded), `"version":1`) || !strings.Contains(string(decoded), `"model":"gpt-6.1-sol"`) {
				t.Fatalf("saved preferences = %v %s", saved.gzip.Result().Header, decoded)
			}
			// A claim-bound delivery route mounted outside the /v1 group.
			delivery := serveWith(h.handler, http.MethodPost, "/v1/work-orders/missing-order/context-refresh", `{"session_id":"s","workspace_id":"nowhere"}`, func(request *http.Request) {
				bearer(h.manager())(request)
				request.Header.Set("X-Workspace-ID", "nowhere")
			})
			refused := requireGzipJSON(t, exchangeCodings(delivery), http.StatusNotFound, true)
			if !strings.Contains(string(refused), `"workspace_not_found"`) {
				t.Fatalf("delivery refusal body = %s", refused)
			}
		}},
		{"writeJSON JSON refusals", func(t *testing.T) {
			h := newEnvironmentHarness(t)
			withWorkspace := func(request *http.Request) {
				bearer(h.manager())(request)
				request.Header.Set("X-Workspace-ID", "alpha")
			}
			requireGzipJSON(t, exchangeCodings(serveWith(h.handler, http.MethodGet, "/v1/workspaces/nowhere", "", bearer(h.manager()))), http.StatusNotFound, true)
			requireGzipJSON(t, exchangeCodings(serveWith(h.handler, http.MethodPost, "/v1/environments", `{}`, withWorkspace)), http.StatusBadRequest, true)
			requireGzipJSON(t, exchangeCodings(serveWith(h.handler, http.MethodPost, "/v1/environments/env-missing/keys", `{"label":"x"}`, withWorkspace)), http.StatusNotFound, true)
			// Root credential guards answer plain text, not JSON.
			pair := exchangeCodings(serveWith(h.handler, http.MethodGet, "/v1/environments", "", func(request *http.Request) {
				request.Header.Set("X-Workspace-ID", "alpha")
			}))
			requireIdentity(t, pair, pair.identity.Code, true)
		}},
		{"POST /v1/tokens", func(t *testing.T) {
			server := newPersonalTokenServer(&personalTokenFixture{tokens: map[string][]core.PersonalAccessToken{}})
			requireFreshSecretIdentity(t, exchangeCodings(serveWith(server.Handler(), http.MethodPost, "/v1/tokens", `{"label":"laptop"}`, bearer("owner-token"))), http.StatusCreated, "value")
			requireGzipJSON(t, exchangeCodings(serveWith(server.Handler(), http.MethodPost, "/v1/tokens", `{"label":""}`, bearer("owner-token"))), http.StatusUnprocessableEntity, true)
		}},
		{"POST /v1/environments/{id}/keys", func(t *testing.T) {
			h := newEnvironmentHarness(t)
			environment := h.create(`{"name":"Production"}`)
			withWorkspace := func(request *http.Request) {
				bearer(h.manager())(request)
				request.Header.Set("X-Workspace-ID", "alpha")
			}
			pair := exchangeCodings(serveWith(h.handler, http.MethodPost, "/v1/environments/"+environment.ID+"/keys", `{"label":"deploy"}`, withWorkspace))
			requireFreshSecretIdentity(t, pair, http.StatusCreated, "value")
			if pair.gzip.Result().Header.Get("Cache-Control") != "no-store" {
				t.Fatalf("Cache-Control = %q", pair.gzip.Result().Header.Get("Cache-Control"))
			}
			requireGzipJSON(t, exchangeCodings(serveWith(h.handler, http.MethodPost, "/v1/environments/"+environment.ID+"/keys", `{}`, withWorkspace)), http.StatusBadRequest, true)
		}},
		{"POST /v1/workspaces/{workspace_id}/github-app/webhook-secret", func(t *testing.T) {
			h := newGitHubAppCompressionHarness(t)
			target := "/v1/workspaces/alpha/github-app/webhook-secret"
			requireGzipJSON(t, exchangeCodings(serveWith(h.handler, http.MethodPost, target, "", bearer(h.manager()))), http.StatusNotFound, true)
			h.connect(t)
			requireFreshSecretIdentity(t, exchangeCodings(serveWith(h.handler, http.MethodPost, target, "", bearer(h.manager()))), http.StatusOK, "secret")
		}},
		{"POST /v1/workspaces/{workspace_id}/members", func(t *testing.T) {
			h := newEnvironmentHarness(t)
			pair := exchangeCodings(func(acceptEncoding string) *httptest.ResponseRecorder {
				return serveWith(h.handler, http.MethodPost, "/v1/workspaces/alpha/members", `{"email":"invitee-`+strconv.Itoa(len(acceptEncoding))+`@example.test","role":"viewer"}`, bearer(h.manager()))(acceptEncoding)
			})
			requireFreshSecretIdentity(t, pair, http.StatusCreated, "sign_in_url")
			requireGzipJSON(t, exchangeCodings(serveWith(h.handler, http.MethodPost, "/v1/workspaces/alpha/members", `{"email":"viewer@example.test","role":"viewer"}`, bearer(h.manager()))), http.StatusCreated, true)
			requireGzipJSON(t, exchangeCodings(serveWith(h.handler, http.MethodPost, "/v1/workspaces/alpha/members", `{"unknown":true}`, bearer(h.manager()))), http.StatusUnprocessableEntity, true)
		}},
		{"POST /v1/workspaces/{workspace_id}/invitations/{email}/resend", func(t *testing.T) {
			h := newEnvironmentHarness(t)
			invite := serveWith(h.handler, http.MethodPost, "/v1/workspaces/alpha/members", `{"email":"pending@example.test","role":"viewer"}`, bearer(h.manager()))("")
			if invite.Code != http.StatusCreated {
				t.Fatalf("invite status=%d body=%s", invite.Code, invite.Body)
			}
			requireFreshSecretIdentity(t, exchangeCodings(serveWith(h.handler, http.MethodPost, "/v1/workspaces/alpha/invitations/pending%40example.test/resend", "", bearer(h.manager()))), http.StatusOK, "sign_in_url")
			requireGzipJSON(t, exchangeCodings(serveWith(h.handler, http.MethodPost, "/v1/workspaces/alpha/invitations/nobody%40example.test/resend", "", bearer(h.manager()))), http.StatusNotFound, true)
		}},
		{"POST /v1/workspaces/{workspace_id}/members/{user_id}/recovery-link", func(t *testing.T) {
			h := newEnvironmentHarness(t)
			route := "POST /v1/workspaces/{workspace_id}/members/{user_id}/recovery-link"
			if rule, ok := apiCodingRules[route]; !ok || rule.freshSecret == nil {
				t.Fatalf("no coding rule covers the link that %s answers", route)
			}
			member, err := h.st.ProvisionIdentityUser(store.WithActor(t.Context(), store.SystemActor()), "viewer@example.test", "Viewer")
			if err != nil {
				t.Fatal(err)
			}
			send := func(userID string) codingPair {
				return exchangeCodings(serveWith(h.handler, http.MethodPost, "/v1/workspaces/alpha/members/"+userID+"/recovery-link", "", bearer(h.manager())))
			}
			requireFreshSecretIdentity(t, send(member.ID), http.StatusOK, "sign_in_url")
			requireGzipJSON(t, send("usr_nobody"), http.StatusNotFound, true)
		}},
		{"POST /v1/sign-in/redeem", func(t *testing.T) {
			h := newEnvironmentHarness(t)
			redeem := func(acceptEncoding string) *httptest.ResponseRecorder {
				link, err := h.st.IssueSignInLink(store.WithActor(t.Context(), store.SystemActor()), "viewer@example.test")
				if err != nil {
					t.Fatal(err)
				}
				return serveWith(h.handler, http.MethodPost, "/v1/sign-in/redeem", `{"token":`+quoteJSON(link.Value)+`}`, nil)(acceptEncoding)
			}
			pair := exchangeCodings(redeem)
			requireFreshSecretIdentity(t, pair, http.StatusOK, "user", "Set-Cookie")
			if !strings.HasPrefix(pair.gzip.Result().Header.Get("Set-Cookie"), dashboardSessionCookie+"=") {
				t.Fatalf("Set-Cookie = %q", pair.gzip.Result().Header.Get("Set-Cookie"))
			}
			requireGzipJSON(t, exchangeCodings(serveWith(h.handler, http.MethodPost, "/v1/sign-in/redeem", `{"token":""}`, nil)), http.StatusUnprocessableEntity, true)
		}},
		{"POST /v1/sign-in/password", func(t *testing.T) {
			h := newEnvironmentHarness(t)
			system := store.WithActor(t.Context(), store.SystemActor())
			link, err := h.st.IssueSignInLink(system, "viewer@example.test")
			if err != nil {
				t.Fatal(err)
			}
			session, user, err := h.st.RedeemSignInLink(system, link.Value)
			if err != nil {
				t.Fatal(err)
			}
			if err := h.st.SetOwnPassword(system, user.ID, session.ID, "", "a long fixture password"); err != nil {
				t.Fatal(err)
			}
			proof := func(request *http.Request) {
				request.Header.Set("Content-Type", "application/json")
				request.Header.Set("X-Conveyor-CSRF", "1")
				request.Header.Set("Origin", oauthTestIssuer)
			}
			pair := exchangeCodings(serveWith(h.handler, http.MethodPost, "/v1/sign-in/password", `{"email":"viewer@example.test","password":"a long fixture password"}`, proof))
			requireFreshSecretIdentity(t, pair, http.StatusOK, "user", "Set-Cookie")
			requireGzipJSON(t, exchangeCodings(serveWith(h.handler, http.MethodPost, "/v1/sign-in/password", `{"email":"viewer@example.test"}`, proof)), http.StatusUnprocessableEntity, true)
		}},
		{"POST /v1/workspaces/{workspace_id}/github-app/manifest", func(t *testing.T) {
			h := newGitHubAppCompressionHarness(t)
			target := "/v1/workspaces/alpha/github-app/manifest"
			pair := exchangeCodings(serveWith(h.handler, http.MethodPost, target, "", h.sessionProof))
			requireFreshSecretIdentity(t, pair, http.StatusOK, "state", "Set-Cookie")
			requireGzipJSON(t, exchangeCodings(serveWith(h.handler, http.MethodPost, target, "", bearer(h.manager()))), http.StatusUnauthorized, true)
		}},
		{"GET /v1/workspaces/{workspace_id}/github-app", func(t *testing.T) {
			h := newGitHubAppCompressionHarness(t)
			h.connect(t)
			target := "/v1/workspaces/alpha/github-app"
			requireGzipJSON(t, exchangeCodings(serveWith(h.handler, http.MethodGet, target, "", bearer(h.manager()))), http.StatusOK, true)
			pair := exchangeCodings(serveWith(h.handler, http.MethodGet, target, "", h.sessionProof))
			requireFreshSecretIdentity(t, pair, http.StatusOK, "installation_url", "Set-Cookie")
		}},
		{"POST /v1/crates/{id}/reply-link", func(t *testing.T) {
			h := newEnvironmentHarness(t)
			crate := replyLinkCrateOf(t, h)
			withWorkspace := func(request *http.Request) {
				bearer(h.manager())(request)
				request.Header.Set("X-Workspace-ID", "alpha")
			}
			pair := exchangeCodings(serveWith(h.handler, http.MethodPost, "/v1/crates/"+crate.ID+"/reply-link", "", withWorkspace))
			requireFreshSecretIdentity(t, pair, http.StatusCreated, "value")
			if pair.gzip.Result().Header.Get("Cache-Control") != "no-store" {
				t.Fatalf("Cache-Control = %q", pair.gzip.Result().Header.Get("Cache-Control"))
			}
			requireGzipJSON(t, exchangeCodings(serveWith(h.handler, http.MethodPost, "/v1/crates/crate-missing/reply-link", "", withWorkspace)), http.StatusNotFound, true)
		}},
		{"POST /v1/oauth/authorize", func(t *testing.T) {
			h := newOAuthHarness(t)
			clientID := h.register(oauthTestRedirect)
			decision := func(choice string) func(string) *httptest.ResponseRecorder {
				return func(acceptEncoding string) *httptest.ResponseRecorder {
					return h.do(oauthRequest{method: http.MethodPost, path: "/v1/oauth/authorize", body: oauthDecisionBody(choice, clientID, oauthTestRedirect, "s"), contentType: "application/json", session: h.memberSession, proof: true, header: map[string]string{"Accept-Encoding": acceptEncoding}})
				}
			}
			pair := exchangeCodings(decision("approve"))
			requireFreshSecretIdentity(t, pair, http.StatusOK, "redirect_to")
			if !strings.Contains(pair.gzip.Body.String(), "code=") || pair.gzip.Result().Header.Get("Cache-Control") != "no-store" || pair.gzip.Result().Header.Get("Referrer-Policy") != "no-referrer" {
				t.Fatalf("approve answer = %v %s", pair.gzip.Result().Header, pair.gzip.Body)
			}
			denied := requireGzipJSON(t, exchangeCodings(decision("deny")), http.StatusOK, true)
			if !strings.Contains(string(denied), "access_denied") {
				t.Fatalf("deny answer = %s", denied)
			}
			requireGzipJSON(t, exchangeCodings(func(acceptEncoding string) *httptest.ResponseRecorder {
				return h.do(oauthRequest{method: http.MethodPost, path: "/v1/oauth/authorize", body: `{}`, contentType: "application/json", session: h.memberSession, proof: true, header: map[string]string{"Accept-Encoding": acceptEncoding}})
			}), http.StatusBadRequest, true)
		}},
		{"GET /v1/oauth/authorize, GET /v1/oauth/grants, DELETE /v1/oauth/grants/{grant_id}", func(t *testing.T) {
			h := newOAuthHarness(t)
			clientID := h.register(oauthTestRedirect)
			read := func(path string) func(string) *httptest.ResponseRecorder {
				return func(acceptEncoding string) *httptest.ResponseRecorder {
					return h.do(oauthRequest{method: http.MethodGet, path: path, session: h.memberSession, header: map[string]string{"Accept-Encoding": acceptEncoding}})
				}
			}
			requireGzipJSON(t, exchangeCodings(read("/v1/oauth/authorize?"+oauthAuthorizeQuery(clientID, oauthTestRedirect, "s"))), http.StatusOK, true)
			h.grant()
			h.grant()
			grants := requireGzipJSON(t, exchangeCodings(read("/v1/oauth/grants")), http.StatusOK, true)
			var listed []struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(grants, &listed); err != nil || len(listed) < 2 {
				t.Fatalf("grants = %s (%v)", grants, err)
			}
			revoke := func(id string) *httptest.ResponseRecorder {
				return h.do(oauthRequest{method: http.MethodDelete, path: "/v1/oauth/grants/" + id, session: h.memberSession, proof: true, header: map[string]string{"Accept-Encoding": map[bool]string{true: "gzip"}[id == listed[1].ID]}})
			}
			requireGzipJSON(t, codingPair{identity: revoke(listed[0].ID), gzip: revoke(listed[1].ID)}, http.StatusOK, false)
		}},
		{"POST /oauth/token", func(t *testing.T) {
			h := newOAuthHarness(t)
			clientID := h.register(oauthTestRedirect)
			pair := exchangeCodings(func(acceptEncoding string) *httptest.ResponseRecorder {
				target := h.approve(h.memberSession, clientID, oauthTestRedirect, "s")
				return h.do(oauthRequest{method: http.MethodPost, path: "/oauth/token", body: codeExchangeForm(target.Query().Get("code"), clientID, oauthTestRedirect).Encode(), contentType: "application/x-www-form-urlencoded", header: map[string]string{"Accept-Encoding": acceptEncoding}})
			})
			requireFreshSecretIdentity(t, pair, http.StatusOK, "access_token")
		}},
		{"OAuth discovery, registration, and revocation outside /v1", func(t *testing.T) {
			h := newOAuthHarness(t)
			call := func(c oauthRequest) func(string) *httptest.ResponseRecorder {
				return func(acceptEncoding string) *httptest.ResponseRecorder {
					c.header = map[string]string{"Accept-Encoding": acceptEncoding}
					return h.do(c)
				}
			}
			requireIdentity(t, exchangeCodings(call(oauthRequest{method: http.MethodGet, path: "/.well-known/oauth-authorization-server"})), http.StatusOK, true)
			requireIdentity(t, exchangeCodings(call(oauthRequest{method: http.MethodGet, path: "/.well-known/oauth-protected-resource"})), http.StatusOK, true)
			requireIdentity(t, exchangeCodings(call(oauthRequest{method: http.MethodGet, path: "/.well-known/not-a-document"})), http.StatusNotFound, true)
			registration := `{"client_name":"Agent","redirect_uris":["` + oauthTestRedirect + `"],"token_endpoint_auth_method":"none"}`
			requireIdentity(t, exchangeCodings(call(oauthRequest{method: http.MethodPost, path: "/oauth/register", body: registration, contentType: "application/json", remote: "192.0.2.200:1000"})), http.StatusCreated, false)
			requireIdentity(t, exchangeCodings(call(oauthRequest{method: http.MethodPost, path: "/oauth/register", body: `{`, contentType: "application/json", remote: "192.0.2.201:1000"})), http.StatusBadRequest, true)
			// Each coding revokes its own grant's refresh token with the
			// client that holds it, and a later refresh proves the revoke.
			type issued struct {
				clientID string
				pair     oauthTokenResponse
			}
			grants := map[string]issued{}
			revoked := exchangeCodings(func(acceptEncoding string) *httptest.ResponseRecorder {
				clientID, pair := h.grant()
				grants[acceptEncoding] = issued{clientID, pair}
				return call(oauthRequest{method: http.MethodPost, path: "/oauth/revoke", body: url.Values{"token": {pair.RefreshToken}, "client_id": {clientID}}.Encode(), contentType: "application/x-www-form-urlencoded"})(acceptEncoding)
			})
			requireIdentity(t, revoked, http.StatusOK, true)
			if revoked.gzip.Body.Len() != 0 {
				t.Fatalf("revocation body = %q", revoked.gzip.Body)
			}
			for coding, grant := range grants {
				refreshed := h.token(refreshForm(grant.pair.RefreshToken, grant.clientID))
				if refreshed.Code != http.StatusBadRequest || !strings.Contains(refreshed.Body.String(), "invalid_grant") {
					t.Fatalf("refresh after the %q revocation: %d %s", coding, refreshed.Code, refreshed.Body)
				}
			}
		}},
		{"/mcp direct JSON-RPC encode: result, protocol error, tool error", func(t *testing.T) {
			server := NewServer(store.NewMemory())
			server.BearerToken, server.Workspace = "operator-token", "demo"
			handler := server.Handler()
			for _, body := range []string{
				`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
				`{"jsonrpc":"2.0","id":2,"method":"no/such-method"}`,
				`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"get_task","arguments":{"task_id":"missing"}}}`,
			} {
				requireIdentity(t, exchangeCodings(serveWith(handler, http.MethodPost, "/mcp", body, bearer("operator-token"))), http.StatusOK, true)
			}
			initialized := exchangeCodings(serveWith(handler, http.MethodPost, "/mcp", `{"jsonrpc":"2.0","method":"notifications/initialized"}`, bearer("operator-token")))
			requireIdentity(t, initialized, http.StatusAccepted, true)
			if initialized.gzip.Body.Len() != 0 {
				t.Fatalf("initialized body = %q", initialized.gzip.Body)
			}
			requireIdentity(t, exchangeCodings(serveWith(handler, http.MethodGet, "/mcp", "", bearer("operator-token"))), http.StatusMethodNotAllowed, true)
		}},
		{"writeJSONWithETag, writeConditionalJSON, activity conditional full and delta", func(t *testing.T) {
			h := newPushHarness(t, "compress-activity")
			for _, target := range []string{"/v1/activity?workspace_id=demo", "/v1/reviews?workspace_id=demo", "/v1/attention/tasks?workspace_id=demo"} {
				pair := exchangeCodings(serveWith(h.handler, http.MethodGet, target, "", bearer(historyTokenA)))
				requireLegacyGzip(t, pair)
			}
			full := serveWith(h.handler, http.MethodGet, "/v1/activity?workspace_id=demo", "", bearer(historyTokenA))("gzip")
			tag, cursor := full.Result().Header.Get("ETag"), full.Result().Header.Get("X-Conveyor-Cursor")
			if tag == "" || cursor == "" {
				t.Fatalf("full read tag=%q cursor=%q", tag, cursor)
			}
			notModified := exchangeCodings(serveWith(h.handler, http.MethodGet, "/v1/activity?workspace_id=demo", "", func(request *http.Request) {
				bearer(historyTokenA)(request)
				request.Header.Set("If-None-Match", tag)
			}))
			requireIdentity(t, notModified, http.StatusNotModified, true)
			if notModified.gzip.Body.Len() != 0 || !varies(notModified.gzip.Result().Header) || notModified.gzip.Result().Header.Get("ETag") != tag {
				t.Fatalf("304 headers = %v body=%q", notModified.gzip.Result().Header, notModified.gzip.Body)
			}
			delta := exchangeCodings(serveWith(h.handler, http.MethodGet, "/v1/activity?workspace_id=demo&since="+url.QueryEscape(cursor), "", bearer(historyTokenA)))
			requireLegacyGzip(t, delta)
		}},
		{"other conditional JSON writers: board, event pages, statements, memoized reads, history", func(t *testing.T) {
			h := newPushHarness(t, "compress-conditional")
			// Each route states its answer, so a shared refusal cannot pass
			// as the route's read; tagged routes also replay their tag.
			for _, tc := range []struct {
				target string
				status int
				tagged bool
			}{
				{"/v1/board?workspace_id=demo", http.StatusOK, true},
				{"/v1/tasks/compress-conditional/events?workspace_id=demo", http.StatusOK, false},
				{"/v1/tasks/compress-conditional/events?workspace_id=demo&limit=2&offset=1", http.StatusOK, false},
				{"/v1/tasks/compress-conditional/next-action?workspace_id=demo", http.StatusOK, true},
				{"/v1/tasks/compress-conditional/observation?workspace_id=demo", http.StatusOK, true},
				{"/v1/tasks?workspace_id=demo", http.StatusOK, true},
				{"/v1/next-actions?workspace_id=demo", http.StatusOK, true},
				{"/v1/tasks/compress-conditional/history?workspace_id=demo", http.StatusOK, false},
				{"/v1/tasks/compress-conditional/events?workspace_id=demo&limit=0", http.StatusBadRequest, false},
			} {
				pair := exchangeCodings(serveWith(h.handler, http.MethodGet, tc.target, "", bearer(historyTokenA)))
				requireIdentity(t, pair, tc.status, true)
				committed := pair.gzip.Result().Header
				if varies(committed) {
					t.Fatalf("%s: Vary = %q", tc.target, committed.Values("Vary"))
				}
				if want := "application/json"; tc.status == http.StatusOK && committed.Get("Content-Type") != want {
					t.Fatalf("%s: Content-Type = %q", tc.target, committed.Get("Content-Type"))
				}
				tag := committed.Get("ETag")
				if (tag != "") != tc.tagged {
					t.Fatalf("%s: ETag = %q, tagged = %v", tc.target, tag, tc.tagged)
				}
				if tc.tagged {
					notModified := exchangeCodings(serveWith(h.handler, http.MethodGet, tc.target, "", func(request *http.Request) {
						bearer(historyTokenA)(request)
						request.Header.Set("If-None-Match", tag)
					}))
					requireIdentity(t, notModified, http.StatusNotModified, true)
				}
			}
		}},
		{"http.Error, router 404 and 405, recovery 500, and unknown /v1/ GET", func(t *testing.T) {
			h := newPushHarness(t, "compress-plain")
			for _, tc := range []struct {
				method, target string
				status         int
			}{
				{http.MethodGet, "/v1/tasks/compress-plain/activity?view=full&workspace_id=demo", http.StatusBadRequest},
				{http.MethodGet, "/v1/no-such-route", http.StatusNotFound},
				{http.MethodGet, "/v1/", http.StatusNotFound},
				{http.MethodDelete, "/v1/version", http.StatusMethodNotAllowed},
			} {
				pair := exchangeCodings(serveWith(h.handler, tc.method, tc.target, "", bearer(historyTokenA)))
				requireIdentity(t, pair, tc.status, true)
				if strings.Contains(pair.gzip.Result().Header.Get("Content-Type"), "html") || varies(pair.gzip.Result().Header) {
					t.Fatalf("%s %s headers = %v", tc.method, tc.target, pair.gzip.Result().Header)
				}
			}
			router := chi.NewRouter()
			router.Use(middleware.Recoverer)
			router.Route("/v1", func(r chi.Router) {
				r.Use(compressAPIJSON)
				r.Get("/panic", func(http.ResponseWriter, *http.Request) { panic("fixture") })
			})
			requireIdentity(t, exchangeCodings(serveWith(router, http.MethodGet, "/v1/panic", "", nil)), http.StatusInternalServerError, true)
		}},
		{"workspace change stream", func(t *testing.T) {
			h := newPushHarness(t, "compress-stream")
			requireIdentityStream(t, h.handler, "/v1/workspaces/demo/changes")
		}},
		{"task event stream", func(t *testing.T) {
			h := newPushHarness(t, "compress-events")
			requireIdentityStream(t, h.handler, "/v1/tasks/compress-events/events/stream"+streamQuery(true))
		}},
		{"planning message and chat aliases", func(t *testing.T) {
			// A real connection, with the planning agent held, keeps the
			// handler open until the client has read the first frame. Each
			// exchange has a deadline that starts before the request, so a
			// stopped flush fails in seconds, and each exchange cancels,
			// closes its body, and frees the agent before the server stops,
			// also after a failed assertion.
			st := store.NewMemory()
			server := NewServer(st)
			server.Workspace, server.BearerToken = "demo", "token"
			agent := heldPlanningAgent{held: make(chan chan struct{})}
			server.Planning = &planning.Service{Store: st, Agent: agent, Model: "planner", Prompt: planningHTTPPrompt}
			live := httptest.NewServer(server.Handler())
			defer live.Close()
			client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
			exchange := func(t *testing.T, alias, acceptEncoding string) {
				created := serveWith(live.Config.Handler, http.MethodPost, "/v1/planning-sessions", `{"title":"Plan"}`, bearer("token"))("")
				var session struct {
					ID string `json:"id"`
				}
				if err := json.Unmarshal(created.Body.Bytes(), &session); err != nil || session.ID == "" {
					t.Fatalf("session = %s", created.Body)
				}
				ctx, cancel := context.WithTimeout(t.Context(), streamExchangeDeadline)
				defer cancel()
				request, err := http.NewRequestWithContext(ctx, http.MethodPost, live.URL+"/v1/planning-sessions/"+session.ID+"/"+alias, strings.NewReader(`{"message":{"role":"user","parts":[{"type":"text","text":"Plan retries."}]}}`))
				if err != nil {
					t.Fatal(err)
				}
				request.Header.Set("Authorization", "Bearer token")
				request.Header.Set("Content-Type", "application/json")
				if acceptEncoding != "" {
					request.Header.Set("Accept-Encoding", acceptEncoding)
				}
				response, err := client.Do(request)
				if err != nil {
					t.Fatalf("%s %q: no answer before the deadline: %v", alias, acceptEncoding, err)
				}
				defer response.Body.Close()
				var release chan struct{}
				defer func() {
					if release != nil {
						close(release)
					}
				}()
				stream := bufio.NewReader(response.Body)
				first, err := stream.ReadString('\n')
				if err != nil || !strings.HasPrefix(first, `data: {"messageId":`) && !strings.HasPrefix(first, `data: {"type":"start"`) {
					t.Fatalf("%s %q: first frame %q (%v)", alias, acceptEncoding, first, err)
				}
				// The agent has not returned, so the handler is still open
				// while the client holds the first frame.
				select {
				case release = <-agent.held:
				case <-ctx.Done():
					t.Fatalf("%s %q: the planning turn never reached the agent: %v", alias, acceptEncoding, ctx.Err())
				}
				header := response.Header
				if response.StatusCode != http.StatusOK || header.Get("Content-Encoding") != "" || varies(header) ||
					header.Get("Content-Type") != "text/event-stream" || header.Get("Cache-Control") != "no-cache" ||
					header.Get("X-Accel-Buffering") != "no" || header.Get("X-Vercel-AI-UI-Message-Stream") != "v1" {
					t.Fatalf("%s %q: status=%d headers=%v", alias, acceptEncoding, response.StatusCode, header)
				}
				close(release)
				release = nil
				rest, err := io.ReadAll(stream)
				if err != nil || !strings.HasSuffix(string(rest), "data: [DONE]\n\n") || bytes.HasPrefix(rest, []byte{0x1f, 0x8b}) {
					t.Fatalf("%s %q: rest of stream %q (%v)", alias, acceptEncoding, rest, err)
				}
			}
			for _, alias := range []string{"messages", "chat"} {
				for _, acceptEncoding := range []string{"", "gzip"} {
					exchange(t, alias, acceptEncoding)
				}
			}
		}},
		{"artifact and verification file downloads", func(t *testing.T) {
			server := NewServer(store.NewMemory())
			server.Workspace, server.BearerToken = "demo", "token"
			handler := server.Handler()
			content := []byte(`{"report":"` + strings.Repeat("evidence ", 64) + `"}`)
			var form bytes.Buffer
			writer := multipart.NewWriter(&form)
			header := make(textproto.MIMEHeader)
			header.Set("Content-Disposition", `form-data; name="file"; filename="report.json"`)
			header.Set("Content-Type", "application/json")
			part, err := writer.CreatePart(header)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = part.Write(content)
			_ = writer.Close()
			upload := httptest.NewRequest(http.MethodPost, "/v1/artifacts", &form)
			upload.Header.Set("Authorization", "Bearer token")
			upload.Header.Set("Content-Type", writer.FormDataContentType())
			uploaded := httptest.NewRecorder()
			handler.ServeHTTP(uploaded, upload)
			var artifact core.Artifact
			if uploaded.Code != http.StatusCreated || json.Unmarshal(uploaded.Body.Bytes(), &artifact) != nil {
				t.Fatalf("upload status=%d body=%s", uploaded.Code, uploaded.Body)
			}
			pair := exchangeCodings(serveWith(handler, http.MethodGet, "/v1/artifacts/"+artifact.ID, "", bearer("token")))
			requireIdentity(t, pair, http.StatusOK, true)
			if !bytes.Equal(pair.gzip.Body.Bytes(), content) || varies(pair.gzip.Result().Header) {
				t.Fatalf("download headers = %v body=%q", pair.gzip.Result().Header, pair.gzip.Body)
			}
			requireIdentity(t, exchangeCodings(serveWith(handler, http.MethodGet, "/v1/artifacts/missing", "", bearer("token"))), http.StatusNotFound, true)

			// The verification evidence file download, with JSON evidence
			// bytes: same status, bytes, and file headers with and without
			// negotiation, and no gzip.
			evidence := newVerificationEvidenceDownload(t)
			download := func(target string) func(string) *httptest.ResponseRecorder {
				return func(acceptEncoding string) *httptest.ResponseRecorder {
					request := httptest.NewRequest(http.MethodGet, target, nil).WithContext(evidence.ctx)
					request.Header.Set("X-Workspace-ID", "demo")
					if acceptEncoding != "" {
						request.Header.Set("Accept-Encoding", acceptEncoding)
					}
					response := httptest.NewRecorder()
					evidence.handler.ServeHTTP(response, request)
					return response
				}
			}
			files := exchangeCodings(download(evidence.path))
			requireIdentity(t, files, http.StatusOK, true)
			for _, response := range []*httptest.ResponseRecorder{files.identity, files.gzip} {
				got := response.Result().Header
				if !bytes.Equal(response.Body.Bytes(), evidence.content) || varies(got) || got.Get("Content-Type") != "application/json" ||
					got.Get("Content-Disposition") != "attachment" || got.Get("X-Content-Type-Options") != "nosniff" ||
					got.Get("Cache-Control") != "no-store" || got.Get("Content-Length") != strconv.Itoa(len(evidence.content)) {
					t.Fatalf("evidence download headers = %v body=%q", got, response.Body)
				}
			}
			requireIdentity(t, exchangeCodings(download(evidence.path[:strings.LastIndex(evidence.path, "/")+1]+"foreign")), http.StatusNotFound, true)
		}},
		{"health, status-only, 1xx, 202 without body, 204, 205, 304, HEAD, redirects, pre-encoded bodies, and 206", func(t *testing.T) {
			// Real status-only routes, read off the wire: zero body bytes,
			// and offering gzip adds no length, coding, or variation.
			real := httptest.NewServer(NewServer(store.NewMemory()).Handler())
			defer real.Close()
			for _, tc := range []struct{ method, target string }{
				{http.MethodGet, "/healthz"}, {http.MethodHead, "/healthz"}, {http.MethodHead, "/v1/version"}, {http.MethodHead, "/"}, {http.MethodHead, jsFile},
			} {
				plain, offered := readWire(t, real, tc.method, tc.target, ""), readWire(t, real, tc.method, tc.target, "gzip")
				requireSameWire(t, tc.method+" "+tc.target, offered, plain)
				if len(offered.body) != 0 || offered.header.Get("Content-Length") != plain.header.Get("Content-Length") {
					t.Fatalf("%s %s: %d body bytes, length %q", tc.method, tc.target, len(offered.body), offered.header.Get("Content-Length"))
				}
			}
			// A writer fixture covers the classes no real route produces on
			// demand. It is mounted twice: under the /v1 adapter, and bare as
			// the baseline that main's behavior gives.
			fixtureRoutes := func(r chi.Router) {
				r.Get("/status/{code}", func(w http.ResponseWriter, r *http.Request) {
					code, _ := strconv.Atoi(chi.URLParam(r, "code"))
					writeJSON(w, code, map[string]string{"status": "fixture"})
				})
				r.Get("/accepted", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) })
				r.Get("/early-hints", func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Link", "</app.css>; rel=preload")
					w.WriteHeader(http.StatusEarlyHints)
					writeJSON(w, http.StatusOK, map[string]string{"status": "fixture"})
				})
				r.Get("/redirect", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/v1/version", http.StatusFound) })
				r.Get("/pre-encoded", func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Encoding", "br")
					writeJSON(w, http.StatusOK, map[string]string{"status": "fixture"})
				})
				r.Get("/preset-length", func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Length", "999")
					writeJSON(w, http.StatusOK, map[string]string{"status": "fixture"})
				})
				r.Get("/written-first", func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusOK)
					writeJSON(w, http.StatusOK, map[string]string{"status": "fixture"})
				})
				r.Get("/empty/{code}", func(w http.ResponseWriter, r *http.Request) {
					code, _ := strconv.Atoi(chi.URLParam(r, "code"))
					w.WriteHeader(code)
				})
				r.Head("/head-json", func(w http.ResponseWriter, _ *http.Request) {
					writeJSON(w, http.StatusOK, map[string]string{"status": "fixture"})
				})
				r.Head("/redirect", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/v1/version", http.StatusFound) })
			}
			router := chi.NewRouter()
			router.Route("/v1", func(r chi.Router) {
				r.Use(compressAPIJSON)
				fixtureRoutes(r)
			})
			baselineRouter := chi.NewRouter()
			baselineRouter.Route("/v1", fixtureRoutes)
			adapted, baseline := httptest.NewServer(router), httptest.NewServer(baselineRouter)
			defer adapted.Close()
			defer baseline.Close()
			// Each bodyless answer sends zero body bytes on the wire, and
			// its status line and every header equal the bare baseline's,
			// with and without gzip offered: no new length, coding, or
			// variation.
			for _, tc := range []struct{ method, target string }{
				{http.MethodGet, "/v1/empty/202"},
				{http.MethodGet, "/v1/empty/204"},
				{http.MethodGet, "/v1/empty/205"},
				{http.MethodGet, "/v1/empty/304"},
				{http.MethodGet, "/v1/status/204"},
				{http.MethodGet, "/v1/status/304"},
				{http.MethodHead, "/v1/head-json"},
				{http.MethodHead, "/v1/redirect"},
			} {
				for _, acceptEncoding := range []string{"", "gzip"} {
					got := readWire(t, adapted, tc.method, tc.target, acceptEncoding)
					requireSameWire(t, tc.method+" "+tc.target+" "+acceptEncoding, got, readWire(t, baseline, tc.method, tc.target, acceptEncoding))
					if len(got.body) != 0 {
						t.Fatalf("%s %s %q: %d body bytes on the wire: %q", tc.method, tc.target, acceptEncoding, len(got.body), got.body)
					}
				}
			}
			// Answers that carry a body without new gzip: a 206, a GET
			// redirect's short note, a writeJSON 205 (net/http sends a 205
			// body that a handler writes, as on main), and a body written
			// after an explicit 200 header.
			for _, target := range []string{"/v1/status/206", "/v1/redirect", "/v1/status/205", "/v1/written-first"} {
				for _, acceptEncoding := range []string{"", "gzip"} {
					got := readWire(t, adapted, http.MethodGet, target, acceptEncoding)
					requireSameWire(t, target+" "+acceptEncoding, got, readWire(t, baseline, http.MethodGet, target, acceptEncoding))
					if len(got.body) == 0 {
						t.Fatalf("%s %q: no body", target, acceptEncoding)
					}
				}
			}
			partial := readWire(t, adapted, http.MethodGet, "/v1/status/206", "gzip")
			if !strings.HasPrefix(partial.status, "HTTP/1.1 206") || partial.header.Get("Content-Range") != "" || !bytes.Contains(partial.body, []byte(`{"status":"fixture"}`)) {
				t.Fatalf("206 answer = %q %v %q", partial.status, partial.header, partial.body)
			}
			encoded := exchangeCodings(serveWith(router, http.MethodGet, "/v1/pre-encoded", "", nil))
			if encoded.gzip.Result().Header.Get("Content-Encoding") != "br" || varies(encoded.gzip.Result().Header) || !bytes.Equal(encoded.gzip.Body.Bytes(), encoded.identity.Body.Bytes()) {
				t.Fatalf("pre-encoded answer = %v %q", encoded.gzip.Result().Header, encoded.gzip.Body)
			}
			preset := exchangeCodings(serveWith(router, http.MethodGet, "/v1/preset-length", "", nil))
			if preset.identity.Result().Header.Get("Content-Length") != "999" || preset.gzip.Result().Header.Get("Content-Length") != "" || preset.gzip.Result().Header.Get("Content-Encoding") != "gzip" {
				t.Fatalf("preset length identity=%v gzip=%v", preset.identity.Result().Header, preset.gzip.Result().Header)
			}
			// A 1xx answer carries no coding; the final JSON answer after it
			// is still eligible. A real connection separates the two.
			live := httptest.NewServer(router)
			defer live.Close()
			hintsCtx, cancelHints := context.WithTimeout(t.Context(), streamExchangeDeadline)
			defer cancelHints()
			request, err := http.NewRequestWithContext(hintsCtx, http.MethodGet, live.URL+"/v1/early-hints", nil)
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Accept-Encoding", "gzip")
			var informational []int
			request = request.WithContext(httptrace.WithClientTrace(request.Context(), &httptrace.ClientTrace{Got1xxResponse: func(code int, header textproto.MIMEHeader) error {
				if header.Get("Content-Encoding") != "" {
					t.Errorf("1xx Content-Encoding = %q", header.Get("Content-Encoding"))
				}
				informational = append(informational, code)
				return nil
			}}))
			hints, err := (&http.Client{Transport: &http.Transport{DisableCompression: true}}).Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer hints.Body.Close()
			body, _ := io.ReadAll(hints.Body)
			if !slices.Equal(informational, []int{http.StatusEarlyHints}) || hints.StatusCode != http.StatusOK || hints.Header.Get("Content-Encoding") != "gzip" || string(gunzipOnce(t, body)) != "{\"status\":\"fixture\"}\n" {
				t.Fatalf("1xx then JSON: %v %d %v", informational, hints.StatusCode, hints.Header)
			}
		}},
	}
	if len(rows) != 32 {
		t.Fatalf("matrix has %d rows, the plan's response table has 32", len(rows))
	}
	for _, row := range rows {
		t.Run(row.name, row.run)
	}
}

// requireAsset checks one compressible asset: gzip with its known length,
// the original media type and cache policy, and the original bytes after
// one decode.
func requireAsset(t *testing.T, pair codingPair, identityBytes []byte, contentType, cache string) {
	t.Helper()
	if pair.identity.Code != http.StatusOK || pair.gzip.Code != http.StatusOK {
		t.Fatalf("status identity=%d gzip=%d", pair.identity.Code, pair.gzip.Code)
	}
	for _, response := range []*httptest.ResponseRecorder{pair.identity, pair.gzip} {
		if response.Result().Header.Get("Content-Type") != contentType || response.Result().Header.Get("Cache-Control") != cache || !varies(response.Result().Header) {
			t.Fatalf("headers = %v, want %s and %s", response.Result().Header, contentType, cache)
		}
		if response.Result().Header.Get("Content-Length") != strconv.Itoa(response.Body.Len()) {
			t.Fatalf("Content-Length = %q for %d bytes", response.Result().Header.Get("Content-Length"), response.Body.Len())
		}
	}
	if pair.identity.Result().Header.Get("Content-Encoding") != "" || pair.gzip.Result().Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("Content-Encoding identity=%q gzip=%q", pair.identity.Result().Header.Get("Content-Encoding"), pair.gzip.Result().Header.Get("Content-Encoding"))
	}
	if !bytes.Equal(pair.identity.Body.Bytes(), identityBytes) || !bytes.Equal(gunzipOnce(t, pair.gzip.Body.Bytes()), identityBytes) {
		t.Fatal("asset bytes differ")
	}
}

// requireLegacyGzip checks the conditional helper's unchanged gzip: one
// layer, the same tag and cursor, and its own variation header.
func requireLegacyGzip(t *testing.T, pair codingPair) {
	t.Helper()
	if pair.identity.Code != http.StatusOK || pair.gzip.Code != http.StatusOK || pair.gzip.Result().Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("status identity=%d gzip=%d encoding=%q", pair.identity.Code, pair.gzip.Code, pair.gzip.Result().Header.Get("Content-Encoding"))
	}
	if !slices.Equal(pair.gzip.Result().Header.Values("Vary"), []string{"Accept-Encoding"}) || !slices.Equal(pair.identity.Result().Header.Values("Vary"), []string{"Accept-Encoding"}) {
		t.Fatalf("Vary identity=%q gzip=%q", pair.identity.Result().Header.Values("Vary"), pair.gzip.Result().Header.Values("Vary"))
	}
	requireSameHeaders(t, pair)
	if !bytes.Equal(gunzipOnce(t, pair.gzip.Body.Bytes()), pair.identity.Body.Bytes()) {
		t.Fatal("decoded body differs")
	}
}

// requireIdentityStream opens a stream over a real connection that offers
// gzip and checks that the ready frame arrives, uncompressed, before the
// stream ends.
func requireIdentityStream(t *testing.T, handler http.Handler, target string) {
	t.Helper()
	server := httptest.NewServer(handler)
	defer server.Close()
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	// The deadline starts before the request, so a lost ready flush fails
	// in seconds. The deferred cancel and body close run before the server
	// closes, also after a failed assertion.
	ctx, cancel := context.WithTimeout(t.Context(), streamExchangeDeadline)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+target, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+historyTokenA)
	request.Header.Set("Accept-Encoding", "gzip")
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("%s: no answer before the deadline: %v", target, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Encoding") != "" || varies(response.Header) || !strings.HasPrefix(response.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("stream status=%d headers=%v", response.StatusCode, response.Header)
	}
	frame := make([]byte, len("event: ready\n"))
	if _, err := io.ReadFull(response.Body, frame); err != nil || string(frame) != "event: ready\n" {
		t.Fatalf("first frame = %q (%v)", frame, err)
	}
}

// gitHubAppCompressionHarness is the environment harness with a GitHub App
// key and a dashboard session for the operator.
type gitHubAppCompressionHarness struct{ *environmentHarness }

func newGitHubAppCompressionHarness(t *testing.T) *gitHubAppCompressionHarness {
	t.Helper()
	h := newEnvironmentHarness(t)
	h.st.ConfigureGitHubAppKeyEncryptionKey(bytes.Repeat([]byte{41}, 32))
	return &gitHubAppCompressionHarness{h}
}

func (h *gitHubAppCompressionHarness) connect(t *testing.T) {
	t.Helper()
	app := core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: core.WorkspaceGitHubAppStatus{AppID: 7, AppSlug: "conveyor-alpha", ClientID: "client"}, PrivateKey: "app-private-key", WebhookSecret: "webhook-secret-material"}
	if _, err := h.st.StoreWorkspaceGitHubApp(store.WithActor(t.Context(), store.SystemActor()), "alpha", app); err != nil {
		t.Fatal(err)
	}
}

func (h *gitHubAppCompressionHarness) sessionProof(request *http.Request) {
	request.AddCookie(&http.Cookie{Name: dashboardSessionCookie, Value: h.session})
	request.Header.Set("X-Conveyor-CSRF", "1")
	request.Header.Set("Origin", oauthTestIssuer)
}

// gzippedWaiters counts goroutines blocked inside the dashboard asset
// cache's wait on an in-flight encoding: a goroutine waiting on a channel
// whose top frame is (*dashboardServer).gzipped.
func gzippedWaiters() int {
	buffer := make([]byte, 1<<22)
	dump := string(buffer[:runtime.Stack(buffer, true)])
	count := 0
	for _, goroutine := range strings.Split(dump, "\n\n") {
		lines := strings.SplitN(goroutine, "\n", 3)
		if len(lines) >= 2 && strings.Contains(lines[0], "[chan receive") && strings.Contains(lines[1], ").gzipped(") {
			count++
		}
	}
	return count
}

// streamExchangeDeadline bounds each live-connection exchange of the
// matrix, from before its request to its last read.
const streamExchangeDeadline = 10 * time.Second

// wireAnswer is one answer read off a raw connection: the status line, the
// header fields without Date, and every byte after the header block.
type wireAnswer struct {
	status string
	header http.Header
	body   []byte
}

// readWire sends one HTTP/1.1 request on its own connection and reads the
// whole answer until the server closes it, so the body is the exact bytes
// on the wire, chunk framing included.
func readWire(t *testing.T, server *httptest.Server, method, target, acceptEncoding string) wireAnswer {
	t.Helper()
	// The deadline starts before the dial and bounds every read, and the
	// deferred close runs before the server closes, also after a failure.
	deadline := time.Now().Add(streamExchangeDeadline)
	conn, err := (&net.Dialer{Deadline: deadline}).DialContext(t.Context(), "tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err = conn.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	request := method + " " + target + " HTTP/1.1\r\nHost: wire.test\r\nConnection: close\r\n"
	if acceptEncoding != "" {
		request += "Accept-Encoding: " + acceptEncoding + "\r\n"
	}
	if _, err = io.WriteString(conn, request+"\r\n"); err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(conn)
	if err != nil {
		t.Fatal(err)
	}
	head, body, found := bytes.Cut(raw, []byte("\r\n\r\n"))
	if !found {
		t.Fatalf("%s %s: no header block in %q", method, target, raw)
	}
	reader := textproto.NewReader(bufio.NewReader(bytes.NewReader(append(head, "\r\n\r\n"...))))
	status, err := reader.ReadLine()
	if err != nil {
		t.Fatal(err)
	}
	fields, err := reader.ReadMIMEHeader()
	if err != nil {
		t.Fatal(err)
	}
	header := http.Header(fields)
	header.Del("Date")
	return wireAnswer{status: status, header: header, body: body}
}

// requireSameWire requires the same status line, headers, and body bytes,
// with no coding and no Accept-Encoding variation.
func requireSameWire(t *testing.T, name string, got, want wireAnswer) {
	t.Helper()
	if got.status != want.status || !reflect.DeepEqual(got.header, want.header) || !bytes.Equal(got.body, want.body) {
		t.Fatalf("%s:\n got %q %v %q\nwant %q %v %q", name, got.status, got.header, got.body, want.status, want.header, want.body)
	}
	if got.header.Get("Content-Encoding") != "" || varies(got.header) {
		t.Fatalf("%s: coding headers %v", name, got.header)
	}
}

// heldPlanningAgent hands each turn's release channel to the test and
// waits on it, so a planning stream stays open after its first frame.
type heldPlanningAgent struct{ held chan chan struct{} }

func (a heldPlanningAgent) Run(ctx context.Context, _ string, _ inprocess.Input) (inprocess.Result, error) {
	release := make(chan struct{})
	select {
	case a.held <- release:
	case <-ctx.Done():
		return inprocess.Result{}, ctx.Err()
	}
	select {
	case <-release:
	case <-ctx.Done():
		return inprocess.Result{}, ctx.Err()
	}
	return inprocess.Result{Output: `{"response_text":"Held turn complete.","tool_calls":[]}`}, nil
}

// verificationEvidenceDownload is a verification context with one evidence
// item that links one JSON artifact, and an operator's request context.
type verificationEvidenceDownload struct {
	handler http.Handler
	ctx     context.Context
	path    string
	content []byte
}

func newVerificationEvidenceDownload(t *testing.T) verificationEvidenceDownload {
	t.Helper()
	s, worker, id := verificationHTTPFixture(t)
	b := s.Store.(store.Backend)
	request := httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(worker)
	call := func(name string, args map[string]any) any {
		t.Helper()
		args["workspace_id"], args["work_order_id"], args["session_id"], args["client_token"] = "demo", id, "session", "token"
		value, err := s.callMCPTool(request, name, args)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return value
	}
	snapshot := call("prepare_verification", map[string]any{"request_key": "prepare"}).(store.VerificationSnapshot)
	contextID := snapshot.Contexts[0].ID
	obligation := call("register_verification_obligation", map[string]any{"context_id": contextID, "obligation_id": "observe", "description": "Observe fixture", "sources": []any{map[string]any{"document_id": "req-fixture", "version": 1, "section_id": "REQ-1"}}, "observation_procedure": "Read fixture state", "contract": map[string]any{"id": "observe", "kind": "observation", "argv": []string{}, "cwd": ".", "timeout_seconds": 30, "stages": []string{"verify"}, "prerequisites": []any{}, "permissions": []any{}, "inputs": []any{}, "required_assertions": []string{}, "retry_policy": "safe_to_replay", "safety_basis": "read only", "operations": []any{}, "evidence_outputs": []any{map[string]any{"type": "operator_observation", "schema_version": 1, "minimum_items": 1}}, "supports": []any{}}}).(store.VerificationReceipt)
	subject := core.VerificationSubject{Kind: "ordinary", ObligationID: "observe", ContractDigest: obligation.Digest}
	environment := core.VerificationEnvironment{Target: "fixture", OS: "unknown", Architecture: "unknown", Runtime: "unknown", Deployment: "unknown"}
	run := call("start_verification_attempt", map[string]any{"effective_actions": []core.VerificationPermission{}, "coverage": store.VerificationCoverage{ObligationIDs: []string{"observe"}, Justification: "Fixture coverage", Sources: []store.VerificationCoverageSource{{Source: store.VerificationCoverageReference{DocumentID: "req-fixture", Version: 1, SectionID: "REQ-1"}, Disposition: "covered", Explanation: "Current observation", Subjects: []core.VerificationSubject{subject}}}}, "context_id": contextID, "start_key": "start", "subject": subject, "environment": environment, "effective_permissions": []any{}, "safe_inputs": map[string]any{}}).(store.VerificationReceipt)
	content := []byte(`{"observed":"` + strings.Repeat("evidence value ", 64) + `"}`)
	hash := fmt.Sprintf("%x", sha256.Sum256(content))
	call("upload_verification_artifact", map[string]any{"context_id": contextID, "run_id": run.ID, "upload_id": "capture", "index": 0, "content": content})
	call("upload_verification_artifact", map[string]any{"context_id": contextID, "run_id": run.ID, "upload_id": "capture", "finalize": map[string]any{"name": "capture.json", "content_type": "application/json", "size_bytes": len(content), "sha256": hash}})
	order, err := s.Store.GetWorkOrder(worker, id)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC().Format(time.RFC3339Nano)
	envelope := core.VerificationEvidence{SchemaVersion: 1, ID: "support", SubmissionKey: "support", Type: "state_observation", CapturedAt: at, CapturedBy: core.VerificationCaptureActor{Identity: "fixture", Kind: "tool", Version: "1", Attribution: "self_reported"}, WorkspaceID: "demo", TaskID: order.TaskID, WorkOrderID: id, WorkOrderAttemptID: order.AttemptID, ContextID: contextID, RunID: run.ID, Subject: subject, Revisions: snapshot.Contexts[0].Revisions, GoverningPins: snapshot.Contexts[0].GoverningPins, SafeInputs: map[string]json.RawMessage{}, Environment: environment, Artifacts: []core.VerificationArtifactReference{{ArtifactID: hash, SHA256: hash, MediaType: "application/json"}}, Payload: core.JSONPayload(core.StateObservationPayload{Target: "fixture", Method: "read", CapturedAt: at, Value: core.JSONPayload("observed")})}
	call("submit_verification_evidence", map[string]any{"context_id": contextID, "run_id": run.ID, "submission_key": "support", "evidence": []core.VerificationEvidence{envelope}})
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	if _, err = b.BootstrapIdentity(ctx, config.FirstOperatorIdentity{OrganizationName: "Test", Email: "owner@example.test", DisplayName: "Owner"}, "read-token"); err != nil {
		t.Fatal(err)
	}
	owner, err := b.VerifyPersonalAccessToken(ctx, "read-token")
	if err != nil {
		t.Fatal(err)
	}
	operator := store.WithActor(store.WithCredential(ctx, core.AuthenticatedCredential{ID: "test", OwnerUserID: owner.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}), store.Actor{ID: store.UserActorID(owner.ID), Role: core.ActorUser})
	if _, err = b.GrantWorkspaceRole(operator, owner.Email, "demo", core.WorkspaceRoleOperator); err != nil {
		t.Fatal(err)
	}
	return verificationEvidenceDownload{handler: s.Handler(), ctx: operator, path: "/v1/tasks/verification-http/verification/contexts/" + contextID + "/evidence/support/artifacts/" + hash, content: content}
}

// TestProjectAssigneeClaimabilityTable runs the read projection of the claim
// rule over every assignee and caller, a connection's allowed stages
// included (component-work-orders invariant 10;
// component-companions invariant 2; req-task-lifecycle-and-queue AC-2.6). A
// and B are members, O is the operator who owns connections C and D, and
// each connection allows implement only. A reserved order is refused with
// the assigned ID in the reason, an admitted order keeps its claimability,
// a claimed order never becomes claimable, and every order keeps its
// assignee. The owner gains nothing from its connection's assignment.
func TestProjectAssigneeClaimabilityTable(t *testing.T) {
	member := func(id string) context.Context {
		return store.WithCredential(t.Context(), core.AuthenticatedCredential{ID: "pat-" + id, OwnerUserID: id, Kind: core.CredentialUser})
	}
	connection := func(id string) context.Context {
		ctx := withCompanionConnection(member("usr_o"), store.CompanionConnection{ID: id, WorkspaceID: "ws", OwnerUserID: "usr_o", AllowedStages: []string{"implement"}})
		return store.WithActor(ctx, core.CompanionActor(id, "usr_o", ""))
	}
	callers := map[string]context.Context{"A": member("usr_a"), "B": member("usr_b"), "O": member("usr_o"), "C": connection("cmp_c"), "D": connection("cmp_d"), "none": t.Context()}
	assignees := map[string]*core.TaskAssignee{
		"none": nil,
		"A":    {UserID: "usr_a"},
		"O":    {UserID: "usr_o"},
		"C":    {CompanionID: "cmp_c", Name: "C", CompanionStages: []string{"implement"}},
		"D":    {CompanionID: "cmp_d", Name: "D", CompanionStages: []string{"implement"}},
	}
	ids := map[string]string{"A": "usr_a", "O": "usr_o", "C": "cmp_c", "D": "cmp_d"}
	// admitted[assignee][caller] lists the stages at which the caller may
	// claim as far as the assignment decides.
	admitted := map[string]map[string][]core.Stage{
		"none": {"A": {"implement", "review"}, "B": {"implement", "review"}, "O": {"implement", "review"}, "C": {"implement"}, "D": {"implement"}, "none": {"implement", "review"}},
		"A":    {"A": {"implement", "review"}},
		"O":    {"O": {"implement", "review"}},
		"C":    {"A": {"review"}, "B": {"review"}, "O": {"review"}, "C": {"implement"}},
		"D":    {"A": {"review"}, "B": {"review"}, "O": {"review"}, "D": {"implement"}},
	}
	// A connection allows implement only, so at review the stage refusal
	// comes first on every order, its own and unassigned ones included.
	stageRefused := func(caller string, stage core.Stage) bool {
		return (caller == "C" || caller == "D") && stage != core.StageImplement
	}
	// A Companion actor without its authenticated connection reads no
	// allowed stage, so it sees every order as refused.
	bare := store.WithActor(member("usr_o"), core.CompanionActor("cmp_c", "usr_o", ""))
	if got := projectAssigneeClaimability(bare, []core.WorkOrder{{ID: "o", Stage: core.StageImplement, State: core.WorkOrderQueued, Claimable: true}}); got[0].Claimable {
		t.Fatal("a Companion actor without its connection read an order as claimable")
	}
	for assigneeName, assignee := range assignees {
		for callerName, ctx := range callers {
			for _, stage := range []core.Stage{core.StageImplement, core.StageReview} {
				name := assigneeName + "/" + callerName + "/" + string(stage)
				queued := core.WorkOrder{ID: "o", TaskID: "t", Stage: stage, State: core.WorkOrderQueued, Claimable: true, Assignee: assignee.Clone()}
				claimed := queued
				claimed.State, claimed.Claimable = core.WorkOrderClaimed, false
				got := projectAssigneeClaimability(ctx, []core.WorkOrder{queued, claimed})
				want := slices.Contains(admitted[assigneeName][callerName], stage)
				if got[0].Claimable != want {
					t.Fatalf("%s: claimable=%v want %v (%s)", name, got[0].Claimable, want, got[0].ClaimRefusalReason)
				}
				switch {
				case want:
				case stageRefused(callerName, stage):
					if got[0].ClaimRefusalReason != "stage review is outside the companion connection's allowed stages" {
						t.Fatalf("%s: stage reason=%q", name, got[0].ClaimRefusalReason)
					}
				case got[0].ClaimRefusalReason != "task is assigned to "+ids[assigneeName]+"; only that assignee may claim its work orders":
					t.Fatalf("%s: reason=%q", name, got[0].ClaimRefusalReason)
				}
				if want && got[0].ClaimRefusalReason != "" {
					t.Fatalf("%s: an admitted order carries reason %q", name, got[0].ClaimRefusalReason)
				}
				if got[1].Claimable || !got[0].Assignee.SameIdentity(assignee) {
					t.Fatalf("%s: claimed=%v assignee=%+v", name, got[1].Claimable, got[0].Assignee)
				}
			}
		}
	}
}

// TestTaskAssigneeConnectionRoutes proves the REST assignment of a Companion
// connection and the member reads end to end on the volatile backend
// (component-task-lifecycle invariant 26; component-work-orders invariant
// 10; req-task-lifecycle-and-queue AC-2.3 to AC-2.6). A maintainer assigns a
// connection with assignee_companion_id and the task carries companion_id
// and name only; two IDs, a value that is not a string, a missing, revoked,
// or no-claim_work connection answer 400 and write nothing; an empty body
// clears. A member, the owning operator included, reads an order of a task
// assigned to the connection as refused at a stage in its allowed_stages and
// as claimable at another stage, on the work-order list, the order read, the
// task read, and the observation, and the filter takes the connection ID.
func TestTaskAssigneeConnectionRoutes(t *testing.T) {
	h := newCompanionHarness(t)
	connection, _ := h.create(`{"name":"Builder","capabilities":["claim_work"],"allowed_stages":["implement"]}`)
	forum, _ := h.create(`{"name":"Forum","capabilities":["forum_participate"]}`)
	revoked, _ := h.create(`{"name":"Gone","capabilities":["claim_work"]}`)
	h.want(http.StatusOK, h.operator(), http.MethodPost, "/v1/workspaces/alpha/companions/"+revoked["id"].(string)+"/revoke", "")
	connectionID := connection["id"].(string)
	now := time.Now().UTC()
	task := core.Task{ID: "assigned-task", Workspace: "alpha", Repo: "app", Title: "Assigned", Body: "fixture", BaseBranch: "main", Branch: "conveyor/task-assigned", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: now}
	if err := h.st.CreateTask(h.opCtx, task); err != nil {
		t.Fatal(err)
	}
	// fixtureOrders names each order the test creates with its stage; every
	// read below must serve exactly these IDs.
	fixtureOrders := map[string]core.Stage{}
	for _, stage := range []core.Stage{core.StageImplement, core.StageReview} {
		jobID := task.ID + "-" + string(stage)
		fixtureOrders[jobID] = stage
		if err := h.st.CreateJob(h.opCtx, core.Job{ID: jobID, TaskID: task.ID, Stage: stage, State: core.JobPending}); err != nil {
			t.Fatal(err)
		}
		order := core.WorkOrder{ID: jobID, TaskID: task.ID, JobID: jobID, Stage: stage, State: core.WorkOrderQueued, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now}
		if err := storetest.For(h.st).CreateWorkOrder(h.opCtx, order); err != nil {
			t.Fatal(err)
		}
	}
	assignee := "/v1/tasks/" + task.ID + "/assignee?workspace_id=alpha"
	maintainer := h.tokens[core.WorkspaceRoleMaintainer]
	for _, refused := range []struct{ body, text string }{
		{`{"assignee_user_id":"` + h.users[core.WorkspaceRoleOperator] + `","assignee_companion_id":"` + connectionID + `"}`, assigneeAmbiguousReason},
		{`{"assignee_companion_id":5}`, ""},
		{`{"assignee_companion_id":"cmp_missing"}`, "assignee companion connection is not in the workspace"},
		{`{"assignee_companion_id":"` + revoked["id"].(string) + `"}`, "assignee companion connection is revoked"},
		{`{"assignee_companion_id":"` + forum["id"].(string) + `"}`, "assignee companion connection lacks the claim_work capability"},
	} {
		response := h.do(maintainer, http.MethodPut, assignee, refused.body)
		if response.Code != http.StatusBadRequest || (refused.text != "" && strings.TrimSpace(response.Body.String()) != refused.text) {
			t.Fatalf("PUT %s status=%d body=%q", refused.body, response.Code, response.Body)
		}
	}
	if events, err := h.st.ListEvents(h.opCtx, task.ID); err != nil || slices.ContainsFunc(events, func(e core.Event) bool { return strings.HasPrefix(e.Kind, "task.assignee.") }) {
		t.Fatalf("a refused assignment wrote an event: %v %v", events, err)
	}
	if _, contributor := h.harnessMember("contributor-assign@example.test", core.WorkspaceRoleContributor); h.do(contributor, http.MethodPut, assignee, `{"assignee_companion_id":"`+connectionID+`"}`).Code == http.StatusOK {
		t.Fatal("a contributor assigned the task")
	}
	set := h.want(http.StatusOK, maintainer, http.MethodPut, assignee, `{"assignee_companion_id":" `+connectionID+` "}`)
	requireKeys(t, "connection assignee", set["assignee"].(map[string]any), "companion_id", "name")
	if set["assignee"].(map[string]any)["companion_id"] != connectionID || set["assignee"].(map[string]any)["name"] != "Builder" {
		t.Fatalf("assigned task = %v", set["assignee"])
	}
	for name, token := range map[string]string{"maintainer": maintainer, "owning operator": h.operator()} {
		var orders []core.WorkOrder
		response := h.do(token, http.MethodGet, "/v1/work-orders?workspace_id=alpha", "")
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &orders) != nil {
			t.Fatalf("%s list status=%d body=%s", name, response.Code, response.Body)
		}
		reason := "task is assigned to " + connectionID + "; only that assignee may claim its work orders"
		// checkOrder judges one served order against its fixture stage: the
		// implement order is inside the connection's stages and refused, the
		// review order is outside them and claimable.
		checkOrder := func(surface string, order core.WorkOrder, stage core.Stage) {
			t.Helper()
			reserved := stage == core.StageImplement
			if order.Stage != stage || order.Claimable == reserved || (reserved && order.ClaimRefusalReason != reason) || (!reserved && order.ClaimRefusalReason != "") ||
				order.Assignee == nil || order.Assignee.CompanionID != connectionID || order.Assignee.Name != "Builder" {
				t.Fatalf("%s %s order %s = stage %s claimable %v reason %q assignee %+v", name, surface, order.ID, order.Stage, order.Claimable, order.ClaimRefusalReason, order.Assignee)
			}
		}
		listed := map[string]core.WorkOrder{}
		for _, order := range orders {
			if order.TaskID == task.ID {
				listed[order.ID] = order
			}
		}
		if len(listed) != len(fixtureOrders) {
			t.Fatalf("%s list holds %d orders of the task, want %d: %+v", name, len(listed), len(fixtureOrders), listed)
		}
		for id, stage := range fixtureOrders {
			order, ok := listed[id]
			if !ok {
				t.Fatalf("%s list lacks fixture order %s", name, id)
			}
			checkOrder("list", order, stage)
			var single core.WorkOrder
			one := h.do(token, http.MethodGet, "/v1/work-orders/"+id+"?workspace_id=alpha", "")
			if one.Code != http.StatusOK || json.Unmarshal(one.Body.Bytes(), &single) != nil || single.ID != id {
				t.Fatalf("%s get order %s status=%d body=%s", name, id, one.Code, one.Body)
			}
			checkOrder("get", single, stage)
		}
		// Task activity serves the same orders with the task's assignee and
		// the caller's view of the assignment rule.
		var activity struct {
			WorkOrders []core.WorkOrder `json:"work_orders"`
		}
		activityResponse := h.do(token, http.MethodGet, "/v1/tasks/"+task.ID+"/activity?workspace_id=alpha", "")
		if activityResponse.Code != http.StatusOK || json.Unmarshal(activityResponse.Body.Bytes(), &activity) != nil {
			t.Fatalf("%s activity status=%d body=%s", name, activityResponse.Code, activityResponse.Body)
		}
		served := map[string]core.WorkOrder{}
		for _, order := range activity.WorkOrders {
			served[order.ID] = order
		}
		if len(served) != len(fixtureOrders) || len(activity.WorkOrders) != len(fixtureOrders) {
			t.Fatalf("%s activity orders = %+v", name, activity.WorkOrders)
		}
		for id, stage := range fixtureOrders {
			order, ok := served[id]
			if !ok {
				t.Fatalf("%s activity lacks fixture order %s", name, id)
			}
			checkOrder("activity", order, stage)
		}
		observation := h.want(http.StatusOK, token, http.MethodGet, "/v1/tasks/"+task.ID+"/observation?workspace_id=alpha", "")
		claimable, _ := observation["claimable_orders"].([]any)
		if len(claimable) != 1 || claimable[0].(map[string]any)["stage"] != "review" {
			t.Fatalf("%s observation claimable = %v", name, observation["claimable_orders"])
		}
		read := h.want(http.StatusOK, token, http.MethodGet, "/v1/tasks/"+task.ID+"?workspace_id=alpha", "")
		if read["assignee"].(map[string]any)["companion_id"] != connectionID {
			t.Fatalf("%s task read assignee = %v", name, read["assignee"])
		}
	}
	var filtered []map[string]any
	list := h.do(maintainer, http.MethodGet, "/v1/tasks?workspace_id=alpha&assignee="+connectionID, "")
	if list.Code != http.StatusOK || json.Unmarshal(list.Body.Bytes(), &filtered) != nil || len(filtered) != 1 || filtered[0]["id"] != task.ID {
		t.Fatalf("filter by connection status=%d body=%s", list.Code, list.Body)
	}
	// An explicit null is refused on an assigned task and writes nothing; it
	// is never read as a clear.
	eventsBefore, err := h.st.ListEvents(h.opCtx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{`{"assignee_companion_id":null}`, `{"assignee_user_id":null}`, `{"assignee_user_id":null,"assignee_companion_id":""}`} {
		response := h.do(maintainer, http.MethodPut, assignee, body)
		if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "must be a string") {
			t.Fatalf("PUT %s status=%d body=%q", body, response.Code, response.Body)
		}
	}
	eventsAfter, err := h.st.ListEvents(h.opCtx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored, err := h.st.GetTask(h.opCtx, task.ID); err != nil || stored.Assignee.AssigneeID() != connectionID || len(eventsAfter) != len(eventsBefore) {
		t.Fatalf("a refused null changed the task: assignee=%+v events %d -> %d err=%v", stored.Assignee, len(eventsBefore), len(eventsAfter), err)
	}
	cleared := h.want(http.StatusOK, maintainer, http.MethodPut, assignee, `{}`)
	if _, has := cleared["assignee"]; has {
		t.Fatalf("a clear kept the assignee: %v", cleared["assignee"])
	}
	// An empty or blank string still clears.
	h.want(http.StatusOK, maintainer, http.MethodPut, assignee, `{"assignee_companion_id":"`+connectionID+`"}`)
	if cleared = h.want(http.StatusOK, maintainer, http.MethodPut, assignee, `{"assignee_user_id":"","assignee_companion_id":"  "}`); cleared["assignee"] != nil {
		t.Fatalf("an empty string did not clear: %v", cleared["assignee"])
	}
}
