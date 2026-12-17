package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
)

func orderOpsCmd() *cobra.Command {
	asJSON := false
	cmd := &cobra.Command{
		Use:   "ops <order-id>",
		Short: "Inspect verification operations for a work order",
		Long:  "Reads every verification context belonging to the work order, fetches all paginated operations and attempts, joins them by run_id, and prints operation status.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runOrderOps(newClient(), cmd.OutOrStdout(), args[0], asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print operations as JSON")
	return cmd
}

type orderOpsItem struct {
	ID        string          `json:"id"`
	ContextID string          `json:"context_id"`
	RunID     string          `json:"run_id"`
	State     string          `json:"state"`
	At        string          `json:"at"`
	Metadata  json.RawMessage `json:"metadata"`
}

type orderOpsPage struct {
	Items      []orderOpsItem `json:"items"`
	NextCursor string         `json:"next_cursor,omitempty"`
}

type orderOpRow struct {
	OperationID string `json:"operation_id"`
	ContextID   string `json:"context_id"`
	RunID       string `json:"run_id"`
	Subject     string `json:"subject"`
	Step        string `json:"step"`
	Target      string `json:"target"`
	State       string `json:"state"`
	Unresolved  bool   `json:"unresolved"`
}

func runOrderOps(c *client, w io.Writer, orderID string, asJSON bool) error {
	orderID = strings.TrimSpace(orderID)
	if orderID == "" {
		return fmt.Errorf("order ID is required")
	}
	order, found, err := resolveWorkOrder(c, orderID)
	if err != nil {
		return err
	}
	if !found || order.TaskID == "" {
		return fmt.Errorf("work order %s not found", orderID)
	}

	contextIDs, err := listOrderVerificationContexts(c, order.TaskID, orderID)
	if err != nil {
		return err
	}

	rows := make([]orderOpRow, 0)
	for _, contextID := range contextIDs {
		ops, err := listVerificationContextPage(c, order.TaskID, contextID, "operations")
		if err != nil {
			return err
		}
		attempts, err := listVerificationContextPage(c, order.TaskID, contextID, "attempts")
		if err != nil {
			return err
		}
		subjectsByRun := make(map[string]string, len(attempts))
		for _, attempt := range attempts {
			if attempt.RunID != "" {
				subjectsByRun[attempt.RunID] = formatAttemptSubject(attempt)
			}
		}
		for _, op := range ops {
			var meta map[string]string
			_ = json.Unmarshal(op.Metadata, &meta)
			subject := subjectsByRun[op.RunID]
			if subject == "" {
				subject = "-"
			}
			rows = append(rows, orderOpRow{
				OperationID: op.ID,
				ContextID:   contextID,
				RunID:       op.RunID,
				Subject:     subject,
				Step:        meta["step_id"],
				Target:      meta["target"],
				State:       op.State,
				Unresolved:  isUnresolvedOperationState(op.State),
			})
		}
	}

	if asJSON {
		encoded, err := json.MarshalIndent(rows, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(w, string(encoded))
		return err
	}

	if len(rows) == 0 {
		_, err := fmt.Fprintf(w, "no verification operations found for work order %s\n", orderID)
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "OPERATION_ID\tSUBJECT\tSTEP\tTARGET\tSTATE\tUNRESOLVED")
	for _, row := range rows {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%t\n",
			row.OperationID, row.Subject, emptyDash(row.Step), emptyDash(row.Target), row.State, row.Unresolved)
	}
	return tw.Flush()
}

func listOrderVerificationContexts(c *client, taskID, orderID string) ([]string, error) {
	var matching []string
	cursor := ""
	for {
		path := "/v1/tasks/" + url.PathEscape(taskID) + "/verification?limit=50"
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		var page struct {
			Contexts orderOpsPage `json:"contexts"`
		}
		if err := c.doHeaders(http.MethodGet, path, nil, &page, nil); err != nil {
			return nil, err
		}
		for _, item := range page.Contexts.Items {
			var meta map[string]string
			_ = json.Unmarshal(item.Metadata, &meta)
			if meta["work_order_id"] == orderID {
				matching = append(matching, item.ID)
			}
		}
		if page.Contexts.NextCursor == "" {
			break
		}
		cursor = page.Contexts.NextCursor
	}
	return matching, nil
}

func listVerificationContextPage(c *client, taskID, contextID, collection string) ([]orderOpsItem, error) {
	var items []orderOpsItem
	cursor := ""
	for {
		path := fmt.Sprintf("/v1/tasks/%s/verification/contexts/%s/%s?limit=50",
			url.PathEscape(taskID), url.PathEscape(contextID), url.PathEscape(collection))
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		var page orderOpsPage
		if err := c.doHeaders(http.MethodGet, path, nil, &page, nil); err != nil {
			return nil, err
		}
		items = append(items, page.Items...)
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	return items, nil
}

func formatAttemptSubject(attempt orderOpsItem) string {
	var meta map[string]string
	_ = json.Unmarshal(attempt.Metadata, &meta)
	kind := meta["kind"]
	switch kind {
	case "kit":
		if meta["kit_id"] != "" && meta["exercise_id"] != "" {
			return "kit:" + meta["kit_id"] + ":" + meta["exercise_id"]
		}
		if meta["kit_id"] != "" {
			return "kit:" + meta["kit_id"]
		}
	case "obligation":
		if meta["obligation_id"] != "" {
			return "obligation:" + meta["obligation_id"]
		}
	}
	if meta["obligation_id"] != "" {
		return "obligation:" + meta["obligation_id"]
	}
	if kind != "" {
		return kind
	}
	return attempt.RunID
}

func isUnresolvedOperationState(state string) bool {
	switch state {
	case "completed", "applied", "not_applied":
		return false
	default:
		return true
	}
}

func emptyDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}
