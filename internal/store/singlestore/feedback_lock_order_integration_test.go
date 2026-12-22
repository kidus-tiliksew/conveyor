package singlestore

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

const (
	lockOrderCaseLimit  = 10 * time.Second
	lockOrderProbeLimit = time.Second
	lockOrderPoll       = 5 * time.Millisecond
	lockOrderProbeTag   = "/* feedback lock order probe */ "
)

// lockOrderStep is one lock of a writer. locking is a locking read of exactly
// the row, which a holder and a probe run. statement holds the parts, in
// order, of the one writer statement that takes the lock: the read or the
// update, and the values that name the row.
type lockOrderStep struct {
	name      string
	locking   string
	args      []any
	statement []string
}

func (s lockOrderStep) matches(statement string) bool {
	for _, part := range s.statement {
		_, rest, found := strings.Cut(statement, part)
		if !found {
			return false
		}
		statement = rest
	}
	return true
}

// lockOrderFixture is one workspace with the rows the writers lock. No two
// cases share a row.
type lockOrderFixture struct {
	workspace, environmentID, keyID, crateID, linkID string
	issuedID                                         string
}

const (
	lockOrderSuggestion = "staging"
	lockOrderRepository = "app"
)

// claimStep is the claim row of key. claimKey reads it FOR UPDATE, and the
// later write of its holder is an UPDATE that this step does not match.
func claimStep(name, key string) lockOrderStep {
	return lockOrderStep{name, "SELECT 1 FROM conveyor_locks WHERE `key`=? FOR UPDATE", []any{lockRowKey(key)},
		[]string{"SELECT holder FROM conveyor_locks WHERE", lockRowKey(key), "FOR UPDATE"}}
}

func (f *lockOrderFixture) environmentClaim() lockOrderStep {
	return claimStep("environment claim", environmentClaimKey(f.workspace))
}

func (f *lockOrderFixture) environmentUpdate(assignment string) lockOrderStep {
	return lockOrderStep{"environment update", `SELECT 1 FROM environments WHERE workspace_id=? AND id=? FOR UPDATE`, []any{f.workspace, f.environmentID},
		[]string{"UPDATE environments SET " + assignment, f.workspace, f.environmentID}}
}

func (f *lockOrderFixture) key(name string, statement ...string) lockOrderStep {
	return lockOrderStep{name, `SELECT 1 FROM environment_keys WHERE workspace_id=? AND id=? FOR UPDATE`, []any{f.workspace, f.keyID}, statement}
}

func (f *lockOrderFixture) keyRead() lockOrderStep {
	return f.key("key read", "SELECT label,revoked_at FROM environment_keys WHERE", f.workspace, f.keyID, "FOR UPDATE")
}

func (f *lockOrderFixture) keyLastUse() lockOrderStep {
	return f.key("key last-use update", "UPDATE environment_keys SET last_used_at=", f.workspace, f.keyID)
}

func (f *lockOrderFixture) suggestion() lockOrderStep {
	digest := environmentNameDigest(lockOrderSuggestion)
	return lockOrderStep{"suggestion read", `SELECT 1 FROM environment_suggestions WHERE workspace_id=? AND name_digest=? FOR UPDATE`, []any{f.workspace, digest},
		[]string{"SELECT ", " FROM environment_suggestions WHERE", f.workspace, digest, "FOR UPDATE"}}
}

func (f *lockOrderFixture) crateClaim() lockOrderStep {
	return claimStep("crate-state claim", crateStateKey(f.workspace, f.crateID))
}

func (f *lockOrderFixture) linkClaim() lockOrderStep {
	return claimStep("reply-link claim", replyLinkClaimKey(f.workspace, f.crateID))
}

// link is the active link row. A reply-link writer finds it by the crate, and
// a reply message by the link.
func (f *lockOrderFixture) link(id string) lockOrderStep {
	return lockOrderStep{"reply-link read", `SELECT 1 FROM crate_reply_links WHERE workspace_id=? AND id=? FOR UPDATE`, []any{f.workspace, f.linkID},
		[]string{"SELECT ", " FROM crate_reply_links WHERE", f.workspace, id, "FOR UPDATE"}}
}

// crateLocks are the locks of every reply-link writer, in order.
func (f *lockOrderFixture) crateLocks(linkBy string) []lockOrderStep {
	crate := lockOrderStep{"crate read", `SELECT 1 FROM crates WHERE workspace_id=? AND id=? FOR UPDATE`, []any{f.workspace, f.crateID},
		[]string{"SELECT ", " FROM crates WHERE", f.workspace, f.crateID, "FOR UPDATE"}}
	return []lockOrderStep{f.crateClaim(), crate, f.linkClaim(), f.link(linkBy)}
}

func (f *lockOrderFixture) signal() store.FeedbackSignal {
	return store.FeedbackSignal{EnvironmentID: f.environmentID, KeyID: f.keyID, ArrivedAt: time.Now(), NextSignalSeconds: 60,
		Services: []store.FeedbackSignalService{{Name: "api", Versions: []store.FeedbackSignalVersion{{Version: "1"}}}}}
}

func (f *lockOrderFixture) reports() store.FeedbackReportBatch {
	return store.FeedbackReportBatch{EnvironmentID: f.environmentID, KeyID: f.keyID, ArrivedAt: time.Now(),
		Entries: []store.FeedbackReportEntry{{Kind: store.FeedbackReportError, Key: "crash", Summary: "Crash"}}}
}

func (f *lockOrderFixture) message() store.ReplyMessage {
	return store.ReplyMessage{LinkID: f.linkID, Type: store.ReplyMessageProblem, Text: "Broken", ArrivedAt: time.Now()}
}

// lockOrderWriter is one writer and the locks it takes, in order.
type lockOrderWriter struct {
	name  string
	run   func(context.Context, *Store, *lockOrderFixture) error
	locks func(*lockOrderFixture) []lockOrderStep
	check func(*lockOrderCase, *lockOrderFixture)
}

// lockOrderCase is one bounded case.
type lockOrderCase struct {
	*testing.T
	ctx    context.Context
	cancel context.CancelFunc
	st     *Store
}

func newLockOrderCase(t *testing.T, st *Store) (*lockOrderCase, *lockOrderFixture) {
	t.Helper()
	f := &lockOrderFixture{workspace: "lock-order-" + strings.ToLower(rand.Text())}
	ctx, cancel := context.WithTimeout(store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), f.workspace), lockOrderCaseLimit)
	t.Cleanup(cancel)
	c := &lockOrderCase{T: t, ctx: ctx, cancel: cancel, st: st}
	if seeded, err := st.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: f.workspace, Repos: []config.Repo{{Name: lockOrderRepository, URL: "https://example.test/app.git", Base: "main"}}}); err != nil || !seeded {
		t.Fatalf("workspace seeded=%t err=%v", seeded, err)
	}
	environment, err := st.CreateEnvironment(ctx, store.EnvironmentInput{Name: "Production"})
	c.must("create the environment", err)
	key, err := st.IssueEnvironmentKey(ctx, environment.ID, "watcher")
	c.must("issue the key", err)
	recorded, err := st.RecordEnvironmentReport(ctx, f.environmentReport(time.Now().Add(-time.Hour)))
	if err != nil || !recorded {
		t.Fatalf("suggestion recorded=%t err=%v", recorded, err)
	}
	crate, err := st.CreateCrate(ctx, store.CrateInput{Name: "Replies"})
	c.must("create the crate", err)
	link, err := st.CreateReplyLink(ctx, crate.ID)
	c.must("create the reply link", err)
	f.environmentID, f.keyID, f.crateID, f.linkID = environment.ID, key.ID, crate.ID, link.ID
	return c, f
}

func (f *lockOrderFixture) environmentReport(at time.Time) store.EnvironmentReport {
	return store.EnvironmentReport{GitHubEnvironment: lockOrderSuggestion, Repository: lockOrderRepository, ReportedAt: at}
}

func (c *lockOrderCase) must(what string, err error) {
	c.Helper()
	if err != nil {
		c.Fatalf("%s: %v", what, err)
	}
}

// requireRows fails unless exactly want rows of the table match.
func (c *lockOrderCase) requireRows(want int, table, where string, args ...any) {
	c.Helper()
	var got int
	c.must("count "+table, c.st.db.QueryRowContext(c.ctx, `SELECT COUNT(*) FROM `+table+` WHERE `+where, args...).Scan(&got))
	if got != want {
		c.Fatalf("%s rows with %s %v = %d, want %d", table, where, args, got, want)
	}
}

// session opens a transaction on its own connection and returns the
// connection's ID, which SingleStore reports for a waiter and for a blocker.
func (c *lockOrderCase) session() (*sql.Tx, int64) {
	c.Helper()
	tx, err := c.st.db.BeginTx(c.ctx, nil)
	c.must("begin a session", err)
	c.Cleanup(func() { _ = tx.Rollback() })
	var id int64
	c.must("read the session ID", tx.QueryRowContext(c.ctx, `SELECT CONNECTION_ID()`).Scan(&id))
	return tx, id
}

// lockOrderHold is a session that holds locks until release.
type lockOrderHold struct {
	c  *lockOrderCase
	tx *sql.Tx
	id int64
}

func (c *lockOrderCase) hold(steps ...lockOrderStep) *lockOrderHold {
	c.Helper()
	tx, id := c.session()
	for _, step := range steps {
		var one int
		c.must("hold the "+step.name, tx.QueryRowContext(c.ctx, step.locking, step.args...).Scan(&one))
	}
	return &lockOrderHold{c: c, tx: tx, id: id}
}

func (h *lockOrderHold) release() {
	h.c.Helper()
	h.c.must("release the holder", h.tx.Rollback())
}

// lockOrderCall is a store call. session is its connection's ID, known from
// its first observed wait.
type lockOrderCall struct {
	name    string
	session int64
	done    chan struct{}
	err     error
}

func (c *lockOrderCase) start(name string, run func(context.Context, *Store) error) *lockOrderCall {
	c.Helper()
	call := &lockOrderCall{name: name, done: make(chan struct{})}
	c.Cleanup(func() {
		c.cancel()
		<-call.done
	})
	go func() {
		defer close(call.done)
		call.err = run(c.ctx, c.st)
	}()
	return call
}

// lockOrderWait is one blocked statement, as the server reports it.
type lockOrderWait struct {
	session, blocker int64
	statement        string
}

// waits reads the blocked statements that match the column and session.
func (c *lockOrderCase) waits(column string, session int64) []lockOrderWait {
	c.Helper()
	rows, err := c.st.db.QueryContext(c.ctx, `SELECT ID, BLOCKING_ID, QUERY_TEXT FROM information_schema.MV_BLOCKED_QUERIES WHERE `+column+`=? AND BLOCKING_ID IS NOT NULL AND QUERY_TEXT IS NOT NULL`, session)
	c.must("read blocked queries", err)
	defer rows.Close()
	var waits []lockOrderWait
	for rows.Next() {
		var wait lockOrderWait
		c.must("scan a blocked query", rows.Scan(&wait.session, &wait.blocker, &wait.statement))
		waits = append(waits, wait)
	}
	c.must("read blocked queries", rows.Err())
	return waits
}

// awaitWait returns once the server reports that a statement of the call waits
// for the blocker's session. Only the call contends with that session, so any
// statement but the step's own fails: a later update of the same row means
// that the call skipped its locking read.
func (c *lockOrderCase) awaitWait(call *lockOrderCall, blocker int64, step lockOrderStep) {
	c.Helper()
	ticker := time.NewTicker(lockOrderPoll)
	defer ticker.Stop()
	for {
		waits := c.waits("BLOCKING_ID", blocker)
		if len(waits) > 0 {
			// The blocker stays held, so a read that begins after a wait was
			// seen cannot pair that wait with an earlier statement.
			waits = c.waits("BLOCKING_ID", blocker)
		}
		for _, wait := range waits {
			if !step.matches(wait.statement) {
				c.Fatalf("%s waits for session %d in the wrong statement, want its %s %q: %+v", call.name, blocker, step.name, step.statement, wait)
			}
			call.session = wait.session
			return
		}
		select {
		case <-call.done:
			c.Fatalf("%s finished without waiting for the %s %v held by session %d: err=%v", call.name, step.name, step.args, blocker, call.err)
		case <-c.ctx.Done():
			c.Fatalf("%s never waited for the %s %v held by session %d: %v", call.name, step.name, step.args, blocker, c.ctx.Err())
		case <-ticker.C:
		}
	}
}

func (c *lockOrderCase) awaitDone(call *lockOrderCall) error {
	c.Helper()
	select {
	case <-call.done:
		return call.err
	case <-c.ctx.Done():
		c.Fatalf("%s on session %d never finished: %v", call.name, call.session, c.ctx.Err())
		return nil
	}
}

// probe tries the step's lock on its own session and returns the session that
// blocks it, or 0 when the lock was free. SingleStore has no NOWAIT, so the
// probe runs under a short deadline, and only the server's report of its wait
// counts as contention: a probe that times out unreported fails. A blocked
// probe's session is killed, because a statement that the client abandons
// keeps its place in the row's queue. KILL QUERY does not end a lock wait.
func (c *lockOrderCase) probe(step lockOrderStep) int64 {
	c.Helper()
	ctx, cancel := context.WithTimeout(c.ctx, lockOrderProbeLimit)
	defer cancel()
	tx, id := c.session()
	acquired := make(chan error, 1)
	go func() {
		var one int
		acquired <- tx.QueryRowContext(ctx, lockOrderProbeTag+step.locking, step.args...).Scan(&one)
	}()
	ticker := time.NewTicker(lockOrderPoll)
	defer ticker.Stop()
	for {
		select {
		case err := <-acquired:
			c.must("probe the "+step.name, err)
			c.must("release the probe", tx.Rollback())
			return 0
		case <-ticker.C:
		}
		for _, wait := range c.waits("ID", id) {
			if !strings.HasPrefix(wait.statement, lockOrderProbeTag) {
				c.Fatalf("probe session %d of the %s waits in another statement: %+v", id, step.name, wait)
			}
			cancel()
			<-acquired
			// 1094 says that the server has already dropped the session.
			_, err := c.st.db.ExecContext(c.ctx, `KILL CONNECTION `+strconv.FormatInt(id, 10))
			var gone *mysql.MySQLError
			if !errors.As(err, &gone) || gone.Number != 1094 {
				c.must("kill the probe", err)
			}
			return wait.blocker
		}
	}
}

func lockOrderWriters() []lockOrderWriter {
	claimed := func(rest ...func(*lockOrderFixture) lockOrderStep) func(*lockOrderFixture) []lockOrderStep {
		return func(f *lockOrderFixture) []lockOrderStep {
			steps := []lockOrderStep{f.environmentClaim()}
			for _, step := range rest {
				steps = append(steps, step(f))
			}
			return steps
		}
	}
	revision := func(f *lockOrderFixture) lockOrderStep { return f.environmentUpdate("revision=") }
	linkLocks := func(f *lockOrderFixture) []lockOrderStep { return f.crateLocks(f.crateID) }
	linkRevoked := func(c *lockOrderCase, f *lockOrderFixture) {
		c.requireRows(1, `crate_reply_links`, `workspace_id=? AND id=? AND revoked_at IS NOT NULL`, f.workspace, f.linkID)
	}
	return []lockOrderWriter{
		{
			name: "create environment",
			run: func(ctx context.Context, st *Store, f *lockOrderFixture) error {
				created, err := st.CreateEnvironment(ctx, store.EnvironmentInput{Name: "Staging"})
				f.issuedID = created.ID
				return err
			},
			locks: claimed(),
			check: func(c *lockOrderCase, f *lockOrderFixture) {
				c.requireRows(1, `environments`, `workspace_id=? AND id=? AND name='Staging'`, f.workspace, f.issuedID)
			},
		},
		{
			name: "update environment",
			run: func(ctx context.Context, st *Store, f *lockOrderFixture) error {
				name := "Renamed"
				_, err := st.UpdateEnvironment(ctx, f.environmentID, store.EnvironmentPatch{Name: &name})
				return err
			},
			locks: claimed(func(f *lockOrderFixture) lockOrderStep { return f.environmentUpdate("name=") }),
			check: func(c *lockOrderCase, f *lockOrderFixture) {
				c.requireRows(1, `environments`, `workspace_id=? AND id=? AND name='Renamed'`, f.workspace, f.environmentID)
			},
		},
		{
			name: "issue key",
			run: func(ctx context.Context, st *Store, f *lockOrderFixture) error {
				issued, err := st.IssueEnvironmentKey(ctx, f.environmentID, "fresh")
				f.issuedID = issued.ID
				return err
			},
			locks: claimed(revision),
			check: func(c *lockOrderCase, f *lockOrderFixture) {
				c.requireRows(1, `environment_keys`, `workspace_id=? AND environment_id=? AND id=? AND label='fresh' AND revoked_at IS NULL`, f.workspace, f.environmentID, f.issuedID)
			},
		},
		{
			name: "revoke key",
			run: func(ctx context.Context, st *Store, f *lockOrderFixture) error {
				return st.RevokeEnvironmentKey(ctx, f.environmentID, f.keyID)
			},
			locks: claimed((*lockOrderFixture).keyRead, revision),
			check: func(c *lockOrderCase, f *lockOrderFixture) {
				c.requireRows(1, `environment_keys`, `workspace_id=? AND id=? AND revoked_at IS NOT NULL`, f.workspace, f.keyID)
			},
		},
		{
			name: "suggestion report",
			run: func(ctx context.Context, st *Store, f *lockOrderFixture) error {
				recorded, err := st.RecordEnvironmentReport(ctx, f.environmentReport(time.Now()))
				if err == nil && !recorded {
					return errors.New("the newer report was not recorded")
				}
				return err
			},
			locks: claimed((*lockOrderFixture).suggestion),
			check: func(c *lockOrderCase, f *lockOrderFixture) {
				c.requireRows(1, `environment_suggestions`, `workspace_id=? AND ignored=0 AND last_reported_at>?`, f.workspace, time.Now().Add(-time.Minute))
			},
		},
		{
			name: "ignore suggestion",
			run: func(ctx context.Context, st *Store, f *lockOrderFixture) error {
				return st.IgnoreEnvironmentSuggestion(ctx, lockOrderSuggestion)
			},
			locks: claimed((*lockOrderFixture).suggestion),
			check: func(c *lockOrderCase, f *lockOrderFixture) {
				c.requireRows(1, `environment_suggestions`, `workspace_id=? AND ignored=1`, f.workspace)
			},
		},
		{
			name: "GitHub deploy",
			run: func(ctx context.Context, st *Store, f *lockOrderFixture) error {
				recorded, err := st.RecordFeedbackGitHubDeploy(ctx, store.FeedbackGitHubDeploy{EnvironmentID: f.environmentID, Repository: lockOrderRepository, Commit: strings.Repeat("a", 40), ReportedAt: time.Now()})
				if err == nil && !recorded {
					return errors.New("the deploy was not recorded")
				}
				return err
			},
			locks: claimed(revision),
			check: func(c *lockOrderCase, f *lockOrderFixture) {
				c.requireRows(1, `feedback_deploys`, `workspace_id=? AND environment_id=?`, f.workspace, f.environmentID)
			},
		},
		{
			name: "signal",
			run: func(ctx context.Context, st *Store, f *lockOrderFixture) error {
				return st.RecordFeedbackSignal(ctx, f.signal())
			},
			locks: claimed((*lockOrderFixture).keyLastUse, revision),
			check: func(c *lockOrderCase, f *lockOrderFixture) {
				c.requireRows(1, `feedback_signals`, `workspace_id=? AND environment_id=?`, f.workspace, f.environmentID)
				c.requireRows(1, `feedback_accepted_signals`, `workspace_id=? AND environment_id=?`, f.workspace, f.environmentID)
				c.requireRows(1, `environment_keys`, `workspace_id=? AND id=? AND last_used_at IS NOT NULL`, f.workspace, f.keyID)
			},
		},
		{
			name: "report",
			run: func(ctx context.Context, st *Store, f *lockOrderFixture) error {
				return ingestErr(st.RecordFeedbackReports(ctx, f.reports()))
			},
			locks: claimed((*lockOrderFixture).keyLastUse, revision),
			check: func(c *lockOrderCase, f *lockOrderFixture) {
				c.requireRows(1, `feedback_reports`, `workspace_id=? AND environment_id=?`, f.workspace, f.environmentID)
				c.requireRows(1, `environment_keys`, `workspace_id=? AND id=? AND last_used_at IS NOT NULL`, f.workspace, f.keyID)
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
				c.requireRows(1, `crate_reply_links`, `workspace_id=? AND crate_id=? AND id=? AND revoked_at IS NULL`, f.workspace, f.crateID, f.issuedID)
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
				c.requireRows(1, `crates`, `workspace_id=? AND id=? AND state='closed'`, f.workspace, f.crateID)
				linkRevoked(c, f)
			},
		},
		{
			name: "reply message",
			run: func(ctx context.Context, st *Store, f *lockOrderFixture) error {
				_, err := st.RecordReplyMessage(ctx, f.message())
				return err
			},
			locks: func(f *lockOrderFixture) []lockOrderStep {
				return append([]lockOrderStep{f.environmentClaim()}, f.crateLocks(f.linkID)...)
			},
			check: func(c *lockOrderCase, f *lockOrderFixture) {
				c.requireRows(1, `feedback_reports`, `workspace_id=? AND source_label=?`, f.workspace, f.linkID)
			},
		},
	}
}

// TestFeedbackLockOrderIntegration holds each lock of the environment,
// feedback, reply-link, and reply-message writers in turn. SingleStore must
// report the writer waiting in the statement that takes that lock, with every
// earlier lock held by the writer's session and the next one free, so a
// skipped or reversed lock fails. A claim row and a data row are separate
// steps. It then proves that a request which waits behind a revocation is
// refused after the commit and stores nothing (component-persistence, Lock
// order rule 4 and invariant 8; component-environments invariant 6;
// component-reply-links invariants 2, 4, and 5).
func TestFeedbackLockOrderIntegration(t *testing.T) {
	st := integrationStore(t)

	for _, w := range lockOrderWriters() {
		for k, named := range w.locks(&lockOrderFixture{}) {
			t.Run(w.name+"/waits for the "+named.name, func(t *testing.T) {
				c, f := newLockOrderCase(t, st)
				locks := w.locks(f)
				// The writer's own order must be free to take before lock k.
				c.hold(locks[:k]...).release()
				blocker := c.hold(locks[k])
				call := c.start(w.name, func(ctx context.Context, st *Store) error { return w.run(ctx, st, f) })
				c.awaitWait(call, blocker.id, locks[k])
				for _, earlier := range locks[:k] {
					if holder := c.probe(earlier); holder != call.session {
						c.Fatalf("%s on session %d waits for the %s and does not hold the %s %v: blocking session %d", w.name, call.session, locks[k].name, earlier.name, earlier.args, holder)
					}
				}
				if k+1 < len(locks) {
					if holder := c.probe(locks[k+1]); holder != 0 {
						c.Fatalf("%s on session %d waits for the %s, and session %d already holds the %s %v", w.name, call.session, locks[k].name, holder, locks[k+1].name, locks[k+1].args)
					}
				}
				blocker.release()
				c.must(w.name, c.awaitDone(call))
				w.check(c, f)
			})
		}
	}

	revokeKey := func(ctx context.Context, st *Store, f *lockOrderFixture) error {
		return st.RevokeEnvironmentKey(ctx, f.environmentID, f.keyID)
	}
	revokeLink := func(ctx context.Context, st *Store, f *lockOrderFixture) error {
		_, err := st.RevokeReplyLink(ctx, f.crateID)
		return err
	}
	keyRevoked := func(c *lockOrderCase, f *lockOrderFixture) {
		c.requireRows(1, `environment_keys`, `workspace_id=? AND id=? AND revoked_at IS NOT NULL AND last_used_at IS NULL`, f.workspace, f.keyID)
	}
	revision := func(f *lockOrderFixture) lockOrderStep { return f.environmentUpdate("revision=") }
	for _, race := range []struct {
		name    string
		revoke  func(context.Context, *Store, *lockOrderFixture) error
		last    func(*lockOrderFixture) lockOrderStep // the revocation's last lock
		request func(context.Context, *Store, *lockOrderFixture) error
		behind  func(*lockOrderFixture) lockOrderStep // the lock the request waits for
		want    error
		revoked func(*lockOrderCase, *lockOrderFixture)
	}{
		{"signal behind a key revocation", revokeKey, revision,
			func(ctx context.Context, st *Store, f *lockOrderFixture) error {
				return st.RecordFeedbackSignal(ctx, f.signal())
			},
			(*lockOrderFixture).environmentClaim, store.ErrInvalidEnvironmentKey, keyRevoked},
		{"report behind a key revocation", revokeKey, revision,
			func(ctx context.Context, st *Store, f *lockOrderFixture) error {
				return ingestErr(st.RecordFeedbackReports(ctx, f.reports()))
			},
			(*lockOrderFixture).environmentClaim, store.ErrInvalidEnvironmentKey, keyRevoked},
		{"reply message behind a link revocation", revokeLink, func(f *lockOrderFixture) lockOrderStep { return f.link(f.crateID) },
			func(ctx context.Context, st *Store, f *lockOrderFixture) error {
				_, err := st.RecordReplyMessage(ctx, f.message())
				return err
			},
			(*lockOrderFixture).crateClaim, store.ErrReplyLinkRevoked,
			func(c *lockOrderCase, f *lockOrderFixture) {
				c.requireRows(1, `crate_reply_links`, `workspace_id=? AND id=? AND revoked_at IS NOT NULL`, f.workspace, f.linkID)
			}},
	} {
		t.Run(race.name, func(t *testing.T) {
			c, f := newLockOrderCase(t, st)
			holder := c.hold(race.last(f))
			revoke := c.start("revocation", func(ctx context.Context, st *Store) error { return race.revoke(ctx, st, f) })
			c.awaitWait(revoke, holder.id, race.last(f))
			request := c.start(race.name, func(ctx context.Context, st *Store) error { return race.request(ctx, st, f) })
			c.awaitWait(request, revoke.session, race.behind(f))
			holder.release()
			c.must("revocation", c.awaitDone(revoke))
			if err := c.awaitDone(request); !errors.Is(err, race.want) {
				c.Fatalf("%s: the request on session %d returned err=%v after the revocation committed, want %v", race.name, request.session, err, race.want)
			}
			race.revoked(c, f)
			for _, table := range []string{`feedback_signals`, `feedback_accepted_signals`, `feedback_reports`} {
				c.requireRows(0, table, `workspace_id=?`, f.workspace)
			}
		})
	}
}
