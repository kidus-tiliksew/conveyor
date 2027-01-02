package main

import (
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/spf13/cobra"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
)

// riskSummaryLine states the task's risk tier, its source and reason, and the
// requirements in effect, from the risk field the server states. It returns
// "" for a task whose frozen risk mode is off (req-risk-based-review REQ-11,
// AC-11.2).
func riskSummaryLine(risk *core.TaskRisk) string {
	if risk == nil {
		return ""
	}
	counts := fmt.Sprintf("needs %d agent reviews and %d human approvals; %d approvals recorded", risk.RequiredAgentReviews, risk.RequiredHumanApprovals, risk.RecordedApprovals)
	// An enforcing task short of its approvals states how many remain and
	// each author condition, as the server counts them (req-risk-based-review
	// AC-11.1, AC-11.2).
	if risk.Mode == riskpolicy.ModeEnforce && risk.RequiredHumanApprovals > 0 && !risk.ApprovalsSatisfied && risk.RemainingApprovals > 0 {
		counts += fmt.Sprintf("; %d more needed", risk.RemainingApprovals)
		switch {
		case risk.AuthorApprovalNeeded && risk.NonAuthorApprovalNeeded:
			counts += ", including a trusted author's and one from a person who is not an author"
		case risk.AuthorApprovalNeeded:
			counts += ", including a trusted author's"
		case risk.NonAuthorApprovalNeeded:
			counts += ", including one from a person who is not an author"
		}
	}
	if risk.Mode == riskpolicy.ModeEnforce && risk.AuthorWaiverNeeded {
		counts += "; a non-author must waive the trusted author's approval"
	}
	// The tier's verification scope is in effect only under enforce. Record
	// shows the scope the tier would ask for.
	switch {
	case risk.RequiredVerificationScope != "":
		counts += fmt.Sprintf("; verification scope %s", risk.RequiredVerificationScope)
	case risk.CalculatedVerificationScope != "":
		counts += fmt.Sprintf("; verification scope %s if enforced", risk.CalculatedVerificationScope)
	}
	if risk.Tier == "" {
		return fmt.Sprintf("Risk tier: not rated yet (mode %s); %s", risk.Mode, counts)
	}
	return fmt.Sprintf("Risk tier: %s from %s (mode %s): %s; %s", risk.Tier, riskSetterLabel(risk), risk.Mode, risk.Reason, counts)
}

// riskSetterLabel names the source of the rating that sets the task's tier.
// A risk agent rating also names its risk order and the model its session
// reported (req-risk-based-review AC-5.6, AC-11.2). The setter is the rating
// core.RiskTierOf selects from the ratings the server states.
func riskSetterLabel(risk *core.TaskRisk) string {
	label := riskSourceLabel(risk.Source)
	if risk.Source != core.RiskSourceRiskAgent {
		return label
	}
	setter, ok := core.RiskTierOf(risk.Ratings)
	if !ok || setter.Source != core.RiskSourceRiskAgent || setter.RiskWorkOrderID == "" {
		return label
	}
	if setter.RiskModel == "" {
		return fmt.Sprintf("%s order %s", label, setter.RiskWorkOrderID)
	}
	return fmt.Sprintf("%s order %s with model %s", label, setter.RiskWorkOrderID, setter.RiskModel)
}

// riskOrderLines states each risk order of the task with what it rates and
// its state (req-risk-based-review AC-11.2; component-risk-review, Public
// surfaces).
func riskOrderLines(risk *core.TaskRisk) []string {
	if risk == nil {
		return nil
	}
	lines := make([]string, 0, len(risk.Orders))
	for _, order := range risk.Orders {
		subject := "an unknown subject"
		switch {
		case order.Subject.PlanVersion > 0:
			subject = fmt.Sprintf("plan version %d", order.Subject.PlanVersion)
		case order.Subject.HeadSHA != "":
			subject = fmt.Sprintf("head %s against base %s", order.Subject.HeadSHA, order.Subject.BaseSHA)
		}
		line := fmt.Sprintf("Risk order %s rates %s: %s", order.WorkOrderID, subject, order.State)
		if order.Model != "" {
			line += fmt.Sprintf(" (model %s)", order.Model)
		}
		lines = append(lines, line)
	}
	return lines
}

func riskSourceLabel(source core.RiskSource) string {
	switch source {
	case core.RiskSourcePathRule:
		return "path rule"
	case core.RiskSourceReviewer:
		return "reviewer"
	case core.RiskSourcePerson:
		return "person"
	case core.RiskSourcePlan:
		return "plan"
	case core.RiskSourceRiskAgent:
		return "risk agent"
	}
	return string(source)
}

func taskRiskCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "risk",
		Short: "Inspect and raise task risk tiers",
	}
	var reason string
	raiseCmd := &cobra.Command{
		Use:   "raise <task-id> <low|medium|high> --reason <text>",
		Short: "Raise a task's risk tier",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTaskRiskRaise(newClient(), cmd.OutOrStdout(), args[0], args[1], reason)
		},
	}
	raiseCmd.Flags().StringVarP(&reason, "reason", "r", "", "required operator reason for raising the risk tier")
	cmd.AddCommand(raiseCmd)
	return cmd
}

func runTaskRiskRaise(c *client, w io.Writer, taskID, tier, reason string) error {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return fmt.Errorf("task ID is required")
	}
	parsedTier, err := riskpolicy.ParseTier(strings.TrimSpace(tier))
	if err != nil {
		return fmt.Errorf("tier must be low, medium, or high")
	}
	if strings.TrimSpace(reason) == "" {
		return fmt.Errorf("--reason is required")
	}
	risk, err := c.raiseTaskRiskTier(taskID, string(parsedTier), reason)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "raised risk tier of task %s to %s\n", taskID, parsedTier); err != nil {
		return err
	}
	if line := riskSummaryLine(risk); line != "" {
		_, err = fmt.Fprintln(w, line)
		return err
	}
	return nil
}

func taskApproveHeadCmd() *cobra.Command {
	var headSHA string
	cmd := &cobra.Command{
		Use:   "approve-head <task-id> --head <sha>",
		Short: "Record a human approval for a task's reviewed head",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTaskApproveHead(newClient(), cmd.OutOrStdout(), args[0], headSHA)
		},
	}
	cmd.Flags().StringVar(&headSHA, "head", "", "reviewed head commit SHA to approve (required)")
	return cmd
}

func runTaskApproveHead(c *client, w io.Writer, taskID, headSHA string) error {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return fmt.Errorf("task ID is required")
	}
	headSHA = strings.TrimSpace(headSHA)
	if headSHA == "" || strings.ContainsAny(headSHA, " \t\r\n") {
		return fmt.Errorf("--head is required")
	}
	result, err := c.approveTaskHead(taskID, headSHA)
	if err != nil {
		return err
	}
	return printApprovalOutcome(w, "recorded approval on", taskID, headSHA, result)
}

func taskWaiveAuthorCmd() *cobra.Command {
	var headSHA, reason string
	cmd := &cobra.Command{
		Use:   "waive-author <task-id> --head <sha> --reason <text>",
		Short: "Waive the trusted author's approval for a task's reviewed head",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTaskWaiveAuthor(newClient(), cmd.OutOrStdout(), args[0], headSHA, reason)
		},
	}
	cmd.Flags().StringVar(&headSHA, "head", "", "reviewed head commit SHA (required)")
	cmd.Flags().StringVarP(&reason, "reason", "r", "", "required operator reason for waiving author approval")
	return cmd
}

func runTaskWaiveAuthor(c *client, w io.Writer, taskID, headSHA, reason string) error {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return fmt.Errorf("task ID is required")
	}
	headSHA = strings.TrimSpace(headSHA)
	if headSHA == "" || strings.ContainsAny(headSHA, " \t\r\n") {
		return fmt.Errorf("--head is required")
	}
	if strings.TrimSpace(reason) == "" {
		return fmt.Errorf("--reason is required")
	}
	result, err := c.waiveTaskAuthorApproval(taskID, headSHA, reason)
	if err != nil {
		return err
	}
	return printApprovalOutcome(w, "waived author approval on", taskID, headSHA, result)
}

func printApprovalOutcome(w io.Writer, verb, taskID, headSHA string, result taskApprovalResult) error {
	if result.StatusCode == http.StatusAccepted {
		line := fmt.Sprintf("%s task %s for head %s; more approvals are still needed\n", verb, taskID, headSHA)
		if !result.Recorded {
			line = fmt.Sprintf("%s task %s for head %s (already recorded); more approvals are still needed\n", verb, taskID, headSHA)
		}
		if _, err := fmt.Fprint(w, line); err != nil {
			return err
		}
		if strings.TrimSpace(result.Message) != "" {
			if _, err := fmt.Fprintln(w, result.Message); err != nil {
				return err
			}
		}
	} else if result.Risk != nil && result.Risk.ApprovalsSatisfied {
		if _, err := fmt.Fprintf(w, "%s task %s for head %s; all required approvals are satisfied\n", verb, taskID, headSHA); err != nil {
			return err
		}
	} else if result.Risk != nil {
		if _, err := fmt.Fprintf(w, "%s task %s for head %s; more approvals are still needed\n", verb, taskID, headSHA); err != nil {
			return err
		}
	} else {
		if _, err := fmt.Fprintf(w, "%s task %s for head %s\n", verb, taskID, headSHA); err != nil {
			return err
		}
	}
	if line := riskSummaryLine(result.Risk); line != "" {
		_, err := fmt.Fprintln(w, line)
		return err
	}
	return nil
}
