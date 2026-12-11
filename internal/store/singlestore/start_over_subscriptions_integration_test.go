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

// SingleStore has no savepoint. A start over records its automatic
// subscriptions as the last writes of its own transaction
// (component-operator-notifications invariant 17). Here the server rejects
// the participation write on the original task with a duplicate key, a
// statement-level failure. The writer finds the transaction's own start-over
// row still there, logs the failure, and goes on. The successor's creator
// subscription, written after the rejected statement, commits with the
// successor, and the original task's row stays as it was (invariant 11;
// DEC-163(4)).
func TestStartOverSubscriptionStatementFailureIsIsolatedIntegration(t *testing.T) {
	st := integrationStore(t)
	ws := "restart-subscriptions-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), ws)
	if _, err := st.BootstrapIdentity(ctx, config.FirstOperatorIdentity{OrganizationName: "Restart", Email: "owner@example.test", DisplayName: "Owner"}, "restart-token"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: ws, Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	owner, err := st.VerifyPersonalAccessToken(ctx, "restart-token")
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
	rejected := 0
	var rejection *mysql.MySQLError
	exec := subscriptionExec(func(ctx context.Context, tx *sql.Tx, statement string, args ...any) error {
		if args[1] != old.ID {
			_, err := tx.ExecContext(ctx, statement, args...)
			return err
		}
		// A plain insert of the existing row: the server rejects it.
		_, err := tx.ExecContext(ctx, `INSERT INTO task_subscriptions (`+taskSubscriptionColumns+`) VALUES (?, ?, ?, 'subscribed', ?)`, args...)
		if errors.As(err, &rejection) {
			rejected++
		}
		return err
	})
	serverLog := &subscriptionLogBuffer{}
	previousLog := log.Writer()
	log.SetOutput(serverLog)
	defer log.SetOutput(previousLog)
	personCtx := store.WithActor(ctx, store.Actor{ID: store.UserActorID(owner.ID), Role: core.ActorHuman})
	callCtx, outcome := store.WithMutationOutcome(context.WithValue(personCtx, subscriptionExecKey{}, exec))
	result, err := taskops.New(st).StartOver(callCtx, core.TaskStartOverRequest{TaskID: old.ID, RequestID: "isolated", Reason: "retry"})
	if err != nil || !result.Created || !outcome.Committed() || !outcome.SubscriptionsRecorded() {
		t.Fatalf("start over err=%v created=%v committed=%v recorded=%v", err, result.Created, outcome.Committed(), outcome.SubscriptionsRecorded())
	}
	if rejected != 1 || rejection.Number != duplicateEntryError {
		t.Fatalf("server rejections=%d error=%v", rejected, rejection)
	}
	successor, err := st.GetTask(ctx, result.Successor.ID)
	if err != nil || successor.State != core.TaskQueued || successor.Supersedes != old.ID {
		t.Fatalf("successor=%+v err=%v", successor, err)
	}
	retired, err := st.GetTask(ctx, old.ID)
	if err != nil || retired.State != core.TaskClosed || retired.SupersededBy != successor.ID {
		t.Fatalf("retired=%+v err=%v", retired, err)
	}
	if row, found, err := st.GetTaskSubscription(ctx, ws, old.ID, owner.ID); err != nil || !found || row.State != store.TaskSubscriptionUnsubscribed {
		t.Fatalf("original task subscription=%+v found=%v err=%v", row, found, err)
	}
	if row, found, err := st.GetTaskSubscription(ctx, ws, successor.ID, owner.ID); err != nil || !found || row.State != store.TaskSubscriptionSubscribed {
		t.Fatalf("successor subscription=%+v found=%v err=%v", row, found, err)
	}
	// The log names the workspace and task and carries no row value.
	if logged := serverLog.String(); !strings.Contains(logged, "task subscription not recorded: the write failed. workspace="+ws+" task="+old.ID) || strings.Contains(logged, owner.ID) {
		t.Fatalf("server log=%q", logged)
	}
}

// A subscription write that waits on a row lock another transaction holds
// fails with a real lock timeout (1205), which may end the start over's
// transaction. The store never goes on in that transaction: it logs the
// failure, rolls the attempt back, and runs the start over once more without
// subscriptions. The successor and its dispatch intent commit once, no
// subscription becomes visible after the commit, and a replay records none
// (component-operator-notifications invariants 11 and 17; DEC-163(4)).
func TestStartOverSubscriptionLockTimeoutStillCommitsIntegration(t *testing.T) {
	resetSharedDatabase(t)
	cfg := sharedDatabase.cfg.Clone()
	params := map[string]string{}
	for name, value := range cfg.Params {
		params[name] = value
	}
	// The private pool waits at most one second for a row lock.
	params["lock_wait_timeout"] = "1"
	cfg.Params = params
	st, err := Open(t.Context(), cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	ws := "restart-lock-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), ws)
	if _, err := st.BootstrapIdentity(ctx, config.FirstOperatorIdentity{OrganizationName: "Restart", Email: "owner@example.test", DisplayName: "Owner"}, "restart-lock-token"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: ws, Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	owner, err := st.VerifyPersonalAccessToken(ctx, "restart-lock-token")
	if err != nil {
		t.Fatal(err)
	}
	old := core.Task{ID: core.NewTaskID(), Workspace: ws, Title: "Lock", Body: "Restart under a held subscription row", Repo: "conveyor", BaseBranch: "main", State: core.TaskRunning}
	old.Branch = "conveyor/task-" + old.ID
	if err := st.CreateTask(ctx, old); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetTaskSubscription(ctx, ws, old.ID, owner.ID, store.TaskSubscriptionUnsubscribed, time.Now()); err != nil {
		t.Fatal(err)
	}
	// Another transaction holds the person's subscription row on the
	// original task for the whole start over.
	holder, err := st.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback() //nolint:errcheck
	var held string
	if err := holder.QueryRowContext(t.Context(), `SELECT user_id FROM task_subscriptions WHERE workspace_id=? AND task_id=? AND user_id=? FOR UPDATE`, ws, old.ID, owner.ID).Scan(&held); err != nil {
		t.Fatal(err)
	}
	var timeouts int
	exec := subscriptionExec(func(ctx context.Context, tx *sql.Tx, statement string, args ...any) error {
		_, err := tx.ExecContext(ctx, statement, args...)
		var driverErr *mysql.MySQLError
		if errors.As(err, &driverErr) && driverErr.Number == 1205 {
			timeouts++
		}
		return err
	})
	serverLog := &subscriptionLogBuffer{}
	previousLog := log.Writer()
	log.SetOutput(serverLog)
	defer log.SetOutput(previousLog)
	// A wait that never ends fails the test instead of hanging it.
	bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	personCtx := store.WithActor(bounded, store.Actor{ID: store.UserActorID(owner.ID), Role: core.ActorHuman})
	request := core.TaskStartOverRequest{TaskID: old.ID, RequestID: "lock-timeout", Reason: "retry"}
	callCtx, outcome := store.WithMutationOutcome(context.WithValue(personCtx, subscriptionExecKey{}, exec))
	result, err := taskops.New(st).StartOver(callCtx, request)
	if err != nil || !result.Created || !outcome.Committed() || !outcome.SubscriptionsRecorded() {
		t.Fatalf("start over err=%v created=%v committed=%v owned=%v", err, result.Created, outcome.Committed(), outcome.SubscriptionsRecorded())
	}
	if timeouts != 1 {
		t.Fatalf("subscription lock timeouts=%d, want 1", timeouts)
	}
	successor, err := st.GetTask(ctx, result.Successor.ID)
	if err != nil || successor.State != core.TaskQueued || successor.Supersedes != old.ID {
		t.Fatalf("successor=%+v err=%v", successor, err)
	}
	events, err := st.ListEvents(ctx, successor.ID)
	if err != nil {
		t.Fatal(err)
	}
	created := 0
	for _, event := range events {
		if event.Kind == "task.created" {
			created++
		}
	}
	if created != 1 {
		t.Fatalf("successor task.created events=%d, want 1", created)
	}
	retired, err := st.GetTask(ctx, old.ID)
	if err != nil || retired.State != core.TaskClosed || retired.SupersededBy != successor.ID {
		t.Fatalf("retired=%+v err=%v", retired, err)
	}
	// The rolled-back attempt left no second successor.
	tasks, err := st.ListTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	successors := 0
	for _, task := range tasks {
		if task.Supersedes == old.ID {
			successors++
		}
	}
	if successors != 1 {
		t.Fatalf("successors=%d, want 1", successors)
	}
	if err := holder.Rollback(); err != nil {
		t.Fatal(err)
	}
	if row, found, err := st.GetTaskSubscription(ctx, ws, old.ID, owner.ID); err != nil || !found || row.State != store.TaskSubscriptionUnsubscribed {
		t.Fatalf("original task subscription=%+v found=%v err=%v", row, found, err)
	}
	if _, found, err := st.GetTaskSubscription(ctx, ws, successor.ID, owner.ID); err != nil || found {
		t.Fatalf("the run without subscriptions recorded one on the successor: found=%v err=%v", found, err)
	}
	logged := serverLog.String()
	for _, want := range []string{
		"task subscription not recorded: the write failed. workspace=" + ws + " task=" + old.ID + " error=",
		"task subscription not recorded: the write failed. workspace=" + ws + " task=" + successor.ID + ` error="a task subscription write ended its transaction"`,
	} {
		if !strings.Contains(logged, want) {
			t.Fatalf("server log lacks %q:\n%s", want, logged)
		}
	}
	if strings.Contains(logged, owner.ID) {
		t.Fatalf("server log carries a row value:\n%s", logged)
	}
	// A replay records nothing.
	replayCtx, replayOutcome := store.WithMutationOutcome(personCtx)
	replay, err := taskops.New(st).StartOver(replayCtx, request)
	if err != nil || replay.Created || replay.Successor.ID != successor.ID || replayOutcome.Committed() {
		t.Fatalf("replay=%+v committed=%v err=%v", replay, replayOutcome.Committed(), err)
	}
	if _, found, err := st.GetTaskSubscription(ctx, ws, successor.ID, owner.ID); err != nil || found {
		t.Fatalf("a replay recorded a successor subscription: found=%v err=%v", found, err)
	}
}
