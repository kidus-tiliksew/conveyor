package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/spf13/cobra"
)

type taskPolicyUpdatePayload struct {
	MaxBounces               *int    `json:"max_bounces,omitempty"`
	RefreshReview            *string `json:"refresh_review,omitempty"`
	ReviewMinSeats           *int    `json:"review_min_seats,omitempty"`
	AdvisoryPolishSkipReview *bool   `json:"advisory_polish_skip_review,omitempty"`
	AdvisoryPolishMaxLines   *int    `json:"advisory_polish_max_lines,omitempty"`
	Reason                   string  `json:"reason"`
	RequestID                string  `json:"request_id"`
}

func taskSetMaxBouncesCmd() *cobra.Command {
	var reason string
	var maxBounces int
	cmd := &cobra.Command{
		Use:   "set-max-bounces <task-id> --max-bounces <n> --reason <text>",
		Short: "Change a task's frozen bounce limit",
		Long: "Sets the task's frozen max_bounces policy, with a required operator reason. " +
			"The new limit applies to subsequent bounce checks without changing open orders or rounds.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if maxBounces < 1 {
				return fmt.Errorf("--max-bounces must be at least 1")
			}
			requestID, err := newReviewSeatRequestID()
			if err != nil {
				return err
			}
			return runTaskPolicyUpdate(newClient(), cmd.OutOrStdout(), args[0], taskPolicyUpdatePayload{
				MaxBounces: &maxBounces,
				Reason:     reason,
				RequestID:  requestID,
			}, fmt.Sprintf("max_bounces to %d", maxBounces))
		},
	}
	cmd.Flags().IntVar(&maxBounces, "max-bounces", 0, "maximum review bounces before holding the task (at least 1, required)")
	cmd.Flags().StringVarP(&reason, "reason", "r", "", "operator reason recorded with the change (required)")
	return cmd
}

func taskSetAdvisoryPolishCmd() *cobra.Command {
	var reason string
	var skipReview string
	var maxLines int
	cmd := &cobra.Command{
		Use:   "set-advisory-polish <task-id> [--skip-review on|off] [--max-lines <n>] --reason <text>",
		Short: "Change a task's advisory-polish fast-close policy",
		Long: "Sets the task's frozen advisory_polish_skip_review and/or advisory_polish_max_lines policy, " +
			"with a required operator reason.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			payload := taskPolicyUpdatePayload{Reason: reason}
			var parts []string
			if cmd.Flags().Changed("skip-review") {
				switch strings.ToLower(strings.TrimSpace(skipReview)) {
				case "on", "true":
					v := true
					payload.AdvisoryPolishSkipReview = &v
					parts = append(parts, "advisory_polish_skip_review=true")
				case "off", "false":
					v := false
					payload.AdvisoryPolishSkipReview = &v
					parts = append(parts, "advisory_polish_skip_review=false")
				default:
					return fmt.Errorf("--skip-review must be on or off")
				}
			}
			if cmd.Flags().Changed("max-lines") {
				if maxLines < 1 {
					return fmt.Errorf("--max-lines must be at least 1")
				}
				payload.AdvisoryPolishMaxLines = &maxLines
				parts = append(parts, fmt.Sprintf("advisory_polish_max_lines=%d", maxLines))
			}
			if len(parts) == 0 {
				return fmt.Errorf("at least one of --skip-review or --max-lines is required")
			}
			requestID, err := newReviewSeatRequestID()
			if err != nil {
				return err
			}
			payload.RequestID = requestID
			return runTaskPolicyUpdate(newClient(), cmd.OutOrStdout(), args[0], payload, strings.Join(parts, ", "))
		},
	}
	cmd.Flags().StringVar(&skipReview, "skip-review", "", "enable or disable advisory-polish fast-close (on or off)")
	cmd.Flags().IntVar(&maxLines, "max-lines", 0, "maximum added+removed lines for advisory-polish fast-close (at least 1)")
	cmd.Flags().StringVarP(&reason, "reason", "r", "", "operator reason recorded with the change (required)")
	return cmd
}

func taskSetRefreshReviewCmd() *cobra.Command {
	var reason string
	var full, delta bool
	cmd := &cobra.Command{
		Use:   "set-refresh-review <task-id> --delta|--full --reason <text>",
		Short: "Change what a task's refresh review rounds compare",
		Long: "Sets the task's frozen refresh_review policy, with a required operator reason. " +
			"The new value applies to subsequent refresh review dispatches without mutating in-flight rounds.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if full == delta {
				return fmt.Errorf("exactly one of --delta or --full is required")
			}
			scope := "delta"
			if full {
				scope = "full"
			}
			requestID, err := newReviewSeatRequestID()
			if err != nil {
				return err
			}
			return runTaskPolicyUpdate(newClient(), cmd.OutOrStdout(), args[0], taskPolicyUpdatePayload{
				RefreshReview: &scope,
				Reason:        reason,
				RequestID:     requestID,
			}, fmt.Sprintf("refresh_review to %s", scope))
		},
	}
	cmd.Flags().BoolVar(&delta, "delta", false, "review only the changes since the approved head")
	cmd.Flags().BoolVar(&full, "full", false, "review the whole change on refresh")
	cmd.Flags().StringVarP(&reason, "reason", "r", "", "operator reason recorded with the change (required)")
	return cmd
}

func taskSetReviewMinSeatsCmd() *cobra.Command {
	var reason string
	var seats int
	cmd := &cobra.Command{
		Use:   "set-review-min-seats <task-id> --seats <n> --reason <text>",
		Short: "Change a task's frozen minimum review seat count",
		Long: "Sets the task's frozen review seat minimum, with a required operator reason. " +
			"The new minimum applies to newly opened review rounds without mutating open rounds.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if seats < 1 {
				return fmt.Errorf("--seats must be at least 1")
			}
			requestID, err := newReviewSeatRequestID()
			if err != nil {
				return err
			}
			return runTaskPolicyUpdate(newClient(), cmd.OutOrStdout(), args[0], taskPolicyUpdatePayload{
				ReviewMinSeats: &seats,
				Reason:         reason,
				RequestID:      requestID,
			}, fmt.Sprintf("review_min_seats to %d", seats))
		},
	}
	cmd.Flags().IntVar(&seats, "seats", 0, "minimum review seats for newly opened rounds (at least 1, required)")
	cmd.Flags().StringVarP(&reason, "reason", "r", "", "operator reason recorded with the change (required)")
	return cmd
}

func runTaskPolicyUpdate(c *client, w io.Writer, taskID string, payload taskPolicyUpdatePayload, summary string) error {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return fmt.Errorf("task ID is required")
	}
	if strings.TrimSpace(payload.Reason) == "" {
		return fmt.Errorf("--reason is required")
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var result struct {
		RequestID string `json:"request_id"`
	}
	if err = c.do(http.MethodPost, "/v1/tasks/"+url.PathEscape(taskID)+"/policy", body, &result); err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "set %s on task %s (request %s)\n", summary, taskID, result.RequestID)
	return err
}
