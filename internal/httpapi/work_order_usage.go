package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// reportWorkOrderUsage handles POST /v1/work-orders/{id}/usage.
// It accepts cumulative BYOA token, cache, cost, resolved model, and optional
// provider rate-limit telemetry and delegates to the same claim-bound
// report_usage path as MCP.
func (s *Server) reportWorkOrderUsage(w http.ResponseWriter, r *http.Request) {
	b, err := io.ReadAll(io.LimitReader(r.Body, 16385))
	if err != nil || len(b) > 16384 {
		http.Error(w, "invalid usage arguments", http.StatusBadRequest)
		return
	}
	var body struct {
		WorkspaceID      string                `json:"workspace_id,omitempty"`
		SessionID        string                `json:"session_id"`
		TokensIn         int64                 `json:"tokens_in"`
		TokensOut        int64                 `json:"tokens_out"`
		CacheReadTokens  int64                 `json:"cache_read_tokens,omitempty"`
		CacheWriteTokens int64                 `json:"cache_write_tokens,omitempty"`
		CostUSD          *float64              `json:"cost_usd,omitempty"`
		Model            string                `json:"model,omitempty"`
		RateLimit        *core.RateLimitStatus `json:"rate_limit,omitempty"`
	}
	if err = core.DecodeVerificationRequest(b, &body); err != nil {
		http.Error(w, "invalid usage arguments", http.StatusBadRequest)
		return
	}
	workspaceID := strings.TrimSpace(body.WorkspaceID)
	if workspaceID == "" {
		workspaceID = strings.TrimSpace(r.Header.Get("X-Conveyor-Workspace"))
	}
	if workspaceID == "" {
		workspaceID = strings.TrimSpace(r.URL.Query().Get("workspace_id"))
	}
	args := map[string]any{
		"work_order_id":      chi.URLParam(r, "id"),
		"session_id":         body.SessionID,
		"tokens_in":          float64(body.TokensIn),
		"tokens_out":         float64(body.TokensOut),
		"cache_read_tokens":  float64(body.CacheReadTokens),
		"cache_write_tokens": float64(body.CacheWriteTokens),
	}
	if workspaceID != "" {
		args["workspace_id"] = workspaceID
	}
	if body.CostUSD != nil {
		args["cost_usd"] = *body.CostUSD
	}
	if strings.TrimSpace(body.Model) != "" {
		args["model"] = body.Model
	}
	if body.RateLimit != nil {
		raw, marshalErr := json.Marshal(body.RateLimit)
		if marshalErr != nil {
			http.Error(w, "invalid rate_limit", http.StatusBadRequest)
			return
		}
		var rl map[string]any
		if unmarshalErr := json.Unmarshal(raw, &rl); unmarshalErr != nil {
			http.Error(w, "invalid rate_limit", http.StatusBadRequest)
			return
		}
		args["rate_limit"] = rl
	}
	result, err := s.callMCPTool(r, "report_usage", args)
	if err != nil {
		writeWorkOrderToolError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}
