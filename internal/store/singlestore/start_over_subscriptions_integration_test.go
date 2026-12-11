package singlestore

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

type subscriptionLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *subscriptionLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *subscriptionLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// startOverFixture bootstraps a person and a running task in a fresh
// workspace, with the person's unsubscribed row on the task.
type startOverFixture struct {
	st     *Store
	ctx    context.Context
	ws     string
	person string
	old    core.Task
}

func newStartOverFixture(t *testing.T, prefix string) startOverFixture {
	t.Helper()
	st := integrationStore(t)
	ws := prefix + "-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), ws)
	if _, err := st.BootstrapIdentity(ctx, config.FirstOperatorIdentity{OrganizationName: "Restart", Email: "owner@example.test", DisplayName: "Owner"}, prefix+"-token"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: ws, Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	owner, err := st.VerifyPersonalAccessToken(ctx, prefix+"-token")
	if err != nil {
		t.Fatal(err)
	}
	old := core.Task{ID: core.NewTaskID(), Workspace: ws, Title: "Subscriptions", Body: "Restart subscriptions", Repo: "conveyor", BaseBranch: "main", State: core.TaskRunning}
	old.Branch = "conveyor/task-" + old.ID
	if err := st.CreateTask(ctx, old); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetTaskSubscription(ctx, ws, old.ID, owner.ID, store.TaskSubscriptionUnsubscribed, time.Now()); err != nil {
		t.Fatal(err)
	}
	return startOverFixture{st: st, ctx: ctx, ws: ws, person: owner.ID, old: old}
}

func (f startOverFixture) personCtx(ctx context.Context) context.Context {
	return store.WithActor(ctx, store.Actor{ID: store.UserActorID(f.person), Role: core.ActorHuman})
}

func (f startOverFixture) state(t *testing.T, taskID string) string {
	t.Helper()
	row, found, err := f.st.GetTaskSubscription(f.ctx, f.ws, taskID, f.person)
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		return ""
	}
	return row.State
}

// requireOneSuccessor checks that the start over committed exactly one
// queued successor with one task.created event, and closed the original.
func (f startOverFixture) requireOneSuccessor(t *testing.T, successorID string) {
	t.Helper()
	successor, err := f.st.GetTask(f.ctx, successorID)
	if err != nil || successor.State != core.TaskQueued || successor.Supersedes != f.old.ID {
		t.Fatalf("successor=%+v err=%v", successor, err)
	}
	events, err := f.st.ListEvents(f.ctx, successorID)
	if err != nil {
		t.Fatal(err)
	}
	created := 0
	for _, event := range events {
		if event.Kind == "task.created" {
			created++
		}
	}
	retired, err := f.st.GetTask(f.ctx, f.old.ID)
	if err != nil || retired.State != core.TaskClosed || retired.SupersededBy != successorID {
		t.Fatalf("retired=%+v err=%v", retired, err)
	}
	tasks, err := f.st.ListTasks(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	successors := 0
	for _, task := range tasks {
		if task.Supersedes == f.old.ID {
			successors++
		}
	}
	if created != 1 || successors != 1 {
		t.Fatalf("task.created events=%d successors=%d, want 1 and 1", created, successors)
	}
}

func captureServerLog(t *testing.T) *subscriptionLogBuffer {
	t.Helper()
	buffer := &subscriptionLogBuffer{}
	previous := log.Writer()
	log.SetOutput(buffer)
	t.Cleanup(func() { log.SetOutput(previous) })
	return buffer
}

// SingleStore has no savepoint. A start over records the successor's
// subscriptions as the last writes of its own transaction
// (component-operator-notifications invariant 17). Here the server rejects a
// second insert of the successor's subscription row with a duplicate key, a
// statement-level failure. The writer finds the transaction's own start-over
// row still there, logs the failure, and goes on. The row the first
// statement wrote commits with the successor (invariant 11; DEC-163(4)).
func TestStartOverSubscriptionStatementFailureIsIsolatedIntegration(t *testing.T) {
	f := newStartOverFixture(t, "restart-subscriptions")
	rejected := 0
	var rejection *mysql.MySQLError
	exec := subscriptionExec(func(ctx context.Context, tx *sql.Tx, statement string, args ...any) error {
		if _, err := tx.ExecContext(ctx, statement, args...); err != nil {
			return err
		}
		// A plain insert of the row just written: the server rejects it.
		_, err := tx.ExecContext(ctx, `INSERT INTO task_subscriptions (`+taskSubscriptionColumns+`) VALUES (?, ?, ?, 'subscribed', ?)`, args...)
		if errors.As(err, &rejection) {
			rejected++
		}
		return err
	})
	serverLog := captureServerLog(t)
	callCtx, outcome := store.WithMutationOutcome(context.WithValue(f.personCtx(f.ctx), subscriptionExecKey{}, exec))
	result, err := taskops.New(f.st).StartOver(callCtx, core.TaskStartOverRequest{TaskID: f.old.ID, RequestID: "isolated", Reason: "retry"})
	if err != nil || !result.Created || !outcome.Committed() || !outcome.SubscriptionsRecorded() {
		t.Fatalf("start over err=%v created=%v committed=%v recorded=%v", err, result.Created, outcome.Committed(), outcome.SubscriptionsRecorded())
	}
	if rejected != 1 || rejection.Number != duplicateEntryError {
		t.Fatalf("server rejections=%d error=%v", rejected, rejection)
	}
	f.requireOneSuccessor(t, result.Successor.ID)
	if got := f.state(t, f.old.ID); got != store.TaskSubscriptionUnsubscribed {
		t.Fatalf("original task subscription=%q", got)
	}
	if got := f.state(t, result.Successor.ID); got != store.TaskSubscriptionSubscribed {
		t.Fatalf("successor subscription=%q", got)
	}
	// The log names the workspace and task and carries no row value.
	if logged := serverLog.String(); !strings.Contains(logged, "task subscription not recorded: the write failed. workspace="+f.ws+" task="+result.Successor.ID) || strings.Contains(logged, f.person) {
		t.Fatalf("server log=%q", logged)
	}
}

// Another transaction holds the person's existing subscription row on the
// original task, subscribed or unsubscribed, for the whole start over.
// Participation reads the key without a lock and skips an existing row, so
// the start over neither waits for that lock nor changes the row: it answers
// while the holder still holds it, inside the successor transaction. A
// replay records nothing (component-operator-notifications invariants 11 and
// 17; plan v2 step 5).
func TestStartOverSkipsALockedExistingRowWithoutWaitingIntegration(t *testing.T) {
	for _, existing := range []string{store.TaskSubscriptionUnsubscribed, store.TaskSubscriptionSubscribed} {
		t.Run(existing, func(t *testing.T) {
			f := newStartOverFixture(t, "restart-lock")
			before, err := f.st.SetTaskSubscription(f.ctx, f.ws, f.old.ID, f.person, existing, time.Now().Add(-time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			holder, err := f.st.db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer holder.Rollback() //nolint:errcheck
			var held string
			if err := holder.QueryRowContext(t.Context(), `SELECT user_id FROM task_subscriptions WHERE workspace_id=? AND task_id=? AND user_id=? FOR UPDATE`, f.ws, f.old.ID, f.person).Scan(&held); err != nil {
				t.Fatal(err)
			}
			request := core.TaskStartOverRequest{TaskID: f.old.ID, RequestID: "row-lock", Reason: "retry"}
			// A wait on the held row would outlast this bound.
			bounded, cancel := context.WithTimeout(f.personCtx(f.ctx), 20*time.Second)
			defer cancel()
			callCtx, outcome := store.WithMutationOutcome(bounded)
			result, err := taskops.New(f.st).StartOver(callCtx, request)
			if err != nil || !result.Created || !outcome.Committed() || !outcome.SubscriptionsRecorded() {
				t.Fatalf("start over under a held row: err=%v created=%v committed=%v recorded=%v", err, result.Created, outcome.Committed(), outcome.SubscriptionsRecorded())
			}
			f.requireOneSuccessor(t, result.Successor.ID)
			if got := f.state(t, result.Successor.ID); got != store.TaskSubscriptionSubscribed {
				t.Fatalf("successor subscription=%q", got)
			}
			if err := holder.Rollback(); err != nil {
				t.Fatal(err)
			}
			after, found, err := f.st.GetTaskSubscription(f.ctx, f.ws, f.old.ID, f.person)
			if err != nil || !found || after.State != before.State || !after.UpdatedAt.Equal(before.UpdatedAt) {
				t.Fatalf("existing row changed: before=%+v after=%+v found=%v err=%v", before, after, found, err)
			}
			if _, err := f.st.SetTaskSubscription(f.ctx, f.ws, result.Successor.ID, f.person, store.TaskSubscriptionUnsubscribed, time.Now()); err != nil {
				t.Fatal(err)
			}
			replayCtx, replayOutcome := store.WithMutationOutcome(f.personCtx(f.ctx))
			replay, err := taskops.New(f.st).StartOver(replayCtx, request)
			if err != nil || replay.Created || replay.Successor.ID != result.Successor.ID || replayOutcome.Committed() {
				t.Fatalf("replay=%+v committed=%v err=%v", replay, replayOutcome.Committed(), err)
			}
			if got := f.state(t, result.Successor.ID); got != store.TaskSubscriptionUnsubscribed {
				t.Fatalf("a replay changed the successor subscription to %q", got)
			}
		})
	}
}

// The person has no row on the original task, so participation reads the
// key, finds nothing, and is about to insert. Before that insert, another
// writer commits the person's opt-out on the same key. The insert leaves
// that row as it is, and the start over commits (plan v2 step 5).
func TestStartOverParticipationKeepsAConcurrentOptOutIntegration(t *testing.T) {
	f := newStartOverFixture(t, "restart-race")
	if _, err := f.st.db.ExecContext(f.ctx, `DELETE FROM task_subscriptions WHERE workspace_id=? AND task_id=?`, f.ws, f.old.ID); err != nil {
		t.Fatal(err)
	}
	optedOut := false
	ctx := store.WithTaskStartOverFault(f.personCtx(f.ctx), func(step string) error {
		if step != store.TaskStartOverSubscriptionInsertStep || optedOut {
			return nil
		}
		optedOut = true
		// The first insert is the participation in the original task.
		_, err := f.st.SetTaskSubscription(f.ctx, f.ws, f.old.ID, f.person, store.TaskSubscriptionUnsubscribed, time.Now())
		return err
	})
	callCtx, outcome := store.WithMutationOutcome(ctx)
	result, err := taskops.New(f.st).StartOver(callCtx, core.TaskStartOverRequest{TaskID: f.old.ID, RequestID: "race", Reason: "retry"})
	if err != nil || !result.Created || !outcome.Committed() || !optedOut {
		t.Fatalf("start over err=%v created=%v committed=%v opted out=%v", err, result.Created, outcome.Committed(), optedOut)
	}
	if got := f.state(t, f.old.ID); got != store.TaskSubscriptionUnsubscribed {
		t.Fatalf("the concurrent opt-out became %q", got)
	}
	if got := f.state(t, result.Successor.ID); got != store.TaskSubscriptionSubscribed {
		t.Fatalf("successor subscription=%q", got)
	}
}

// Assignment keeps its override: an assignment write turns an unsubscribed
// row into subscribed, while a participation write on the same row leaves it
// unsubscribed (req-operator-notifications AC-5.3, AC-5.4; plan v2 step 5).
func TestStartOverAssignmentStillOverridesAnOptOutIntegration(t *testing.T) {
	f := newStartOverFixture(t, "restart-assign")
	write := store.TaskSubscriptionWrite{WorkspaceID: f.ws, TaskID: f.old.ID, UserID: f.person}
	survived := func() (bool, error) { return true, nil }
	for _, step := range []struct {
		override bool
		want     string
	}{{false, store.TaskSubscriptionUnsubscribed}, {true, store.TaskSubscriptionSubscribed}} {
		tx, err := f.st.db.BeginTx(f.ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		write.Override = step.override
		if err := recordTaskSubscriptionsTx(f.ctx, tx, []store.TaskSubscriptionWrite{write}, time.Now(), survived); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if got := f.state(t, f.old.ID); got != step.want {
			t.Fatalf("override=%v: state=%q, want %q", step.override, got, step.want)
		}
	}
}

// A subscription write that fails with an error that can end the
// transaction, here a lock timeout (1205) on the participation insert, is
// never followed by more work in that transaction. The store logs it, lets
// the attempt roll back, and runs the start over once more without
// subscriptions, logging every skipped attempt before that run commits.
// Exactly one successor commits with its dispatch intent, and no
// subscription appears on either task (component-operator-notifications
// invariants 11 and 17; DEC-163(4)).
func TestStartOverSubscriptionTransactionLossRunsAgainWithoutSubscriptionsIntegration(t *testing.T) {
	f := newStartOverFixture(t, "restart-retry")
	// The person has no row on the original task, so participation inserts.
	if _, err := f.st.db.ExecContext(f.ctx, `DELETE FROM task_subscriptions WHERE workspace_id=? AND task_id=?`, f.ws, f.old.ID); err != nil {
		t.Fatal(err)
	}
	calls := 0
	exec := subscriptionExec(func(context.Context, *sql.Tx, string, ...any) error {
		calls++
		return &mysql.MySQLError{Number: 1205, Message: "Lock wait timeout exceeded; try restarting transaction"}
	})
	serverLog := captureServerLog(t)
	callCtx, outcome := store.WithMutationOutcome(context.WithValue(f.personCtx(f.ctx), subscriptionExecKey{}, exec))
	result, err := taskops.New(f.st).StartOver(callCtx, core.TaskStartOverRequest{TaskID: f.old.ID, RequestID: "retry", Reason: "retry"})
	if err != nil || !result.Created || !outcome.Committed() || !outcome.SubscriptionsRecorded() {
		t.Fatalf("start over err=%v created=%v committed=%v recorded=%v", err, result.Created, outcome.Committed(), outcome.SubscriptionsRecorded())
	}
	if calls != 1 {
		t.Fatalf("subscription writes=%d, want 1 before the run without subscriptions", calls)
	}
	f.requireOneSuccessor(t, result.Successor.ID)
	for _, taskID := range []string{f.old.ID, result.Successor.ID} {
		if got := f.state(t, taskID); got != "" {
			t.Fatalf("the run without subscriptions left %q on %s", got, taskID)
		}
	}
	logged := serverLog.String()
	for _, taskID := range []string{f.old.ID, result.Successor.ID} {
		if !strings.Contains(logged, "workspace="+f.ws+" task="+taskID+` error="a task subscription write ended its transaction"`) {
			t.Fatalf("the skipped attempt on %s was not logged: %q", taskID, logged)
		}
	}
}
