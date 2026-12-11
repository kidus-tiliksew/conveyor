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

// Another transaction holds the person's subscription row on the original
// task for the whole start over, so the participation write waits on a real
// row lock. The successor, its dispatch intent, and its creator
// subscription commit while that write still waits: the lock neither fails
// nor rolls back the start over. When the holder lets go, the start over
// answers, the original task's row stays unsubscribed, and a replay records
// nothing (component-operator-notifications invariants 11 and 17;
// DEC-163(4)).
func TestStartOverSubscriptionRowLockNeverFailsTheStartOverIntegration(t *testing.T) {
	f := newStartOverFixture(t, "restart-lock")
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
	callCtx, outcome := store.WithMutationOutcome(f.personCtx(f.ctx))
	type answer struct {
		result core.TaskStartOverResult
		err    error
	}
	answered := make(chan answer, 1)
	go func() {
		result, err := taskops.New(f.st).StartOver(callCtx, request)
		answered <- answer{result, err}
	}()
	// A reader with its own connection waits until the successor is
	// committed. Its subscription is already there.
	deadline := time.Now().Add(30 * time.Second)
	var successorID string
	for successorID == "" {
		if time.Now().After(deadline) {
			t.Fatal("the successor did not commit while the original task's subscription row was held")
		}
		tasks, err := f.st.ListTasks(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, task := range tasks {
			if task.Supersedes == f.old.ID {
				successorID = task.ID
			}
		}
		if successorID == "" {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if got := f.state(t, successorID); got != store.TaskSubscriptionSubscribed {
		t.Fatalf("the successor committed without its subscription: %q", got)
	}
	f.requireOneSuccessor(t, successorID)
	if err := holder.Rollback(); err != nil {
		t.Fatal(err)
	}
	var got answer
	select {
	case got = <-answered:
	case <-time.After(60 * time.Second):
		t.Fatal("the start over did not answer after the holder let go")
	}
	if got.err != nil || !got.result.Created || got.result.Successor.ID != successorID || !outcome.Committed() || !outcome.SubscriptionsRecorded() {
		t.Fatalf("start over=%+v err=%v committed=%v recorded=%v", got.result, got.err, outcome.Committed(), outcome.SubscriptionsRecorded())
	}
	if state := f.state(t, f.old.ID); state != store.TaskSubscriptionUnsubscribed {
		t.Fatalf("original task subscription=%q", state)
	}
	if _, err := f.st.SetTaskSubscription(f.ctx, f.ws, successorID, f.person, store.TaskSubscriptionUnsubscribed, time.Now()); err != nil {
		t.Fatal(err)
	}
	replayCtx, replayOutcome := store.WithMutationOutcome(f.personCtx(f.ctx))
	replay, err := taskops.New(f.st).StartOver(replayCtx, request)
	if err != nil || replay.Created || replay.Successor.ID != successorID || replayOutcome.Committed() {
		t.Fatalf("replay=%+v committed=%v err=%v", replay, replayOutcome.Committed(), err)
	}
	if state := f.state(t, successorID); state != store.TaskSubscriptionUnsubscribed {
		t.Fatalf("a replay changed the successor subscription to %q", state)
	}
}

// A successor subscription write that fails with an error that can end the
// transaction, here a lock timeout (1205), is never followed by more work
// in that transaction. The store logs it, lets the attempt roll back, and
// runs the start over once more without successor subscriptions. Exactly one
// successor commits with its dispatch intent, no subscription appears on it
// afterwards, and the participation in the original task is still recorded
// (component-operator-notifications invariants 11 and 17; DEC-163(4)).
func TestStartOverSubscriptionTransactionLossRunsAgainWithoutSubscriptionsIntegration(t *testing.T) {
	f := newStartOverFixture(t, "restart-retry")
	// The person has no row on the original task, so the participation
	// write after the commit records one.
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
		t.Fatalf("successor subscription writes=%d, want 1 before the run without subscriptions", calls)
	}
	f.requireOneSuccessor(t, result.Successor.ID)
	if got := f.state(t, result.Successor.ID); got != "" {
		t.Fatalf("the run without subscriptions left %q on the successor", got)
	}
	if got := f.state(t, f.old.ID); got != store.TaskSubscriptionSubscribed {
		t.Fatalf("original task participation=%q", got)
	}
	logged := serverLog.String()
	if !strings.Contains(logged, "workspace="+f.ws+" task=") || !strings.Contains(logged, `error="a task subscription write ended its transaction"`) {
		t.Fatalf("server log=%q", logged)
	}
}
