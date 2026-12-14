package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

func TestReportWorkOrderUsageHandler(t *testing.T) {
	t.Parallel()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	task := core.Task{ID: "usage-http", Workspace: "demo", State: core.TaskRunning, CreatedAt: time.Now()}
	job := core.Job{ID: task.ID + "-1", TaskID: task.ID, Stage: core.StageSpec, State: core.JobRunning}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageSpec}); err != nil {
		t.Fatal(err)
	}
	claimed, err := storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{
		SessionID: "sess-http", ClientToken: "secret", ClaimantID: core.TaskRunClaimantID("owner"), Lease: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed.State = core.WorkOrderCompleted
	if err := storetest.For(st).UpdateWorkOrder(ctx, claimed, core.WorkOrderCmdSubmitSpec); err != nil {
		t.Fatal(err)
	}

	server := NewServer(st)
	server.Workspace = "demo"
	server.WorkOrders = &workorder.Service{Store: st}

	payload := map[string]any{
		"session_id":         "sess-http",
		"tokens_in":          4000,
		"tokens_out":         900,
		"cache_read_tokens":  25000,
		"cache_write_tokens": 1200,
		"cost_usd":           0.18,
		"model":              "claude-sonnet-4-6",
	}
	raw, _ := json.Marshal(payload)
	req := httptest.NewRequest(http.MethodPost, "/v1/work-orders/"+job.ID+"/usage", bytes.NewReader(raw))
	req.Header.Set("X-Conveyor-Workspace", "demo")
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", job.ID)
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	req = req.WithContext(withCredentialActor(req.Context(), core.AuthenticatedCredential{
		ID: "owner-token", OwnerUserID: "owner", Kind: core.CredentialUser,
	}))

	rec := httptest.NewRecorder()
	server.reportWorkOrderUsage(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var got core.WorkOrder
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.TokensIn != 4000 || got.TokensOut != 900 || got.CacheReadTokens != 25000 || got.CacheWriteTokens != 1200 || got.CostUSD != 0.18 || got.Model != "claude-sonnet-4-6" {
		t.Fatalf("unexpected response order: %+v", got)
	}
}
