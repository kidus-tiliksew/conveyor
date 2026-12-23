package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

func TestContextRefreshTransportParityAndConfinement(t *testing.T) {
	for _, channel := range []string{"user"} {
		t.Run(channel, func(t *testing.T) {
			ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
			st := store.NewMemory()
			if e := st.CreateTask(ctx, core.Task{ID: "fresh", Workspace: "demo", State: core.TaskRunning}); e != nil {
				t.Fatal(e)
			}
			if e := st.CreateJob(ctx, core.Job{ID: "order", TaskID: "fresh", State: core.JobPending, Stage: core.StageImplement}); e != nil {
				t.Fatal(e)
			}
			if e := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: "order", JobID: "order", TaskID: "fresh", Stage: core.StageImplement, State: core.WorkOrderQueued}); e != nil {
				t.Fatal(e)
			}
			claim := core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("owner"), SessionID: "session", ClientToken: "token", Lease: time.Minute}
			credential := core.AuthenticatedCredential{ID: "user-token", OwnerUserID: "owner", Kind: core.CredentialUser}
			if _, e := storetest.For(st).ClaimWorkOrder(ctx, "order", claim); e != nil {
				t.Fatal(e)
			}
			actor := store.Actor{ID: store.UserActorID("owner"), Role: core.ActorUser}
			ctx = store.WithActor(store.WithCredential(ctx, credential), actor)
			server := NewServer(st)
			server.Workspace = "demo"
			server.WorkOrders = &workorder.Service{Store: st}
			request := httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(ctx)
			args := map[string]any{"workspace_id": "demo", "work_order_id": "order", "session_id": "session"}
			raw, e := server.callMCPTool(request, "refresh_work_order_context", args)
			if e != nil {
				t.Fatal(e)
			}
			first := raw.(workorder.FreshnessDelivery).ContextFreshness
			if !first.ObservationRecorded {
				t.Fatal(first)
			}
			artifact, e := st.CreateArtifact(ctx, core.Artifact{Name: "correction.md", ContentType: "text/markdown", TaskID: "fresh"}, []byte("correction"))
			if e != nil {
				t.Fatal(e)
			}
			args["prior_revision"] = first.SelectionRevision
			raw, e = server.callMCPTool(request, "refresh_work_order_context", args)
			if e != nil {
				t.Fatal(e)
			}
			next := raw.(workorder.FreshnessDelivery).ContextFreshness
			if next.Additions.Count != 1 || next.Additions.Items[0].ArtifactID != artifact.ID || next.UnfetchedAdditions != 1 {
				t.Fatal(next)
			}
			body := maps.Clone(args)
			delete(body, "work_order_id")
			data, _ := json.Marshal(body)
			path := "/v1/work-orders/order/context-refresh"
			r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(data)).WithContext(ctx)
			route := chi.NewRouteContext()
			route.URLParams.Add("id", "order")
			r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, route))
			w := httptest.NewRecorder()
			server.refreshWorkOrderContext(w, r)
			if w.Code != http.StatusOK {
				t.Fatal(w.Code, w.Body.String())
			}
			var httpResult core.ContextFreshness
			if e = json.Unmarshal(w.Body.Bytes(), &httpResult); e != nil {
				t.Fatal(e)
			}
			if httpResult.SelectionRevision != next.SelectionRevision || httpResult.ObservationRevision != next.ObservationRevision || httpResult.Additions.Digest != next.Additions.Digest || !httpResult.ObservedAt.Equal(next.ObservedAt) {
				t.Fatal("transport replay/parity diverged")
			}
			for _, bad := range []map[string]any{{"workspace_id": "foreign"}, {"work_order_id": "foreign"}, {"session_id": "foreign"}} {
				values := maps.Clone(args)
				maps.Copy(values, bad)
				if _, e = server.callMCPTool(request, "refresh_work_order_context", values); e == nil {
					t.Fatal("foreign scope admitted")
				}
			}
		})
	}
}
func TestContextRefreshStrictWireArguments(t *testing.T) {
	valid := map[string]any{"workspace_id": "demo", "work_order_id": "order", "session_id": "session"}
	for _, change := range []map[string]any{{"actor": "injected"}, {"workspace_id": 1}, {"session_id": nil}, {"work_order_id": strings.Repeat("x", 257)}, {"prior_revision": "bad"}, {"prior_revision": strings.Repeat("A", 64)}, {"session_id": " "}} {
		args := maps.Clone(valid)
		maps.Copy(args, change)
		if validateContextRefreshArgs(args) == nil {
			t.Fatal(fmt.Sprint(change))
		}
	}
	server := NewServer(store.NewMemory())
	w := httptest.NewRecorder()
	server.refreshWorkOrderContext(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"workspace_id":"demo","workspace_id":"foreign"}`)))
	if w.Code != http.StatusBadRequest {
		t.Fatal("duplicate fields accepted")
	}
	w = httptest.NewRecorder()
	server.handleMCP(w, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"refresh_work_order_context","arguments":{`+strings.Repeat(" ", 8193)+`"workspace_id":"demo","work_order_id":"order","session_id":"session"}}}`)))
	if !strings.Contains(w.Body.String(), `"code":-32602`) {
		t.Fatal("oversized raw arguments admitted", w.Body.String())
	}

	// A caller cannot set what the server records for a refresh. Each field is
	// refused on a live claim over both transports, and records nothing
	// (component-work-orders). The same call without the field records one
	// refresh.
	const tool = "refresh_work_order_context"
	for _, field := range []struct{ name, value string }{{"outcome", "available"}, {"authority", "live"}, {"fetch_state", "fetched"}, {"artifacts", "[]"}} {
		refreshes := func(t *testing.T, f *wo49946cClaim) int {
			t.Helper()
			count, err := f.st.CountEvents(f.ctx, f.task, "context.refresh_observed")
			requireOKHTTP(t, err)
			return count
		}
		t.Run(field.name+"/MCP", func(t *testing.T) {
			f := newWo49946cClaim(t, tool)
			before := f.records(t)
			result, err := f.call(t, tool, f.with(map[string]any{field.name: field.value}))
			if result != nil || err == nil || err.Error() != "unknown context refresh field" {
				t.Fatalf("refresh with %s: result=%v err=%v, want unknown context refresh field", field.name, result, err)
			}
			if count, changed := refreshes(t, f), before.changed(f.records(t)); count != 0 || len(changed) != 0 {
				t.Fatalf("refused refresh recorded %d refreshes and changed %v", count, changed)
			}
			f.requireAllowed(t, tool)
			if count := refreshes(t, f); count != 1 {
				t.Fatalf("allowed refresh recorded %d refreshes, want 1", count)
			}
		})
		t.Run(field.name+"/REST", func(t *testing.T) {
			f := newWo49946cClaim(t, tool)
			handler := f.server.Handler()
			send := func(extra map[string]any) *httptest.ResponseRecorder {
				t.Helper()
				body := f.with(extra)
				delete(body, "work_order_id")
				request := httptest.NewRequest(http.MethodPost, "/v1/work-orders/"+f.order+"/context-refresh", strings.NewReader(f41292JSON(t, body)))
				request.Header.Set("Authorization", "Bearer pat-"+f.person.OwnerUserID)
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, request)
				return response
			}
			before := f.records(t)
			if response := send(map[string]any{field.name: field.value}); response.Code != http.StatusBadRequest {
				t.Fatalf("refresh with %s: status=%d body=%s, want 400", field.name, response.Code, response.Body)
			}
			if count, changed := refreshes(t, f), before.changed(f.records(t)); count != 0 || len(changed) != 0 {
				t.Fatalf("refused refresh recorded %d refreshes and changed %v", count, changed)
			}
			if response := send(nil); response.Code != http.StatusOK {
				t.Fatalf("allowed refresh: status=%d body=%s, want 200", response.Code, response.Body)
			}
			if count := refreshes(t, f); count != 1 {
				t.Fatalf("allowed refresh recorded %d refreshes, want 1", count)
			}
		})
	}
}
