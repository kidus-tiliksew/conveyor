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
