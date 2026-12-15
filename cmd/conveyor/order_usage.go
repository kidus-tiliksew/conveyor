package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/kidus-tiliksew/conveyor/internal/core"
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

// orderCostFlag is the --cost-usd value, nil until the flag is given. It
// checks the text of the flag, because a tiny negative number converts to
// negative zero and then passes a check of the converted value.
type orderCostFlag struct{ value **float64 }

func (f orderCostFlag) String() string { return "" }

func (f orderCostFlag) Type() string { return "float" }

func (f orderCostFlag) Set(text string) error {
	cost, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(cost) || math.IsInf(cost, 0) || cost < 0 || core.NegativeNumberLiteral(text) {
		return errors.New("must be a finite number that is not negative")
	}
	cost = math.Abs(cost) // negative zero is zero
	*f.value = &cost
	return nil
}

func orderReportUsageCmd() *cobra.Command {
	var in orderUsageInput
	var cacheRead, cacheWrite int64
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
			return runOrderReportUsage(newClient(), cmd.OutOrStdout(), args[0], in, asJSON)
		},
	}
	cmd.Flags().StringVar(&in.SessionID, "session-id", "", "session ID that claimed the work order (required)")
	cmd.Flags().Int64Var(&in.TokensIn, "tokens-in", 0, "cumulative input tokens (required)")
	cmd.Flags().Int64Var(&in.TokensOut, "tokens-out", 0, "cumulative output tokens (required)")
	cmd.Flags().Int64Var(&cacheRead, "cache-read", 0, "cumulative tokens read from the prompt cache")
	cmd.Flags().Int64Var(&cacheWrite, "cache-write", 0, "cumulative tokens written to the prompt cache")
	cmd.Flags().Var(orderCostFlag{&in.CostUSD}, "cost-usd", "cumulative cost in US dollars (omit it when the cost is unknown)")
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
