package singlestore

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestLifecycleCorrectionClaimIntegration: a run that does not see a committed
// correction waits for exactly that event through the correction's claim row.
// It writes no duplicate once the event shows, and when the event never shows
// it ends as retryable and rolls back what it wrote.
func TestLifecycleCorrectionClaimIntegration(t *testing.T) {
	st := integrationStore(t)
	ctx, ws, task := seedClaimTask(t, st, "correction-claim")
	ctx = store.WithActor(ctx, store.SystemActor("startup-check"))
	badEdge := func(rank int64) core.Event {
		return core.Event{ID: rank, TaskID: task.ID, Kind: "task.state_changed", At: time.Now().UTC().Add(time.Duration(rank) * time.Microsecond),
			Payload: core.JSONPayload(map[string]any{"from": core.TaskClaiming, "to": core.TaskClaiming})}
	}
	corrections := func() []int64 {
		t.Helper()
		rows, err := st.db.QueryContext(ctx, `SELECT id FROM events_columnstore WHERE workspace_id=? AND kind=? ORDER BY id`, ws, store.TaskHistoryCorrected)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return ids
	}
	// Each bad event records a wrong source and an absent edge.
	singlestoreSeedEvents(t, st, ctx, 0, []core.Event{badEdge(1)})
	if written, err := st.RecordLifecycleHistoryCorrections(ctx); err != nil || written != 2 {
		t.Fatalf("written=%d err=%v, want 2", written, err)
	}
	stored := corrections()
	if len(stored) != 2 {
		t.Fatalf("corrections=%v, want 2", stored)
	}

	hidden := hideEvent(t, st, ws, stored[1])
	waitCtx, obs := observeClaimedRecordWait(ctx)
	type outcome struct {
		written int
		err     error
	}
	done := make(chan outcome, 1)
	go func(ctx context.Context) {
		written, err := st.RecordLifecycleHistoryCorrections(ctx)
		done <- outcome{written, err}
	}(waitCtx)
	awaitClaimWait(t, obs)
	select {
	case got := <-done:
		t.Fatalf("the run ended before the claimed correction was visible: %+v", got)
	default:
	}
	hidden.restore(t, st)
	if got := <-done; got.err != nil || got.written != 0 {
		t.Fatalf("after the correction showed, the run returned %+v, want 0 written", got)
	}
	if got := corrections(); len(got) != 2 || got[0] != stored[0] || got[1] != stored[1] {
		t.Fatalf("corrections=%v, want %v", got, stored)
	}

	// A new violation sorts before the hidden one, so the run has already
	// written its corrections when the wait gives up.
	shortClaimWait(t)
	hidden = hideEvent(t, st, ws, stored[1])
	earlier := badEdge(1)
	earlier.At = earlier.At.Add(-time.Hour)
	singlestoreSeedEvents(t, st, ctx, 0, []core.Event{earlier})
	waitCtx, obs = observeClaimedRecordWait(ctx)
	if written, err := st.RecordLifecycleHistoryCorrections(waitCtx); written != 0 || !errors.Is(err, store.ErrRetryable) {
		t.Fatalf("written=%d err=%v, want ErrRetryable", written, err)
	}
	awaitClaimWait(t, obs)
	if got := corrections(); len(got) != 1 || got[0] != stored[0] {
		t.Fatalf("a run that gave up left corrections %v, want only %d", got, stored[0])
	}
	hidden.restore(t, st)
	written, err := st.RecordLifecycleHistoryCorrections(ctx)
	if err != nil || written == 0 {
		t.Fatalf("written=%d err=%v, want the earlier event's corrections", written, err)
	}
	if got := corrections(); len(got) != 2+written {
		t.Fatalf("corrections=%v, want %d", got, 2+written)
	}
	runAuditTailIntegration(t, st)
}

func auditTailMove(taskID string, from, to core.TaskState) core.Event {
	return core.Event{TaskID: taskID, Kind: "task.state_changed", At: time.Now().UTC(), Payload: core.JSONPayload(map[string]any{"from": from, "to": to})}
}

func auditTailAppend(t *testing.T, st *Store, ctx context.Context, event core.Event) {
	t.Helper()
	if err := st.AppendEvent(ctx, event); err != nil {
		t.Fatal(err)
	}
}

func auditTailStart(t *testing.T, st *Store, ctx context.Context, want int) map[store.LifecycleAuditStep][]int {
	t.Helper()
	steps := map[store.LifecycleAuditStep][]int{}
	written, err := store.ResumeLifecycleHistoryCorrections(ctx, st, store.LifecycleAuditOptions{Observe: func(step store.LifecycleAuditStep, rows int) { steps[step] = append(steps[step], rows) }})
	if err != nil || written != want {
		t.Fatalf("the start wrote %d corrections, err=%v, want %d; steps=%v", written, err, want, steps)
	}
	return steps
}

func auditTailInt(t *testing.T, st *Store, query string, args ...any) (n int64) {
	t.Helper()
	if err := st.db.QueryRowContext(t.Context(), query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// auditTailMark is the stored progress of a workspace.
func auditTailMark(t *testing.T, st *Store, workspace string) string {
	t.Helper()
	var progress string
	if err := st.db.QueryRowContext(t.Context(), `SELECT progress FROM lifecycle_audit_heads WHERE workspace_id=?`, workspace).Scan(&progress); err != nil {
		t.Fatal(err)
	}
	return progress
}

// auditTailTask adds a running task to the workspace.
func auditTailTask(t *testing.T, st *Store, ctx context.Context, ws string) string {
	t.Helper()
	id := core.NewTaskID()
	if err := st.CreateTask(ctx, core.Task{ID: id, Workspace: ws, Repo: "repo", BaseBranch: "main", Branch: "conveyor/task-" + id, State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	return id
}

// auditTailHold writes a bad edge in a transaction that stays open.
func auditTailHold(t *testing.T, st *Store, ctx context.Context, taskID string) (*sql.Tx, int64) {
	t.Helper()
	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	st.beginNotices(tx)
	t.Cleanup(func() {
		_ = tx.Rollback()
		finishNotices(tx, false)
	})
	id, err := insertEventWithID(ctx, tx, auditTailMove(taskID, core.TaskRunning, core.TaskClaiming))
	if err != nil {
		t.Fatal(err)
	}
	return tx, id
}

// awaitAuditTailBlocked returns once the server lists a statement of the
// pattern as waiting for another transaction, and fails when it ended first.
func awaitAuditTailBlocked(t *testing.T, st *Store, pattern string, done <-chan error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	for {
		select {
		case err := <-done:
			t.Fatalf("the statement %q ended without a wait: err=%v", pattern, err)
		default:
		}
		var waiting int
		if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.MV_BLOCKED_QUERIES WHERE BLOCKING_ID IS NOT NULL AND QUERY_TEXT LIKE ?`, pattern).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			return
		}
	}
}

func runAuditTailIntegration(t *testing.T, st *Store) {
	workspace := func(t *testing.T) (context.Context, string, core.Task) {
		t.Helper()
		ctx, ws, task := seedClaimTask(t, st, "audit-tail")
		ctx = store.WithActor(ctx, store.SystemActor("startup-check"))
		auditTailStart(t, st, ctx, 0)
		return ctx, ws, task
	}
	hiddenFrom := func(t *testing.T, id int64) {
		t.Helper()
		if n := auditTailInt(t, st, `SELECT COUNT(*) FROM events_columnstore WHERE id=?`, id); n != 0 {
			t.Fatalf("event %d is visible, so the case proves nothing", id)
		}
	}
	// queries returns the statements and rows that the check's label received
	// since the last call.
	queries := func() (uint64, uint64) {
		for _, total := range st.reads.Drain(1 << 20).Top {
			if total.Label == "RecordLifecycleHistoryCorrections" {
				return total.Queries, total.Rows
			}
		}
		return 0, 0
	}

	t.Run("AuditTailIdle", func(t *testing.T) {
		ctx, ws, task := workspace(t)
		auditTailAppend(t, st, ctx, auditTailMove(task.ID, core.TaskMerged, core.TaskRunning))
		auditTailStart(t, st, ctx, 2)
		mark := auditTailMark(t, st, ws)
		queries()
		if steps := auditTailStart(t, st, ctx, 0); len(steps) != 2 {
			t.Fatalf("a start with nothing new took the steps %v", steps)
		}
		// The workspace lock, the mark and the two counters.
		if sent, rows := queries(); rows != 4 {
			t.Fatalf("a start with nothing new sent %d statements and received %d rows, want 4 rows", sent, rows)
		}
		if after := auditTailMark(t, st, ws); after != mark {
			t.Fatalf("a start with nothing new changed the mark %s to %s", mark, after)
		}
	})

	// The first check of thousands of events sends the same statements as the
	// check of a few, and only one of them reads the history in order.
	t.Run("AuditTailCost", func(t *testing.T) {
		counts := map[int]uint64{}
		for _, events := range []int{8, 4000} {
			ctx, ws, task := seedClaimTask(t, st, "audit-tail-cost")
			ctx = store.WithActor(ctx, store.SystemActor("startup-check"))
			at := time.Now().UTC()
			for from := 0; from < events; from += 1000 {
				var rows []string
				var args []any
				for i := from; i < min(from+1000, events); i++ {
					payload := `{"from":"running","to":"queued","command":"stage.advance"}`
					if i%2 == 1 {
						payload = `{"from":"queued","to":"running","command":"dispatch.start"}`
					}
					rows = append(rows, `(?,'task.state_changed','fixture','system',?,?,?,?)`)
					args = append(args, task.ID, payload, at.Add(time.Duration(i+1)*time.Microsecond), ws, eventShardKey(task.ID))
				}
				if _, err := st.db.ExecContext(ctx, `INSERT INTO events_columnstore (task_id,kind,actor_id,actor_role,payload_json,at,workspace_id,event_shard_key) VALUES `+strings.Join(rows, ","), args...); err != nil {
					t.Fatal(err)
				}
			}
			change := auditTailMove(task.ID, core.TaskMerged, core.TaskRunning)
			change.At = change.At.Add(time.Minute)
			auditTailAppend(t, st, ctx, change)
			queries()
			steps := auditTailStart(t, st, ctx, 2)
			if read := steps[store.LifecycleAuditReadHistory]; len(read) != 1 || read[0] < events {
				t.Fatalf("the first check read the history in parts of %v events, want one part with at least %d", read, events)
			}
			sent, rows := queries()
			if rows < uint64(events) {
				t.Fatalf("the read account holds %d rows for a check of %d events, so it proves nothing", rows, events)
			}
			counts[events] = sent
		}
		if counts[8] != counts[4000] || counts[8] == 0 {
			t.Fatalf("statements of the first check by the size of the history=%v, want equal counts", counts)
		}
	})

	// A transaction takes a low event ID and commits after a higher one was
	// checked.
	t.Run("AuditTailHeld", func(t *testing.T) {
		for _, commits := range []bool{true, false} {
			ctx, _, task := workspace(t)
			tx, low := auditTailHold(t, st, ctx, task.ID)
			auditTailAppend(t, st, ctx, core.Event{TaskID: task.ID, Kind: "fixture.higher"})
			if highest := auditTailInt(t, st, `SELECT MAX(id) FROM events_columnstore WHERE workspace_id=?`, documentWorkspace(ctx)); highest <= low {
				t.Fatalf("the later event has the ID %d, want one above %d", highest, low)
			}
			hiddenFrom(t, low)
			if steps := auditTailStart(t, st, ctx, 0); len(steps[store.LifecycleAuditReadKeys]) != 1 || steps[store.LifecycleAuditReadMaxID] != nil {
				t.Fatalf("steps=%v, want only the higher event read", steps)
			}
			if steps := auditTailStart(t, st, ctx, 0); len(steps) != 2 {
				t.Fatalf("steps=%v, want the mark to cover the higher event", steps)
			}
			hiddenFrom(t, low)
			if !commits {
				if err := tx.Rollback(); err != nil {
					t.Fatal(err)
				}
				if steps := auditTailStart(t, st, ctx, 0); len(steps) != 2 {
					t.Fatalf("steps=%v after the rollback, want nothing new", steps)
				}
				continue
			}
			if err := commitTx(ctx, tx); err != nil {
				t.Fatal(err)
			}
			finishNotices(tx, true)
			if steps := auditTailStart(t, st, ctx, 1); steps[store.LifecycleAuditReadMaxID] == nil {
				t.Fatalf("steps=%v, want a full check for the event below the floor", steps)
			}
			if got := auditTailInt(t, st, `SELECT COUNT(*) FROM events_columnstore WHERE workspace_id=? AND kind=? AND JSON_EXTRACT_BIGINT(payload_json,'corrected_event_id')=?`, documentWorkspace(ctx), store.TaskHistoryCorrected, low); got != 1 {
				t.Fatalf("event %d has %d corrections, want 1", low, got)
			}
			auditTailStart(t, st, ctx, 0)
		}
	})

	// Commits prune old witnesses. A start after a prune still finds every new
	// event, because it counts events and not witnesses.
	t.Run("AuditTailPrune", func(t *testing.T) {
		ctx, ws, task := workspace(t)
		const events = 2*taskEventPruneCadence + 1
		for range events {
			auditTailAppend(t, st, ctx, core.Event{TaskID: task.ID, Kind: "fixture.prune"})
		}
		auditTailAppend(t, st, ctx, auditTailMove(task.ID, core.TaskRunning, core.TaskClaiming))
		if left := auditTailInt(t, st, `SELECT COUNT(*) FROM task_event_witnesses WHERE workspace_id=?`, ws); left >= events {
			t.Fatalf("%d witnesses are left after %d events, so nothing was pruned", left, events)
		}
		if steps := auditTailStart(t, st, ctx, 1); steps[store.LifecycleAuditReadMaxID] != nil || steps[store.LifecycleAuditReadKeys][0] != events+1 {
			t.Fatalf("steps=%v, want exactly the %d new events", steps, events+1)
		}
		auditTailStart(t, st, ctx, 0)
	})

	// The counters' partition commits before the event's partition. The start
	// that runs in between must not save progress that counts the event.
	t.Run("AuditTailVisibility", func(t *testing.T) {
		shortClaimWait(t)
		for _, marked := range []bool{true, false} {
			ctx, ws, task := seedClaimTask(t, st, "audit-tail-hidden")
			ctx = store.WithActor(ctx, store.SystemActor("startup-check"))
			mark := ""
			if marked {
				auditTailStart(t, st, ctx, 0)
				mark = auditTailMark(t, st, ws)
			}
			tx, id := auditTailHold(t, st, ctx, task.ID)
			value, _ := txBatches.Load(tx)
			held := value.(*txNoticeState)
			if err := st.withTx(ctx, func(first *sql.Tx) error {
				value, _ := txBatches.Load(first)
				state := value.(*txNoticeState)
				state.taskEvents, state.eventCounters, state.taskActivity = held.taskEvents, held.eventCounters, held.taskActivity
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			held.taskEvents, held.eventCounters, held.taskActivity = nil, nil, nil
			if highest := auditTailInt(t, st, `SELECT event_max_id FROM workspace_activity_revisions WHERE workspace_id=?`, ws); highest != id {
				t.Fatalf("the counter names event %d, want the hidden event %d", highest, id)
			}
			hiddenFrom(t, id)
			waitCtx, obs := observeClaimedRecordWait(ctx)
			written, err := store.ResumeLifecycleHistoryCorrections(waitCtx, st, store.LifecycleAuditOptions{})
			if written != 0 || !errors.Is(err, store.ErrRetryable) {
				t.Fatalf("written=%d err=%v, want the start to give up on the hidden event", written, err)
			}
			awaitClaimWait(t, obs)
			hiddenFrom(t, id)
			if marked && auditTailMark(t, st, ws) != mark {
				t.Fatal("the start saved progress while a counted event was hidden")
			}
			if n := auditTailInt(t, st, `SELECT COUNT(*) FROM lifecycle_audit_heads WHERE workspace_id=?`, ws); !marked && n != 0 {
				t.Fatal("the first start saved progress while a counted event was hidden")
			}
			// The row shows and no counter moves again.
			if err = commitTx(ctx, tx); err != nil {
				t.Fatal(err)
			}
			finishNotices(tx, true)
			if steps := auditTailStart(t, st, ctx, 1); marked != (steps[store.LifecycleAuditReadMaxID] == nil) {
				t.Fatalf("steps=%v with an earlier mark=%t", steps, marked)
			}
			auditTailStart(t, st, ctx, 0)
		}
	})

	// A writer holds its task row and commits through the counters while a
	// start writes a correction on the same task. Neither waits for the other
	// in the wrong order, so both finish.
	t.Run("AuditTailLocks", func(t *testing.T) {
		ctx, ws, task := workspace(t)
		auditTailAppend(t, st, ctx, auditTailMove(task.ID, core.TaskRunning, core.TaskClaiming))
		writer, err := st.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		st.beginNotices(writer)
		t.Cleanup(func() {
			_ = writer.Rollback()
			finishNotices(writer, false)
		})
		if err = insertEvent(ctx, writer, core.Event{TaskID: task.ID, Kind: "fixture.writer", At: time.Now().UTC().Add(time.Minute)}); err != nil {
			t.Fatal(err)
		}
		if err = flushTaskActivityMarkers(ctx, writer); err != nil {
			t.Fatal(err)
		}
		probing, stopProbe := context.WithCancel(ctx)
		defer stopProbe()
		probed := make(chan error, 1)
		go func() {
			_, err := st.db.ExecContext(probing, `UPDATE tasks SET last_event_id=last_event_id+0 WHERE workspace_id=? AND id=?`, ws, task.ID)
			probed <- err
		}()
		awaitAuditTailBlocked(t, st, "UPDATE tasks SET last_event_id=last_event_id+0%", probed)
		stopProbe()
		if err = <-probed; err == nil {
			t.Fatal("another writer changed the task row that the writer holds")
		}

		// The page stops with its counter locks held and the correction written.
		reached, release := make(chan struct{}), make(chan struct{})
		type outcome struct {
			written int
			err     error
		}
		started, wrote := make(chan outcome, 1), make(chan error, 1)
		go func() {
			appended, paused := false, false
			written, err := store.ResumeLifecycleHistoryCorrections(ctx, st, store.LifecycleAuditOptions{Observe: func(step store.LifecycleAuditStep, _ int) {
				appended = appended || step == store.LifecycleAuditAppend
				if appended && !paused && step == store.LifecycleAuditLockCounters {
					paused = true
					close(reached)
					<-release
				}
			}})
			started <- outcome{written, err}
		}()
		select {
		case <-reached:
		case got := <-started:
			t.Fatalf("the start ended before it locked the counters: %+v", got)
		}
		go func() { wrote <- commitTx(ctx, writer) }()
		awaitAuditTailBlocked(t, st, "UPDATE task_event_positions SET position=%", wrote)
		close(release)
		if got := <-started; got.err != nil || got.written != 1 {
			t.Fatalf("the start returned %+v, want one correction", got)
		}
		if err = <-wrote; err != nil {
			t.Fatalf("the writer did not commit beside the start: %v", err)
		}
		finishNotices(writer, true)
		auditTailStart(t, st, ctx, 0)
		if steps := auditTailStart(t, st, ctx, 0); len(steps) != 2 {
			t.Fatalf("steps=%v, want both commits covered", steps)
		}
	})

	// Another server commits an event during each try. A full check still keeps
	// its part, a comparison that moved counters spoil saves nothing, and the
	// start ends after a bounded number of tries.
	t.Run("AuditTailBusy", func(t *testing.T) {
		ctx, ws, task := seedClaimTask(t, st, "audit-tail-busy")
		ctx = store.WithActor(ctx, store.SystemActor("startup-check"))
		auditTailAppend(t, st, ctx, auditTailMove(task.ID, core.TaskRunning, core.TaskClaiming))
		saved, tries, commits := []string{}, 0, 0
		written, err := store.ResumeLifecycleHistoryCorrections(ctx, st, store.LifecycleAuditOptions{Observe: func(step store.LifecycleAuditStep, _ int) {
			switch step {
			case store.LifecycleAuditReadHead:
				tries++
				if commits > 0 {
					saved = append(saved, auditTailMark(t, st, ws))
				}
			case store.LifecycleAuditReadHistory:
				commits++
				auditTailAppend(t, st, ctx, core.Event{TaskID: task.ID, Kind: "fixture.busy"})
			}
		}})
		if written != 1 || !errors.Is(err, store.ErrRetryable) || commits != tries || tries < 3 || tries > 10 {
			t.Fatalf("written=%d err=%v commits=%d tries=%d, want the first part and then a bounded end", written, err, commits, tries)
		}
		for _, mark := range saved {
			if mark != saved[0] || mark != auditTailMark(t, st, ws) {
				t.Fatalf("marks=%q, want the first part's mark to stay", saved)
			}
		}
		auditTailStart(t, st, ctx, 0)
		if steps := auditTailStart(t, st, ctx, 0); len(steps) != 2 {
			t.Fatalf("steps=%v, want everything covered once the writes end", steps)
		}
	})

	// A counter that is lower than the mark, or gone, never proves that nothing
	// is new.
	t.Run("AuditTailCounter", func(t *testing.T) {
		for _, change := range []string{`UPDATE workspace_activity_revisions SET event_count=event_count-2 WHERE workspace_id=?`, `DELETE FROM workspace_activity_revisions WHERE workspace_id=?`} {
			ctx, ws, task := workspace(t)
			auditTailStart(t, st, ctx, 0)
			auditTailAppend(t, st, ctx, auditTailMove(task.ID, core.TaskRunning, core.TaskClaiming))
			if _, err := st.db.ExecContext(ctx, change, ws); err != nil {
				t.Fatal(err)
			}
			if steps := auditTailStart(t, st, ctx, 1); steps[store.LifecycleAuditReadMaxID] == nil || steps[store.LifecycleAuditReadKeys] != nil {
				t.Fatalf("steps=%v after %q, want a full check", steps, change)
			}
		}
	})

	// A stored state can be lost while the mark is good. The change is then not
	// judged as the first event of a new task or order.
	t.Run("AuditTailLostState", func(t *testing.T) {
		for _, c := range []struct {
			space       core.LifecycleSpace
			corrections int
		}{{core.TaskLifecycle, 1}, {core.WorkOrderLifecycle, 0}} {
			ctx, ws, task := workspace(t)
			job := task.ID + "-order"
			if err := st.CreateJob(ctx, core.Job{ID: job, TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}); err != nil {
				t.Fatal(err)
			}
			auditTailAppend(t, st, ctx, core.Event{TaskID: task.ID, JobID: job, Kind: "work_order.created", Payload: core.JSONPayload(map[string]any{"state": core.WorkOrderQueued})})
			auditTailStart(t, st, ctx, 0)
			mark := auditTailMark(t, st, ws)
			result, err := st.db.ExecContext(ctx, `DELETE FROM lifecycle_audit_states WHERE workspace_id=? AND space=?`, ws, string(c.space))
			if err != nil {
				t.Fatal(err)
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				t.Fatalf("%d states of %s lost err=%v, want 1", n, c.space, err)
			}
			if after := auditTailMark(t, st, ws); after != mark {
				t.Fatalf("the mark changed from %s to %s", mark, after)
			}
			change := core.Event{TaskID: task.ID, JobID: job, Kind: "work_order.claimed"}
			if c.space == core.TaskLifecycle {
				change = auditTailMove(task.ID, core.TaskQueued, core.TaskRunning)
			}
			auditTailAppend(t, st, ctx, change)
			steps := auditTailStart(t, st, ctx, c.corrections)
			if prior := steps[store.LifecycleAuditReadPrior]; len(prior) != 1 || prior[0] == 0 || steps[store.LifecycleAuditReadMaxID] == nil {
				t.Fatalf("a lost %s state took the steps %v, want its earlier events found and then a full check", c.space, steps)
			}
			events, err := st.ListEvents(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			want, got := map[store.LifecycleCorrectionKey]bool{}, map[store.LifecycleCorrectionKey]bool{}
			for _, pending := range store.PendingLifecycleCorrections(store.AuditLifecycleHistory(events), nil) {
				want[pending.Correction.Key()] = true
			}
			for _, event := range events {
				if event.Kind == store.TaskHistoryCorrected {
					key, err := store.DecodeLifecycleCorrectionKey(event.Payload)
					if err != nil {
						t.Fatal(err)
					}
					got[key] = true
				}
			}
			if len(want) != c.corrections || !maps.Equal(got, want) {
				t.Fatalf("corrected %v after a lost %s state, the full audit finds %v", got, c.space, want)
			}
			if steps := auditTailStart(t, st, ctx, 0); len(steps) != 2 {
				t.Fatalf("steps=%v, want the full check to cover everything", steps)
			}
		}
	})

	// One commit adds an event to the judged part of a full check and a later
	// event of the same task behind it, exactly between the count of that part
	// and the ordered read.
	t.Run("AuditTailJoined", func(t *testing.T) {
		ctx, ws, task := seedClaimTask(t, st, "audit-tail-joined")
		ctx = store.WithActor(ctx, store.SystemActor("startup-check"))
		joined, other := task.ID, auditTailTask(t, st, ctx, ws)
		base := time.Now().UTC().Truncate(time.Microsecond).Add(time.Minute)
		move := func(task string, second int, from, to core.TaskState) core.Event {
			event := auditTailMove(task, from, to)
			event.At = base.Add(time.Duration(second) * time.Second)
			return event
		}
		auditTailAppend(t, st, ctx, move(other, 10, core.TaskRunning, core.TaskQueued))
		held, err := st.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		st.beginNotices(held)
		t.Cleanup(func() {
			_ = held.Rollback()
			finishNotices(held, false)
		})
		var pair [2]int64
		for i, event := range []core.Event{move(joined, 5, core.TaskRunning, core.TaskQueued), move(joined, 20, core.TaskQueued, core.TaskRunning)} {
			if pair[i], err = insertEventWithID(ctx, held, event); err != nil {
				t.Fatal(err)
			}
		}
		// This event has a higher ID, so the pair lies below the check's floor.
		auditTailAppend(t, st, ctx, move(other, 30, core.TaskQueued, core.TaskRunning))
		visible := func() (n int64) {
			t.Helper()
			if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM events_columnstore WHERE id IN (?,?)`, pair[0], pair[1]).Scan(&n); err != nil {
				t.Error(err)
			}
			return n
		}
		var prefixes []int
		var steps []store.LifecycleAuditStep
		written, err := store.ResumeLifecycleHistoryCorrections(ctx, st, store.LifecycleAuditOptions{PartEvents: 3, Observe: func(step store.LifecycleAuditStep, rows int) {
			steps = append(steps, step)
			if step != store.LifecycleAuditReadPrefix {
				return
			}
			if prefixes = append(prefixes, rows); len(prefixes) == 1 {
				if n := visible(); n != 0 {
					t.Errorf("%d events of the pair are visible before their commit", n)
				}
				if err := commitTx(ctx, held); err != nil {
					t.Error(err)
				}
				finishNotices(held, true)
				if n := visible(); n != 2 {
					t.Errorf("%d events of the pair are visible after their commit, want 2", n)
				}
			}
		}})
		if err != nil || written != 0 {
			t.Fatalf("written=%d err=%v steps=%v, want no correction of a valid history", written, err, steps)
		}
		if want := []int{3, 4, 4}; len(prefixes) < 3 || !slices.Equal(prefixes[:3], want) {
			t.Fatalf("counts of the judged part=%v, want %v: before the read, after it, and at the next try", prefixes, want)
		}
		first := slices.Index(steps, store.LifecycleAuditReadPrefix)
		refused := []store.LifecycleAuditStep{store.LifecycleAuditReadPrefix, store.LifecycleAuditReadStates, store.LifecycleAuditReadRecorded, store.LifecycleAuditReadHistory, store.LifecycleAuditReadPrefix, store.LifecycleAuditReadHead}
		if !slices.Equal(steps[first:first+len(refused)], refused) {
			t.Fatalf("steps=%v, want the part to write nothing and to end with its second count", steps)
		}
		corrections := auditTailInt(t, st, `SELECT COUNT(*) FROM events_columnstore WHERE workspace_id=? AND kind=?`, ws, store.TaskHistoryCorrected)
		last := auditTailInt(t, st, `SELECT last_id FROM lifecycle_audit_states WHERE workspace_id=? AND entity=?`, ws, joined)
		if mark := auditTailMark(t, st, ws); corrections != 0 || last != pair[1] || !strings.Contains(mark, `"complete":true`) || !strings.Contains(mark, `"judged":6,`) {
			t.Fatalf("corrections=%d last event of the task=%d mark=%s, want none, %d and all 6 events judged", corrections, last, mark, pair[1])
		}
		if steps := auditTailStart(t, st, ctx, 0); len(steps) != 2 {
			t.Fatalf("steps=%v, want both events covered", steps)
		}
	})

	// The events of one order can lie on two tasks and so on two partitions. The
	// later one can show while the earlier one is still hidden, and then the
	// count of the judged part misses it. The start waits for such a commit
	// before it counts.
	t.Run("AuditTailJoinedHidden", func(t *testing.T) {
		shortClaimWait(t)
		ctx, ws, early := seedClaimTask(t, st, "audit-tail-joined")
		ctx = store.WithActor(ctx, store.SystemActor("startup-check"))
		late := auditTailTask(t, st, ctx, ws)
		base := time.Now().UTC().Truncate(time.Microsecond).Add(time.Minute)
		job := early.ID + "-order"
		if err := st.CreateJob(ctx, core.Job{ID: job, TaskID: early.ID, Stage: core.StageImplement, State: core.JobPending}); err != nil {
			t.Fatal(err)
		}
		order := func(task string, second int, kind string, payload any) core.Event {
			return core.Event{TaskID: task, JobID: job, Kind: kind, At: base.Add(time.Duration(second) * time.Second), Payload: core.JSONPayload(payload)}
		}
		auditTailAppend(t, st, ctx, order(early.ID, 10, "work_order.created", map[string]any{"state": core.WorkOrderQueued}))
		write := func(event core.Event) (*sql.Tx, *txNoticeState, int64) {
			t.Helper()
			tx, err := st.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			st.beginNotices(tx)
			t.Cleanup(func() {
				_ = tx.Rollback()
				finishNotices(tx, false)
			})
			id, err := insertEventWithID(ctx, tx, event)
			if err != nil {
				t.Fatal(err)
			}
			value, _ := txBatches.Load(tx)
			return tx, value.(*txNoticeState), id
		}
		// The two rows stand for one commit. The one on the second task shows
		// with the counters of both, and the first task's partition lags.
		firstTx, first, firstID := write(order(early.ID, 12, "work_order.claimed", map[string]any{}))
		secondTx, second, _ := write(order(late, 20, "work_order.released", map[string]any{}))
		second.taskEvents[ws] = append(second.taskEvents[ws], first.taskEvents[ws]...)
		counted := second.eventCounters[ws]
		counted.count += first.eventCounters[ws].count
		second.eventCounters[ws] = counted
		first.taskEvents, first.eventCounters, first.taskActivity = nil, nil, nil
		for second, move := range map[int]core.Event{13: auditTailMove(early.ID, core.TaskRunning, core.TaskQueued), 30: auditTailMove(early.ID, core.TaskQueued, core.TaskRunning)} {
			move.At = base.Add(time.Duration(second) * time.Second)
			auditTailAppend(t, st, ctx, move)
		}

		waitCtx, obs := observeClaimedRecordWait(ctx)
		prefixes := 0
		written, err := store.ResumeLifecycleHistoryCorrections(waitCtx, st, store.LifecycleAuditOptions{PartEvents: 4, Observe: func(step store.LifecycleAuditStep, rows int) {
			if step != store.LifecycleAuditReadPrefix {
				return
			}
			if prefixes++; prefixes == 1 {
				if err := commitTx(ctx, secondTx); err != nil {
					t.Error(err)
				}
				finishNotices(secondTx, true)
			}
		}})
		if written != 0 || !errors.Is(err, store.ErrRetryable) || prefixes == 0 {
			t.Fatalf("written=%d err=%v counts=%d, want the part refused while an event is hidden", written, err, prefixes)
		}
		awaitClaimWait(t, obs)
		hiddenFrom(t, firstID)
		corrections := func() int64 {
			t.Helper()
			return auditTailInt(t, st, `SELECT COUNT(*) FROM events_columnstore WHERE workspace_id=? AND kind=?`, ws, store.TaskHistoryCorrected)
		}
		if n := corrections(); n != 0 || !strings.Contains(auditTailMark(t, st, ws), `"judged":4,`) {
			t.Fatalf("corrections=%d mark=%s, want none and the first part's mark", n, auditTailMark(t, st, ws))
		}
		if err = commitTx(ctx, firstTx); err != nil {
			t.Fatal(err)
		}
		finishNotices(firstTx, true)
		if steps := auditTailStart(t, st, ctx, 0); steps[store.LifecycleAuditReadMaxID] == nil || corrections() != 0 {
			t.Fatalf("steps=%v corrections=%d, want a new full check that finds nothing wrong", steps, corrections())
		}
		if steps := auditTailStart(t, st, ctx, 0); len(steps) != 2 {
			t.Fatalf("steps=%v, want both events covered", steps)
		}
	})

	// An insert that passes every counter is an import. No start can see it
	// until the operator clears the mark, as the operations guide says.
	t.Run("AuditTailImport", func(t *testing.T) {
		ctx, ws, task := workspace(t)
		singlestoreSeedEvents(t, st, ctx, 0, []core.Event{{ID: 1, TaskID: task.ID, Kind: "task.state_changed", At: time.Now().UTC(),
			Payload: core.JSONPayload(map[string]any{"from": core.TaskRunning, "to": core.TaskClaiming})}})
		if steps := auditTailStart(t, st, ctx, 0); len(steps) != 2 {
			t.Fatalf("steps=%v, want the uncounted event unseen", steps)
		}
		if _, err := st.db.ExecContext(ctx, `DELETE FROM lifecycle_audit_heads WHERE workspace_id=?`, ws); err != nil {
			t.Fatal(err)
		}
		auditTailStart(t, st, ctx, 1)

		// A counter that moves without an event leads to the whole history.
		if err := bumpActivityEventCounter(ctx, st.db, ws, 1, 0); err != nil {
			t.Fatal(err)
		}
		if steps := auditTailStart(t, st, ctx, 0); steps[store.LifecycleAuditReadMaxID] == nil {
			t.Fatalf("steps=%v, want a full check", steps)
		}
		if steps := auditTailStart(t, st, ctx, 0); len(steps) != 2 {
			t.Fatalf("steps=%v, want the full check to cover the counter", steps)
		}
	})
}
