package main

// `conveyor plan` command group (feature-local-planning-drafts LP-2–LP-5;
// req-local-planning REQ-1–REQ-3, AC-4.1; DEC-69, DEC-162). check, approve, and status
// never construct the REST client, make a network request, serve a page, or
// open a listening port. Only push reaches the factory.

import (
	"context"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
)

func planCmd() *cobra.Command {
	command := &cobra.Command{
		Use:   "plan",
		Short: "Check, approve, inspect, and push a local planning draft",
		Long: "Work with a local planning draft: a git-ignored directory of requirement, decision, System Design, task, and reference items.\n" +
			"check, approve, and status run offline. A local approval confirms nothing.\n" +
			"Only a task with an execution plan file (tasks/<name>.plan.md) needs approve before push. Other items push directly after check passes.\n" +
			"push posts one checked layer as unconfirmed proposals and tasks. An operator confirms them.\n" +
			"push --layer references publishes reference documents at once. They need no approval and no confirmation.\n" +
			"migrate reads one confirmed document and writes local files that help you convert or retire it.",
	}
	command.AddCommand(planCheckCmd(), planApproveCmd(), planStatusCmd(), planPushCmd(), planDropCmd(), planMigrateCmd())
	return command
}

func planCheckCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "check <draft-dir>",
		Short: "Check a planning draft offline and print one line per failure",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			draft, diagnostics, err := ReadPlanDraft(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			checked, err := CheckPlanDraft(cmd.Context(), draft)
			if err != nil {
				return err
			}
			diagnostics = append(diagnostics, checked...)
			out := cmd.OutOrStdout()
			failures, warnings, err := printPlanDiagnostics(out, diagnostics)
			if err != nil {
				return err
			}
			if failures > 0 {
				return fmt.Errorf("plan check: %d failure(s) in %d item(s)", failures, len(draft.Items)+len(draft.References))
			}
			_, err = fmt.Fprintf(out, "plan check: %d item(s) passed with %d warning(s)\n", len(draft.Items)+len(draft.References), warnings)
			return err
		},
	}
}

func planApproveCmd() *cobra.Command {
	var allTasks bool
	command := &cobra.Command{
		Use:   "approve <draft-dir> (<item-id>@<digest>... | --all-tasks)",
		Short: "Record approval of draft items at their current digests, all or none",
		Long: "Record approval of the named draft items at their current digests. The command records all named items or none.\n" +
			"--all-tasks names no item. It runs the offline draft check first and then approves every task with an execution plan file at its current digest. One check failure records no approval.\n" +
			"Push needs an approval only for a task with an execution plan file (tasks/<name>.plan.md). Push files that plan as approved.\n" +
			"Requirements, decisions, System Design documents, and tasks without a plan file push without an approval.",
		Args: func(_ *cobra.Command, args []string) error {
			switch {
			case len(args) == 0:
				return fmt.Errorf("plan approve: a draft directory is required")
			case allTasks && len(args) > 1:
				return fmt.Errorf("plan approve: --all-tasks takes no <item-id>@<digest> argument; no approval recorded")
			case !allTasks && len(args) < 2:
				return fmt.Errorf("plan approve: name at least one <item-id>@<digest>, or use --all-tasks")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			draft, diagnostics, err := ReadPlanDraft(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			pairs := args[1:]
			if allTasks {
				if pairs, err = checkedPlanTaskPairs(cmd.Context(), out, draft, diagnostics); err != nil {
					return err
				}
			}
			approvals, failures, err := approvePlanItems(draft, pairs)
			if err != nil {
				return fmt.Errorf("plan approve: no approval recorded: %w", err)
			}
			if len(failures) > 0 {
				for _, failure := range failures {
					if _, err := fmt.Fprintln(out, failure.String()); err != nil {
						return err
					}
				}
				return fmt.Errorf("plan approve: %d item(s) failed; no approval recorded", len(failures))
			}
			for _, approval := range approvals {
				if _, err := fmt.Fprintf(out, "approved %s@%s\n", approval.ItemID, approval.Digest); err != nil {
					return err
				}
			}
			return nil
		},
	}
	command.Flags().BoolVar(&allTasks, "all-tasks", false, "approve every task that has an execution plan file, after the draft check passes")
	return command
}

// checkedPlanTaskPairs runs the offline draft check and returns the pairs
// --all-tasks approves. A check failure, or a draft with no task plan, is an
// error, so the caller records nothing (req-local-planning AC-2.6).
func checkedPlanTaskPairs(ctx context.Context, out io.Writer, draft *PlanDraft, diagnostics []PlanDiagnostic) ([]string, error) {
	checked, err := CheckPlanDraft(ctx, draft)
	if err != nil {
		return nil, fmt.Errorf("plan approve: no approval recorded: %w", err)
	}
	failures, _, err := printPlanDiagnostics(out, append(diagnostics, checked...))
	if err != nil {
		return nil, fmt.Errorf("plan approve: no approval recorded: %w", err)
	}
	if failures > 0 {
		return nil, fmt.Errorf("plan approve: the draft check found %d failure(s); no approval recorded", failures)
	}
	pairs, err := planTaskPlanPairs(draft)
	if err != nil {
		return nil, fmt.Errorf("plan approve: no approval recorded: %w", err)
	}
	if len(pairs) == 0 {
		return nil, fmt.Errorf("plan approve: no task has an execution plan file (%s/<name>%s); no approval recorded", PlanLayerTasks, planPlanSuffix)
	}
	return pairs, nil
}

func planStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status <draft-dir>",
		Short: "Print each draft item's layer, current digest, approval state, and push record",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			draft, _, err := ReadPlanDraft(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			rows := append(PlanStatus(draft), planReferenceStatus(draft)...)
			table := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			fmt.Fprintln(table, "ITEM\tLAYER\tDIGEST\tSTATE\tPUSHED")
			invalid := 0
			for _, row := range rows {
				digest, state := row.Digest, row.State
				if row.Err != nil {
					invalid++
					digest, state = "-", "invalid"
				}
				fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\n", row.ItemID, row.Layer, digest, state, row.pushed())
			}
			if err := table.Flush(); err != nil {
				return err
			}
			if invalid > 0 {
				for _, row := range rows {
					if row.Err != nil {
						fmt.Fprintf(cmd.ErrOrStderr(), "%s: %v\n", row.ItemID, row.Err)
					}
				}
				return fmt.Errorf("plan status: %d item(s) have no digest; run conveyor plan check", invalid)
			}
			return nil
		},
	}
}

func planPushCmd() *cobra.Command {
	var options planPushOptions
	command := &cobra.Command{
		Use:   "push <draft-dir> --layer requirements|decisions|system-designs|tasks|references [--dry-run] [--confirm]",
		Short: "Post one checked draft layer as unconfirmed proposals and tasks",
		Long: "Run the draft check and every read-only pre-check for the layer, then post its items in dependency order.\n" +
			"Only a task with an execution plan file (tasks/<name>.plan.md) needs conveyor plan approve at its current digest. Other items need no approval.\n" +
			"Any refused item stops the whole layer before its first post. A rerun recovers an interrupted post from factory state.\n" +
			"A real push saves a new draft_id when the draft has none. --dry-run uses a placeholder and writes no state.\n" +
			"By default, push calls no confirm or dismiss route. With --confirm, push confirms each posted or recovered proposal after posting it. A migration draft refuses --confirm. --dry-run applies every check, prints each request, and posts nothing.\n" +
			"--layer references publishes each references/<name>.md item as a reference document or a new version at once, with no proposal. It refuses --confirm.\n" +
			"A reference item states mode: create and name, or mode: revise with document_id and base_version, in its front matter.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPlanPush(cmd.Context(), args[0], options, newPlanAPI(), cmd.OutOrStdout())
		},
	}
	command.Flags().StringVar(&options.Layer, "layer", "", "layer to push: "+strings.Join(append(append([]string{}, PlanLayers...), PlanLayerReferences), ", "))
	command.Flags().BoolVar(&options.DryRun, "dry-run", false, "apply every check and print the requests without posting")
	command.Flags().BoolVar(&options.Confirm, "confirm", false, "confirm each posted or recovered proposal in this layer")
	_ = command.MarkFlagRequired("layer")
	return command
}
