package singlestore

// SingleStore claimed records and identifier claims (component-persistence,
// SingleStore claimed records and Ledgers; task 261101-187e02). A commit that
// spans partitions can release a lock row before the predecessor's other rows
// are visible. These tests stand for that window by removing a committed row
// directly, so the next holder finds the claim but not the record.

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// hiddenEvent is an events row a test removed to stand for a predecessor's
// committed event that is not yet visible on its partition.
type hiddenEvent struct {
	id                       int64
	workspace, shard         string
	taskID, jobID            sql.NullString
	kind, actorID, actorRole string
	payload                  []byte
	at                       time.Time
}

func hideEvent(t *testing.T, st *Store, workspace string, id int64) hiddenEvent {
	t.Helper()
	h := hiddenEvent{id: id, workspace: workspace}
	err := st.db.QueryRowContext(t.Context(), `SELECT event_shard_key,task_id,job_id,kind,actor_id,actor_role,payload_json,at FROM events_columnstore WHERE workspace_id=? AND id=?`, workspace, id).
		Scan(&h.shard, &h.taskID, &h.jobID, &h.kind, &h.actorID, &h.actorRole, &h.payload, &h.at)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = st.db.ExecContext(t.Context(), `DELETE FROM events_columnstore WHERE workspace_id=? AND id=?`, workspace, id); err != nil {
		t.Fatal(err)
	}
	return h
}

// restore inserts the hidden row again with its original identity.
func (h hiddenEvent) restore(t *testing.T, st *Store) {
	t.Helper()
	if _, err := st.db.ExecContext(t.Context(), `INSERT INTO events_columnstore (id,event_shard_key,task_id,job_id,kind,actor_id,actor_role,payload_json,at,workspace_id) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		h.id, h.shard, h.taskID, h.jobID, h.kind, h.actorID, h.actorRole, h.payload, h.at, h.workspace); err != nil {
		t.Fatal(err)
	}
}

// awaitClaimWait blocks until an observed command found its claimed record
// missing. The bound only guards a broken test; the signal is the event.
func awaitClaimWait(t *testing.T, obs *claimedRecordWaitObserver) {
	t.Helper()
	select {
	case <-obs.waits:
	case <-time.After(time.Minute):
		t.Fatal("the command never waited for its claimed record")
	}
}

// claimHolder reads the holder recorded on key's lock row.
func claimHolder(t *testing.T, st *Store, key string) string {
	t.Helper()
	var holder string
	if err := st.db.QueryRowContext(t.Context(), "SELECT holder FROM conveyor_locks WHERE `key`=?", lockRowKey(key)).Scan(&holder); err != nil {
		t.Fatal(err)
	}
	return holder
}

// nameClaim writes holder on key's lock row in its own transaction.
func nameClaim(t *testing.T, st *Store, ctx context.Context, key, holder string) {
	t.Helper()
	if err := st.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := claimKey(ctx, tx, key); err != nil {
			return err
		}
		return setClaim(ctx, tx, key, holder)
	}); err != nil {
		t.Fatal(err)
	}
}

// shortClaimWait bounds the claimed-record wait for one test.
func shortClaimWait(t *testing.T) {
	t.Helper()
	previous := claimedRecordWaitLimit
	claimedRecordWaitLimit = 200 * time.Millisecond
	t.Cleanup(func() { claimedRecordWaitLimit = previous })
}

func seedClaimTask(t *testing.T, st *Store, prefix string) (context.Context, string, core.Task) {
	t.Helper()
	ws := prefix + "-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), ws)
	if _, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: ws, Repos: []config.Repo{{Name: "repo", URL: "https://example.test/repo", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	id := core.NewTaskID()
	task := core.Task{ID: id, Workspace: ws, Repo: "repo", BaseBranch: "main", Branch: "conveyor/task-" + id, State: core.TaskRunning, NextStage: core.StageImplement, CreatedAt: time.Now().UTC()}
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	return ctx, ws, task
}

func TestClaimedRecordWaitsForUnseenRecordIntegration(t *testing.T) {
	st := integrationStore(t)
	ctx, ws, task := seedClaimTask(t, st, "claimed-wait")
	key := "claimed-record-test:" + ws + ":" + task.ID
	var appended claimedRecord
	if err := st.withTx(ctx, func(tx *sql.Tx) error {
		if _, _, err := awaitClaimedRecord(ctx, tx, key, ws, task.ID); err != nil {
			return err
		}
		if err := taskEvent(ctx, tx, core.Event{TaskID: task.ID, Kind: "claimed.record_test", Payload: core.JSONPayload(map[string]any{"n": 1})}); err != nil {
			return err
		}
		var err error
		if appended, err = lastInsertedRecord(ctx, tx, claimedEventsTable, ws, true); err != nil {
			return err
		}
		appended.Note = "note:with:colons"
		return recordClaimedRecord(ctx, tx, key, appended)
	}); err != nil {
		t.Fatal(err)
	}
	if got := claimHolder(t, st, key); got != appended.holder() {
		t.Fatalf("holder=%q, want %q", got, appended.holder())
	}
	hidden := hideEvent(t, st, ws, appended.ID)
	waitCtx, obs := observeClaimedRecordWait(ctx)
	type outcome struct {
		record claimedRecord
		found  bool
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		var o outcome
		o.err = st.withTx(waitCtx, func(tx *sql.Tx) error {
			var err error
			o.record, o.found, err = awaitClaimedRecord(waitCtx, tx, key, ws, task.ID)
			return err
		})
		done <- o
	}()
	awaitClaimWait(t, obs)
	select {
	case o := <-done:
		t.Fatalf("returned before the claimed record was visible: %+v", o)
	default:
	}
	hidden.restore(t, st)
	o := <-done
	if o.err != nil || !o.found || o.record != appended {
		t.Fatalf("after restore: record=%+v found=%v err=%v, want %+v", o.record, o.found, o.err, appended)
	}
}

func TestClaimedRecordTimesOutIntegration(t *testing.T) {
	st := integrationStore(t)
	shortClaimWait(t)
	ctx, ws, task := seedClaimTask(t, st, "claimed-timeout")
	missing := claimedRecord{Table: claimedEventsTable, ID: 1 << 60}
	before := countTaskEvents(t, st, ws, task.ID)

	t.Run("helper", func(t *testing.T) {
		key := "claimed-record-test:" + ws + ":" + task.ID
		nameClaim(t, st, ctx, key, missing.holder())
		err := st.withTx(ctx, func(tx *sql.Tx) error {
			_, _, err := awaitClaimedRecord(ctx, tx, key, ws, task.ID)
			return err
		})
		if !errors.Is(err, store.ErrRetryable) {
			t.Fatalf("err=%v, want ErrRetryable", err)
		}
	})
	t.Run("malformed holder", func(t *testing.T) {
		key := "claimed-record-malformed:" + ws + ":" + task.ID
		nameClaim(t, st, ctx, key, "workspace-holder")
		err := st.withTx(ctx, func(tx *sql.Tx) error {
			_, _, err := awaitClaimedRecord(ctx, tx, key, ws, task.ID)
			return err
		})
		if err == nil || !strings.Contains(err.Error(), "names no record") {
			t.Fatalf("err=%v, want a refused holder", err)
		}
	})
	// Each claimed decision consults its claim before it reads the history:
	// a claim naming a record that never appears stops it with ErrRetryable
	// and nothing written.
	t.Run("context observation", func(t *testing.T) {
		job := core.Job{ID: task.ID + "-implement-1", TaskID: task.ID, Stage: core.StageImplement, State: core.JobRunning}
		if err := st.CreateJob(ctx, job); err != nil {
			t.Fatal(err)
		}
		nameClaim(t, st, ctx, contextObservationClaimKey(ws, task.ID), missing.holder())
		_, err := taskops.ExecuteWorkOrder(ctx, st, task.ID, store.ContextObservationCommand, func(lease taskops.TaskLease) (core.ContextObservation, error) {
			return st.RecordInProcessContextObservation(ctx, lease, core.ContextObservation{Schema: 1, Workspace: ws, TaskID: task.ID, JobID: job.ID})
		})
		if !errors.Is(err, store.ErrRetryable) {
			t.Fatalf("err=%v, want ErrRetryable", err)
		}
	})
	t.Run("lineage rebuild", func(t *testing.T) {
		nameClaim(t, st, ctx, "lineage-rebuild:"+ws+":claimed-rebuild", claimedRecord{Table: claimedEventsTable, ID: 1 << 60, Shard: "event/missing"}.holder())
		if _, err := st.RebuildLineage(ctx, core.LineageRebuildRequest{Reason: "claimed record", RequestID: "claimed-rebuild"}); !errors.Is(err, store.ErrRetryable) {
			t.Fatalf("err=%v, want ErrRetryable", err)
		}
		var rebuilt int
		if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM events_columnstore WHERE workspace_id=? AND kind='lineage.rebuilt'`, ws).Scan(&rebuilt); err != nil || rebuilt != 0 {
			t.Fatalf("rebuilt events=%d err=%v", rebuilt, err)
		}
	})
	t.Run("design merge judgment", func(t *testing.T) {
		var causal int64
		if err := st.withTx(ctx, func(tx *sql.Tx) error {
			if err := taskEvent(ctx, tx, core.Event{TaskID: task.ID, Kind: "merge.confirmed", Payload: core.JSONPayload(map[string]any{"head_sha": "claimed-sha"})}); err != nil {
				return err
			}
			record, err := lastInsertedRecord(ctx, tx, claimedEventsTable, ws, true)
			causal = record.ID
			return err
		}); err != nil {
			t.Fatal(err)
		}
		nameClaim(t, st, ctx, ws+":conveyor:design-merge-judgment:claimed-design:"+strconv.FormatInt(causal, 10), claimedRecord{Table: claimedMonitorActivityTable, ID: 1 << 60}.holder())
		if _, err := st.ResolveCausalSystemDesignMerge(ctx, "claimed-design", "repo", "claimed-sha", causal, "claimed-drift", []string{"x.go"}, true); !errors.Is(err, store.ErrRetryable) {
			t.Fatalf("err=%v, want ErrRetryable", err)
		}
	})
	if after := countTaskEvents(t, st, ws, task.ID); after != before+2 {
		t.Fatalf("task events %d -> %d, want only the fixture job and merge events", before, after)
	}
}

// assertMergeJudgmentClaim checks that the judgment claim of one document and
// merge names the one stored judgment event, by its table, ID and shard. It
// returns the claimed record.
func assertMergeJudgmentClaim(t *testing.T, st *Store, workspace, documentID string, mergeEventID int64) claimedRecord {
	t.Helper()
	merge := strconv.FormatInt(mergeEventID, 10)
	record, err := parseClaimedRecord(claimHolder(t, st, workspace+":conveyor:design-merge-judgment:"+documentID+":"+merge))
	if err != nil {
		t.Fatal(err)
	}
	if record.Table != claimedEventsTable {
		t.Fatalf("claim names %+v, want an event", record)
	}
	const judged = `kind='system_design.merge_judged' AND task_id IS NULL AND job_id IS NULL AND JSON_EXTRACT_STRING(payload_json,'document_id')=? AND JSON_EXTRACT_STRING(payload_json,'merge_event_id')=?`
	var named, stored int
	if err = st.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM events_columnstore WHERE workspace_id=? AND event_shard_key=? AND id=? AND `+judged, workspace, record.Shard, record.ID, documentID, merge).Scan(&named); err != nil {
		t.Fatal(err)
	}
	if err = st.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM events_columnstore WHERE workspace_id=? AND `+judged, workspace, documentID, merge).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if named != 1 || stored != 1 {
		t.Fatalf("claim %+v names %d judgments and %d are stored, want one and the same", record, named, stored)
	}
	return record
}

// mergeJudgmentClaimFixture is a fresh task that holds version 1 of a fresh
// design and has one confirmed merge.
type mergeJudgmentClaimFixture struct {
	st        *Store
	ctx       context.Context
	workspace string
	document  string
	key       string
	task      core.Task
	merge     int64
}

func newMergeJudgmentClaimFixture(t *testing.T, st *Store, proposal bool) mergeJudgmentClaimFixture {
	t.Helper()
	ctx, ws, task := seedClaimTask(t, st, "judgment-claim")
	f := mergeJudgmentClaimFixture{st: st, ctx: ctx, workspace: ws, task: task, document: "judged-" + core.NewTaskID()}
	const content = "# Judged\n\n```conveyor:governs\n- repo: repo\n  paths:\n    - internal/judged/**\n```"
	_, first, err := st.CreateSystemDesign(ctx, core.SystemDesign{ID: f.document, Title: f.document, Category: "Architecture"}, core.SystemDesignVersion{Content: content, Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = st.ConfirmSystemDesignVersion(ctx, f.document, first.Version, 0); err != nil {
		t.Fatal(err)
	}
	if err = st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: store.TaskContextDesignAdded, Payload: core.JSONPayload(map[string]any{"id": f.document, "version": first.Version})}); err != nil {
		t.Fatal(err)
	}
	if proposal {
		if _, err = st.ProposeSystemDesignVersion(ctx, core.SystemDesignVersion{DocumentID: f.document, Content: content + "\n\nRevised.", Origin: core.SystemDesignOriginImplementation, OriginTaskID: task.ID}); err != nil {
			t.Fatal(err)
		}
	}
	if err = st.AppendEvent(ctx, core.Event{TaskID: task.ID, Kind: "merge.confirmed", Payload: core.JSONPayload(map[string]any{"head_sha": "judged-sha"})}); err != nil {
		t.Fatal(err)
	}
	if err = st.db.QueryRowContext(ctx, `SELECT id FROM events_columnstore WHERE workspace_id=? AND event_shard_key=? AND kind='merge.confirmed'`, ws, task.ID).Scan(&f.merge); err != nil {
		t.Fatal(err)
	}
	f.key = ws + ":conveyor:design-merge-judgment:" + f.document + ":" + strconv.FormatInt(f.merge, 10)
	return f
}

func (f mergeJudgmentClaimFixture) resolve(ctx context.Context, handoff bool) (monitor.SystemDesignMergeJudgment, error) {
	return f.st.ResolveCausalSystemDesignMerge(ctx, f.document, "repo", "judged-sha", f.merge, "judged-drift", []string{"internal/judged/a.go"}, handoff)
}

// judge runs one hand-off decision that must find or write a judgment.
func (f mergeJudgmentClaimFixture) judge(t *testing.T) {
	t.Helper()
	if judgment, err := f.resolve(f.ctx, true); err != nil || !judgment.CausalEventValid || judgment.AttachedVersion != 1 || !judgment.Judged {
		t.Fatalf("judgment=%+v err=%v, want the held version judged", judgment, err)
	}
}

// count returns the stored judgments of either form and the suppression rows.
func (f mergeJudgmentClaimFixture) count(t *testing.T) (judged, legacy, suppressed int) {
	t.Helper()
	if err := f.st.db.QueryRowContext(f.ctx, `SELECT
		(SELECT COUNT(*) FROM events_columnstore WHERE workspace_id=? AND kind='system_design.merge_judged'),
		(SELECT COUNT(*) FROM events_columnstore WHERE workspace_id=? AND kind='system_design.consulted'),
		(SELECT COUNT(*) FROM monitor_activity WHERE workspace_id=? AND kind='system_design.drift_suppressed')`, f.workspace, f.workspace, f.workspace).Scan(&judged, &legacy, &suppressed); err != nil {
		t.Fatal(err)
	}
	return judged, legacy, suppressed
}

// judgeWhileHidden starts a hand-off decision while the claimed record is
// missing, waits until the decision found it missing, and then restores it.
func (f mergeJudgmentClaimFixture) judgeWhileHidden(t *testing.T, restore func()) {
	t.Helper()
	waitCtx, obs := observeClaimedRecordWait(f.ctx)
	type outcome struct {
		judgment monitor.SystemDesignMergeJudgment
		err      error
	}
	done := make(chan outcome, 1)
	go func() {
		judgment, err := f.resolve(waitCtx, true)
		done <- outcome{judgment, err}
	}()
	awaitClaimWait(t, obs)
	restore()
	if o := <-done; o.err != nil || !o.judgment.Judged {
		t.Fatalf("judgment after the record became visible=%+v err=%v", o.judgment, o.err)
	}
}

// TestMergeJudgmentClaimNamesEventIntegration checks which record a merge
// judgment's claim names, and that the next decision waits for that record
// before it reads the history.
func TestMergeJudgmentClaimNamesEventIntegration(t *testing.T) {
	st := integrationStore(t)
	for _, row := range []struct {
		name       string
		proposal   bool
		suppressed int
	}{{"held design", false, 0}, {"held proposal", true, 1}} {
		t.Run(row.name, func(t *testing.T) {
			f := newMergeJudgmentClaimFixture(t, st, row.proposal)
			f.judge(t)
			first := assertMergeJudgmentClaim(t, st, f.workspace, f.document, f.merge)
			for _, pass := range []string{"first decision", "retry"} {
				if pass == "retry" {
					f.judge(t)
				}
				if again := assertMergeJudgmentClaim(t, st, f.workspace, f.document, f.merge); again != first {
					t.Fatalf("%s: claim names %+v, want %+v", pass, again, first)
				}
				if judged, legacy, suppressed := f.count(t); judged != 1 || legacy != 0 || suppressed != row.suppressed {
					t.Fatalf("%s: judgments=%d consultations=%d suppressions=%d, want 1, 0 and %d", pass, judged, legacy, suppressed, row.suppressed)
				}
			}
		})
	}
	t.Run("claimed histories", func(t *testing.T) {
		t.Run("judgment not visible yet", func(t *testing.T) {
			f := newMergeJudgmentClaimFixture(t, st, true)
			f.judge(t)
			first := assertMergeJudgmentClaim(t, st, f.workspace, f.document, f.merge)
			hidden := hideEvent(t, st, f.workspace, first.ID)
			f.judgeWhileHidden(t, func() { hidden.restore(t, st) })
			if again := assertMergeJudgmentClaim(t, st, f.workspace, f.document, f.merge); again != first {
				t.Fatalf("claim names %+v, want %+v", again, first)
			}
			if judged, _, suppressed := f.count(t); judged != 1 || suppressed != 1 {
				t.Fatalf("judgments=%d suppressions=%d, want one of each", judged, suppressed)
			}
		})
		// An earlier release named its consultation, and one before that named
		// it under the old table.
		for _, table := range []string{claimedEventsTable, "events"} {
			t.Run("older judgment in "+table+" not visible yet", func(t *testing.T) {
				f := newMergeJudgmentClaimFixture(t, st, true)
				if err := st.SeedMergeJudgmentHistory(f.ctx, core.Event{Kind: "system_design.consulted", Payload: core.JSONPayload(map[string]any{
					"workspace_id": f.workspace, "document_id": f.document, "version": 1, "delivery_task_id": f.task.ID, "merge_event_id": f.merge,
					"merge_head_sha": "judged-sha", "matching_paths": []string{"internal/judged/a.go"}, "consultation": "delivery_no_revision",
				})}); err != nil {
					t.Fatal(err)
				}
				var id int64
				if err := st.db.QueryRowContext(f.ctx, `SELECT id FROM events_columnstore WHERE workspace_id=? AND kind='system_design.consulted'`, f.workspace).Scan(&id); err != nil {
					t.Fatal(err)
				}
				hidden := hideEvent(t, st, f.workspace, id)
				holder := claimedRecord{Table: table, ID: id, Shard: hidden.shard}.holder()
				nameClaim(t, st, f.ctx, f.key, holder)
				f.judgeWhileHidden(t, func() { hidden.restore(t, st) })
				if got := claimHolder(t, st, f.key); got != holder {
					t.Fatalf("holder=%q, want the unchanged %q", got, holder)
				}
				if judged, legacy, suppressed := f.count(t); judged != 0 || legacy != 1 || suppressed != 0 {
					t.Fatalf("judgments=%d consultations=%d suppressions=%d, want only the older one", judged, legacy, suppressed)
				}
				// Another merge of this task writes the new form, so the
				// empty count above is not a writer that never runs.
				control := newMergeJudgmentClaimFixture(t, st, false)
				control.judge(t)
				assertMergeJudgmentClaim(t, st, control.workspace, control.document, control.merge)
			})
		}
		t.Run("suppression not visible yet", func(t *testing.T) {
			f := newMergeJudgmentClaimFixture(t, st, true)
			// A decision outside a hand-off leaves a suppression row alone, as
			// earlier releases did for a held design too.
			judgment, err := f.resolve(f.ctx, false)
			if err != nil || judgment.Proposal.EventID == 0 || judgment.Judged {
				t.Fatalf("outside decision=%+v err=%v, want a suppression alone", judgment, err)
			}
			record, err := parseClaimedRecord(claimHolder(t, st, f.key))
			if err != nil || record.Table != claimedMonitorActivityTable {
				t.Fatalf("claim names %+v err=%v, want the suppression row", record, err)
			}
			var kind string
			var payload []byte
			var at time.Time
			if err = st.db.QueryRowContext(f.ctx, `SELECT kind,payload_json,at FROM monitor_activity WHERE workspace_id=? AND id=?`, f.workspace, record.ID).Scan(&kind, &payload, &at); err != nil || kind != "system_design.drift_suppressed" {
				t.Fatalf("claimed activity kind=%q err=%v", kind, err)
			}
			if _, err = st.db.ExecContext(f.ctx, `DELETE FROM monitor_activity WHERE workspace_id=? AND id=?`, f.workspace, record.ID); err != nil {
				t.Fatal(err)
			}
			f.judgeWhileHidden(t, func() {
				if _, err := st.db.ExecContext(f.ctx, `INSERT INTO monitor_activity (id,workspace_id,kind,payload_json,at) VALUES (?,?,?,?,?)`, record.ID, f.workspace, kind, payload, at); err != nil {
					t.Fatal(err)
				}
			})
			assertMergeJudgmentClaim(t, st, f.workspace, f.document, f.merge)
			if judged, _, suppressed := f.count(t); judged != 1 || suppressed != 1 {
				t.Fatalf("judgments=%d suppressions=%d, want the new judgment and the older suppression", judged, suppressed)
			}
		})
	})
}

// TestClaimedObservationAndRebuildNameTheirRecordsIntegration checks that the
// claimed decisions name what they appended, so the next holder waits for it.
func TestClaimedObservationAndRebuildNameTheirRecordsIntegration(t *testing.T) {
	st := integrationStore(t)
	ctx, ws, _ := seedClaimTask(t, st, "claimed-names")
	result, err := st.RebuildLineage(ctx, core.LineageRebuildRequest{Reason: "claimed record", RequestID: "named-rebuild"})
	if err != nil {
		t.Fatal(err)
	}
	record, err := parseClaimedRecord(claimHolder(t, st, "lineage-rebuild:"+ws+":named-rebuild"))
	if err != nil {
		t.Fatal(err)
	}
	var kind string
	if err = st.db.QueryRowContext(ctx, `SELECT kind FROM events_columnstore WHERE workspace_id=? AND event_shard_key=? AND id=?`, ws, record.Shard, record.ID).Scan(&kind); err != nil || kind != "lineage.rebuilt" {
		t.Fatalf("claim names %+v (kind %q, err %v), want the lineage.rebuilt event", record, kind, err)
	}
	hidden := hideEvent(t, st, ws, record.ID)
	waitCtx, obs := observeClaimedRecordWait(ctx)
	type outcome struct {
		result core.LineageRebuildResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		replay, err := st.RebuildLineage(waitCtx, core.LineageRebuildRequest{Reason: "claimed record", RequestID: "named-rebuild"})
		done <- outcome{replay, err}
	}()
	awaitClaimWait(t, obs)
	hidden.restore(t, st)
	o := <-done
	if o.err != nil || o.result != result {
		t.Fatalf("replay=%+v err=%v, want the recorded result %+v", o.result, o.err, result)
	}
	var rebuilt int
	if err = st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM events_columnstore WHERE workspace_id=? AND kind='lineage.rebuilt'`, ws).Scan(&rebuilt); err != nil || rebuilt != 1 {
		t.Fatalf("rebuilt events=%d err=%v, want one", rebuilt, err)
	}
}

func TestIdentifierClaimsOutliveUnseenRowsIntegration(t *testing.T) {
	st := integrationStore(t)
	ctx, ws, task := seedClaimTask(t, st, "identifier-claims")
	if got := claimHolder(t, st, "task-id:"+task.ID); got != ws {
		t.Fatalf("task identifier claim=%q, want %q", got, ws)
	}
	// Another workspace's committed row that this transaction cannot see yet
	// stands in for the claim alone.
	const foreign = "identifier-claims-foreign"
	t.Run("task", func(t *testing.T) {
		id := core.NewTaskID()
		nameClaim(t, st, ctx, "task-id:"+id, foreign)
		err := st.CreateTask(ctx, core.Task{ID: id, Workspace: ws, Repo: "repo", BaseBranch: "main", Branch: "conveyor/task-" + id, State: core.TaskRunning, CreatedAt: time.Now().UTC()})
		if err == nil || !strings.Contains(err.Error(), "task identifier already exists") {
			t.Fatalf("task under a foreign claim: %v", err)
		}
	})
	t.Run("job", func(t *testing.T) {
		id := task.ID + "-job-claimed"
		nameClaim(t, st, ctx, "job-id:"+id, foreign)
		if err := st.CreateJob(ctx, core.Job{ID: id, TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}); !errors.Is(err, store.ErrDispatchJobConflict) {
			t.Fatalf("job under a foreign claim: %v", err)
		}
		own := task.ID + "-job-own"
		if err := st.CreateJob(ctx, core.Job{ID: own, TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}); err != nil {
			t.Fatal(err)
		}
		if got := claimHolder(t, st, "job-id:"+own); got != ws {
			t.Fatalf("job identifier claim=%q, want %q", got, ws)
		}
	})
	t.Run("work order", func(t *testing.T) {
		id := task.ID + "-implement-claimed"
		nameClaim(t, st, ctx, "work-order-id:"+id, foreign)
		job := core.Job{ID: task.ID + "-job-order", TaskID: task.ID, Stage: core.StageImplement, State: core.JobPending}
		if err := st.CreateJob(ctx, job); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		_, err := taskops.ExecuteWorkOrder(ctx, st, task.ID, core.WorkOrderCmdCreate, func(lease taskops.TaskLease) (struct{}, error) {
			return struct{}{}, st.CreateWorkOrderCommand(ctx, lease, core.WorkOrder{ID: id, JobID: job.ID, TaskID: task.ID, Stage: core.StageImplement, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour)})
		})
		if err == nil || !strings.Contains(err.Error(), "already exists") {
			t.Fatalf("work order under a foreign claim: %v", err)
		}
	})
}

func countTaskEvents(t *testing.T, st *Store, workspace, taskID string) int {
	t.Helper()
	var n int
	if err := st.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM events_columnstore WHERE workspace_id=? AND task_id=?`, workspace, taskID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A released install has old physical table names in durable claim holders.
// After cutover they resolve only against the copied stable table.
func TestLegacyClaimedRecordResolvesStableEventsIntegration(t *testing.T) {
	st := integrationStore(t)
	ctx, ws, task := seedClaimTask(t, st, "legacy-holder")
	key := "legacy-holder:" + ws
	var record claimedRecord
	if err := st.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := claimKey(ctx, tx, key); err != nil {
			return err
		}
		if err := taskEvent(ctx, tx, core.Event{TaskID: task.ID, Kind: "legacy.holder"}); err != nil {
			return err
		}
		var err error
		record, err = lastInsertedRecord(ctx, tx, claimedEventsTable, ws, true)
		if err != nil {
			return err
		}
		return setClaim(ctx, tx, key, "events:"+strconv.FormatInt(record.ID, 10)+"::")
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.withTx(ctx, func(tx *sql.Tx) error {
		got, found, err := awaitClaimedRecord(ctx, tx, key, ws, task.ID)
		if err == nil && (!found || got != record) {
			t.Fatalf("resolved %+v, found=%v; want %+v", got, found, record)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
