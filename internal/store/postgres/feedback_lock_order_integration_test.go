package postgres

import (
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

const (
	lockOrderCaseLimit = 10 * time.Second
	lockOrderPoll      = 5 * time.Millisecond
)

// lockOrderRow is one row lock of a writer: the row and the strength that the
// writer's locking read asks for.
type lockOrderRow struct {
	table, where string
	args         []any
	mode         string
}

func (r lockOrderRow) locking(mode string) string {
	return `SELECT 1 FROM ` + r.table + ` WHERE ` + r.where + ` FOR ` + mode
}

// lockOrderFixture is one workspace with the rows the writers lock. No two
// cases share a row.
type lockOrderFixture struct {
	workspace, environmentID, oldKeyID, keyID, crateID, linkID string
	oldKey                                                     string
	issuedID                                                   string
}

func (f *lockOrderFixture) workspaceRow() lockOrderRow {
	return lockOrderRow{`workspaces`, `id=$1`, []any{f.workspace}, "NO KEY UPDATE"}
}

func (f *lockOrderFixture) environmentRow() lockOrderRow {
	return lockOrderRow{`environments`, `workspace_id=$1 AND id=$2`, []any{f.workspace, f.environmentID}, "NO KEY UPDATE"}
}

func (f *lockOrderFixture) keyRow(id, mode string) lockOrderRow {
	return lockOrderRow{`environment_keys`, `workspace_id=$1 AND id=$2`, []any{f.workspace, id}, mode}
}

func (f *lockOrderFixture) crateRow() lockOrderRow {
	return lockOrderRow{`crates`, `workspace_id=$1 AND id=$2`, []any{f.workspace, f.crateID}, "UPDATE"}
}

func (f *lockOrderFixture) linkRow() lockOrderRow {
	return lockOrderRow{`crate_reply_links`, `workspace_id=$1 AND id=$2`, []any{f.workspace, f.linkID}, "UPDATE"}
}

func (f *lockOrderFixture) signal() store.FeedbackSignal {
	return store.FeedbackSignal{EnvironmentID: f.environmentID, KeyID: f.keyID, ArrivedAt: time.Now(), NextSignalSeconds: 60,
		Services: []store.FeedbackSignalService{{Name: "api", Versions: []store.FeedbackSignalVersion{{Version: "1"}}}}}
}

func (f *lockOrderFixture) reports() store.FeedbackReportBatch {
	return store.FeedbackReportBatch{EnvironmentID: f.environmentID, KeyID: f.keyID, ArrivedAt: time.Now(),
		Entries: []store.FeedbackReportEntry{{Kind: store.FeedbackReportError, Key: "crash", Summary: "Crash"}}}
}

// lockOrderWriter is one writer and the locks it takes, in order. unlocked
// names rows the writer reads or refers to and must not wait for: another
// session holds them until the writer is done.
type lockOrderWriter struct {
	name     string
	run      func(context.Context, *Store, *lockOrderFixture) error
	locks    func(*lockOrderFixture) []lockOrderRow
	unlocked func(*lockOrderFixture) []lockOrderRow
	check    func(*lockOrderCase, *lockOrderFixture)
}

// lockOrderCase is one bounded case. st observes and probes, and first and
// second each hold one connection, so their backend PID names the one session
// a call runs on. bystanders hold rows that no call may wait for.
type lockOrderCase struct {
	*testing.T
	ctx           context.Context
	cancel        context.CancelFunc
	st            *Store
	first, second *Store
	bystanders    []*lockOrderHold
}

func newLockOrderCase(t *testing.T, st, first, second *Store) (*lockOrderCase, *lockOrderFixture) {
	t.Helper()
	f := &lockOrderFixture{workspace: "lock-order-" + strings.ToLower(rand.Text())}
	ctx, cancel := context.WithTimeout(store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), f.workspace), lockOrderCaseLimit)
	t.Cleanup(cancel)
	c := &lockOrderCase{T: t, ctx: ctx, cancel: cancel, st: st, first: first, second: second}
	if seeded, err := st.BootstrapWorkspaceConfig(ctx, isolationConfig(f.workspace)); err != nil || !seeded {
		t.Fatalf("workspace seeded=%t err=%v", seeded, err)
	}
	environment, err := st.CreateEnvironment(ctx, store.EnvironmentInput{Name: "Production"})
	c.must("create the environment", err)
	oldKey, err := st.IssueEnvironmentKey(ctx, environment.ID, "old")
	c.must("issue the old key", err)
	key, err := st.IssueEnvironmentKey(ctx, environment.ID, "watcher")
	c.must("issue the key", err)
	crate, err := st.CreateCrate(ctx, store.CrateInput{Name: "Replies"})
	c.must("create the crate", err)
	link, err := st.CreateReplyLink(ctx, crate.ID)
	c.must("create the reply link", err)
	f.environmentID, f.oldKeyID, f.keyID, f.crateID, f.linkID = environment.ID, oldKey.ID, key.ID, crate.ID, link.ID
	f.oldKey = c.keyState(f, f.oldKeyID)
	return c, f
}

func (c *lockOrderCase) must(what string, err error) {
	c.Helper()
	if err != nil {
		c.Fatalf("%s: %v", what, err)
	}
}

func (c *lockOrderCase) keyState(f *lockOrderFixture, id string) string {
	c.Helper()
	var state string
	c.must("read key "+id, c.st.pool.QueryRow(c.ctx, `SELECT to_jsonb(k)::text FROM environment_keys k WHERE workspace_id=$1 AND id=$2`, f.workspace, id).Scan(&state))
	return state
}

// requireRows fails unless exactly want rows of the table match.
func (c *lockOrderCase) requireRows(want int, table, where string, args ...any) {
	c.Helper()
	var got int
	c.must("count "+table, c.st.pool.QueryRow(c.ctx, `SELECT count(*) FROM `+table+` WHERE `+where, args...).Scan(&got))
	if got != want {
		c.Fatalf("%s rows with %s %v = %d, want %d", table, where, args, got, want)
	}
}

// lockOrderHold is a session that holds row locks until release.
type lockOrderHold struct {
	c   *lockOrderCase
	tx  pgx.Tx
	pid int32
}

func (c *lockOrderCase) hold(rows ...lockOrderRow) *lockOrderHold {
	c.Helper()
	tx, err := c.st.pool.Begin(c.ctx)
	c.must("begin the holder", err)
	h := &lockOrderHold{c: c, tx: tx}
	c.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(c.ctx)) })
	c.must("read the holder's PID", tx.QueryRow(c.ctx, `SELECT pg_backend_pid()`).Scan(&h.pid))
	for _, row := range rows {
		var one int
		c.must("hold "+row.table, tx.QueryRow(c.ctx, row.locking(row.mode), row.args...).Scan(&one))
	}
	return h
}

func (h *lockOrderHold) release() {
	h.c.Helper()
	h.c.must("release the holder", h.tx.Rollback(h.c.ctx))
}

// lockOrderCall is a store call that runs on one pinned session.
type lockOrderCall struct {
	name string
	pid  int32
	done chan struct{}
	err  error
}

func (c *lockOrderCase) start(name string, st *Store, run func(context.Context, *Store) error) *lockOrderCall {
	c.Helper()
	call := &lockOrderCall{name: name, done: make(chan struct{})}
	c.must("read the PID of "+name, st.pool.QueryRow(c.ctx, `SELECT pg_backend_pid()`).Scan(&call.pid))
	c.Cleanup(func() {
		c.cancel()
		<-call.done
	})
	go func() {
		defer close(call.done)
		call.err = run(c.ctx, st)
	}()
	return call
}

// lockOrderWait is an ungranted lock request of a session, as pg_locks shows
// it, with the statement that waits and the sessions it waits for.
type lockOrderWait struct {
	lockType, statement string
	blockers            []int32
}

// waitOf reads the wait of the call's session. PostgreSQL samples the
// statement and the lock at different moments, so the read that finds a new
// wait can pair it with the statement before it. The rows stay held while the
// case looks, so a second read, begun after the wait was seen, pairs the wait
// with its own statement.
func (c *lockOrderCase) waitOf(call *lockOrderCall) (lockOrderWait, bool) {
	c.Helper()
	if _, waiting := c.sampleWait(call); !waiting {
		return lockOrderWait{}, false
	}
	return c.sampleWait(call)
}

func (c *lockOrderCase) sampleWait(call *lockOrderCall) (lockOrderWait, bool) {
	c.Helper()
	var wait lockOrderWait
	err := c.st.pool.QueryRow(c.ctx, `SELECT l.locktype, a.query, pg_blocking_pids(a.pid)
FROM pg_locks l JOIN pg_stat_activity a ON a.pid=l.pid WHERE a.pid=$1 AND NOT l.granted`, call.pid).Scan(&wait.lockType, &wait.statement, &wait.blockers)
	if errors.Is(err, pgx.ErrNoRows) {
		return lockOrderWait{}, false
	}
	if err != nil {
		c.Fatalf("read the wait of %s on session %d: %v", call.name, call.pid, err)
	}
	return wait, true
}

// requireNoBystander fails the case when the call waits for a bystander.
func (c *lockOrderCase) requireNoBystander(call *lockOrderCall, wait lockOrderWait) {
	c.Helper()
	for _, bystander := range c.bystanders {
		if slices.Contains(wait.blockers, bystander.pid) {
			c.Fatalf("%s on session %d waits for session %d, which holds only rows it must not lock: %+v", call.name, call.pid, bystander.pid, wait)
		}
	}
}

// awaitWait returns once PostgreSQL reports that the call's session waits for
// the blocker in the locking read of row. A wait for the blocker in any other
// statement, such as a later UPDATE of the same row, fails: that call skipped
// its locking read.
func (c *lockOrderCase) awaitWait(call *lockOrderCall, blocker int32, row lockOrderRow) {
	c.Helper()
	ticker := time.NewTicker(lockOrderPoll)
	defer ticker.Stop()
	var last lockOrderWait
	for {
		if wait, waiting := c.waitOf(call); waiting {
			last = wait
			c.requireNoBystander(call, wait)
			if slices.Contains(wait.blockers, blocker) {
				if strings.HasPrefix(wait.statement, "SELECT ") && strings.Contains(wait.statement, " FROM "+row.table+" WHERE ") && strings.HasSuffix(wait.statement, " FOR "+row.mode) {
					return
				}
				c.Fatalf("%s on session %d waits for session %d in the wrong statement, want its read of %s %v FOR %s: %+v", call.name, call.pid, blocker, row.table, row.args, row.mode, wait)
			}
		}
		select {
		case <-call.done:
			c.Fatalf("%s on session %d finished without waiting for %s %v held by session %d: err=%v, last wait %+v", call.name, call.pid, row.table, row.args, blocker, call.err, last)
		case <-c.ctx.Done():
			c.Fatalf("%s on session %d never waited for %s %v held by session %d: %v, last wait %+v", call.name, call.pid, row.table, row.args, blocker, c.ctx.Err(), last)
		case <-ticker.C:
		}
	}
}

// awaitDone returns the call's result.
func (c *lockOrderCase) awaitDone(call *lockOrderCall) error {
	c.Helper()
	ticker := time.NewTicker(lockOrderPoll)
	defer ticker.Stop()
	var last lockOrderWait
	for {
		select {
		case <-call.done:
			return call.err
		case <-c.ctx.Done():
			c.Fatalf("%s on session %d never finished: %v, last wait %+v", call.name, call.pid, c.ctx.Err(), last)
		case <-ticker.C:
		}
		if wait, waiting := c.waitOf(call); waiting {
			last = wait
			c.requireNoBystander(call, wait)
		}
	}
}

// tryLock reports whether another session could lock the row in the mode at
// once.
func (c *lockOrderCase) tryLock(row lockOrderRow, mode string) bool {
	c.Helper()
	ctx, cancel := context.WithTimeout(c.ctx, time.Second)
	defer cancel()
	tx, err := c.st.pool.Begin(ctx)
	c.must("begin a probe", err)
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck
	var one int
	err = tx.QueryRow(ctx, row.locking(mode)+` NOWAIT`, row.args...).Scan(&one)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
		return false
	}
	c.must("probe "+row.table, err)
	return true
}

// requireHeld proves that the waiting call holds the row at the strength of
// row.mode. FOR SHARE conflicts with both writer strengths and with nothing
// weaker, and FOR KEY SHARE conflicts with FOR UPDATE alone.
func (c *lockOrderCase) requireHeld(call *lockOrderCall, row lockOrderRow) {
	c.Helper()
	if c.tryLock(row, "SHARE") {
		c.Fatalf("%s on session %d waits for a later lock and does not hold %s %v", call.name, call.pid, row.table, row.args)
	}
	if shared := c.tryLock(row, "KEY SHARE"); shared != (row.mode == "NO KEY UPDATE") {
		c.Fatalf("%s on session %d holds %s %v at the wrong strength, want FOR %s: FOR KEY SHARE granted=%t", call.name, call.pid, row.table, row.args, row.mode, shared)
	}
}

func lockOrderWriters() []lockOrderWriter {
	keyLocks := func(f *lockOrderFixture) []lockOrderRow {
		return []lockOrderRow{f.environmentRow(), f.keyRow(f.keyID, "NO KEY UPDATE")}
	}
	linkLocks := func(f *lockOrderFixture) []lockOrderRow { return []lockOrderRow{f.crateRow(), f.linkRow()} }
	linkRevoked := func(c *lockOrderCase, f *lockOrderFixture) {
		c.requireRows(1, `crate_reply_links`, `workspace_id=$1 AND id=$2 AND revoked_at IS NOT NULL`, f.workspace, f.linkID)
	}
	return []lockOrderWriter{
		{
			// The environment and the keys are read without a lock. The insert
			// of the key refers to the environment, which FOR NO KEY UPDATE
			// permits.
			name: "issue key",
			run: func(ctx context.Context, st *Store, f *lockOrderFixture) error {
				issued, err := st.IssueEnvironmentKey(ctx, f.environmentID, "fresh")
				f.issuedID = issued.ID
				return err
			},
			locks: func(f *lockOrderFixture) []lockOrderRow { return []lockOrderRow{f.workspaceRow()} },
			unlocked: func(f *lockOrderFixture) []lockOrderRow {
				return []lockOrderRow{f.environmentRow(), f.keyRow(f.oldKeyID, "UPDATE")}
			},
			check: func(c *lockOrderCase, f *lockOrderFixture) {
				c.requireRows(1, `environment_keys`, `workspace_id=$1 AND environment_id=$2 AND id=$3 AND label='fresh' AND revoked_at IS NULL`, f.workspace, f.environmentID, f.issuedID)
			},
		},
		{
			name: "revoke key",
			run: func(ctx context.Context, st *Store, f *lockOrderFixture) error {
				return st.RevokeEnvironmentKey(ctx, f.environmentID, f.keyID)
			},
			locks: func(f *lockOrderFixture) []lockOrderRow {
				return []lockOrderRow{f.workspaceRow(), f.keyRow(f.keyID, "UPDATE")}
			},
			unlocked: func(f *lockOrderFixture) []lockOrderRow { return []lockOrderRow{f.environmentRow()} },
			check: func(c *lockOrderCase, f *lockOrderFixture) {
				c.requireRows(1, `environment_keys`, `workspace_id=$1 AND id=$2 AND revoked_at IS NOT NULL`, f.workspace, f.keyID)
			},
		},
		{
			name: "signal",
			run: func(ctx context.Context, st *Store, f *lockOrderFixture) error {
				return st.RecordFeedbackSignal(ctx, f.signal())
			},
			locks: keyLocks,
			check: func(c *lockOrderCase, f *lockOrderFixture) {
				c.requireRows(1, `feedback_signals`, `workspace_id=$1 AND environment_id=$2`, f.workspace, f.environmentID)
				c.requireRows(1, `feedback_accepted_signals`, `workspace_id=$1 AND environment_id=$2`, f.workspace, f.environmentID)
			},
		},
		{
			name: "report",
			run: func(ctx context.Context, st *Store, f *lockOrderFixture) error {
				return ingestErr(st.RecordFeedbackReports(ctx, f.reports()))
			},
			locks: keyLocks,
			check: func(c *lockOrderCase, f *lockOrderFixture) {
				c.requireRows(1, `feedback_reports`, `workspace_id=$1 AND environment_id=$2`, f.workspace, f.environmentID)
			},
		},
		{
			name: "create reply link",
			run: func(ctx context.Context, st *Store, f *lockOrderFixture) error {
				issued, err := st.CreateReplyLink(ctx, f.crateID)
				f.issuedID = issued.ID
				return err
			},
			locks: linkLocks,
			check: func(c *lockOrderCase, f *lockOrderFixture) {
				linkRevoked(c, f)
				c.requireRows(1, `crate_reply_links`, `workspace_id=$1 AND crate_id=$2 AND id=$3 AND revoked_at IS NULL`, f.workspace, f.crateID, f.issuedID)
			},
		},
		{
			name: "revoke reply link",
			run: func(ctx context.Context, st *Store, f *lockOrderFixture) error {
				_, err := st.RevokeReplyLink(ctx, f.crateID)
				return err
			},
			locks: linkLocks,
			check: linkRevoked,
		},
		{
			name: "close crate",
			run: func(ctx context.Context, st *Store, f *lockOrderFixture) error {
				closed := store.CrateClosed
				_, err := st.UpdateCrate(ctx, f.crateID, store.CratePatch{State: &closed})
				return err
			},
			locks: linkLocks,
			check: func(c *lockOrderCase, f *lockOrderFixture) {
				c.requireRows(1, `crates`, `workspace_id=$1 AND id=$2 AND state='closed'`, f.workspace, f.crateID)
				linkRevoked(c, f)
			},
		},
	}
}

// finishWriter requires the writer to finish while the bystanders still hold
// their rows, and checks what it stored.
func (c *lockOrderCase) finishWriter(w lockOrderWriter, f *lockOrderFixture, call *lockOrderCall) {
	c.Helper()
	c.must(w.name, c.awaitDone(call))
	w.check(c, f)
	if after := c.keyState(f, f.oldKeyID); after != f.oldKey {
		c.Fatalf("%s changed the old key from %s to %s", w.name, f.oldKey, after)
	}
}

// TestFeedbackLockOrderIntegration holds each lock of the environment-key,
// feedback, and reply-link writers in turn. PostgreSQL must report the writer
// waiting in the read that takes that lock, with every earlier lock held and
// the next one free, so a skipped or reversed lock fails. It then proves that
// a request which waits behind a key's revocation is refused after the commit
// and stores nothing (component-persistence, Lock order rule 4;
// component-environments invariant 6; component-reply-links invariants 2 and
// 4).
func TestFeedbackLockOrderIntegration(t *testing.T) {
	st, err := Open(store.WithActor(t.Context(), store.SystemActor()), integrationDatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	oneConnection := func() *Store {
		poolConfig := st.pool.Config()
		poolConfig.MaxConns, poolConfig.MinConns = 1, 0
		pool, err := pgxpool.NewWithConfig(t.Context(), poolConfig)
		if err != nil {
			t.Fatal(err)
		}
		pinned := newStore(pool)
		t.Cleanup(pinned.Close)
		return pinned
	}
	first, second := oneConnection(), oneConnection()

	for _, w := range lockOrderWriters() {
		begin := func(t *testing.T) (*lockOrderCase, *lockOrderFixture, []lockOrderRow) {
			t.Helper()
			c, f := newLockOrderCase(t, st, first, second)
			if w.unlocked != nil {
				c.bystanders = append(c.bystanders, c.hold(w.unlocked(f)...))
			}
			return c, f, w.locks(f)
		}
		run := func(c *lockOrderCase, f *lockOrderFixture) *lockOrderCall {
			return c.start(w.name, c.first, func(ctx context.Context, st *Store) error { return w.run(ctx, st, f) })
		}
		count := len(w.locks(&lockOrderFixture{}))
		for k := range count {
			t.Run(w.name+"/waits for "+w.locks(&lockOrderFixture{})[k].table, func(t *testing.T) {
				c, f, locks := begin(t)
				// The writer's own order must be free to take before lock k.
				c.hold(locks[:k]...).release()
				blocker := c.hold(locks[k])
				call := run(c, f)
				c.awaitWait(call, blocker.pid, locks[k])
				for _, earlier := range locks[:k] {
					c.requireHeld(call, earlier)
				}
				if k+1 < count && !c.tryLock(locks[k+1], "UPDATE") {
					c.Fatalf("%s on session %d waits for %s and already holds %s %v", w.name, call.pid, locks[k].table, locks[k+1].table, locks[k+1].args)
				}
				blocker.release()
				c.finishWriter(w, f, call)
			})
		}
		// No later wait shows the strength of the last lock. A FOR KEY SHARE
		// holder blocks FOR UPDATE and not FOR NO KEY UPDATE.
		t.Run(w.name+"/strength of the last lock", func(t *testing.T) {
			c, f, locks := begin(t)
			last := locks[count-1]
			shared := last
			shared.mode = "KEY SHARE"
			sharer := c.hold(shared)
			call := run(c, f)
			if last.mode == "UPDATE" {
				c.awaitWait(call, sharer.pid, last)
				sharer.release()
			} else {
				c.bystanders = append(c.bystanders, sharer)
			}
			c.finishWriter(w, f, call)
		})
	}

	for _, request := range []struct {
		name string
		run  func(context.Context, *Store, *lockOrderFixture) error
	}{
		{"signal", func(ctx context.Context, st *Store, f *lockOrderFixture) error {
			return st.RecordFeedbackSignal(ctx, f.signal())
		}},
		{"report", func(ctx context.Context, st *Store, f *lockOrderFixture) error {
			return ingestErr(st.RecordFeedbackReports(ctx, f.reports()))
		}},
	} {
		t.Run(request.name+" behind a key revocation", func(t *testing.T) {
			c, f := newLockOrderCase(t, st, first, second)
			holder := c.hold(f.keyRow(f.keyID, "UPDATE"))
			revoke := c.start("revoke key", c.first, func(ctx context.Context, st *Store) error {
				return st.RevokeEnvironmentKey(ctx, f.environmentID, f.keyID)
			})
			c.awaitWait(revoke, holder.pid, f.keyRow(f.keyID, "UPDATE"))
			// The revocation waits at the head of the row's queue, so the
			// request waits for the revocation's session.
			waiting := c.start(request.name, c.second, func(ctx context.Context, st *Store) error { return request.run(ctx, st, f) })
			c.awaitWait(waiting, revoke.pid, f.keyRow(f.keyID, "NO KEY UPDATE"))
			holder.release()
			c.must("revoke key", c.awaitDone(revoke))
			if err := c.awaitDone(waiting); !errors.Is(err, store.ErrInvalidEnvironmentKey) {
				c.Fatalf("%s after the revocation committed: err=%v, want %v", request.name, err, store.ErrInvalidEnvironmentKey)
			}
			c.requireRows(1, `environment_keys`, `workspace_id=$1 AND id=$2 AND revoked_at IS NOT NULL AND last_used_at IS NULL`, f.workspace, f.keyID)
			for _, table := range []string{`feedback_signals`, `feedback_accepted_signals`, `feedback_reports`} {
				c.requireRows(0, table, `workspace_id=$1`, f.workspace)
			}
		})
	}
}
