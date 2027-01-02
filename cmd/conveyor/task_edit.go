package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"
)

// defaultTaskEditReason is the reason recorded when the person gives none.
const defaultTaskEditReason = "operator edited task before claim"

// taskEditFlags are the edit flags of `conveyor task edit`.
type taskEditFlags struct {
	title, body, bodyFile, repo, base, reason, requestID string
	requirements, addRequirements, removeRequirements    []string
	designs, addDesigns, removeDesigns                   []string
	asJSON                                               bool
}

// taskEditFieldFlags are the flags that change a field. At least one must be
// set, so a bare command never reaches the server.
var taskEditFieldFlags = []string{
	"title", "body", "body-file", "repo", "base",
	"requirement", "add-requirement", "remove-requirement",
	"design", "add-design", "remove-design",
}

func taskEditCmd() *cobra.Command {
	var flags taskEditFlags
	cmd := &cobra.Command{
		Use:   "edit <task-id> [--title <text>] [--body <text> | --body-file <path|->] [--repo <repo>] [--base <branch>] [--requirement <id>]... [--reason <text>]",
		Short: "Edit a task before work starts",
		Long: "Changes an open task's title, description, repository, base branch, and requirement and design links, " +
			"and records your reason and each change on the task timeline. " +
			"The server refuses the edit, and changes nothing, once an implement, verify, or review work order of the task has been claimed, " +
			"when the task has a pull request, or when the task is closed or merged. " +
			"--requirement and --design replace the whole list. --add-* and --remove-* change one link at a time. " +
			"A repository change without --base takes the repository's configured base branch.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			changed := false
			for _, name := range taskEditFieldFlags {
				if cmd.Flags().Changed(name) {
					changed = true
				}
			}
			if !changed {
				return fmt.Errorf("name at least one field to edit: --%s", strings.Join(taskEditFieldFlags, ", --"))
			}
			payload, err := taskEditPayload(cmd, flags)
			if err != nil {
				return err
			}
			return runTaskEdit(newClient(), cmd.OutOrStdout(), args[0], payload, flags.asJSON)
		},
	}
	f := cmd.Flags()
	f.StringVar(&flags.title, "title", "", "new one-line title")
	f.StringVarP(&flags.body, "body", "m", "", "new description")
	f.StringVar(&flags.bodyFile, "body-file", "", "file holding the new description, or - for standard input")
	f.StringVar(&flags.repo, "repo", "", "new target repository")
	f.StringVar(&flags.base, "base", "", "new base branch")
	f.StringArrayVar(&flags.requirements, "requirement", nil, "requirement the task serves; replaces the whole list (repeatable)")
	f.StringArrayVar(&flags.addRequirements, "add-requirement", nil, "requirement to link (repeatable)")
	f.StringArrayVar(&flags.removeRequirements, "remove-requirement", nil, "requirement to unlink (repeatable)")
	f.StringArrayVar(&flags.designs, "design", nil, "System Design the task links; replaces the whole list (repeatable)")
	f.StringArrayVar(&flags.addDesigns, "add-design", nil, "System Design to link (repeatable)")
	f.StringArrayVar(&flags.removeDesigns, "remove-design", nil, "System Design to unlink (repeatable)")
	f.StringVarP(&flags.reason, "reason", "r", defaultTaskEditReason, "reason recorded with the edit")
	f.StringVar(&flags.requestID, "request-id", "", "retry key; a retry with the same key and inputs returns the first result")
	f.BoolVar(&flags.asJSON, "json", false, "print the server's answer as JSON")
	cmd.MarkFlagsMutuallyExclusive("body", "body-file")
	cmd.MarkFlagsMutuallyExclusive("requirement", "add-requirement")
	cmd.MarkFlagsMutuallyExclusive("requirement", "remove-requirement")
	cmd.MarkFlagsMutuallyExclusive("design", "add-design")
	cmd.MarkFlagsMutuallyExclusive("design", "remove-design")
	return cmd
}

// taskEditPayload builds the request body from the flags the person set. A
// flag left unset is left out, so the server keeps that field.
func taskEditPayload(cmd *cobra.Command, flags taskEditFlags) (map[string]any, error) {
	reason := strings.TrimSpace(flags.reason)
	if reason == "" {
		return nil, fmt.Errorf("--reason must not be blank")
	}
	requestID := strings.TrimSpace(flags.requestID)
	if requestID == "" {
		generated, err := newReviewSeatRequestID()
		if err != nil {
			return nil, err
		}
		requestID = generated
	}
	payload := map[string]any{"request_id": requestID, "reason": reason}
	set := cmd.Flags().Changed
	if set("title") {
		payload["title"] = flags.title
	}
	if set("body") {
		payload["body"] = flags.body
	}
	if set("body-file") {
		body, err := readTaskEditBody(flags.bodyFile, cmd.InOrStdin())
		if err != nil {
			return nil, err
		}
		payload["body"] = body
	}
	if set("repo") {
		payload["repo"] = flags.repo
	}
	if set("base") {
		payload["base_branch"] = flags.base
	}
	for _, list := range []struct {
		flag, field string
		values      []string
	}{
		{"requirement", "requirement_ids", flags.requirements},
		{"add-requirement", "add_requirement_ids", flags.addRequirements},
		{"remove-requirement", "remove_requirement_ids", flags.removeRequirements},
		{"design", "system_design_ids", flags.designs},
		{"add-design", "add_system_design_ids", flags.addDesigns},
		{"remove-design", "remove_system_design_ids", flags.removeDesigns},
	} {
		if set(list.flag) {
			payload[list.field] = slices.Clone(list.values)
		}
	}
	return payload, nil
}

func readTaskEditBody(path string, stdin io.Reader) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", fmt.Errorf("--body-file requires a path or -")
	}
	var data []byte
	var err error
	if path == "-" {
		data, err = io.ReadAll(stdin)
	} else {
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return "", fmt.Errorf("read --body-file: %w", err)
	}
	return string(data), nil
}

func runTaskEdit(c *client, w io.Writer, taskID string, payload map[string]any, asJSON bool) error {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return fmt.Errorf("task ID is required")
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var result struct {
		RequestID    string                     `json:"request_id"`
		Changes      map[string]json.RawMessage `json:"changes"`
		SizeWarnings []string                   `json:"size_warnings"`
	}
	var raw json.RawMessage
	if err = c.do(http.MethodPatch, "/v1/tasks/"+url.PathEscape(taskID), body, &raw); err != nil {
		return err
	}
	if asJSON {
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			return err
		}
		return printTaskJSON(w, value)
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return err
	}
	if len(result.Changes) == 0 {
		_, err = fmt.Fprintf(w, "task %s already has these values; nothing changed (request %s)\n", taskID, result.RequestID)
		return err
	}
	fields := make([]string, 0, len(result.Changes))
	for field := range result.Changes {
		fields = append(fields, field)
	}
	slices.Sort(fields)
	if _, err = fmt.Fprintf(w, "edited task %s: %s (request %s)\n", taskID, strings.Join(fields, ", "), result.RequestID); err != nil {
		return err
	}
	for _, warning := range result.SizeWarnings {
		if _, err = fmt.Fprintln(w, warning); err != nil {
			return err
		}
	}
	return nil
}
