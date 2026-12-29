package main

// `conveyor crate` commands (component-crates invariant 15; req-crates
// AC-6.3). Each command calls the one route that holds its rule and adds no
// rule of its own. The server validates every field, state, and membership
// act. --json prints the route's response body as the server sent it.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
)

// crateRow is the crate row of component-crates Public surfaces as the
// commands print it.
type crateRow struct {
	ID              string  `json:"id"`
	Name            string  `json:"name"`
	TargetDate      *string `json:"target_date"`
	Branch          *string `json:"branch"`
	State           string  `json:"state"`
	Shipped         bool    `json:"shipped"`
	OpenTaskCount   int     `json:"open_task_count"`
	MergedTaskCount int     `json:"merged_task_count"`
	TotalTaskCount  int     `json:"total_task_count"`
	// ConsolidationTaskID names the task that decides shipped when it is set
	// (req-crates AC-5.2).
	ConsolidationTaskID *string  `json:"consolidation_task_id"`
	RequirementIDs      []string `json:"requirement_ids"`
}

// crateDetail is the crate read of GET /v1/crates/{id}.
type crateDetail struct {
	crateRow
	Requirements []struct {
		ID        string `json:"id"`
		Title     string `json:"title"`
		TaskCount int    `json:"task_count"`
	} `json:"requirements"`
	UndeclaredRequirements []struct {
		ID        string `json:"id"`
		Title     string `json:"title"`
		TaskCount int    `json:"task_count"`
	} `json:"undeclared_requirements"`
	Tasks []struct {
		ID         string `json:"id"`
		Title      string `json:"title"`
		State      string `json:"state"`
		NextAction struct {
			Label string `json:"label"`
		} `json:"next_action"`
	} `json:"tasks"`
}

// crateTaskRow is the task a membership act returns, with its crate.
type crateTaskRow struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Crate *struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"crate"`
}

func crateCmd() *cobra.Command { return crateCmdWith(newClient) }

// crateCmdWith builds the command group over the client that connect
// returns, so tests can point it at a test server.
func crateCmdWith(connect func() *client) *cobra.Command {
	command := &cobra.Command{Use: "crate", Short: "List, read, create, and edit crates, and add or remove tasks", SilenceUsage: true, SilenceErrors: true}
	var asJSON bool
	command.PersistentFlags().BoolVar(&asJSON, "json", false, "print the server's response body, or one array of every row when list reads more than one page")

	var state string
	list := &cobra.Command{Use: "list", Short: "List every crate of the workspace in one state", Args: cobra.NoArgs,
		Long: "List every crate of the workspace in one state. The command reads all pages of the list before it prints. A failed page prints nothing.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			path := "/v1/crates"
			if cmd.Flags().Changed("state") {
				path += "?" + url.Values{"state": {state}}.Encode()
			}
			body, err := readCratePages(connect(), path)
			if err != nil {
				return err
			}
			return printCrateList(cmd.OutOrStdout(), body, asJSON)
		},
	}
	list.Flags().StringVar(&state, "state", "open", "crates to list: open, closed, or all")

	show := &cobra.Command{Use: "show <crate-id>", Short: "Show one crate with its requirements and tasks", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			body, err := crateRequest(connect(), http.MethodGet, "/v1/crates/"+url.PathEscape(args[0]), nil)
			if err != nil {
				return err
			}
			return printCrateDetail(cmd.OutOrStdout(), body, asJSON)
		},
	}

	var name, targetDate, branch string
	var requirements []string
	var noBranch bool
	create := &cobra.Command{Use: "create", Short: "Create an open crate", Args: cobra.NoArgs,
		Long: "Create an open crate. --branch sets the crate branch. --no-branch creates the crate with no branch. Do not set both flags. When you set neither flag and the workspace setting auto_crate_branch is on, the server makes a crate/<name> branch.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			fields := map[string]any{"name": name}
			// Neither flag omits branch, so the server applies
			// auto_crate_branch. --no-branch sends null (req-crates AC-7.6;
			// component-crates invariant 43).
			crateEditFields(cmd, fields, targetDate, requirements, branch, noBranch)
			body, err := crateRequest(connect(), http.MethodPost, "/v1/crates", fields)
			if err != nil {
				return err
			}
			return printCrateRow(cmd.OutOrStdout(), body, asJSON, "Created crate")
		},
	}
	create.Flags().StringVar(&name, "name", "", "crate name, 1 to 120 characters")
	create.Flags().StringVar(&targetDate, "target-date", "", "target date, written YYYY-MM-DD")
	create.Flags().StringVar(&branch, "branch", "", "crate branch")
	create.Flags().BoolVar(&noBranch, "no-branch", false, "create the crate with no branch")
	create.Flags().StringArrayVar(&requirements, "requirement", nil, "confirmed requirement ID that the crate declares (repeat for each ID)")
	create.MarkFlagsMutuallyExclusive("branch", "no-branch")

	var editName, editTargetDate, editBranch string
	var editRequirements []string
	var clearBranch bool
	edit := &cobra.Command{Use: "edit <crate-id>", Short: "Change the name, target date, branch, or declared requirements of a crate", Args: cobra.ExactArgs(1),
		Long: "Change only the fields you name. An empty --target-date removes the target date. An empty --requirement removes every declared requirement. A list of --requirement values replaces the declared list. --branch sets the crate branch. --clear-branch removes the crate branch. Do not set both flags.",
		RunE: func(cmd *cobra.Command, args []string) error {
			fields := map[string]any{}
			if cmd.Flags().Changed("name") {
				fields["name"] = editName
			}
			crateEditFields(cmd, fields, editTargetDate, editRequirements, editBranch, clearBranch)
			body, err := crateRequest(connect(), http.MethodPatch, "/v1/crates/"+url.PathEscape(args[0]), fields)
			if err != nil {
				return err
			}
			return printCrateRow(cmd.OutOrStdout(), body, asJSON, "Changed crate")
		},
	}
	edit.Flags().StringVar(&editName, "name", "", "new crate name")
	edit.Flags().StringVar(&editTargetDate, "target-date", "", "new target date, written YYYY-MM-DD, or empty to remove it")
	edit.Flags().StringVar(&editBranch, "branch", "", "crate branch")
	edit.Flags().BoolVar(&clearBranch, "clear-branch", false, "remove the crate branch")
	edit.Flags().StringArrayVar(&editRequirements, "requirement", nil, "confirmed requirement ID of the new declared list (repeat for each ID), or empty to remove every ID")
	edit.MarkFlagsMutuallyExclusive("branch", "clear-branch")

	stateCommand := func(use, short, value, verb string) *cobra.Command {
		return &cobra.Command{Use: use + " <crate-id>", Short: short, Args: cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				body, err := crateRequest(connect(), http.MethodPatch, "/v1/crates/"+url.PathEscape(args[0]), map[string]any{"state": value})
				if err != nil {
					return err
				}
				return printCrateRow(cmd.OutOrStdout(), body, asJSON, verb)
			},
		}
	}

	add := &cobra.Command{Use: "add <task-id> <crate-id>", Short: "Add a task to an open crate", Args: cobra.ExactArgs(2),
		Long: "Add the task to the crate. A task is in one crate at most, so the task leaves the crate it was in.",
		RunE: func(cmd *cobra.Command, args []string) error {
			body, err := crateRequest(connect(), http.MethodPut, "/v1/tasks/"+url.PathEscape(args[0])+"/crate", map[string]any{"crate_id": args[1]})
			if err != nil {
				return err
			}
			return printCrateTask(cmd.OutOrStdout(), body, asJSON)
		},
	}
	remove := &cobra.Command{Use: "remove <task-id>", Short: "Remove a task from its crate", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			body, err := crateRequest(connect(), http.MethodDelete, "/v1/tasks/"+url.PathEscape(args[0])+"/crate", nil)
			if err != nil {
				return err
			}
			return printCrateTask(cmd.OutOrStdout(), body, asJSON)
		},
	}

	var reason string
	approvePlans := &cobra.Command{Use: "approve-plans <crate-id>", Short: "Approve every plan that awaits approval in a crate", Args: cobra.ExactArgs(1),
		Long: "Approve the plan of every task in the crate that awaits plan approval. The server skips every other task.\n" +
			"The server approves one task at a time and stops at the first failure. Approvals made before a failure stay. The command prints them and exits non-zero.\n" +
			"When a plan waits for its risk order, approve it after the order finishes.",
		RunE: func(cmd *cobra.Command, args []string) error {
			fields := map[string]any{}
			if strings.TrimSpace(reason) != "" {
				fields["reason"] = reason
			}
			body, err := crateRequest(connect(), http.MethodPost, "/v1/crates/"+url.PathEscape(args[0])+"/approve-plans", fields)
			if err != nil {
				return printCratePlanFailure(cmd.OutOrStdout(), err, asJSON)
			}
			return printCratePlans(cmd.OutOrStdout(), body, asJSON)
		},
	}
	approvePlans.Flags().StringVar(&reason, "reason", "", "reason to record with each approval")

	command.AddCommand(list, show, create, edit, approvePlans,
		stateCommand("close", "Close a crate", "closed", "Closed crate"),
		stateCommand("reopen", "Reopen a closed crate", "open", "Reopened crate"),
		add, remove, decisionModeCmd("crate", "crates", connect, &asJSON))
	return command
}

// crateEditFields adds the target date, branch, and declared requirements
// when their flags are present. An empty target date sends null,
// --clear-branch or --no-branch sends a null branch, and empty requirement
// values send an empty list.
func crateEditFields(cmd *cobra.Command, fields map[string]any, targetDate string, requirements []string, branch string, clearBranch bool) {
	if cmd.Flags().Changed("target-date") {
		if strings.TrimSpace(targetDate) == "" {
			fields["target_date"] = nil
		} else {
			fields["target_date"] = targetDate
		}
	}
	if cmd.Flags().Changed("branch") {
		fields["branch"] = branch
	}
	if clearBranch {
		fields["branch"] = nil
	}
	if cmd.Flags().Changed("requirement") {
		ids := []string{}
		for _, id := range requirements {
			if strings.TrimSpace(id) != "" {
				ids = append(ids, id)
			}
		}
		fields["requirement_ids"] = ids
	}
}

// readCratePages reads every page of the crate list at path, because the server
// answers a request without a page with the first 100 crates (DEC-197 rule 5).
// It returns the answer of a list that one request holds as the server sent it,
// and otherwise one array of the rows, each as the server sent it.
//
// It stops when it holds as many crates as the latest answer counts, when an
// answer adds no new crate, or when an answer carries no count, which is the
// whole list of a server without pages. The first copy of a crate that two
// answers repeat stays. The next page starts after the rows received. A failed
// request, an answer that repeats a crate, or an unreadable count fails the
// whole read, as readPlanCorpusPages does.
func readCratePages(c *client, path string) ([]byte, error) {
	separator := "?"
	if strings.Contains(path, "?") {
		separator = "&"
	}
	var crates [][]byte
	seen := map[string]bool{}
	offset := 0
	for request := range planCorpusRequestLimit {
		body, header, err := crateExchange(c, http.MethodGet, fmt.Sprintf("%s%slimit=%d&offset=%d", path, separator, planCorpusPageLimit, offset), nil)
		if err != nil {
			return nil, err
		}
		counts := header.Values("X-Conveyor-Total")
		if request == 0 && len(counts) == 0 {
			return body, nil
		}
		var rows []json.RawMessage
		if err = json.Unmarshal(body, &rows); err != nil {
			return nil, fmt.Errorf("decode crates: %w", err)
		}
		held := len(crates)
		answered := make(map[string]bool, len(rows))
		for _, row := range rows {
			var crate struct {
				ID string `json:"id"`
			}
			if err = json.Unmarshal(row, &crate); err != nil {
				return nil, fmt.Errorf("decode crates: %w", err)
			}
			if answered[crate.ID] {
				return nil, fmt.Errorf("the server answered with crate %q more than once", crate.ID)
			}
			answered[crate.ID] = true
			if !seen[crate.ID] {
				seen[crate.ID] = true
				crates = append(crates, row)
			}
		}
		done := len(counts) == 0 || len(crates) == held
		if len(counts) > 0 {
			total, err := strconv.Atoi(counts[0])
			if err != nil || total < 0 {
				return nil, fmt.Errorf("the server's crate count %q is not a whole number", counts[0])
			}
			done = done || len(crates) >= total
		}
		switch {
		case done && request == 0:
			return body, nil
		case done:
			return slices.Concat([]byte("["), bytes.Join(crates, []byte(",")), []byte("]")), nil
		}
		offset += len(rows)
		if offset > planCorpusMaxOffset {
			return nil, fmt.Errorf("the crate list is longer than %d crates", planCorpusMaxOffset)
		}
	}
	return nil, fmt.Errorf("the crate list still grows after %d requests", planCorpusRequestLimit)
}

// crateRequest sends one request and returns the response body. A refusal
// returns the route's status and message as the error.
func crateRequest(c *client, method, path string, fields map[string]any) ([]byte, error) {
	body, _, err := crateExchange(c, method, path, fields)
	return body, err
}

// crateExchange is crateRequest that also returns the response headers.
func crateExchange(c *client, method, path string, fields map[string]any) ([]byte, http.Header, error) {
	var body []byte
	if fields != nil {
		var err error
		if body, err = json.Marshal(fields); err != nil {
			return nil, nil, err
		}
	}
	response, err := c.send(method, path, body, nil)
	if err != nil {
		return nil, nil, err
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, nil, err
	}
	return answer, response.Header, nil
}

func printCrateJSON(w io.Writer, body []byte) error {
	_, err := fmt.Fprintf(w, "%s\n", bytes.TrimSpace(body))
	return err
}

func crateDate(date *string) string {
	if date == nil {
		return "no target date"
	}
	return *date
}

func crateBranch(branch *string) string {
	if branch == nil {
		return "no branch"
	}
	return *branch
}

func crateLine(row crateRow) string {
	return fmt.Sprintf("%s  %s  %s  %s  %d open, %d merged, %d total  %s", row.ID, row.State, crateDate(row.TargetDate), crateBranch(row.Branch), row.OpenTaskCount, row.MergedTaskCount, row.TotalTaskCount, row.Name)
}

func printCrateList(w io.Writer, body []byte, asJSON bool) error {
	if asJSON {
		return printCrateJSON(w, body)
	}
	var rows []crateRow
	if err := json.Unmarshal(body, &rows); err != nil {
		return fmt.Errorf("decode crates: %w", err)
	}
	for _, row := range rows {
		if _, err := fmt.Fprintln(w, crateLine(row)); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(w, "%d crates\n", len(rows))
	return err
}

func printCrateRow(w io.Writer, body []byte, asJSON bool, verb string) error {
	if asJSON {
		return printCrateJSON(w, body)
	}
	var row crateRow
	if err := json.Unmarshal(body, &row); err != nil {
		return fmt.Errorf("decode crate: %w", err)
	}
	_, err := fmt.Fprintf(w, "%s %s.\n%s\n", verb, row.ID, crateLine(row))
	return err
}

func printCrateDetail(w io.Writer, body []byte, asJSON bool) error {
	if asJSON {
		return printCrateJSON(w, body)
	}
	var detail crateDetail
	if err := json.Unmarshal(body, &detail); err != nil {
		return fmt.Errorf("decode crate: %w", err)
	}
	var out strings.Builder
	fmt.Fprintln(&out, crateLine(detail.crateRow))
	if detail.ConsolidationTaskID != nil {
		fmt.Fprintf(&out, "Consolidation task: %s\n", *detail.ConsolidationTaskID)
	}
	switch {
	case detail.Shipped && detail.ConsolidationTaskID != nil:
		fmt.Fprintln(&out, "Shipped: the consolidation task is merged.")
	case detail.Shipped:
		fmt.Fprintln(&out, "Shipped: every task is merged or closed.")
	}
	fmt.Fprintln(&out, "Requirements:")
	if len(detail.Requirements) == 0 {
		fmt.Fprintln(&out, "  none declared")
	}
	for _, requirement := range detail.Requirements {
		fmt.Fprintf(&out, "  %s  %d tasks  %s\n", requirement.ID, requirement.TaskCount, requirement.Title)
	}
	if len(detail.UndeclaredRequirements) > 0 {
		fmt.Fprintln(&out, "Requirements that tasks have but the crate does not declare:")
		for _, requirement := range detail.UndeclaredRequirements {
			fmt.Fprintf(&out, "  %s  %d tasks  %s\n", requirement.ID, requirement.TaskCount, requirement.Title)
		}
	}
	fmt.Fprintln(&out, "Tasks:")
	if len(detail.Tasks) == 0 {
		fmt.Fprintln(&out, "  none")
	}
	for _, task := range detail.Tasks {
		fmt.Fprintf(&out, "  %s  %s  %s  %s\n", task.ID, task.State, task.Title, task.NextAction.Label)
	}
	_, err := io.WriteString(w, out.String())
	return err
}

func printCrateTask(w io.Writer, body []byte, asJSON bool) error {
	if asJSON {
		return printCrateJSON(w, body)
	}
	var task crateTaskRow
	if err := json.Unmarshal(body, &task); err != nil {
		return fmt.Errorf("decode task: %w", err)
	}
	var err error
	if task.Crate == nil {
		_, err = fmt.Fprintf(w, "Task %s is in no crate.\n", task.ID)
	} else {
		_, err = fmt.Fprintf(w, "Task %s is in crate %s (%s).\n", task.ID, task.Crate.ID, task.Crate.Name)
	}
	return err
}

// cratePlanResult is the body of POST /v1/crates/{id}/approve-plans. A
// failure holds the same two counts beside its error fields
// (req-task-plan-state AC-3.6).
type cratePlanResult struct {
	ApprovedTaskIDs *[]string `json:"approved_task_ids"`
	SkippedCount    int       `json:"skipped_count"`
	Error           string    `json:"error"`
	Message         string    `json:"message"`
	TaskID          string    `json:"task_id"`
	RiskWorkOrderID string    `json:"risk_work_order_id"`
}

func printCratePlans(w io.Writer, body []byte, asJSON bool) error {
	if asJSON {
		return printCrateJSON(w, body)
	}
	var result cratePlanResult
	if err := json.Unmarshal(body, &result); err != nil {
		return fmt.Errorf("decode plan approvals: %w", err)
	}
	return writeCratePlanResult(w, result)
}

func writeCratePlanResult(w io.Writer, result cratePlanResult) error {
	var out strings.Builder
	approved := []string{}
	if result.ApprovedTaskIDs != nil {
		approved = *result.ApprovedTaskIDs
	}
	fmt.Fprintf(&out, "Approved plans: %d\n", len(approved))
	for _, id := range approved {
		fmt.Fprintf(&out, "  %s\n", id)
	}
	fmt.Fprintf(&out, "Skipped tasks with no plan to approve: %d\n", result.SkippedCount)
	_, err := io.WriteString(w, out.String())
	return err
}

// printCratePlanFailure prints the approvals that committed before a batch
// failed and returns the failure. A refusal that approved nothing because the
// batch never started, such as a missing crate, is returned unchanged.
func printCratePlanFailure(w io.Writer, failure error, asJSON bool) error {
	var refused *apiStatusError
	var result cratePlanResult
	if !errors.As(failure, &refused) || json.Unmarshal(refused.Body, &result) != nil || result.ApprovedTaskIDs == nil {
		return failure
	}
	if asJSON {
		if err := printCrateJSON(w, refused.Body); err != nil {
			return err
		}
	} else if err := writeCratePlanResult(w, result); err != nil {
		return err
	}
	detail := result.Message
	if result.RiskWorkOrderID != "" {
		detail += " Risk order: " + result.RiskWorkOrderID + "."
	}
	return fmt.Errorf("approve-plans stopped at task %s with %s: %s", result.TaskID, result.Error, detail)
}
