package singlestore

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"
)

func TestResolveOpenOptionsMaxConns(t *testing.T) {
	for _, tc := range []struct {
		name    string
		options []OpenOption
		want    int
	}{
		{name: "default", want: DefaultMaxConns},
		{name: "override", options: []OpenOption{WithMaxConns(7)}, want: 7},
		{name: "last option wins", options: []OpenOption{WithMaxConns(7), WithMaxConns(48)}, want: 48},
		{name: "upper bound", options: []OpenOption{WithMaxConns(2147483647)}, want: 2147483647},
		{name: "backend minimum", options: []OpenOption{WithMaxConns(MinMaxConns)}, want: MinMaxConns},
		{name: "nil option ignored", options: []OpenOption{nil, WithMaxConns(9)}, want: 9},
		{name: "compression leaves size", options: []OpenOption{WithCompression(false)}, want: DefaultMaxConns},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolved, err := resolveOpenOptions(tc.options)
			if err != nil {
				t.Fatal(err)
			}
			if resolved.maxConns != tc.want {
				t.Fatalf("maxConns = %d, want %d", resolved.maxConns, tc.want)
			}
		})
	}
	if DefaultMaxConns != 32 || MinMaxConns != 4 {
		t.Fatalf("DefaultMaxConns = %d, MinMaxConns = %d, want 32 and 4", DefaultMaxConns, MinMaxConns)
	}
}

func TestResolveOpenOptionsCompression(t *testing.T) {
	for _, tc := range []struct {
		name    string
		options []OpenOption
		want    []bool
	}{
		{name: "connection string decides", want: nil},
		{name: "disabled", options: []OpenOption{WithCompression(false)}, want: []bool{false}},
		{name: "enabled", options: []OpenOption{WithCompression(true)}, want: []bool{true}},
		{name: "last option wins", options: []OpenOption{WithCompression(true), WithCompression(false)}, want: []bool{false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolved, err := resolveOpenOptions(tc.options)
			if err != nil {
				t.Fatal(err)
			}
			got := resolved.compression()
			if len(got) != len(tc.want) || (len(got) == 1 && got[0] != tc.want[0]) {
				t.Fatalf("compression() = %v, want %v", got, tc.want)
			}
		})
	}
}

// An out-of-range size is refused before the connection string parses or any
// dial starts, and the error carries nothing from the connection string. A
// pool below the backend minimum is refused too: with one connection, startup
// migration holds it for its lock and waits forever for another.
func TestOpenRefusesOutOfRangeMaxConns(t *testing.T) {
	for _, n := range []int{1, 2, MinMaxConns - 1, 0, -1, -2147483648, 2147483648} {
		started := time.Now()
		_, err := Open(t.Context(), "singlestore://fixture_user:pa55word@192.0.2.1:3306/conveyor", WithMaxConns(n))
		if err == nil {
			t.Fatalf("WithMaxConns(%d) opened a store", n)
		}
		if err.Error() != "configure SingleStore pool: maximum connections must be from 4 to 2147483647" {
			t.Fatalf("WithMaxConns(%d) error = %v", n, err)
		}
		if strings.Contains(err.Error(), "pa55word") || strings.Contains(err.Error(), "fixture_user") {
			t.Fatalf("WithMaxConns(%d) error exposes the connection string: %v", n, err)
		}
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Fatalf("WithMaxConns(%d) refusal took %s, so it dialed", n, elapsed)
		}
	}
}

func TestIdleConnsFor(t *testing.T) {
	for _, tc := range []struct{ maxConns, want int }{
		{1, 1},
		{3, 3},
		{4, 4},
		{16, 4},
		{20, 5},
		{DefaultMaxConns, 8},
		{100, 25},
	} {
		if got := idleConnsFor(tc.maxConns); got != tc.want {
			t.Errorf("idleConnsFor(%d) = %d, want %d", tc.maxConns, got, tc.want)
		}
	}
}

// configurePool sets the open limit and keeps at most the idle share after a
// burst, so later requests reuse warm connections without a keep-alive.
func TestConfigurePoolBoundsOpenAndIdleConnections(t *testing.T) {
	log := &fixtureLog{}
	db := sql.OpenDB(fullConnector{driver: &fullDriver{log: log}})
	t.Cleanup(func() { db.Close() })
	resolved, err := resolveOpenOptions(nil)
	if err != nil {
		t.Fatal(err)
	}
	configurePool(db, resolved)
	if got := db.Stats().MaxOpenConnections; got != DefaultMaxConns {
		t.Fatalf("MaxOpenConnections = %d, want %d", got, DefaultMaxConns)
	}
	conns := make([]*sql.Conn, 0, 12)
	for range 12 {
		conn, err := db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, conn)
	}
	for _, conn := range conns {
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
	}
	stats := db.Stats()
	if stats.Idle != idleConnsFor(DefaultMaxConns) || stats.InUse != 0 {
		t.Fatalf("after the burst idle = %d in use = %d, want idle %d in use 0", stats.Idle, stats.InUse, idleConnsFor(DefaultMaxConns))
	}
}

// PoolStats reports database/sql's own counters, including a request that
// waited for a full pool, and sends no statement to the database.
func TestPoolStatsReportsWaitsWithoutStatements(t *testing.T) {
	log := &fixtureLog{}
	db := sql.OpenDB(fullConnector{driver: &fullDriver{log: log}})
	t.Cleanup(func() { db.Close() })
	// One connection makes the wait deterministic. Open refuses this size, so
	// the test builds the resolved options directly.
	configurePool(db, openOptions{maxConns: 1, maxConnsSet: true})
	st := &Store{db: db}

	if got := st.PoolStats(); got.MaxConns != 1 || got.AcquiredConns != 0 || got.IdleConns != 0 || got.EmptyAcquireCount != 0 || got.AcquireDuration != 0 {
		t.Fatalf("fresh pool stats = %+v", got)
	}
	held, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() {
		conn, err := db.Conn(context.Background())
		if err == nil {
			err = conn.Close()
		}
		waited <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for st.PoolStats().EmptyAcquireCount == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the second request never waited for the full pool")
		}
		time.Sleep(time.Millisecond)
	}
	if got := st.PoolStats(); got.AcquiredConns != 1 || got.MaxConns != 1 {
		t.Fatalf("saturated pool stats = %+v", got)
	}
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-waited; err != nil {
		t.Fatal(err)
	}
	got := st.PoolStats()
	if got.EmptyAcquireCount != 1 || got.AcquireDuration <= 0 || got.AcquiredConns != 0 || got.IdleConns != 1 {
		t.Fatalf("pool stats after the wait = %+v", got)
	}
	// Taking and returning a connection checks it through the driver, so
	// only the statistics reads themselves must add no driver call.
	before := driverCalls(log)
	for range 3 {
		st.PoolStats()
	}
	if after := driverCalls(log); len(after) != len(before) {
		t.Fatalf("pool statistics sent database calls: %v", after[len(before):])
	}
}

func driverCalls(log *fixtureLog) []string {
	log.mu.Lock()
	defer log.mu.Unlock()
	return append([]string(nil), log.calls...)
}
