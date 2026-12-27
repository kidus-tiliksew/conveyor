package postgres

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// bootstrapFixture is one workspace in its own schema, with the settings that
// it holds now and the settings that a person saves.
type bootstrapFixture struct {
	st            *Store
	ctx           context.Context
	workspace     string
	current, next *config.Config
	// currentText and nextText are the stored texts of the two settings.
	currentText, nextText string
}

func newBootstrapFixture(t *testing.T) *bootstrapFixture {
	t.Helper()
	const workspace = "bootstrap"
	system := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace)
	ctx, cancel := context.WithTimeout(system, time.Minute)
	t.Cleanup(cancel)
	f := &bootstrapFixture{st: newInstalledIdentityStore(t, 0), ctx: ctx, workspace: workspace}
	parse := func(bounces string) (*config.Config, string) {
		cfg, err := config.ParseWorkspaceDocument([]byte("workspace: "+workspace+"\nmax_bounces: "+bounces+"\nrepos:\n  - name: repo\n    url: https://example.test/repo\n    base: main\n"), isolationConfig(workspace), "test settings")
		if err != nil {
			t.Fatal(err)
		}
		text, err := config.MarshalPolicyDocument(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return cfg, string(text)
	}
	f.current, f.currentText = parse("4")
	f.next, f.nextText = parse("7")
	if seeded, err := f.st.BootstrapWorkspaceConfig(ctx, f.current); err != nil || !seeded {
		t.Fatalf("seed the workspace: seeded=%t err=%v", seeded, err)
	}
	if text, version, _ := f.row(t); text != f.currentText || version != 1 {
		t.Fatalf("the seeded row has version %d and the text\n%s\nwant\n%s", version, text, f.currentText)
	}
	return f
}

// row returns the stored text, its version number, and the transaction that
// last wrote the row. A row lock leaves that transaction as it is, and every
// update changes it, also one that writes equal values.
func (f *bootstrapFixture) row(t *testing.T) (text string, version int64, writer string) {
	t.Helper()
	if err := f.st.pool.QueryRow(f.ctx, `SELECT config_yaml,config_version,xmin::text FROM workspaces WHERE id=$1`, f.workspace).Scan(&text, &version, &writer); err != nil {
		t.Fatal(err)
	}
	return text, version, writer
}

// age stores a text that a start has to rewrite.
func (f *bootstrapFixture) age(t *testing.T, text string) {
	t.Helper()
	if text == f.currentText {
		t.Fatal("the old text equals the current one")
	}
	if _, err := f.st.pool.Exec(f.ctx, `UPDATE workspaces SET config_yaml=$1 WHERE id=$2`, text, f.workspace); err != nil {
		t.Fatal(err)
	}
}

// bootstrapCall is one store call that runs on its own session.
type bootstrapCall struct {
	pid  int32
	done chan struct{}
	err  error
}

func (f *bootstrapFixture) run(session *Store, pid int32, call func(*Store) error) *bootstrapCall {
	c := &bootstrapCall{pid: pid, done: make(chan struct{})}
	go func() {
		defer close(c.done)
		c.err = call(session)
	}()
	return c
}

func (f *bootstrapFixture) start(session *Store) error {
	seeded, err := session.BootstrapWorkspaceConfig(f.ctx, f.current)
	if err == nil && seeded {
		return errors.New("the start seeded the workspace again")
	}
	return err
}

func (f *bootstrapFixture) save(session *Store) error {
	receipt, err := session.UpdateWorkspaceConfig(f.ctx, 1, f.next)
	if err == nil && receipt.Version != 2 {
		return errors.New("the save did not make version 2")
	}
	return err
}

// settle returns the statement in which c waits for exactly the session
// blocker, as the database's own lock state shows it. It returns an empty
// statement when c finishes first, so that the caller can still look at the
// row that the call left.
func (f *bootstrapFixture) settle(t *testing.T, c *bootstrapCall, blocker int32) string {
	t.Helper()
	for {
		select {
		case <-c.done:
			return ""
		case <-f.ctx.Done():
			t.Fatalf("session %d neither waited nor finished: %v", c.pid, f.ctx.Err())
		default:
		}
		var statement string
		var blockers []int32
		err := f.st.pool.QueryRow(f.ctx, `SELECT a.query,pg_blocking_pids(a.pid) FROM pg_locks l JOIN pg_stat_activity a ON a.pid=l.pid WHERE a.pid=$1 AND NOT l.granted`, c.pid).Scan(&statement, &blockers)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && len(blockers) == 0 {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(blockers, []int32{blocker}) {
			t.Fatalf("session %d waits for %v in %q, want session %d", c.pid, blockers, statement, blocker)
		}
		return statement
	}
}

func (f *bootstrapFixture) finish(t *testing.T, what string, c *bootstrapCall) {
	t.Helper()
	select {
	case <-c.done:
	case <-f.ctx.Done():
		t.Fatalf("%s did not finish: %v", what, f.ctx.Err())
	}
	if c.err != nil {
		t.Fatalf("%s: %v", what, c.err)
	}
}

// gate stops the write of the settings row by the session pid until the
// returned function runs, and returns the session that it waits for. The
// trigger fires once for the statement, before PostgreSQL locks a row for it,
// so the session then holds only the row locks that it took earlier itself.
func (f *bootstrapFixture) gate(t *testing.T, pid int32) (holder int32, open func()) {
	t.Helper()
	if _, err := f.st.pool.Exec(f.ctx, `CREATE TABLE write_gate(pid int PRIMARY KEY);
		CREATE FUNCTION wait_at_write_gate() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM 1 FROM write_gate WHERE pid=pg_backend_pid() FOR UPDATE; RETURN NULL; END $$;
		CREATE TRIGGER write_gate BEFORE UPDATE ON workspaces FOR EACH STATEMENT EXECUTE FUNCTION wait_at_write_gate()`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.pool.Exec(f.ctx, `INSERT INTO write_gate VALUES($1)`, pid); err != nil {
		t.Fatal(err)
	}
	session, holder := accountSession(t, f.st)
	tx, err := session.pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tx.Rollback(context.Background()) }) //nolint:errcheck
	if _, err := tx.Exec(f.ctx, `SELECT 1 FROM write_gate FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	return holder, func() {
		t.Helper()
		if err := tx.Rollback(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
}

// TestStartKeepsConcurrentSaveIntegration: a save and a start of another server
// meet on the settings row, and the saved text and its version stay together
// whichever of them has the row first. The row holds an old text, so the start
// has something to write.
func TestStartKeepsConcurrentSaveIntegration(t *testing.T) {
	for _, tc := range []struct {
		name, first, second string
	}{
		{"the start waits for the save", "save", "start"},
		{"the save waits for the start", "start", "save"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBootstrapFixture(t)
			f.age(t, f.currentText+"harnesses: [{name: codex}]\n")
			calls := map[string]func(*Store) error{"save": f.save, "start": f.start}
			session, pid := accountSession(t, f.st)
			holder, open := f.gate(t, pid)
			// The first call has read the settings row and stops before its
			// write.
			first := f.run(session, pid, calls[tc.first])
			if statement := f.settle(t, first, holder); !strings.Contains(statement, "UPDATE workspaces") {
				t.Fatalf("the %s waits in %q, want its write of the settings row", tc.first, statement)
			}
			session, pid = accountSession(t, f.st)
			second := f.run(session, pid, calls[tc.second])
			statement := f.settle(t, second, first.pid)
			open()
			f.finish(t, "the "+tc.first, first)
			f.finish(t, "the "+tc.second, second)
			if text, version, _ := f.row(t); text != f.nextText || version != 2 {
				t.Fatalf("the start replaced the saved settings: version %d has the text\n%s\nwant version 2 with\n%s", version, text, f.nextText)
			}
			if !strings.Contains(statement, "FROM workspaces") || !strings.Contains(statement, "FOR UPDATE") {
				t.Fatalf("the %s waited in %q, want its lock of the settings row", tc.second, statement)
			}
		})
	}
}

// TestStartWritesOnlyOldSettingsIntegration: a start leaves a current row as it
// is, and rewrites an old row once.
func TestStartWritesOnlyOldSettingsIntegration(t *testing.T) {
	for _, tc := range []struct {
		name string
		old  func(current string) string
	}{
		{"a removed key", func(current string) string { return current + "harnesses: [{name: codex}]\n" }},
		{"an empty base branch", func(current string) string { return strings.Replace(current, "base: main", `base: ""`, 1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBootstrapFixture(t)
			// start runs one start and reports whether it updated the row.
			start := func() bool {
				t.Helper()
				_, _, before := f.row(t)
				if err := f.start(f.st); err != nil {
					t.Fatal(err)
				}
				text, version, after := f.row(t)
				if text != f.currentText || version != 1 {
					t.Fatalf("the start left version %d with the text\n%s\nwant version 1 with\n%s", version, text, f.currentText)
				}
				return after != before
			}
			if start() {
				t.Fatal("a start updated a current row")
			}
			f.age(t, tc.old(f.currentText))
			if !start() {
				t.Fatal("a start did not rewrite an old row")
			}
			if start() {
				t.Fatal("the next start updated the row again")
			}
		})
	}
}
