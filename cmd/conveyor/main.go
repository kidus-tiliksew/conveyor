// conveyor is the CLI — the primary human surface alongside the review UI
// (component-runtime). It manages tasks, config, and safe local task worktrees.
package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/envfile"
	"github.com/kidus-tiliksew/conveyor/internal/releaseinfo"
	"github.com/spf13/cobra"
	"golang.org/x/term"
	"gopkg.in/yaml.v3"
)

var (
	workspaceFlag         string
	serverFlag            string
	workspaceFlagExplicit bool
	serverFlagExplicit    bool
)

func main() {
	if os.Getenv(gitAskPassModeEnv) == "1" && len(os.Args) == 2 && isGitAskPassPrompt(os.Args[1]) {
		prompt := ""
		if len(os.Args) > 1 {
			prompt = os.Args[1]
		}
		if err := runGitAskPass(os.Stdout, prompt); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		return
	}
	// The OpenCode check starts this executable as its namespace init, before
	// any environment file can change the client environment
	// (component-cli-onboarding invariant 11).
	if len(os.Args) > 1 && os.Args[1] == openCodeInitArg {
		os.Exit(runOpenCodeInit(os.Args[2:]))
	}
	if err := envfile.LoadDefault(); err != nil {
		fmt.Fprintln(os.Stderr, "error: load local environment:", err)
		os.Exit(1)
	}
	root := newRootCmd()

	if err := root.Execute(); err != nil {
		// conveyor task wait has already printed its timeout result; only the
		// distinct exit status remains (req-agent-skills AC-4.3).
		var timedOut *taskWaitTimeoutError
		if errors.As(err, &timedOut) {
			os.Exit(taskWaitTimeoutExitStatus)
		}
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// newRootCmd builds the complete conveyor command tree. main and the setup
// playbook's command-existence test share it (req-agent-guided-setup AC-5.3).
func newRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:           "conveyor",
		Short:         "Conveyor: a software factory platform",
		Long:          "Conveyor orchestrates coding-agent pipelines and delegates implementation through MCP.",
		Version:       releaseinfo.Version,
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRun: func(cmd *cobra.Command, _ []string) {
			workspaceFlagExplicit = cmd.Flags().Changed("workspace")
			serverFlagExplicit = cmd.Flags().Changed("server")
		},
	}
	root.AddCommand(
		authCmd(),
		userCmd(),
		mailCmd(),
		preferencesCmd(),
		mcpCmd(),
		skillsCmd(),
		repoCmd(),
		docsCmd(),
		riskCmd(),
		taskCmd(),
		crateCmd(),
		planCmd(),
		referenceCmd(),
		confirmCmd(),
		dismissCmd(),
		decisionCmd(),
		inboxCmd(),
		boardCmd(),
		orderCmd(),
		artifactCmd(),
		kitCmd(),
		configCmd(),
		workspaceCmd(),
		monitorCmd(),
		initCmd(),
		checkoutCmd(),
		submitCmd(),
		lineageCmd(),
		doneCmd(),
	)
	root.PersistentFlags().StringVar(&serverFlag, "server", "", "Conveyor server URL")
	root.PersistentFlags().StringVar(&workspaceFlag, "workspace", "", "workspace id (required when the server has multiple workspaces)")
	return root
}

func lineageCmd() *cobra.Command {
	command := &cobra.Command{Use: "lineage", Short: "Read and operate the workspace lineage projection"}
	var reason, requestID string
	rebuild := &cobra.Command{Use: "rebuild", Short: "Repair lineage while preserving non-regenerable history", Args: cobra.NoArgs,
		Long: "Repair the event-derived lineage projection by replaying every workspace event in memory within one transaction. Rebuild never deletes rows it cannot regenerate; those rows are reported as preserved_unregenerable. Stale identity cleanup requires a migration.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			client := newClient()
			if strings.TrimSpace(client.workspace) == "" {
				return fmt.Errorf("--workspace is required")
			}
			resolvedRequestID, err := ensureRequestID(requestID, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			result, err := client.rebuildLineage(reason, resolvedRequestID)
			if err != nil {
				return err
			}
			out, _ := json.Marshal(result)
			_, err = fmt.Fprintln(cmd.OutOrStdout(), string(out))
			return err
		}}
	rebuild.Flags().StringVar(&reason, "reason", "", "operator reason")
	rebuild.Flags().StringVar(&requestID, "request-id", "", "idempotency key")
	command.AddCommand(rebuild, lineageShowCmd(), lineageImpactCmd())
	return command
}

func monitorCmd() *cobra.Command {
	command := &cobra.Command{Use: "monitor", Short: "Inspect monitor health and repository drift"}
	status := &cobra.Command{
		Use: "status", Short: "Show workspace monitor health and unresolved drift",
		RunE: func(cmd *cobra.Command, _ []string) error {
			current, err := newClient().monitorStatus()
			if err != nil {
				return err
			}
			out, _ := json.MarshalIndent(current, "", "  ")
			_, err = fmt.Fprintln(cmd.OutOrStdout(), string(out))
			return err
		},
	}
	var outcome string
	resolve := &cobra.Command{
		Use: "resolve <drift-id>", Short: "Record an audited drift reconciliation outcome", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(outcome) == "" {
				return fmt.Errorf("--outcome is required")
			}
			drift, err := newClient().resolveMonitorDrift(args[0], outcome)
			if err != nil {
				return err
			}
			// requirements_amended proposes a revision and leaves the drift
			// open until the operator confirms that version (DEC-46).
			if drift.Outcome == "" {
				fmt.Fprintf(cmd.OutOrStdout(), "drift %s stays open until the proposed revision of requirement %s is confirmed (task %s)\n", drift.ID, drift.RequirementID, drift.TaskID)
				return nil
			}
			fmt.Fprintf(cmd.OutOrStdout(), "resolved drift %s via %s (task %s)\n", drift.ID, drift.Outcome, drift.TaskID)
			return nil
		},
	}
	resolve.Flags().StringVar(&outcome, "outcome", "", "requirements_amended, design_document_updated, conflict_resolved, or change_reverted")
	command.AddCommand(status, resolve)
	return command
}

func configCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "config", Short: "Manage local defaults or database-backed workspace config"}
	configPath := defaultLocalConfigPath()
	// The CLI keeps no local execution setup, so set accepts only the
	// worktree location and the workspace default (DEC-104(2); component-runtime).
	set := &cobra.Command{
		Use: "set worktree_location <value>", Short: "Set where new task worktrees go", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if args[0] != "worktree_location" {
				return fmt.Errorf("unknown local setting %q; conveyor config set accepts worktree_location, and conveyor config set workspace <id> sets the default workspace", args[0])
			}
			resolvedConfig, err := resolveLocalConfigPath(cmd, configPath)
			if err != nil {
				return err
			}
			location, err := config.ParseWorktreeLocation(args[1])
			if err != nil {
				return err
			}
			if err = writeWorktreeLocation(resolvedConfig.Path, location); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Set %s in %s\n", args[0], resolvedConfig.Path)
			return nil
		},
	}
	setWorkspace := &cobra.Command{
		Use: "workspace <id>", Short: "Set the default workspace for the effective server", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			resolved, err := resolveClientConfig()
			if err != nil {
				return err
			}
			workspace := strings.TrimSpace(args[0])
			if workspace == "" {
				return fmt.Errorf("workspace id is required")
			}
			if err := updateLocalServerConfig(resolved.Server.Value, func(entry *localServerConfig) { entry.Workspace = workspace }); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Set workspace %s for %s\n", workspace, resolved.Server.Value)
			return nil
		},
	}
	set.AddCommand(setWorkspace)
	list := &cobra.Command{
		Use: "list", Short: "Show effective local settings and their sources", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			resolvedConfig, err := resolveLocalConfigPath(cmd, configPath)
			if err != nil {
				return err
			}
			resolved, err := resolveClientConfig()
			if err != nil {
				return err
			}
			workspace := resolved.Workspace.Value
			if workspace == "" {
				workspace = "(automatic singleton)"
			}
			location, locationSource := "(not configured)", resolvedConfig.Path
			local, err := loadLocalConfig(resolvedConfig.Path)
			switch {
			case errors.Is(err, os.ErrNotExist):
				locationSource = "no file"
			case err != nil:
				return err
			default:
				if configured, ok := local.ConfiguredWorktreeLocation(); ok {
					location = configured.String()
				}
			}
			output := cmd.OutOrStdout()
			styled := outputIsTerminal(output)
			for _, row := range [][3]string{
				{"server", resolved.Server.Value, resolved.Server.Source},
				{"workspace", workspace, resolved.Workspace.Source},
				{"credential", resolved.Token.Source, ""},
				{"config", resolvedConfig.Path, resolvedConfig.Source},
				{"worktree_location", location, locationSource},
			} {
				if err := renderCLIConfigRow(output, styled, row[0], row[1], row[2]); err != nil {
					return err
				}
			}
			return nil
		},
	}
	export := &cobra.Command{
		Use: "export", Short: "Write the current workspace config as YAML",
		RunE: func(cmd *cobra.Command, _ []string) error {
			record, err := newClient().getWorkspaceConfig()
			if err != nil {
				return err
			}
			data, err := yaml.Marshal(record.Document)
			if err != nil {
				return err
			}
			_, err = cmd.OutOrStdout().Write(data)
			return err
		},
	}
	importConfig := &cobra.Command{
		Use: "import <path|->", Short: "Replace workspace config from a YAML document", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var data []byte
			var err error
			if args[0] == "-" {
				data, err = io.ReadAll(cmd.InOrStdin())
			} else {
				data, err = os.ReadFile(args[0])
			}
			if err != nil {
				return err
			}
			var document config.WorkspaceDocument
			decoder := yaml.NewDecoder(strings.NewReader(string(data)))
			decoder.KnownFields(true)
			if err := decoder.Decode(&document); err != nil {
				return fmt.Errorf("parse workspace config: %w", err)
			}
			if err := document.Recovery.Normalize(); err != nil {
				return fmt.Errorf("parse workspace config: %w", err)
			}
			client := newClient()
			current, err := client.getWorkspaceConfig()
			if err != nil {
				return err
			}
			receipt, err := client.updateWorkspaceConfig(document, current.Version)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "updated workspace config v%d -> v%d (event %d)\n", current.Version, receipt.Version, receipt.EventID)
			return nil
		},
	}
	set.Flags().StringVar(&configPath, "config", configPath, "local configuration file")
	list.Flags().StringVar(&configPath, "config", configPath, "local configuration file")
	cmd.AddCommand(set, list, export, importConfig)
	return cmd
}

func taskCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "task", Short: "Create and inspect tasks"}

	var title, repo, base, body, crateID, branch, mergeGate, planState, planFile, planBase string
	var approvePlan, pausePlan, consolidation bool
	var planReviewSeats int
	var dependsOn []string
	newCmd := &cobra.Command{
		Use:   "new",
		Short: "Create a task",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("title") && strings.TrimSpace(title) == "" {
				return fmt.Errorf("--title cannot be blank")
			}
			if cmd.Flags().Changed("branch") && strings.TrimSpace(branch) == "" {
				return fmt.Errorf("--branch cannot be blank")
			}
			mergeApproval, err := optionalGate(mergeGate)
			if err != nil {
				return err
			}
			plan, err := resolveTaskIntakePlan(cmd.Flags(), planState, planFile, planBase, planChoice{Approve: approvePlan, Pause: pausePlan, ReviewSeats: planReviewSeats}, cmd.InOrStdin())
			if err != nil {
				return err
			}
			t, warnings, err := newClient().createTaskWithWarnings(taskCreateOptions{
				Title:         title,
				Body:          body,
				Repo:          repo,
				Base:          base,
				CrateID:       crateID,
				Branch:        branch,
				Consolidation: consolidation,
				Plan:          plan,
				MergeApproval: mergeApproval,
				DependsOn:     dependsOn,
			})
			if err != nil {
				return err
			}
			fmt.Printf("created task %s (branch %s)\n", t.ID, t.Branch)
			for _, warning := range warnings {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", warning)
			}
			return nil
		},
	}
	newCmd.Flags().StringVar(&title, "title", "", "one-line task title (generated when omitted)")
	newCmd.Flags().StringVar(&repo, "repo", "", "repository the task targets")
	newCmd.Flags().StringVar(&base, "base", "", "base branch (defaults to crate branch or repository base)")
	newCmd.Flags().StringVarP(&body, "message", "m", "", "task description (becomes part of the prompt)")
	newCmd.Flags().StringVar(&crateID, "crate", "", "open crate ID the task joins at creation")
	newCmd.Flags().StringVar(&branch, "branch", "", "git branch name for the task")
	newCmd.Flags().BoolVar(&consolidation, "consolidation", false, "create a crate consolidation task (requires --crate)")
	newCmd.Flags().StringVar(&planState, "plan-state", "", "plan state: needed or not-required (default: the workspace default)")
	newCmd.Flags().StringVar(&planFile, "plan-file", "", "file holding an execution plan to file with the task, or - for standard input")
	newCmd.Flags().StringVar(&planBase, "plan-base", "", "full commit ID the filed plan was read against (requires --plan-file)")
	newCmd.Flags().BoolVar(&approvePlan, "approve-plan", false, "approve the filed plan as you file it (requires --plan-file and operate_gates)")
	newCmd.Flags().BoolVar(&pausePlan, "pause-plan", false, "keep the filed plan waiting for approval; without it, a plan you may approve starts ready (requires --plan-file)")
	newCmd.Flags().IntVar(&planReviewSeats, "review-seats", 0, "minimum number of reviewers for the filed plan (requires --plan-file)")
	newCmd.Flags().StringVar(&mergeGate, "merge-approval", "default", "merge approval override: default, on, or off")
	newCmd.Flags().StringSliceVar(&dependsOn, "depends-on", nil, "open task ID that must merge first (repeatable)")

	var listStates []string
	var listLimit, listOffset int
	var listStale bool
	listCmd := &cobra.Command{
		Use: "list", Short: "List tasks, newest first, one page at a time",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runTaskListFiltered(newClient(), cmd.OutOrStdout(), cmd.ErrOrStderr(), listStates, listStale, listLimit, listOffset, cmd.Flags().Changed("limit"), cmd.Flags().Changed("offset"))
		},
	}
	listCmd.Flags().StringSliceVar(&listStates, "state", nil, "task state to list (repeatable)")
	listCmd.Flags().BoolVar(&listStale, "stale", false, "list only open tasks whose saved documents or decisions changed before any claim")
	listCmd.Flags().IntVar(&listLimit, "limit", 0, "rows per page, 1 to 200 (server default 100)")
	listCmd.Flags().IntVar(&listOffset, "offset", 0, "rows to skip; requires --limit")

	var eventsLimit, eventsOffset int
	eventsCmd := &cobra.Command{
		Use: "events <task-id>", Short: "List a task's recorded events, oldest first, one page at a time", Args: cobra.ExactArgs(1),
		Long: "List a task's recorded events, oldest first, one page at a time. Each row shows the time, the kind, the actor, and the payload as the server sends them. When more events match, standard error names the shown range and the total.",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTaskEvents(newClient(), cmd.OutOrStdout(), cmd.ErrOrStderr(), args[0], eventsLimit, eventsOffset, cmd.Flags().Changed("limit"), cmd.Flags().Changed("offset"))
		},
	}
	eventsCmd.Flags().IntVar(&eventsLimit, "limit", 0, "rows per page, 1 to 200 (server default 100)")
	eventsCmd.Flags().IntVar(&eventsOffset, "offset", 0, "rows to skip; requires --limit")

	showCmd := &cobra.Command{
		Use: "show <id>", Short: "Show a task and its jobs", Args: cobra.ExactArgs(1),
		Long: "Show a task and its jobs as JSON. The usage object holds token totals by source. provider holds the counts from the model provider. self_reported holds the counts that agents report about themselves. The totals cover only counts whose source is known. A total shows cost_usd only when the cost of every job of that source is known.",
		RunE: func(cmd *cobra.Command, args []string) error {
			c := newClient()
			t, risk, stale, err := c.getTaskWithRiskAndStale(args[0])
			if err != nil {
				return err
			}
			jobs, err := c.listJobs(args[0])
			if err != nil {
				return err
			}
			orders, err := c.listJobUsageOrders(jobs)
			if err != nil {
				return err
			}
			result := map[string]any{"task": t, "jobs": jobs, "usage": core.SumTaskJobUsage(jobs, orders)}
			if risk != nil {
				result["risk"] = risk
			}
			if stale.StaleContext != nil {
				result["stale_context"] = stale.StaleContext
			}
			if stale.StaleContextAtClaim != nil {
				result["stale_context_at_claim"] = stale.StaleContextAtClaim
			}
			if spec, specErr := c.getLatestSpec(args[0]); specErr == nil {
				result["spec"] = spec
			}
			if err = printTaskJSON(cmd.OutOrStdout(), result); err != nil {
				return err
			}
			// The task's plan state (component-runtime invariant 40;
			// req-task-plan-state AC-1.4).
			fmt.Fprintf(cmd.ErrOrStderr(), "Plan state: %s\n", t.PlanState)
			if line := riskSummaryLine(risk); line != "" {
				fmt.Fprintln(cmd.ErrOrStderr(), line)
			}
			for _, line := range riskOrderLines(risk) {
				fmt.Fprintln(cmd.ErrOrStderr(), line)
			}
			for _, line := range staleSummaryLines(args[0], stale) {
				fmt.Fprintln(cmd.ErrOrStderr(), line)
			}
			if t.SupersededBy != "" {
				fmt.Fprintf(cmd.ErrOrStderr(), "Started over as %s\n", t.SupersededBy)
			}
			if t.Supersedes != "" {
				fmt.Fprintf(cmd.ErrOrStderr(), "Restarted from %s\n", t.Supersedes)
				if t.IntakeOperatorDirection != "" {
					fmt.Fprintln(cmd.ErrOrStderr(), t.IntakeOperatorDirection)
				}
			}
			return nil
		},
	}

	cmd.AddCommand(newCmd, listCmd, eventsCmd, showCmd,
		taskAckStaleCmd(),
		taskWaitCmd(),
		taskStatusCmd(),
		taskRecoverCmd(),
		taskRedispatchCmd(),
		taskContextCmd(),
		restartTaskCmd(),
		closeTaskCmd(),
		addTaskDependencyCmd(),
		removeTaskDependencyCmd(),
		requestTaskChangesCmd(),
		taskReviewSummaryCmd(),
		taskAddReviewSeatsCmd(),
		taskAdjudicateCmd(),
		taskSetDistinctModelsCmd(),
		taskSetLaterRoundReviewCmd(),
		taskSetMaxBouncesCmd(),
		taskSetRefreshReviewCmd(),
		taskSetAdvisoryPolishCmd(),
		taskSetReviewMinSeatsCmd(),
		taskPlanStateCmd(),
		taskAttachPlanCmd(),
		taskEditCmd(),
		taskPlanRevisionCmd(),
		taskRiskCmd(),
		decisionModeCmd("task", "tasks", newClient, nil),
		taskApproveHeadCmd(),
		taskWaiveAuthorCmd(),
		mergeTaskCmd(),
		reviewTaskCmd(core.InterventionApprove),
		reviewTaskCmd(core.InterventionReject),
		reviewTaskCmd(core.InterventionRedirect),
	)
	return cmd
}

func addTaskDependencyCmd() *cobra.Command {
	var reason, requestID string
	command := &cobra.Command{
		Use: "link <task-id> <dependency-task-id>", Short: "Make one open task depend on another", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			resolvedRequestID, err := ensureRequestID(requestID, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			result, err := newClient().addTaskDependency(args[0], args[1], reason, resolvedRequestID)
			if err != nil {
				return err
			}
			if result.Added {
				fmt.Fprintf(cmd.OutOrStdout(), "task %s now depends on %s (request %s)\n", args[0], args[1], result.RequestID)
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "task %s already depends on %s (request %s)\n", args[0], args[1], result.RequestID)
			}
			return nil
		},
	}
	command.Flags().StringVarP(&reason, "reason", "r", "", "operator reason")
	command.Flags().StringVar(&requestID, "request-id", "", "idempotency key")
	return command
}

func requestTaskChangesCmd() *cobra.Command {
	var feedback string
	command := &cobra.Command{
		Use: "request-changes <id>", Short: "Request changes to work at the merge gate", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(feedback) == "" {
				return fmt.Errorf("--feedback is required")
			}
			task, err := newClient().requestTaskChanges(args[0], feedback)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "requested changes for task %s; an agent session claims its next implementation order with the feedback\n", task.ID)
			return err
		},
	}
	command.Flags().StringVarP(&feedback, "feedback", "f", "", "required feedback passed verbatim to the next implementation order")
	return command
}

// mergeTaskCmd sends the separate operator merge act for an approved task,
// or the one-act merge at the merge_approval gate, which first names the
// reviewed head and pull request and asks to confirm unless --yes. Approve
// alone never merges (req-review-gates-evidence AC-1.1, AC-1.2; DEC-64(1,3);
// component-runtime; component-submission-merge).
func mergeTaskCmd() *cobra.Command {
	var yes bool
	command := &cobra.Command{
		Use: "merge <id>", Short: "Merge a task's pull request at the merge gate", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := newClient()
			gate, err := c.taskMergeGate(args[0])
			if err != nil {
				return err
			}
			if gate.Task.State == core.TaskAwaiting && gate.Task.GateKind == core.GateKindMergeApproval {
				if err = confirmGateMerge(cmd, args[0], gate, yes); err != nil {
					return err
				}
			}
			task, err := c.mergeTask(args[0])
			if err != nil {
				return err
			}
			if task.State != core.TaskMerged {
				return fmt.Errorf("merge of task %s was not confirmed: the server reported state %q", args[0], task.State)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "merged task %s (state %s)\n", task.ID, task.State)
			return err
		},
	}
	command.Flags().BoolVar(&yes, "yes", false, "merge at the merge_approval gate without the confirmation prompt")
	return command
}

// confirmGateMerge names the reviewed head and pull request the one-act merge
// lands and requires --yes or an interactive "yes". It writes to stderr so
// stdout carries only the receipt (DEC-64(3)).
func confirmGateMerge(cmd *cobra.Command, id string, gate taskMergeGate, yes bool) error {
	out := cmd.ErrOrStderr()
	pull, readiness := "pull request (unknown)", "UNKNOWN"
	if r := gate.MergeReadiness; r != nil {
		readiness = r.State
		if r.Number > 0 {
			pull = fmt.Sprintf("pull request #%d", r.Number)
		}
		if r.URL != "" {
			pull += " " + r.URL
		}
	}
	fmt.Fprintf(out, "Merge task %s at the merge approval gate: reviewed head %s, %s (readiness %s)\n", id, gate.Task.ReviewedHeadSHA, pull, readiness)
	if yes {
		return nil
	}
	fmt.Fprint(out, "Approve and merge? Type yes to continue: ")
	line, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	if err != nil && err != io.EOF {
		return err
	}
	if strings.TrimSpace(line) != "yes" {
		fmt.Fprintln(out)
		return fmt.Errorf("not merged: confirmation declined")
	}
	return nil
}

func removeTaskDependencyCmd() *cobra.Command {
	var reason, requestID string
	command := &cobra.Command{
		Use: "unlink <task-id> <dependency-task-id>", Short: "Remove one blocking dependency edge", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			resolvedRequestID, err := ensureRequestID(requestID, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			result, err := newClient().removeTaskDependency(args[0], args[1], reason, resolvedRequestID)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "removed dependency %s -> %s (request %s)\n", args[0], args[1], result.RequestID)
			return nil
		},
	}
	command.Flags().StringVarP(&reason, "reason", "r", "", "operator reason")
	command.Flags().StringVar(&requestID, "request-id", "", "idempotency key")
	return command
}

func closeTaskCmd() *cobra.Command {
	var reason string
	command := &cobra.Command{
		Use:   "close <id>",
		Short: "Cancel a non-terminal task",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// The reason is optional. A blank reason lets the server record the
			// reason code `cancelled` (req-task-lifecycle-and-queue AC-8.2;
			// component-task-lifecycle invariant 31).
			reason = strings.TrimSpace(reason)
			task, err := newClient().closeTask(args[0], reason)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "cancelled task %s (state %s)\n", task.ID, task.State)
			return nil
		},
	}
	command.Flags().StringVar(&reason, "reason", "", "cancellation reason (optional, at most 255 characters)")
	return command
}

func optionalGate(value string) (*bool, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "default":
		return nil, nil
	case "on", "true":
		result := true
		return &result, nil
	case "off", "false":
		result := false
		return &result, nil
	default:
		return nil, fmt.Errorf("gate override must be default, on, or off")
	}
}

func reviewTaskCmd(action core.InterventionAction) *cobra.Command {
	var reason, comment string
	command := &cobra.Command{
		Use:   string(action) + " <id>",
		Short: strings.ToUpper(string(action[:1])) + string(action[1:]) + " a task at the human gate",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			if reason == "" {
				if action == core.InterventionApprove {
					reason = "approved"
				} else {
					return fmt.Errorf("--reason is required")
				}
			}
			if action == core.InterventionRedirect && strings.TrimSpace(comment) == "" {
				return fmt.Errorf("--message is required for redirect")
			}
			task, err := newClient().reviewTask(args[0], action, reason, comment)
			if err != nil {
				return err
			}
			fmt.Printf("%s task %s (state %s)\n", action, task.ID, task.State)
			return nil
		},
	}
	command.Flags().StringVar(&reason, "reason", "", "structured reason code")
	command.Flags().StringVarP(&comment, "message", "m", "", "review comment")
	return command
}

func checkoutCmd() *cobra.Command {
	var destination string
	var attach bool
	configPath := defaultLocalConfigPath()
	cmd := &cobra.Command{
		Use:   "checkout <task-id>",
		Short: "Create or reuse the task's dedicated local worktree (component-git-delivery)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			placement, err := checkoutPlacementForCommand(cmd, configPath)
			if err != nil {
				return err
			}
			// The assignment always comes from the task read with the caller's
			// credential; no environment variable supplies it
			// (req-delegated-execution REQ-3; req-task-branch-assignment REQ-2;
			// DEC-97(1)).
			client := newClient()
			task, err := client.getTask(args[0])
			if err != nil {
				return err
			}
			root, repoURL, err := verifyTaskRepository(cmd.Context(), client, task, anyRepositoryCheckout)
			if err != nil {
				return err
			}
			base, repo := task.BaseBranch, task.Repo
			// Plain checkout never attaches implicitly; only --attach remaps
			// Task.Branch to the current linked non-primary worktree HEAD
			// (req-task-branch-assignment AC-2.2; component-git-delivery).
			branch := task.Branch
			var exclusive *worktreeWriter
			if attach {
				branch, destination, exclusive, err = attachOperatorCheckoutWithLock(cmd.Context(), client, args[0], task.Branch, base, destination, repo, repoURL)
				if err != nil {
					return err
				}
			} else {
				writerPath, err := worktreeWriterPath(cmd.Context(), root, branch, repo, repoURL)
				if err != nil {
					return err
				}
				exclusive, err = acquireWorktreeWriter(cmd.Context(), writerPath)
				if err != nil {
					return err
				}
			}
			defer exclusive.close()
			path, err := checkoutTaskWithPlacement(cmd.Context(), branch, base, repo, repoURL, args[0], destination, placement, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), path)
			return nil
		},
	}
	cmd.Flags().BoolVar(&attach, "attach", false, "attach the current linked non-primary worktree branch to the task before checkout")
	cmd.Flags().StringVar(&destination, "path", "", "destination path (default: <worktree location container>/<repo>-task-<id>)")
	cmd.Flags().StringVar(&configPath, "config", configPath, "local configuration file")
	return cmd
}

// checkoutPlacementForCommand resolves the local configuration file lazily
// for `conveyor checkout`; --path is applied before any placement is read
// (component-git-delivery).
func checkoutPlacementForCommand(cmd *cobra.Command, configPath string) (worktreePlacement, error) {
	resolved, err := resolveLocalConfigPath(cmd, configPath)
	if err != nil {
		return worktreePlacement{}, err
	}
	return checkoutWorktreePlacement(resolved.Path)
}

func doneCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "done <task-id>",
		Short: "Remove a clean task worktree after merge or close (component-git-delivery)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			client := newClient()
			task, err := client.getTask(args[0])
			if err != nil {
				return err
			}
			// The origin check precedes the holder read, so neither the skip nor
			// the removal runs in another repository (component-git-delivery).
			primary, _, err := verifyTaskRepository(cmd.Context(), client, task, primaryRepositoryCheckout)
			if err != nil {
				return err
			}
			tasks, err := client.listOpenTasksHoldingBranch(task.Repo, task.Branch)
			if err != nil {
				return err
			}
			if other, occupied := otherOpenTaskHoldingBranch(tasks, task.ID, task.Repo, task.Branch); occupied {
				fmt.Fprintf(cmd.OutOrStdout(), "worktree=skipped branch=%s path=- other_task=%s\n", task.Branch, other)
				if warning := recordDoneCleanup(cmd.Context(), client, task, skippedOccupiedWorktreeCleanup()); warning != "" {
					fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", warning)
				}
				return nil
			}
			result, err := removeTaskWorktreeAtPrimary(cmd.Context(), primary, task.Branch, task.State)
			if err != nil {
				return err
			}
			for _, warning := range result.ProcessWarnings {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", warning)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "worktree=%s branch=%s path=%s\n", result.Worktree, result.Branch, result.Path)
			if warning := recordDoneCleanup(cmd.Context(), client, task, result); warning != "" {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", warning)
			}
			return nil
		},
	}

	return cmd
}

func restartTaskCmd() *cobra.Command {
	var reason, note, noteFile, requestID string
	var yes bool
	command := &cobra.Command{
		Use: "restart <id>", Short: "Retire a task and create a fresh successor", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`).MatchString(args[0]) {
				return fmt.Errorf("invalid task id")
			}
			if cmd.Flags().Changed("note") && cmd.Flags().Changed("note-file") {
				return fmt.Errorf("--note and --note-file are mutually exclusive")
			}
			if cmd.Flags().Changed("note-file") {
				data, err := os.ReadFile(noteFile)
				if err != nil {
					return fmt.Errorf("read --note-file: %w", err)
				}
				note = string(data)
			}
			if !cmd.Flags().Changed("request-id") {
				var random [16]byte
				if _, err := rand.Read(random[:]); err != nil {
					return err
				}
				requestID = hex.EncodeToString(random[:])
			}
			request := core.TaskStartOverRequest{TaskID: args[0], RequestID: requestID, Reason: reason, Note: note}
			if err := request.Validate(); err != nil {
				return err
			}
			c := newClient()
			if c.token == "" {
				return fmt.Errorf("a credential is required for task restart; run `conveyor auth login`")
			}
			return runTaskRestart(cmd, c, request, yes, restartInputIsTerminal(cmd.InOrStdin()))
		},
	}
	command.Flags().StringVar(&reason, "reason", "", "required operator reason (at most 200 characters)")
	command.Flags().StringVar(&note, "note", "", "operator note (at most 2000 characters)")
	command.Flags().StringVar(&noteFile, "note-file", "", "read the operator note from a file")
	command.Flags().StringVar(&requestID, "request-id", "", "idempotency key (generated when omitted; at most 200 characters)")
	command.Flags().BoolVar(&yes, "yes", false, "confirm the restart after displaying its preview")
	return command
}

func restartInputIsTerminal(input io.Reader) bool {
	file, ok := input.(*os.File)
	return ok && term.IsTerminal(int(file.Fd()))
}

// runTaskRestart sends exactly one mutation after a complete preview and
// explicit operator confirmation (req-task-lifecycle-and-queue REQ-7).
func runTaskRestart(cmd *cobra.Command, c *client, request core.TaskStartOverRequest, yes, terminal bool) error {
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "Request ID: %s (reuse with --request-id on retry and keep the same reason and note)\n", request.RequestID)
	task, err := c.getTask(request.TaskID)
	if err != nil {
		return fmt.Errorf("read task preview: %w", err)
	}
	fmt.Fprintf(out, "Start over task %s: %s\nReason: %s\n", task.ID, task.Title, request.Reason)
	if request.Note != "" {
		fmt.Fprintf(out, "Operator note: %s\n", request.Note)
	}
	activity, err := c.taskRestartActivity(request.TaskID)
	if err != nil {
		return fmt.Errorf("read work-order preview: %w", err)
	}
	fmt.Fprintln(out, "Non-terminal work orders to cancel:")
	count := 0
	for _, order := range activity.WorkOrders {
		if order.State == core.WorkOrderCompleted || order.State == core.WorkOrderCancelled {
			continue
		}
		fmt.Fprintf(out, "  %s (%s, %s)\n", order.ID, order.Stage, order.State)
		count++
	}
	if count == 0 {
		fmt.Fprintln(out, "  none")
	}
	// Recorded events are historical context, not proof of current forge state.
	for _, event := range activity.Events {
		if event.Kind != "pull_request.opened" {
			continue
		}
		var recorded struct {
			URL    string `json:"url"`
			Number int    `json:"number"`
		}
		if json.Unmarshal(event.Payload, &recorded) == nil {
			fmt.Fprintf(out, "Recorded pull request: #%d %s (historical)\n", recorded.Number, recorded.URL)
		}
	}
	pr, err := c.restartPullRequest(cmd.Context(), task)
	if err != nil {
		fmt.Fprintln(out, "Open pull request: unknown")
		return fmt.Errorf("cannot confirm restart while pull request state is unknown: %w", err)
	}
	if pr.Number == 0 {
		fmt.Fprintln(out, "Open pull request: none")
	} else {
		fmt.Fprintf(out, "Open pull request to close: #%d %s\n", pr.Number, pr.URL)
	}
	fmt.Fprintln(out, "The task will be cancelled and a successor created on a new branch. The retired branch and worktree are preserved.")
	if !yes {
		if !terminal {
			return fmt.Errorf("stdin is not a terminal; restart was not sent; pass --yes to confirm")
		}
		fmt.Fprint(out, "Start over? Type y to confirm: ")
		answer, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
		if err != nil && err != io.EOF {
			return fmt.Errorf("read confirmation: %w", err)
		}
		if strings.TrimSpace(answer) != "y" {
			return fmt.Errorf("restart cancelled; confirmation was not y")
		}
	}
	result, err := c.restartTask(request)
	if err != nil {
		return err
	}
	// A person's own agent session claims the successor's orders; the CLI
	// launches none, so the next step names the skill, not a command
	// (component-task-lifecycle; DEC-97(1)).
	fmt.Fprintf(out, "Successor: %s\nBranch: %s\nNext: work task %s in workspace %s from an agent session with the conveyor-work skill\n", result.Successor.ID, result.Successor.Branch, result.Successor.ID, result.Successor.Workspace)
	for _, drop := range result.DroppedContext {
		fmt.Fprintf(out, "Dropped %s %s: %s\n", drop.Kind, drop.ID, drop.Reason)
	}
	return nil
}

// runTaskList prints one GET /v1/tasks page. The server bounds a request
// without --limit to its default page, so the command sends only the states
// and page the operator asked for and names the range it printed when more
// rows match (component-http-api, Task list read).
func runTaskList(c *client, out, errOut io.Writer, states []string, limit, offset int, limitSet, offsetSet bool) error {
	return runTaskListFiltered(c, out, errOut, states, false, limit, offset, limitSet, offsetSet)
}

// runTaskListFiltered is runTaskList with the stale filter. A stale page adds
// a column that counts each task's changed saved versions.
func runTaskListFiltered(c *client, out, errOut io.Writer, states []string, stale bool, limit, offset int, limitSet, offsetSet bool) error {
	if offsetSet && !limitSet {
		return fmt.Errorf("--offset requires --limit")
	}
	query := url.Values{}
	for _, state := range states {
		if state = strings.TrimSpace(state); state != "" {
			query.Add("state", state)
		}
	}
	if stale {
		query.Set("stale", "true")
	}
	if limitSet {
		query.Set("limit", strconv.Itoa(limit))
	}
	if offsetSet {
		query.Set("offset", strconv.Itoa(offset))
	}
	page, err := c.listTaskPage(query)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
	if stale {
		fmt.Fprintln(tw, "ID\tSTATE\tREPO\tCHANGES\tTITLE")
		for _, t := range page.Tasks {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\n", t.ID, t.State, t.Repo, len(page.Stale[t.ID].Changes), t.Title)
		}
	} else {
		fmt.Fprintln(tw, "ID\tSTATE\tREPO\tSOURCE\tTITLE")
		for _, t := range page.Tasks {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", t.ID, t.State, t.Repo, t.Source, t.Title)
		}
	}
	if err = tw.Flush(); err != nil {
		return err
	}
	if page.HasTotal && len(page.Tasks) < page.Total {
		first := offset + 1
		if len(page.Tasks) == 0 {
			first = offset
		}
		fmt.Fprintf(errOut, "showing tasks %d-%d of %d; use --limit and --offset for more\n", first, offset+len(page.Tasks), page.Total)
	}
	return nil
}

// printTaskJSON writes one indented JSON value and a newline. It returns the
// error of either step, so a script never takes missing output for success.
func printTaskJSON(out io.Writer, value any) error {
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("encode task: %w", err)
	}
	if _, err = fmt.Fprintln(out, string(encoded)); err != nil {
		return fmt.Errorf("print task: %w", err)
	}
	return nil
}

// runTaskEvents prints one page of a task's events in the server's order. It
// sends only the page the operator asked for, and it names the range it printed
// when the server holds more events.
func runTaskEvents(c *client, out, errOut io.Writer, taskID string, limit, offset int, limitSet, offsetSet bool) error {
	if offsetSet && !limitSet {
		return fmt.Errorf("--offset requires --limit")
	}
	query := url.Values{}
	if limitSet {
		query.Set("limit", strconv.Itoa(limit))
	}
	if offsetSet {
		query.Set("offset", strconv.Itoa(offset))
	}
	page, err := c.listTaskEventPage(taskID, query)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(out, 2, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "AT\tKIND\tACTOR_ID\tACTOR_ROLE\tACTOR_OWNER_USER_ID\tPAYLOAD")
	for _, event := range page.Events {
		var payload bytes.Buffer
		if len(event.Payload) > 0 {
			if err = json.Compact(&payload, event.Payload); err != nil {
				return err
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", event.At, event.Kind, event.ActorID, event.ActorRole, event.ActorOwnerUserID, payload.String())
	}
	if err = tw.Flush(); err != nil {
		return err
	}
	if page.HasTotal && len(page.Events) < page.Total {
		first := offset + 1
		if len(page.Events) == 0 {
			first = offset
		}
		fmt.Fprintf(errOut, "showing events %d-%d of %d; use --limit and --offset for more\n", first, offset+len(page.Events), page.Total)
	}
	return nil
}

func taskAdjudicateCmd() *cobra.Command {
	var findingID, resolution, rationale, file string
	var approveIfCleared, asJSON bool
	cmd := &cobra.Command{
		Use:   "adjudicate <task-id>",
		Short: "Adjudicate disputed findings on a task parked at finding_dispute",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			type adjudication struct {
				FindingID  string `json:"finding_id"`
				Resolution string `json:"resolution"`
				Rationale  string `json:"rationale"`
			}
			var items []adjudication
			if strings.TrimSpace(file) != "" {
				raw, err := os.ReadFile(file)
				if err != nil {
					return fmt.Errorf("read adjudications file: %w", err)
				}
				if err := json.Unmarshal(raw, &items); err != nil {
					return fmt.Errorf("parse adjudications file: %w", err)
				}
			} else {
				if strings.TrimSpace(findingID) == "" || strings.TrimSpace(resolution) == "" || strings.TrimSpace(rationale) == "" {
					return fmt.Errorf("--finding, --resolution, and --rationale (or --file) are required")
				}
				items = []adjudication{{
					FindingID:  strings.TrimSpace(findingID),
					Resolution: strings.TrimSpace(resolution),
					Rationale:  strings.TrimSpace(rationale),
				}}
			}
			body, err := json.Marshal(map[string]any{
				"adjudications":      items,
				"approve_if_cleared": approveIfCleared,
			})
			if err != nil {
				return err
			}
			var out json.RawMessage
			if err := newClient().do("POST", "/v1/tasks/"+url.PathEscape(args[0])+"/adjudicate-findings", body, &out); err != nil {
				return err
			}
			if asJSON {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s\n", out)
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "adjudicated %d finding(s) on task %s\n", len(items), args[0])
			return err
		},
	}
	cmd.Flags().StringVar(&findingID, "finding", "", "finding ID to adjudicate (e.g. F-1-1-1)")
	cmd.Flags().StringVar(&resolution, "resolution", "", "operator resolution: upheld, overruled, or wont_fix")
	cmd.Flags().StringVar(&rationale, "rationale", "", "required rationale for operator_decided")
	cmd.Flags().StringVar(&file, "file", "", "path to JSON array of adjudications")
	cmd.Flags().BoolVar(&approveIfCleared, "approve-if-cleared", false, "approve the task if all p1/p2 findings are cleared")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the server body verbatim")
	return cmd
}
