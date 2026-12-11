package storetest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/notifications"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// runMutationOutcomes asserts each backend's per-call mutation outcome
// (store.MutationOutcome; component-operator-notifications invariant 17). A
// call that commits a change notes it. A call that writes nothing notes
// nothing: attaching the branch a task already uses, an empty context
// change, a repeated proposal decision, an approval of an approved bundle,
// and a request-id replay of a dependency change. Neither does a refusal.
// A fresh dependency request on an edge that already exists commits its
// audit record and notes it. Of two concurrent bundle approvals, exactly
// one notes the approval. The response payloads stay as they were.
func runMutationOutcomes(t *testing.T, factory Factory) {
	type call func(ctx context.Context) error
	expect := func(t *testing.T, ctx context.Context, label string, want bool, run call) {
		t.Helper()
		callCtx, outcome := store.WithMutationOutcome(ctx)
		// A refusal case returns nil when it receives the refusal it expects.
		if err := run(callCtx); err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		if outcome.Committed() != want {
			t.Fatalf("%s: committed=%v, want %v", label, outcome.Committed(), want)
		}
	}

	t.Run("AttachTaskBranch", func(t *testing.T) {
		x := factory.fresh(t, nil)
		st, ctx := x.Backend, x.Context
		taskID := createTask(t, st, ctx, x.Workspace, core.TaskRunning, core.StageImplement)
		branch := "feature/outcome-" + taskID
		var first, again core.Task
		expect(t, ctx, "new branch", true, func(ctx context.Context) (err error) {
			first, err = st.AttachTaskBranch(ctx, taskID, branch)
			return err
		})
		expect(t, ctx, "same branch", false, func(ctx context.Context) (err error) {
			again, err = st.AttachTaskBranch(ctx, taskID, branch)
			return err
		})
		if first.Branch != branch || again.Branch != branch {
			t.Fatalf("branches: first=%q again=%q", first.Branch, again.Branch)
		}
		expect(t, ctx, "illegal branch", false, func(ctx context.Context) error {
			if _, err := st.AttachTaskBranch(ctx, taskID, "bad..branch"); !errors.Is(err, store.ErrInvalidBranch) {
				return fmt.Errorf("illegal branch err=%v", err)
			}
			return nil
		})
	})

	t.Run("UpdateTaskContext", func(t *testing.T) {
		x := factory.fresh(t, nil)
		st, ctx := x.Backend, x.Context
		taskID := createTask(t, st, ctx, x.Workspace, core.TaskRunning, core.StageImplement)
		requirementID := outcomeRequirement(t, st, ctx)
		expect(t, ctx, "attach", true, func(ctx context.Context) error {
			got, err := st.UpdateTaskContext(ctx, taskID, store.TaskContextChange{Add: store.TaskContextInput{RequirementIDs: []string{requirementID}}})
			if err == nil && len(got.Requirements) != 1 {
				return fmt.Errorf("attached requirements=%d", len(got.Requirements))
			}
			return err
		})
		events, err := st.ListTaskContextEvents(ctx, taskID)
		requireOK(t, err)
		expect(t, ctx, "empty change", false, func(ctx context.Context) error {
			got, err := st.UpdateTaskContext(ctx, taskID, store.TaskContextChange{})
			if err == nil && len(got.Requirements) != 1 {
				return fmt.Errorf("context after an empty change=%+v", got)
			}
			return err
		})
		after, err := st.ListTaskContextEvents(ctx, taskID)
		requireOK(t, err)
		if len(after) != len(events) {
			t.Fatalf("an empty change wrote %d events", len(after)-len(events))
		}
		expect(t, ctx, "refused removal", false, func(ctx context.Context) error {
			var reference *store.TaskContextReferenceError
			if _, err := st.UpdateTaskContext(ctx, taskID, store.TaskContextChange{Remove: store.TaskContextInput{DesignIDs: []string{"design-absent"}}}); !errors.As(err, &reference) {
				return fmt.Errorf("refused removal err=%v", err)
			}
			return nil
		})
	})

	t.Run("TaskContextProposals", func(t *testing.T) {
		x := factory.fresh(t, nil)
		st, ctx := x.Backend, x.Context
		for _, decide := range []struct {
			name string
			run  func(context.Context, string, core.TaskContextProposalTargetKind, string) (core.TaskContextProposal, error)
		}{{"confirm", st.ConfirmTaskContextProposal}, {"dismiss", st.DismissTaskContextProposal}} {
			taskID := createTask(t, st, ctx, x.Workspace, core.TaskRunning, core.StageImplement)
			requirementID := outcomeRequirement(t, st, ctx)
			if _, _, err := st.ProposeTaskContext(ctx, core.TaskContextProposalInput{TaskID: taskID, TargetKind: core.TaskContextProposalRequirement, TargetID: requirementID, Source: core.TaskContextProposalPlanning, Justification: "Use the document."}); err != nil {
				t.Fatal(err)
			}
			var first, repeated core.TaskContextProposal
			expect(t, ctx, decide.name+" first", true, func(ctx context.Context) (err error) {
				first, err = decide.run(ctx, taskID, core.TaskContextProposalRequirement, requirementID)
				return err
			})
			expect(t, ctx, decide.name+" repeated", false, func(ctx context.Context) (err error) {
				repeated, err = decide.run(ctx, taskID, core.TaskContextProposalRequirement, requirementID)
				return err
			})
			if repeated.State != first.State || repeated.DecisionEventID != first.DecisionEventID {
				t.Fatalf("%s: a repeated decision answered %+v, want %+v", decide.name, repeated, first)
			}
		}
	})

	t.Run("ApprovePlanningBundle", func(t *testing.T) {
		x := factory.fresh(t, nil)
		st, ctx := x.Backend, x.Context
		sequential := outcomeBundle(t, st, ctx, "sequential")
		var first, replay core.PlanningBundle
		expect(t, ctx, "approval", true, func(ctx context.Context) (err error) {
			first, err = st.ApprovePlanningBundle(ctx, sequential)
			return err
		})
		expect(t, ctx, "approval of an approved bundle", false, func(ctx context.Context) (err error) {
			replay, err = st.ApprovePlanningBundle(ctx, sequential)
			return err
		})
		if first.Status != core.PlanningBundleApproved || replay.Status != core.PlanningBundleApproved || replay.Tasks[0].CreatedTaskID != first.Tasks[0].CreatedTaskID {
			t.Fatalf("approval=%+v replay=%+v", first, replay)
		}
		concurrent := outcomeBundle(t, st, ctx, "concurrent")
		var wait sync.WaitGroup
		start := make(chan struct{})
		committed := make([]bool, 2)
		errs := make([]error, 2)
		for i := range committed {
			wait.Add(1)
			go func() {
				defer wait.Done()
				callCtx, outcome := store.WithMutationOutcome(ctx)
				<-start
				var bundle core.PlanningBundle
				bundle, errs[i] = st.ApprovePlanningBundle(callCtx, concurrent)
				if errs[i] == nil && bundle.Status != core.PlanningBundleApproved {
					errs[i] = fmt.Errorf("status=%s", bundle.Status)
				}
				committed[i] = outcome.Committed()
			}()
		}
		close(start)
		wait.Wait()
		if errs[0] != nil || errs[1] != nil || committed[0] == committed[1] {
			t.Fatalf("concurrent approvals: errors=%v committed=%v, want one committed approval", errs, committed)
		}
	})

	t.Run("TaskDependencies", func(t *testing.T) {
		x := factory.fresh(t, nil)
		st, ctx := x.Backend, x.Context
		dependent := createTask(t, st, ctx, x.Workspace, core.TaskQueued, core.StageImplement)
		blocker := createTask(t, st, ctx, x.Workspace, core.TaskRunning, core.StageImplement)
		add := func(requestID string) func(context.Context) error {
			return func(ctx context.Context) error {
				_, err := st.AddTaskDependency(ctx, store.DependencyAdditionRequest{TaskID: dependent, DependsOnTaskID: blocker, Reason: "Needs it.", RequestID: requestID})
				return err
			}
		}
		expect(t, ctx, "new edge", true, add("outcome-add-1"))
		expect(t, ctx, "request-id replay", false, add("outcome-add-1"))
		var existing store.DependencyAdditionResult
		expect(t, ctx, "fresh request on an existing edge", true, func(ctx context.Context) (err error) {
			existing, err = st.AddTaskDependency(ctx, store.DependencyAdditionRequest{TaskID: dependent, DependsOnTaskID: blocker, Reason: "Needs it.", RequestID: "outcome-add-2"})
			return err
		})
		if existing.Added {
			t.Fatal("a fresh request on an existing edge answered Added")
		}
		expect(t, ctx, "cycle", false, func(ctx context.Context) error {
			if _, err := st.AddTaskDependency(ctx, store.DependencyAdditionRequest{TaskID: blocker, DependsOnTaskID: dependent, Reason: "Cycle.", RequestID: "outcome-cycle"}); !errors.Is(err, store.ErrTaskDependencyCycle) {
				return fmt.Errorf("cycle err=%v", err)
			}
			return nil
		})
		remove := func(requestID string) func(context.Context) error {
			return func(ctx context.Context) error {
				_, err := st.RemoveTaskDependency(ctx, store.DependencyRemovalRequest{TaskID: dependent, DependsOnTaskID: blocker, Reason: "Not needed.", RequestID: requestID})
				return err
			}
		}
		expect(t, ctx, "removal", true, remove("outcome-remove-1"))
		expect(t, ctx, "removal replay", false, remove("outcome-remove-1"))
		expect(t, ctx, "removal of a missing edge", false, func(ctx context.Context) error {
			if err := remove("outcome-remove-2")(ctx); !errors.Is(err, store.ErrDependencyEdgeNotFound) {
				return fmt.Errorf("missing edge err=%v", err)
			}
			return nil
		})
	})
}

func outcomeRequirement(t *testing.T, st store.Store, ctx context.Context) string {
	t.Helper()
	id := core.NewTaskID()
	requirement, version, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-" + id, Title: "Outcome " + id}, core.RequirementVersion{Content: "# Outcome", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Note commits."}}})
	requireOK(t, err)
	_, _, err = st.ConfirmRequirementVersion(ctx, requirement.ID, version.Version)
	requireOK(t, err)
	return requirement.ID
}

func outcomeBundle(t *testing.T, st store.Store, ctx context.Context, title string) string {
	t.Helper()
	session, err := st.CreatePlanningSession(ctx, core.PlanningSession{ID: "session-" + core.NewTaskID(), Goal: core.PlanningGoalBundle})
	requireOK(t, err)
	id := core.NewTaskID()
	requirement, pending, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-" + id, Title: "Bundle " + id}, core.RequirementVersion{Content: "# Bundle", Origin: core.RequirementOriginOperator, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Create one task."}}})
	requireOK(t, err)
	bundle, err := st.CreatePlanningBundle(ctx, core.PlanningBundle{ID: "bundle-" + id, SessionID: session.ID, Title: "Outcome " + title,
		Documents: []core.PlanningBundleDocument{{Kind: core.PlanningBundleRequirement, ID: requirement.ID, Version: pending.Version}},
		Tasks:     []core.PlanningBundleTask{{MemberID: "one", Title: "One", Body: "Do one thing.", Repo: "conveyor"}}})
	requireOK(t, err)
	return bundle.ID
}

// runStartOverSubscriptions asserts that a start over records its automatic
// task subscriptions in its own transaction (component-operator-
// notifications invariant 17; req-operator-notifications AC-5.2, AC-5.4):
// the acting person is subscribed to the original task, keeping an
// unsubscribed row, and to the successor; a replay records nothing; a
// non-person actor subscribes nobody; an injected subscription failure is
// logged and still commits the successor and its dispatch; and a reader
// with its own context never sees the successor without its subscriptions.
func runStartOverSubscriptions(t *testing.T, factory Factory) {
	if !factory.Capabilities.Identity || !factory.Capabilities.Membership {
		t.Skip("factory does not report this capability")
	}
	// personCtx bootstraps the fixture's owner, a stored user, and returns
	// a context acting as that person and the person's user ID.
	personCtx := func(t *testing.T, x Fixture) (context.Context, string) {
		t.Helper()
		_, owner := notificationOwner(t, x)
		return store.WithActor(x.Context, store.Actor{ID: store.UserActorID(owner.ID), Role: core.ActorHuman}), owner.ID
	}
	newTask := func(t *testing.T, x Fixture) string {
		t.Helper()
		return createTask(t, x.Backend, x.Context, x.Workspace, core.TaskRunning, core.StageImplement)
	}
	state := func(t *testing.T, x Fixture, taskID, userID string) string {
		t.Helper()
		row, found, err := x.Backend.GetTaskSubscription(x.Context, x.Workspace, taskID, userID)
		requireOK(t, err)
		if !found {
			return ""
		}
		return row.State
	}
	startOver := func(t *testing.T, x Fixture, ctx context.Context, taskID, requestID string) (core.TaskStartOverResult, *store.MutationOutcome) {
		t.Helper()
		callCtx, outcome := store.WithMutationOutcome(ctx)
		result, err := taskops.New(x.Backend).StartOver(callCtx, core.TaskStartOverRequest{TaskID: taskID, RequestID: requestID, Reason: "retry"})
		requireOK(t, err)
		return result, outcome
	}

	t.Run("person", func(t *testing.T) {
		x := factory.fresh(t, nil)
		ctx, person := personCtx(t, x)
		kept := newTask(t, x)
		_, err := x.Backend.SetTaskSubscription(x.Context, x.Workspace, kept, person, store.TaskSubscriptionUnsubscribed, time.Now())
		requireOK(t, err)
		for _, taskID := range []string{newTask(t, x), kept} {
			result, outcome := startOver(t, x, ctx, taskID, "subscribe-"+taskID)
			if !result.Created || !outcome.Committed() || !outcome.SubscriptionsRecorded() {
				t.Fatalf("created=%v committed=%v recorded=%v", result.Created, outcome.Committed(), outcome.SubscriptionsRecorded())
			}
			wantOld := store.TaskSubscriptionSubscribed
			if taskID == kept {
				wantOld = store.TaskSubscriptionUnsubscribed
			}
			if got := state(t, x, taskID, person); got != wantOld {
				t.Fatalf("original task subscription=%q, want %q", got, wantOld)
			}
			if got := state(t, x, result.Successor.ID, person); got != store.TaskSubscriptionSubscribed {
				t.Fatalf("successor subscription=%q", got)
			}
			// A replay records nothing: an unsubscribe after the start over stays.
			_, err := x.Backend.SetTaskSubscription(x.Context, x.Workspace, result.Successor.ID, person, store.TaskSubscriptionUnsubscribed, time.Now())
			requireOK(t, err)
			replay, replayOutcome := startOver(t, x, ctx, taskID, "subscribe-"+taskID)
			if replay.Created || replayOutcome.Committed() || replayOutcome.SubscriptionsRecorded() {
				t.Fatalf("replay created=%v committed=%v recorded=%v", replay.Created, replayOutcome.Committed(), replayOutcome.SubscriptionsRecorded())
			}
			if got := state(t, x, result.Successor.ID, person); got != store.TaskSubscriptionUnsubscribed {
				t.Fatalf("a replay changed the successor subscription to %q", got)
			}
		}
	})

	t.Run("non_person", func(t *testing.T) {
		x := factory.fresh(t, nil)
		ctx := store.WithActor(x.Context, store.Actor{ID: "restart-operator", Role: core.ActorHuman})
		taskID := newTask(t, x)
		result, _ := startOver(t, x, ctx, taskID, "non-person")
		for _, id := range []string{taskID, result.Successor.ID} {
			rows, err := x.Backend.ListTaskSubscriptions(x.Context, x.Workspace, id)
			requireOK(t, err)
			if len(rows) != 0 {
				t.Fatalf("a non-person start over recorded %d subscriptions on %s", len(rows), id)
			}
		}
	})

	t.Run("advisory_failure", func(t *testing.T) {
		x := factory.fresh(t, nil)
		failures := 0
		actorCtx, person := personCtx(t, x)
		ctx := store.WithTaskStartOverFault(actorCtx, func(step string) error {
			if step == store.TaskStartOverSubscriptionStep {
				failures++
				return errors.New("injected subscription failure")
			}
			return nil
		})
		taskID := newTask(t, x)
		result, outcome := startOver(t, x, ctx, taskID, "advisory")
		if !result.Created || !outcome.Committed() || failures != 2 {
			t.Fatalf("created=%v committed=%v failures=%d", result.Created, outcome.Committed(), failures)
		}
		successor, err := x.Backend.GetTask(x.Context, result.Successor.ID)
		if err != nil || successor.Supersedes != taskID {
			t.Fatalf("successor=%+v err=%v", successor, err)
		}
		retired, err := x.Backend.GetTask(x.Context, taskID)
		if err != nil || retired.SupersededBy != successor.ID || retired.State != core.TaskClosed {
			t.Fatalf("retired=%+v err=%v", retired, err)
		}
		// The successor's dispatch intent is its committed queued state and
		// creation event, which the dispatcher and queue reconciliation read.
		events, err := x.Backend.ListEvents(x.Context, successor.ID)
		requireOK(t, err)
		created := false
		for _, event := range events {
			created = created || event.Kind == "task.created"
		}
		if successor.State != core.TaskQueued || !created {
			t.Fatalf("the successor's dispatch intent did not commit: state=%s created=%v", successor.State, created)
		}
		for _, id := range []string{taskID, successor.ID} {
			if got := state(t, x, id, person); got != "" {
				t.Fatalf("a failed subscription left %q on %s", got, id)
			}
		}
	})

	// A reader with its own context, standing in for a worker that claims
	// the successor's dispatch, starts while the start over holds its
	// transaction open after the subscription writes. Whenever it sees the
	// successor, it sees the successor's subscription.
	t.Run("worker_ordering", func(t *testing.T) {
		x := factory.fresh(t, nil)
		taskID := newTask(t, x)
		reached, resume := make(chan struct{}), make(chan struct{})
		actorCtx, person := personCtx(t, x)
		ctx := store.WithTaskStartOverFault(actorCtx, func(step string) error {
			if step == store.TaskStartOverSubscribedStep {
				close(reached)
				<-resume
			}
			return nil
		})
		var result core.TaskStartOverResult
		var writerErr error
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			result, writerErr = taskops.New(x.Backend).StartOver(ctx, core.TaskStartOverRequest{TaskID: taskID, RequestID: "ordering", Reason: "retry"})
		}()
		// A failed observation still releases the writer and waits for it,
		// so its transaction never outlives the test.
		var release sync.Once
		releaseWriter := func() { release.Do(func() { close(resume) }) }
		defer func() {
			releaseWriter()
			<-finished
		}()
		observe := func(label string) {
			t.Helper()
			tasks, err := x.Backend.ListTasks(x.Context)
			requireOK(t, err)
			for _, task := range tasks {
				if task.Supersedes != taskID {
					continue
				}
				if got := state(t, x, task.ID, person); got != store.TaskSubscriptionSubscribed {
					t.Fatalf("%s: the reader saw the successor with subscription %q", label, got)
				}
				return
			}
		}
		select {
		case <-reached:
			// The writer holds its transaction open: a separate reader sees
			// either nothing or the successor with its subscription.
			observe("open transaction")
		case <-finished:
			// A backend without the step published under one lock hold.
		}
		releaseWriter()
		<-finished
		requireOK(t, writerErr)
		observe("after commit")
		if got := state(t, x, result.Successor.ID, person); got != store.TaskSubscriptionSubscribed {
			t.Fatalf("successor subscription after commit=%q", got)
		}
	})

	// Participation and creation leave every existing row exactly as it is:
	// a subscribed row keeps its time, and an unsubscribed row keeps its state
	// and time (plan v2 step 5).
	t.Run("existing_rows", func(t *testing.T) {
		x := factory.fresh(t, nil)
		ctx, person := personCtx(t, x)
		for _, existing := range []string{store.TaskSubscriptionSubscribed, store.TaskSubscriptionUnsubscribed} {
			taskID := newTask(t, x)
			before, err := x.Backend.SetTaskSubscription(x.Context, x.Workspace, taskID, person, existing, time.Now().Add(-time.Hour))
			requireOK(t, err)
			startOver(t, x, ctx, taskID, "existing-"+existing)
			after, found, err := x.Backend.GetTaskSubscription(x.Context, x.Workspace, taskID, person)
			requireOK(t, err)
			if !found || after.State != before.State || !after.UpdatedAt.Equal(before.UpdatedAt) {
				t.Fatalf("%s row changed: before=%+v after=%+v", existing, before, after)
			}
		}
	})

	// A worker with its own context and connection, outside every request
	// routing hold, tries to dispatch the successor while the start over's
	// participation attempt on the original task is still pending inside the
	// successor transaction. The person holds no row and no opt-out on the
	// original task. The worker finds nothing to dispatch and so evaluates
	// nothing. Once the attempt is released and the start over commits, the
	// worker evaluates an occurrence of each task and reads both rows, or,
	// when the attempt failed, a failure the store already logged
	// (component-operator-notifications invariant 17; review round 2).
	for _, variant := range []struct {
		name string
		mail bool
		fail bool
	}{{"pending_participation_mail", true, false}, {"pending_participation_no_mail", false, false}, {"pending_participation_failure", true, true}} {
		t.Run(variant.name, func(t *testing.T) {
			x := factory.fresh(t, nil)
			actorCtx, person := personCtx(t, x)
			taskID := newTask(t, x)
			if got := state(t, x, taskID, person); got != "" {
				t.Fatalf("the original task starts with a row: %q", got)
			}
			serverLog := &lockedLog{}
			previous := log.Writer()
			log.SetOutput(serverLog)
			defer log.SetOutput(previous)
			reached, resume := make(chan struct{}), make(chan struct{})
			var once sync.Once
			ctx := store.WithTaskStartOverFault(actorCtx, func(step string) error {
				if step != store.TaskStartOverSubscriptionInsertStep {
					return nil
				}
				first := false
				once.Do(func() { first = true })
				if !first {
					return nil
				}
				// The first insert is the participation in the original task.
				close(reached)
				<-resume
				if variant.fail {
					return errors.New("injected participation failure")
				}
				return nil
			})
			var result core.TaskStartOverResult
			var writerErr error
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				result, writerErr = taskops.New(x.Backend).StartOver(ctx, core.TaskStartOverRequest{TaskID: taskID, RequestID: "pending", Reason: "retry"})
			}()
			var release sync.Once
			releaseWriter := func() { release.Do(func() { close(resume) }) }
			defer func() {
				releaseWriter()
				<-finished
			}()

			worker := store.WithWorkspace(store.WithActor(context.Background(), store.SystemActor("worker")), x.Workspace)
			var mu sync.Mutex
			var emailed []string
			router := &notifications.Router{Store: x.Backend, Identities: x.Backend, MailEnabled: variant.mail,
				Tasks: notifications.StoreTaskStates(x.Backend, nil), Now: func() time.Time { return time.Now().UTC() },
				Enqueue: func(_ context.Context, _, _, key string, _ any, _ int, _, _ time.Time) (bool, error) {
					mu.Lock()
					defer mu.Unlock()
					emailed = append(emailed, key)
					return true, nil
				}}
			// dispatch is the worker's attempt to claim the successor.
			dispatch := func() (string, bool) {
				tasks, err := x.Backend.ListTasks(worker)
				requireOK(t, err)
				for _, task := range tasks {
					if task.Supersedes == taskID && task.State == core.TaskQueued {
						return task.ID, true
					}
				}
				return "", false
			}
			evaluated := map[string]bool{}
			evaluate := func(subject string) {
				router.Notify(worker, notifications.Event{WorkspaceID: x.Workspace, Key: notifications.TaskEventKey(subject, "plan_approval", "worker"),
					Category: notifications.CategoryApprovals, SubjectType: notifications.SubjectTask, SubjectID: subject, Title: "Worker", Summary: "Worker",
					TargetPath: notifications.TaskPath(x.Workspace, subject)})
				evaluated[subject] = true
			}
			emailedAbout := func(subject string) bool {
				mu.Lock()
				defer mu.Unlock()
				for _, key := range emailed {
					if strings.Contains(key, ":task:"+subject+":") && strings.HasSuffix(key, ":"+person) {
						return true
					}
				}
				return false
			}

			paused := false
			select {
			case <-reached:
				paused = true
				// The participation attempt is pending inside the successor
				// transaction. The worker's dispatch attempt finds no
				// successor, so it has no occurrence to evaluate.
				if successor, ok := dispatch(); ok {
					t.Fatalf("the worker could dispatch successor %s while participation was pending", successor)
				}
				if got := state(t, x, taskID, person); got != "" {
					t.Fatalf("participation became visible before the commit: %q", got)
				}
			case <-finished:
				// A backend that records under one lock hold has no step to
				// pause at; the checks after the commit still apply.
			}
			releaseWriter()
			<-finished
			requireOK(t, writerErr)
			// The successor is committed, and every attempt finished or logged
			// its failure before the worker could see it.
			logged := serverLog.String()
			successor, ok := dispatch()
			if !ok || successor != result.Successor.ID {
				t.Fatalf("the worker could not dispatch the committed successor: %q %v", successor, ok)
			}
			// Only a backend that paused at the insert step received the
			// injected failure.
			failed := variant.fail && paused
			wantOriginal := store.TaskSubscriptionSubscribed
			if failed {
				wantOriginal = ""
				if !strings.Contains(logged, "task subscription not recorded: the write failed. workspace="+x.Workspace+" task="+taskID) {
					t.Fatalf("the participation failure was not logged before the worker dispatched: %q", logged)
				}
			}
			if got := state(t, x, taskID, person); got != wantOriginal {
				t.Fatalf("original task participation=%q, want %q", got, wantOriginal)
			}
			if got := state(t, x, successor, person); got != store.TaskSubscriptionSubscribed {
				t.Fatalf("successor subscription=%q", got)
			}
			evaluate(successor)
			evaluate(taskID)
			if !evaluated[successor] || !evaluated[taskID] {
				t.Fatal("the worker did not evaluate both occurrences")
			}
			if variant.mail {
				if !emailedAbout(successor) {
					t.Fatalf("the successor occurrence did not reach the subscribed creator: %v", emailed)
				}
				if emailedAbout(taskID) == failed {
					t.Fatalf("original task occurrence emailed=%v with participation %q: %v", emailedAbout(taskID), wantOriginal, emailed)
				}
			} else if len(emailed) != 0 {
				t.Fatalf("mail off enqueued %v", emailed)
			}
		})
	}
}

// lockedLog is a log destination safe for concurrent writers.
type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}
