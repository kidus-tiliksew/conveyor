package storetest

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// RunReviewPolicyStatusConformance proves on every backend that an enforcing
// task holds at most one conveyor/review-policy row per head; that a queue
// writes the row, its event, and the head's review_policy_status job together
// and writes nothing when the row already holds the state; that an update
// follows the row lifecycle and refuses a stale revision; that off and record
// tasks queue nothing; that every row and every policy status event names the
// workspace as its author, and an update that names another is refused; that
// concurrent queues for one head record one write per change; and that a merge
// bypass commits with the completion it explains, once per task and head,
// crediting no approval, and rolls back with it (req-risk-based-review
// AC-10.1, AC-10.3; req-delivery-and-forge AC-3.4; component-git-delivery
// invariant 37; component-submission-merge invariant 66).
func RunReviewPolicyStatusConformance(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	fileTask := func(t *testing.T, mode riskpolicy.Mode, gate bool) core.Task {
		t.Helper()
		id := core.NewTaskID()
		task := core.Task{ID: id, Workspace: x.Workspace, Repo: "conveyor", Title: id, BaseBranch: "main", Branch: "conveyor/task-" + id,
			State: core.TaskRunning, NextStage: core.StageReview, ReviewedHeadSHA: "policy-head", PolicyVersion: 1, MergeApproval: true, CreatedAt: time.Now().UTC().Truncate(time.Microsecond)}
		task.SetupContract = config.PolicyContract{MaxBounces: 3, Risk: &riskpolicy.Policy{Mode: mode, Tiers: riskpolicy.DefaultTable()}, Review: config.ReviewPanel{Seats: []config.ReviewSeat{{}}}}
		requireOK(t, st.CreateTask(ctx, task))
		if gate {
			out, err := taskops.New(st).Perform(ctx, id, taskops.Command{Kind: core.TaskGateMerge, RecoveryStage: core.StageImplement, ProjectStages: true})
			requireOK(t, err)
			if out.Task.State != core.TaskAwaiting {
				t.Fatalf("gate task=%+v", out.Task)
			}
		}
		stored, err := st.GetTask(ctx, id)
		requireOK(t, err)
		return stored
	}
	countEvents := func(t *testing.T, taskID, kind string) int {
		t.Helper()
		events, err := st.ListEvents(ctx, taskID)
		requireOK(t, err)
		n := 0
		for _, event := range events {
			if event.Kind == kind {
				n++
			}
		}
		return n
	}
	activeJob := func(t *testing.T, taskID, head string) bool {
		t.Helper()
		args := queue.ReviewPolicyStatusArgs{TaskID: taskID, HeadSHA: head}
		job, err := logqueue.Load(ctx, st.Log(), x.Workspace, logqueue.StreamFor(args.Kind(), args.UniqueKey()))
		requireOK(t, err)
		return job.Active()
	}

	t.Run("StartupReadsOnlyRelevantTasks", func(t *testing.T) {
		active := fileTask(t, riskpolicy.ModeEnforce, false)
		terminal := active
		terminal.ID = core.NewTaskID()
		terminal.Branch = "conveyor/task-" + terminal.ID
		terminal.State = core.TaskMerged
		terminal.Body = strings.Repeat("UNUSED-STARTUP-TASK-BODY", 2048)
		requireOK(t, st.CreateTask(ctx, terminal))
		_, _, err := st.QueueReviewPolicyStatus(ctx, terminal.ID, "terminal-head", core.PolicyStatusSuccess)
		requireOK(t, err)
		irrelevant := terminal
		irrelevant.ID = core.NewTaskID()
		irrelevant.Branch = "conveyor/task-" + irrelevant.ID
		requireOK(t, st.CreateTask(ctx, irrelevant))
		tasks, err := st.ListTasks(ctx)
		requireOK(t, err)
		statuses, err := st.ListOpenReviewPolicyStatuses(ctx)
		requireOK(t, err)
		open := make(map[string]bool)
		for _, status := range statuses {
			open[status.TaskID] = true
		}
		want := []core.Task{}
		for _, task := range tasks {
			if !core.TaskTerminal(task.State) || open[task.ID] {
				want = append(want, core.Task{ID: task.ID, State: task.State, SetupContract: task.SetupContract})
			}
		}
		if x.DrainReadBytes != nil {
			x.DrainReadBytes()
		}
		got, err := st.ListReviewPolicyReconciliationTasks(ctx)
		requireOK(t, err)
		sort.Slice(want, func(i, j int) bool { return want[i].ID < want[j].ID })
		sort.Slice(got, func(i, j int) bool { return got[i].ID < got[j].ID })
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("startup tasks = %+v, want full-read selection %+v", got, want)
		}
		if x.DrainReadBytes != nil {
			if received := x.DrainReadBytes()["ListReviewPolicyReconciliationTasks"]; received >= uint64(len(terminal.Body)) {
				t.Fatalf("startup task read received %d bytes including an unused task body", received)
			}
		}
	})

	t.Run("QueueUpdateAndReopen", func(t *testing.T) {
		task := fileTask(t, riskpolicy.ModeEnforce, false)
		row, wrote, err := st.QueueReviewPolicyStatus(ctx, task.ID, "head-1", core.PolicyStatusPending)
		if err != nil || !wrote || row.State != core.ReviewPolicyStatusQueued || row.Desired != core.PolicyStatusPending || row.Revision != 1 || row.CreatedAt.IsZero() {
			t.Fatalf("first queue row=%+v wrote=%t err=%v", row, wrote, err)
		}
		if !activeJob(t, task.ID, "head-1") {
			t.Fatal("the queue enqueued no review_policy_status job")
		}
		if _, wrote, err = st.QueueReviewPolicyStatus(ctx, task.ID, "head-1", core.PolicyStatusPending); err != nil || wrote {
			t.Fatalf("replayed queue wrote=%t err=%v", wrote, err)
		}
		if n := countEvents(t, task.ID, core.ReviewPolicyStatusQueuedEvent); n != 1 {
			t.Fatalf("queued events=%d, want 1", n)
		}
		row.State, row.Attempts = core.ReviewPolicyStatusRetrying, 1
		retrying, err := st.UpdateReviewPolicyStatus(ctx, row)
		if err != nil || retrying.Revision != 2 || retrying.State != core.ReviewPolicyStatusRetrying {
			t.Fatalf("retrying=%+v err=%v", retrying, err)
		}
		// The revision guard refuses an update prepared from an older read.
		if _, err = st.UpdateReviewPolicyStatus(ctx, row); !errors.Is(err, store.ErrReviewPolicyStatusStale) {
			t.Fatalf("stale update err=%v", err)
		}
		retrying.State, retrying.Published = core.ReviewPolicyStatusPublished, core.PolicyStatusPending
		published, err := st.UpdateReviewPolicyStatus(ctx, retrying)
		if err != nil || published.State != core.ReviewPolicyStatusPublished || published.Published != core.PolicyStatusPending {
			t.Fatalf("published=%+v err=%v", published, err)
		}
		if _, wrote, err = st.QueueReviewPolicyStatus(ctx, task.ID, "head-1", core.PolicyStatusPending); err != nil || wrote {
			t.Fatalf("queue of the published state wrote=%t err=%v", wrote, err)
		}
		open, err := st.ListOpenReviewPolicyStatuses(ctx)
		requireOK(t, err)
		for _, candidate := range open {
			if candidate.TaskID == task.ID {
				t.Fatalf("a published row is listed open: %+v", candidate)
			}
		}
		// A changed state reopens the published row.
		reopened, wrote, err := st.QueueReviewPolicyStatus(ctx, task.ID, "head-1", core.PolicyStatusSuccess)
		if err != nil || !wrote || reopened.State != core.ReviewPolicyStatusQueued || reopened.Desired != core.PolicyStatusSuccess || reopened.Published != core.PolicyStatusPending || reopened.Revision != published.Revision+1 {
			t.Fatalf("reopened=%+v wrote=%t err=%v", reopened, wrote, err)
		}
		open, err = st.ListOpenReviewPolicyStatuses(ctx)
		requireOK(t, err)
		found := false
		for _, candidate := range open {
			found = found || (candidate.TaskID == task.ID && candidate.HeadSHA == "head-1")
		}
		if !found {
			t.Fatalf("the reopened row is not listed open: %+v", open)
		}
		// A published row names the state GitHub accepted, and a desired
		// state is pending or success; a refused update changes nothing.
		bad := reopened
		bad.State, bad.Published = core.ReviewPolicyStatusPublished, ""
		if _, err = st.UpdateReviewPolicyStatus(ctx, bad); err == nil {
			t.Fatal("a published row without a published state was accepted")
		}
		bad = reopened
		bad.State, bad.Desired = core.ReviewPolicyStatusRetrying, "failure"
		if _, err = st.UpdateReviewPolicyStatus(ctx, bad); err == nil {
			t.Fatal("a desired state other than pending or success was accepted")
		}
		if got, _, _ := st.GetReviewPolicyStatus(ctx, task.ID, "head-1"); got.Revision != reopened.Revision {
			t.Fatalf("a refused update changed the row: %+v", got)
		}
		if _, wrote, err = st.QueueReviewPolicyStatus(ctx, task.ID, "head-2", core.PolicyStatusPending); err != nil || !wrote {
			t.Fatalf("second head wrote=%t err=%v", wrote, err)
		}
		rows, err := st.ListReviewPolicyStatuses(ctx, task.ID)
		requireOK(t, err)
		if len(rows) != 2 || rows[0].HeadSHA != "head-1" || rows[1].HeadSHA != "head-2" {
			t.Fatalf("rows=%+v", rows)
		}
		got, ok, err := st.GetReviewPolicyStatus(ctx, task.ID, "head-1")
		if err != nil || !ok || got.Revision != reopened.Revision || got.Desired != core.PolicyStatusSuccess {
			t.Fatalf("get=%+v ok=%t err=%v", got, ok, err)
		}
		if _, ok, err = st.GetReviewPolicyStatus(ctx, task.ID, "head-unknown"); err != nil || ok {
			t.Fatalf("unknown head ok=%t err=%v", ok, err)
		}
		if n := countEvents(t, task.ID, core.ReviewPolicyStatusPublishedEvent); n != 1 {
			t.Fatalf("published events=%d, want 1", n)
		}
	})

	// The workspace's GitHub App writes every policy status, so each row and
	// event of the lifecycle names the workspace (req-delivery-and-forge
	// AC-3.4; component-git-delivery).
	t.Run("RecordsWorkspaceAuthor", func(t *testing.T) {
		task := fileTask(t, riskpolicy.ModeEnforce, false)
		const head = "head-author"
		row, wrote, err := st.QueueReviewPolicyStatus(ctx, task.ID, head, core.PolicyStatusPending)
		if err != nil || !wrote {
			t.Fatalf("queue wrote=%t err=%v", wrote, err)
		}
		requirePolicyStatusAuthor(t, x, row, true)
		requirePolicyStatusNoOp(t, x, row)

		// An update without a class gets one.
		row.State, row.Attempts, row.ForgeAuthorClass = core.ReviewPolicyStatusRetrying, 1, ""
		row, err = st.UpdateReviewPolicyStatus(ctx, row)
		requireOK(t, err)
		requirePolicyStatusAuthor(t, x, row, true)
		requirePolicyStatusNoOp(t, x, row)

		row.State, row.Published = core.ReviewPolicyStatusPublished, core.PolicyStatusPending
		row, err = st.UpdateReviewPolicyStatus(ctx, row)
		requireOK(t, err)
		requirePolicyStatusAuthor(t, x, row, false)
		requirePolicyStatusNoOp(t, x, row)

		// Only the author class makes these updates wrong. Each is refused,
		// not replaced, and changes neither the row nor the events.
		before, _, err := st.GetReviewPolicyStatus(ctx, task.ID, head)
		requireOK(t, err)
		eventsBefore, err := st.ListEvents(ctx, task.ID)
		requireOK(t, err)
		for _, class := range []core.ForgeAuthorClass{core.ForgeAuthorExecutingUser, "host"} {
			wrong := row
			wrong.State, wrong.ForgeAuthorClass = core.ReviewPolicyStatusRetrying, class
			if _, err := st.UpdateReviewPolicyStatus(ctx, wrong); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("author class %q", class)) {
				t.Fatalf("update by %s err=%v, want its author class refused", class, err)
			}
			after, _, err := st.GetReviewPolicyStatus(ctx, task.ID, head)
			requireOK(t, err)
			eventsAfter, err := st.ListEvents(ctx, task.ID)
			requireOK(t, err)
			if !reflect.DeepEqual(after, before) || len(eventsAfter) != len(eventsBefore) {
				t.Fatalf("a refused update by %s left row=%+v, want %+v, and %d events, want %d", class, after, before, len(eventsAfter), len(eventsBefore))
			}
		}

		row.State, row.LastError = core.ReviewPolicyStatusFailed, "forge unavailable"
		row, err = st.UpdateReviewPolicyStatus(ctx, row)
		requireOK(t, err)
		requirePolicyStatusAuthor(t, x, row, true)

		row, wrote, err = st.QueueReviewPolicyStatus(ctx, task.ID, head, core.PolicyStatusPending)
		if err != nil || !wrote {
			t.Fatalf("queue of a failed row wrote=%t err=%v", wrote, err)
		}
		requirePolicyStatusAuthor(t, x, row, true)
		requirePolicyStatusNoOp(t, x, row)

		requirePolicyStatusEvents(t, x, task.ID, head, map[int]string{
			1: core.ReviewPolicyStatusQueuedEvent, 2: core.ReviewPolicyStatusRetryEvent, 3: core.ReviewPolicyStatusPublishedEvent,
			4: core.ReviewPolicyStatusFailedEvent, 5: core.ReviewPolicyStatusQueuedEvent})
	})

	t.Run("RefusesOffRecordAndBadInput", func(t *testing.T) {
		for _, mode := range []riskpolicy.Mode{riskpolicy.ModeOff, riskpolicy.ModeRecord} {
			task := fileTask(t, mode, false)
			if _, wrote, err := st.QueueReviewPolicyStatus(ctx, task.ID, "head-1", core.PolicyStatusPending); !errors.Is(err, store.ErrRefusal) || wrote {
				t.Fatalf("%s task queue wrote=%t err=%v", mode, wrote, err)
			}
			rows, err := st.ListReviewPolicyStatuses(ctx, task.ID)
			if err != nil || len(rows) != 0 || countEvents(t, task.ID, core.ReviewPolicyStatusQueuedEvent) != 0 {
				t.Fatalf("%s task rows=%+v err=%v", mode, rows, err)
			}
		}
		task := fileTask(t, riskpolicy.ModeEnforce, false)
		for _, bad := range []struct{ head, desired string }{{"", core.PolicyStatusPending}, {"  ", core.PolicyStatusSuccess}, {"head-1", "failure"}, {"head-1", ""}} {
			if _, wrote, err := st.QueueReviewPolicyStatus(ctx, task.ID, bad.head, bad.desired); !errors.Is(err, store.ErrRefusal) || wrote {
				t.Fatalf("queue %+v wrote=%t err=%v", bad, wrote, err)
			}
		}
		if _, _, err := st.QueueReviewPolicyStatus(ctx, "no-such-task", "head-1", core.PolicyStatusPending); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("unknown task err=%v", err)
		}
		if _, err := st.UpdateReviewPolicyStatus(ctx, core.ReviewPolicyStatus{TaskID: task.ID, HeadSHA: "head-missing", Desired: core.PolicyStatusPending, State: core.ReviewPolicyStatusRetrying, Revision: 1}); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("update of a missing row err=%v", err)
		}
		if rows, err := st.ListReviewPolicyStatuses(ctx, task.ID); err != nil || len(rows) != 0 {
			t.Fatalf("refused input wrote rows=%+v err=%v", rows, err)
		}
	})

	// Concurrent queues for one head serialize under the task lock: in each
	// round every writer asks for the same changed state, exactly one writes,
	// and the revisions and events count one write per round.
	t.Run("ConcurrentQueuesSerialize", func(t *testing.T) {
		task := fileTask(t, riskpolicy.ModeEnforce, false)
		const rounds, writers = 12, 8
		for round := 1; round <= rounds; round++ {
			desired := core.PolicyStatusPending
			if round%2 == 0 {
				desired = core.PolicyStatusSuccess
			}
			var wg sync.WaitGroup
			var mu sync.Mutex
			wrote, failures := 0, []error{}
			for i := 0; i < writers; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					_, ok, err := st.QueueReviewPolicyStatus(ctx, task.ID, "head-c", desired)
					mu.Lock()
					defer mu.Unlock()
					if err != nil {
						failures = append(failures, err)
					}
					if ok {
						wrote++
					}
				}()
			}
			wg.Wait()
			if len(failures) > 0 || wrote != 1 {
				t.Fatalf("round %d wrote=%d failures=%v", round, wrote, failures)
			}
		}
		row, ok, err := st.GetReviewPolicyStatus(ctx, task.ID, "head-c")
		if err != nil || !ok || row.Revision != rounds || row.Desired != core.PolicyStatusSuccess {
			t.Fatalf("row=%+v ok=%t err=%v, want revision %d", row, ok, err, rounds)
		}
		if n := countEvents(t, task.ID, core.ReviewPolicyStatusQueuedEvent); n != rounds {
			t.Fatalf("queued events=%d, want %d", n, rounds)
		}
		if rows, err := st.ListReviewPolicyStatuses(ctx, task.ID); err != nil || len(rows) != 1 {
			t.Fatalf("rows=%+v err=%v", rows, err)
		}
	})

	// A raise can leave a head short of the success it published, so the
	// raise's own transaction reopens every published or failed row with a
	// job; a queued row keeps its job (component-git-delivery invariant 37).
	t.Run("RaiseReopensPublishedRows", func(t *testing.T) {
		task := fileTask(t, riskpolicy.ModeEnforce, false)
		published, _, err := st.QueueReviewPolicyStatus(ctx, task.ID, "head-p", core.PolicyStatusSuccess)
		requireOK(t, err)
		published.State, published.Published = core.ReviewPolicyStatusPublished, core.PolicyStatusSuccess
		published, err = st.UpdateReviewPolicyStatus(ctx, published)
		requireOK(t, err)
		queued, _, err := st.QueueReviewPolicyStatus(ctx, task.ID, "head-q", core.PolicyStatusPending)
		requireOK(t, err)
		before := countEvents(t, task.ID, core.ReviewPolicyStatusQueuedEvent)
		if _, err := st.RaiseTaskRiskTier(ctx, core.RiskRating{TaskID: task.ID, Tier: riskpolicy.TierHigh, Reason: "touches billing", ActorID: "user:operator"}, store.RiskSeatSettings{}); err != nil {
			t.Fatal(err)
		}
		reopened, ok, err := st.GetReviewPolicyStatus(ctx, task.ID, "head-p")
		if err != nil || !ok || reopened.State != core.ReviewPolicyStatusQueued || reopened.Revision != published.Revision+1 || reopened.Published != core.PolicyStatusSuccess {
			t.Fatalf("reopened=%+v ok=%t err=%v", reopened, ok, err)
		}
		requirePolicyStatusAuthor(t, x, reopened, true)
		requirePolicyStatusEvents(t, x, task.ID, "head-p", map[int]string{
			1: core.ReviewPolicyStatusQueuedEvent, 2: core.ReviewPolicyStatusPublishedEvent, 3: core.ReviewPolicyStatusQueuedEvent})
		if !activeJob(t, task.ID, "head-p") {
			t.Fatal("the raise enqueued no job for the reopened head")
		}
		if kept, _, _ := st.GetReviewPolicyStatus(ctx, task.ID, "head-q"); kept.Revision != queued.Revision {
			t.Fatalf("the raise rewrote a queued row: %+v", kept)
		}
		if n := countEvents(t, task.ID, core.ReviewPolicyStatusQueuedEvent); n != before+1 {
			t.Fatalf("queued events=%d, want %d", n, before+1)
		}
		// A refused raise reopens nothing.
		if _, err := st.RaiseTaskRiskTier(ctx, core.RiskRating{TaskID: task.ID, Tier: riskpolicy.TierMedium, Reason: "lower", ActorID: "user:operator"}, store.RiskSeatSettings{}); err == nil {
			t.Fatal("a lower raise was accepted")
		}
		if n := countEvents(t, task.ID, core.ReviewPolicyStatusQueuedEvent); n != before+1 {
			t.Fatalf("a refused raise appended queued events: %d", n)
		}
	})

	bypass := core.MergeBypass{ForgeActor: "octo-merger", HeadSHA: "policy-head", MergeCommitSHA: "landed", RequiredHumanApprovals: 1, MissingHumanApprovals: 1, RequiredAgentReviews: 1, RecordedAgentReviews: 1}

	t.Run("BypassCommitsWithTheCompletion", func(t *testing.T) {
		task := fileTask(t, riskpolicy.ModeEnforce, true)
		record := bypass
		out, err := taskops.New(st).Perform(ctx, task.ID, taskops.Command{Kind: core.TaskMergeRecover, ProjectStages: true, Bypass: &record})
		if err != nil || out.Task.State != core.TaskMerged {
			t.Fatalf("bypass completion task=%+v err=%v", out.Task, err)
		}
		if n := countEvents(t, task.ID, core.MergeBypassRecordedEvent); n != 1 {
			t.Fatalf("bypass events=%d, want 1", n)
		}
		approvals, err := st.ListTaskApprovals(ctx, task.ID)
		if err != nil || len(approvals) != 0 {
			t.Fatalf("a bypass credited approvals=%+v err=%v", approvals, err)
		}
		// A replayed completion is refused by the merged task and appends no
		// second bypass.
		if _, err = taskops.New(st).Perform(ctx, task.ID, taskops.Command{Kind: core.TaskMergeRecover, ProjectStages: true, Bypass: &record}); err == nil {
			t.Fatal("a second completion of a merged task was accepted")
		}
		if n := countEvents(t, task.ID, core.MergeBypassRecordedEvent); n != 1 {
			t.Fatalf("bypass events after replay=%d, want 1", n)
		}
	})

	t.Run("RefusedBypassRollsBackTheCompletion", func(t *testing.T) {
		final := func(taskID string) *core.TaskApproval {
			return &core.TaskApproval{TaskID: taskID, Kind: core.TaskApprovalPerson, HeadSHA: "policy-head", ReviewRound: 1, UserID: "usr-final", Source: "merge"}
		}
		empty := bypass
		empty.MissingHumanApprovals, empty.MissingAgentReviews = 0, 0
		noActor := bypass
		noActor.ForgeActor = " "
		for name, tc := range map[string]struct {
			mode    riskpolicy.Mode
			command core.TaskCommand
			bypass  core.MergeBypass
			final   bool
		}{
			"RecordTask":       {riskpolicy.ModeRecord, core.TaskMergeRecover, bypass, false},
			"OffTask":          {riskpolicy.ModeOff, core.TaskMergeRecover, bypass, false},
			"WithApproval":     {riskpolicy.ModeEnforce, core.TaskMergeRecover, bypass, true},
			"NothingMissing":   {riskpolicy.ModeEnforce, core.TaskMergeRecover, empty, false},
			"NoForgeActor":     {riskpolicy.ModeEnforce, core.TaskMergeRecover, noActor, false},
			"NotACompletion":   {riskpolicy.ModeEnforce, core.TaskInterventionApproveReview, bypass, false},
			"InterventionPath": {riskpolicy.ModeEnforce, core.TaskInterventionMerge, bypass, false},
		} {
			t.Run(name, func(t *testing.T) {
				task := fileTask(t, tc.mode, true)
				record := tc.bypass
				command := taskops.Command{Kind: tc.command, ProjectStages: true, Bypass: &record}
				if tc.final {
					command.FinalApproval = final(task.ID)
				}
				if _, err := taskops.New(st).Perform(ctx, task.ID, command); err == nil {
					t.Fatalf("command %s with bypass %+v was accepted", tc.command, tc.bypass)
				}
				current, err := st.GetTask(ctx, task.ID)
				requireOK(t, err)
				if current.State != core.TaskAwaiting || countEvents(t, task.ID, core.MergeBypassRecordedEvent) != 0 {
					t.Fatalf("a refused bypass left task=%s bypasses=%d", current.State, countEvents(t, task.ID, core.MergeBypassRecordedEvent))
				}
				if approvals, err := st.ListTaskApprovals(ctx, task.ID); err != nil || len(approvals) != 0 {
					t.Fatalf("a refused bypass recorded approvals=%+v err=%v", approvals, err)
				}
			})
		}
	})

	t.Run("ConcurrentGateMergeRecordsOneTransition", func(t *testing.T) {
		task := fileTask(t, riskpolicy.ModeEnforce, false)
		const writers = 8
		var ready, done sync.WaitGroup
		ready.Add(writers)
		done.Add(writers)
		start := make(chan struct{})
		var actors [writers]store.Actor
		var results [writers]error
		for i := range writers {
			actors[i] = store.SystemActor(fmt.Sprintf("gate-writer-%d", i))
			go func() {
				defer done.Done()
				writer := store.WithActor(ctx, actors[i])
				ready.Done()
				<-start
				_, results[i] = taskops.New(st).Perform(writer, task.ID, taskops.Command{Kind: core.TaskGateMerge, RecoveryStage: core.StageImplement, ProjectStages: true})
			}()
		}
		ready.Wait()
		close(start)
		done.Wait()
		winner := -1
		for i, err := range results {
			if err == nil {
				if winner != -1 {
					t.Fatalf("gate.merge succeeded for writers %d and %d", winner, i)
				}
				winner = i
				continue
			}
			var refusal *core.ErrInvalidTransition
			if !errors.As(err, &refusal) || refusal.Space != core.TaskLifecycle || refusal.From != string(core.TaskAwaiting) || refusal.Command != string(core.TaskGateMerge) {
				t.Fatalf("writer %d: want gate.merge refusal from awaiting_human, got %v", i, err)
			}
		}
		if winner < 0 {
			t.Fatal("no gate.merge succeeded")
		}
		current, err := st.GetTask(ctx, task.ID)
		requireOK(t, err)
		if current.State != core.TaskAwaiting || current.GateKind != core.GateKindMergeApproval {
			t.Fatalf("gate=%s/%s", current.State, current.GateKind)
		}
		events, err := st.ListEvents(ctx, task.ID)
		requireOK(t, err)
		transitions := 0
		for _, event := range events {
			if event.Kind != "task.state_changed" {
				continue
			}
			transitions++
			var edge struct {
				From, To core.TaskState
				Command  core.TaskCommand
			}
			requireOK(t, json.Unmarshal(event.Payload, &edge))
			if edge.From != core.TaskRunning || edge.To != core.TaskAwaiting || edge.Command != core.TaskGateMerge || event.ActorID != actors[winner].ID || event.ActorRole != actors[winner].Role {
				t.Fatalf("edge=%+v actor=%s/%s, winner=%v", edge, event.ActorID, event.ActorRole, actors[winner])
			}
		}
		if transitions != 1 {
			t.Fatalf("gate.merge transitions=%d, want one", transitions)
		}
	})

	// Concurrent observed-merge completions record one bypass per task and
	// head: one completion wins and every other is refused.
	t.Run("ConcurrentCompletionsRecordOneBypass", func(t *testing.T) {
		task := fileTask(t, riskpolicy.ModeEnforce, true)
		const writers = 8
		var wg sync.WaitGroup
		var mu sync.Mutex
		succeeded := 0
		for i := 0; i < writers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				record := bypass
				record.ForgeActor = fmt.Sprintf("observer-%d", i)
				if _, err := taskops.New(st).Perform(ctx, task.ID, taskops.Command{Kind: core.TaskMergeRecover, ProjectStages: true, Bypass: &record}); err == nil {
					mu.Lock()
					succeeded++
					mu.Unlock()
				}
			}(i)
		}
		wg.Wait()
		current, err := st.GetTask(ctx, task.ID)
		requireOK(t, err)
		if succeeded != 1 || current.State != core.TaskMerged || countEvents(t, task.ID, core.MergeBypassRecordedEvent) != 1 {
			t.Fatalf("succeeded=%d state=%s bypasses=%d", succeeded, current.State, countEvents(t, task.ID, core.MergeBypassRecordedEvent))
		}
	})
}

// requirePolicyStatusAuthor checks that row, which a store call returned, and
// the same head read through the get, the task list, and the open list all
// name the workspace. The open list holds the head only when open is true.
func requirePolicyStatusAuthor(t *testing.T, x Fixture, row core.ReviewPolicyStatus, open bool) {
	t.Helper()
	check := func(read string, got core.ReviewPolicyStatus) {
		t.Helper()
		if got.ForgeAuthorClass != core.ForgeAuthorWorkspace || got.Revision != row.Revision {
			t.Fatalf("%s of head %s has author class %q at revision %d, want workspace at %d", read, row.HeadSHA, got.ForgeAuthorClass, got.Revision, row.Revision)
		}
	}
	check("returned row", row)
	got, ok, err := x.Backend.GetReviewPolicyStatus(x.Context, row.TaskID, row.HeadSHA)
	if err != nil || !ok {
		t.Fatalf("get of head %s ok=%t err=%v", row.HeadSHA, ok, err)
	}
	check("get", got)
	listed, err := x.Backend.ListReviewPolicyStatuses(x.Context, row.TaskID)
	requireOK(t, err)
	openRows, err := x.Backend.ListOpenReviewPolicyStatuses(x.Context)
	requireOK(t, err)
	for _, read := range []struct {
		name string
		rows []core.ReviewPolicyStatus
		want int
	}{{"list", listed, 1}, {"open list", openRows, map[bool]int{true: 1}[open]}} {
		n := 0
		for _, candidate := range read.rows {
			if candidate.TaskID == row.TaskID && candidate.HeadSHA == row.HeadSHA {
				n++
				check(read.name, candidate)
			}
		}
		if n != read.want {
			t.Fatalf("%s holds head %s %d times, want %d", read.name, row.HeadSHA, n, read.want)
		}
	}
}

// requirePolicyStatusNoOp queues the state row already holds and checks that
// the queue writes nothing and still returns the author.
func requirePolicyStatusNoOp(t *testing.T, x Fixture, row core.ReviewPolicyStatus) {
	t.Helper()
	got, wrote, err := x.Backend.QueueReviewPolicyStatus(x.Context, row.TaskID, row.HeadSHA, row.Desired)
	if err != nil || wrote || got.Revision != row.Revision || got.ForgeAuthorClass != core.ForgeAuthorWorkspace {
		t.Fatalf("no-op queue of head %s returned %+v wrote=%t err=%v, want revision %d by workspace", row.HeadSHA, got, wrote, err, row.Revision)
	}
}

// requirePolicyStatusEvents checks head's policy status events against want,
// the event kind of each revision. It reads the raw payloads, so a store that
// fills the author only when it reads a row cannot hide an event without one.
func requirePolicyStatusEvents(t *testing.T, x Fixture, taskID, head string, want map[int]string) {
	t.Helper()
	events, err := x.Backend.ListEvents(x.Context, taskID)
	requireOK(t, err)
	got := map[int]string{}
	for _, event := range events {
		if !strings.HasPrefix(event.Kind, "review_policy_status.publication_") {
			continue
		}
		var payload map[string]any
		requireOK(t, json.Unmarshal(event.Payload, &payload))
		if payload["head_sha"] != head {
			continue
		}
		requirePolicyStatusPayloadAuthor(t, event.Kind+" event", event.Payload)
		revision, _ := payload["revision"].(float64)
		if earlier, ok := got[int(revision)]; ok {
			t.Fatalf("head %s revision %v has two events, %s and %s", head, revision, earlier, event.Kind)
		}
		got[int(revision)] = event.Kind
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("policy status events of head %s by revision=%v, want %v", head, got, want)
	}
}

// requirePolicyStatusPayloadAuthor checks the raw JSON of a row or event: it
// names the workspace as the author and records no user ID.
func requirePolicyStatusPayloadAuthor(t *testing.T, what string, raw []byte) {
	t.Helper()
	var payload map[string]any
	requireOK(t, json.Unmarshal(raw, &payload))
	if payload["forge_author_class"] != "workspace" {
		t.Fatalf("%s has forge_author_class %v, want workspace: %s", what, payload["forge_author_class"], raw)
	}
	if id, ok := payload["forge_author_user_id"]; ok {
		t.Fatalf("%s records a user ID %v", what, id)
	}
}

// LegacyReviewPolicyStatusRows reaches a SQL backend's stored policy status
// rows directly, which no store method does.
type LegacyReviewPolicyStatusRows struct {
	// Seed inserts row with payload as its stored JSON, as an earlier version
	// would have left it.
	Seed func(t *testing.T, row core.ReviewPolicyStatus, payload []byte)
	// Stored returns the head's stored JSON.
	Stored func(t *testing.T, taskID, head string) []byte
}

// CheckLegacyReviewPolicyStatusRows proves on a SQL backend that a fresh row
// stores its author class; that a row stored before the class existed reads as
// written by the workspace; that a read or no-op queue rewrites nothing; that
// the row's next write stores the class in the row and its event; and that a
// row stored with another class is refused by every read and write
// (req-delivery-and-forge AC-3.4; component-git-delivery).
func CheckLegacyReviewPolicyStatusRows(t *testing.T, x Fixture, rows LegacyReviewPolicyStatusRows) {
	st, ctx := x.Backend, x.Context
	fileTask := func(t *testing.T) string {
		t.Helper()
		id := core.NewTaskID()
		requireOK(t, st.CreateTask(ctx, core.Task{ID: id, Workspace: x.Workspace, Repo: "conveyor", Title: id, BaseBranch: "main", Branch: "conveyor/task-" + id,
			State: core.TaskRunning, NextStage: core.StageReview, PolicyVersion: 1, CreatedAt: time.Now().UTC().Truncate(time.Microsecond),
			SetupContract: config.PolicyContract{MaxBounces: 3, Risk: &riskpolicy.Policy{Mode: riskpolicy.ModeEnforce, Tiers: riskpolicy.DefaultTable()}, Review: config.ReviewPanel{Seats: []config.ReviewSeat{{}}}}}))
		return id
	}
	seed := func(t *testing.T, taskID, head string, state core.ReviewPolicyStatusState, class core.ForgeAuthorClass) core.ReviewPolicyStatus {
		t.Helper()
		at := time.Now().UTC().Truncate(time.Microsecond)
		row := core.ReviewPolicyStatus{TaskID: taskID, HeadSHA: head, Desired: core.PolicyStatusPending, State: state, ForgeAuthorClass: class, Revision: 1, CreatedAt: at, UpdatedAt: at}
		if state == core.ReviewPolicyStatusPublished {
			row.Published = core.PolicyStatusPending
		}
		var payload map[string]any
		requireOK(t, json.Unmarshal(core.JSONPayload(row), &payload))
		if class == "" {
			delete(payload, "forge_author_class")
		}
		rows.Seed(t, row, core.JSONPayload(payload))
		return row
	}
	requireUnwritten := func(t *testing.T, taskID, head string) {
		t.Helper()
		if raw := string(rows.Stored(t, taskID, head)); strings.Contains(raw, "forge_author") {
			t.Fatalf("the legacy row of head %s was rewritten: %s", head, raw)
		}
		requirePolicyStatusEvents(t, x, taskID, head, map[int]string{})
	}
	requireWritten := func(t *testing.T, row core.ReviewPolicyStatus, kind string) {
		t.Helper()
		if row.Revision != 2 {
			t.Fatalf("the write of a legacy row returned %+v, want revision 2", row)
		}
		requirePolicyStatusPayloadAuthor(t, "stored row of head "+row.HeadSHA, rows.Stored(t, row.TaskID, row.HeadSHA))
		requirePolicyStatusAuthor(t, x, row, true)
		requirePolicyStatusEvents(t, x, row.TaskID, row.HeadSHA, map[int]string{2: kind})
	}

	// A read fills a missing class, so only the stored JSON shows whether a
	// write recorded it.
	t.Run("StoresFreshRow", func(t *testing.T) {
		row, wrote, err := st.QueueReviewPolicyStatus(ctx, fileTask(t), "head-fresh", core.PolicyStatusPending)
		if err != nil || !wrote {
			t.Fatalf("queue wrote=%t err=%v", wrote, err)
		}
		requirePolicyStatusPayloadAuthor(t, "stored row of a fresh head", rows.Stored(t, row.TaskID, row.HeadSHA))
	})

	t.Run("ReadsThenUpdates", func(t *testing.T) {
		row := seed(t, fileTask(t), "head-legacy", core.ReviewPolicyStatusQueued, "")
		requireUnwritten(t, row.TaskID, row.HeadSHA)
		filled := row
		filled.ForgeAuthorClass = core.ForgeAuthorWorkspace
		requirePolicyStatusAuthor(t, x, filled, true)
		requirePolicyStatusNoOp(t, x, row)
		requireUnwritten(t, row.TaskID, row.HeadSHA)
		row.State, row.Attempts = core.ReviewPolicyStatusRetrying, 1
		updated, err := st.UpdateReviewPolicyStatus(ctx, row)
		requireOK(t, err)
		requireWritten(t, updated, core.ReviewPolicyStatusRetryEvent)
	})

	t.Run("Requeues", func(t *testing.T) {
		taskID := fileTask(t)
		seed(t, taskID, "head-failed", core.ReviewPolicyStatusFailed, "")
		seed(t, taskID, "head-published", core.ReviewPolicyStatusPublished, "")
		for head, desired := range map[string]string{"head-failed": core.PolicyStatusPending, "head-published": core.PolicyStatusSuccess} {
			row, wrote, err := st.QueueReviewPolicyStatus(ctx, taskID, head, desired)
			if err != nil || !wrote {
				t.Fatalf("queue of %s wrote=%t err=%v", head, wrote, err)
			}
			requireWritten(t, row, core.ReviewPolicyStatusQueuedEvent)
		}
	})

	t.Run("TierRaiseReopens", func(t *testing.T) {
		taskID := fileTask(t)
		seed(t, taskID, "head-failed", core.ReviewPolicyStatusFailed, "")
		seed(t, taskID, "head-published", core.ReviewPolicyStatusPublished, "")
		seed(t, taskID, "head-queued", core.ReviewPolicyStatusQueued, "")
		if _, err := st.RaiseTaskRiskTier(ctx, core.RiskRating{TaskID: taskID, Tier: riskpolicy.TierHigh, Reason: "touches billing", ActorID: "user:operator"}, store.RiskSeatSettings{}); err != nil {
			t.Fatal(err)
		}
		for _, head := range []string{"head-failed", "head-published"} {
			row, _, err := st.GetReviewPolicyStatus(ctx, taskID, head)
			requireOK(t, err)
			requireWritten(t, row, core.ReviewPolicyStatusQueuedEvent)
		}
		requireUnwritten(t, taskID, "head-queued")
	})

	// This case runs last: a wrong row fails every later open list.
	t.Run("RefusesAnotherStoredClass", func(t *testing.T) {
		row := seed(t, fileTask(t), "head-wrong", core.ReviewPolicyStatusFailed, core.ForgeAuthorExecutingUser)
		before := string(rows.Stored(t, row.TaskID, row.HeadSHA))
		eventsBefore, err := st.ListEvents(ctx, row.TaskID)
		requireOK(t, err)
		update := row
		update.State, update.ForgeAuthorClass = core.ReviewPolicyStatusRetrying, core.ForgeAuthorWorkspace
		for name, call := range map[string]func() error{
			"get":       func() error { _, _, err := st.GetReviewPolicyStatus(ctx, row.TaskID, row.HeadSHA); return err },
			"list":      func() error { _, err := st.ListReviewPolicyStatuses(ctx, row.TaskID); return err },
			"open list": func() error { _, err := st.ListOpenReviewPolicyStatuses(ctx); return err },
			"queue": func() error {
				_, _, err := st.QueueReviewPolicyStatus(ctx, row.TaskID, row.HeadSHA, core.PolicyStatusPending)
				return err
			},
			"update": func() error { _, err := st.UpdateReviewPolicyStatus(ctx, update); return err },
			"raise": func() error {
				_, err := st.RaiseTaskRiskTier(ctx, core.RiskRating{TaskID: row.TaskID, Tier: riskpolicy.TierHigh, Reason: "touches billing", ActorID: "user:operator"}, store.RiskSeatSettings{})
				return err
			},
		} {
			if err := call(); err == nil || !strings.Contains(err.Error(), `author class "executing_user"`) {
				t.Errorf("%s of a row by executing_user err=%v, want its author class refused", name, err)
			}
		}
		eventsAfter, err := st.ListEvents(ctx, row.TaskID)
		requireOK(t, err)
		ratings, err := st.ListTaskRiskRatings(ctx, row.TaskID)
		requireOK(t, err)
		if after := string(rows.Stored(t, row.TaskID, row.HeadSHA)); after != before || len(eventsAfter) != len(eventsBefore) || len(ratings) != 0 {
			t.Fatalf("the refused calls left row %s, want %s, %d events, want %d, and ratings %+v", after, before, len(eventsAfter), len(eventsBefore), ratings)
		}
	})
}
