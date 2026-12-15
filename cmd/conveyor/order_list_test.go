package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/httpapi"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

// case: WOL-002
// case: WOL-005
func TestOrderListTraversesActualServerPages(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory()
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var firstID string
	for i := range 10 {
		stage := core.StageImplement
		if i < 4 {
			stage = core.StageVerify
		}
		taskID := fmt.Sprintf("traverse-task-%02d", i)
		task := core.Task{ID: taskID, Workspace: "demo", State: core.TaskRunning, NextStage: stage, ReviewedHeadSHA: "head", CreatedAt: at}
		task.SetupContract.VerifyStage = true
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		id := fmt.Sprintf("traverse-order-%02d", i)
		if i == 0 {
			firstID = id
		}
		if err := st.CreateJob(ctx, core.Job{ID: id, TaskID: taskID, Stage: stage, State: core.JobPending}); err != nil {
			t.Fatal(err)
		}
		if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: id, JobID: id, TaskID: taskID, Stage: stage, HeadSHA: "head", CreatedAt: at, QueueEnteredAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	before, err := st.GetWorkOrder(ctx, firstID)
	if err != nil {
		t.Fatal(err)
	}
	server := httpapi.NewServer(st)
	server.Workspace, server.BearerToken = "demo", "t"
	server.WorkOrders = &workorder.Service{Store: st}
	handler := server.Handler()
	c, _ := serveOrders(t, handler.ServeHTTP)
	query := url.Values{"stage": {"verify"}, "state": {"queued"}, "limit": {"1"}}
	for i := range 4 {
		var output bytes.Buffer
		if err := runOrderList(c, &output, query, true); err != nil {
			t.Fatal(err)
		}
		var page workorder.ListPage
		if err := json.Unmarshal(output.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		if page.Total != 4 || len(page.Items) != 1 || page.Items[0].ID != fmt.Sprintf("traverse-order-%02d", i) || !page.Items[0].Claimable {
			t.Fatalf("page=%+v", page)
		}
		raw, _, err := c.getRawWithHeader("/v1/work-orders?" + query.Encode())
		if err != nil {
			t.Fatal(err)
		}
		var rest workorder.ListPage
		if err = json.Unmarshal(raw, &rest); err != nil || !reflect.DeepEqual(page, rest) {
			t.Fatalf("CLI=%+v REST=%s err=%v", page, raw, err)
		}
		if i == 3 {
			if page.NextOffset != nil {
				t.Fatalf("final continuation=%v", page.NextOffset)
			}
			break
		}
		if page.NextOffset == nil || *page.NextOffset != i+1 {
			t.Fatalf("continuation=%v", page.NextOffset)
		}
		query.Set("offset", fmt.Sprint(*page.NextOffset))
	}
	after, err := st.GetWorkOrder(ctx, firstID)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("list changed stored order: before=%+v after=%+v err=%v", before, after, err)
	}
}

// case: WOL-011
func TestOrderListPageAndLegacyRefusal(t *testing.T) {
	response := `{"items":[{"id":"o1","task_id":"t1","stage":"verify","state":"queued","claimable":true}],"total":2,"limit":1,"offset":0,"next_offset":1}`
	c, _ := serveOrders(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("stage") != "verify" || r.URL.Query().Get("state") != "queued" {
			t.Errorf("query=%v", r.URL.Query())
		}
		fmt.Fprint(w, response)
	})
	query := url.Values{"stage": {"verify"}, "state": {"queued"}, "limit": {"1"}}
	var out bytes.Buffer
	if err := runOrderList(c, &out, query, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "o1  t1  verify  queued  claimable=true") || !strings.Contains(out.String(), "--stage verify --state queued --limit 1 --offset 1") {
		t.Fatalf("output=%q", out.String())
	}
	out.Reset()
	if err := runOrderList(c, &out, query, true); err != nil || strings.TrimSpace(out.String()) != response {
		t.Fatalf("JSON=%q error=%v", out.String(), err)
	}
	response = `[{"id":"old"}]`
	out.Reset()
	if err := runOrderList(c, &out, query, true); err == nil || out.Len() != 0 {
		t.Fatalf("legacy JSON output=%q err=%v", out.String(), err)
	}
	for _, invalid := range []string{
		`{"items":[{"id":"o1","task_id":"t1","stage":"verify","state":"queued"}],"total":1,"limit":1,"offset":0}`,
		`{"items":[{"id":"o1","task_id":"t1","stage":"verify","state":"queued","claimable":true}],"total":2,"limit":1,"offset":0,"next_offset":2}`,
	} {
		response = invalid
		out.Reset()
		if err := runOrderList(c, &out, query, true); err == nil || out.Len() != 0 {
			t.Fatalf("invalid page output=%q err=%v", out.String(), err)
		}
	}
}

// case: WOL-008
func TestOrderListRejectsInvalidFlags(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		fmt.Fprint(w, `{"items":[],"total":0,"limit":1,"offset":0}`)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("CONVEYOR_ADDR", srv.URL)
	t.Setenv("CONVEYOR_API_TOKEN", "test-token")
	for _, tc := range []struct {
		args    []string
		refusal string
	}{
		{[]string{"--offset", "0"}, "--offset requires --limit"},
		{[]string{"--limit", "0"}, "--limit must be between"},
		{[]string{"--stage", ""}, "invalid --stage"},
		{[]string{"--state", "stale"}, "invalid --state"},
		{[]string{"--stage", "verify", "--stage", "review"}, "flag must be supplied once"},
		{[]string{"--limit", "1", "--limit", "2"}, "flag must be supplied once"},
	} {
		cmd := orderListCmd()
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs(tc.args)
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), tc.refusal) {
			t.Errorf("args %v: error=%v, want %q", tc.args, err, tc.refusal)
		}
	}
	if requests.Load() != 0 {
		t.Fatalf("invalid flags sent %d requests", requests.Load())
	}
	cmd := orderListCmd()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetArgs([]string{"--stage", "verify", "--state", "queued", "--limit", "1", "--offset", "0"})
	if err := cmd.Execute(); err != nil || requests.Load() != 1 {
		t.Fatalf("valid flags: requests=%d error=%v", requests.Load(), err)
	}
}
