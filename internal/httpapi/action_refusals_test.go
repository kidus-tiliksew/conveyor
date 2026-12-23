package httpapi

import (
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
	"testing/iotest"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// The task recover refusal names the step the task is at, keeps the offered
// commands as the operator's one step, and names the status read when the
// task offers none (req-refusal-next-step AC-1.1, AC-1.2, AC-1.5; DEC-184(1)).
func TestTaskRecoverRefusalSteps(t *testing.T) {
	merge := nextaction.Choice{ID: "merge", Path: "/v1/tasks/t-9/merge"}
	changes := nextaction.Choice{ID: "request_changes", Path: "/v1/tasks/t-9/request-changes"}
	for _, tc := range []struct {
		name    string
		action  nextaction.NextAction
		code    string
		text    string
		command string
	}{
		{"no offered command", nextaction.NextAction{Kind: "waiting", Label: "Waiting for review"}, "task_recover_waiting", core.StatusStepText, "conveyor task status t-9"},
		{"one offered command", nextaction.NextAction{Kind: "merge_approval", Label: "Merge approval", Choices: []nextaction.Choice{merge}}, "task_recover_merge_approval", "Take the step that the task offers.", "conveyor task merge t-9"},
		{"several offered commands", nextaction.NextAction{Kind: "merge_approval", Label: "Merge approval", Choices: []nextaction.Choice{merge, changes, merge}},
			"task_recover_merge_approval", "Choose one of the steps that the task offers: conveyor task merge t-9; conveyor task request-changes t-9 -f <feedback>.", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refusal := taskRecoverRefusal("t-9", tc.action)
			logRefusalRow(t, tc.name, refusal.Body())
			if refusal.Code != tc.code || refusal.Unchanged != "Conveyor did not change the task." || !strings.Contains(refusal.Message, tc.action.Label) {
				t.Fatalf("refusal = %+v", refusal)
			}
			if step := refusal.NextStep; step == nil || step.Actor != core.RefusalOperator || step.Text != tc.text || step.Command != tc.command {
				t.Fatalf("step = %+v", refusal.NextStep)
			}
			// The earlier text stays the cause, with every alternative.
			if refusal.Unwrap().Error() != taskRecoverRefusalMessage("t-9", tc.action) {
				t.Fatalf("cause = %v", refusal.Unwrap())
			}
		})
	}
}

// Each invalid recovery request keeps its 400 and names its own cause
// (req-refusal-next-step AC-1.3).
func TestRecoveryRequestRefusalCodes(t *testing.T) {
	testRecoveryRequestStatusStep(t)
	for _, tc := range []struct {
		refusal *core.Refusal
		code    string
		command string
	}{
		{recoveryInvalidRequest(errors.New("decode"), ""), recoveryInvalidRequestCode, ""},
		{recoveryInvalidDirection(errors.New("long"), ""), recoveryInvalidDirectionCode, ""},
		{reviewRecoveryRequestIDMissing("t-9"), reviewRecoveryRequestIDMissingCode, "conveyor task recover t-9"},
		{recoveryVerificationRequired("t-9"), recoveryVerificationRequiredCode, "conveyor task recover t-9"},
		{recoveryVerificationUnexpected("t-9"), recoveryVerificationUnexpectedCode, "conveyor task recover t-9"},
		{reviewRecoveryRequestIDMissing(""), reviewRecoveryRequestIDMissingCode, ""},
	} {
		logRefusalRow(t, "recovery request "+tc.code+" "+tc.command, tc.refusal.Body())
		if tc.refusal.Code != tc.code || tc.refusal.NextStep == nil || tc.refusal.NextStep.Actor != core.RefusalOperator || tc.refusal.NextStep.Command != tc.command || tc.refusal.Unchanged != recoveryRequestUnchanged {
			t.Fatalf("%s refusal = %+v step=%+v", tc.code, tc.refusal, tc.refusal.NextStep)
		}
	}
	server, _ := failureClassesFixture(t)
	for _, tc := range []struct {
		path, body, code string
	}{
		{"/v1/tasks/failure-task/recover", `{`, recoveryInvalidRequestCode},
		{"/v1/work-orders/failure-order/recover", `{`, recoveryInvalidRequestCode},
		{"/v1/tasks/failure-task/review-round/recover", "", reviewRecoveryRequestIDMissingCode},
	} {
		response := failureRequest(t, server, http.MethodPost, tc.path, tc.body)
		if response.Code != http.StatusBadRequest || response.Header().Get(refusalErrorCodeHeader) != tc.code {
			t.Fatalf("%s status=%d body=%s", tc.path, response.Code, response.Body)
		}
	}
}

const (
	recoverTaskPath  = "/v1/tasks/failure-task/recover"
	recoverOrderPath = "/v1/work-orders/failure-order/recover"
	// recoverForeignOrder is an order of failureOtherTask, in the other
	// workspace. recoverAbsentOrder is an order of no workspace.
	recoverForeignOrder = "failure-foreign-order"
	recoverAbsentOrder  = "failure-absent-order"
)

// recoveryFormCause is one reason that a recovery route refuses the form of a
// request. textOnly is the whole answer that names no task.
type recoveryFormCause struct {
	name, code, message, text, textOnly string
	body                                func() io.Reader
}

func recoveryFormCauses() []recoveryFormCause {
	const (
		requestCode, requestMessage     = "recovery_invalid_request", "Conveyor cannot read the recovery request."
		requestText                     = "Send the recovery request again in the documented form."
		directionCode, directionMessage = "recovery_invalid_direction", "The direction of the recovery request is not valid."
		directionText                   = "Send the recovery again with a shorter direction, or with none."
		requestTextOnly                 = `{"error":"recovery_invalid_request","message":"Conveyor cannot read the recovery request.","unchanged":"Conveyor did not recover anything.","next_step":{"actor":"operator","text":"Send the recovery request again in the documented form."}}` + "\n"
		directionTextOnly               = `{"error":"recovery_invalid_direction","message":"The direction of the recovery request is not valid.","unchanged":"Conveyor did not recover anything.","next_step":{"actor":"operator","text":"Send the recovery again with a shorter direction, or with none."}}` + "\n"
	)
	return []recoveryFormCause{
		{"unreadable body", requestCode, requestMessage, requestText, requestTextOnly, func() io.Reader { return iotest.ErrReader(errors.New("connection reset")) }},
		{"malformed JSON", requestCode, requestMessage, requestText, requestTextOnly, func() io.Reader { return strings.NewReader(`{`) }},
		{"long direction", directionCode, directionMessage, directionText, directionTextOnly, func() io.Reader { return strings.NewReader(recoveryDirectionBody(4097)) }},
	}
}

// recoveryDirectionBody is a well-formed recovery request whose direction has
// the given number of two-byte characters.
func recoveryDirectionBody(runes int) string {
	return `{"request_id":"q","direction":"` + strings.Repeat("é", runes) + `"}`
}

type recoveryRead struct {
	id, workspace string
	err           error
}

// recoveryReadRecorder records the task and order reads of a server. With
// orderErr set, an order read returns that error beside the row it found.
type recoveryReadRecorder struct {
	store.Store
	tasks, orders []recoveryRead
	orderErr      error
}

func (s *recoveryReadRecorder) GetTask(ctx context.Context, id string) (core.Task, error) {
	task, err := s.Store.GetTask(ctx, id)
	workspace, _ := store.WorkspaceFromContext(ctx)
	s.tasks = append(s.tasks, recoveryRead{id, workspace, err})
	return task, err
}

func (s *recoveryReadRecorder) GetWorkOrder(ctx context.Context, id string) (core.WorkOrder, error) {
	order, err := s.Store.GetWorkOrder(ctx, id)
	if s.orderErr != nil {
		err = s.orderErr
	}
	workspace, _ := store.WorkspaceFromContext(ctx)
	s.orders = append(s.orders, recoveryRead{id, workspace, err})
	return order, err
}

// recoveryRefusalFixture is failureClassesFixture with a queued order of the
// other workspace and the read recorder installed.
type recoveryRefusalFixture struct {
	server         *Server
	base           store.Store
	reads          *recoveryReadRecorder
	demo, otherCtx context.Context
}

func newRecoveryRefusalFixture(t *testing.T) recoveryRefusalFixture {
	t.Helper()
	server, base := failureClassesFixture(t)
	system := store.WithActor(t.Context(), store.SystemActor())
	f := recoveryRefusalFixture{server: server, base: base, reads: &recoveryReadRecorder{Store: base},
		demo: store.WithWorkspace(system, "demo"), otherCtx: store.WithWorkspace(system, "other")}
	now := time.Now().UTC().Truncate(time.Second)
	if err := base.CreateJob(f.otherCtx, core.Job{ID: recoverForeignOrder, TaskID: failureOtherTask, Stage: core.StageImplement, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(base).CreateWorkOrder(f.otherCtx, core.WorkOrder{ID: recoverForeignOrder, JobID: recoverForeignOrder, TaskID: failureOtherTask, Stage: core.StageImplement, State: core.WorkOrderQueued, CreatedAt: now, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if order := f.order(t, f.otherCtx, recoverForeignOrder); order.TaskID != failureOtherTask {
		t.Fatalf("foreign order = %+v", order)
	}
	failWith(server, f.reads)
	return f
}

// order reads an order past the recorder, in the workspace of ctx.
func (f recoveryRefusalFixture) order(t *testing.T, ctx context.Context, id string) core.WorkOrder {
	t.Helper()
	order, err := f.base.GetWorkOrder(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return order
}

func (f recoveryRefusalFixture) post(path string, body io.Reader) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, path+"?workspace_id=demo", body)
	request.Header.Set("Authorization", "Bearer token")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Workspace-ID", "demo")
	response := httptest.NewRecorder()
	f.server.Handler().ServeHTTP(response, request)
	return response
}

// refuseOrder posts cause to the recovery route of order id.
func (f recoveryRefusalFixture) refuseOrder(id string, cause recoveryFormCause) *httptest.ResponseRecorder {
	return f.post("/v1/work-orders/"+id+"/recover", cause.body())
}

// takeReads returns the recorded reads and clears them.
func (f recoveryRefusalFixture) takeReads() (tasks, orders []recoveryRead) {
	tasks, orders = f.reads.tasks, f.reads.orders
	f.reads.tasks, f.reads.orders = nil, nil
	return tasks, orders
}

// requireRecoveryRefusal checks every part of one refusal against literal
// texts. A known refusal names the status read of failure-task.
func requireRecoveryRefusal(t *testing.T, name string, body core.RefusalBody, cause recoveryFormCause, known bool) {
	t.Helper()
	step := body.NextStep
	if body.Error != cause.code || body.Message != cause.message || step == nil {
		t.Fatalf("%s: refusal = %+v", name, body)
	}
	if body.Unchanged != "Conveyor did not recover anything." {
		t.Fatalf("%s: unchanged text mismatch: %q", name, body.Unchanged)
	}
	if step.Actor != "operator" || step.Text != cause.text || step.After != nil {
		t.Fatalf("%s: step = %+v", name, step)
	}
	if !known {
		if step.Tool != "" || step.Command != "" {
			t.Fatalf("%s: expected text only, got tool %q and command %q", name, step.Tool, step.Command)
		}
		return
	}
	const tool, command = `get_task_status({"task_id":"failure-task"})`, "conveyor task status failure-task"
	switch {
	case step.Command == "":
		t.Fatalf("%s: missing %s", name, command)
	case step.Tool == "":
		t.Fatalf("%s: missing %s", name, tool)
	case step.Command != command || step.Tool != tool:
		t.Fatalf("%s: status names %q and %q instead of failure-task", name, step.Command, step.Tool)
	}
}

// requireRecoveryAnswer checks the status, the code header, and the body.
func requireRecoveryAnswer(t *testing.T, name string, response *httptest.ResponseRecorder, cause recoveryFormCause, known bool) {
	t.Helper()
	body, ok := core.ParseRefusalBody(response.Body.Bytes())
	if response.Code != 400 || response.Header().Get(refusalErrorCodeHeader) != cause.code || !ok {
		t.Fatalf("%s: status=%d header=%v body=%s", name, response.Code, response.Header(), response.Body)
	}
	requireRecoveryRefusal(t, name, body, cause, known)
}

// testRecoveryRequestStatusStep covers the status read in the refusal of a
// recovery request's form. The step names it when the route knows the task. An
// order that the caller may not see answers as a missing one
// (component-next-action rule 6; req-refusal-next-step AC-1.6; DEC-255).
func testRecoveryRequestStatusStep(t *testing.T) {
	causes := recoveryFormCauses()
	builders := []struct {
		build func(error, string) *core.Refusal
		cause recoveryFormCause
	}{{recoveryInvalidRequest, causes[0]}, {recoveryInvalidDirection, causes[2]}}

	t.Run("builders/known", func(t *testing.T) {
		for _, tc := range builders {
			requireRecoveryRefusal(t, tc.cause.code, tc.build(errors.New("cause"), "failure-task").Body(), tc.cause, true)
		}
	})
	t.Run("builders/empty", func(t *testing.T) {
		for _, tc := range builders {
			requireRecoveryRefusal(t, tc.cause.code, tc.build(errors.New("cause"), "").Body(), tc.cause, false)
		}
	})
	t.Run("task/form", func(t *testing.T) {
		f := newRecoveryRefusalFixture(t)
		for _, cause := range causes {
			requireRecoveryAnswer(t, cause.name, f.post(recoverTaskPath, cause.body()), cause, true)
		}
	})
	t.Run("task/reads", func(t *testing.T) {
		f := newRecoveryRefusalFixture(t)
		for _, cause := range causes {
			requireRecoveryAnswer(t, cause.name, f.post(recoverTaskPath, cause.body()), cause, true)
			if tasks, orders := f.takeReads(); len(tasks) != 0 || len(orders) != 0 {
				t.Fatalf("%s: %d task read(s) and %d order read(s) instead of zero", cause.name, len(tasks), len(orders))
			}
		}
		// The longest valid direction passes the form checks and reaches the task read.
		f.post(recoverTaskPath, strings.NewReader(recoveryDirectionBody(4096)))
		if tasks, _ := f.takeReads(); len(tasks) == 0 || tasks[0] != (recoveryRead{"failure-task", "demo", nil}) {
			t.Fatalf("a well-formed request read tasks %+v", tasks)
		}
		if response := f.post(recoverTaskPath, strings.NewReader(oversizedBody(1<<20))); response.Code != 413 {
			t.Fatalf("oversized status=%d", response.Code)
		}
		if tasks, orders := f.takeReads(); len(tasks) != 0 || len(orders) != 0 {
			t.Fatalf("an oversized request read tasks %+v and orders %+v", tasks, orders)
		}
	})
	t.Run("order/form", func(t *testing.T) {
		f := newRecoveryRefusalFixture(t)
		for _, cause := range causes {
			requireRecoveryAnswer(t, cause.name, f.refuseOrder(failureOrder, cause), cause, true)
		}
	})
	t.Run("order/hidden", func(t *testing.T) {
		f := newRecoveryRefusalFixture(t)
		for _, cause := range causes {
			requireRecoveryAnswer(t, cause.name+", visible order", f.refuseOrder(failureOrder, cause), cause, true)
			foreign, absent := f.refuseOrder(recoverForeignOrder, cause), f.refuseOrder(recoverAbsentOrder, cause)
			if foreign.Body.String() != absent.Body.String() {
				t.Fatalf("%s: foreign and absent bodies differ:\n%s%s", cause.name, foreign.Body, absent.Body)
			}
			if foreign.Body.String() != cause.textOnly {
				t.Fatalf("%s: hidden order's answer names more than the correction:\n%swant\n%s", cause.name, foreign.Body, cause.textOnly)
			}
			if !reflect.DeepEqual(foreign.Header(), absent.Header()) {
				t.Fatalf("%s: foreign headers %v, absent headers %v", cause.name, foreign.Header(), absent.Header())
			}
			requireRecoveryAnswer(t, cause.name+", foreign order", foreign, cause, false)
			requireRecoveryAnswer(t, cause.name+", absent order", absent, cause, false)
		}
	})
	t.Run("order/error", func(t *testing.T) {
		f := newRecoveryRefusalFixture(t)
		for _, cause := range causes {
			captured := captureStandardLog(t)
			f.reads.orderErr = nil
			requireRecoveryAnswer(t, cause.name+", visible order", f.refuseOrder(failureOrder, cause), cause, true)
			foreign, absent := f.refuseOrder(recoverForeignOrder, cause), f.refuseOrder(recoverAbsentOrder, cause)
			if strings.Contains(captured.String(), "store failure") {
				t.Fatalf("%s: a missing order is logged as a store failure: %s", cause.name, captured.String())
			}
			f.reads.orderErr = fmt.Errorf("%s: %w", failingStoreDriverText, store.ErrBackendOperation)
			failed := f.refuseOrder(failureOrder, cause)
			if failed.Body.String() != foreign.Body.String() || failed.Body.String() != absent.Body.String() {
				t.Fatalf("%s: failed read exposes task instead of matching both misses:\n%s%s%s", cause.name, failed.Body, foreign.Body, absent.Body)
			}
			if failed.Body.String() != cause.textOnly {
				t.Fatalf("%s: failed read's answer:\n%swant\n%s", cause.name, failed.Body, cause.textOnly)
			}
			if !reflect.DeepEqual(failed.Header(), foreign.Header()) || !reflect.DeepEqual(failed.Header(), absent.Header()) {
				t.Fatalf("%s: failed headers %v, foreign headers %v, absent headers %v", cause.name, failed.Header(), foreign.Header(), absent.Header())
			}
			requireRecoveryAnswer(t, cause.name+", failed read", failed, cause, false)
			if logged := captured.String(); !strings.Contains(logged, "httpapi: store failure: request_id=") || strings.Contains(logged, failingStoreCredential) {
				t.Fatalf("%s: the failed read's log = %q", cause.name, logged)
			}
		}
	})
	t.Run("order/reads", func(t *testing.T) {
		f := newRecoveryRefusalFixture(t)
		backend := fmt.Errorf("read order: %w", store.ErrBackendOperation)
		for _, cause := range causes {
			for _, tc := range []struct {
				id       string
				fail     error
				readsErr error
			}{{failureOrder, nil, nil}, {recoverForeignOrder, nil, store.ErrNotFound}, {recoverAbsentOrder, nil, store.ErrNotFound}, {failureOrder, backend, store.ErrBackendOperation}} {
				f.reads.orderErr = tc.fail
				requireRecoveryAnswer(t, cause.name+", "+tc.id, f.refuseOrder(tc.id, cause), cause, tc.readsErr == nil)
				tasks, orders := f.takeReads()
				if len(orders) != 1 || len(tasks) != 0 {
					t.Fatalf("%s, %s: unexpected extra read: orders %+v tasks %+v", cause.name, tc.id, orders, tasks)
				}
				if read := orders[0]; read.id != tc.id || read.workspace != "demo" || !errors.Is(read.err, tc.readsErr) {
					t.Fatalf("%s, %s: order read = %+v", cause.name, tc.id, read)
				}
			}
		}
		// A well-formed request makes only the recovery's own order read.
		f.reads.orderErr = nil
		response := f.post(recoverOrderPath, strings.NewReader(`{"request_id":"q"}`))
		if response.Code != 409 || response.Header().Get(refusalErrorCodeHeader) != core.OrderNotRecoverableCode {
			t.Fatalf("well-formed status=%d body=%s", response.Code, response.Body)
		}
		if _, orders := f.takeReads(); len(orders) != 1 || orders[0] != (recoveryRead{failureOrder, "demo", nil}) {
			t.Fatalf("well-formed request: unexpected extra read: %+v", orders)
		}
		if response := f.post(recoverOrderPath, strings.NewReader(oversizedBody(1<<20))); response.Code != 413 {
			t.Fatalf("oversized status=%d", response.Code)
		}
		if tasks, orders := f.takeReads(); len(tasks) != 0 || len(orders) != 0 {
			t.Fatalf("an oversized request read tasks %+v and orders %+v", tasks, orders)
		}
	})
	t.Run("order/state", func(t *testing.T) {
		f := newRecoveryRefusalFixture(t)
		for _, tc := range []struct {
			ctx   context.Context
			id    string
			known bool
		}{{f.demo, failureOrder, true}, {f.otherCtx, recoverForeignOrder, false}} {
			before := f.order(t, tc.ctx, tc.id)
			if before.State != core.WorkOrderQueued || !before.ExecutionDeadline.IsZero() {
				t.Fatalf("seeded order = %+v", before)
			}
			for _, cause := range causes {
				requireRecoveryAnswer(t, cause.name+", "+tc.id, f.refuseOrder(tc.id, cause), cause, tc.known)
			}
			if _, orders := f.takeReads(); len(orders) != len(causes) || orders[0].id != tc.id {
				t.Fatalf("%s: order reads = %+v", tc.id, orders)
			}
			after := f.order(t, tc.ctx, tc.id)
			if !reflect.DeepEqual(before, after) {
				t.Fatalf("%s: queued state changed:\n%+v\n%+v", tc.id, before, after)
			}
		}
	})
	t.Run("wire", func(t *testing.T) {
		f := newRecoveryRefusalFixture(t)
		for _, path := range []string{recoverTaskPath, recoverOrderPath} {
			for _, cause := range causes {
				response := f.post(path, cause.body())
				requireRecoveryAnswer(t, path+", "+cause.name, response, cause, true)
				// The answer is the earlier one with the status read added.
				want := strings.Replace(cause.textOnly, `"}}`, `","tool":"get_task_status({\"task_id\":\"failure-task\"})","command":"conveyor task status failure-task"}}`, 1)
				if response.Body.String() != want {
					t.Fatalf("%s, %s: body\n%swant\n%s", path, cause.name, response.Body, want)
				}
			}
		}
	})
}

// Every cause of a workspace the caller may not see answers the same bytes
// and headers on REST and the same text on MCP, with no identifier, role, or
// existence signal (req-refusal-next-step AC-1.6; DEC-19).
func TestWorkspaceNotVisibleIsOneAnswer(t *testing.T) {
	direct := httptest.NewRecorder()
	writeWorkspaceNotFound(direct)
	tool := httptest.NewRecorder()
	writeWorkOrderToolError(tool, httptest.NewRequest(http.MethodPost, "/", nil), fmt.Errorf("no binding: %w", errWorkspaceNotVisible))
	if direct.Code != http.StatusNotFound || tool.Code != http.StatusNotFound || direct.Body.String() != tool.Body.String() || !reflect.DeepEqual(direct.Header(), tool.Header()) {
		t.Fatalf("direct %d %v %s, tool %d %v %s", direct.Code, direct.Header(), direct.Body, tool.Code, tool.Header(), tool.Body)
	}
	body, ok := core.ParseRefusalBody(direct.Body.Bytes())
	if !ok || body.Error != workspaceNotFoundCode || body.NextStep.Actor != core.RefusalOperator || body.NextStep.Command != "" || body.NextStep.Tool != "" {
		t.Fatalf("body = %s", direct.Body)
	}
	for _, err := range []error{errWorkspaceNotVisible, fmt.Errorf("capability missing: %w", errWorkspaceNotVisible), fmt.Errorf("authority missing: %w", errWorkspaceNotVisible)} {
		raw, _ := json.Marshal(mcpToolErrorResult("", "tool", err))
		want := `"text":"workspace_not_found: Conveyor cannot open this workspace. This request changed nothing. Next: The operator: Choose a workspace from your workspace list."`
		if !strings.Contains(string(raw), want) || strings.Contains(string(raw), "no binding") || strings.Contains(string(raw), "capability missing") {
			t.Fatalf("MCP answer %s", raw)
		}
	}
	if !errors.Is(fmt.Errorf("x: %w", errWorkspaceNotVisible), errWorkspaceNotVisible) || errors.Is(store.ErrNotFound, errWorkspaceNotVisible) {
		t.Fatal("the visibility sentinel check changed")
	}
}

// logRefusalRow logs one refusal table row as JSON, so a run with -v prints
// every row's code, message, unchanged text, and step for comparison across
// changes.
func logRefusalRow(t *testing.T, name string, body any) {
	t.Helper()
	raw, _ := json.Marshal(body)
	t.Logf("REFUSAL-ROW %s %s", name, raw)
}
