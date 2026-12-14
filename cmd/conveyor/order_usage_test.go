package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRunOrderReportUsage(t *testing.T) {
	t.Parallel()
	var gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if r.Method != http.MethodPost {
			t.Errorf("method=%s", r.Method)
		}
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"ord-1","tokens_in":100,"tokens_out":50,"cost_usd":0.12}`))
	}))
	defer srv.Close()

	c := &client{base: srv.URL, token: "pat-test", workspace: "ws-1"}
	cost := 0.12
	var out bytes.Buffer
	err := runOrderReportUsage(c, &out, "ord-1", orderUsageInput{
		SessionID:        "sess-1",
		TokensIn:         100,
		TokensOut:        50,
		CacheReadTokens:  300,
		CacheWriteTokens: 40,
		CostUSD:          &cost,
		Model:            "claude-sonnet-4-6",
	}, false)
	if err != nil {
		t.Fatalf("runOrderReportUsage: %v", err)
	}
	if gotPath != "/v1/work-orders/ord-1/usage" {
		t.Fatalf("path=%q", gotPath)
	}
	if gotBody["session_id"] != "sess-1" || gotBody["workspace_id"] != "ws-1" || gotBody["tokens_in"] != float64(100) || gotBody["tokens_out"] != float64(50) || gotBody["cache_read_tokens"] != float64(300) || gotBody["cache_write_tokens"] != float64(40) || gotBody["cost_usd"] != 0.12 || gotBody["model"] != "claude-sonnet-4-6" {
		t.Fatalf("unexpected payload: %+v", gotBody)
	}
	if !strings.Contains(out.String(), "reported usage for work order ord-1") {
		t.Fatalf("unexpected human output: %q", out.String())
	}
}
