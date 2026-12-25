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
			st := newInstalledIdentityStore(t, 0)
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
	st := newInstalledIdentityStore(t, 0)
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
	st := newInstalledIdentityStore(t, 0)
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

// pgStartOverFixture bootstraps a person and a running task in its own
// workspace.
type pgStartOverFixture struct {
	st     *Store
	ctx    context.Context
	ws     string
	person string
	old    core.Task
}

func newPGStartOverFixture(t *testing.T, ws string) pgStartOverFixture {
	t.Helper()
	return newPGStartOverFixtureOn(t, newIdentityIntegrationStore(t, 0), ws)
}

// newPGStartOverFixtureOn builds the fixture on st. A test that adds a fault
// trigger passes a store with a schema of its own.
func newPGStartOverFixtureOn(t *testing.T, st *Store, ws string) pgStartOverFixture {
	t.Helper()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), ws)
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: ws, Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.BootstrapIdentity(ctx, config.FirstOperatorIdentity{OrganizationName: "Restart", Email: "restart@example.test", DisplayName: "Restart"}, ws+"-token"); err != nil {
		t.Fatal(err)
	}
	owner, err := st.VerifyPersonalAccessToken(ctx, ws+"-token")
	if err != nil {
		t.Fatal(err)
	}
	old := core.Task{ID: core.NewTaskID(), Workspace: ws, Title: "Restart", Body: "Restart subscriptions", Repo: "conveyor", BaseBranch: "main", State: core.TaskRunning}
	old.Branch = "conveyor/task-" + old.ID
	if err := st.CreateTask(ctx, old); err != nil {
		t.Fatal(err)
	}
	return pgStartOverFixture{st: st, ctx: ctx, ws: ws, person: owner.ID, old: old}
}

func (f pgStartOverFixture) personCtx(ctx context.Context) context.Context {
	return store.WithActor(ctx, store.Actor{ID: store.UserActorID(f.person), Role: core.ActorHuman})
}

func (f pgStartOverFixture) state(t *testing.T, taskID string) string {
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

func (f pgStartOverFixture) startOver(t *testing.T, ctx context.Context, requestID string) core.TaskStartOverResult {
	t.Helper()
	callCtx, outcome := store.WithMutationOutcome(f.personCtx(ctx))
	result, err := taskops.New(f.st).StartOver(callCtx, core.TaskStartOverRequest{TaskID: f.old.ID, RequestID: requestID, Reason: "retry"})
	if err != nil || !result.Created || !outcome.Committed() || !outcome.SubscriptionsRecorded() {
		t.Fatalf("start over err=%v created=%v committed=%v recorded=%v", err, result.Created, outcome.Committed(), outcome.SubscriptionsRecorded())
	}
	successor, err := f.st.GetTask(f.ctx, result.Successor.ID)
	if err != nil || successor.State != core.TaskQueued || successor.Supersedes != f.old.ID {
		t.Fatalf("successor=%+v err=%v", successor, err)
	}
	return result
}

// The person has no row on the original task. Inside the participation
// insert, a trigger waits for an advisory lock that another session holds.
// The wait ends at the finite lock_timeout set inside the attempt's
// savepoint with a real lock timeout (55P03). The savepoint rolls back alone
// and the failure is logged. The start over commits in the same attempt with
// the successor's creator subscription (component-operator-notifications
// invariants 11 and 17; DEC-163(4); plan v2 step 5). Without that timeout the
// wait would outlast the test's bound.
func TestTaskStartOverSubscriptionLockTimeoutStillCommitsIntegration(t *testing.T) {
	f := newPGStartOverFixtureOn(t, newInstalledIdentityStore(t, 0), "restart-lock")
	const lockKey = 274274
	ddl := fmt.Sprintf(`CREATE FUNCTION subscription_lock_wait() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.task_id = '%s' THEN PERFORM pg_advisory_xact_lock(%d); END IF; RETURN NEW; END $$; CREATE TRIGGER subscription_lock_wait BEFORE INSERT ON task_subscriptions FOR EACH ROW EXECUTE FUNCTION subscription_lock_wait()`, f.old.ID, lockKey)
	if _, err := f.st.pool.Exec(f.ctx, ddl); err != nil {
		t.Fatal(err)
	}
	holder, err := f.st.pool.Acquire(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()
	if _, err := holder.Exec(f.ctx, `SELECT pg_advisory_lock($1)`, lockKey); err != nil {
		t.Fatal(err)
	}
	defer holder.Exec(context.Background(), `SELECT pg_advisory_unlock($1)`, lockKey) //nolint:errcheck
	serverLog := &lockedBuffer{}
	previousLog := log.Writer()
	log.SetOutput(serverLog)
	defer log.SetOutput(previousLog)
	bounded, cancel := context.WithTimeout(f.ctx, 30*time.Second)
	defer cancel()
	result := f.startOver(t, bounded, "lock-timeout")
	logged := serverLog.String()
	if !strings.Contains(logged, "task subscription not recorded: the write failed. workspace=restart-lock task="+f.old.ID) || strings.Contains(logged, "ended its transaction") {
		t.Fatalf("server log=%q", logged)
	}
	if got := f.state(t, result.Successor.ID); got != store.TaskSubscriptionSubscribed {
		t.Fatalf("successor subscription=%q", got)
	}
	if got := f.state(t, f.old.ID); got != "" {
		t.Fatalf("the timed-out participation left %q", got)
	}
}

// Another transaction holds the person's existing row on the original task,
// subscribed or unsubscribed. Participation reads the key without a lock and
// skips the row, so it neither waits for the lock (no lock-timeout failure
// is logged) nor changes the row (plan v2 step 5).
func TestTaskStartOverSkipsALockedExistingRowIntegration(t *testing.T) {
	for _, existing := range []string{store.TaskSubscriptionUnsubscribed, store.TaskSubscriptionSubscribed} {
		t.Run(existing, func(t *testing.T) {
			f := newPGStartOverFixture(t, "restart-held")
			before, err := f.st.SetTaskSubscription(f.ctx, f.ws, f.old.ID, f.person, existing, time.Now().Add(-time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			holder, err := f.st.pool.Begin(f.ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer holder.Rollback(context.Background()) //nolint:errcheck
			var held string
			if err := holder.QueryRow(f.ctx, `SELECT user_id FROM task_subscriptions WHERE workspace_id=$1 AND task_id=$2 AND user_id=$3 FOR UPDATE`, f.ws, f.old.ID, f.person).Scan(&held); err != nil {
				t.Fatal(err)
			}
			serverLog := &lockedBuffer{}
			previousLog := log.Writer()
			log.SetOutput(serverLog)
			defer log.SetOutput(previousLog)
			result := f.startOver(t, f.ctx, "held-"+existing)
			if logged := serverLog.String(); strings.Contains(logged, "task subscription not recorded") {
				t.Fatalf("participation waited on or failed at the held row: %q", logged)
			}
			if err := holder.Rollback(f.ctx); err != nil {
				t.Fatal(err)
			}
			after, found, err := f.st.GetTaskSubscription(f.ctx, f.ws, f.old.ID, f.person)
			if err != nil || !found || after.State != before.State || !after.UpdatedAt.Equal(before.UpdatedAt) {
				t.Fatalf("existing row changed: before=%+v after=%+v found=%v err=%v", before, after, found, err)
			}
			if got := f.state(t, result.Successor.ID); got != store.TaskSubscriptionSubscribed {
				t.Fatalf("successor subscription=%q", got)
			}
		})
	}
}

// Participation found no row and is about to insert when another writer
// commits the person's opt-out on that key. The insert leaves that row as it
// is (plan v2 step 5). During a start over this race cannot happen on
// PostgreSQL: the other writer's foreign-key check needs a share lock on the
// task row that the start over holds FOR UPDATE, so the writer either
// commits first, and the unlocked read skips its row, or waits until the
// start over commits. The writer's attempt therefore runs here in its own
// transaction, which holds no task row lock.
func TestTaskStartOverParticipationKeepsAConcurrentOptOutIntegration(t *testing.T) {
	f := newPGStartOverFixture(t, "restart-race")
	optedOut := false
	ctx := store.WithTaskStartOverFault(f.ctx, func(step string) error {
		if step != store.TaskStartOverSubscriptionInsertStep || optedOut {
			return nil
		}
		optedOut = true
		_, err := f.st.SetTaskSubscription(f.ctx, f.ws, f.old.ID, f.person, store.TaskSubscriptionUnsubscribed, time.Now())
		return err
	})
	tx, err := f.st.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	write := store.TaskSubscriptionWrite{WorkspaceID: f.ws, TaskID: f.old.ID, UserID: f.person}
	if err := recordTaskSubscriptionsTx(ctx, tx, []store.TaskSubscriptionWrite{write}, time.Now()); err != nil {
		_ = tx.Rollback(f.ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	if !optedOut {
		t.Fatal("participation did not reach its insert")
	}
	if got := f.state(t, f.old.ID); got != store.TaskSubscriptionUnsubscribed {
		t.Fatalf("the concurrent opt-out became %q", got)
	}
}

// Assignment keeps its override inside the savepoint: an assignment write
// turns an unsubscribed row into subscribed, while a participation write on
// the same row leaves it unsubscribed (req-operator-notifications AC-5.3,
// AC-5.4; plan v2 step 5).
func TestTaskStartOverAssignmentStillOverridesAnOptOutIntegration(t *testing.T) {
	f := newPGStartOverFixture(t, "restart-assign")
	if _, err := f.st.SetTaskSubscription(f.ctx, f.ws, f.old.ID, f.person, store.TaskSubscriptionUnsubscribed, time.Now()); err != nil {
		t.Fatal(err)
	}
	write := store.TaskSubscriptionWrite{WorkspaceID: f.ws, TaskID: f.old.ID, UserID: f.person}
	for _, step := range []struct {
		override bool
		want     string
	}{{false, store.TaskSubscriptionUnsubscribed}, {true, store.TaskSubscriptionSubscribed}} {
		tx, err := f.st.pool.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		write.Override = step.override
		if err := recordTaskSubscriptionsTx(f.ctx, tx, []store.TaskSubscriptionWrite{write}, time.Now()); err != nil {
			_ = tx.Rollback(f.ctx)
			t.Fatal(err)
		}
		if err := tx.Commit(f.ctx); err != nil {
			t.Fatal(err)
		}
		if got := f.state(t, f.old.ID); got != step.want {
			t.Fatalf("override=%v: state=%q, want %q", step.override, got, step.want)
		}
	}
}
