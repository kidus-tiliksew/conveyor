package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strings"

	"github.com/spf13/cobra"
)

func taskRecoverCmd() *cobra.Command {
	var direction, requestID string
	var disposition orderRecoverDisposition
	asJSON := false
	cmd := &cobra.Command{
		Use:   "recover <task-id>",
		Short: "Recover a stalled, parked, or interrupted task",
		Long: "Posts {request_id, direction, verification} to POST /v1/tasks/{id}/recover. " +
			"The request ID is generated and printed when omitted, and is also sent as X-Request-Id and X-Idempotency-Key.\n\n" +
			"--disposition records one answer for each attempt in the disposition set of a verify order when the task is at verification_disposition.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			flags := cmd.Flags()
			var verification *orderRecoverDisposition
			if flags.Changed("disposition") || flags.Changed("run") || flags.Changed("reason") {
				verification = &disposition
			}
			return runTaskRecover(newClient(), cmd.OutOrStdout(), cmd.ErrOrStderr(), args[0], direction, requestID, verification, asJSON)
		},
	}
	cmd.Flags().StringVar(&direction, "direction", "", "operator direction for the recovered order")
	cmd.Flags().StringVar(&requestID, "request-id", "", "idempotency key (generated when omitted)")
	cmd.Flags().StringVar(&disposition.Default, "disposition", "", "answer for each attempt in the disposition set: applied, not_applied, or unknown")
	cmd.Flags().StringArrayVar(&disposition.Runs, "run", nil, "a different answer for one attempt, as <run-id>=<disposition> (repeatable)")
	cmd.Flags().StringVar(&disposition.Reason, "reason", "", "operator reason for the dispositions (required with --disposition)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the server body verbatim")
	return cmd
}

func runTaskRecover(c *client, w, errW io.Writer, taskID, direction, requestID string, disposition *orderRecoverDisposition, asJSON bool) error {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return fmt.Errorf("task ID is required")
	}
	var verification *orderRecoverVerification
	var set []orderDispositionEntry
	if disposition != nil {
		runs, err := disposition.overrides()
		if err != nil {
			return err
		}
		if set, err = readTaskDispositionSet(c, taskID, ""); err != nil {
			return err
		}
		if verification, err = buildOrderRecoverVerification(set, disposition, runs, "task "+taskID); err != nil {
			return err
		}
	}
	generated := strings.TrimSpace(requestID) == ""
	requestID, err := orderRequestID(requestID)
	if err != nil {
		return err
	}
	if generated && errW != nil {
		fmt.Fprintf(errW, "request_id %s\n", requestID)
	}
	payload := struct {
		Verification *orderRecoverVerification `json:"verification,omitempty"`
		RequestID    string                    `json:"request_id"`
		Direction    string                    `json:"direction,omitempty"`
	}{verification, requestID, direction}
	response, err := orderPost(c, "/v1/tasks/"+url.PathEscape(taskID)+"/recover", requestID, payload)
	if err != nil {
		return err
	}
	human := fmt.Sprintf("recovered task %s (request %s)", taskID, requestID)
	var body struct {
		Status  string `json:"status"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(response, &body); err == nil && body.Status == "healthy" && body.Message != "" {
		human = body.Message
	} else if verification != nil {
		authorization := "recovery:" + requestID
		human += fmt.Sprintf("\nverification authorization %s", authorization)
		for i, entry := range verification.Dispositions {
			human += fmt.Sprintf("\n  run %s: %s (%s)", entry.RunID, entry.Disposition, set[i].Subject)
		}
		human += "\nnext verifier: conveyor kit verify uses these authorizations and needs no flag"
	}
	return writeOrderResult(w, response, asJSON, human)
}

func taskRedispatchCmd() *cobra.Command {
	asJSON := false
	cmd := &cobra.Command{
		Use:   "redispatch <task-id>",
		Short: "Put a parked or queued task back in the queue",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTaskRedispatch(newClient(), cmd.OutOrStdout(), args[0], asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the server body verbatim")
	return cmd
}

func runTaskRedispatch(c *client, w io.Writer, taskID string, asJSON bool) error {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return fmt.Errorf("task ID is required")
	}
	task, err := c.redispatchTask(taskID)
	if err != nil {
		return err
	}
	if asJSON {
		encoded, err := json.MarshalIndent(task, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(w, string(encoded))
		return err
	}
	_, err = fmt.Fprintf(w, "redispatched task %s (state %s, next stage %s)\n", task.ID, task.State, task.NextStage)
	return err
}
