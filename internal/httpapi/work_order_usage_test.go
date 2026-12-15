package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// usageRouteFixture serves usageReportFixture's claimed order over HTTP, with
// the claiming person's token and another person's.
func usageRouteFixture(t *testing.T) (http.Handler, store.Store, context.Context, string) {
	t.Helper()
	server, st, _, orderID := usageReportFixture(t)
	server.Credentials = staticCredentialVerifier{
		"owner-pat":   {ID: "pat-owner", OwnerUserID: "owner", Kind: core.CredentialUser, Scope: core.CredentialScopeUser},
		"foreign-pat": {ID: "pat-foreign", OwnerUserID: "foreign", Kind: core.CredentialUser, Scope: core.CredentialScopeUser},
	}
	return server.Handler(), st, store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo"), orderID
}

// usageCall sends one report through REST or MCP and returns the HTTP status,
// the response text, and whether the report was refused.
func usageCall(t *testing.T, handler http.Handler, channel, orderID, token, arguments string) (int, string, bool) {
	t.Helper()
	path, body := "/v1/work-orders/"+orderID+"/usage", arguments
	if channel == "mcp" {
		path = "/mcp"
		body = fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"report_usage","arguments":{"work_order_id":%q,%s}}`, orderID, strings.TrimPrefix(arguments, "{"))
	}
	if !json.Valid([]byte(body)) {
		t.Fatalf("the %s request is not valid JSON: %s", channel, body)
	}
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	text := response.Body.String()
	refused := response.Code != http.StatusOK
	if channel == "mcp" {
		refused = strings.Contains(text, `"isError":true`) || strings.Contains(text, `"error":{`)
	}
	return response.Code, text, refused
}

// Both transports store every figure, keep omitted optional figures, and tell
// a zero cost from an omitted one (req-usage-telemetry AC-2.1, AC-2.4).
func TestUsageReportStoresOptionalTelemetryOverRESTAndMCP(t *testing.T) {
	for _, channel := range []string{"rest", "mcp"} {
		t.Run(channel, func(t *testing.T) {
			handler, st, ctx, orderID := usageRouteFixture(t)
			cost := func(value float64) *float64 { return &value }
			for _, step := range []struct {
				name, fields          string
				in, out, read, write  int64
				cost                  *float64
				resolved              string
				eventHas, eventHasNot []string
			}{
				{name: "totals alone", fields: `"tokens_in":100,"tokens_out":20`, in: 100, out: 20, eventHasNot: []string{"cost_usd", "cache_read_tokens", "cache_write_tokens", "resolved_model"}},
				{name: "every figure", fields: `"tokens_in":200,"tokens_out":40,"cache_read_tokens":9007199254740993,"cache_write_tokens":5,"cost_usd":0.75,"model":" claude-opus-5-5 "`, in: 200, out: 40, read: 9007199254740993, write: 5, cost: cost(0.75), resolved: "claude-opus-5-5",
					eventHas: []string{`"cost_usd":0.75`, `"cache_read_tokens":9007199254740993`, `"cache_write_tokens":5`, `"resolved_model":"claude-opus-5-5"`}},
				{name: "omitted and null keep stored figures", fields: `"tokens_in":300,"tokens_out":60,"cache_write_tokens":null,"cost_usd":null,"model":null`, in: 300, out: 60, read: 9007199254740993, write: 5, cost: cost(0.75), resolved: "claude-opus-5-5", eventHasNot: []string{"cost_usd", "cache_read_tokens"}},
				{name: "explicit zeros", fields: `"tokens_in":0,"tokens_out":0,"cache_read_tokens":0,"cache_write_tokens":0.0,"cost_usd":0`, cost: cost(0), resolved: "claude-opus-5-5", eventHas: []string{`"cost_usd":0`, `"cache_read_tokens":0`}},
			} {
				_, text, refused := usageCall(t, handler, channel, orderID, "owner-pat", `{"workspace_id":"demo","session_id":"usage-session",`+step.fields+`}`)
				if refused {
					t.Fatalf("%s refused: %s", step.name, text)
				}
				order, err := st.GetWorkOrder(ctx, orderID)
				if err != nil {
					t.Fatal(err)
				}
				job, ok, err := st.GetLatestJob(ctx, order.TaskID)
				if err != nil || !ok {
					t.Fatalf("job ok=%t err=%v", ok, err)
				}
				if order.TokensIn != step.in || order.TokensOut != step.out || order.CacheReadTokens != step.read || order.CacheWriteTokens != step.write || !reflect.DeepEqual(order.KnownCostUSD(), step.cost) || order.ResolvedModel != step.resolved || order.Model != "claude-opus-5-5" || !order.UsageReported || !order.SelfReported {
					t.Fatalf("%s: order = %+v", step.name, order)
				}
				if job.TokensIn != step.in || job.TokensOut != step.out || job.CacheReadTokens != step.read || job.CacheWriteTokens != step.write || !reflect.DeepEqual(job.CostUSD, step.cost) {
					t.Fatalf("%s: job = %+v", step.name, job)
				}
				if channel == "rest" {
					var wire map[string]any
					if err := json.Unmarshal([]byte(text), &wire); err != nil {
						t.Fatal(err)
					}
					if _, present := wire["cost_usd"]; present != (step.cost != nil) {
						t.Fatalf("%s: response cost presence = %t: %s", step.name, present, text)
					}
				}
				events, err := st.ListEvents(ctx, order.TaskID)
				if err != nil {
					t.Fatal(err)
				}
				var payload string
				for _, event := range events {
					if event.Kind == "work_order.usage_reported" {
						payload = string(event.Payload)
						if event.JobID != order.JobID {
							t.Fatalf("event job = %q", event.JobID)
						}
					}
				}
				for _, want := range append(step.eventHas, `"self_reported":true`) {
					if !strings.Contains(payload, want) {
						t.Fatalf("%s: event lacks %s: %s", step.name, want, payload)
					}
				}
				for _, unwanted := range step.eventHasNot {
					if strings.Contains(payload, unwanted) {
						t.Fatalf("%s: event carries %s: %s", step.name, unwanted, payload)
					}
				}
			}
		})
	}
}

// A malformed, quoted, fractional, out-of-range, or negative figure is refused
// by name. The order, the job, and the events stay as an earlier report with
// a cost left them, also for a negative cost that float64 rounds to zero
// (req-usage-telemetry AC-2.3, AC-2.4).
func TestUsageReportRefusesMalformedFiguresOverRESTAndMCP(t *testing.T) {
	type refusal struct{ fields, message string }
	var cases []refusal
	for _, name := range []string{"tokens_in", "tokens_out", "cache_read_tokens", "cache_write_tokens"} {
		for _, value := range []string{`true`, `"abc"`, `""`, `"12"`, `"0"`, `"-1"`, `[1]`, `{}`, `1.5`, `"1.5"`, `1.00000000000000000001`, `9223372036854775808`, `1e300`} {
			cases = append(cases, refusal{usageFields(name, value), name})
		}
		cases = append(cases, refusal{usageFields(name, `-1`), "negative"})
	}
	for value, message := range map[string]string{`true`: "cost_usd", `[]`: "cost_usd", `-0.01`: "negative", `-1e-400`: "negative", `-0.0000001E-999`: "negative", `"abc"`: "cost_usd", `""`: "cost_usd", `"0"`: "cost_usd", `"0.5"`: "cost_usd", `"0x1p2"`: "cost_usd", `"NaN"`: "cost_usd", `"Inf"`: "cost_usd", `"-Inf"`: "cost_usd"} {
		cases = append(cases, refusal{usageFields("cost_usd", value), message})
	}
	cases = append(cases,
		refusal{usageFields("model", `7`), "model"}, refusal{usageFields("model", `"`+strings.Repeat("m", 257)+`"`), "model"}, refusal{usageFields("model", `"a\u0000b"`), "model"},
		refusal{`"tokens_out":1`, "required"}, refusal{`"tokens_in":1`, "required"}, refusal{usageFields("tokens_in", `null`), "required"},
		refusal{usageFields("rate_limit", `{"status":""}`), "rate_limit"}, refusal{usageFields("rate_limit", `{"unknown":1}`), "rate_limit"}, refusal{usageFields("rate_limit", `"limited"`), "rate_limit"},
		refusal{usageFields("rate_limit", `{"status":"ok","limit":-1e-400}`), "rate_limit.limit cannot be negative"}, refusal{usageFields("rate_limit", `{"status":"ok","remaining":-1e-400}`), "rate_limit.remaining cannot be negative"},
		refusal{usageFields("rate_limit", `{"status":"ok","Limit":-1e-400}`), "rate_limit.limit cannot be negative"}, refusal{usageFields("rate_limit", `{"status":"ok","REMAINING":-1e-400}`), "rate_limit.remaining cannot be negative"},
	)
	for _, channel := range []string{"rest", "mcp"} {
		t.Run(channel, func(t *testing.T) {
			handler, st, ctx, orderID := usageRouteFixture(t)
			if _, text, refused := usageCall(t, handler, channel, orderID, "owner-pat", `{"workspace_id":"demo","session_id":"usage-session","tokens_in":5,"tokens_out":6,"cost_usd":1.25}`); refused {
				t.Fatalf("the earlier report: %s", text)
			}
			before, err := st.GetWorkOrder(ctx, orderID)
			if err != nil || before.CostUSD != 1.25 {
				t.Fatalf("stored cost = %v err=%v", before.CostUSD, err)
			}
			eventsBefore, err := st.ListEvents(ctx, before.TaskID)
			if err != nil {
				t.Fatal(err)
			}
			jobsBefore, err := st.ListJobs(ctx, before.TaskID)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range cases {
				status, text, refused := usageCall(t, handler, channel, orderID, "owner-pat", `{"workspace_id":"demo","session_id":"usage-session",`+c.fields+`}`)
				if !refused || !strings.Contains(text, c.message) || (channel == "rest" && status != http.StatusBadRequest) {
					t.Errorf("%s: status=%d refused=%t body=%s, want a refusal naming %q", c.fields, status, refused, text, c.message)
				}
			}
			after, err := st.GetWorkOrder(ctx, orderID)
			if err != nil {
				t.Fatal(err)
			}
			eventsAfter, err := st.ListEvents(ctx, before.TaskID)
			if err != nil {
				t.Fatal(err)
			}
			jobsAfter, err := st.ListJobs(ctx, before.TaskID)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, after) || !reflect.DeepEqual(jobsBefore, jobsAfter) || len(eventsBefore) != len(eventsAfter) {
				t.Fatalf("a refused report wrote state: before %+v %+v after %+v %+v, events %d to %d", before, jobsBefore, after, jobsAfter, len(eventsBefore), len(eventsAfter))
			}
		})
	}
}

// usageFields is a valid report's fields with name set to value.
func usageFields(name, value string) string {
	fields := []string{}
	for _, total := range []string{"tokens_in", "tokens_out"} {
		if total != name {
			fields = append(fields, `"`+total+`":1`)
		}
	}
	return strings.Join(append(fields, `"`+name+`":`+value), ",")
}

// The route reads the workspace from the body, the X-Workspace-ID header, or
// the query, refuses sources that disagree, and shares the claim checks and
// answers of the other claim-bound routes (req-usage-telemetry AC-2.4;
// component-http-api invariants 10, 12, and 17).
func TestWorkOrderUsageRouteAdmission(t *testing.T) {
	const figures = `"session_id":"usage-session","tokens_in":1,"tokens_out":1`
	for _, c := range []struct {
		name, token, body, header, query string
		status                           int
		contains                         string
	}{
		{"body workspace", "owner-pat", `{"workspace_id":"demo",` + figures + `}`, "", "", http.StatusOK, `"tokens_in":1`},
		{"X-Workspace-ID alone", "owner-pat", `{` + figures + `}`, "demo", "", http.StatusOK, `"tokens_in":1`},
		{"query workspace", "owner-pat", `{` + figures + `}`, "", "demo", http.StatusOK, `"tokens_in":1`},
		{"three sources agree", "owner-pat", `{"workspace_id":"demo",` + figures + `}`, "demo", "demo", http.StatusOK, `"tokens_in":1`},
		{"header disagrees", "owner-pat", `{"workspace_id":"demo",` + figures + `}`, "other", "", http.StatusBadRequest, "workspace_conflict"},
		{"query disagrees", "owner-pat", `{` + figures + `}`, "demo", "other", http.StatusBadRequest, "workspace_conflict"},
		{"foreign workspace", "owner-pat", `{` + figures + `}`, "other", "", http.StatusNotFound, "workspace_not_found"},
		{"no credential", "", `{` + figures + `}`, "demo", "", http.StatusUnauthorized, "unauthorized"},
		{"unknown credential", "unknown", `{` + figures + `}`, "demo", "", http.StatusUnauthorized, "unauthorized"},
		{"another person", "foreign-pat", `{` + figures + `}`, "demo", "", http.StatusConflict, "does not hold"},
		{"another session", "owner-pat", `{"session_id":"other-session","tokens_in":1,"tokens_out":1}`, "demo", "", http.StatusConflict, "no longer held"},
		{"no session", "owner-pat", `{"tokens_in":1,"tokens_out":1}`, "demo", "", http.StatusConflict, "no longer held"},
		{"retired source", "owner-pat", `{` + figures + `,"source":"worker_fallback"}`, "demo", "", http.StatusBadRequest, "retired"},
		{"unknown field", "owner-pat", `{` + figures + `,"cost":1}`, "demo", "", http.StatusBadRequest, "cost"},
		{"not an object", "owner-pat", `[]`, "demo", "", http.StatusBadRequest, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			handler, st, ctx, orderID := usageRouteFixture(t)
			path := "/v1/work-orders/" + orderID + "/usage"
			if c.query != "" {
				path += "?workspace_id=" + c.query
			}
			request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(c.body))
			if c.token != "" {
				request.Header.Set("Authorization", "Bearer "+c.token)
			}
			if c.header != "" {
				request.Header.Set("X-Workspace-ID", c.header)
			}
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != c.status || !strings.Contains(response.Body.String(), c.contains) {
				t.Fatalf("status=%d body=%s, want %d with %q", response.Code, response.Body.String(), c.status, c.contains)
			}
			order, err := st.GetWorkOrder(ctx, orderID)
			if err != nil || order.UsageReported != (c.status == http.StatusOK) {
				t.Fatalf("usage reported = %t err=%v after status %d", order.UsageReported, err, response.Code)
			}
		})
	}
}

// The claiming session reports after its order completed, over both
// transports, and no other session or person can (req-usage-telemetry
// AC-2.4).
func TestUsageReportAfterCompletionOverRESTAndMCP(t *testing.T) {
	for _, channel := range []string{"rest", "mcp"} {
		t.Run(channel, func(t *testing.T) {
			handler, st, ctx, orderID := usageRouteFixture(t)
			completed, err := st.GetWorkOrder(ctx, orderID)
			if err != nil {
				t.Fatal(err)
			}
			completed.State = core.WorkOrderCompleted
			if err = storetest.For(st).UpdateWorkOrder(ctx, completed, core.WorkOrderCmdSubmitSpec); err != nil {
				t.Fatal(err)
			}
			for _, foreign := range []struct{ token, session string }{{"foreign-pat", "usage-session"}, {"owner-pat", "other-session"}} {
				if _, text, refused := usageCall(t, handler, channel, orderID, foreign.token, `{"workspace_id":"demo","session_id":"`+foreign.session+`","tokens_in":9,"tokens_out":9}`); !refused {
					t.Fatalf("%+v reported on a completed order: %s", foreign, text)
				}
			}
			if _, text, refused := usageCall(t, handler, channel, orderID, "owner-pat", `{"workspace_id":"demo","session_id":"usage-session","tokens_in":70,"tokens_out":30,"cost_usd":1.5}`); refused {
				t.Fatalf("late report refused: %s", text)
			}
			order, err := st.GetWorkOrder(ctx, orderID)
			if err != nil || order.State != core.WorkOrderCompleted || order.TokensIn != 70 || order.TokensOut != 30 || order.CostUSD != 1.5 {
				t.Fatalf("order = %+v err=%v", order, err)
			}
		})
	}
}
