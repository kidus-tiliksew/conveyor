package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// UsageServiceFuncs are the two report calls of workorder.Service. storetest
// cannot import workorder: workorder tests import storetest.
type UsageServiceFuncs struct {
	Report   func(ctx context.Context, id, session string, usage store.WorkOrderUsage) (core.WorkOrder, error)
	Progress func(ctx context.Context, id, session, message string) (core.WorkOrder, error)
}

// pausedReportStore runs pause once, right before the first report write:
// after the service read the order and admitted the caller. It makes an
// overlap deterministic, because every act in pause commits between that read
// and that write.
type pausedReportStore struct {
	store.Store
	once  sync.Once
	pause func()
}

func (s *pausedReportStore) ReportWorkOrderCommand(ctx context.Context, lease taskops.TaskLease, report store.WorkOrderReport) (core.WorkOrder, error) {
	s.once.Do(s.pause)
	return s.Store.ReportWorkOrderCommand(ctx, lease, report)
}

// runOverlappingReports holds a report to its own fields of the current rows
// when other writes commit after the service's read (req-usage-telemetry
// REQ-1, AC-2.1, AC-2.4; component-persistence invariants 5 and 8).
func runOverlappingReports(t *testing.T, x Fixture, usageService func(store.Store) UsageServiceFuncs) {
	if usageService == nil {
		t.Fatal("conformance factory must provide UsageService for the overlapping-report cases")
	}
	st, ctx := x.Backend, x.Context
	direct := usageService(st)
	claim := func(t *testing.T) (core.WorkOrder, string) {
		t.Helper()
		order := newAggregateOrder(t, x)
		session := order.ID + "-session"
		claimed, err := ClaimWorkOrder(ctx, st, order.ID, core.WorkOrderClaim{ClaimantID: "worker", SessionID: session, ClientToken: session + "-token", Model: "claim-model", Lease: time.Minute, ExecutionTimeout: 4 * time.Hour})
		requireOK(t, err)
		return claimed, session
	}
	overlap := func(t *testing.T, pause func(), report func(UsageServiceFuncs) error) error {
		t.Helper()
		paused := false
		err := report(usageService(&pausedReportStore{Store: st, pause: func() { paused = true; pause() }}))
		if !paused {
			t.Fatal("the report wrote nothing, so nothing overlapped")
		}
		return err
	}
	count, cost := func(value int64) *int64 { return &value }, func(value float64) *float64 { return &value }
	limit := &core.RateLimitStatus{Status: "limited"}
	full := store.WorkOrderUsage{TokensIn: 10, TokensOut: 2, CacheReadTokens: count(900), CacheWriteTokens: count(30), CostUSD: cost(1.5), ResolvedModel: "resolved-model", RateLimit: limit}

	t.Run("TotalsKeepANewerReport", func(t *testing.T) {
		order, session := claim(t)
		returned := core.WorkOrder{}
		requireOK(t, overlap(t, func() {
			_, err := direct.Report(ctx, order.ID, session, full)
			requireOK(t, err)
		}, func(service UsageServiceFuncs) (err error) {
			returned, err = service.Report(ctx, order.ID, session, store.WorkOrderUsage{TokensIn: 40, TokensOut: 9})
			return err
		}))
		want := usageFigures{in: 40, out: 9, read: 900, write: 30, cost: cost(1.5)}
		requireStoredUsage(t, x, "a totals-only report over a newer full one", order, want, "resolved-model")
		requireUsageFigures(t, "returned order", orderUsage(returned), want)
		if stored := ffOrder(t, x, order.ID); stored.RateLimit == nil || stored.RateLimit.Status != "limited" || stored.Model != "claim-model" {
			t.Fatalf("rate limit %+v, claim model %q", stored.RateLimit, stored.Model)
		}
	})
	t.Run("EachFieldMergesAlone", func(t *testing.T) {
		order, session := claim(t)
		requireOK(t, overlap(t, func() {
			_, err := direct.Report(ctx, order.ID, session, full)
			requireOK(t, err)
		}, func(service UsageServiceFuncs) error {
			_, err := service.Report(ctx, order.ID, session, store.WorkOrderUsage{TokensIn: 40, TokensOut: 9, CacheWriteTokens: count(0), CostUSD: cost(0)})
			return err
		}))
		requireStoredUsage(t, x, "explicit zeros over a newer report", order, usageFigures{in: 40, out: 9, read: 900, cost: cost(0)}, "resolved-model")
	})
	t.Run("ProgressKeepsANewerReport", func(t *testing.T) {
		order, session := claim(t)
		requireOK(t, overlap(t, func() {
			_, err := direct.Report(ctx, order.ID, session, full)
			requireOK(t, err)
		}, func(service UsageServiceFuncs) error {
			_, err := service.Progress(ctx, order.ID, session, "Working.")
			return err
		}))
		requireStoredUsage(t, x, "a progress report over a newer usage report", order, usageFigures{in: 10, out: 2, read: 900, write: 30, cost: cost(1.5)}, "resolved-model")
		if stored := ffOrder(t, x, order.ID); stored.Progress != "Working." {
			t.Fatalf("progress = %q", stored.Progress)
		}
	})
	t.Run("ARenewalKeepsItsLease", func(t *testing.T) {
		for name, report := range map[string]func(UsageServiceFuncs, string, string) error{
			"usage": func(service UsageServiceFuncs, id, session string) error {
				_, err := service.Report(ctx, id, session, full)
				return err
			},
			"progress": func(service UsageServiceFuncs, id, session string) error {
				_, err := service.Progress(ctx, id, session, "Working.")
				return err
			},
		} {
			order, session := claim(t)
			var renewed core.WorkOrder
			requireOK(t, overlap(t, func() {
				var err error
				renewed, err = RenewWorkerClaim(ctx, st, order.ID, "", session, time.Hour)
				requireOK(t, err)
			}, func(service UsageServiceFuncs) error { return report(service, order.ID, session) }))
			stored := ffOrder(t, x, order.ID)
			if !renewed.LeaseExpiresAt.After(order.LeaseExpiresAt) || !stored.LeaseExpiresAt.Equal(renewed.LeaseExpiresAt) || !stored.ExecutionDeadline.Equal(order.ExecutionDeadline) || stored.State != core.WorkOrderClaimed || stored.AttemptID != order.AttemptID {
				t.Fatalf("a %s report over a renewal: claimed lease %s, renewed %s, stored %+v", name, order.LeaseExpiresAt, renewed.LeaseExpiresAt, stored)
			}
		}
	})
	t.Run("ACompletionKeepsItsState", func(t *testing.T) {
		_, orders := ffRound(t, x, 1, false)
		session := ffClaim(t, x, orders[0])
		requireOK(t, overlap(t, func() { requireOK(t, ffAccept(x, ffDecision(orders[0], "approve", session))) }, func(service UsageServiceFuncs) error {
			_, err := service.Report(ctx, orders[0].ID, session, full)
			return err
		}))
		requireStoredUsage(t, x, "a report over a completion", orders[0], usageFigures{in: 10, out: 2, read: 900, write: 30, cost: cost(1.5)}, "resolved-model")
		if stored := ffOrder(t, x, orders[0].ID); stored.State != core.WorkOrderCompleted {
			t.Fatalf("order state = %s", stored.State)
		}
		jobs, err := st.ListJobs(ctx, orders[0].TaskID)
		requireOK(t, err)
		if len(jobs) != 1 || jobs[0].State != core.JobDone || jobs[0].EndedAt.IsZero() {
			t.Fatalf("jobs = %+v", jobs)
		}
	})
	t.Run("AReleaseRefusesTheReport", func(t *testing.T) {
		order, session := claim(t)
		err := overlap(t, func() {
			_, err := ReleaseWorkerClaim(ctx, st, order.ID, "", core.WorkOrderRelease{SessionID: session, Reason: "stopped", Outcome: core.WorkOrderOutcomeReleased})
			requireOK(t, err)
		}, func(service UsageServiceFuncs) error {
			_, err := service.Report(ctx, order.ID, session, full)
			return err
		})
		if !errors.Is(err, store.ErrWorkOrderClaimUnauthorized) {
			t.Fatalf("a report on a released claim err = %v", err)
		}
		requireStoredUsage(t, x, "a refused report", order, usageFigures{}, "")
		events, err := st.ListEvents(ctx, order.TaskID)
		requireOK(t, err)
		for _, event := range events {
			if event.Kind == "work_order.usage_reported" || event.Kind == "job.updated" && jobReportsUsage(t, event) {
				t.Fatalf("a refused report recorded %s", event.Kind)
			}
		}
	})
	// The submission reads the order and the job first. The report of the same
	// session starts while the submission holds the task lock that the service
	// submits under, and the submission then writes what it read. The report
	// waits for the lock on every store, so nothing it stores is lost, from the
	// order or from the job.
	for name, submit := range map[string]func(locked context.Context, order core.WorkOrder, job core.Job) error{
		"AnImplementationSubmissionThatReadFirst": func(locked context.Context, order core.WorkOrder, _ core.Job) error {
			order.State, order.HeadSHA = core.WorkOrderSubmitted, "submitted-head"
			_, err := taskops.ExecuteWorkOrder(locked, st, order.TaskID, core.WorkOrderCmdSubmitForReview, func(lease taskops.TaskLease) (core.Job, error) {
				return st.SubmitImplementationCommand(locked, lease, store.ImplementationSubmission{Order: order, EndedAt: time.Now().UTC()})
			})
			return err
		},
		"APlanSubmissionThatReadFirst": func(locked context.Context, order core.WorkOrder, job core.Job) error {
			order.State = core.WorkOrderCompleted
			if err := UpdateWorkOrder(locked, st, order, core.WorkOrderCmdSubmitSpec); err != nil {
				return err
			}
			job.State, job.EndedAt = core.JobDone, time.Now().UTC()
			return st.UpdateJob(locked, job)
		},
	} {
		t.Run(name, func(t *testing.T) {
			order, session := claim(t)
			reported := make(chan error, 1)
			requireOK(t, st.WithTaskSideEffectLock(ctx, order.TaskID, func(locked context.Context) error {
				read, err := st.GetWorkOrder(locked, order.ID)
				if err != nil {
					return err
				}
				jobs, err := st.ListJobs(locked, order.TaskID)
				if err != nil {
					return err
				}
				go func() {
					_, err := direct.Report(ctx, order.ID, session, full)
					reported <- err
				}()
				select {
				case err := <-reported:
					t.Errorf("the report finished inside the submission: err=%v", err)
					reported <- err
				case <-time.After(150 * time.Millisecond):
				}
				return submit(locked, read, jobs[0])
			}))
			requireOK(t, <-reported)
			requireStoredUsage(t, x, "a report during a submission", order, usageFigures{in: 10, out: 2, read: 900, write: 30, cost: cost(1.5)}, "resolved-model")
			if stored := ffOrder(t, x, order.ID); stored.State != core.WorkOrderSubmitted && stored.State != core.WorkOrderCompleted {
				t.Fatalf("order state = %s", stored.State)
			}
			if jobs, err := st.ListJobs(ctx, order.TaskID); err != nil || jobs[0].State != core.JobDone {
				t.Fatalf("jobs = %+v err=%v", jobs, err)
			}
		})
	}
	// A lifecycle command given an order read before a report, with no lock
	// held between, also leaves the reported fields of the stored row alone.
	t.Run("AStaleSubmissionKeepsTheReport", func(t *testing.T) {
		stale, session := claim(t)
		_, err := direct.Report(ctx, stale.ID, session, full)
		requireOK(t, err)
		_, err = direct.Progress(ctx, stale.ID, session, "Working.")
		requireOK(t, err)
		stale.State, stale.HeadSHA = core.WorkOrderSubmitted, "submitted-head"
		_, err = taskops.ExecuteWorkOrder(ctx, st, stale.TaskID, core.WorkOrderCmdSubmitForReview, func(lease taskops.TaskLease) (core.Job, error) {
			return st.SubmitImplementationCommand(ctx, lease, store.ImplementationSubmission{Order: stale, EndedAt: time.Now().UTC()})
		})
		requireOK(t, err)
		requireStoredUsage(t, x, "a stale submission", stale, usageFigures{in: 10, out: 2, read: 900, write: 30, cost: cost(1.5)}, "resolved-model")
		if stored := ffOrder(t, x, stale.ID); stored.State != core.WorkOrderSubmitted || stored.HeadSHA != "submitted-head" || stored.Progress != "Working." || stored.RateLimit == nil || !stored.UsageReported {
			t.Fatalf("stored order = %+v", stored)
		}
	})
	// Reports of different fields run at once through the real locks. Every
	// field survives, and the order and its job agree.
	t.Run("ParallelReportsLoseNothing", func(t *testing.T) {
		order, session := claim(t)
		var wg sync.WaitGroup
		failures := make(chan error, 16)
		act := func(call func() error) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				err := call()
				for attempt := 0; attempt < 20 && errors.Is(err, store.ErrRetryable); attempt++ {
					err = call()
				}
				if err != nil {
					failures <- err
				}
			}()
		}
		for _, usage := range []store.WorkOrderUsage{
			{CacheReadTokens: count(900)}, {CacheWriteTokens: count(30)}, {CostUSD: cost(1.5)}, {ResolvedModel: "resolved-model"}, {RateLimit: limit}, {}, {},
		} {
			usage.TokensIn, usage.TokensOut = 40, 9
			act(func() error { _, err := direct.Report(ctx, order.ID, session, usage); return err })
		}
		act(func() error { _, err := direct.Progress(ctx, order.ID, session, "Working."); return err })
		var renewed core.WorkOrder
		act(func() (err error) {
			renewed, err = RenewWorkerClaim(ctx, st, order.ID, "", session, time.Hour)
			return err
		})
		wg.Wait()
		close(failures)
		for err := range failures {
			t.Error(fmt.Errorf("parallel report: %w", err))
		}
		requireStoredUsage(t, x, "parallel reports", order, usageFigures{in: 40, out: 9, read: 900, write: 30, cost: cost(1.5)}, "resolved-model")
		if stored := ffOrder(t, x, order.ID); !stored.LeaseExpiresAt.Equal(renewed.LeaseExpiresAt) || stored.Progress != "Working." || stored.RateLimit == nil {
			t.Fatalf("parallel reports stored %+v, renewed lease %s", stored, renewed.LeaseExpiresAt)
		}
	})
}

func jobReportsUsage(t *testing.T, event core.Event) bool {
	t.Helper()
	var job core.Job
	requireOK(t, json.Unmarshal(event.Payload, &job))
	return job.TokensIn != 0
}
