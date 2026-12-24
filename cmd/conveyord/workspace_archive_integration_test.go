package main

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/queue/logqueue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/backend"
)

// openArchiveStore opens one server's own store over the shared database. The
// application name marks its connections.
func openArchiveStore(t *testing.T, raw, application string) store.Backend {
	t.Helper()
	address, err := url.Parse(raw)
	if err != nil {
		t.Fatal("parse the database URL failed")
	}
	query := address.Query()
	query.Set("application_name", application)
	address.RawQuery = query.Encode()
	ctx := store.WithActor(context.Background(), store.SystemActor())
	st, err := backend.Open(ctx, config.Database{Backend: "postgres", URL: address.String()})
	if err != nil {
		t.Fatal("open the store failed")
	}
	t.Cleanup(st.Close)
	if !st.EnablePeers(ctx) {
		t.Fatal("the store does not notify other servers")
	}
	return st
}

// Two servers share one database. The second one stops and starts a workspace
// that the first one archives and restores, and it hears of it only through
// the database's notification.
func TestArchivePeerIntegration(t *testing.T) {
	raw := durableStartupDatabase(t, "postgres")
	first := newLifecycleRig(t, rigOptions{st: openArchiveStore(t, raw, "archive-first"), seed: true})
	peer := newLifecycleRig(t, rigOptions{st: openArchiveStore(t, raw, "archive-peer"), holdJobs: true})
	first.awaitRunning()
	peer.awaitRunning()
	first.approvedTask("alpha", "alpha-task")
	peer.trace.clear()

	first.archive("alpha", "alpha")
	reached(t, "the second server stays active", func() bool { return slices.Contains(peer.trace.of("alpha"), "drop") })
	peer.awaitStopped()
	first.awaitStopped()
	first.enqueue("alpha", "waiting")
	first.enqueue("live", "control")
	// Either server can take the live job. Neither has a loop for the other.
	select {
	case job := <-first.jobs:
		if !strings.HasPrefix(job, "live ") {
			t.Fatalf("job %s runs during the archive", job)
		}
	case job := <-peer.jobs:
		if !strings.HasPrefix(job, "live ") {
			t.Fatalf("job %s runs during the archive", job)
		}
	case <-time.After(lifecycleLimit):
		t.Fatal("the live job did not run")
	}
	if got := first.jobKinds("alpha", "waiting"); got != "enqueued" {
		t.Fatalf("the archived workspace's job has the events %s, want it queued", got)
	}
	requireSteps(t, "the peer during the archive", peer.trace.of("alpha"), "drop")

	peer.trace.clear()
	first.restore("alpha")
	peer.awaitRunning()
	first.awaitRunning()
	requireSteps(t, "the peer after the restore", peer.trace.of("alpha"), resumeSteps...)
	requireSteps(t, "the peer's other workspace", peer.trace.of("live"))
	select {
	case <-first.jobs:
	case <-peer.jobs:
		peer.hold <- struct{}{}
	case <-time.After(lifecycleLimit):
		t.Fatal("the waiting job did not run after the restore")
	}
	reached(t, "the waiting job does not finish", func() bool { return strings.HasSuffix(first.jobKinds("alpha", "waiting"), "completed") })
	if got := first.jobKinds("alpha", "waiting"); got != "enqueued,claimed,completed" {
		t.Fatalf("the waiting job has the events %s, want one claim by one server", got)
	}
}

// Once the drain of an archive is over, the server's connections start no
// statement at a former deadline, for a notice, or at a tick of the issue
// intake. The same statement counter sees the live workspace's reads first.
func TestArchiveIdleIntegration(t *testing.T) {
	raw := durableStartupDatabase(t, "postgres")
	application := "archiveidle" + strings.ReplaceAll(core.NewTaskID(), "-", "")
	r := newLifecycleRig(t, rigOptions{st: openArchiveStore(t, raw, application), seed: true})
	admin, err := pgxpool.New(t.Context(), raw)
	if err != nil {
		t.Fatal("open the admin connection failed")
	}
	defer admin.Close()
	r.awaitRunning()
	r.archive("live", "Live")
	reached(t, "the other workspace still runs", func() bool {
		r.lifecycle.mu.Lock()
		defer r.lifecycle.mu.Unlock()
		return r.lifecycle.runs["live"] == nil && r.lifecycle.ending["live"] == nil
	})
	ticks, polled := make(chan time.Time), make(chan string, 16)
	startIssueIntakePoll(r.ctx, time.Minute, r.lifecycle.polled, r.lifecycle.pollIssues(func(ctx context.Context) {
		workspace, _ := store.WorkspaceFromContext(ctx)
		polled <- workspace
	}), func(time.Duration) (<-chan time.Time, func()) { return ticks, func() {} }, t.Logf)
	received(t, "the first poll", polled)
	wake := func() {
		t.Helper()
		for _, kind := range []changes.Kind{changes.Job, changes.Deadline, changes.Task} {
			r.hub.Publish(changes.Notice{Workspace: "alpha", Kind: kind})
		}
		// The second tick is taken only after the first tick's pass ended.
		ticks <- time.Now()
		ticks <- time.Now()
	}
	since := databaseNow(t, admin)
	wake()
	received(t, "the live poll", polled)
	received(t, "the second live poll", polled)
	if got := statementsSince(t, admin, application, since); got == 0 {
		t.Fatal("the statement counter sees no read of the live workspace")
	}

	// A job of the archived workspace falls due soon, which is its next
	// deadline here. It lies beyond the pause that the alarm keeps after the
	// pass that the wake caused.
	due := time.Now().UTC().Add(2 * logqueue.AlarmSpacing)
	if inserted, err := logqueue.EnqueueAt(r.ctx, r.st.Log(), "alpha", "demo", "due", map[string]string{"key": "due"}, 3, time.Now().UTC(), due); err != nil || !inserted {
		t.Fatalf("schedule a job: inserted=%t err=%v", inserted, err)
	}
	reached(t, "the live alarm does not wait for the job", func() bool {
		target, armed := r.runtime.AlarmTarget("alpha")
		return armed && target.Sub(due).Abs() < time.Millisecond
	})
	r.archive("alpha", "alpha")
	r.awaitStopped()
	// The server hears its own notifications again, in the order of their
	// commits. Once it hears this one, it has heard those of the archive.
	marker := r.hub.Subscribe("marker", changes.Workspace)
	defer marker.Close()
	if _, err := admin.Exec(t.Context(), `SELECT pg_notify('conveyor_changes', $1)`, changes.Notice{Workspace: "marker", Kind: changes.Workspace}.Payload()); err != nil {
		t.Fatal("notify the server failed")
	}
	received(t, "the marker", marker.C())
	var before, reads int64
	reached(t, "the drain does not settle", func() bool {
		if !r.watched() {
			return false
		}
		// The database clock is read between two looks at the watcher, so no
		// read of an earlier notice falls after it.
		reads = r.reads.Load()
		since, before = r.observer.settled(t, admin, "the drain", func(*runtimeObserver) bool { return true })
		return r.watched() && r.reads.Load() == reads
	})
	wake()
	reached(t, "the former deadline does not pass", func() bool { return time.Now().After(due.Add(100 * time.Millisecond)) })
	wake()
	if got := statementsSince(t, admin, application, since); got != 0 {
		t.Fatalf("the server started statements on %d connections after the drain, want none", got)
	}
	if queueReads, stateReads := r.observer.calls()-before, r.reads.Load()-reads; queueReads != 0 || stateReads != 0 || len(polled) != 0 || len(r.jobs) != 0 {
		t.Fatalf("after the drain: queue reads=%d state reads=%d polls=%d jobs=%d, want none", queueReads, stateReads, len(polled), len(r.jobs))
	}
	if got := r.jobKinds("alpha", "due"); got != "enqueued" {
		t.Fatalf("the due job has the events %s, want it queued", got)
	}
}

// The real server starts beside an archived default workspace whose settings
// do not load, runs none of its work, and refuses to restore it until they do.
func TestArchiveDaemonIntegration(t *testing.T) {
	raw := durableStartupDatabase(t, "postgres")
	cfgPath := filepath.Join(t.TempDir(), "conveyor.yaml")
	requireStartupWrite(t, cfgPath, []byte(durableStartupConfig("postgres", "startup")))
	ctx := store.WithActor(t.Context(), store.SystemActor())
	st, err := backend.Open(ctx, config.Database{Backend: "postgres", URL: raw})
	if err != nil {
		t.Fatal("open the store failed")
	}
	defer st.Close()
	admin, err := pgxpool.New(t.Context(), raw)
	if err != nil {
		t.Fatal("open the admin connection failed")
	}
	defer admin.Close()
	// Mail is off, so a digest job ends without a send. It shows only whether
	// the server runs the workspace's queue.
	enqueue := func(workspace, window string) {
		t.Helper()
		args := queue.NotificationDigestArgs{WorkspaceID: workspace, UserID: "nobody", WindowKey: window}
		if inserted, err := logqueue.Enqueue(ctx, st.Log(), workspace, args.Kind(), args.UniqueKey(), args, 3, time.Now().UTC()); err != nil || !inserted {
			t.Fatalf("enqueue in %s: inserted=%t err=%v", workspace, inserted, err)
		}
	}
	state := func(workspace, window string) logqueue.State {
		t.Helper()
		args := queue.NotificationDigestArgs{WorkspaceID: workspace, UserID: "nobody", WindowKey: window}
		job, err := logqueue.Load(ctx, st.Log(), workspace, logqueue.StreamFor(args.Kind(), args.UniqueKey()))
		if err != nil {
			t.Fatal(err)
		}
		return job.State
	}
	completes := func(what, workspace, window string) {
		t.Helper()
		reached(t, what, func() bool { return state(workspace, window) == logqueue.StateCompleted })
	}

	enqueue("startup", "before")
	daemon := startDurableDaemon(t, raw, cfgPath, 60*time.Second)
	completes("the live default workspace runs no job", "startup", "before")
	if code, body := daemon.post(t, "/v1/workspaces", durableStartupToken, `{"id":"live","name":"Live","document":{"repos":[]}}`); code != http.StatusCreated {
		t.Fatalf("create: status=%d body=%s", code, body)
	}
	if code, body := daemon.post(t, "/v1/workspaces/startup/archive", durableStartupToken, `{"name":"startup"}`); code != http.StatusOK {
		t.Fatalf("archive: status=%d body=%s", code, body)
	}
	daemon.stop(t)

	settings := durableScalar(t, "postgres", raw, "SELECT config_yaml FROM workspaces WHERE id='startup'")
	setSettings := func(value string) {
		t.Helper()
		if _, err := admin.Exec(ctx, `UPDATE workspaces SET config_yaml=$1 WHERE id='startup'`, value); err != nil {
			t.Fatal("write the settings failed")
		}
	}
	setSettings("workspace: [unreadable")
	enqueue("startup", "during")
	enqueue("live", "during")
	daemon = startDurableDaemon(t, raw, cfgPath, 60*time.Second)
	completes("the live workspace runs no job beside the archived one", "live", "during")
	code, body := daemon.post(t, "/v1/archived-workspaces/startup/restore", durableStartupToken, "")
	if code != http.StatusConflict || !strings.Contains(body, `"workspace_settings_not_loaded"`) || strings.Contains(body, "unreadable") {
		t.Fatalf("restore with unreadable settings: status=%d body=%s, want 409", code, body)
	}
	if archived, err := st.WorkspaceArchived(ctx, "startup"); err != nil || !archived {
		t.Fatalf("after the refusal archived=%t err=%v, want still archived", archived, err)
	}
	if got := state("startup", "during"); got != logqueue.StateAvailable {
		t.Fatalf("the archived workspace's job is %s, want it waiting", got)
	}
	setSettings(settings)
	if code, body := daemon.post(t, "/v1/archived-workspaces/startup/restore", durableStartupToken, ""); code != http.StatusOK {
		t.Fatalf("restore: status=%d body=%s", code, body)
	}
	completes("the restored workspace does not run its waiting job", "startup", "during")
	if code, body := daemon.post(t, "/v1/workspaces/startup/archive", durableStartupToken, `{"name":"startup"}`); code != http.StatusOK {
		t.Fatalf("second archive: status=%d body=%s", code, body)
	}
	reached(t, "the running server does not stop the archived workspace", func() bool {
		written, err := os.ReadFile(daemon.logPath)
		return err == nil && strings.Contains(string(written), "stopped queue scheduling for workspace startup")
	})
	logs := string(daemon.stop(t))
	for _, line := range []string{`workspace "startup" is archived; the server starts without it`, `msg="workspace not restored: its settings do not load on this server" workspace=startup`} {
		if !strings.Contains(logs, line) {
			t.Fatalf("the server log lacks %q: %s", line, logs)
		}
	}
}

// The cases of TestArchiveIssueFinish on both databases, which refuse the write
// of a cancelled poll. The name puts the test into the SingleStore command shard
// of CI, beside the start-up cases.
func TestConveyordDurableStartupIntegrationIssueIntake(t *testing.T) {
	for _, name := range []string{"postgres", "singlestore"} {
		t.Run(name, func(t *testing.T) {
			ctx := store.WithActor(context.Background(), store.SystemActor())
			st, err := backend.Open(ctx, config.Database{Backend: name, URL: durableStartupDatabase(t, name)})
			if err != nil {
				t.Fatal("open the store failed")
			}
			t.Cleanup(st.Close)
			seed := true
			testArchiveIssueFinish(t, func(*testing.T) rigOptions {
				options := rigOptions{st: st, seed: seed}
				seed = false
				return options
			})
		})
	}
}
