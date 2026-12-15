package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"

	"github.com/spf13/cobra"
)

// orderUsageInput is one usage report. A nil field was not given on the
// command line and is not sent, so the server keeps its stored value and an
// unknown cost never becomes a zero (req-usage-telemetry AC-2.1, AC-2.4).
type orderUsageInput struct {
	SessionID        string   `json:"session_id"`
	TokensIn         int64    `json:"tokens_in"`
	TokensOut        int64    `json:"tokens_out"`
	CacheReadTokens  *int64   `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens *int64   `json:"cache_write_tokens,omitempty"`
	CostUSD          *float64 `json:"cost_usd,omitempty"`
	Model            string   `json:"model,omitempty"`
}

func orderReportUsageCmd() *cobra.Command {
	var in orderUsageInput
	var cacheRead, cacheWrite int64
	var cost float64
	asJSON := false
	cmd := &cobra.Command{
		Use:   "report-usage <order-id>",
		Short: "Report token usage for a work order that your session claimed",
		Long: "Sends cumulative usage to POST /v1/work-orders/{id}/usage. Each report replaces the earlier totals. The server keeps the stored value of each optional flag that you omit. " +
			"The session that claimed the work order can report while the order is claimed, submitted, or completed. Usage is telemetry only, and no gate reads it.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			flags := cmd.Flags()
			if flags.Changed("cache-read") {
				in.CacheReadTokens = &cacheRead
			}
			if flags.Changed("cache-write") {
				in.CacheWriteTokens = &cacheWrite
			}
			if flags.Changed("cost-usd") {
				in.CostUSD = &cost
			}
			return runOrderReportUsage(newClient(), cmd.OutOrStdout(), args[0], in, asJSON)
		},
	}
	cmd.Flags().StringVar(&in.SessionID, "session-id", "", "session ID that claimed the work order (required)")
	cmd.Flags().Int64Var(&in.TokensIn, "tokens-in", 0, "cumulative input tokens (required)")
	cmd.Flags().Int64Var(&in.TokensOut, "tokens-out", 0, "cumulative output tokens (required)")
	cmd.Flags().Int64Var(&cacheRead, "cache-read", 0, "cumulative tokens read from the prompt cache")
	cmd.Flags().Int64Var(&cacheWrite, "cache-write", 0, "cumulative tokens written to the prompt cache")
	cmd.Flags().Float64Var(&cost, "cost-usd", 0, "cumulative cost in US dollars (omit it when the cost is unknown)")
	cmd.Flags().StringVar(&in.Model, "model", "", "model that the harness resolved")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the server body verbatim")
	for _, name := range []string{"session-id", "tokens-in", "tokens-out"} {
		if err := cmd.MarkFlagRequired(name); err != nil {
			panic(err)
		}
	}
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
	for _, count := range []struct {
		flag  string
		value *int64
	}{{"--tokens-in", &in.TokensIn}, {"--tokens-out", &in.TokensOut}, {"--cache-read", in.CacheReadTokens}, {"--cache-write", in.CacheWriteTokens}} {
		if count.value != nil && *count.value < 0 {
			return fmt.Errorf("%s cannot be negative", count.flag)
		}
	}
	// JSON has no form for NaN or an infinity, so the command refuses them.
	if in.CostUSD != nil && (math.IsNaN(*in.CostUSD) || math.IsInf(*in.CostUSD, 0) || *in.CostUSD < 0) {
		return fmt.Errorf("--cost-usd must be a finite number that is not negative")
	}
	in.Model = strings.TrimSpace(in.Model)
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	var response json.RawMessage
	if err := c.do(http.MethodPost, "/v1/work-orders/"+url.PathEscape(orderID)+"/usage", body, &response); err != nil {
		return err
	}
	human := fmt.Sprintf("reported usage for work order %s: %d tokens in, %d tokens out", orderID, in.TokensIn, in.TokensOut)
	if in.CacheReadTokens != nil {
		human += fmt.Sprintf(", %d cache tokens read", *in.CacheReadTokens)
	}
	if in.CacheWriteTokens != nil {
		human += fmt.Sprintf(", %d cache tokens written", *in.CacheWriteTokens)
	}
	if in.CostUSD != nil {
		human += fmt.Sprintf(", cost $%g", *in.CostUSD)
	}
	if in.Model != "" {
		human += ", model " + in.Model
	}
	return writeOrderResult(w, response, asJSON, human)
}
