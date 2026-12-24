package singlestore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	mysql "github.com/go-sql-driver/mysql"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog/s2log"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

// citedStatements reports each statement that runs, reads and writes. The
// package's recordingConn reports reads only, so citedConn adds the writes. It
// can fail the writes of one table and run one act before a statement.
type citedStatements struct {
	mu         sync.Mutex
	statements []string
	failTable  string
	pattern    *regexp.Regexp
	act        func()
}

var errCitedRecordWrite = errors.New("injected record write failure")

// before runs the pending act of a matching statement and returns the injected
// failure of a write that must fail.
func (c *citedStatements) before(query string, write bool) error {
	c.mu.Lock()
	var act func()
	if c.act != nil && c.pattern.MatchString(query) {
		act, c.act = c.act, nil
	}
	fail := write && c.failTable != "" && strings.Contains(query, "INSERT INTO "+c.failTable)
	c.mu.Unlock()
	if act != nil {
		act()
	}
	if fail {
		return errCitedRecordWrite
	}
	return nil
}

func (c *citedStatements) ran(query string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.statements = append(c.statements, query)
}

type citedConnector struct {
	recordingConnector
	log *citedStatements
}

func (c citedConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.recordingConnector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &citedConn{recordingConn: conn.(*recordingConn), log: c.log}, nil
}

type citedConn struct {
	*recordingConn
	log *citedStatements
}

func (c *citedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := c.log.before(query, false); err != nil {
		return nil, err
	}
	rows, err := c.recordingConn.QueryContext(ctx, query, args)
	// A skipped call comes back as a prepared statement, which reports itself.
	if !errors.Is(err, driver.ErrSkip) {
		c.log.ran(query)
	}
	return rows, err
}

func (c *citedConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if err := c.log.before(query, true); err != nil {
		return nil, err
	}
	result, err := c.recordingConn.ExecContext(ctx, query, args)
	if !errors.Is(err, driver.ErrSkip) {
		c.log.ran(query)
	}
	return result, err
}

func (c *citedConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	stmt, err := c.recordingConn.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	return &citedStmt{recordingStmt: stmt.(*recordingStmt), log: c.log}, nil
}

type citedStmt struct {
	*recordingStmt
	log *citedStatements
}

func (s *citedStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	s.log.ran(s.query)
	return s.recordingStmt.QueryContext(ctx, args)
}

func (s *citedStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	s.log.ran(s.query)
	return s.recordingStmt.ExecContext(ctx, args)
}

// TestCitedDeliveryReadsIntegration runs the shared driver-level cases.
func TestCitedDeliveryReadsIntegration(t *testing.T) {
	st := integrationStore(t)
	connector, err := mysql.NewConnector(sharedDatabase.cfg)
	if err != nil {
		t.Fatal(err)
	}
	log := &citedStatements{}
	db := sql.OpenDB(citedConnector{recordingConnector: recordingConnector{Connector: connector, recorder: &selectedBytesRecorder{}}, log: log})
	t.Cleanup(func() { _ = db.Close() })
	recorded := &Store{db: db, log: s2log.New(db)}
	stages := config.Routing{Stages: map[string]config.StageRoute{
		"spec": {Timeout: 2 * time.Hour}, "implement": {Timeout: 2 * time.Hour}, "verify": {Timeout: 2 * time.Hour}, "review": {Execution: config.ExecutionMCP, Timeout: 2 * time.Hour},
	}}
	service := &workorder.Service{Store: recorded, ConfigProvider: func(context.Context) (*config.Config, error) {
		return &config.Config{Repos: []config.Repo{{Name: "conveyor", Base: "main"}}, Routing: stages}, nil
	}}
	storetest.RunCitedDeliveryReads(t, storetest.Factory{
		Capabilities: storetest.Capabilities{Identity: true, Membership: true, Tokens: true},
		New: func(t *testing.T, repos []config.Repo) storetest.Fixture {
			t.Helper()
			workspace := "cited-reads-" + core.NewTaskID()
			ctx := store.WithActor(store.WithWorkspace(t.Context(), workspace), store.SystemActor())
			cfg := &config.Config{Workspace: workspace, Repos: repos, Routing: stages}
			if _, err := st.BootstrapWorkspaceConfig(ctx, cfg); err != nil {
				t.Fatal(err)
			}
			return storetest.Fixture{Backend: st, Context: ctx, Workspace: workspace, Config: cfg}
		},
	}, storetest.CitedDeliveryReads{
		Recorded: recorded,
		Reset: func() {
			log.mu.Lock()
			defer log.mu.Unlock()
			log.statements = nil
		},
		Statements: func() []string {
			log.mu.Lock()
			defer log.mu.Unlock()
			return append([]string(nil), log.statements...)
		},
		BeforeStatement: func(pattern string, act func()) {
			log.mu.Lock()
			defer log.mu.Unlock()
			log.pattern, log.act = regexp.MustCompile(`(?is)`+pattern), act
		},
		FailRecords: func(t *testing.T) func() {
			t.Helper()
			set := func(table string) {
				log.mu.Lock()
				defer log.mu.Unlock()
				log.failTable = table
			}
			set("work_order_delivery")
			return func() { set("") }
		},
		Reassign: func(taskID, userID string) error {
			_, err := st.db.ExecContext(context.Background(), `UPDATE tasks SET assignee_user_id=?,assignee_companion_id=NULL WHERE id=?`, userID, taskID)
			return err
		},
		Refresh: func(ctx context.Context, workOrderID, session string) (core.ContextFreshness, error) {
			return service.RefreshContext(ctx, workOrderID, session, "")
		},
		Claim: service.Claim,
	})
}
