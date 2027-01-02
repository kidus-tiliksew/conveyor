package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// blankReasonMessage answers a policy change or a plan attach that gives no
// reason. The route refuses before it looks up the request ID, so nothing is
// recorded.
const blankReasonMessage = "A nonblank reason is required. Nothing changed. Send the request again with a reason."

// attachTaskPlan is POST /v1/tasks/{id}/plan under operate_gates. Its strict
// body is {plan, base_commit, reason, request_id, pause_plan, review_seats}:
// base_commit, pause_plan, and review_seats are optional and reason is
// nonblank. The plan passes the content rules of a submitted plan and
// base_commit is a full commit ID, as at intake; each refusal answers 400 and
// records nothing. A request tied to a work-order claim answers 403. The
// backend refuses a terminal task and a task whose implement, verify, or
// review work was ever claimed with 409. Otherwise it records the next plan
// version in one transaction: ready in planning completed, or waiting at plan
// approval when pause_plan is true.
func (s *Server) attachTaskPlan(w http.ResponseWriter, r *http.Request) {
	body, err := readBoundedBody(w, r, taskCreateBodyLimit)
	if errors.Is(err, errBodyTooLarge) {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": err.Error()})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	// A claim marker is judged before the strict decoder, so a work-order
	// session gets the person_required answer, not a field refusal.
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(body, &fields)
	if marker := requestClaimMarker(r); marker != "" || fieldsClaimMarker(fields) != "" {
		writePlanActError(w, r, planClaimRefusal("attach a plan"))
		return
	}
	var input struct {
		Plan        *string         `json:"plan"`
		BaseCommit  *string         `json:"base_commit"`
		Reason      string          `json:"reason"`
		RequestID   string          `json:"request_id"`
		PausePlan   *bool           `json:"pause_plan"`
		ReviewSeats json.RawMessage `json:"review_seats"`
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "expected one plan object"})
		return
	}
	attach := planAttachInput{TaskID: chi.URLParam(r, "id"), RequestID: input.RequestID, Reason: input.Reason, Plan: input.Plan, BaseCommit: input.BaseCommit}
	if input.PausePlan != nil {
		attach.Pause = *input.PausePlan
	} else if raw, present := fields["pause_plan"]; present && string(bytes.TrimSpace(raw)) == "null" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "pause_plan must be true or false"})
		return
	}
	if len(input.ReviewSeats) > 0 {
		seats, ok := attachReviewSeats(input.ReviewSeats)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": attachReviewSeatsMessage})
			return
		}
		attach.ReviewSeats = &seats
	}
	r, releaseRouting := s.holdRouting(r)
	defer releaseRouting()
	result, err := s.attachPlanRecord(r.Context(), attach)
	if err != nil {
		writePlanActError(w, r, err)
		return
	}
	// The attach committed and its lock is released: attaching a plan is
	// the person's participation in the task (req-operator-notifications
	// AC-5.4).
	s.participate(r.Context(), "", attach.TaskID)
	s.writeRedactedTaskJSON(w, r, http.StatusOK, result)
}

// writePlanActError answers a refused or failed plan act.
func writePlanActError(w http.ResponseWriter, r *http.Request, err error) {
	var refusal *planActError
	if errors.As(err, &refusal) {
		body := map[string]string{"error": refusal.Message}
		if refusal.Code != "" {
			body = map[string]string{"error": refusal.Code, "message": refusal.Message}
		}
		writeJSON(w, refusal.Status, body)
		return
	}
	if !isOperationRefusal(err) {
		writeStoreFailure(w, r, err)
		return
	}
	status := http.StatusBadRequest
	switch {
	case errors.Is(err, store.ErrSetupChangeConflict):
		status = http.StatusConflict
	case errors.Is(err, store.ErrNotFound):
		status = http.StatusNotFound
	}
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

// planAttachInput is one attach request as REST and MCP read it.
type planAttachInput struct {
	TaskID      string
	RequestID   string
	Reason      string
	Plan        *string
	BaseCommit  *string
	Pause       bool
	ReviewSeats *int
}

// planActError is a plan act refusal that records nothing.
type planActError struct {
	Status  int
	Code    string
	Message string
}

func (e *planActError) Error() string {
	if e.Code == "" {
		return e.Message
	}
	return e.Code + ": " + e.Message
}

const attachReviewSeatsMessage = "review_seats must be an integer from 1 to 2147483647"

// attachReviewSeats reads a review seat literal exactly, so 2.5 or 1e400 is
// refused rather than rounded.
func attachReviewSeats(raw json.RawMessage) (int, bool) {
	value, err := submitReviewSeatsValue(raw)
	if err != nil {
		return 0, false
	}
	number, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	return exactReviewSeats(string(number))
}

// planClaimRefusal answers a plan act from a work-order session. Only a
// person outside a claim attaches or approves a plan.
func planClaimRefusal(act string) *planActError {
	return &planActError{Status: http.StatusForbidden, Code: planActPersonRequired,
		Message: "A work-order session cannot " + act + ". Nothing changed. Ask a person who may decide gates to do it outside a work-order claim."}
}

// planActPersonRequired is the code of a plan act refused for a work-order
// session.
const planActPersonRequired = "person_required"

// claimMarkerFields name the request fields that tie a call to a work-order
// claim.
var claimMarkerFields = []string{"work_order_id", "session_id", "client_token"}

// requestClaimMarker names the part of a REST request that ties it to a
// work-order claim: the client token header or a claim field in the query. A
// query that cannot be read counts, so a broken query is never ignored.
func requestClaimMarker(r *http.Request) string {
	if len(r.Header.Values("X-Conveyor-Client-Token")) > 0 {
		return "X-Conveyor-Client-Token"
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return "query"
	}
	for name := range query {
		for _, field := range claimMarkerFields {
			if strings.EqualFold(name, field) {
				return name
			}
		}
	}
	return ""
}

// fieldsClaimMarker names a claim field of a JSON request object.
func fieldsClaimMarker(fields map[string]json.RawMessage) string {
	for name := range fields {
		for _, field := range claimMarkerFields {
			if strings.EqualFold(name, field) {
				return name
			}
		}
	}
	return ""
}

// argsClaimMarker names a claim argument of an MCP tool call.
func argsClaimMarker(args map[string]any) string {
	for name := range args {
		for _, field := range claimMarkerFields {
			if strings.EqualFold(name, field) {
				return name
			}
		}
	}
	return ""
}

// attachPlanRecord is the one attach path of REST and MCP. It applies the
// plan content rules and the task's frozen review seat minimum, then runs the
// store's atomic act.
func (s *Server) attachPlanRecord(ctx context.Context, input planAttachInput) (store.AttachPlanResult, error) {
	invalid := func(message string) error {
		return &planActError{Status: http.StatusBadRequest, Message: message}
	}
	if strings.TrimSpace(input.RequestID) == "" {
		return store.AttachPlanResult{}, invalid("nonblank request_id is required")
	}
	if input.Plan == nil || strings.TrimSpace(*input.Plan) == "" {
		return store.AttachPlanResult{}, invalid("plan is required")
	}
	if _, err := pipeline.ParsePlan(*input.Plan, nil); err != nil {
		return store.AttachPlanResult{}, invalid("invalid plan: " + err.Error())
	}
	request := store.AttachPlanRequest{TaskID: input.TaskID, RequestID: input.RequestID, Reason: input.Reason, Plan: *input.Plan,
		Pause: input.Pause, ReviewSeats: input.ReviewSeats}
	if input.BaseCommit != nil {
		if !core.ValidPlanBaseCommit(*input.BaseCommit) {
			return store.AttachPlanResult{}, invalid("base_commit must be a full commit ID of 40 lowercase hex characters")
		}
		request.BaseCommit = *input.BaseCommit
	}
	// The reason comes last among the body checks, so a request that an earlier
	// check refuses keeps the answer it had before a reason was required.
	if strings.TrimSpace(input.Reason) == "" {
		return store.AttachPlanResult{}, invalid(blankReasonMessage)
	}
	if input.ReviewSeats != nil {
		if err := s.checkAttachReviewSeats(ctx, input.TaskID, *input.ReviewSeats); err != nil {
			return store.AttachPlanResult{}, err
		}
	}
	return s.attachPlan(ctx, request)
}

// checkAttachReviewSeats refuses a seat count below the task's frozen
// minimum, as submit_plan and intake do. The count is only ever a floor: at
// review the seat count is the largest of it, the minimum, and the agent
// reviews the risk tier requires.
func (s *Server) checkAttachReviewSeats(ctx context.Context, taskID string, seats int) error {
	task, err := s.Store.GetTask(ctx, taskID)
	if err != nil {
		return err
	}
	var current *config.Config
	if s.ConfigProvider != nil {
		if current, err = s.ConfigProvider(ctx); err != nil {
			return err
		}
	}
	err = dispatch.CheckPlanReviewSeats(current, task, &seats)
	var below *dispatch.PlanReviewSeatsBelowMinimumError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &below):
		return &planActError{Status: http.StatusBadRequest, Code: planReviewSeatsBelowMinimum,
			Message: fmt.Sprintf("review_seats %d is below the task's minimum review seat count %d", below.ReviewSeats, below.MinimumSeatCount)}
	}
	return &planActError{Status: http.StatusBadRequest, Message: err.Error()}
}

// attachPlan runs the attach under the task side-effect lock and the
// frozen-policy exception span the /policy route shares, so a claim, a
// policy change, and the attach serialize on the task
// (component-task-lifecycle invariant 44). No tier rule applies to the plan
// (component-risk-review invariant 8). The command creates a paused
// version's risk order in its own transaction (req-risk-based-review
// AC-4.7).
func (s *Server) attachPlan(ctx context.Context, request store.AttachPlanRequest) (store.AttachPlanResult, error) {
	var result store.AttachPlanResult
	err := s.Store.WithTaskSideEffectLock(ctx, request.TaskID, func(ctx context.Context) error {
		var attachErr error
		result, attachErr = taskops.ExecuteSetupChange(ctx, s.Store, request.TaskID, func(lease taskops.TaskLease) (store.AttachPlanResult, error) {
			return s.Store.AttachTaskPlanCommand(ctx, lease, request)
		})
		return attachErr
	})
	return result, err
}

// attachTaskPlanArgs are the arguments attach_task_plan accepts.
var attachTaskPlanArgs = []string{"workspace_id", "task_id", "request_id", "reason", "plan", "base_commit", pausePlanField, reviewSeatsField}

// callMCPAttachTaskPlan is the attach_task_plan tool. It reads its arguments
// strictly and runs the REST route's attach path. The caller has refused a
// call that names a work-order claim.
func (s *Server) callMCPAttachTaskPlan(ctx context.Context, args map[string]any) (any, error) {
	for name := range args {
		if !contains(attachTaskPlanArgs, name) {
			return nil, invalidToolArgument(fmt.Errorf("unknown attach_task_plan argument %s", name))
		}
	}
	text := func(name string, required bool) (*string, error) {
		value, present := args[name]
		if !present || (value == nil && !required) {
			return nil, nil
		}
		typed, ok := value.(string)
		if !ok {
			return nil, invalidToolArgument(fmt.Errorf("%s must be a string", name))
		}
		return &typed, nil
	}
	input := planAttachInput{}
	for _, field := range []struct {
		name   string
		target *string
	}{{"task_id", &input.TaskID}, {"request_id", &input.RequestID}, {"reason", &input.Reason}} {
		value, err := text(field.name, true)
		if err != nil {
			return nil, err
		}
		if value != nil {
			*field.target = *value
		}
	}
	if strings.TrimSpace(input.TaskID) == "" {
		return nil, invalidToolArgument(errors.New("task_id is required"))
	}
	var err error
	if input.Plan, err = text("plan", true); err != nil {
		return nil, err
	}
	if input.BaseCommit, err = text("base_commit", false); err != nil {
		return nil, err
	}
	if value, present := args[pausePlanField]; present {
		typed, ok := value.(bool)
		if !ok {
			return nil, invalidToolArgument(fmt.Errorf("%s must be true or false", pausePlanField))
		}
		input.Pause = typed
	}
	if value, present := args[reviewSeatsField]; present {
		number, ok := value.(json.Number)
		seats := 0
		if ok {
			seats, ok = exactReviewSeats(string(number))
		}
		if !ok {
			return nil, invalidToolArgument(errors.New(attachReviewSeatsMessage))
		}
		input.ReviewSeats = &seats
	}
	result, err := s.attachPlanRecord(ctx, input)
	if err != nil {
		var refusal *planActError
		if errors.As(err, &refusal) {
			if refusal.Code != "" {
				return nil, refusal
			}
			return nil, invalidToolArgument(errors.New(refusal.Message))
		}
		return nil, err
	}
	s.participate(ctx, "", input.TaskID)
	redactor, err := s.requestRedactor(ctx)
	if err != nil {
		return nil, err
	}
	return redactedJSON(result, redactor)
}
