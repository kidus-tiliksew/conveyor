package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
)

// These tests cover which merged pull request a start-up read and a timed read
// accept. Both find a pull request by branch name, so GitHub can answer with
// another one that merged from the same branch at the same commit.

// sweepWatched is the task that every case watches.
const sweepWatched = "landed"

// sweepWriteStore adds the writes that complete a task, and the policy status
// writes, to the steps that backgroundPairStore records. It can fail the read
// of one task's events.
type sweepWriteStore struct {
	*backgroundPairStore
	store.CrateStore
	eventsErr map[string]error
}

func (s *sweepWriteStore) ApplyTaskCommand(ctx context.Context, lease taskops.TaskLease, taskID string, cmd taskops.Command) (core.Task, error) {
	s.f.step("command %s %s", cmd.Kind, taskID)
	return s.backgroundPairStore.ApplyTaskCommand(ctx, lease, taskID, cmd)
}

func (s *sweepWriteStore) MergeTaskAtGateCommand(ctx context.Context, lease taskops.TaskLease, intervention core.Intervention, approvedHead string, confirmed core.Event, final *core.TaskApproval) (core.Task, error) {
	s.f.step("command %s %s", core.TaskInterventionMerge, intervention.TaskID)
	return s.backgroundPairStore.MergeTaskAtGateCommand(ctx, lease, intervention, approvedHead, confirmed, final)
}

func (s *sweepWriteStore) QueueReviewPolicyStatus(ctx context.Context, taskID, head, desired string) (core.ReviewPolicyStatus, bool, error) {
	s.f.step("policy-queue %s", taskID)
	return s.backgroundPairStore.QueueReviewPolicyStatus(ctx, taskID, head, desired)
}

func (s *sweepWriteStore) UpdateReviewPolicyStatus(ctx context.Context, row core.ReviewPolicyStatus) (core.ReviewPolicyStatus, error) {
	s.f.step("policy-update %s", row.TaskID)
	return s.backgroundPairStore.UpdateReviewPolicyStatus(ctx, row)
}

func (s *sweepWriteStore) ListCompactEvents(ctx context.Context, taskID string) ([]core.Event, error) {
	if err := s.eventsErr[taskID]; err != nil {
		return nil, err
	}
	return s.backgroundPairStore.ListCompactEvents(ctx, taskID)
}

// sweepFixture runs one trigger, a start or a fire of the timed fallback, over
// real tasks and records every step it takes.
type sweepFixture struct {
	*backgroundPairFixture
	st      *sweepWriteStore
	trigger string
	timer   *fallbackFixture
	started bool
	// logged holds the trigger's own lines, standard the process log's.
	logged, standard *lines
	numbers          int
	// lost makes a merge request fail before GitHub acts on it, and red makes
	// a check read answer with a failed check.
	lost, red bool
}

var sweepTriggers = []string{"start", "timer"}

func newSweepFixture(t *testing.T, trigger string) *sweepFixture {
	t.Helper()
	s := &sweepFixture{trigger: trigger, logged: &lines{}, standard: &lines{}, numbers: 10}
	var crates store.CrateStore
	switch trigger {
	case "start":
		memory := store.NewMemory()
		crates = memory.(store.CrateStore)
		s.backgroundPairFixture = wrapBackgroundPair(forgeReconcileCtx(), memory, newForgeDispatcher(memory))
	case "timer":
		memory := store.NewMemory()
		crates = memory.(store.CrateStore)
		s.timer = newFallbackFixtureOn(t, memory)
		s.timer.fallback.Logf = s.logged.logf
		s.backgroundPairFixture = wrapBackgroundPair(s.timer.ctx, s.timer.st, s.timer.fallback.Dispatcher)
	default:
		t.Fatalf("unknown trigger %q", trigger)
	}
	startupPRProcessLog(t, s.standard)
	s.st = &sweepWriteStore{backgroundPairStore: s.d.Store.(*backgroundPairStore), CrateStore: crates, eventsErr: map[string]error{}}
	s.d.Store = s.st
	s.d.Cfg.DeleteMergedTaskBranch = true

	view, merge := s.d.ViewPullRequest, s.d.RequestMerge
	s.d.ViewPullRequest = func(ctx context.Context, repo, branch string) (githubtrigger.PullRequest, error) {
		pr, err := view(ctx, repo, branch)
		if err == nil {
			s.step("answer #%d", pr.Number)
		}
		return pr, err
	}
	s.d.RequestMerge = func(ctx context.Context, repo string, number int) error {
		if s.lost {
			return errors.New("connection reset")
		}
		return merge(ctx, repo, number)
	}
	s.d.ReadCommitChecks = func(context.Context, string, string) (githubtrigger.CheckStatus, error) {
		s.step("checks")
		if s.red {
			return githubtrigger.CheckStatus{Checks: []githubtrigger.Check{{Name: "build", State: githubtrigger.CheckFailed}}}, nil
		}
		return githubtrigger.CheckStatus{}, nil
	}
	s.d.PublishPolicyStatus = func(_ context.Context, status githubtrigger.PolicyStatusPublication) (githubtrigger.PolicyStatusResult, error) {
		s.step("publish %s", strings.TrimPrefix(status.Branch, "conveyor/"))
		return githubtrigger.PolicyStatusResult{Written: true}, nil
	}
	s.d.DeleteBranch = func(_ context.Context, _, branch string) error {
		s.step("delete %s", strings.TrimPrefix(branch, "conveyor/"))
		return nil
	}
	s.d.ListPullRequestFiles = func(context.Context, string, int) ([]string, error) {
		s.step("files")
		return []string{"main.go"}, nil
	}
	s.d.ObserveDesignMerge = func(_ context.Context, _ monitor.Observation, taskID string) error {
		s.step("drift %s", taskID)
		return nil
	}
	return s
}

// fire runs the trigger once to its end and returns the steps it took.
func (s *sweepFixture) fire(t *testing.T) []string {
	t.Helper()
	if s.trigger == "start" {
		checks := &StartupChecks{Dispatcher: s.d, Logf: s.logged.logf, Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() }}
		s.take()
		checks.RunGitHub(s.ctx, []string{"test"})
		checks.Wait()
		return s.take()
	}
	if !s.started {
		s.started = true
		if step := s.timer.run(); !step.armed {
			t.Fatalf("start step=%+v, want the timer armed", step)
		}
	}
	s.take()
	if _, fired := s.timer.advance(time.Minute); !fired {
		t.Fatal("the timed fallback did not fire")
	}
	return s.take()
}

// sweepReadinessSteps are one locked readiness read that writes nothing.
func sweepReadinessSteps(id string, number int) []string {
	return append(backgroundPairReadSteps(id), fmt.Sprintf("answer #%d", number))
}

// idleSteps are the steps of one fire that finds number merged and writes
// nothing. A fire of the timer reads the task a second time, in the pull request
// pass that follows the sweep and locks after its read.
func (s *sweepFixture) idleSteps(id string, number int) []string {
	steps := sweepReadinessSteps(id, number)
	if s.trigger == "timer" {
		steps = append(steps, "read acme/app "+id, fmt.Sprintf("answer #%d", number), "ask "+id, "lock "+id)
	}
	return steps
}

// answerOpen says that GitHub finds number open for the branch of the task.
func (s *sweepFixture) answerOpen(id string, number int, mergeable string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	branch := "conveyor/" + id
	s.pulls[branch] = githubtrigger.PullRequest{Number: number, State: "open", Mergeable: mergeable, HeadSHA: gateHead, HeadRef: branch, BaseSHA: "base", MergedBy: "github-operator"}
}

// opened records that Conveyor opened a pull request for the task.
func (s *sweepFixture) opened(t *testing.T, id string, payload any) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.raw.AppendEvent(s.ctx, core.Event{TaskID: id, Kind: "pull_request.opened", Payload: raw}); err != nil {
		t.Fatal(err)
	}
}

func sweepOpening(repository string, number int) map[string]any {
	return map[string]any{"repository": repository, "number": number, "head_sha": gateHead}
}

// sweepShape describes a task that waits for its merge.
type sweepShape struct {
	name string
	// gate freezes the merge gate on. state is approved, awaiting (at the merge
	// gate), or recovered (an accepted review knocked out of approved).
	gate  bool
	state string
	// tier, when set, enforces a risk policy with that tier. raised raises it
	// after the request, and unsynced leaves the policy status unwritten.
	tier, raised riskpolicy.Tier
	unsynced     bool
	// request leaves an operator's merge request at the head whose answer was
	// lost, and held records a failed check before it.
	request, held bool
	// The rest is what the recorded merge writes.
	command                                 core.TaskCommand
	result                                  string
	approvals, bypasses, overrides, deletes int
}

func sweepShapes() []sweepShape {
	return []sweepShape{
		{name: "gate approved", gate: true, state: "approved", command: core.TaskMergeConfirm, result: "merged_outside_conveyor"},
		{name: "gate awaiting", gate: true, state: "awaiting", command: core.TaskMergeRecover, result: "merged_outside_conveyor"},
		{name: "off approved", state: "approved", command: core.TaskMergeConfirm, result: "already_merged"},
		{name: "off recovered", state: "recovered", command: core.TaskMergeRecover, result: "already_merged"},
		{name: "pending gate", gate: true, state: "awaiting", request: true, command: core.TaskInterventionMerge, deletes: 1},
		{name: "pending gate met", state: "awaiting", tier: riskpolicy.TierMedium, request: true, command: core.TaskInterventionMerge, approvals: 1, deletes: 1},
		{name: "pending gate short", state: "awaiting", tier: riskpolicy.TierMedium, raised: riskpolicy.TierHigh, request: true, command: core.TaskMergeRecover, result: "merged_outside_conveyor", bypasses: 1},
		{name: "pending operator held", state: "approved", held: true, request: true, command: core.TaskMergeConfirm, result: "already_merged", overrides: 1},
		{name: "pending operator met", state: "approved", tier: riskpolicy.TierMedium, request: true, command: core.TaskMergeConfirm, result: "already_merged", approvals: 1},
		{name: "off met", state: "approved", tier: riskpolicy.TierLow, command: core.TaskMergeConfirm, result: "already_merged"},
		{name: "off short", state: "approved", tier: riskpolicy.TierMedium, command: core.TaskMergeConfirm, result: "already_merged", bypasses: 1},
		{name: "gate short", state: "awaiting", tier: riskpolicy.TierMedium, command: core.TaskMergeRecover, result: "merged_outside_conveyor", bypasses: 1},
		{name: "status", state: "approved", tier: riskpolicy.TierLow, unsynced: true, command: core.TaskMergeConfirm, result: "already_merged"},
	}
}

func sweepShapeNamed(t *testing.T, name string) sweepShape {
	t.Helper()
	for _, shape := range sweepShapes() {
		if shape.name == name {
			return shape
		}
	}
	t.Fatalf("no shape %q", name)
	return sweepShape{}
}

// seedShape files the task that shape describes, with no recorded pull request.
func (s *sweepFixture) seedShape(t *testing.T, id string, shape sweepShape) {
	t.Helper()
	s.seed(t, id, backgroundPairGate(shape.gate), func(task *core.Task) {
		task.ApprovedHeadSHA, task.ReviewedHeadSHA = gateHead, gateHead
		if shape.tier != "" {
			task.SetupContract.Risk = riskPolicyFor(riskpolicy.ModeEnforce)
		}
		if shape.state != "approved" {
			task.State, task.NextStage = core.TaskRunning, core.StageReview
		}
		if shape.state == "awaiting" {
			task.ApprovedHeadSHA = ""
		}
	})
	if shape.tier != "" {
		recordPathRating(t, s.raw, s.ctx, id, riskMergeCase{riskpolicy.ModeEnforce, shape.tier, 0})
		createReviewRound(t, s.raw, s.ctx, id, 1)
	} else if shape.state == "recovered" {
		settleReviewRound(t, s.raw, s.ctx, id, 1, gateHead, 1)
	}
	if shape.state == "awaiting" {
		if _, err := taskops.New(s.raw).Perform(s.ctx, id, taskops.Command{Kind: core.TaskGateMerge, RecoveryStage: core.StageImplement, ProjectStages: true}); err != nil {
			t.Fatal(err)
		}
	}
	if shape.tier != "" && !shape.unsynced {
		if err := s.d.SyncReviewPolicyStatus(s.ctx, id); err != nil {
			t.Fatal(err)
		}
	}
}

// requestMerge makes the operator's merge act that shape asks for, whose answer
// GitHub loses.
func (s *sweepFixture) requestMerge(t *testing.T, id string, number int, shape sweepShape) {
	t.Helper()
	if !shape.request {
		return
	}
	s.answerOpen(id, number, "MERGEABLE")
	ctx := store.WithActor(s.ctx, gateOperator)
	if shape.held {
		s.red = true
		if err := s.d.MergeApprovedTaskAutomatically(ctx, s.current(t, id)); !errors.Is(err, ErrCheckStatusHeld) {
			t.Fatalf("automatic merge with a failed check err=%v, want a hold", err)
		}
		s.red = false
	}
	s.lost = true
	var err error
	if shape.state == "awaiting" {
		_, err = s.d.MergeAtGate(ctx, s.current(t, id), gateOperator)
	} else {
		err = s.d.MergeApprovedTask(ctx, s.current(t, id), gateOperator)
	}
	s.lost = false
	if err == nil || s.current(t, id).State == core.TaskMerged {
		t.Fatalf("a merge request with a lost answer err=%v left task=%+v", err, s.current(t, id))
	}
	if shape.raised != "" {
		raiseTier(t, ctx, s.raw, id, shape.raised)
		if err := s.d.SyncReviewPolicyStatus(s.ctx, id); err != nil {
			t.Fatal(err)
		}
	}
}

func (s *sweepFixture) current(t *testing.T, id string) core.Task {
	t.Helper()
	task, err := s.raw.GetTask(s.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

// seedMissed files the task of shape with one recorded pull request and an
// earlier lost merge request where shape has one, and returns its number.
func (s *sweepFixture) seedMissed(t *testing.T, id string, shape sweepShape) int {
	t.Helper()
	s.numbers += 10
	number := s.numbers
	s.seedShape(t, id, shape)
	s.opened(t, id, sweepOpening("acme/app", number))
	s.requestMerge(t, id, number, shape)
	return number
}

// seedDependent files a task whose queued order waits for id.
func (s *sweepFixture) seedDependent(t *testing.T, id string) string {
	t.Helper()
	dependent := id + "-dependent"
	s.seed(t, dependent, backgroundPairOff, func(task *core.Task) {
		task.State, task.NextStage, task.ApprovedHeadSHA, task.ReviewedHeadSHA = core.TaskQueued, core.StageImplement, "", ""
	})
	order := core.WorkOrder{ID: dependent + "-implement-1", TaskID: dependent, JobID: dependent + "-implement-1", Stage: core.StageImplement, State: core.WorkOrderQueued, Claimable: true}
	if err := s.raw.CreateJob(s.ctx, core.Job{ID: order.JobID, TaskID: dependent, Stage: core.StageImplement, State: core.JobPending}); err != nil {
		t.Fatal(err)
	}
	if err := storetest.For(s.raw).CreateWorkOrder(s.ctx, order); err != nil {
		t.Fatal(err)
	}
	if _, err := s.raw.AddTaskDependency(s.ctx, store.DependencyAdditionRequest{TaskID: dependent, DependsOnTaskID: id, Reason: "order", RequestID: dependent}); err != nil {
		t.Fatal(err)
	}
	if blocked := s.dependentOrder(t, dependent); blocked.QueueBlockedAt.IsZero() {
		t.Fatalf("dependent order=%+v, want its queue clock stopped", blocked)
	}
	return dependent
}

func (s *sweepFixture) dependentOrder(t *testing.T, id string) core.WorkOrder {
	t.Helper()
	orders, err := s.raw.ListTaskWorkOrders(s.ctx, id)
	if err != nil || len(orders) != 1 {
		t.Fatalf("dependent orders=%+v err=%v", orders, err)
	}
	return orders[0]
}

// whole is the durable record of the tasks with every policy status row. The
// orders in it carry their queue clocks.
func (s *sweepFixture) whole(t *testing.T, ids ...string) string {
	t.Helper()
	out := s.record(t, ids...)
	for _, id := range ids {
		rows, err := s.raw.ListReviewPolicyStatuses(s.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(rows)
		if err != nil {
			t.Fatal(err)
		}
		out += string(raw) + "\n"
	}
	return out
}

func (s *sweepFixture) requireWhole(t *testing.T, before string, ids ...string) {
	t.Helper()
	if after := s.whole(t, ids...); after != before {
		t.Fatalf("the record changed:\n%s\nbefore:\n%s", after, before)
	}
}

// requireRefused fires twice on a pull request that is not the task's own, and
// requires one read under the lock, one log line, and no write from each.
func (s *sweepFixture) requireRefused(t *testing.T, id string, number int, line string, ids ...string) {
	t.Helper()
	ids = append([]string{id}, ids...)
	policy := func() int {
		rows, err := s.raw.ListReviewPolicyStatuses(s.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return len(rows)
	}
	before, was, rows := s.whole(t, ids...), gateProofRead(t, s.raw, s.ctx, id), policy()
	for range 2 {
		s.standard.take()
		steps := s.fire(t)
		// The readiness read really ran: under the lock, for the task's branch,
		// and with this pull request as its answer.
		read := sweepReadinessSteps(id, number)
		if len(steps) < len(read) || !slices.Equal(steps[:len(read)], read) {
			t.Fatalf("steps=%v, want them to start with %v", steps, read)
		}
		now := gateProofRead(t, s.raw, s.ctx, id)
		credit := fmt.Sprintf("interventions %d then %d, approvals %d then %d", len(was.Interventions), len(now.Interventions), len(was.Approvals), len(now.Approvals))
		if now.Task.State == core.TaskMerged {
			t.Fatalf("pull request #%d, which is not the task's own, completed it: %s; steps=%v", number, credit, steps)
		}
		if len(now.Approvals) != len(was.Approvals) || len(now.Interventions) != len(was.Interventions) || now.Task.ApprovedHeadSHA != was.Task.ApprovedHeadSHA {
			t.Fatalf("pull request #%d, which is not the task's own, earned credit: %s; steps=%v", number, credit, steps)
		}
		if got := policy(); got != rows {
			t.Fatalf("pull request #%d, which is not the task's own, wrote a policy status: rows %d then %d; steps=%v", number, rows, got, steps)
		}
		s.requireWhole(t, before, ids...)
		requireBackgroundPairSteps(t, steps, s.idleSteps(id, number)...)
		if got := s.standard.take(); len(got) != 1 || !strings.Contains(got[0], "[task "+id+"]") || !strings.Contains(got[0], line) {
			t.Fatalf("process log=%v, want one line with %q", got, line)
		}
		if got := s.logged.take(); len(got) != 0 {
			t.Fatalf("the trigger's own lines=%v, want none", got)
		}
	}
}

// take returns the lines since the last take.
func (l *lines) take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	items := l.items
	l.items = nil
	return items
}

const sweepForeignLine = "is not the recorded pull request"

// requireCompleted fires once on the task's recorded pull request and requires
// that the locked readiness read itself completes the task. It reads GitHub
// once: a completed task leaves the pull request pass nothing to read, so that
// pass cannot stand in for the readiness read.
func (s *sweepFixture) requireCompleted(t *testing.T, id string, number int, shape sweepShape) []string {
	t.Helper()
	was := gateProofRead(t, s.raw, s.ctx, id)
	steps := s.fire(t)
	all := gateProofRead(t, s.raw, s.ctx, id)
	if all.Task.State != core.TaskMerged {
		t.Fatalf("the recorded pull request #%d left task=%s; steps=%v log=%v", number, all.TaskText, steps, s.standard.take())
	}
	read := sweepReadinessSteps(id, number)
	if len(steps) < len(read) || !slices.Equal(steps[:len(read)], read) || slices.Contains(steps[len(read):], "read acme/app "+id) {
		t.Fatalf("steps=%v, want one locked read first and no second read", steps)
	}
	if got := all.commands(t, shape.command); got != 1 {
		t.Fatalf("%s=%d, want 1", shape.command, got)
	}
	completion, other := "merge.reconciled", "merge.confirmed"
	if shape.command == core.TaskInterventionMerge {
		completion, other = other, completion
	}
	merged := all.payloads(t, completion)
	if len(merged) != 1 || len(all.payloads(t, other)) != 0 {
		t.Fatalf("%s=%v %s=%v, want one completion", completion, merged, other, all.payloads(t, other))
	}
	s.mu.Lock()
	head := s.pulls["conveyor/"+id].HeadSHA
	s.mu.Unlock()
	if merged[0]["merged_by"] != "github-operator" || merged[0]["head_sha"] != head || merged[0]["merge_commit_sha"] != "landed" || merged[0]["pull_request"] != float64(number) {
		t.Fatalf("%s=%v", completion, merged[0])
	}
	if shape.result != "" && merged[0]["result"] != shape.result {
		t.Fatalf("result=%v, want %s", merged[0]["result"], shape.result)
	}
	interventions := 0
	if shape.command == core.TaskInterventionMerge {
		interventions = 1
	}
	deletes := 0
	for _, step := range steps {
		if step == "delete "+id {
			deletes++
		}
	}
	got := []int{len(all.Interventions) - len(was.Interventions), len(all.Approvals) - len(was.Approvals), len(all.payloads(t, core.MergeBypassRecordedEvent)), len(all.payloads(t, store.EventCheckOverride)), deletes}
	want := []int{interventions, shape.approvals, shape.bypasses, shape.overrides, shape.deletes}
	if !slices.Equal(got, want) {
		t.Fatalf("interventions, approvals, bypasses, overrides, deletes=%v, want %v", got, want)
	}
	for _, step := range []string{"files", "drift " + id} {
		if !slices.Contains(steps, step) {
			t.Fatalf("steps=%v, want %q among them", steps, step)
		}
	}
	return steps
}

// requireControls proves that every spy above sees its write. One fire
// completes a task of each shape from its recorded pull request, merges an open
// one automatically, and records one that merged at another head. The completed
// task is replayed by the same fire and must not change.
func (s *sweepFixture) requireControls(t *testing.T, ids ...string) {
	t.Helper()
	before := s.whole(t, ids...)
	shapes := sweepShapes()
	for i, shape := range shapes {
		id := fmt.Sprintf("control-%d", i)
		number := s.seedMissed(t, id, shape)
		s.answerMerged(id, number, gateHead, "conveyor/"+id)
	}
	open, moved := "control-open", "control-moved"
	s.answerOpen(open, s.seedMissed(t, open, sweepShapeNamed(t, "off met")), "MERGEABLE")
	s.answerMerged(moved, s.seedMissed(t, moved, sweepShapeNamed(t, "gate approved")), movedHead, "conveyor/"+moved)
	steps := s.fire(t)
	want := []string{"checks", "publish " + open, "policy-update " + open, "merge.requested " + open, "merge " + open, "merge.confirmed " + open, "delete " + open,
		"command merge.confirm " + open, "merge.failed " + moved, "files"}
	for i, shape := range shapes {
		id := fmt.Sprintf("control-%d", i)
		want = append(want, fmt.Sprintf("command %s %s", shape.command, id), "drift "+id)
		if shape.result != "" {
			want = append(want, "merge.reconciled "+id)
		}
		if shape.overrides > 0 {
			want = append(want, store.EventCheckOverride+" "+id)
		}
		if shape.deletes > 0 {
			want = append(want, "delete "+id)
		}
		if shape.unsynced {
			want = append(want, "policy-queue "+id)
		}
		if all := gateProofRead(t, s.raw, s.ctx, id); all.Task.State != core.TaskMerged || len(all.payloads(t, core.MergeBypassRecordedEvent)) != shape.bypasses || len(all.Approvals) != shape.approvals {
			t.Fatalf("control %q: task=%s approvals=%s", shape.name, all.TaskText, all.ApprovalsText)
		}
	}
	for _, step := range want {
		if !slices.Contains(steps, step) {
			t.Fatalf("control steps:\n%s\nwant %q among them", strings.Join(steps, "\n"), step)
		}
	}
	for _, id := range ids {
		if slices.Contains(steps, "read acme/app "+id) {
			t.Fatalf("the completed task %s was read again", id)
		}
	}
	s.requireWhole(t, before, ids...)
}

// TestSweepMergeEffects: at a start and on the timer, another pull request that
// merged from the task's branch at the approved commit completes nothing. It
// earns no approval, publishes nothing, deletes no branch, and releases no
// dependent, on either merge gate and with a merge request still open. The
// recorded pull request then completes the task from the same reads.
func TestSweepMergeEffects(t *testing.T) {
	for _, trigger := range sweepTriggers {
		t.Run(trigger, func(t *testing.T) {
			for _, shape := range sweepShapes() {
				t.Run(shape.name, func(t *testing.T) {
					s := newSweepFixture(t, trigger)
					recorded := s.seedMissed(t, sweepWatched, shape)
					dependent := s.seedDependent(t, sweepWatched)
					if rows, err := s.raw.ListReviewPolicyStatuses(s.ctx, sweepWatched); err != nil || (len(rows) == 1) != (shape.tier != "" && !shape.unsynced) {
						t.Fatalf("seeded policy rows=%+v err=%v", rows, err)
					}
					s.answerMerged(sweepWatched, recorded+1, gateHead, "conveyor/"+sweepWatched)
					s.requireRefused(t, sweepWatched, recorded+1, sweepForeignLine, dependent)

					s.answerMerged(sweepWatched, recorded, gateHead, "conveyor/"+sweepWatched)
					s.requireCompleted(t, sweepWatched, recorded, shape)
					if released := s.dependentOrder(t, dependent); !released.QueueBlockedAt.IsZero() {
						t.Fatalf("dependent order=%+v, want its queue clock running", released)
					}
					if rows, err := s.raw.ListReviewPolicyStatuses(s.ctx, sweepWatched); err != nil || (len(rows) == 1) != (shape.tier != "") {
						t.Fatalf("policy rows after the merge=%+v err=%v", rows, err)
					}
					s.requireControls(t, sweepWatched, dependent)
				})
			}
			// A report that GitHub never delivered: the read finds the recorded
			// merge first, with no other pull request before it.
			t.Run("recover", func(t *testing.T) {
				for _, shape := range sweepShapes() {
					s := newSweepFixture(t, trigger)
					recorded := s.seedMissed(t, sweepWatched, shape)
					s.answerMerged(sweepWatched, recorded, gateHead, "conveyor/"+sweepWatched)
					s.requireCompleted(t, sweepWatched, recorded, shape)
				}
			})
		})
	}
}

// TestSweepIdentity: a start-up read and a timed read accept a merged pull
// request only when Conveyor recorded its number for the task in the configured
// repository and it came from the task's current branch.
func TestSweepIdentity(t *testing.T) {
	const recorded, other = 7, 8
	branch := "conveyor/" + sweepWatched
	each := func(t *testing.T, run func(*testing.T, *sweepFixture, sweepShape)) {
		t.Helper()
		for _, trigger := range sweepTriggers {
			for _, name := range []string{"gate approved", "gate awaiting", "off approved", "off recovered"} {
				t.Run(trigger+"/"+name, func(t *testing.T) {
					s, shape := newSweepFixture(t, trigger), sweepShapeNamed(t, name)
					s.seedShape(t, sweepWatched, shape)
					run(t, s, shape)
				})
			}
		}
	}

	t.Run("number", func(t *testing.T) {
		each(t, func(t *testing.T, s *sweepFixture, shape sweepShape) {
			s.opened(t, sweepWatched, sweepOpening("acme/app", recorded))
			s.answerMerged(sweepWatched, other, gateHead, branch)
			s.requireRefused(t, sweepWatched, other, sweepForeignLine)
			s.answerMerged(sweepWatched, recorded, gateHead, branch)
			s.requireCompleted(t, sweepWatched, recorded, shape)
		})
	})
	t.Run("repo", func(t *testing.T) {
		each(t, func(t *testing.T, s *sweepFixture, shape sweepShape) {
			s.opened(t, sweepWatched, sweepOpening("acme/other", recorded))
			s.answerMerged(sweepWatched, recorded, gateHead, branch)
			s.requireRefused(t, sweepWatched, recorded, sweepForeignLine)
			s.opened(t, sweepWatched, sweepOpening("acme/app", recorded))
			s.requireCompleted(t, sweepWatched, recorded, shape)
		})
	})
	t.Run("legacy", func(t *testing.T) {
		each(t, func(t *testing.T, s *sweepFixture, shape sweepShape) {
			// Older records name no repository.
			s.opened(t, sweepWatched, map[string]any{"number": recorded, "head_sha": gateHead})
			s.answerMerged(sweepWatched, other, gateHead, branch)
			s.requireRefused(t, sweepWatched, other, sweepForeignLine)
			s.answerMerged(sweepWatched, recorded, gateHead, branch)
			s.requireCompleted(t, sweepWatched, recorded, shape)
		})
	})
	t.Run("history", func(t *testing.T) {
		each(t, func(t *testing.T, s *sweepFixture, shape sweepShape) {
			s.opened(t, sweepWatched, sweepOpening("acme/app", recorded))
			s.opened(t, sweepWatched, sweepOpening("acme/app", recorded+20))
			s.answerMerged(sweepWatched, other, gateHead, branch)
			s.requireRefused(t, sweepWatched, other, sweepForeignLine)
			// The earlier of the two recorded pull requests is the one that merged.
			s.answerMerged(sweepWatched, recorded, gateHead, branch)
			s.requireCompleted(t, sweepWatched, recorded, shape)
		})
	})
	t.Run("branch", func(t *testing.T) {
		each(t, func(t *testing.T, s *sweepFixture, shape sweepShape) {
			// The task moved from its former branch to the one it has now.
			s.opened(t, sweepWatched, sweepOpening("acme/app", recorded))
			s.answerMerged(sweepWatched, recorded, gateHead, "conveyor/former")
			s.requireRefused(t, sweepWatched, recorded, sweepForeignLine)
			s.answerMerged(sweepWatched, recorded, gateHead, branch)
			s.requireCompleted(t, sweepWatched, recorded, shape)
		})
	})
	t.Run("missing", func(t *testing.T) {
		each(t, func(t *testing.T, s *sweepFixture, shape sweepShape) {
			s.answerMerged(sweepWatched, recorded, gateHead, branch)
			s.requireRefused(t, sweepWatched, recorded, sweepForeignLine)
			s.opened(t, sweepWatched, sweepOpening("acme/app", recorded))
			s.requireCompleted(t, sweepWatched, recorded, shape)
		})
	})
	t.Run("bad", func(t *testing.T) {
		const line = "decode recorded pull request"
		malformed := map[string]any{"number": "seven"}
		t.Run("alone", func(t *testing.T) {
			each(t, func(t *testing.T, s *sweepFixture, _ sweepShape) {
				s.opened(t, sweepWatched, malformed)
				s.answerMerged(sweepWatched, recorded, gateHead, branch)
				s.requireRefused(t, sweepWatched, recorded, line)
			})
		})
		t.Run("before the match", func(t *testing.T) {
			each(t, func(t *testing.T, s *sweepFixture, shape sweepShape) {
				s.opened(t, sweepWatched, malformed)
				s.opened(t, sweepWatched, sweepOpening("acme/app", recorded))
				s.answerMerged(sweepWatched, recorded, gateHead, branch)
				before := s.whole(t, sweepWatched)
				steps := s.fire(t)
				if got := s.standard.take(); len(got) != 1 || !strings.Contains(got[0], line) {
					t.Fatalf("process log=%v, want one line with %q", got, line)
				}
				// Readiness ends at the bad record. The timer's pull request pass
				// skips it and finds the valid one, which completes a task that
				// this pass can complete.
				if shape.state == "recovered" || s.trigger == "start" {
					requireBackgroundPairSteps(t, steps, s.idleSteps(sweepWatched, recorded)...)
					s.requireWhole(t, before, sweepWatched)
					return
				}
				idle := s.idleSteps(sweepWatched, recorded)
				if len(steps) <= len(idle) || !slices.Equal(steps[:len(idle)], idle) || s.current(t, sweepWatched).State != core.TaskMerged {
					t.Fatalf("steps=%v, want the pull request pass to complete the task", steps)
				}
			})
		})
		t.Run("after the match", func(t *testing.T) {
			each(t, func(t *testing.T, s *sweepFixture, shape sweepShape) {
				s.opened(t, sweepWatched, sweepOpening("acme/app", recorded))
				s.opened(t, sweepWatched, malformed)
				s.answerMerged(sweepWatched, recorded, gateHead, branch)
				s.requireCompleted(t, sweepWatched, recorded, shape)
			})
		})
		t.Run("unread", func(t *testing.T) {
			for _, trigger := range sweepTriggers {
				for _, name := range []string{"gate approved", "gate awaiting", "off approved"} {
					t.Run(trigger+"/"+name, func(t *testing.T) {
						s, shape := newSweepFixture(t, trigger), sweepShapeNamed(t, name)
						s.seedShape(t, sweepWatched, shape)
						s.opened(t, sweepWatched, sweepOpening("acme/app", recorded))
						s.answerMerged(sweepWatched, recorded, gateHead, branch)
						s.st.eventsErr[sweepWatched] = errors.New("events unavailable")
						before := s.whole(t, sweepWatched)
						steps := s.fire(t)
						requireBackgroundPairSteps(t, steps, s.idleSteps(sweepWatched, recorded)...)
						s.requireWhole(t, before, sweepWatched)
						if got := s.standard.matching("events unavailable"); len(got) != 1 {
							t.Fatalf("process log=%v, want the failed read once", s.standard.take())
						}
						// The timer's pull request pass reads the events too, and says
						// so on the trigger's own log.
						if got := s.logged.take(); len(got) != map[string]int{"start": 0, "timer": 1}[trigger] {
							t.Fatalf("the trigger's own lines=%v", got)
						}
						delete(s.st.eventsErr, sweepWatched)
						s.requireCompleted(t, sweepWatched, recorded, shape)
					})
				}
			}
		})
	})
	t.Run("bothWrong", func(t *testing.T) {
		each(t, func(t *testing.T, s *sweepFixture, _ sweepShape) {
			s.opened(t, sweepWatched, sweepOpening("acme/app", recorded))
			// Another pull request at another commit is no mismatch of this task.
			s.answerMerged(sweepWatched, other, movedHead, branch)
			s.requireRefused(t, sweepWatched, other, sweepForeignLine)
			s.answerMerged(sweepWatched, recorded, movedHead, branch)
			if steps := s.fire(t); !slices.Contains(steps, "merge.failed "+sweepWatched) {
				t.Fatalf("steps=%v, want the recorded pull request to record its mismatch", steps)
			}
		})
	})
	t.Run("head", func(t *testing.T) {
		each(t, func(t *testing.T, s *sweepFixture, shape sweepShape) {
			s.opened(t, sweepWatched, sweepOpening("acme/app", recorded))
			s.answerMerged(sweepWatched, recorded, movedHead, branch)
			for range 2 {
				s.fire(t)
				all := gateProofRead(t, s.raw, s.ctx, sweepWatched)
				failed := all.payloads(t, "merge.failed")
				if all.Task.State == core.TaskMerged || len(failed) != 1 {
					t.Fatalf("task=%s merge.failed=%v, want one mismatch and no merge", all.TaskText, failed)
				}
				if failed[0]["reason_code"] != "merged_head_mismatch" || failed[0]["pull_request"] != float64(recorded) || failed[0]["merged_head_sha"] != movedHead ||
					failed[0]["expected_head_sha"] != gateHead || failed[0]["merge_commit_sha"] != "landed" {
					t.Fatalf("merge.failed=%v", failed[0])
				}
			}
			s.standard.take()
			s.answerMerged(sweepWatched, recorded, gateHead, branch)
			s.requireCompleted(t, sweepWatched, recorded, shape)
		})
	})
	// Each view costs at most two GitHub requests, one list and one detail.
	t.Run("cost", func(t *testing.T) {
		views := func(steps []string) int {
			count := 0
			for _, step := range steps {
				if step == "read acme/app "+sweepWatched {
					count++
				}
			}
			return count
		}
		for _, trigger := range sweepTriggers {
			t.Run(trigger, func(t *testing.T) {
				want := map[string]int{"other": 1, "recorded": 1, "unknown": 1}
				if trigger == "timer" {
					want = map[string]int{"other": 2, "recorded": 1, "unknown": 4}
				}
				for _, name := range []string{"gate approved", "off approved"} {
					s := newSweepFixture(t, trigger)
					s.seedShape(t, sweepWatched, sweepShapeNamed(t, name))
					s.opened(t, sweepWatched, sweepOpening("acme/app", recorded))
					if name == "gate approved" {
						s.answerOpen(sweepWatched, recorded, "UNKNOWN")
						if got := views(s.fire(t)); got != want["unknown"] {
							t.Fatalf("%s: views of an open pull request=%d, want %d", name, got, want["unknown"])
						}
					}
					s.answerMerged(sweepWatched, other, gateHead, branch)
					if got := views(s.fire(t)); got != want["other"] {
						t.Fatalf("%s: views of another pull request=%d, want %d", name, got, want["other"])
					}
					s.answerMerged(sweepWatched, recorded, gateHead, branch)
					if got := views(s.fire(t)); got != want["recorded"] || s.current(t, sweepWatched).State != core.TaskMerged {
						t.Fatalf("%s: views of the recorded pull request=%d, want %d and a merge", name, got, want["recorded"])
					}
				}
			})
		}
	})
}

// sweepStaleShapes are the tasks whose approval goes stale while a new review
// of their latest commit runs. The gate-off task enforces a risk policy.
func sweepStaleShapes() []sweepShape {
	return []sweepShape{
		{name: "off", state: "approved", tier: riskpolicy.TierLow, unsynced: true, command: core.TaskMergeRecover, result: "already_merged"},
		{name: "gate approved", gate: true, state: "approved", command: core.TaskMergeConfirm, result: "merged_outside_conveyor"},
		{name: "gate awaiting", gate: true, state: "awaiting", command: core.TaskMergeRecover, result: "merged_outside_conveyor"},
	}
}

// seedStale files the task of shape, whose accepted review went stale when new
// commits arrived. The gate-off task is back in the queue for their review, and
// their risk is rated without a policy status.
func (s *sweepFixture) seedStale(t *testing.T, id string, shape sweepShape) int {
	t.Helper()
	number := s.seedMissed(t, id, shape)
	if created, err := s.raw.MarkTaskApprovalStale(s.ctx, id, gateHead, movedHead, "delta", "head-changed"); err != nil || !created {
		t.Fatalf("stale approval created=%t err=%v", created, err)
	}
	if shape.tier != "" {
		if _, _, err := s.raw.RecordRiskRating(s.ctx, core.RiskRating{TaskID: id, Key: core.PathRiskKey(movedHead), Source: core.RiskSourcePathRule, Tier: shape.tier,
			HeadSHA: movedHead, BaseSHA: "base", DeclarationState: riskpolicy.DeclarationPresent, Reason: "path rule"}); err != nil {
			t.Fatal(err)
		}
		if _, err := taskops.New(s.raw).Perform(s.ctx, id, taskops.Command{Kind: core.TaskRefreshReview, NextStage: core.StageReview, ProjectStages: true}); err != nil {
			t.Fatal(err)
		}
	}
	if current := s.current(t, id); !current.ApprovalStale || shape.tier != "" && current.State != core.TaskQueued || s.policyRows(t, id) != 0 {
		t.Fatalf("seeded task=%+v policy rows=%d, want a stale approval and no row", current, s.policyRows(t, id))
	}
	return number
}

func (s *sweepFixture) policyRows(t *testing.T, id string) int {
	t.Helper()
	rows, err := s.raw.ListReviewPolicyStatuses(s.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return len(rows)
}

// renew records the accepted review of the new commits.
func (s *sweepFixture) renew(t *testing.T, id string) {
	t.Helper()
	settleReviewRound(t, s.raw, s.ctx, id, 2, movedHead, 2)
	if err := s.raw.BindTaskApproval(s.ctx, id, movedHead); err != nil {
		t.Fatal(err)
	}
}

// TestSweepStaleApproval: while a new review runs, another pull request that
// merged still leaves a start-up or timed read one log line and nothing else.
// The recorded pull request keeps the answer that a stale approval gets, and it
// completes the task once the approval names the merged commit.
func TestSweepStaleApproval(t *testing.T) {
	readers := map[string]readinessReader{"start": readByStartup, "timer": readByTimer}
	for _, trigger := range sweepTriggers {
		for _, shape := range sweepStaleShapes() {
			t.Run(trigger+"/"+shape.name, func(t *testing.T) {
				s := newSweepFixture(t, trigger)
				recorded := s.seedStale(t, sweepWatched, shape)
				dependent := s.seedDependent(t, sweepWatched)
				s.answerMerged(sweepWatched, recorded+1, movedHead, "conveyor/"+sweepWatched)
				s.requireRefused(t, sweepWatched, recorded+1, sweepForeignLine, dependent)

				s.answerMerged(sweepWatched, recorded, movedHead, "conveyor/"+sweepWatched)
				before := s.whole(t, sweepWatched, dependent)
				steps, idle := s.fire(t), s.idleSteps(sweepWatched, recorded)
				if shape.tier == "" {
					requireBackgroundPairSteps(t, steps, idle...)
					s.requireWhole(t, before, sweepWatched, dependent)
				} else {
					read := len(sweepReadinessSteps(sweepWatched, recorded))
					requireBackgroundPairSteps(t, steps, slices.Insert(idle, read, "policy-queue "+sweepWatched)...)
					if got := s.policyRows(t, sweepWatched); got != 1 {
						t.Fatalf("policy rows=%d, want the stale refusal to queue one", got)
					}
					// The sweep hides the refusal, so the same read shows it.
					task := s.current(t, sweepWatched)
					if err := s.d.readAndMerge(s.ctx, task, mergeAct{}, readers[trigger]); err == nil || !strings.Contains(err.Error(), "the approval of the task is stale") {
						t.Fatalf("err=%v, want the stale refusal", err)
					}
					if changed, err := s.d.gateOffMergeReadinessFor(s.ctx, task, readers[trigger]); err != nil || !changed {
						t.Fatalf("changed=%t err=%v, want the stale approval counted as a change", changed, err)
					}
				}
				if got := s.standard.take(); len(got) != 0 {
					t.Fatalf("process log=%v, want none for the recorded pull request", got)
				}
				if got := s.current(t, sweepWatched); got.State == core.TaskMerged || !got.ApprovalStale {
					t.Fatalf("task=%+v, want it open with its stale approval", got)
				}

				s.renew(t, sweepWatched)
				s.requireCompleted(t, sweepWatched, recorded, shape)
				if released := s.dependentOrder(t, dependent); !released.QueueBlockedAt.IsZero() {
					t.Fatalf("dependent order=%+v, want its queue clock running", released)
				}
			})
		}
		// GitHub can say merged before it names the merge commit. The gate-on
		// read then waits, but another pull request is refused all the same.
		for _, name := range []string{"gate approved", "gate awaiting"} {
			t.Run(trigger+"/no commit/"+name, func(t *testing.T) {
				s, shape := newSweepFixture(t, trigger), sweepShapeNamed(t, name)
				recorded := s.seedMissed(t, sweepWatched, shape)
				answer := func(number int, commit string) {
					s.answerMerged(sweepWatched, number, gateHead, "conveyor/"+sweepWatched)
					s.mu.Lock()
					defer s.mu.Unlock()
					pr := s.pulls["conveyor/"+sweepWatched]
					pr.MergeCommitSHA = commit
					s.pulls["conveyor/"+sweepWatched] = pr
				}
				answer(recorded+1, "")
				s.requireRefused(t, sweepWatched, recorded+1, sweepForeignLine)
				answer(recorded, "")
				before := s.whole(t, sweepWatched)
				requireBackgroundPairSteps(t, s.fire(t), s.idleSteps(sweepWatched, recorded)...)
				s.requireWhole(t, before, sweepWatched)
				if got := s.standard.take(); len(got) != 0 {
					t.Fatalf("process log=%v, want none for the recorded pull request", got)
				}
				answer(recorded, "landed")
				s.requireCompleted(t, sweepWatched, recorded, shape)
			})
		}
	}
}

// TestSweepOtherReads: the readers beside a start and the timer keep their
// rule. A delivery needs the recorded pull request. The ordinary sweep, a
// person's read, and every merge act compare only the head.
func TestSweepOtherReads(t *testing.T) {
	const recorded, other = 7, 8
	seeded := func(t *testing.T, gate backgroundPairGate, number int, head string) (*backgroundPairFixture, core.Task) {
		t.Helper()
		f := newBackgroundPairFixture()
		startupPRProcessLog(t, &lines{})
		task := f.seed(t, sweepWatched, gate)
		openPullRequest(t, f.raw, f.ctx, task.ID, recorded, backgroundPairHead)
		f.answerMerged(task.ID, number, head, task.Branch)
		return f, task
	}
	state := func(t *testing.T, f *backgroundPairFixture) core.TaskState {
		t.Helper()
		task, err := f.raw.GetTask(f.ctx, sweepWatched)
		if err != nil {
			t.Fatal(err)
		}
		return task.State
	}
	// Each act reads the pull request it is given at the approved head and
	// completes, and leaves the task open when only the head differs.
	headOnly := func(t *testing.T, gate backgroundPairGate, act func(*testing.T, *backgroundPairFixture, core.Task)) {
		t.Helper()
		for _, tc := range []struct {
			head string
			want core.TaskState
		}{{backgroundPairHead, core.TaskMerged}, {movedHead, core.TaskApproved}} {
			f, task := seeded(t, gate, other, tc.head)
			act(t, f, task)
			if steps := f.take(); !slices.Contains(steps, "read acme/app "+task.ID) {
				t.Fatalf("steps=%v, want a read", steps)
			}
			if got := state(t, f); got != tc.want {
				t.Fatalf("another pull request at %s left state=%s, want %s", tc.head, got, tc.want)
			}
		}
	}

	t.Run("delivery", func(t *testing.T) {
		for _, gate := range []backgroundPairGate{backgroundPairOn, backgroundPairOff} {
			for _, trigger := range backgroundPairTriggers()[1:] {
				f, task := seeded(t, gate, other, backgroundPairHead)
				before := f.record(t, task.ID)
				if err := trigger.run(f, task); err != nil {
					t.Fatal(err)
				}
				if steps := f.take(); !slices.Contains(steps, "read acme/app "+task.ID) {
					t.Fatalf("%s: steps=%v, want a read", trigger.name, steps)
				}
				f.requireUnchanged(t, before, task.ID)
				f.answerMerged(task.ID, recorded, backgroundPairHead, task.Branch)
				if err := trigger.run(f, task); err != nil || state(t, f) != core.TaskMerged {
					t.Fatalf("%s: state=%s err=%v, want the recorded merge", trigger.name, state(t, f), err)
				}
			}
		}
	})
	t.Run("ordinary", func(t *testing.T) {
		for _, gate := range []backgroundPairGate{backgroundPairOn, backgroundPairOff} {
			headOnly(t, gate, func(t *testing.T, f *backgroundPairFixture, _ core.Task) {
				if _, err := f.d.ReconcileMergeReadiness(f.ctx); err != nil {
					t.Fatal(err)
				}
			})
		}
	})
	t.Run("person", func(t *testing.T) {
		for _, gate := range []backgroundPairGate{backgroundPairOn, backgroundPairOff} {
			headOnly(t, gate, func(t *testing.T, f *backgroundPairFixture, task core.Task) {
				if _, err := f.d.ReadMergeReadiness(f.ctx, task); err != nil {
					t.Fatal(err)
				}
			})
		}
	})
	// With a stale approval, every other reader keeps its order: the stale
	// answer comes first, also for another pull request, with its status update.
	t.Run("stale", func(t *testing.T) {
		stale := func(t *testing.T, shape sweepShape) *sweepFixture {
			t.Helper()
			s := newSweepFixture(t, "start")
			s.answerMerged(sweepWatched, s.seedStale(t, sweepWatched, shape)+1, movedHead, "conveyor/"+sweepWatched)
			s.take()
			return s
		}
		shapes := sweepStaleShapes()
		off := shapes[0]
		for name, run := range map[string]func(*sweepFixture, core.Task) error{
			"check delivery": func(s *sweepFixture, task core.Task) error {
				return s.d.ApplyChecksDelivery(s.ctx, "acme/app", "", []string{task.Branch})
			},
			"ordinary sweep": func(s *sweepFixture, _ core.Task) error {
				changed, err := s.d.ReconcileMergeReadiness(s.ctx)
				if err == nil && changed != 1 {
					err = fmt.Errorf("sweep changed %d tasks, want 1", changed)
				}
				return err
			},
		} {
			t.Run(name, func(t *testing.T) {
				s := stale(t, off)
				if err := run(s, s.current(t, sweepWatched)); err != nil {
					t.Fatal(err)
				}
				requireBackgroundPairSteps(t, s.take(), append(sweepReadinessSteps(sweepWatched, 21), "policy-queue "+sweepWatched)...)
				if got := s.standard.take(); len(got) != 0 || s.policyRows(t, sweepWatched) != 1 {
					t.Fatalf("process log=%v policy rows=%d, want no line and one row", got, s.policyRows(t, sweepWatched))
				}
			})
		}
		t.Run("refusal", func(t *testing.T) {
			for _, reader := range []readinessReader{readByDelivery, readBySweep, readByAct} {
				s := stale(t, off)
				if err := s.d.readAndMerge(s.ctx, s.current(t, sweepWatched), mergeAct{}, reader); err == nil || !strings.Contains(err.Error(), "the approval of the task is stale") {
					t.Fatalf("reader %d err=%v, want the stale refusal", reader, err)
				}
				if got := s.policyRows(t, sweepWatched); got != 1 {
					t.Fatalf("reader %d policy rows=%d, want 1", reader, got)
				}
			}
		})
		t.Run("gate on", func(t *testing.T) {
			for _, shape := range shapes[1:] {
				for _, reader := range []readinessReader{readByPerson, readByDelivery, readBySweep} {
					s := stale(t, shape)
					before := s.whole(t, sweepWatched)
					readiness, err := s.d.readMergeReadinessLocked(s.ctx, s.current(t, sweepWatched), reader)
					if err != nil || readiness.State != "MERGED_HEAD_MISMATCH" || readiness.Number != 21 {
						t.Fatalf("%s: reader %d readiness=%+v err=%v", shape.name, reader, readiness, err)
					}
					s.requireWhole(t, before, sweepWatched)
				}
			}
		})
	})
	t.Run("act", func(t *testing.T) {
		// due records an unanswered check read whose deadline has passed.
		due := func(t *testing.T, f *backgroundPairFixture, task core.Task) time.Time {
			t.Helper()
			at := f.d.checkClock().Add(-time.Minute)
			event := core.Event{TaskID: task.ID, Kind: store.EventCheckPending, Payload: core.JSONPayload(map[string]any{
				"workspace": "test", "task_id": task.ID, "head_sha": backgroundPairHead, "reason": "read_failed", "read_failed": true, "read_failure": "bad gateway", "checks": []any{}, "deadline": at,
			})}
			if _, err := f.raw.RecordCheckStatusDeadline(f.ctx, task.ID, backgroundPairHead, at, event); err != nil {
				t.Fatal(err)
			}
			return f.d.checkClock()
		}
		for _, act := range []struct {
			name string
			run  func(*testing.T, *backgroundPairFixture, core.Task) error
		}{
			{"operator", func(_ *testing.T, f *backgroundPairFixture, task core.Task) error {
				return f.d.MergeApprovedTask(f.ctx, task, gateOperator)
			}},
			{"automatic", func(_ *testing.T, f *backgroundPairFixture, task core.Task) error {
				return f.d.MergeApprovedTaskAutomatically(f.ctx, task)
			}},
			{"retry", func(t *testing.T, f *backgroundPairFixture, task core.Task) error {
				due(t, f, task)
				return f.d.readAndMergeIfRetryDue(f.ctx, task.ID)
			}},
			{"deadline", func(t *testing.T, f *backgroundPairFixture, task core.Task) error {
				return f.d.fireCheckStatusDeadline(f.ctx, task.ID, due(t, f, task))
			}},
		} {
			t.Run(act.name, func(t *testing.T) {
				headOnly(t, backgroundPairOff, func(t *testing.T, f *backgroundPairFixture, task core.Task) {
					// The other head answers a refusal, which the state proves.
					if err := act.run(t, f, task); err != nil && !errors.Is(err, errMergeIneligible) {
						t.Fatal(err)
					}
				})
			})
		}
		// The read that confirms a requested merge takes GitHub's word that it
		// merged, because the request already pinned the head.
		t.Run("confirmation", func(t *testing.T) {
			f, task := seeded(t, backgroundPairOff, recorded, backgroundPairHead)
			f.answer(task.ID, "MERGEABLE", backgroundPairHead)
			f.d.RequestMerge = func(context.Context, string, int) error {
				f.step("request")
				f.answerMerged(task.ID, other, backgroundPairHead, task.Branch)
				return nil
			}
			if err := f.d.MergeApprovedTaskAutomatically(f.ctx, task); err != nil || state(t, f) != core.TaskMerged || !slices.Contains(f.take(), "request") {
				t.Fatalf("state=%s err=%v, want the requested merge confirmed", state(t, f), err)
			}
		})
	})
}

// TestSweepOriginRequired: a read that names no known origin is refused before
// it asks GitHub or writes anything, so a caller that forgets its origin cannot
// get the rule that compares only the head. The same call with a named origin
// completes the task.
func TestSweepOriginRequired(t *testing.T) {
	for _, tc := range []struct {
		name string
		gate backgroundPairGate
		call func(*backgroundPairFixture, core.Task, readinessReader) error
	}{
		{"sweep", backgroundPairOn, func(f *backgroundPairFixture, _ core.Task, reader readinessReader) error {
			_, err := f.d.reconcileMergeReadiness(f.ctx, reader)
			return err
		}},
		{"gate-on read", backgroundPairOn, func(f *backgroundPairFixture, task core.Task, reader readinessReader) error {
			_, err := f.d.readMergeReadinessLocked(f.ctx, task, reader)
			return err
		}},
		{"gate-off read", backgroundPairOff, func(f *backgroundPairFixture, task core.Task, reader readinessReader) error {
			_, err := f.d.gateOffMergeReadinessFor(f.ctx, task, reader)
			return err
		}},
		{"merge", backgroundPairOff, func(f *backgroundPairFixture, task core.Task, reader readinessReader) error {
			return f.d.mergeApprovedTaskLocked(f.ctx, task, mergeAct{}, reader)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBackgroundPairFixture()
			task := f.seed(t, sweepWatched, tc.gate)
			openPullRequest(t, f.raw, f.ctx, task.ID, 7, backgroundPairHead)
			f.answerMerged(task.ID, 7, backgroundPairHead, task.Branch)
			before := f.record(t, task.ID)
			var zero readinessReader
			for _, reader := range []readinessReader{zero, readByAct + 1} {
				if err := tc.call(f, task, reader); err == nil || !strings.Contains(err.Error(), "names no known origin") {
					t.Fatalf("reader %d err=%v, want a refusal", reader, err)
				}
				requireBackgroundPairSteps(t, f.take())
				f.requireUnchanged(t, before, task.ID)
			}
			if err := tc.call(f, task, readByStartup); err != nil {
				t.Fatal(err)
			}
			if current, err := f.raw.GetTask(f.ctx, task.ID); err != nil || current.State != core.TaskMerged || !slices.Contains(f.take(), "read acme/app "+task.ID) {
				t.Fatalf("task=%+v err=%v, want the named origin to complete it", current, err)
			}
		})
	}
}
