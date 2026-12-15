package workorder

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/pipeline"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// pausedSubmissionStore runs pause once, right after the named read that a
// submission makes while it holds the task's side-effect lock, so whatever the
// submission writes next comes from before pause.
type pausedSubmissionStore struct {
	store.Store
	read  string
	once  sync.Once
	pause func()
}

type insideSubmissionLockKey struct{}

func (s *pausedSubmissionStore) WithTaskSideEffectLock(ctx context.Context, taskID string, fn func(context.Context) error) error {
	return s.Store.WithTaskSideEffectLock(ctx, taskID, func(locked context.Context) error {
		return fn(context.WithValue(locked, insideSubmissionLockKey{}, true))
	})
}

func (s *pausedSubmissionStore) after(ctx context.Context, read string) {
	if inside, _ := ctx.Value(insideSubmissionLockKey{}).(bool); inside && read == s.read {
		s.once.Do(s.pause)
	}
}

func (s *pausedSubmissionStore) GetWorkOrder(ctx context.Context, id string) (core.WorkOrder, error) {
	order, err := s.Store.GetWorkOrder(ctx, id)
	s.after(ctx, "order")
	return order, err
}

func (s *pausedSubmissionStore) ListJobs(ctx context.Context, taskID string) ([]core.Job, error) {
	jobs, err := s.Store.ListJobs(ctx, taskID)
	s.after(ctx, "jobs")
	return jobs, err
}

// A submission reads the order, or the order and its job, and pauses. The same
// session reports a cost, cache counts, and a resolved model, and the
// submission resumes. The submitted order and its job both keep the report
// (req-usage-telemetry REQ-1, AC-2.4).
func TestSubmissionThatReadFirstKeepsALaterReport(t *testing.T) {
	t.Parallel()
	report := UsageReport{TokensIn: 10, TokensOut: 2, CacheReadTokens: usageRef(int64(900)), CacheWriteTokens: usageRef(int64(30)), CostUSD: usageRef(1.5), Model: "resolved-model"}
	run := func(t *testing.T, ctx context.Context, st store.Store, service *Service, read string, order core.WorkOrder, want core.WorkOrderState, submit func() error) {
		t.Helper()
		reporter := &Service{Store: st}
		reported := make(chan error, 1)
		paused := false
		service.Store = &pausedSubmissionStore{Store: st, read: read, pause: func() {
			paused = true
			go func() {
				_, err := reporter.ReportUsage(ctx, order.ID, order.SessionID, report)
				reported <- err
			}()
			select {
			case err := <-reported:
				reported <- err
			case <-time.After(100 * time.Millisecond):
			}
		}}
		if err := submit(); err != nil {
			t.Fatal(err)
		}
		if !paused {
			t.Fatal("the submission never paused, so nothing overlapped")
		}
		if err := <-reported; err != nil {
			t.Fatalf("the report during the submission: %v", err)
		}
		stored, err := st.GetWorkOrder(ctx, order.ID)
		if err != nil {
			t.Fatal(err)
		}
		if cost := stored.KnownCostUSD(); stored.State != want || stored.TokensIn != 10 || stored.TokensOut != 2 || stored.CacheReadTokens != 900 || stored.CacheWriteTokens != 30 || cost == nil || *cost != 1.5 || stored.ResolvedModel != "resolved-model" || !stored.UsageReported {
			t.Errorf("the submitted order lost the report: %+v", stored)
		}
		jobs, err := st.ListJobs(ctx, order.TaskID)
		if err != nil {
			t.Fatal(err)
		}
		for _, job := range jobs {
			if job.ID == order.JobID && (job.State != core.JobDone || job.TokensIn != 10 || job.TokensOut != 2 || job.CacheReadTokens != 900 || job.CacheWriteTokens != 30 || job.CostUSD == nil || *job.CostUSD != 1.5) {
				t.Errorf("the submitted job lost the report: %+v", job)
			}
		}
	}
	for _, read := range []string{"order", "jobs"} {
		t.Run("submit_plan after "+read, func(t *testing.T) {
			env := newPlanSeatsEnv(t, "usage-plan-overlap-"+read, true, frozenSeats(1), 1)
			order := env.claimPlan(t)
			run(t, env.ctx, env.st, env.service, read, order, core.WorkOrderCompleted, func() error {
				_, err := env.service.SubmitPlan(env.ctx, order.ID, order.SessionID, pipeline.StructuredPlan{Markdown: planSeatsMarkdown, Decomposition: []pipeline.DecompositionItem{}})
				return err
			})
		})
	}
	t.Run("submit_for_review after order", func(t *testing.T) {
		ctx := store.WithActor(store.WithWorkspace(t.Context(), "test"), store.Actor{ID: "user:owner", Role: core.ActorUser})
		st := store.NewMemory()
		task := core.Task{ID: "usage-submit-overlap", Workspace: "test", Repo: "app", Title: "Change", Branch: "conveyor/usage-submit-overlap", BaseBranch: "main", State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now()}
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		job := core.Job{ID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
		if err := st.CreateJob(ctx, job); err != nil {
			t.Fatal(err)
		}
		if err := storetest.For(st).CreateWorkOrder(ctx, core.WorkOrder{ID: job.ID, TaskID: task.ID, JobID: job.ID, Stage: core.StageImplement}); err != nil {
			t.Fatal(err)
		}
		order, err := storetest.For(st).ClaimWorkOrder(ctx, job.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("owner"), SessionID: "session", ClientToken: "token", Lease: time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		cfg := &config.Config{Workspace: "test", MaxBounces: 2, Repos: []config.Repo{{Name: "app", Base: "main", GitHub: "acme/app"}}, Routing: config.Routing{Stages: map[string]config.StageRoute{"review": {Execution: config.ExecutionMCP, Timeout: time.Minute}}}}
		service := &Service{Store: st, Dispatcher: dispatch.New(st, cfg, &staticAgent{}), ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil }}
		prepareSubmissionTest(service)
		run(t, ctx, st, service, "order", order, core.WorkOrderSubmitted, func() error {
			_, err := service.SubmitForReview(ctx, order.ID, "session", submissionTestHead(service))
			return err
		})
	})
}
