package workorder

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

func usageRef[T any](value T) *T { return &value }

// claimedUsageOrder is an order that session "session" of claimant "run:a"
// claimed under claim-model, with the caller named in the context.
func claimedUsageOrder(t *testing.T, id string) (context.Context, store.Store, *Service, core.WorkOrder) {
	t.Helper()
	ctx, st, service, order := newLifecycleService(t, id)
	claimed, err := service.Claim(ctx, order.ID, core.WorkOrderClaim{SessionID: "session", ClientToken: "token", ClaimantID: "run:a", Agent: "codex", Model: "claim-model", Lease: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	return WithCallerClaimant(ctx, "run:a"), st, service, claimed
}

// setUsageOrderState moves the claimed order to state.
func setUsageOrderState(t *testing.T, ctx context.Context, st store.Store, id string, state core.WorkOrderState) {
	t.Helper()
	command := map[core.WorkOrderState]core.WorkOrderCommand{core.WorkOrderSubmitted: core.WorkOrderCmdSubmitForReview, core.WorkOrderCompleted: core.WorkOrderCmdSubmitSpec}[state]
	if command == "" {
		return
	}
	order, err := st.GetWorkOrder(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	order.State = state
	if err = storetest.For(st).UpdateWorkOrder(ctx, order, command); err != nil {
		t.Fatal(err)
	}
}

// The claiming session reports cumulative figures on a claimed, submitted, and
// completed order. A report replaces totals, keeps what it omits, and changes
// nothing but usage (req-usage-telemetry REQ-1, AC-2.1, AC-2.4; DEC-1).
func TestReportUsageAcrossOrderStates(t *testing.T) {
	t.Parallel()
	for _, state := range []core.WorkOrderState{core.WorkOrderClaimed, core.WorkOrderSubmitted, core.WorkOrderCompleted} {
		t.Run(string(state), func(t *testing.T) {
			t.Parallel()
			ctx, st, service, claimed := claimedUsageOrder(t, "usage-"+string(state))
			setUsageOrderState(t, ctx, st, claimed.ID, state)
			before, err := st.GetWorkOrder(ctx, claimed.ID)
			if err != nil {
				t.Fatal(err)
			}
			taskBefore, err := st.GetTask(ctx, claimed.TaskID)
			if err != nil {
				t.Fatal(err)
			}
			limit := &core.RateLimitStatus{Status: " limited ", Remaining: usageRef(3.0)}
			if _, err = service.ReportUsage(ctx, claimed.ID, "session", UsageReport{TokensIn: math.MaxInt64, TokensOut: 50, CacheReadTokens: usageRef(int64(700)), CacheWriteTokens: usageRef(int64(80)), CostUSD: usageRef(3.5), Model: " resolved-model ", RateLimit: limit}); err != nil {
				t.Fatal(err)
			}
			reported, err := service.ReportUsage(ctx, claimed.ID, "session", UsageReport{TokensIn: 120, TokensOut: 60, CacheWriteTokens: usageRef(int64(0))})
			if err != nil {
				t.Fatal(err)
			}
			stored, err := st.GetWorkOrder(ctx, claimed.ID)
			if err != nil {
				t.Fatal(err)
			}
			for name, order := range map[string]core.WorkOrder{"returned": reported, "stored": stored} {
				if order.TokensIn != 120 || order.TokensOut != 60 || order.CacheReadTokens != 700 || order.CacheWriteTokens != 0 || !reflect.DeepEqual(order.KnownCostUSD(), usageRef(3.5)) || order.ResolvedModel != "resolved-model" ||
					!order.UsageReported || !order.SelfReported || order.RateLimit == nil || order.RateLimit.Status != "limited" || order.RateLimitObservedAt.IsZero() {
					t.Fatalf("%s order = %+v", name, order)
				}
			}
			job, ok, err := st.GetLatestJob(ctx, claimed.TaskID)
			if err != nil || !ok || job.TokensIn != 120 || job.TokensOut != 60 || job.CacheReadTokens != 700 || job.CacheWriteTokens != 0 || !reflect.DeepEqual(job.CostUSD, usageRef(3.5)) {
				t.Fatalf("job = %+v ok=%t err=%v", job, ok, err)
			}
			if stored.State != before.State || stored.Model != "claim-model" || stored.ModelEnforcement != before.ModelEnforcement || stored.SessionID != before.SessionID || stored.ClaimantID != before.ClaimantID ||
				!stored.LeaseExpiresAt.Equal(before.LeaseExpiresAt) || !stored.QueueDeadline.Equal(before.QueueDeadline) || !stored.ExecutionDeadline.Equal(before.ExecutionDeadline) {
				t.Fatalf("usage changed the order's lifecycle: before %+v after %+v", before, stored)
			}
			if state != core.WorkOrderClaimed && !stored.UpdatedAt.Equal(before.UpdatedAt) {
				t.Fatalf("a late report moved updated_at from %s to %s", before.UpdatedAt, stored.UpdatedAt)
			}
			taskAfter, err := st.GetTask(ctx, claimed.TaskID)
			if err != nil || !reflect.DeepEqual(taskBefore, taskAfter) {
				t.Fatalf("usage changed the task: before %+v after %+v err=%v", taskBefore, taskAfter, err)
			}
			events, err := st.ListEvents(ctx, claimed.TaskID)
			if err != nil {
				t.Fatal(err)
			}
			var payloads []map[string]any
			for _, event := range events {
				if event.Kind != "work_order.usage_reported" {
					continue
				}
				if event.TaskID != claimed.TaskID || event.JobID != claimed.JobID {
					t.Fatalf("usage event attribution = %s %s", event.TaskID, event.JobID)
				}
				var payload map[string]any
				if err := json.Unmarshal(event.Payload, &payload); err != nil {
					t.Fatal(err)
				}
				payloads = append(payloads, payload)
			}
			if len(payloads) != 2 || payloads[0]["work_order_id"] != claimed.ID || payloads[0]["resolved_model"] != "resolved-model" || payloads[0]["cost_usd"] != 3.5 || payloads[0]["cache_read_tokens"] != 700.0 || payloads[0]["cache_write_tokens"] != 80.0 || payloads[0]["self_reported"] != true || payloads[0]["rate_limit"] == nil {
				t.Fatalf("usage events = %+v", payloads)
			}
			for _, absent := range []string{"cost_usd", "resolved_model", "cache_read_tokens"} {
				if _, present := payloads[1][absent]; present {
					t.Fatalf("the second event carries unreported %s: %+v", absent, payloads[1])
				}
			}
			if payloads[1]["cache_write_tokens"] != 0.0 || payloads[1]["rate_limit"] != nil {
				t.Fatalf("second usage event = %+v", payloads[1])
			}
		})
	}
}

// A report reaches its own order's job after a later order created the task's
// latest job (req-usage-telemetry AC-2.4).
func TestReportUsageUpdatesAnOlderJob(t *testing.T) {
	t.Parallel()
	ctx, st, service, claimed := claimedUsageOrder(t, "usage-older")
	setUsageOrderState(t, ctx, st, claimed.ID, core.WorkOrderCompleted)
	later := core.Job{ID: "usage-older-later", TaskID: claimed.TaskID, Stage: core.StageReview, State: core.JobPending, StartedAt: time.Now().Add(time.Hour)}
	if err := st.CreateJob(ctx, later); err != nil {
		t.Fatal(err)
	}
	if latest, ok, err := st.GetLatestJob(ctx, claimed.TaskID); err != nil || !ok || latest.ID != later.ID {
		t.Fatalf("fixture latest job = %+v ok=%t err=%v", latest, ok, err)
	}
	if _, err := service.ReportUsage(ctx, claimed.ID, "session", UsageReport{TokensIn: 5, TokensOut: 6, CacheReadTokens: usageRef(int64(7))}); err != nil {
		t.Fatal(err)
	}
	jobs, err := st.ListJobs(ctx, claimed.TaskID)
	if err != nil || len(jobs) != 2 {
		t.Fatalf("jobs = %+v err=%v", jobs, err)
	}
	for _, job := range jobs {
		want := [3]int64{}
		if job.ID == claimed.JobID {
			want = [3]int64{5, 6, 7}
		}
		if got := [3]int64{job.TokensIn, job.TokensOut, job.CacheReadTokens}; got != want {
			t.Fatalf("job %s usage = %v, want %v", job.ID, got, want)
		}
	}
}

// Only the same nonempty session of the same claimant reports, only in the
// three admitted states, and completion opens no other claim act
// (req-usage-telemetry AC-2.4; component-mcp-protocol invariant 8).
func TestReportUsageRefusals(t *testing.T) {
	t.Parallel()
	report := UsageReport{TokensIn: 1, TokensOut: 1}
	for _, state := range []core.WorkOrderState{core.WorkOrderClaimed, core.WorkOrderSubmitted, core.WorkOrderCompleted} {
		ctx, st, service, claimed := claimedUsageOrder(t, "usage-refused-"+string(state))
		setUsageOrderState(t, ctx, st, claimed.ID, state)
		for name, call := range map[string]func() error{
			"another session": func() error { _, err := service.ReportUsage(ctx, claimed.ID, "other", report); return err },
			"no session":      func() error { _, err := service.ReportUsage(ctx, claimed.ID, "", report); return err },
			"another claimant": func() error {
				_, err := service.ReportUsage(WithCallerClaimant(ctx, "run:b"), claimed.ID, "session", report)
				return err
			},
		} {
			if err := call(); err == nil {
				t.Errorf("%s order: %s reported usage", state, name)
			}
		}
		if state == core.WorkOrderCompleted {
			if _, err := service.Progress(ctx, claimed.ID, "session", "late"); err == nil {
				t.Error("a completed order admitted progress")
			}
			if _, err := service.UploadTranscript(ctx, claimed.ID, "session", "late"); err == nil {
				t.Error("a completed order admitted a transcript")
			}
		}
		requireNoUsage(t, ctx, st, claimed)
	}

	ctx, st, service, claimed := claimedUsageOrder(t, "usage-queued")
	if _, err := service.ReleaseClaim(ctx, core.WorkOrderClaimIdentity{ClaimantID: "run:a", SessionID: "session"}, claimed.ID, core.WorkOrderRelease{SessionID: "session", Reason: "stop", Outcome: core.WorkOrderOutcomeReleased}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ReportUsage(ctx, claimed.ID, "session", report); err == nil {
		t.Error("a released order admitted usage")
	}
	requireNoUsage(t, ctx, st, claimed)
}

func requireNoUsage(t *testing.T, ctx context.Context, st store.Store, claimed core.WorkOrder) {
	t.Helper()
	order, err := st.GetWorkOrder(ctx, claimed.ID)
	if err != nil || order.UsageReported || order.TokensIn != 0 || order.CacheReadTokens != 0 || order.KnownCostUSD() != nil || order.ResolvedModel != "" {
		t.Fatalf("a refused report wrote the order: %+v err=%v", order, err)
	}
	job, ok, err := st.GetLatestJob(ctx, claimed.TaskID)
	if err != nil || !ok || job.TokensIn != 0 || job.CacheReadTokens != 0 || job.CostUSD != nil {
		t.Fatalf("a refused report wrote the job: %+v ok=%t err=%v", job, ok, err)
	}
	if count, err := st.CountEvents(ctx, claimed.TaskID, "work_order.usage_reported"); err != nil || count != 0 {
		t.Fatalf("usage events = %d err=%v", count, err)
	}
}

// An invalid figure refuses the whole report before any write
// (req-usage-telemetry AC-2.3, AC-2.4).
func TestReportUsageValidatesBeforeWriting(t *testing.T) {
	t.Parallel()
	ctx, st, service, claimed := claimedUsageOrder(t, "usage-invalid")
	for want, reports := range map[string][]UsageReport{
		"negative":   {{TokensIn: -1}, {TokensOut: -1}, {CacheReadTokens: usageRef(int64(-1))}, {CacheWriteTokens: usageRef(int64(-1))}, {CostUSD: usageRef(-0.5)}, {RateLimit: &core.RateLimitStatus{Status: "ok", Limit: usageRef(-1.0)}}},
		"finite":     {{CostUSD: usageRef(math.NaN())}, {CostUSD: usageRef(math.Inf(1))}, {CostUSD: usageRef(math.Inf(-1))}},
		"model":      {{Model: strings.Repeat("é", maxResolvedModelChars+1)}, {Model: "a\nb"}},
		"rate_limit": {{RateLimit: &core.RateLimitStatus{Status: " "}}},
	} {
		for _, report := range reports {
			if _, err := service.ReportUsage(ctx, claimed.ID, "session", report); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%+v: err = %v, want %q", report, err, want)
			}
		}
	}
	requireNoUsage(t, ctx, st, claimed)
	if _, err := service.ReportUsage(ctx, claimed.ID, "session", UsageReport{Model: strings.Repeat("é", maxResolvedModelChars)}); err != nil {
		t.Errorf("a model at the limit: %v", err)
	}
	order, err := service.ReportUsage(ctx, claimed.ID, "session", UsageReport{CostUSD: usageRef(math.Copysign(0, -1))})
	if cost := order.KnownCostUSD(); err != nil || cost == nil || *cost != 0 || math.Signbit(*cost) {
		t.Errorf("a negative zero cost stored %v err=%v, want plain zero", cost, err)
	}
}

// failingReports fails the store's report write.
type failingReports struct {
	store.Store
	err error
}

func (s failingReports) ReportWorkOrderCommand(context.Context, taskops.TaskLease, store.WorkOrderReport) (core.WorkOrder, error) {
	return core.WorkOrder{}, s.err
}

// A failed write is returned, never reported as success. The order, the job,
// and the event are one store write, so no part of the report stays behind.
func TestReportUsageReturnsStoreFailures(t *testing.T) {
	t.Parallel()
	ctx, st, service, claimed := claimedUsageOrder(t, "usage-failure")
	failure := errors.New("report write failed")
	broken := &Service{Store: failingReports{Store: st, err: failure}, ConfigProvider: service.ConfigProvider}
	if order, err := broken.ReportUsage(ctx, claimed.ID, "session", UsageReport{TokensIn: 1, TokensOut: 1}); !errors.Is(err, failure) || order.ID != "" {
		t.Errorf("order = %q err = %v, want the write failure", order.ID, err)
	}
	requireNoUsage(t, ctx, st, claimed)
}
