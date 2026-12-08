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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/jobindex"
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
	// The runtime reads the store only through its log, the log's job
	// index, its deadline source, and the handlers it runs. The log and the
	// deadline source are observed, so the test sees each of the runtime's
	// own reads start and return (CodeRabbit thread on this file; fifth
	// review, finding 2). The handler's store is the counted one above.
	observer := &runtimeObserver{}
	reader, ok := jobindex.ReaderOf(st.Log())
	if !ok {
		t.Fatal("the store's log keeps no job index")
	}
	runtime := logqueue.NewRuntime(&observedLog{Store: st.Log(), reader: reader, observer: observer}, logqueue.Options{
		Workspaces: []string{workspace}, WorkerID: "notify-test", Changes: st.Changes(), Deadlines: observer.deadlines(dispatch.StoreDeadlines(st)),
		Logf: func(string, ...any) {},
	})
	runtime.Register(*digest)
	started := time.Now()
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
	// opens when startup is observed to be over: the catch-up's tail read
	// returned its final, short batch, which follows the job index load, and
	// the deadline alarm's first deadline read returned. The baseline is
	// taken with no read of the runtime in flight and none started while it
	// was taken (settled).
	idleFrom, idleCalls := observer.settled(t, admin, "startup", func(o *runtimeObserver) bool {
		return o.finalTailAfter(started) && o.deadlineReads > 0
	})
	time.Sleep(2 * time.Second)
	if got := statementsSince(t, admin, application, idleFrom); got != 0 {
		t.Fatalf("the idle store started %d statements with no digest pending, want 0", got)
	}
	if got := observer.calls() - idleCalls; got != 0 {
		t.Fatalf("the idle runtime started %d reads with no digest pending, want 0", got)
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
	if inserted, enqueueErr := logqueue.EnqueueAt(ctx, st.Log(), workspace, args.Kind(), args.UniqueKey(), args, 5, now, due); enqueueErr != nil || !inserted {
		t.Fatal("schedule the digest job failed")
	}
	// The enqueued job's last event, read by the test, so the barrier can
	// wait for the catch-up that reached its log position, not for a read
	// that merely started after a clock reading.
	stream := logqueue.StreamFor(args.Kind(), args.UniqueKey())
	jobEvents, err := st.Log().Read(ctx, workspace, stream, 0, 0)
	if err != nil || len(jobEvents) == 0 {
		t.Fatal("read the enqueued job's events failed")
	}
	enqueuedAt := jobEvents[len(jobEvents)-1].Position

	// From the end of the enqueue's own catch-up until shortly before the
	// deadline, no connection of the store starts a statement and the
	// service makes no call. The catch-up is observed to be over when a tail
	// read that reached the enqueued event's log position returned its
	// final, short batch, and the alarm targets the job's time, which shows
	// the job was folded (CodeRabbit thread on this file: tie the barrier
	// to the event's position, not to a time taken after the enqueue).
	// The baseline is settled as above, and the window up to 300 ms before
	// the deadline must still be at least one second long, so a window that
	// already ran out fails instead of passing.
	waitFrom, waitCalls := observer.settled(t, admin, "the enqueue's catch-up", func(o *runtimeObserver) bool {
		target, armed := runtime.AlarmTarget(workspace)
		return o.finalTailReached(enqueuedAt) && armed && target.Sub(due).Abs() < time.Millisecond
	})
	window := time.Until(due.Add(-300 * time.Millisecond))
	if window < time.Second {
		t.Fatalf("the window before the deadline is %s after the catch-up, want at least 1s", window)
	}
	time.Sleep(window)
	if got := statementsSince(t, admin, application, waitFrom); got != 0 {
		t.Fatalf("the store started %d statements while the digest waited, want 0", got)
	}
	if got := counted.calls.Load(); got != 0 {
		t.Fatalf("the notification service made %d store calls before the deadline, want 0", got)
	}
	if got := observer.calls() - waitCalls; got != 0 {
		t.Fatalf("the runtime started %d reads while the digest waited, want 0", got)
	}

	// The flush runs within five seconds of the deadline and marks the entry.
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

// runtimeObserver records the runtime's own reads and writes of the store:
// how many started, how many are in flight, when each tail read that
// returned a final batch started, and how many deadline reads returned.
type runtimeObserver struct {
	mu            sync.Mutex
	started       int64
	inFlight      int
	finalTails    []time.Time
	finalReached  []eventlog.Position
	deadlineReads int
}

func (o *runtimeObserver) begin() time.Time {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.started++
	o.inFlight++
	return time.Now()
}

func (o *runtimeObserver) end() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.inFlight--
}

func (o *runtimeObserver) calls() int64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.started
}

// finalTailAfter reports whether a tail read that started after at has
// returned a final batch. The caller holds o.mu.
func (o *runtimeObserver) finalTailAfter(at time.Time) bool {
	for _, start := range o.finalTails {
		if start.After(at) {
			return true
		}
	}
	return false
}

// finalTailReached reports whether a tail read returned a final batch that
// reached position: its last event, or its starting point for an empty
// batch, is at or past it. The caller holds o.mu.
func (o *runtimeObserver) finalTailReached(position eventlog.Position) bool {
	for _, reached := range o.finalReached {
		if reached >= position {
			return true
		}
	}
	return false
}

func (o *runtimeObserver) deadlines(source logqueue.DeadlineSource) logqueue.DeadlineSource {
	return func(ctx context.Context, workspace string, after time.Time) (time.Time, bool, error) {
		o.begin()
		defer func() {
			o.mu.Lock()
			o.deadlineReads++
			o.mu.Unlock()
			o.end()
		}()
		return source(ctx, workspace, after)
	}
}

// settled waits, within a bound, until ready holds with no read of the
// runtime in flight. It then takes the database clock as the baseline and
// checks that no read of the runtime started while it was taken, so no
// statement of the runtime can fall between the observation and the
// baseline. It returns the baseline and the runtime's read count at it.
func (o *runtimeObserver) settled(t *testing.T, admin *pgxpool.Pool, what string, ready func(*runtimeObserver) bool) (time.Time, int64) {
	t.Helper()
	bound := time.Now().Add(10 * time.Second)
	for {
		o.mu.Lock()
		done, before := ready(o) && o.inFlight == 0, o.started
		o.mu.Unlock()
		if done {
			base := databaseNow(t, admin)
			o.mu.Lock()
			still := o.started == before && o.inFlight == 0
			o.mu.Unlock()
			if still {
				return base, before
			}
		}
		if time.Now().After(bound) {
			t.Fatalf("%s was not observed to finish", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// observedLog is the store's log as the runtime sees it, with each call
// recorded by the observer. It forwards the job index, which the runtime
// finds by type (jobindex.ReaderOf).
type observedLog struct {
	eventlog.Store
	reader   jobindex.Reader
	observer *runtimeObserver
}

func (l *observedLog) Append(ctx context.Context, workspace string, stream eventlog.StreamID, expected eventlog.Version, events []eventlog.NewEvent) (eventlog.Version, error) {
	l.observer.begin()
	defer l.observer.end()
	return l.Store.Append(ctx, workspace, stream, expected, events)
}

func (l *observedLog) Read(ctx context.Context, workspace string, stream eventlog.StreamID, after eventlog.Version, limit int) ([]eventlog.Event, error) {
	l.observer.begin()
	defer l.observer.end()
	return l.Store.Read(ctx, workspace, stream, after, limit)
}

func (l *observedLog) Head(ctx context.Context, workspace string, stream eventlog.StreamID) (eventlog.Version, error) {
	l.observer.begin()
	defer l.observer.end()
	return l.Store.Head(ctx, workspace, stream)
}

// Tail records the start and the reached log position of each read that
// returns a final batch, one shorter than its limit: the catch-up stops
// after it.
func (l *observedLog) Tail(ctx context.Context, workspace string, after eventlog.Position, limit int) ([]eventlog.Event, error) {
	start := l.observer.begin()
	defer l.observer.end()
	events, err := l.Store.Tail(ctx, workspace, after, limit)
	if err == nil && (limit == 0 || len(events) < limit) {
		reached := after
		if len(events) > 0 {
			reached = events[len(events)-1].Position
		}
		l.observer.mu.Lock()
		l.observer.finalTails = append(l.observer.finalTails, start)
		l.observer.finalReached = append(l.observer.finalReached, reached)
		l.observer.mu.Unlock()
	}
	return events, err
}

func (l *observedLog) UnfinishedJobs(ctx context.Context, workspace string) (eventlog.Position, []jobindex.Row, error) {
	l.observer.begin()
	defer l.observer.end()
	return l.reader.UnfinishedJobs(ctx, workspace)
}

func (l *observedLog) JobIndexRow(ctx context.Context, workspace string, stream eventlog.StreamID) (jobindex.Row, bool, error) {
	l.observer.begin()
	defer l.observer.end()
	return l.reader.JobIndexRow(ctx, workspace, stream)
}

func (l *observedLog) ReadGeneration(ctx context.Context, workspace string, stream eventlog.StreamID, version eventlog.Version) ([]eventlog.Event, error) {
	l.observer.begin()
	defer l.observer.end()
	return l.reader.ReadGeneration(ctx, workspace, stream, version)
}

func (l *observedLog) RepairJobIndex(ctx context.Context, workspace string) (int, error) {
	l.observer.begin()
	defer l.observer.end()
	return l.reader.RepairJobIndex(ctx, workspace)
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
