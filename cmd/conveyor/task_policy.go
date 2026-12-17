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
	MaxBounces     *int    `json:"max_bounces,omitempty"`
	RefreshReview  *string `json:"refresh_review,omitempty"`
	ReviewMinSeats *int    `json:"review_min_seats,omitempty"`
	Reason         string  `json:"reason"`
	RequestID      string  `json:"request_id"`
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
