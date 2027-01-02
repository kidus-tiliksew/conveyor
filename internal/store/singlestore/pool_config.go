package singlestore

import (
	"database/sql"
	"errors"
	"math"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
)

// DefaultMaxConns sizes the pool when no WithMaxConns option names a size.
// It matches the PostgreSQL default: the one pool serves HTTP handlers, the
// log-queue runtime, the reconcile and monitor loops, and long-held lock
// connections, and a cold task-sheet open alone issues more than twenty
// concurrent reads.
const DefaultMaxConns = 32

// MinMaxConns is the smallest pool this backend accepts. Session locks each
// hold one connection for their whole critical section while the statements
// inside it take another from the pool: startup migration holds one lock, and
// the deepest nested paths, such as a planning run that finalizes its session
// or a task lock that takes a branch lock, hold two while their statements
// need a third. A smaller pool waits forever for a connection that its own
// caller holds. The fourth connection lets other work proceed beside the
// deepest path.
const MinMaxConns = 4

// minIdleConns keeps a small pool's idle set at the size it always had, so a
// lower configured maximum still leaves warm connections for request bursts.
const minIdleConns = 4

// connMaxLifetime retires connections before SingleStore or a proxy drops
// them. database/sql closes expired connections without sending a statement,
// and a later request dials a fresh one, so an idle daemon stays quiet.
const connMaxLifetime = 5 * time.Minute

// OpenOption adjusts how Open builds the store's pool and connections.
type OpenOption func(*openOptions)

type openOptions struct {
	maxConns    int
	maxConnsSet bool
	// compress is nil when the caller leaves compression to the connection
	// string, which otherwise enables it.
	compress *bool
}

// WithMaxConns sets the pool's maximum number of open connections. The value
// must be from MinMaxConns to 2147483647.
func WithMaxConns(n int) OpenOption {
	return func(options *openOptions) {
		options.maxConns = n
		options.maxConnsSet = true
	}
}

// WithCompression requests or refuses protocol compression. It overrides a
// compress parameter in the connection string.
func WithCompression(enabled bool) OpenOption {
	return func(options *openOptions) {
		options.compress = &enabled
	}
}

// errMaxConnsRange names the setting and never its value, so a refusal
// carries nothing from the caller's configuration.
var errMaxConnsRange = errors.New("configure SingleStore pool: maximum connections must be from 4 to 2147483647")

func resolveOpenOptions(options []OpenOption) (openOptions, error) {
	resolved := openOptions{maxConns: DefaultMaxConns}
	for _, option := range options {
		if option != nil {
			option(&resolved)
		}
	}
	if resolved.maxConnsSet && (resolved.maxConns < MinMaxConns || int64(resolved.maxConns) > math.MaxInt32) {
		return openOptions{}, errMaxConnsRange
	}
	return resolved, nil
}

// compression returns the connectionConfig argument for the caller's choice:
// none when the connection string decides.
func (o openOptions) compression() []bool {
	if o.compress == nil {
		return nil
	}
	return []bool{*o.compress}
}

// idleConnsFor keeps a quarter of the pool idle, at least four and never more
// than the pool holds. Idle connections absorb the next burst without a dial,
// and the cap stops a large pool from holding many unused server sessions.
func idleConnsFor(maxConns int) int {
	return min(maxConns, max(minIdleConns, maxConns/4))
}

// configurePool applies the resolved size. It sets no minimum connection
// count and starts no keep-alive, so the pool sends nothing while idle.
func configurePool(db *sql.DB, options openOptions) {
	db.SetMaxOpenConns(options.maxConns)
	db.SetMaxIdleConns(idleConnsFor(options.maxConns))
	db.SetConnMaxLifetime(connMaxLifetime)
}

// PoolStats is the process-wide pool snapshot the daemon logs. It reads
// database/sql's own counters and sends no statement.
func (s *Store) PoolStats() dbmetrics.PoolStats {
	return poolStatsFrom(s.db.Stats())
}

// poolStatsFrom maps database/sql counters onto the shared snapshot.
// database/sql counts only the requests that waited because every allowed
// connection was open, and only the time those requests waited, so the two
// cumulative fields report pool saturation rather than every acquisition.
func poolStatsFrom(stats sql.DBStats) dbmetrics.PoolStats {
	return dbmetrics.PoolStats{
		AcquiredConns:     clampInt32(stats.InUse),
		IdleConns:         clampInt32(stats.Idle),
		MaxConns:          clampInt32(stats.MaxOpenConnections),
		EmptyAcquireCount: stats.WaitCount,
		AcquireDuration:   stats.WaitDuration,
	}
}

func clampInt32(n int) int32 {
	if n > math.MaxInt32 {
		return math.MaxInt32
	}
	return int32(n)
}
