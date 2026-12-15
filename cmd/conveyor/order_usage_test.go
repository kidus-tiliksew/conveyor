package main

import (
	"bytes"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// orderUsageRun runs conveyor order report-usage with args against a server
// that answers respond, and returns its output, its error, and the requests.
func orderUsageRun(t *testing.T, respond func(http.ResponseWriter, *http.Request), args ...string) (string, error, []orderRequest) {
	t.Helper()
	c, seen := serveOrders(t, respond)
	t.Setenv("CONVEYOR_ADDR", c.base)
	t.Setenv("CONVEYOR_API_TOKEN", "t")
	t.Setenv("CONVEYOR_WORKSPACE", "demo")
	cmd := orderCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs(append([]string{"report-usage"}, args...))
	err := cmd.Execute()
	return out.String(), err, seen()
}

// The command sends the flags the caller gave and no other field, so an
// explicit zero is sent and an omitted value is not (req-usage-telemetry
// AC-2.1, AC-2.4).
func TestOrderReportUsageMapsFlags(t *testing.T) {
	const response = `{"id":"o-1","tokens_in":10}`
	respond := func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(response)) }
	totals := []string{"o-1", "--session-id", "s-1", "--tokens-in", "10", "--tokens-out", "4"}
	for _, c := range []struct {
		name  string
		extra []string
		body  map[string]any
		out   string
	}{
		{"totals alone", nil, map[string]any{}, "reported usage for work order o-1: 10 tokens in, 4 tokens out\n"},
		{"every flag", []string{"--cache-read", "700", "--cache-write", "30", "--cost-usd", "1.25", "--model", " m-1 "},
			map[string]any{"cache_read_tokens": 700.0, "cache_write_tokens": 30.0, "cost_usd": 1.25, "model": "m-1"},
			"reported usage for work order o-1: 10 tokens in, 4 tokens out, 700 cache tokens read, 30 cache tokens written, cost $1.25, model m-1\n"},
		{"explicit zeros", []string{"--cache-read", "0", "--cache-write", "0", "--cost-usd", "0"},
			map[string]any{"cache_read_tokens": 0.0, "cache_write_tokens": 0.0, "cost_usd": 0.0},
			"reported usage for work order o-1: 10 tokens in, 4 tokens out, 0 cache tokens read, 0 cache tokens written, cost $0\n"},
		{"negative zero is zero", []string{"--cost-usd", "-0.0"}, map[string]any{"cost_usd": 0.0}, "reported usage for work order o-1: 10 tokens in, 4 tokens out, cost $0\n"},
		{"json", []string{"--json"}, map[string]any{}, response + "\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, err, requests := orderUsageRun(t, respond, append(append([]string{}, totals...), c.extra...)...)
			if err != nil || out != c.out {
				t.Fatalf("output %q err=%v, want %q", out, err, c.out)
			}
			c.body["session_id"], c.body["tokens_in"], c.body["tokens_out"] = "s-1", 10.0, 4.0
			if len(requests) != 1 || requests[0].method != http.MethodPost || requests[0].path != "/v1/work-orders/o-1/usage" || !reflect.DeepEqual(requests[0].body, c.body) {
				t.Fatalf("requests = %+v, want one with %v", requests, c.body)
			}
			if got := requests[0].header.Get("X-Workspace-ID"); got != "demo" {
				t.Fatalf("X-Workspace-ID = %q", got)
			}
		})
	}
}

// A missing or invalid flag exits with an error that names it, before any
// request, and a server refusal reaches the caller unchanged.
func TestOrderReportUsageRefusals(t *testing.T) {
	with := func(replace ...string) []string {
		values := map[string]string{"--session-id": "s-1", "--tokens-in": "1", "--tokens-out": "1"}
		for i := 0; i < len(replace); i += 2 {
			values[replace[i]] = replace[i+1]
		}
		args := []string{"o-1"}
		for name, value := range values {
			if value != "omit" {
				args = append(args, name+"="+value)
			}
		}
		return args
	}
	for _, c := range []struct {
		name string
		args []string
		want string
	}{
		{"no session flag", with("--session-id", "omit"), "session-id"},
		{"blank session", with("--session-id", " "), "--session-id"},
		{"no input total", with("--tokens-in", "omit"), "tokens-in"},
		{"no output total", with("--tokens-out", "omit"), "tokens-out"},
		{"word as a count", with("--tokens-in", "abc"), "tokens-in"},
		{"boolean as a count", with("--cache-read", "true"), "cache-read"},
		{"fractional count", with("--cache-write", "1.5"), "cache-write"},
		{"negative input", with("--tokens-in", "-1"), "--tokens-in"},
		{"negative output", with("--tokens-out", "-1"), "--tokens-out"},
		{"negative cache read", with("--cache-read", "-1"), "--cache-read"},
		{"negative cache write", with("--cache-write", "-1"), "--cache-write"},
		{"negative cost", with("--cost-usd", "-0.5"), "--cost-usd"},
		{"negative cost below float64", with("--cost-usd", "-1e-400"), "--cost-usd"},
		{"negative hexadecimal cost below float64", with("--cost-usd", "-0x1p-2000"), "--cost-usd"},
		{"word as a cost", with("--cost-usd", "abc"), "--cost-usd"},
		{"NaN cost", with("--cost-usd", "NaN"), "--cost-usd"},
		{"infinite cost", with("--cost-usd", "Inf"), "--cost-usd"},
		{"no order", []string{"--session-id=s", "--tokens-in=1", "--tokens-out=1"}, "arg"},
		{"blank order", []string{" ", "--session-id=s", "--tokens-in=1", "--tokens-out=1"}, "order ID"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err, requests := orderUsageRun(t, okJSON, c.args...)
			if err == nil || !strings.Contains(err.Error(), c.want) || len(requests) != 0 {
				t.Fatalf("err = %v with %d requests, want %q and none", err, len(requests), c.want)
			}
		})
	}
	refuse := func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "this work-order claim is no longer held by the caller", http.StatusConflict)
	}
	if _, err, _ := orderUsageRun(t, refuse, with()...); err == nil || !strings.Contains(err.Error(), "409") || !strings.Contains(err.Error(), "no longer held") {
		t.Fatalf("server refusal err = %v", err)
	}
}
