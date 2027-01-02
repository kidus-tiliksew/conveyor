package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

const (
	// invalidPlanIntake answers each 400 of component-plan-state invariant 2.
	invalidPlanIntake = "invalid_plan_intake"
	// planApprovalForbidden answers plan_approved true from a credential whose
	// owner lacks operate_gates (component-plan-state invariant 2;
	// component-http-api invariant 12).
	planApprovalForbidden = "plan_approval_forbidden"
)

// intakePlanFieldNames are the intake plan fields of component-plan-state's
// public surfaces, in the order a refusal names them.
var intakePlanFieldNames = []string{"plan_state", "plan", "plan_base_commit", "plan_approved", pausePlanField, planReviewSeatsField, reviewSeatsField}

// pausePlanField asks a supplied plan to wait for approval.
const pausePlanField = "pause_plan"

const (
	// planReviewSeatsField names the plan's review seat count at intake, and
	// reviewSeatsField is its alias (req-task-plan-state AC-2.7).
	planReviewSeatsField = "plan_review_seats"
	reviewSeatsField     = "review_seats"
	// planReviewSeatsBelowMinimum answers a count below the task's frozen
	// minimum, the code submit_plan answers (req-review-gates-evidence
	// AC-2.8).
	planReviewSeatsBelowMinimum = "review_seats_below_minimum"
)

// intakePlanInput carries the plan fields a request supplied. A field a JSON
// body supplied with the wrong type, null included, is kept as a refusal so
// the route answers it before the idempotency lookup.
type intakePlanInput struct {
	PlanState      *string
	Plan           *string
	PlanBaseCommit *string
	PlanApproved   *bool
	// PausePlan true asks the plan to wait at plan approval.
	PausePlan *bool
	// ReviewSeats is the one count plan_review_seats and its alias
	// review_seats state (req-task-plan-state AC-2.7).
	ReviewSeats *int
	typeErr     string
}

// supplied reports whether the request carried any intake plan field.
func (p intakePlanInput) supplied() bool {
	return p.PlanState != nil || p.Plan != nil || p.PlanBaseCommit != nil || p.PlanApproved != nil || p.PausePlan != nil || p.ReviewSeats != nil || p.typeErr != ""
}

// decodeIntakePlanFields reads the plan fields from a task request object.
// Field names match case-insensitively, as encoding/json matches the other
// intake fields. A plan field supplied under two spellings, such as
// plan_state and PLAN_STATE, is refused, so identical requests always
// resolve the same way.
func decodeIntakePlanFields(fields map[string]json.RawMessage) intakePlanInput {
	var input intakePlanInput
	spellings := map[string]int{}
	for name := range fields {
		spellings[strings.ToLower(name)]++
	}
	for _, field := range intakePlanFieldNames {
		if spellings[field] > 1 {
			input.recordTypeErr(field + " is supplied more than once")
			return input
		}
	}
	for name, raw := range fields {
		field := strings.ToLower(name)
		switch field {
		case "plan_state", "plan", "plan_base_commit":
			var value *string
			if err := json.Unmarshal(raw, &value); err != nil || value == nil {
				input.recordTypeErr(field + " must be a string")
				continue
			}
			switch field {
			case "plan_state":
				input.PlanState = value
			case "plan":
				input.Plan = value
			default:
				input.PlanBaseCommit = value
			}
		case "plan_approved", pausePlanField:
			var value *bool
			if err := json.Unmarshal(raw, &value); err != nil || value == nil {
				input.recordTypeErr(field + " must be a boolean")
				continue
			}
			if field == pausePlanField {
				input.PausePlan = value
			} else {
				input.PlanApproved = value
			}
		}
	}
	for _, name := range []string{planReviewSeatsField, reviewSeatsField} {
		for field, raw := range fields {
			if !strings.EqualFold(field, name) {
				continue
			}
			value, err := submitReviewSeatsValue(raw)
			if err != nil {
				value = nil
			}
			input.addReviewSeats(name, value)
		}
	}
	return input
}

// addReviewSeats reads one supplied seat field. value must be a json.Number,
// so the literal is judged before any rounding. A value that is not an
// integer in range and a value that disagrees with the other field are kept
// as a refusal (req-task-plan-state AC-2.7).
func (p *intakePlanInput) addReviewSeats(field string, value any) {
	number, ok := value.(json.Number)
	seats := 0
	if ok {
		seats, ok = exactReviewSeats(string(number))
	}
	if !ok {
		p.recordTypeErr(fmt.Sprintf("%s must be an integer from 1 to %d", field, maxReviewSeats))
		return
	}
	if p.ReviewSeats != nil && *p.ReviewSeats != seats {
		p.recordTypeErr(fmt.Sprintf("%s %d disagrees with %s %d. Send only %s", planReviewSeatsField, *p.ReviewSeats, reviewSeatsField, seats, planReviewSeatsField))
		return
	}
	p.ReviewSeats = &seats
}

func (p *intakePlanInput) recordTypeErr(message string) {
	if p.typeErr == "" {
		p.typeErr = message
	}
}

func planIntakeError(format string, args ...any) *taskCreateError {
	return &taskCreateError{Status: http.StatusBadRequest, Code: invalidPlanIntake, Message: fmt.Sprintf(format, args...)}
}

// validateIntakePlan applies component-plan-state invariant 2's refusals, each
// answering 400 with nothing recorded, and returns the plan-state request
// that ResolveIntakePlanState resolves together with any intake plan
// (req-task-plan-state AC-2.2, AC-2.5, AC-2.6; DEC-125(6)).
func validateIntakePlan(req createTaskReq) (store.PlanStateRequest, *core.IntakePlan, *taskCreateError) {
	input := req.plan
	request := store.PlanStateRequest{SpecApproval: req.SpecApproval, Level: req.Level}
	if input.typeErr != "" {
		return request, nil, planIntakeError("%s", input.typeErr)
	}
	if input.PlanState != nil {
		state := core.PlanState(strings.TrimSpace(*input.PlanState))
		if state != core.PlanNeeded && state != core.PlanNotRequired {
			return request, nil, planIntakeError("plan_state must be %s or %s at intake; file a plan to reach %s", core.PlanNeeded, core.PlanNotRequired, core.PlanAwaitingApproval)
		}
		request.PlanState = &state
	}
	if input.Plan == nil {
		if input.PlanBaseCommit != nil {
			return request, nil, planIntakeError("plan_base_commit requires plan")
		}
		if input.PlanApproved != nil {
			return request, nil, planIntakeError("plan_approved requires plan")
		}
		if input.PausePlan != nil {
			return request, nil, planIntakeError("%s requires plan", pausePlanField)
		}
		if input.ReviewSeats != nil {
			return request, nil, planIntakeError("%s requires plan", planReviewSeatsField)
		}
		if request.PlanState != nil && req.SpecApproval != nil && store.PlanStateFromSpecApproval(*req.SpecApproval) != *request.PlanState {
			return request, nil, planIntakeError("spec_approval %t disagrees with plan_state %s; send only plan_state", *req.SpecApproval, *request.PlanState)
		}
		return request, nil, nil
	}
	if request.PlanState != nil {
		return request, nil, planIntakeError("plan_state must be omitted with plan; a filed plan sets the plan state")
	}
	if req.SpecApproval != nil && !*req.SpecApproval {
		return request, nil, planIntakeError("spec_approval false disagrees with plan; a filed plan needs approval")
	}
	if _, err := pipeline.ParsePlan(*input.Plan, nil); err != nil {
		return request, nil, planIntakeError("invalid plan: %v", err)
	}
	plan := &core.IntakePlan{Content: strings.TrimSpace(*input.Plan)}
	if input.PlanBaseCommit != nil {
		if !core.ValidPlanBaseCommit(*input.PlanBaseCommit) {
			return request, nil, planIntakeError("plan_base_commit must be a full commit ID of 40 lowercase hex characters")
		}
		plan.BaseCommit = *input.PlanBaseCommit
	}
	// plan_approved false is an explicit pause and true an explicit approval
	// request; pause_plan must not contradict either.
	plan.Intent = core.IntakePlanIntentDefault
	if input.PlanApproved != nil {
		plan.Intent = core.IntakePlanIntentPause
		if *input.PlanApproved {
			plan.Intent = core.IntakePlanIntentApprove
		}
	}
	if input.PausePlan != nil {
		pause := *input.PausePlan
		switch {
		case pause && plan.Intent == core.IntakePlanIntentApprove:
			return request, nil, planIntakeError("%s true disagrees with plan_approved true; send only one", pausePlanField)
		case !pause && plan.Intent == core.IntakePlanIntentPause:
			return request, nil, planIntakeError("%s false disagrees with plan_approved false; send only one", pausePlanField)
		case pause:
			plan.Intent = core.IntakePlanIntentPause
		}
	}
	plan.Approved = plan.Intent == core.IntakePlanIntentApprove
	if input.ReviewSeats != nil {
		seats := *input.ReviewSeats
		plan.ReviewSeats = &seats
	}
	request.HasPlan, request.PlanApproved = true, plan.Approved
	return request, plan, nil
}

// checkIntakePlanReviewSeats refuses a filed seat count below the minimum that
// setup, the policy the task will freeze, gives the task. submit_plan applies
// the same check. It runs after the idempotency lookup, so a later policy edit
// never refuses a matching retry (req-task-plan-state AC-2.7;
// req-review-gates-evidence AC-2.8).
func checkIntakePlanReviewSeats(current *config.Config, setup config.PolicyContract, plan *core.IntakePlan) *taskCreateError {
	if plan == nil {
		return nil
	}
	err := dispatch.CheckPlanReviewSeats(current, core.Task{SetupContract: setup}, plan.ReviewSeats)
	var below *dispatch.PlanReviewSeatsBelowMinimumError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &below):
		return &taskCreateError{Status: http.StatusBadRequest, Code: planReviewSeatsBelowMinimum,
			Message: fmt.Sprintf("%s %d is below the task's minimum review seat count %d", planReviewSeatsField, below.ReviewSeats, below.MinimumSeatCount)}
	}
	return planIntakeError("%v", err)
}

// sameSeatCount compares two optional seat counts by value.
func sameSeatCount(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// authorizeIntakePlanApproval judges plan_approved true after admission, from
// the same live binding the route admitted, against operate_gates. A caller
// lacking it gets 403 with nothing recorded; the route has already admitted
// the caller to the workspace, so the answer reveals no existence
// (component-http-api invariant 12; component-plan-state invariant 2;
// req-task-plan-state AC-2.3).
func (s *Server) authorizeIntakePlanApproval(ctx context.Context) error {
	credential, ok := store.CredentialFromContext(ctx)
	if !ok || credential.Kind != core.CredentialUser {
		return &taskCreateError{Status: http.StatusForbidden, Code: planApprovalForbidden, Message: "plan_approved true requires a person's credential holding operate_gates"}
	}
	allowed, err := s.mayDecideGates(ctx)
	if err != nil {
		return err
	}
	if !allowed {
		return &taskCreateError{Status: http.StatusForbidden, Code: planApprovalForbidden, Message: "plan_approved true requires the operate_gates capability"}
	}
	return nil
}

// mayDecideGates reports whether the request's person holds operate_gates,
// from the live binding the route admitted. A missing permission answers
// false, and only a failed lookup answers an error, so a filer without the
// permission gets a waiting plan rather than a failure.
func (s *Server) mayDecideGates(ctx context.Context) (bool, error) {
	credential, ok := store.CredentialFromContext(ctx)
	if !ok || credential.Kind != core.CredentialUser {
		return false, nil
	}
	allowed := true
	var err error
	if workspaceID, scoped := store.WorkspaceFromContext(ctx); scoped && s.Workspaces != nil {
		if s.Memberships == nil {
			allowed = false
		} else {
			allowed, err = s.Memberships.AuthorizeWorkspace(ctx, credential.OwnerUserID, workspaceID, core.CapabilityOperateGates)
		}
	} else if s.Credentials != nil && s.Memberships != nil {
		allowed, err = s.Memberships.AuthorizeDeployment(ctx, credential.OwnerUserID, core.CapabilityOperateGates)
	} else {
		// Memory-only deployments admit the configured operator token, as
		// requireMutationCapability does.
		allowed = credential.Scope == core.CredentialScopeOperator
	}
	if err != nil {
		log.Printf("httpapi: authorize intake plan approval: request_id=%q error=%q", loggedHTTPContextRequestID(ctx), redactedErrorLogText(err))
		return false, err
	}
	return allowed, nil
}

// sameIntakePlan compares a keyed retry's plan fields with the values the
// task was created with: the plan state task.created recorded and plan
// version 1 when intake filed one (component-task-lifecycle invariant 17).
func sameIntakePlan(req createTaskReq, intake taskIntakeRecord) bool {
	resolved, plan, refusal := validateIntakePlan(req)
	if refusal != nil {
		return false
	}
	if plan == nil {
		if intake.PlanVersion != nil {
			return false
		}
		if resolved.PlanState == nil && resolved.SpecApproval == nil && resolved.Level == "" {
			return true
		}
		return intake.PlanState == store.ResolveIntakePlanState(resolved, "")
	}
	if intake.PlanVersion == nil || intake.PlanVersion.Origin != core.PlanOriginIntake {
		return false
	}
	baseCommit := ""
	if intake.PlanVersion.BaseCommit != nil {
		baseCommit = *intake.PlanVersion.BaseCommit
	}
	if intake.PlanVersion.Content != plan.Content || baseCommit != plan.BaseCommit || !sameSeatCount(intake.PlanVersion.ReviewSeats, plan.ReviewSeats) {
		return false
	}
	// A task filed since the choice was recorded compares the choice itself,
	// because an omitted choice resolved from the filer's permission then,
	// which may have changed since. An older task compares the state, as an
	// omitted choice always waited then.
	if intake.PlanIntent != "" {
		return intake.PlanIntent == plan.Intent
	}
	return intake.PlanState == store.ResolveIntakePlanState(resolved, "")
}
