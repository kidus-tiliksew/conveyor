package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// staleClaimText refuses an acknowledgement from a shell that holds a work
// order claim. The server decides who may clear stale context; this check
// stops an agent that runs the command with its person's credential before
// any request leaves.
const staleClaimText = "You cannot clear stale context from a work order session. Nothing changed. A person who may decide gates runs this command outside the session."

// staleRead is the part of a task read that stale context adds.
type staleRead struct {
	StaleContext        *core.StaleContext      `json:"stale_context"`
	StaleContextAtClaim *core.StaleContextClaim `json:"stale_context_at_claim"`
}

func (c *client) getTaskStale(id string) (staleRead, error) {
	var read staleRead
	err := c.do(http.MethodGet, "/v1/tasks/"+id, nil, &read)
	return read, err
}

func (c *client) acknowledgeStaleContext(id, revision string) (core.StaleContextAcknowledgement, error) {
	body, err := json.Marshal(map[string]string{"revision": revision})
	if err != nil {
		return core.StaleContextAcknowledgement{}, err
	}
	var result core.StaleContextAcknowledgement
	err = c.do(http.MethodPost, "/v1/tasks/"+id+"/ack-stale", body, &result)
	return result, err
}

// describeStaleChange is one change in plain words.
func describeStaleChange(change core.StaleContextChange) string {
	label := map[core.StaleContextKind]string{
		core.StaleContextRequirement:  "Requirement",
		core.StaleContextSystemDesign: "System Design",
		core.StaleContextDecision:     "Decision",
	}[change.Kind]
	switch change.Reason {
	case core.StaleContextReasonRetired:
		return fmt.Sprintf("%s %s was retired.", label, change.ID)
	case core.StaleContextReasonSuperseded:
		return fmt.Sprintf("%s %s was replaced by %s.", label, change.ID, change.SupersededBy)
	}
	return fmt.Sprintf("%s %s moved from version %d to version %d.", label, change.ID, change.PinnedVersion, change.CurrentVersion)
}

// staleSummaryLines are the plain lines task show prints for stale context.
func staleSummaryLines(taskID string, read staleRead) []string {
	if read.StaleContext != nil {
		lines := []string{fmt.Sprintf("Stale context: %d saved version(s) changed. Policy: %s.", len(read.StaleContext.Changes), read.StaleContext.Policy)}
		for _, change := range read.StaleContext.Changes {
			lines = append(lines, "  "+describeStaleChange(change))
		}
		return append(lines, "To clear it, a person who may decide gates runs: conveyor task ack-stale "+taskID)
	}
	if read.StaleContextAtClaim != nil {
		lines := []string{fmt.Sprintf("The first claim of %s saw %d changed saved version(s) under the warn policy.", read.StaleContextAtClaim.WorkOrderID, len(read.StaleContextAtClaim.Changes))}
		for _, change := range read.StaleContextAtClaim.Changes {
			lines = append(lines, "  "+describeStaleChange(change))
		}
		return lines
	}
	return nil
}

func taskAckStaleCmd() *cobra.Command {
	var revision string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "ack-stale <task-id>",
		Short: "Accept the changed documents and decisions of a stale task",
		Long:  "Accept the changed documents and decisions of a stale task. The command reads the task, prints each change, and then moves the task's saved versions to the confirmed ones. You need the right to decide gates. You cannot run it from a work order session. When the changes differ from the ones you read, nothing changes and the command says so.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTaskAckStale(newClient(), cmd.OutOrStdout(), args[0], revision, asJSON)
		},
	}
	cmd.Flags().StringVar(&revision, "revision", "", "stale_context revision you read; defaults to the current one")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the server's answer as JSON")
	return cmd
}

func runTaskAckStale(c *client, out io.Writer, taskID, revision string, asJSON bool) error {
	for _, name := range []string{"CONVEYOR_WORK_ORDER_ID", "CONVEYOR_SESSION_ID", "CONVEYOR_CLIENT_TOKEN"} {
		if os.Getenv(name) != "" {
			return errors.New(staleClaimText)
		}
	}
	read, err := c.getTaskStale(taskID)
	if err != nil {
		return err
	}
	if read.StaleContext == nil && strings.TrimSpace(revision) == "" {
		if asJSON {
			return printTaskJSON(out, core.StaleContextAcknowledgement{TaskID: taskID, Cleared: []core.StaleContextChange{}})
		}
		_, err = fmt.Fprintf(out, "Task %s has no stale context. Nothing changed.\n", taskID)
		return err
	}
	if strings.TrimSpace(revision) == "" {
		revision = read.StaleContext.Revision
	}
	if !asJSON && read.StaleContext != nil {
		fmt.Fprintf(out, "Task %s has %d changed saved version(s):\n", taskID, len(read.StaleContext.Changes))
		for _, change := range read.StaleContext.Changes {
			fmt.Fprintln(out, "  "+describeStaleChange(change))
		}
	}
	result, err := c.acknowledgeStaleContext(taskID, revision)
	if err != nil {
		return err
	}
	if asJSON {
		return printTaskJSON(out, result)
	}
	if !result.Changed {
		_, err = fmt.Fprintf(out, "Task %s has no stale context. Nothing changed.\n", taskID)
		return err
	}
	_, err = fmt.Fprintf(out, "Task %s now uses the confirmed versions. Stale context is clear.\n", taskID)
	return err
}
