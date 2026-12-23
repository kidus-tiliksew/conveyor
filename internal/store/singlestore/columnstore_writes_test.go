package singlestore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// rowWriteConnector answers like a server holding the rows named in present
// and records every write, so a test can see whether a columnstore table with
// no unique key was updated in place or received one new row. The first
// hiddenReads artifact reads miss a present artifact, as when the lock row's
// commit becomes visible before the artifact row's.
type rowWriteConnector struct {
	present     map[string]bool // table -> a row with the requested id exists
	holder      string          // holder on the claimed lock row
	hiddenReads int
	writes      []string
}

func (c *rowWriteConnector) sees(table string) bool {
	if table == "artifacts" && c.hiddenReads > 0 {
		c.hiddenReads--
		return false
	}
	return c.present[table]
}

func (c *rowWriteConnector) Connect(context.Context) (driver.Conn, error) {
	return &rowWriteConn{c}, nil
}
func (c *rowWriteConnector) Driver() driver.Driver { return scriptedDriver{} }

type rowWriteConn struct{ c *rowWriteConnector }

func (*rowWriteConn) Prepare(string) (driver.Stmt, error)      { return nil, errors.New("unused") }
func (*rowWriteConn) Close() error                             { return nil }
func (*rowWriteConn) Begin() (driver.Tx, error)                { return rowWriteTx{}, nil }
func (*rowWriteConn) CheckNamedValue(*driver.NamedValue) error { return nil }

func (w *rowWriteConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "SELECT holder FROM conveyor_locks") {
		return &rowWriteRows{values: []driver.Value{w.c.holder}}, nil
	}
	if strings.HasPrefix(query, "SELECT 1 FROM ") && strings.Contains(query, "AND id=? LIMIT 1") {
		table := strings.Fields(query)[3]
		if !w.c.sees(table) {
			return &rowWriteRows{}, nil
		}
	}
	if strings.HasPrefix(query, "SELECT name,content_type,size_bytes,created_at FROM artifacts ") {
		if !w.c.sees("artifacts") {
			return &rowWriteRows{}, nil
		}
		return &rowWriteRows{columns: []string{"name", "content_type", "size_bytes", "created_at"}, values: []driver.Value{"stored.txt", "text/plain", int64(5), time.Unix(0, 0).UTC()}}, nil
	}
	return &rowWriteRows{values: []driver.Value{int64(1)}}, nil
}

func (w *rowWriteConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	w.c.writes = append(w.c.writes, query)
	return driver.RowsAffected(1), nil
}

type rowWriteTx struct{}

func (rowWriteTx) Commit() error   { return nil }
func (rowWriteTx) Rollback() error { return nil }

type rowWriteRows struct {
	columns []string
	values  []driver.Value
	done    bool
}

func (r *rowWriteRows) Columns() []string {
	if r.columns != nil {
		return r.columns
	}
	return []string{"value"}
}
func (*rowWriteRows) Close() error { return nil }
func (r *rowWriteRows) Next(dest []driver.Value) error {
	if r.done || r.values == nil {
		return io.EOF
	}
	r.done = true
	copy(dest, r.values)
	return nil
}

func runRowWrite(t *testing.T, c *rowWriteConnector, fn func(context.Context, *sql.Tx) error) []string {
	t.Helper()
	db := sql.OpenDB(c)
	t.Cleanup(func() { db.Close() })
	ctx := store.WithWorkspace(context.Background(), "ws")
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err = fn(ctx, tx); err != nil {
		t.Fatal(err)
	}
	return c.writes
}

// writesTo returns the writes that target table, skipping lock bookkeeping.
func writesTo(writes []string, table string) []string {
	var out []string
	for _, w := range writes {
		if strings.Contains(w, " "+table+" ") || strings.Contains(w, " "+table+"(") {
			out = append(out, w)
		}
	}
	return out
}

func TestColumnstoreRowWritesUpdateOrInsertWithoutUniqueKey(t *testing.T) {
	delivery := core.VerificationDelivery{WorkspaceID: "ws", ID: "d1", TaskID: "t1", Repository: "o/r", PullRequestNumber: 7, Generation: 1, State: "pending"}
	for _, tc := range []struct {
		name, table string
		present     bool
		write       func(context.Context, *sql.Tx) error
		want        string
	}{
		{"new context", "verification_contexts", false, putVerificationRow("verification_contexts"), "INSERT INTO verification_contexts "},
		{"stored context", "verification_contexts", true, putVerificationRow("verification_contexts"), "UPDATE verification_contexts SET state=?,body=?"},
		{"new attempt", "verification_attempts", false, putVerificationRow("verification_attempts"), "INSERT INTO verification_attempts "},
		{"stored attempt", "verification_attempts", true, putVerificationRow("verification_attempts"), "UPDATE verification_attempts SET state=?,body=?"},
		{"new delivery", "verification_publication_deliveries", false, func(ctx context.Context, tx *sql.Tx) error { return putDelivery(ctx, tx, delivery) }, "INSERT INTO verification_publication_deliveries("},
		{"stored delivery", "verification_publication_deliveries", true, func(ctx context.Context, tx *sql.Tx) error { return putDelivery(ctx, tx, delivery) }, "UPDATE verification_publication_deliveries SET state=?,body=?,next_attempt_at=?"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &rowWriteConnector{present: map[string]bool{tc.table: tc.present}}
			got := writesTo(runRowWrite(t, c, tc.write), tc.table)
			if len(got) != 1 || !strings.HasPrefix(got[0], tc.want) {
				t.Fatalf("writes = %q, want one starting %q", got, tc.want)
			}
			if strings.Contains(got[0], "ON DUPLICATE KEY") || strings.Contains(got[0], "INSERT IGNORE") {
				t.Fatalf("write needs a unique key: %q", got[0])
			}
		})
	}
}

func putVerificationRow(table string) func(context.Context, *sql.Tx) error {
	return func(ctx context.Context, tx *sql.Tx) error {
		return verificationPutTx(ctx, tx, "ws", store.VerificationRow{Table: table, ID: "r1", TaskID: "t1", ContextID: "c1", LogicalKey: "k", State: "running", Body: []byte(`{}`)})
	}
}

func TestInsertArtifactStoresOnce(t *testing.T) {
	artifact := core.Artifact{ID: "a1", Workspace: "ws", Name: "n", ContentType: "text/plain", SizeBytes: 1, CreatedAt: time.Unix(0, 0).UTC()}
	for _, tc := range []struct {
		name    string
		present bool
		holder  string
		inserts int
		marks   int
	}{
		{"new artifact is inserted and marked", false, "", 1, 1},
		{"stored artifact without mark is marked only", true, "", 0, 1},
		{"marked artifact is left alone", true, artifactStoredHolder, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &rowWriteConnector{present: map[string]bool{"artifacts": tc.present}, holder: tc.holder}
			writes := runRowWrite(t, c, func(ctx context.Context, tx *sql.Tx) error {
				return insertArtifactTx(ctx, tx, artifact, []byte("x"))
			})
			inserts, marks := 0, 0
			for _, w := range writes {
				if strings.HasPrefix(w, "INSERT INTO artifacts(") {
					inserts++
				}
				if strings.HasPrefix(w, "INSERT IGNORE") || strings.Contains(w, "artifacts") && strings.Contains(w, "ON DUPLICATE KEY") {
					t.Fatalf("artifact write needs a unique key: %q", w)
				}
				if strings.HasPrefix(w, "UPDATE conveyor_locks SET holder") {
					marks++
				}
			}
			if inserts != tc.inserts || marks != tc.marks {
				t.Fatalf("inserts=%d marks=%d, want %d and %d; writes %q", inserts, marks, tc.inserts, tc.marks, writes)
			}
		})
	}
}

// A duplicate upload whose lock carries the stored mark waits until the
// artifact row is visible and returns the stored metadata, writing nothing.
// When the row stays invisible past the wait limit, the upload returns
// store.ErrRetryable and still writes no second artifact row.
func TestCreateArtifactWaitsForMarkedArtifact(t *testing.T) {
	previous := claimedRecordWaitLimit
	claimedRecordWaitLimit = 20 * time.Millisecond
	t.Cleanup(func() { claimedRecordWaitLimit = previous })
	upload := core.Artifact{Name: "again.txt", ContentType: "text/plain", TaskID: "t1"}
	for _, tc := range []struct {
		name        string
		hiddenReads int
		wantErr     error
	}{
		{"row becomes visible after two misses", 2, nil},
		{"row stays invisible", 1 << 30, store.ErrRetryable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &rowWriteConnector{present: map[string]bool{"artifacts": true}, holder: artifactStoredHolder, hiddenReads: tc.hiddenReads}
			db := sql.OpenDB(c)
			t.Cleanup(func() { db.Close() })
			ctx := store.WithWorkspace(context.Background(), "ws")
			got, err := (&Store{db: db}).CreateArtifact(ctx, upload, []byte("hello"))
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr == nil {
				if c.hiddenReads != 0 {
					t.Fatalf("returned with %d misses left, want a read after the row became visible", c.hiddenReads)
				}
				if got.Name != "stored.txt" || got.SizeBytes != 5 {
					t.Fatalf("artifact = %+v, want the stored metadata", got)
				}
			}
			for _, w := range c.writes {
				if strings.HasPrefix(w, "INSERT INTO artifacts(") || strings.HasPrefix(w, "UPDATE conveyor_locks SET holder") {
					t.Fatalf("duplicate upload wrote %q", w)
				}
			}
		})
	}
}

// evidenceLinkConnector answers like a server whose evidence link row becomes
// visible only after hiddenReads reads, although its lock row already carries
// the committed mark. It keeps one holder for each lock key.
type evidenceLinkConnector struct {
	linked      bool
	linkMarked  bool
	hiddenReads int
	linkReads   int
	writes      []string
	marks       []string
}

func (c *evidenceLinkConnector) Connect(context.Context) (driver.Conn, error) {
	return &evidenceLinkConn{c: c}, nil
}
func (c *evidenceLinkConnector) Driver() driver.Driver { return scriptedDriver{} }

type evidenceLinkConn struct {
	rowWriteConn
	c *evidenceLinkConnector
}

func (w *evidenceLinkConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	switch {
	case strings.Contains(query, "SELECT holder FROM conveyor_locks"):
		holder := artifactStoredHolder
		if args[0].Value == lockRowKey(evidenceLinkKey(evidenceLinkArtifact)) {
			if holder = ""; w.c.linkMarked {
				holder = evidenceLinkedHolder
			}
		}
		return &rowWriteRows{values: []driver.Value{holder}}, nil
	case strings.Contains(query, "FROM artifact_links"):
		w.c.linkReads++
		if !w.c.linked || w.c.linkReads <= w.c.hiddenReads {
			return &rowWriteRows{}, nil
		}
	}
	return &rowWriteRows{values: []driver.Value{int64(1)}}, nil
}

func (w *evidenceLinkConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if strings.HasPrefix(query, "UPDATE conveyor_locks SET holder") {
		w.c.marks = append(w.c.marks, args[0].Value.(string))
	} else {
		w.c.writes = append(w.c.writes, query)
	}
	return driver.RowsAffected(1), nil
}

var evidenceLinkArtifact = core.Artifact{ID: "a1", Workspace: "ws", Name: "n.png", ContentType: "image/png", SizeBytes: 1, TaskID: "t1", Role: core.ArtifactRoleVerificationEvidence, CreatedAt: time.Unix(0, 0).UTC()}

// TestEvidenceLinkWait: an evidence link whose lock carries the committed mark
// is waited for and never inserted again, and one that stays invisible gives
// store.ErrRetryable with nothing written. A repeated finalize waits for the
// same row. A new link is inserted once and marked, and an unmarked stored one
// is only marked (component-persistence).
func TestEvidenceLinkWait(t *testing.T) {
	previous := claimedRecordWaitLimit
	claimedRecordWaitLimit = 20 * time.Millisecond
	t.Cleanup(func() { claimedRecordWaitLimit = previous })
	link := func(ctx context.Context, tx *sql.Tx) error {
		return insertArtifactTx(ctx, tx, evidenceLinkArtifact, []byte("x"))
	}
	replay := func(ctx context.Context, tx *sql.Tx) error {
		return (&implementerUploadRows{ctx: ctx, tx: tx, workspace: "ws"}).ConfirmArtifact(evidenceLinkArtifact)
	}
	for _, tc := range []struct {
		name           string
		linked, marked bool
		hiddenReads    int
		run            func(context.Context, *sql.Tx) error
		inserts, marks int
		reads          int
		wantErr        error
	}{
		{"a new link is inserted and marked", false, false, 0, link, 1, 1, 1, nil},
		{"a stored link without a mark is marked only", true, false, 0, link, 0, 1, 1, nil},
		{"a marked link becomes visible after two misses", true, true, 2, link, 0, 0, 3, nil},
		{"a marked link stays invisible", true, true, 1 << 30, link, 0, 0, 0, store.ErrRetryable},
		{"a repeated finalize waits for its link", true, true, 2, replay, 0, 0, 3, nil},
		{"a repeated finalize whose link stays invisible", true, true, 1 << 30, replay, 0, 0, 0, store.ErrRetryable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &evidenceLinkConnector{linked: tc.linked, linkMarked: tc.marked, hiddenReads: tc.hiddenReads}
			err := runInScriptedTx(t, c, tc.run)
			if !errors.Is(err, tc.wantErr) || tc.wantErr == nil && err != nil {
				t.Fatalf("err = %v, want %v; link inserts=%d", err, tc.wantErr, len(writesTo(c.writes, "artifact_links")))
			}
			if inserts := len(writesTo(c.writes, "artifact_links")); inserts != tc.inserts || len(c.writes) != tc.inserts || len(c.marks) != tc.marks {
				t.Fatalf("link inserts=%d marks=%q writes=%q, want %d inserts and %d marks", inserts, c.marks, c.writes, tc.inserts, tc.marks)
			}
			if tc.wantErr == nil && c.linkReads != tc.reads {
				t.Fatalf("link reads=%d, want %d", c.linkReads, tc.reads)
			}
			if tc.wantErr != nil && c.linkReads < 2 {
				t.Fatalf("link reads=%d, want a wait of several reads", c.linkReads)
			}
		})
	}
}

// runInScriptedTx runs fn in one transaction of a scripted server.
func runInScriptedTx(t *testing.T, connector driver.Connector, fn func(context.Context, *sql.Tx) error) error {
	t.Helper()
	db := sql.OpenDB(connector)
	t.Cleanup(func() { db.Close() })
	ctx := store.WithWorkspace(context.Background(), "ws")
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	return fn(ctx, tx)
}

// uploadManifestConnector answers like a server that shows the revisions of
// one upload manifest in turn, the last one for every later read.
type uploadManifestConnector struct {
	holder  string
	headers []string // "" is a row that is not visible
	reads   int
}

func (c *uploadManifestConnector) Connect(context.Context) (driver.Conn, error) {
	return &uploadManifestConn{c: c}, nil
}
func (c *uploadManifestConnector) Driver() driver.Driver { return scriptedDriver{} }

type uploadManifestConn struct {
	rowWriteConn
	c *uploadManifestConnector
}

func (w *uploadManifestConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(query, "FROM conveyor_locks") {
		return &rowWriteRows{values: []driver.Value{w.c.holder}}, nil
	}
	header := w.c.headers[min(w.c.reads, len(w.c.headers)-1)]
	w.c.reads++
	if header == "" {
		return &rowWriteRows{}, nil
	}
	return &rowWriteRows{values: []driver.Value{[]byte(header)}}, nil
}

// TestEvidenceUploadManifestWait: an upload reads its manifest only at the
// revision that the attempt's claim row names, so an older or an unseen row
// never decides that a chunk is new (component-persistence).
func TestEvidenceUploadManifestWait(t *testing.T) {
	previous := claimedRecordWaitLimit
	claimedRecordWaitLimit = 20 * time.Millisecond
	t.Cleanup(func() { claimedRecordWaitLimit = previous })
	for _, tc := range []struct {
		name     string
		holder   string
		headers  []string
		revision int64
		reads    int
		wantErr  error
	}{
		{"no upload yet", "", []string{""}, 0, 1, nil},
		{"the marked revision is visible", "3", []string{`{"revision":3}`}, 3, 1, nil},
		{"an unseen and an older row come first", "3", []string{"", `{"revision":2}`, `{"revision":3}`}, 3, 3, nil},
		{"the marked revision stays invisible", "3", []string{`{"revision":2}`}, 0, 0, store.ErrRetryable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &uploadManifestConnector{holder: tc.holder, headers: tc.headers}
			var manifest store.ImplementerUploadManifest
			err := runInScriptedTx(t, c, func(ctx context.Context, tx *sql.Tx) (err error) {
				manifest, err = (&implementerUploadRows{ctx: ctx, tx: tx, workspace: "ws", workOrderID: "o", attemptID: "a"}).LoadManifest()
				return err
			})
			if !errors.Is(err, tc.wantErr) || tc.wantErr == nil && err != nil {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if manifest.Revision != tc.revision || tc.wantErr == nil && c.reads != tc.reads || tc.wantErr != nil && c.reads < 2 {
				t.Fatalf("revision=%d after %d reads, want %d after %d", manifest.Revision, c.reads, tc.revision, tc.reads)
			}
		})
	}
}
