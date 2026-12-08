package main

// The notification subsystem sends no statement while it waits for a digest
// deadline, and the scheduled notification_digest job runs within five
// seconds of its deadline on PostgreSQL, with the daemon's own service
// wiring and queue registration (req-operator-notifications AC-3.4;
// req-quiet-idle-runtime REQ-1, AC-2.4; component-operator-notifications
// invariant 10). CI runs it in the PostgreSQL integration tests' runtime
// shard; it skips when CONVEYOR_TEST_DATABASE_URL is unset.
//
// The idle evidence is read from the database: the store's connections carry
// one application_name, and pg_stat_activity, read through a separate admin
// connection, shows that no connection of the store started a statement in
// either idle window (the mechanism of the change-notice integration tests
// in internal/store/postgres). The count of notification store calls is kept
// beside it.

import (
	"context"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/notifications"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/backend"
)

// countingNotificationStore counts every store call the notification
// service makes.
type countingNotificationStore struct {
	store.Backend
	calls atomic.Int64
}

func (c *countingNotificationStore) GetNotificationPreferences(ctx context.Context, userID string) (store.NotificationPreferences, error) {
	c.calls.Add(1)
	return c.Backend.GetNotificationPreferences(ctx, userID)
}
func (c *countingNotificationStore) InsertNotificationDigestEntry(ctx context.Context, entry store.NotificationDigestEntry) (bool, error) {
	c.calls.Add(1)
	return c.Backend.InsertNotificationDigestEntry(ctx, entry)
}
func (c *countingNotificationStore) ListDueNotificationDigestEntries(ctx context.Context, userID string, now time.Time) ([]store.NotificationDigestEntry, error) {
	c.calls.Add(1)
	return c.Backend.ListDueNotificationDigestEntries(ctx, userID, now)
}
func (c *countingNotificationStore) MarkNotificationDigestEntriesDelivered(ctx context.Context, userID string, ids []string, at time.Time) ([]string, error) {
	c.calls.Add(1)
	return c.Backend.MarkNotificationDigestEntriesDelivered(ctx, userID, ids, at)
}
func (c *countingNotificationStore) ListNotificationRecipients(ctx context.Context, workspaceID string) ([]store.NotificationRecipient, error) {
	c.calls.Add(1)
	return c.Backend.ListNotificationRecipients(ctx, workspaceID)
}
func (c *countingNotificationStore) GetCallerIdentity(ctx context.Context, userID, workspaceID string) (core.CallerIdentity, error) {
	c.calls.Add(1)
	return c.Backend.GetCallerIdentity(ctx, userID, workspaceID)
}
func (c *countingNotificationStore) GetWorkspace(ctx context.Context, id string) (core.Workspace, error) {
	c.calls.Add(1)
	return c.Backend.GetWorkspace(ctx, id)
}

func TestNotificationDigestQuietIdleIntegration(t *testing.T) {
	raw := durableStartupDatabase(t, "postgres")
	system := store.WithActor(t.Context(), store.SystemActor())
	application := "notifyidle" + strings.ReplaceAll(core.NewTaskID(), "-", "")
	storeURL, err := url.Parse(raw)
	if err != nil {
		t.Fatal("parse the database URL failed")
	}
	query := storeURL.Query()
	query.Set("application_name", application)
	storeURL.RawQuery = query.Encode()
	st, err := backend.Open(system, config.Database{Backend: "postgres", URL: storeURL.String()})
	if err != nil {
		t.Fatal("open the store failed")
	}
	defer st.Close()
	admin, err := pgxpool.New(t.Context(), raw)
	if err != nil {
		t.Fatal("open the admin connection failed")
	}
	defer admin.Close()
	const workspace = "notify"
	ctx := store.WithWorkspace(system, workspace)
	if _, err = st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "app", URL: "https://example.test/app", Base: "main"}}}); err != nil {
		t.Fatal("bootstrap the workspace failed")
	}
	if _, err = st.BootstrapIdentity(system, config.FirstOperatorIdentity{OrganizationName: "Notify", Email: "owner@example.test", DisplayName: "Owner"}, "notify-bootstrap"); err != nil {
		t.Fatal("bootstrap the owner failed")
	}
	owner, err := st.VerifyPersonalAccessToken(system, "notify-bootstrap")
	if err != nil {
		t.Fatal("verify the owner failed")
	}
	ownerCtx := store.WithActor(store.WithCredential(t.Context(), core.AuthenticatedCredential{ID: "bootstrap", OwnerUserID: owner.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}), store.Actor{ID: store.UserActorID(owner.ID), Role: core.ActorUser})
	if caller, callerErr := st.GetCallerIdentity(ownerCtx, owner.ID, workspace); callerErr != nil || caller.Role != core.WorkspaceRoleOperator {
		if _, err = st.GrantWorkspaceRole(ownerCtx, owner.Email, workspace, core.WorkspaceRoleOperator); err != nil {
			t.Fatal("grant the owner a role failed")
		}
	}

	// The daemon's own wiring, with every notification store call counted.
	counted := &countingNotificationStore{Backend: st}
	service := newNotificationService(st, true, "", nil)
	service.Store, service.Identities = counted, counted
	d := &dispatch.Dispatcher{Notifications: service}
	var digest *queue.Registration
	for _, registration := range d.Registrations(&dispatch.ShutdownMarker{}) {
		if registration.Kind == "notification_digest" {
			digest = &registration
		}
	}
	if digest == nil {
		t.Fatal("no notification_digest registration")
	}
	runtime := logqueue.NewRuntime(st.Log(), logqueue.Options{
		Workspaces: []string{workspace}, WorkerID: "notify-test", Changes: st.Changes(), Deadlines: dispatch.StoreDeadlines(st),
		Logf: func(string, ...any) {},
	})
	runtime.Register(*digest)
	startFrom := databaseNow(t, admin)
	if err = runtime.Start(context.Background()); err != nil {
		t.Fatal("start the runtime failed")
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = runtime.StopAndCancel(stopCtx)
	})

	// Idle with no digest entry: no connection of the store starts a
	// statement, and the notification service makes no call. The window
	// opens once the runtime's startup reads are over, as the database
	// itself shows them (awaitQuiet), not after a fixed wait (CodeRabbit
	// thread on this file).
	idleFrom := awaitQuiet(t, admin, application, startFrom)
	time.Sleep(2 * time.Second)
	if got := statementsSince(t, admin, application, idleFrom); got != 0 {
		t.Fatalf("the idle store started %d statements with no digest pending, want 0", got)
	}
	if got := counted.calls.Load(); got != 0 {
		t.Fatalf("idle notification service made %d store calls, want 0", got)
	}

	// One entry and its scheduled job, due in four seconds.
	now := time.Now().UTC()
	due := now.Add(4 * time.Second).Truncate(time.Microsecond)
	entry := store.NotificationDigestEntry{ID: "nde_idle_integration", UserID: owner.ID, WorkspaceID: workspace, Category: notifications.CategoryCompletions,
		SourceEventKey: workspace + ":" + notifications.TaskEventKey("t1", notifications.ReasonMerged, "event-1"), SubjectType: notifications.SubjectTask, SubjectID: "t1",
		Title: "Merged task", Summary: "The task merged.", TargetPath: notifications.TaskPath(workspace, "t1"), CreatedAt: now, DeliverAfter: due}
	if inserted, insertErr := st.InsertNotificationDigestEntry(ctx, entry); insertErr != nil || !inserted {
		t.Fatal("insert the digest entry failed")
	}
	args := queue.NotificationDigestArgs{WorkspaceID: workspace, UserID: owner.ID, WindowKey: "integration@" + due.Format(time.RFC3339Nano), DeliverAfter: due}
	enqueueFrom := databaseNow(t, admin)
	if inserted, enqueueErr := logqueue.EnqueueAt(ctx, st.Log(), workspace, args.Kind(), args.UniqueKey(), args, 5, now, due); enqueueErr != nil || !inserted {
		t.Fatal("schedule the digest job failed")
	}

	// From the end of the enqueue's own catch-up until shortly before the
	// deadline, no connection of the store starts a statement and the
	// service makes no call. The catch-up is over when the deadline alarm
	// targets the job's time, which shows the job was folded, and the
	// store's connections have gone quiet since the enqueue, which shows no
	// further tail read of that catch-up is still to come (awaitQuiet).
	caughtUp := time.Now().Add(3 * time.Second)
	for {
		if target, armed := runtime.AlarmTarget(workspace); armed && target.Sub(due).Abs() < time.Millisecond {
			break
		}
		if time.Now().After(caughtUp) {
			t.Fatal("the runtime's alarm did not target the scheduled digest job")
		}
		time.Sleep(10 * time.Millisecond)
	}
	waitFrom := awaitQuiet(t, admin, application, enqueueFrom)

	time.Sleep(time.Until(due.Add(-300 * time.Millisecond)))
	if got := statementsSince(t, admin, application, waitFrom); got != 0 {
		t.Fatalf("the store started %d statements while the digest waited, want 0", got)
	}
	if got := counted.calls.Load(); got != 0 {
		t.Fatalf("the notification service made %d store calls before the deadline, want 0", got)
	}

	// The flush runs within five seconds of the deadline and marks the entry.
	stream := logqueue.StreamFor(args.Kind(), args.UniqueKey())
	for {
		job, loadErr := logqueue.Load(ctx, st.Log(), workspace, stream)
		if loadErr == nil && job.State == logqueue.StateCompleted {
			break
		}
		if time.Now().After(due.Add(5 * time.Second)) {
			t.Fatalf("the digest job did not complete within 5 seconds of its deadline")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if counted.calls.Load() == 0 {
		t.Fatal("the digest job made no store call")
	}
	if left, listErr := st.ListDueNotificationDigestEntries(ctx, owner.ID, time.Now().Add(time.Hour)); listErr != nil || len(left) != 0 {
		t.Fatalf("pending entries after the flush = %d, want 0", len(left))
	}
	email, err := logqueue.Load(ctx, st.Log(), workspace, logqueue.StreamFor("email_send", "digest:"+owner.ID+":"+args.WindowKey))
	if err != nil || email.Generation == 0 {
		t.Fatal("the flush queued no digest email")
	}
}

// databaseNow is the database's clock, read through the admin connection.
func databaseNow(t *testing.T, admin *pgxpool.Pool) time.Time {
	t.Helper()
	var now time.Time
	if err := admin.QueryRow(t.Context(), `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatal("read the database clock failed")
	}
	return now
}

// awaitQuiet is the barrier before an idle window, observed in the database
// itself: it waits until at least one statement of the store's connections
// started after since, then until those connections show no statement in
// flight and no newer statement start across quietReads consecutive reads
// quietEvery apart, and returns the database clock at that point. It polls
// within a bound and never waits a fixed time for work to finish. A runtime
// that kept polling more often than the quiet span would never reach the
// barrier, so the test fails at the bound; one that polls less often reaches
// it and is caught by the window that follows. So the barrier cannot hide a
// poll that the window would otherwise see.
func awaitQuiet(t *testing.T, admin *pgxpool.Pool, application string, since time.Time) time.Time {
	t.Helper()
	const (
		quietReads = 5
		quietEvery = 100 * time.Millisecond
	)
	bound := time.Now().Add(10 * time.Second)
	var last time.Time
	stable := 0
	for {
		var active int
		var latest *time.Time
		if err := admin.QueryRow(t.Context(), `SELECT count(*) FILTER (WHERE state = 'active'), max(query_start)
			FROM pg_stat_activity WHERE left(application_name, length($1)) = $1`, application).Scan(&active, &latest); err != nil {
			t.Fatal("read pg_stat_activity failed")
		}
		switch {
		case latest == nil || !latest.After(since) || active > 0 || !latest.Equal(last):
			stable = 0
		default:
			stable++
		}
		if latest != nil {
			last = *latest
		}
		if stable >= quietReads {
			return databaseNow(t, admin)
		}
		if time.Now().After(bound) {
			t.Fatal("the store's connections did not go quiet")
		}
		time.Sleep(quietEvery)
	}
}

// statementsSince counts the store's connections, by application_name, that
// started a statement after since. It first requires that the store holds at
// least one connection, so a filter that matches nothing cannot pass.
func statementsSince(t *testing.T, admin *pgxpool.Pool, application string, since time.Time) int {
	t.Helper()
	var connections, started int
	if err := admin.QueryRow(t.Context(), `SELECT count(*), count(*) FILTER (WHERE query_start > $2)
		FROM pg_stat_activity WHERE left(application_name, length($1)) = $1`, application, since).Scan(&connections, &started); err != nil {
		t.Fatal("read pg_stat_activity failed")
	}
	if connections == 0 {
		t.Fatal("pg_stat_activity shows no connection of the store")
	}
	return started
}
