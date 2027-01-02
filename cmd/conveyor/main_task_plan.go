package main

// Plan-state filing flags and the two operator plan acts of the CLI
// (component-runtime invariants 40 and 41; req-task-plan-state AC-1.4,
// AC-2.3, AC-3.1, AC-3.2). The server admits, refuses, and replays each act;
// a refusal is a command failure.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// taskIntakePlan carries the plan-state fields `conveyor task new` sends.
// Each field is sent only when its flag was given, so the workspace default
// applies to an omitted plan state.
type taskIntakePlan struct {
	PlanState   string
	Plan        *string
	PlanBase    string
	ApprovePlan bool
	// PausePlan keeps the filed plan waiting for approval.
	PausePlan bool
	// ReviewSeats is the optional minimum review seat count of the plan.
	ReviewSeats *int
}

// planChoice holds the flags that decide how a supplied plan starts and its
// minimum review seat count.
type planChoice struct {
	Approve     bool
	Pause       bool
	ReviewSeats int
}

// reviewSeatsFlag checks --review-seats and returns it, or nil when the flag
// is absent.
func reviewSeatsFlag(flags interface{ Changed(string) bool }, seats int) (*int, error) {
	if !flags.Changed("review-seats") {
		return nil, nil
	}
	if seats < 1 {
		return nil, fmt.Errorf("--review-seats must be a whole number of at least 1")
	}
	return &seats, nil
}

// cliPlanState maps the CLI spelling needed or not-required to the wire
// value needed or not_required.
func cliPlanState(value string) (core.PlanState, error) {
	switch strings.TrimSpace(value) {
	case "needed":
		return core.PlanNeeded, nil
	case "not-required":
		return core.PlanNotRequired, nil
	}
	return "", fmt.Errorf("plan state must be needed or not-required, got %q", value)
}

// readPlanFile reads the plan from path, or from standard input for "-".
func readPlanFile(path string, stdin io.Reader) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", fmt.Errorf("--plan-file requires a path or -")
	}
	var data []byte
	var err error
	if path == "-" {
		data, err = io.ReadAll(stdin)
	} else {
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return "", fmt.Errorf("read plan file: %w", err)
	}
	return string(data), nil
}

// resolveTaskIntakePlan applies the client-side refusals of
// component-runtime invariant 40 before any request: --plan-base or
// --approve-plan without --plan-file, and --plan-state with it.
func resolveTaskIntakePlan(flags interface{ Changed(string) bool }, planState, planFile, planBase string, choice planChoice, stdin io.Reader) (taskIntakePlan, error) {
	var intake taskIntakePlan
	hasPlanFile := flags.Changed("plan-file")
	for _, name := range []string{"plan-base", "approve-plan", "pause-plan", "review-seats"} {
		if !hasPlanFile && flags.Changed(name) {
			return intake, fmt.Errorf("--%s requires --plan-file", name)
		}
	}
	if choice.Approve && choice.Pause {
		return intake, fmt.Errorf("--approve-plan cannot be combined with --pause-plan")
	}
	seats, err := reviewSeatsFlag(flags, choice.ReviewSeats)
	if err != nil {
		return intake, err
	}
	if hasPlanFile && flags.Changed("plan-state") {
		return intake, fmt.Errorf("--plan-state cannot be combined with --plan-file; a filed plan sets the plan state")
	}
	if flags.Changed("plan-state") {
		state, err := cliPlanState(planState)
		if err != nil {
			return intake, err
		}
		intake.PlanState = string(state)
	}
	if hasPlanFile {
		plan, err := readPlanFile(planFile, stdin)
		if err != nil {
			return intake, err
		}
		intake.Plan = &plan
		intake.PlanBase = strings.TrimSpace(planBase)
		intake.ApprovePlan = choice.Approve
		intake.PausePlan = choice.Pause
		intake.ReviewSeats = seats
	}
	return intake, nil
}

// apply adds the given plan-state fields to a task intake payload.
func (p taskIntakePlan) apply(payload map[string]any) {
	if p.PlanState != "" {
		payload["plan_state"] = p.PlanState
	}
	if p.Plan != nil {
		payload["plan"] = *p.Plan
	}
	if p.PlanBase != "" {
		payload["plan_base_commit"] = p.PlanBase
	}
	if p.ApprovePlan {
		payload["plan_approved"] = true
	}
	if p.PausePlan {
		payload["pause_plan"] = true
	}
	if p.ReviewSeats != nil {
		payload["plan_review_seats"] = *p.ReviewSeats
	}
}

// requirePlanActReason refuses a blank --reason of a plan act, so the command
// stops before it reads a plan or sends a request.
func requirePlanActReason(reason string) error {
	if strings.TrimSpace(reason) == "" {
		return fmt.Errorf("--reason is required")
	}
	return nil
}

func taskPlanStateCmd() *cobra.Command {
	var reason string
	cmd := &cobra.Command{
		Use:   "plan-state <task-id> needed|not-required --reason <text>",
		Short: "Set whether a task requires a plan",
		Long: "Sets the task's plan state to needed or not-required and records your reason, which is required. " +
			"The server opens or cancels the task's plan work order to match, keeps every earlier plan version, " +
			"and refuses the change while an implementation work order of the task is claimed.",
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requirePlanActReason(reason); err != nil {
				return err
			}
			requestID, err := newReviewSeatRequestID()
			if err != nil {
				return err
			}
			return runTaskSetPlanState(newClient(), cmd.OutOrStdout(), args[0], args[1], reason, requestID)
		},
	}
	cmd.Flags().StringVarP(&reason, "reason", "r", "", "reason recorded with the change (required)")
	return cmd
}

func runTaskSetPlanState(c *client, w io.Writer, taskID, value, reason, requestID string) error {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return fmt.Errorf("task ID is required")
	}
	state, err := cliPlanState(value)
	if err != nil {
		return err
	}
	body, err := json.Marshal(struct {
		PlanState core.PlanState `json:"plan_state"`
		Reason    string         `json:"reason"`
		RequestID string         `json:"request_id"`
	}{state, reason, requestID})
	if err != nil {
		return err
	}
	var result struct {
		RequestID string `json:"request_id"`
	}
	if err = c.do(http.MethodPost, "/v1/tasks/"+url.PathEscape(taskID)+"/policy", body, &result); err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "set plan_state to %s on task %s (request %s)\n", state, taskID, result.RequestID)
	return err
}

func taskAttachPlanCmd() *cobra.Command {
	var reason, planFile, planBase string
	var pausePlan bool
	var reviewSeats int
	cmd := &cobra.Command{
		Use:   "attach-plan <task-id> --plan-file <path|-> --reason <text> [--plan-base <commit>] [--pause-plan] [--review-seats <n>]",
		Short: "Attach or replace a task's execution plan",
		Long: "Records the plan as the task's next plan version in one step. You need permission to decide gates. " +
			"The plan starts ready in planning completed and the task goes on to implementation, in every decision mode. " +
			"Use --pause-plan to keep the plan waiting for approval at the plan approval gate instead. " +
			"It also records your reason, which is required. " +
			"--review-seats sets a minimum number of reviewers for the plan. It never lowers the reviews the task's risk tier requires. " +
			"The server refuses the act for a closed or merged task, once implement, verify, or review work of the task has been claimed, " +
			"and from a work-order session.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !cmd.Flags().Changed("plan-file") {
				return fmt.Errorf("--plan-file is required")
			}
			if err := requirePlanActReason(reason); err != nil {
				return err
			}
			seats, err := reviewSeatsFlag(cmd.Flags(), reviewSeats)
			if err != nil {
				return err
			}
			plan, err := readPlanFile(planFile, cmd.InOrStdin())
			if err != nil {
				return err
			}
			requestID, err := newReviewSeatRequestID()
			if err != nil {
				return err
			}
			return runTaskAttachPlan(newClient(), cmd.OutOrStdout(), args[0], taskAttachPlanInput{
				Plan: plan, PlanBase: planBase, Reason: reason, RequestID: requestID, Pause: pausePlan, ReviewSeats: seats})
		},
	}
	cmd.Flags().StringVar(&planFile, "plan-file", "", "file holding the execution plan, or - for standard input (required)")
	cmd.Flags().StringVar(&planBase, "plan-base", "", "full commit ID the plan was read against")
	cmd.Flags().StringVarP(&reason, "reason", "r", "", "reason recorded with the act (required)")
	cmd.Flags().BoolVar(&pausePlan, "pause-plan", false, "keep the plan waiting for approval instead of starting it ready")
	cmd.Flags().IntVar(&reviewSeats, "review-seats", 0, "minimum number of reviewers for the plan")
	return cmd
}

// taskAttachPlanInput is one attach-plan request.
type taskAttachPlanInput struct {
	Plan, PlanBase, Reason, RequestID string
	Pause                             bool
	ReviewSeats                       *int
}

func runTaskAttachPlan(c *client, w io.Writer, taskID string, input taskAttachPlanInput) error {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return fmt.Errorf("task ID is required")
	}
	payload := map[string]any{"plan": input.Plan, "reason": input.Reason, "request_id": input.RequestID}
	if base := strings.TrimSpace(input.PlanBase); base != "" {
		payload["base_commit"] = base
	}
	if input.Pause {
		payload["pause_plan"] = true
	}
	if input.ReviewSeats != nil {
		payload["review_seats"] = *input.ReviewSeats
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var result struct {
		RequestID   string `json:"request_id"`
		PlanVersion int    `json:"plan_version"`
		Task        struct {
			PlanState core.PlanState `json:"plan_state"`
		} `json:"task"`
	}
	if err = c.do(http.MethodPost, "/v1/tasks/"+url.PathEscape(taskID)+"/plan", body, &result); err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "attached plan version %d to task %s; plan state is %s (request %s)\n", result.PlanVersion, taskID, result.Task.PlanState, result.RequestID)
	return err
}

func taskPlanRevisionCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "plan-revision",
		Short: "Decide a task's pending plan-revision gate",
	}

	var approveComment string
	approveCmd := &cobra.Command{
		Use:   "approve <task-id>",
		Short: "Approve a pending plan revision",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTaskPlanRevisionApprove(newClient(), cmd.OutOrStdout(), args[0], approveComment)
		},
	}
	approveCmd.Flags().StringVarP(&approveComment, "comment", "m", "", "optional approval comment")

	var declineDirection string
	declineCmd := &cobra.Command{
		Use:   "decline <task-id>",
		Short: "Decline a pending plan revision with operator direction",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTaskPlanRevisionDecline(newClient(), cmd.OutOrStdout(), args[0], declineDirection)
		},
	}
	declineCmd.Flags().StringVarP(&declineDirection, "direction", "m", "", "required direction for the agent")

	rejectCmd := &cobra.Command{
		Use:   "reject <task-id>",
		Short: "Reject a task at the plan-revision gate",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTaskPlanRevisionReject(newClient(), cmd.OutOrStdout(), args[0])
		},
	}

	cmd.AddCommand(approveCmd, declineCmd, rejectCmd)
	return cmd
}

func requirePlanRevisionGate(c *client, taskID string) error {
	task, err := c.getTask(taskID)
	if err != nil {
		return err
	}
	if task.State != core.TaskAwaiting || task.GateKind != core.GateKindPlanRevision {
		return fmt.Errorf("task %s is not at a plan_revision gate (state %s, gate_kind %q)", taskID, task.State, task.GateKind)
	}
	return nil
}

func runTaskPlanRevisionApprove(c *client, w io.Writer, taskID, comment string) error {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return fmt.Errorf("task ID is required")
	}
	if err := requirePlanRevisionGate(c, taskID); err != nil {
		return err
	}
	task, err := c.reviewTask(taskID, core.InterventionRedirect, "plan-revision-approved", comment)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "approved plan revision for task %s (state %s)\n", task.ID, task.State)
	return err
}

func runTaskPlanRevisionDecline(c *client, w io.Writer, taskID, direction string) error {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return fmt.Errorf("task ID is required")
	}
	if strings.TrimSpace(direction) == "" {
		return fmt.Errorf("--direction is required")
	}
	if err := requirePlanRevisionGate(c, taskID); err != nil {
		return err
	}
	task, err := c.reviewTask(taskID, core.InterventionRedirect, "plan-revision-declined", direction)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "declined plan revision for task %s (state %s)\n", task.ID, task.State)
	return err
}

func runTaskPlanRevisionReject(c *client, w io.Writer, taskID string) error {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return fmt.Errorf("task ID is required")
	}
	if err := requirePlanRevisionGate(c, taskID); err != nil {
		return err
	}
	task, err := c.reviewTask(taskID, core.InterventionReject, "plan-revision-rejected", "")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "rejected task %s at plan revision (state %s)\n", task.ID, task.State)
	return err
}
