package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

// usageRouteBodyLimit bounds one usage report body (component-http-api
// invariant 17).
const usageRouteBodyLimit = 16 << 10

// usageNumberArgs are report_usage's numeric arguments.
var usageNumberArgs = []string{"tokens_in", "tokens_out", "cache_read_tokens", "cache_write_tokens", "cost_usd"}

// reportWorkOrderUsage handles POST /v1/work-orders/{id}/usage, the REST form
// of report_usage (req-usage-telemetry AC-2.4). It only reads the body and the
// workspace context; callMCPTool then runs the tool's own path, so REST and MCP
// share every admission, argument, and claim check.
func (s *Server) reportWorkOrderUsage(w http.ResponseWriter, r *http.Request) {
	var body struct {
		WorkspaceID      string          `json:"workspace_id"`
		SessionID        string          `json:"session_id"`
		TokensIn         json.RawMessage `json:"tokens_in"`
		TokensOut        json.RawMessage `json:"tokens_out"`
		CacheReadTokens  json.RawMessage `json:"cache_read_tokens"`
		CacheWriteTokens json.RawMessage `json:"cache_write_tokens"`
		CostUSD          json.RawMessage `json:"cost_usd"`
		Model            json.RawMessage `json:"model"`
		Harness          json.RawMessage `json:"harness"`
		RateLimit        json.RawMessage `json:"rate_limit"`
		Source           json.RawMessage `json:"source"`
	}
	if err := decodeStrictBoundedJSON(w, r, usageRouteBodyLimit, &body); err != nil {
		writeBodyDecodeError(w, err)
		return
	}
	// The body, the header, and the query can each name the workspace, and
	// sources that disagree are refused (component-http-api invariant 10).
	workspaceID := ""
	for _, source := range []string{body.WorkspaceID, r.Header.Get("X-Workspace-ID"), r.URL.Query().Get("workspace_id")} {
		source = strings.TrimSpace(source)
		if source == "" {
			continue
		}
		if workspaceID != "" && workspaceID != source {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "workspace_conflict", "message": "workspace body, header, and query disagree"})
			return
		}
		workspaceID = source
	}
	args := map[string]any{"work_order_id": chi.URLParam(r, "id"), "session_id": body.SessionID, "workspace_id": workspaceID}
	for name, raw := range map[string]json.RawMessage{
		"tokens_in": body.TokensIn, "tokens_out": body.TokensOut,
		"cache_read_tokens": body.CacheReadTokens, "cache_write_tokens": body.CacheWriteTokens,
		"cost_usd": body.CostUSD, "model": body.Model, "harness": body.Harness, "rate_limit": body.RateLimit, "source": body.Source,
	} {
		if raw == nil {
			continue
		}
		value, err := exactJSONValue(raw)
		if err != nil {
			http.Error(w, "invalid "+name, http.StatusBadRequest)
			return
		}
		args[name] = value
	}
	result, err := s.callMCPTool(r, "report_usage", args)
	if err != nil {
		writeWorkOrderToolError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// exactJSONValue decodes one JSON value and keeps each number's literal, so no
// number is rounded through float64 before its validation.
func exactJSONValue(raw json.RawMessage) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	err := decoder.Decode(&value)
	return value, err
}

// mcpExactUsageArguments replaces report_usage's decoded numbers with their
// request literals, for the same reason.
func mcpExactUsageArguments(params json.RawMessage, arguments map[string]any) error {
	var raw struct {
		Arguments map[string]json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &raw); err != nil {
		return err
	}
	for _, name := range usageNumberArgs {
		if _, number := arguments[name].(float64); number {
			arguments[name] = json.Number(strings.TrimSpace(string(raw.Arguments[name])))
		}
	}
	if _, object := arguments["rate_limit"].(map[string]any); object {
		value, err := exactJSONValue(raw.Arguments["rate_limit"])
		if err != nil {
			return err
		}
		arguments["rate_limit"] = value
	}
	return nil
}

// usageReportArg reads report_usage's arguments. tokens_in and tokens_out are
// required. A null optional argument counts as omitted. Any other value must
// have its stated type and range, and is never read as zero
// (req-usage-telemetry AC-2.3, AC-2.4).
func usageReportArg(args map[string]any) (workorder.UsageReport, error) {
	var report workorder.UsageReport
	count := func(name string) (*int64, error) {
		value, ok := args[name]
		if !ok || value == nil {
			return nil, nil
		}
		parsed, ok := usageCountArg(value)
		if !ok {
			return nil, fmt.Errorf("%s must be a whole number in range", name)
		}
		return &parsed, nil
	}
	in, err := count("tokens_in")
	if err != nil {
		return report, err
	}
	out, err := count("tokens_out")
	if err != nil {
		return report, err
	}
	if in == nil || out == nil {
		return report, errors.New("tokens_in and tokens_out are required")
	}
	report.TokensIn, report.TokensOut = *in, *out
	if report.CacheReadTokens, err = count("cache_read_tokens"); err != nil {
		return report, err
	}
	if report.CacheWriteTokens, err = count("cache_write_tokens"); err != nil {
		return report, err
	}
	if value, ok := args["cost_usd"]; ok && value != nil {
		// floatArg also reads a string, hexadecimal ones included, so a
		// quoted figure is refused first.
		_, quoted := value.(string)
		cost, valid := floatArg(value)
		if quoted || !valid {
			return report, errors.New("cost_usd must be a number")
		}
		if negativeLiteral(value) {
			return report, errors.New("cost_usd cannot be negative")
		}
		report.CostUSD = &cost
	}
	if value, ok := args["model"]; ok && value != nil {
		model, valid := value.(string)
		if !valid {
			return report, errors.New("model must be a string")
		}
		report.Model = model
	}
	if value, ok := args["harness"]; ok && value != nil {
		harness, valid := value.(string)
		if !valid {
			return report, errors.New("harness must be a string")
		}
		report.Harness = harness
	}
	if value, ok := args["rate_limit"]; ok && value != nil {
		// The decoder below matches field names in any letter case, so every
		// field is judged, not only the two names as the schema spells them.
		fields, _ := value.(map[string]any)
		for name, field := range fields {
			if negativeLiteral(field) {
				return report, fmt.Errorf("rate_limit.%s cannot be negative", strings.ToLower(name))
			}
		}
		data, marshalErr := json.Marshal(value)
		if marshalErr != nil {
			return report, fmt.Errorf("invalid rate_limit: %w", marshalErr)
		}
		var status core.RateLimitStatus
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if decodeErr := decoder.Decode(&status); decodeErr != nil {
			return report, fmt.Errorf("invalid rate_limit: %w", decodeErr)
		}
		report.RateLimit = &status
	}
	return report, report.Validate()
}

// negativeLiteral reports a number whose request literal is below zero, even
// when it is too small for float64 and converts to zero.
func negativeLiteral(value any) bool {
	literal, ok := value.(json.Number)
	return ok && core.NegativeNumberLiteral(literal.String())
}

// usageCountArg reads one token count. Unlike numberArg, it refuses a string,
// a fraction, and a value outside int64 instead of converting them.
func usageCountArg(value any) (int64, bool) {
	switch typed := value.(type) {
	case int:
		return int64(typed), true
	case float64:
		// -2^63 and 2^63 are exact float64 values; NaN fails both tests.
		return int64(typed), math.Trunc(typed) == typed && typed >= -(1<<63) && typed < 1<<63
	case json.Number:
		return exactCount(typed.String())
	}
	return 0, false
}

// exactCount reads a JSON number literal that denotes an int64 exactly, so
// 4.0 and 4e0 are 4 while 2.99999999999999999 is refused.
func exactCount(literal string) (int64, bool) {
	parts := exactReviewSeatsLiteral.FindStringSubmatch(literal)
	if parts == nil {
		return 0, false
	}
	exponent := 0
	if parts[4] != "" {
		parsed, err := strconv.Atoi(parts[4])
		if err != nil || parsed > 1000 || parsed < -1000 {
			return 0, false
		}
		exponent = parsed
	}
	digits, point := parts[2]+parts[3], max(len(parts[2])+exponent, 0)
	if point < len(digits) {
		if strings.Trim(digits[point:], "0") != "" {
			return 0, false
		}
		digits = digits[:point]
	} else {
		digits += strings.Repeat("0", point-len(digits))
	}
	if digits = strings.TrimLeft(digits, "0"); digits == "" {
		return 0, true
	}
	parsed, err := strconv.ParseInt(parts[1]+digits, 10, 64)
	return parsed, err == nil
}
