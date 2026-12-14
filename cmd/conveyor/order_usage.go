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

type orderUsageInput struct {
	SessionID        string
	TokensIn         int64
	TokensOut        int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	CostUSD          *float64
	Model            string
}

func orderReportUsageCmd() *cobra.Command {
	var sessionID, model string
	var tokensIn, tokensOut, cacheRead, cacheWrite int64
	var costUSD float64
	asJSON := false
	cmd := &cobra.Command{
		Use:   "report-usage <order-id>",
		Short: "Report cumulative token, cache, cost, and model telemetry for a work order",
		Long:  "Posts cumulative self-reported usage telemetry to POST /v1/work-orders/{id}/usage.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			in := orderUsageInput{
				SessionID:        sessionID,
				TokensIn:         tokensIn,
				TokensOut:        tokensOut,
				CacheReadTokens:  cacheRead,
				CacheWriteTokens: cacheWrite,
				Model:            model,
			}
			if cmd.Flags().Changed("cost-usd") {
				cost := costUSD
				in.CostUSD = &cost
			}
			return runOrderReportUsage(newClient(), cmd.OutOrStdout(), args[0], in, asJSON)
		},
	}
	cmd.Flags().StringVar(&sessionID, "session-id", "", "claiming session ID (required)")
	cmd.Flags().Int64Var(&tokensIn, "tokens-in", 0, "cumulative input tokens")
	cmd.Flags().Int64Var(&tokensOut, "tokens-out", 0, "cumulative output tokens")
	cmd.Flags().Int64Var(&cacheRead, "cache-read", 0, "cumulative cache read tokens")
	cmd.Flags().Int64Var(&cacheWrite, "cache-write", 0, "cumulative cache write tokens")
	cmd.Flags().Float64Var(&costUSD, "cost-usd", 0, "cumulative cost in USD")
	cmd.Flags().StringVar(&model, "model", "", "resolved model identifier")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the server body verbatim")
	_ = cmd.MarkFlagRequired("session-id")
	return cmd
}

func runOrderReportUsage(c *client, w io.Writer, orderID string, in orderUsageInput, asJSON bool) error {
	orderID = strings.TrimSpace(orderID)
	if orderID == "" {
		return fmt.Errorf("order ID is required")
	}
	if strings.TrimSpace(in.SessionID) == "" {
		return fmt.Errorf("--session-id is required")
	}
	if in.TokensIn < 0 || in.TokensOut < 0 || in.CacheReadTokens < 0 || in.CacheWriteTokens < 0 {
		return fmt.Errorf("token counts cannot be negative")
	}
	if in.CostUSD != nil && *in.CostUSD < 0 {
		return fmt.Errorf("--cost-usd cannot be negative")
	}
	payload := map[string]any{
		"session_id": in.SessionID,
		"tokens_in":  in.TokensIn,
		"tokens_out": in.TokensOut,
	}
	if c.workspace != "" {
		payload["workspace_id"] = c.workspace
	}
	if in.CacheReadTokens > 0 {
		payload["cache_read_tokens"] = in.CacheReadTokens
	}
	if in.CacheWriteTokens > 0 {
		payload["cache_write_tokens"] = in.CacheWriteTokens
	}
	if in.CostUSD != nil {
		payload["cost_usd"] = *in.CostUSD
	}
	if model := strings.TrimSpace(in.Model); model != "" {
		payload["model"] = model
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	var response json.RawMessage
	if err := c.do(http.MethodPost, "/v1/work-orders/"+url.PathEscape(orderID)+"/usage", body, &response); err != nil {
		return err
	}
	human := fmt.Sprintf("reported usage for work order %s (in=%d out=%d", orderID, in.TokensIn, in.TokensOut)
	if in.CacheReadTokens > 0 || in.CacheWriteTokens > 0 {
		human += fmt.Sprintf(" cache_read=%d cache_write=%d", in.CacheReadTokens, in.CacheWriteTokens)
	}
	if in.CostUSD != nil {
		human += fmt.Sprintf(" cost_usd=%.4f", *in.CostUSD)
	}
	if model := strings.TrimSpace(in.Model); model != "" {
		human += fmt.Sprintf(" model=%s", model)
	}
	human += ")"
	return writeOrderResult(w, response, asJSON, human)
}
