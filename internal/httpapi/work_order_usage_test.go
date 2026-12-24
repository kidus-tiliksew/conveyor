package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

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

// usageHarnessSecrets is a secret source that counts its reads. The redactor
// caches only sources that are pointers, so a second resolution of this value
// shows in the count.
type usageHarnessSecrets struct {
	values []string
	reads  *int
}

func (s usageHarnessSecrets) ListGitHubAppKeysForRedaction(context.Context) ([]string, error) {
	*s.reads++
	return s.values, nil
}

// usageHarnessSnapshot is every record that a usage report could reach. text is
// their JSON, taken at the read, so a later write through a shared pointer
// shows too.
type usageHarnessSnapshot struct {
	order  core.WorkOrder
	jobs   []core.Job
	task   core.Task
	events []core.Event
	text   string
}

type usageHarnessFixture struct {
	handler          http.Handler
	st               store.Store
	ctx              context.Context
	channel, orderID string
	reads            *int
}

func newUsageHarnessFixture(t *testing.T, channel string, secrets []string) usageHarnessFixture {
	t.Helper()
	server, st, _, orderID := usageReportFixture(t)
	server.Credentials = staticCredentialVerifier{
		"owner-pat": {ID: "pat-owner", OwnerUserID: "owner", Kind: core.CredentialUser, Scope: core.CredentialScopeUser},
	}
	reads := new(int)
	server.WorkOrders.RedactionSecrets = usageHarnessSecrets{values: secrets, reads: reads}
	return usageHarnessFixture{
		handler: server.Handler(), st: st, channel: channel, orderID: orderID, reads: reads,
		ctx: store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo"),
	}
}

func (f usageHarnessFixture) snapshot(t *testing.T) usageHarnessSnapshot {
	t.Helper()
	order, err := f.st.GetWorkOrder(f.ctx, f.orderID)
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := f.st.ListJobs(f.ctx, order.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	task, err := f.st.GetTask(f.ctx, order.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	events, err := f.st.ListEvents(f.ctx, order.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	return usageHarnessSnapshot{order: order, jobs: jobs, task: task, events: events, text: usageHarnessJSON(t, order, jobs, task, events)}
}

func usageHarnessJSON(t *testing.T, records ...any) string {
	t.Helper()
	text, err := json.Marshal(records)
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

// usageHarnessReport is one report and what an accepted one leaves behind.
// harness is raw JSON with its key, so a case can omit or repeat the key.
type usageHarnessReport struct {
	tokensIn, tokensOut    int64
	harness, model, status string
	wantHarness            string
	wantModel, wantStatus  string
	wantRedactions         core.RedactionStats
	harmless, hidden       []string
}

func (f usageHarnessFixture) send(t *testing.T, r usageHarnessReport) (int, string, bool) {
	t.Helper()
	fields := fmt.Sprintf(`"workspace_id":"demo","session_id":"usage-session","tokens_in":%d,"tokens_out":%d,"cache_read_tokens":7,"cache_write_tokens":8,"cost_usd":0.25,"model":%q,"rate_limit":{"status":%q,"limit":100,"remaining":3}`, r.tokensIn, r.tokensOut, r.model, r.status)
	if r.harness != "" {
		fields += "," + r.harness
	}
	return usageCall(t, f.handler, f.channel, f.orderID, "owner-pat", "{"+fields+"}")
}

// accept sends r and requires one new event with exactly the wanted payload,
// and stored records that changed only in the reported usage.
func (f usageHarnessFixture) accept(t *testing.T, r usageHarnessReport) {
	t.Helper()
	before := f.snapshot(t)
	*f.reads = 0
	_, text, refused := f.send(t, r)
	if refused {
		t.Fatalf("the report was refused: %s", text)
	}
	after := f.snapshot(t)
	added := len(before.events)
	if len(after.events) < added || !reflect.DeepEqual(after.events[:added], before.events) {
		t.Fatalf("the report took the task from %d to %d events and changed an earlier one", added, len(after.events))
	}
	// The store writes its own order and job events beside the report's.
	var kinds []string
	var event core.Event
	for _, next := range after.events[added:] {
		kinds = append(kinds, next.Kind)
		if next.Kind == "work_order.usage_reported" {
			event = next
		}
	}
	if slices.Sort(kinds); !slices.Equal(kinds, []string{"job.updated", "work_order.updated", "work_order.usage_reported"}) {
		t.Fatalf("the report added events %v, want one usage event beside the order's and the job's", kinds)
	}
	if event.TaskID != before.order.TaskID || event.JobID != before.order.JobID {
		t.Fatalf("the usage event names task %q and job %q", event.TaskID, event.JobID)
	}
	var payload map[string]any
	if err := json.Unmarshal(event.Payload, &payload); err != nil {
		t.Fatal(err)
	}

	got, present := payload["harness"]
	if present != (r.wantHarness != "") {
		t.Fatalf("event harness key present = %t with %v, want %q", present, got, r.wantHarness)
	}
	if name, _ := got.(string); name != r.wantHarness {
		t.Fatalf("event harness = %q with %d characters, want %q with %d", name, utf8.RuneCountInString(name), r.wantHarness, utf8.RuneCountInString(r.wantHarness))
	}
	for _, part := range r.harmless {
		if name, _ := got.(string); !strings.Contains(name, part) {
			t.Fatalf("event harness %q lost %q", name, part)
		}
	}
	want := map[string]any{
		"work_order_id": f.orderID, "tokens_in": float64(r.tokensIn), "tokens_out": float64(r.tokensOut), "cache_read_tokens": 7.0, "cache_write_tokens": 8.0,
		"cost_usd": 0.25, "resolved_model": r.wantModel, "self_reported": true,
		"rate_limit": map[string]any{"status": r.wantStatus, "limit": 100.0, "remaining": 3.0},
	}
	if r.wantHarness != "" {
		want["harness"] = r.wantHarness
	}
	if removed := r.wantRedactions; removed.Total() > 0 {
		want["redactions"] = map[string]any{"exact": float64(removed.Exact), "encoded": float64(removed.Encoded), "pattern": float64(removed.Pattern), "entropy": float64(removed.Entropy)}
	}
	if !reflect.DeepEqual(payload["redactions"], want["redactions"]) {
		t.Fatalf("event redactions = %v, want %v", payload["redactions"], want["redactions"])
	}
	if !reflect.DeepEqual(payload, want) {
		t.Fatalf("event payload = %v, want %v", payload, want)
	}
	for index, fragment := range r.hidden {
		if strings.Contains(string(event.Payload), fragment) || strings.Contains(after.text, fragment) || strings.Contains(text, fragment) {
			t.Fatalf("the event, a stored record, or the answer exposes secret fragment %d", index)
		}
	}

	if after.order.Agent != "claude-code" || after.order.Agent != before.order.Agent {
		t.Fatalf("stored agent = %q, want the claimed %q", after.order.Agent, before.order.Agent)
	}
	if after.order.ResolvedModel != r.wantModel {
		t.Fatalf("stored resolved model = %q, want %q", after.order.ResolvedModel, r.wantModel)
	}
	limit, remaining := 100.0, 3.0
	order := before.order
	order.TokensIn, order.TokensOut, order.CacheReadTokens, order.CacheWriteTokens = r.tokensIn, r.tokensOut, 7, 8
	order.CostUSD, order.CostReported, order.ResolvedModel = 0.25, true, r.wantModel
	order.UsageReported, order.SelfReported = true, true
	order.RateLimit = &core.RateLimitStatus{Status: r.wantStatus, Limit: &limit, Remaining: &remaining}
	order.RateLimitObservedAt, order.UpdatedAt = after.order.RateLimitObservedAt, after.order.UpdatedAt
	if !reflect.DeepEqual(after.order, order) {
		t.Fatalf("stored order = %+v, want %+v", after.order, order)
	}
	jobs := slices.Clone(before.jobs)
	for i := range jobs {
		if jobs[i].ID == order.JobID {
			cost := 0.25
			jobs[i].TokensIn, jobs[i].TokensOut, jobs[i].CacheReadTokens, jobs[i].CacheWriteTokens, jobs[i].CostUSD = r.tokensIn, r.tokensOut, 7, 8, &cost
		}
	}
	if !reflect.DeepEqual(after.jobs, jobs) {
		t.Fatalf("stored jobs = %+v, want %+v", after.jobs, jobs)
	}
	if !reflect.DeepEqual(after.task, before.task) {
		t.Fatalf("stored task = %+v, want %+v", after.task, before.task)
	}
	if *f.reads != 1 {
		t.Fatalf("the report read the secrets %d times, want once", *f.reads)
	}
}

// refuse sends r and requires a refusal that names the rule, repeats no part
// of the value, and leaves every record as it was.
func (f usageHarnessFixture) refuse(t *testing.T, r usageHarnessReport, message string) {
	t.Helper()
	before := f.snapshot(t)
	*f.reads = 0
	status, text, refused := f.send(t, r)
	if !refused || !strings.Contains(text, message) || (f.channel == "rest" && status != http.StatusBadRequest) {
		t.Fatalf("status=%d refused=%t body=%s, want a refusal with %q", status, refused, text, message)
	}
	for index, fragment := range r.hidden {
		if strings.Contains(text, fragment) {
			t.Fatalf("the refusal repeats part %d of the value: %s", index, text)
		}
	}
	after := f.snapshot(t)
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("a refused report wrote state: before %s after %s", before.text, after.text)
	}
	if *f.reads != 0 {
		t.Fatalf("a refused report read the secrets %d times, want none", *f.reads)
	}
}

// TestUsageHarnessEventOverMCPAndREST reports a harness over both transports.
// The name reaches the report's event with its secrets removed, and nothing
// else: the claim keeps its own agent.
func TestUsageHarnessEventOverMCPAndREST(t *testing.T) {
	t.Run("schema", func(t *testing.T) {
		f := newUsageHarnessFixture(t, "mcp", nil)
		request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		request.Header.Set("Authorization", "Bearer owner-pat")
		response := httptest.NewRecorder()
		f.handler.ServeHTTP(response, request)
		var listed struct {
			Result struct {
				Tools []struct {
					Name        string `json:"name"`
					InputSchema struct {
						Properties map[string]json.RawMessage `json:"properties"`
						Required   []string                   `json:"required"`
					} `json:"inputSchema"`
				} `json:"tools"`
			} `json:"result"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &listed); err != nil {
			t.Fatal(err)
		}
		for _, tool := range listed.Result.Tools {
			if tool.Name != "report_usage" {
				continue
			}
			var harness struct {
				Type        string `json:"type"`
				MaxLength   int    `json:"maxLength"`
				Description string `json:"description"`
			}
			raw, present := tool.InputSchema.Properties["harness"]
			if present {
				if err := json.Unmarshal(raw, &harness); err != nil {
					t.Fatal(err)
				}
			}
			if !present || harness.Type != "string" || harness.MaxLength != 256 || slices.Contains(tool.InputSchema.Required, "harness") {
				t.Fatalf("report_usage harness = %+v, listed = %t, required = %v, want an optional string of at most 256 characters", harness, present, tool.InputSchema.Required)
			}
			if !strings.Contains(harness.Description, "The harness the session runs in") || !strings.Contains(harness.Description, "never compared with anything") {
				t.Fatalf("report_usage harness description = %q", harness.Description)
			}
			return
		}
		t.Fatal("report_usage tool not found")
	})

	const (
		known       = "kV7-usage-harness-key-fixture"
		short       = "Q7zx"
		tail        = "Z9mqT4vLw8Rb"
		placeholder = "[REDACTED:exact]"
		bound       = "harness must be at most 256 characters with no control characters"
		text        = "harness must be a string"
	)
	unregistered := "ghp_" + "abcdefghijklmnopqrstuvwx"
	named := func(value string) string { return `"harness":"` + value + `"` }
	same := func(value string) usageHarnessReport {
		return usageHarnessReport{harness: named(value), wantHarness: value}
	}
	cases := []struct {
		name    string
		secrets []string
		report  usageHarnessReport
		// refusal is the wanted refusal, and mcpRefusal replaces it over MCP.
		refusal, mcpRefusal string
	}{
		{name: "clean", report: same("claude-code")},
		{name: "different", report: same("codex")},
		{name: "arbitrary", report: same("Zed nightly ✳ build 7/β, not the claim")},
		{name: "all fields", report: usageHarnessReport{harness: named("cursor"), wantHarness: "cursor", model: "another-model", wantModel: "another-model", status: "limited", wantStatus: "limited"}},
		{name: "padded", report: usageHarnessReport{harness: named(` \n\t` + strings.Repeat("界", 256) + `\r `), wantHarness: strings.Repeat("界", 256)}},
		{name: "unicode", report: same(strings.Repeat("界", 256))},
		{name: "invalid byte", report: usageHarnessReport{harness: named("pi \xff end"), wantHarness: "pi \uFFFD end"}},
		{name: "invalid escape", report: usageHarnessReport{harness: named(`pi \ud800 end`), wantHarness: "pi \uFFFD end"}},
		{name: "blank", report: usageHarnessReport{harness: named(` \t\n `)}},
		{name: "empty", report: usageHarnessReport{harness: named("")}},
		{name: "omitted"},
		{name: "null", report: usageHarnessReport{harness: `"harness":null`}},
		{
			name: "duplicate", mcpRefusal: `"code":-32602`,
			report: usageHarnessReport{harness: named("first-name") + "," + named("second-name"), wantHarness: "second-name", hidden: []string{"first-name"}},
		},
		{
			name: "secret", secrets: []string{known},
			report: usageHarnessReport{
				harness: named("Zed (" + known + ") nightly " + unregistered + " end"), wantHarness: "Zed (" + placeholder + ") nightly [REDACTED:pattern] end",
				wantRedactions: core.RedactionStats{Exact: 1, Pattern: 1},
				harmless:       []string{"Zed (", ") nightly ", " end", placeholder}, hidden: []string{known, "kV7-", "harness-key", unregistered, "ghp_"},
			},
		},
		{
			name: "mixed", secrets: []string{known},
			report: usageHarnessReport{
				harness: named("harness " + known), wantHarness: "harness " + placeholder,
				model: "model " + known, wantModel: "model " + placeholder, status: "status " + known, wantStatus: "status " + placeholder,
				wantRedactions: core.RedactionStats{Exact: 3}, hidden: []string{known, "kV7-", "harness-key"},
			},
		},
		{
			// The placeholder is longer than the secret, so the text passes the
			// bound only after the removal.
			name: "expansion", secrets: []string{short},
			report: usageHarnessReport{
				harness: named(short + strings.Repeat("界", 252)), wantHarness: placeholder + strings.Repeat("界", 240),
				wantRedactions: core.RedactionStats{Exact: 1}, hidden: []string{short, "Q7z", "7zx"},
			},
		},
		{
			// The cut hides the second placeholder, and its removal still counts.
			name: "expansion tail", secrets: []string{short, tail},
			report: usageHarnessReport{
				harness: named(short + strings.Repeat("界", 240) + tail), wantHarness: placeholder + strings.Repeat("界", 240),
				wantRedactions: core.RedactionStats{Exact: 2}, hidden: []string{short, tail, tail[:4]},
			},
		},
		{name: "types number", refusal: text, report: usageHarnessReport{harness: `"harness":70717`, hidden: []string{"70717"}}},
		{name: "types boolean", refusal: text, report: usageHarnessReport{harness: `"harness":true`}},
		{name: "types object", refusal: text, report: usageHarnessReport{harness: `"harness":{"name":"hidden-part"}`, hidden: []string{"hidden-part"}}},
		{name: "types list", refusal: text, report: usageHarnessReport{harness: `"harness":["hidden-part"]`, hidden: []string{"hidden-part"}}},
		{name: "control null", refusal: bound, report: usageHarnessReport{harness: named(`hidden-part\u0000end`), hidden: []string{"hidden-part"}}},
		{name: "control newline", refusal: bound, report: usageHarnessReport{harness: named(`hidden-part\nend`), hidden: []string{"hidden-part"}}},
		{name: "control C1", refusal: bound, report: usageHarnessReport{harness: named(`hidden-part\u0085end`), hidden: []string{"hidden-part"}}},
		{name: "257", refusal: bound, report: usageHarnessReport{harness: named("hidden-part" + strings.Repeat("界", 246)), hidden: []string{"hidden-part", "界"}}},
	}
	for _, channel := range []string{"rest", "mcp"} {
		t.Run(channel, func(t *testing.T) {
			for index, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					f := newUsageHarnessFixture(t, channel, tc.secrets)
					report, refusal := tc.report, tc.refusal
					if channel == "mcp" && tc.mcpRefusal != "" {
						refusal = tc.mcpRefusal
					}
					report.tokensIn, report.tokensOut = int64(1000+index), int64(2000+index)
					if report.model == "" {
						report.model, report.wantModel = " resolved-model ", "resolved-model"
					}
					if report.status == "" {
						report.status, report.wantStatus = "allowed", "allowed"
					}
					// A case that expects no name first shows that the same
					// fixture stores one, and that no later report repeats it.
					if refusal != "" || report.wantHarness == "" {
						f.accept(t, usageHarnessReport{
							tokensIn: 11, tokensOut: 12, harness: named("claude-code"), wantHarness: "claude-code",
							model: "earlier-model", wantModel: "earlier-model", status: "earlier", wantStatus: "earlier",
						})
					}
					if refusal != "" {
						f.refuse(t, report, refusal)
						return
					}
					f.accept(t, report)
				})
			}
		})
	}
}
