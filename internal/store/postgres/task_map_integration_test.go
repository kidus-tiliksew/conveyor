package postgres

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

// mapReadTracer keeps each query's SQL, binds, and returned row count at the
// driver boundary while it records.
type mapReadTracer struct {
	mu         sync.Mutex
	recording  bool
	statements []mapReadStatement
}

type mapReadStatement struct {
	sql  string
	args []any
	rows int64
}

type mapReadTracerKey struct{}

func (r *mapReadTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, mapReadTracerKey{}, mapReadStatement{sql: data.SQL, args: data.Args})
}

func (r *mapReadTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	statement, _ := ctx.Value(mapReadTracerKey{}).(mapReadStatement)
	statement.rows = data.CommandTag.RowsAffected()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.recording {
		r.statements = append(r.statements, statement)
	}
}

// observe records the statements of one read.
func (r *mapReadTracer) observe(t *testing.T, read func() error) []mapReadStatement {
	t.Helper()
	r.mu.Lock()
	r.recording, r.statements = true, nil
	r.mu.Unlock()
	err := read()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recording = false
	if err != nil {
		t.Fatal(err)
	}
	return r.statements
}

// The Finished map read on PostgreSQL returns the bound number of finished
// rows, counts the rest in one scalar, groups requirement counts in the
// database, and reads edges and references of the selected tasks alone. The
// tracer sees each statement's SQL, binds, and row count; the statement is
// then read again, unchanged, to see the rows (component-persistence).
func TestPostgresMapFinishedReadsIntegration(t *testing.T) {
	tracer := &mapReadTracer{}
	pool, schema := isolatedPool(t, "map_finished_reads", tracer)
	if err := Migrate(store.WithActor(t.Context(), store.SystemActor()), pool); err != nil {
		t.Fatal(err)
	}
	plain := schemaPool(t, integrationDatabaseURL(t), schema, nil)
	st := newStore(pool)
	workspace := "map-reads-" + core.NewTaskID()
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), workspace)
	cfg := &config.Config{Workspace: workspace}
	for _, name := range []string{storetest.TaskMapReadRepo, storetest.TaskMapReadOtherRepo} {
		cfg.Repos = append(cfg.Repos, config.Repo{Name: name, URL: "https://example.test/" + name, Base: "main"})
	}
	if _, err := st.BootstrapWorkspaceConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	seed := storetest.SeedTaskMapReads(t, storetest.Fixture{Backend: st, Context: ctx, Workspace: workspace, Config: cfg,
		SetMapFinishedTimes: func(t *testing.T, ctx context.Context, times map[string]time.Time) {
			setMapFinishedTimes(t, st, ctx, workspace, times)
		}})

	observe := func(read func() error) []storetest.TaskMapStatement {
		t.Helper()
		var out []storetest.TaskMapStatement
		for _, statement := range tracer.observe(t, read) {
			rows, err := plain.Query(t.Context(), statement.sql, statement.args...)
			if err != nil {
				t.Fatalf("read again %s: %v", statement.sql, err)
			}
			kept := storetest.TaskMapStatement{SQL: statement.sql, Args: statement.args}
			for rows.Next() {
				values, err := rows.Values()
				if err != nil {
					t.Fatal(err)
				}
				row := make([]string, len(values))
				for i, value := range values {
					row[i] = fmt.Sprint(value)
				}
				kept.Rows = append(kept.Rows, row)
			}
			if err = rows.Err(); err != nil {
				t.Fatal(err)
			}
			if int64(len(kept.Rows)) != statement.rows {
				t.Fatalf("the map read %d rows and the same statement reads %d: %s", statement.rows, len(kept.Rows), statement.sql)
			}
			out = append(out, kept)
		}
		return out
	}
	seed.CheckControl(t, observe(func() error {
		_, err := st.ListTaskHeads(ctx, seed.ControlIDs())
		return err
	}))
	list := func(finished bool) []storetest.TaskMapStatement {
		t.Helper()
		statements := observe(func() error {
			got, err := st.ListTaskMap(ctx, store.TaskMapQuery{Repositories: []string{storetest.TaskMapReadRepo}, IncludeFinished: finished})
			if err == nil && finished && (got.FinishedTaskCount != 103 || !got.FinishedTasksOmitted) {
				err = fmt.Errorf("finished count=%d omitted=%t", got.FinishedTaskCount, got.FinishedTasksOmitted)
			}
			return err
		})
		// The second statement hydrates assignees, and no seeded task has one.
		if len(statements) < 2 || len(statements[1].Rows) != 0 {
			t.Fatalf("finished=%t statements=%d, want the assignees second", finished, len(statements))
		}
		return append(statements[:1:1], statements[2:]...)
	}
	storetest.CheckTaskMapStatements(t, seed, list(false), list(true), postgresLimitBind)
}

var postgresLimitPattern = regexp.MustCompile(`LIMIT \$([0-9]+)`)

// postgresLimitBind returns the value a statement binds as its limit.
func postgresLimitBind(statement storetest.TaskMapStatement) (any, bool) {
	match := postgresLimitPattern.FindStringSubmatch(statement.SQL)
	if match == nil {
		return nil, strings.Contains(statement.SQL, "LIMIT")
	}
	n, err := strconv.Atoi(match[1])
	if err != nil || n < 1 || n > len(statement.Args) {
		return nil, true
	}
	return statement.Args[n-1], true
}
