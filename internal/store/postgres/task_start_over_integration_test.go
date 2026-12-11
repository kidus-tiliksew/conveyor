package postgres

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

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// Inject database failures at successive writes, including after dispatch was
// enqueued, to prove the compound operation has one commit boundary.
func TestTaskStartOverRollbackAtWriteBoundariesIntegration(t *testing.T) {
	for _, phase := range []string{"cancel", "create", "artifact", "links", "final_event"} {
		t.Run(phase, func(t *testing.T) {
			st := newIdentityIntegrationStore(t, 0)
			ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "restart-rollback")
			ctx = store.WithActor(ctx, store.Actor{ID: "restart-operator", Role: core.ActorHuman})
			if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: "restart-rollback", Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}}); err != nil {
				t.Fatal(err)
			}
			old := core.Task{ID: core.NewTaskID(), Workspace: "restart-rollback", Title: "Rollback", Body: "Restart rollback", Repo: "conveyor", BaseBranch: "main", State: core.TaskRunning}
			old.Branch = "conveyor/task-" + old.ID
			if err := st.CreateTask(ctx, old); err != nil {
				t.Fatal(err)
			}
			requirement, pending, err := st.CreateRequirement(ctx, core.Requirement{ID: "req-" + core.NewTaskID(), Title: "Pending"}, core.RequirementVersion{Content: "# Pending", Origin: core.RequirementOriginImplementation, OriginTaskID: old.ID, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Pending requirement."}}})
			if err != nil {
				t.Fatal(err)
			}
			spec, err := st.CreateSpecVersion(ctx, core.SpecVersion{TaskID: old.ID, Content: "## Previous plan", Acceptance: core.JSONPayload([]any{}), Decomposition: core.JSONPayload([]any{})})
			if err != nil {
				t.Fatal(err)
			}
			if err = st.ApproveSpecVersion(ctx, old.ID, spec.Version); err != nil {
				t.Fatal(err)
			}
			table, operation, condition := "events", "INSERT", "NEW.kind='task.cancelled'"
			switch phase {
			case "create":
				condition = "NEW.kind='task.created'"
			case "artifact":
				table = "artifact_links"
				condition = "true"
			case "links":
				table = "tasks"
				operation = "UPDATE"
				condition = "NEW.superseded_by IS NOT NULL"
			case "final_event":
				condition = "NEW.kind='task.started_over'"
			}
			ddl := fmt.Sprintf(`CREATE FUNCTION restart_failure() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF %s THEN RAISE EXCEPTION 'restart injected failure'; END IF; RETURN NEW; END $$; CREATE TRIGGER restart_failure BEFORE %s ON %s FOR EACH ROW EXECUTE FUNCTION restart_failure()`, condition, operation, table)
			if _, err = st.pool.Exec(ctx, ddl); err != nil {
				t.Fatal(err)
			}
			eventsBefore, _ := st.ListEvents(ctx, old.ID)
			// The trigger's message is driver text, so it reaches neither the
			// caller nor the server log. The caller receives the store's
			// backend-operation error, and the log line's SQLSTATE and operation
			// show the raised failure is what ran (component-persistence;
			// req-security-boundaries REQ-2; DEC-38).
			driverLog := &lockedBuffer{}
			previousLog := log.Writer()
			log.SetOutput(driverLog)
			_, err = taskops.New(st).StartOver(ctx, core.TaskStartOverRequest{TaskID: old.ID, RequestID: "failure", Reason: "restart", Note: "start over note"})
			log.SetOutput(previousLog)
			logged := driverLog.String()
			if !errors.Is(err, store.ErrBackendOperation) || strings.Contains(err.Error(), "restart injected failure") || strings.Contains(logged, "restart injected failure") || !strings.Contains(logged, `operation=StartOverTaskCommand sqlstate=P0001 message="server message omitted"`) {
				t.Fatalf("injection did not run behind the store boundary: err=%v log=%q", err, driverLog.String())
			}
			task, err := st.GetTask(ctx, old.ID)
			if err != nil || task.State != old.State || task.SupersededBy != "" {
				t.Fatalf("partial task: %+v %v", task, err)
			}
			version, err := st.GetRequirementVersion(ctx, requirement.ID, pending.Version)
			if err != nil || version.Retired || version.DismissalNote != "" {
				t.Fatalf("start over touched the pending version: %+v %v", version, err)
			}
			eventsAfter, _ := st.ListEvents(ctx, old.ID)
			if len(eventsBefore) != len(eventsAfter) {
				t.Fatal("partial cancellation events")
			}
			for _, query := range []string{`SELECT count(*) FROM task_start_overs`, `SELECT count(*) FROM tasks WHERE supersedes IS NOT NULL`, `SELECT count(*) FROM artifacts`, `SELECT count(*) FROM event_log`} {
				var count int
				if err := st.pool.QueryRow(ctx, query).Scan(&count); err != nil {
					t.Fatal(err)
				}
				if count != 0 {
					t.Fatalf("partial write: %s = %d", query, count)
				}
			}
		})
	}
}

// lockedBuffer is a log destination safe for concurrent writers.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestPostgresTaskStartOverUniqueConstraintNameIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 0)
	var name string
	if err := st.pool.QueryRow(t.Context(), `
		SELECT c.conname
		FROM pg_constraint c
		JOIN pg_class r ON r.oid=c.conrelid
		JOIN pg_namespace n ON n.oid=r.relnamespace
		WHERE n.nspname=current_schema()
		  AND r.relname='task_start_overs'
		  AND c.contype='u'
		  AND pg_get_constraintdef(c.oid) LIKE '%(workspace_id, task_id)%'`).Scan(&name); err != nil {
		t.Fatal(err)
	}
	if name != "task_start_overs_workspace_id_task_id_key" {
		t.Fatalf("constraint name=%s", name)
	}
}

// A start over records its automatic subscriptions in its own transaction,
// each under a savepoint (component-operator-notifications invariant 17).
// The server rejects the participation write on the original task, as a
// trigger raises it there. That write is logged, its savepoint rolls back,
// and the successor's creator subscription that follows still commits with
// the successor (invariant 11; DEC-163(4)).
func TestTaskStartOverSubscriptionFailureIsIsolatedIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 0)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "restart-subscriptions")
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: "restart-subscriptions", Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.BootstrapIdentity(ctx, config.FirstOperatorIdentity{OrganizationName: "Restart", Email: "restart@example.test", DisplayName: "Restart"}, "restart-subscriptions-token"); err != nil {
		t.Fatal(err)
	}
	owner, err := st.VerifyPersonalAccessToken(ctx, "restart-subscriptions-token")
	if err != nil {
		t.Fatal(err)
	}
	old := core.Task{ID: core.NewTaskID(), Workspace: "restart-subscriptions", Title: "Subscriptions", Body: "Restart subscriptions", Repo: "conveyor", BaseBranch: "main", State: core.TaskRunning}
	old.Branch = "conveyor/task-" + old.ID
	if err := st.CreateTask(ctx, old); err != nil {
		t.Fatal(err)
	}
	ddl := fmt.Sprintf(`CREATE FUNCTION subscription_failure() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.task_id = '%s' THEN RAISE EXCEPTION 'subscription injected failure'; END IF; RETURN NEW; END $$; CREATE TRIGGER subscription_failure BEFORE INSERT ON task_subscriptions FOR EACH ROW EXECUTE FUNCTION subscription_failure()`, old.ID)
	if _, err := st.pool.Exec(ctx, ddl); err != nil {
		t.Fatal(err)
	}
	serverLog := &lockedBuffer{}
	previousLog := log.Writer()
	log.SetOutput(serverLog)
	defer log.SetOutput(previousLog)
	personCtx := store.WithActor(ctx, store.Actor{ID: store.UserActorID(owner.ID), Role: core.ActorHuman})
	callCtx, outcome := store.WithMutationOutcome(personCtx)
	result, err := taskops.New(st).StartOver(callCtx, core.TaskStartOverRequest{TaskID: old.ID, RequestID: "isolated", Reason: "retry"})
	if err != nil || !result.Created || !outcome.Committed() || !outcome.SubscriptionsRecorded() {
		t.Fatalf("start over err=%v created=%v committed=%v recorded=%v", err, result.Created, outcome.Committed(), outcome.SubscriptionsRecorded())
	}
	successor, err := st.GetTask(ctx, result.Successor.ID)
	if err != nil || successor.State != core.TaskQueued || successor.Supersedes != old.ID {
		t.Fatalf("successor=%+v err=%v", successor, err)
	}
	if _, found, err := st.GetTaskSubscription(ctx, old.Workspace, old.ID, owner.ID); err != nil || found {
		t.Fatalf("the rejected participation write left a row: found=%v err=%v", found, err)
	}
	row, found, err := st.GetTaskSubscription(ctx, old.Workspace, successor.ID, owner.ID)
	if err != nil || !found || row.State != store.TaskSubscriptionSubscribed {
		t.Fatalf("successor subscription=%+v found=%v err=%v", row, found, err)
	}
	logged := serverLog.String()
	if !strings.Contains(logged, "task subscription not recorded: the write failed. workspace=restart-subscriptions task="+old.ID) || strings.Contains(logged, "subscription injected failure") {
		t.Fatalf("server log=%q", logged)
	}
}

// A subscription write that waits on a row lock another transaction holds
// fails with a real lock timeout (55P03). The failure stays inside that
// write's savepoint: it is logged, the savepoint rolls back, and the start
// over commits in the same attempt with the successor's creator
// subscription. The original task's held row stays as it was
// (component-operator-notifications invariants 11 and 17; DEC-163(4)).
func TestTaskStartOverSubscriptionLockTimeoutStillCommitsIntegration(t *testing.T) {
	st := newIdentityIntegrationStore(t, 0)
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "restart-lock")
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: "restart-lock", Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.BootstrapIdentity(ctx, config.FirstOperatorIdentity{OrganizationName: "Restart", Email: "restart@example.test", DisplayName: "Restart"}, "restart-lock-token"); err != nil {
		t.Fatal(err)
	}
	owner, err := st.VerifyPersonalAccessToken(ctx, "restart-lock-token")
	if err != nil {
		t.Fatal(err)
	}
	old := core.Task{ID: core.NewTaskID(), Workspace: "restart-lock", Title: "Lock", Body: "Restart under a held subscription row", Repo: "conveyor", BaseBranch: "main", State: core.TaskRunning}
	old.Branch = "conveyor/task-" + old.ID
	if err := st.CreateTask(ctx, old); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetTaskSubscription(ctx, old.Workspace, old.ID, owner.ID, store.TaskSubscriptionUnsubscribed, time.Now()); err != nil {
		t.Fatal(err)
	}
	// The subscription write on the original task waits at most 200 ms for a
	// row lock, in its own transaction only.
	ddl := fmt.Sprintf(`CREATE FUNCTION subscription_lock_timeout() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.task_id = '%s' THEN PERFORM set_config('lock_timeout', '200ms', true); END IF; RETURN NEW; END $$; CREATE TRIGGER subscription_lock_timeout BEFORE INSERT ON task_subscriptions FOR EACH ROW EXECUTE FUNCTION subscription_lock_timeout()`, old.ID)
	if _, err := st.pool.Exec(ctx, ddl); err != nil {
		t.Fatal(err)
	}
	holder, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(context.Background()) //nolint:errcheck
	var held string
	if err := holder.QueryRow(ctx, `SELECT user_id FROM task_subscriptions WHERE workspace_id=$1 AND task_id=$2 AND user_id=$3 FOR UPDATE`, old.Workspace, old.ID, owner.ID).Scan(&held); err != nil {
		t.Fatal(err)
	}
	serverLog := &lockedBuffer{}
	previousLog := log.Writer()
	log.SetOutput(serverLog)
	defer log.SetOutput(previousLog)
	bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	personCtx := store.WithActor(bounded, store.Actor{ID: store.UserActorID(owner.ID), Role: core.ActorHuman})
	callCtx, outcome := store.WithMutationOutcome(personCtx)
	result, err := taskops.New(st).StartOver(callCtx, core.TaskStartOverRequest{TaskID: old.ID, RequestID: "lock-timeout", Reason: "retry"})
	if err != nil || !result.Created || !outcome.Committed() || !outcome.SubscriptionsRecorded() {
		t.Fatalf("start over err=%v created=%v committed=%v owned=%v", err, result.Created, outcome.Committed(), outcome.SubscriptionsRecorded())
	}
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	successor, err := st.GetTask(ctx, result.Successor.ID)
	if err != nil || successor.State != core.TaskQueued || successor.Supersedes != old.ID {
		t.Fatalf("successor=%+v err=%v", successor, err)
	}
	if row, found, err := st.GetTaskSubscription(ctx, old.Workspace, old.ID, owner.ID); err != nil || !found || row.State != store.TaskSubscriptionUnsubscribed {
		t.Fatalf("original task subscription=%+v found=%v err=%v", row, found, err)
	}
	if row, found, err := st.GetTaskSubscription(ctx, old.Workspace, successor.ID, owner.ID); err != nil || !found || row.State != store.TaskSubscriptionSubscribed {
		t.Fatalf("successor subscription=%+v found=%v err=%v", row, found, err)
	}
	logged := serverLog.String()
	if !strings.Contains(logged, "task subscription not recorded: the write failed. workspace=restart-lock task="+old.ID) || strings.Contains(logged, "ended its transaction") {
		t.Fatalf("server log=%q", logged)
	}
}
