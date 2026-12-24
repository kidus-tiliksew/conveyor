package workorder

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

type ensureBranchCall struct{ repo, branch, fromBase string }

// crateBranchClaimFixture is a memory store holding a crate with a branch
// and a crate without one, and a Service whose EnsureBranch seam records its
// calls and answers with ensureErr.
type crateBranchClaimFixture struct {
	t         *testing.T
	ctx       context.Context
	st        crateTestStore
	svc       *Service
	withBr    store.Crate
	noBranch  store.Crate
	calls     []ensureBranchCall
	ensureErr error
}

func newCrateBranchClaimFixture(t *testing.T) *crateBranchClaimFixture {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	st := store.NewMemory().(crateTestStore)
	withBr, err := st.CreateCrate(ctx, store.CrateInput{Name: "Spring release", Branch: ptr("crate/spring")})
	if err != nil {
		t.Fatal(err)
	}
	noBranch, err := st.CreateCrate(ctx, store.CrateInput{Name: "Loose work"})
	if err != nil {
		t.Fatal(err)
	}
	f := &crateBranchClaimFixture{t: t, ctx: ctx, st: st, withBr: withBr, noBranch: noBranch}
	cfg := &config.Config{Workspace: "demo", Repos: []config.Repo{{Name: "app", Base: "main", GitHub: "acme/app"}}, Routing: config.Routing{Stages: map[string]config.StageRoute{
		"spec":      {Timeout: time.Hour},
		"implement": {Timeout: time.Hour},
		"review":    {Timeout: time.Hour},
	}}}
	f.svc = &Service{Store: st, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil },
		EnsureBranch: func(_ context.Context, repo, branch, fromBase string) (bool, error) {
			f.calls = append(f.calls, ensureBranchCall{repo, branch, fromBase})
			return f.ensureErr == nil, f.ensureErr
		},
		ReviewDiffBetween: func(context.Context, string, string, string) (string, error) { return "", nil }}
	return f
}

// order creates a running task and one queued order of stage for it.
func (f *crateBranchClaimFixture) order(id, crateID, baseBranch string, stage core.Stage) string {
	f.t.Helper()
	task := core.Task{ID: id, Workspace: "demo", Repo: "app", State: core.TaskRunning, NextStage: stage, BaseBranch: baseBranch, Branch: "conveyor/task-" + id, CreatedAt: time.Now().UTC()}
	if crateID != "" {
		task.Crate = &core.TaskCrate{ID: crateID}
	}
	if err := f.st.CreateTask(f.ctx, task); err != nil {
		f.t.Fatal(err)
	}
	job := core.Job{ID: id + "-" + string(stage) + "-1", TaskID: id, Stage: stage, State: core.JobPending}
	if err := f.st.CreateJob(f.ctx, job); err != nil {
		f.t.Fatal(err)
	}
	order := core.WorkOrder{ID: job.ID, TaskID: id, JobID: job.ID, Stage: stage}
	if stage == core.StageReview {
		order.ServedRequirementSnapshot = []core.ServedRequirementContext{}
		order.GovernanceSnapshot = &core.GovernanceSnapshot{Designs: []core.GovernanceDesignContext{}, Decisions: []core.Decision{}}
		order.ReviewRound, order.ReviewSeat = 1, 1
		order.BaselineSHA, order.HeadSHA = "base", "head"
	}
	if err := storetest.For(f.st).CreateWorkOrder(f.ctx, order); err != nil {
		f.t.Fatal(err)
	}
	return job.ID
}

func (f *crateBranchClaimFixture) claim(id string) (core.WorkOrder, error) {
	return f.svc.Claim(f.ctx, id, core.WorkOrderClaim{SessionID: "session-" + id, ClientToken: "secret", ClaimantID: core.TaskRunClaimantID("owner"), OwnerUserID: "owner", Lease: time.Minute})
}

// An implement claim of a task in a crate whose branch is the task's base
// branch ensures that branch from the repository base, then claims
// (req-crates AC-7.3; DEC-155(7)).
func TestImplementClaimEnsuresCrateBranch(t *testing.T) {
	f := newCrateBranchClaimFixture(t)
	id := f.order("crate-branch-task", f.withBr.ID, "crate/spring", core.StageImplement)
	claimed, err := f.claim(id)
	if err != nil || claimed.State != core.WorkOrderClaimed {
		t.Fatalf("claim = %+v, %v", claimed, err)
	}
	if want := []ensureBranchCall{{"acme/app", "crate/spring", "main"}}; !reflect.DeepEqual(f.calls, want) {
		t.Fatalf("ensure calls = %+v, want %+v", f.calls, want)
	}
}

// A failed ensure refuses the claim before side effects: the order stays
// queued and claimable with no claim and no recorded claim failure, and a
// later claim succeeds once GitHub answers (req-crates AC-7.3;
// component-work-orders invariant 12).
func TestImplementClaimRefusedWhenCrateBranchCannotBeEnsured(t *testing.T) {
	f := newCrateBranchClaimFixture(t)
	id := f.order("crate-branch-down", f.withBr.ID, "crate/spring", core.StageImplement)
	f.ensureErr = github.StatusError(503, errors.New("GitHub REST status 503"))
	if _, err := f.claim(id); !errors.Is(err, store.ErrRefusal) || errors.Is(err, store.ErrBackendOperation) || github.ErrorCategory(err) != github.ForgeStatus {
		t.Fatalf("claim error = %v, want a forge_status refusal", err)
	}
	order, err := f.st.GetWorkOrder(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if order.State != core.WorkOrderQueued || order.SessionID != "" || order.AttemptID != "" {
		t.Fatalf("order after refused claim = state %s session %q attempt %q", order.State, order.SessionID, order.AttemptID)
	}
	if failures, err := f.st.ListWorkOrderClaimFailures(f.ctx, []string{id}); err != nil || len(failures) != 0 {
		t.Fatalf("claim failures after a forge refusal = %+v, %v", failures, err)
	}
	events, err := f.st.ListEvents(f.ctx, order.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.Kind == "work_order.claimed" {
			t.Fatalf("refused claim recorded %s", event.Kind)
		}
	}
	f.ensureErr = nil
	if claimed, err := f.claim(id); err != nil || claimed.State != core.WorkOrderClaimed {
		t.Fatalf("claim after GitHub recovers = %+v, %v", claimed, err)
	}
}

// Only an implement order of a task whose crate branch is its base branch
// reaches GitHub; every other claim proceeds as before.
func TestClaimMakesNoEnsureOutsideCrateBranchImplement(t *testing.T) {
	f := newCrateBranchClaimFixture(t)
	f.ensureErr = errors.New("ensure must not run")
	orders := map[string]string{
		"spec order":           f.order("crate-spec", f.withBr.ID, "crate/spring", core.StageSpec),
		"review order":         f.order("crate-review", f.withBr.ID, "crate/spring", core.StageReview),
		"task in no crate":     f.order("loose-task", "", "crate/spring", core.StageImplement),
		"crate with no branch": f.order("no-branch-task", f.noBranch.ID, "main", core.StageImplement),
		"different base":       f.order("main-based-task", f.withBr.ID, "main", core.StageImplement),
	}
	for name, id := range orders {
		if claimed, err := f.claim(id); err != nil || claimed.State != core.WorkOrderClaimed {
			t.Errorf("%s: claim = %+v, %v", name, claimed, err)
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("ensure calls = %+v, want none", f.calls)
	}
}
