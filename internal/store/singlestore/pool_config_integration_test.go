package singlestore

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestOpenPoolSizeIntegration opens real pools and reads the size back from
// the opened store's own statistics, as conveyord's startup line does.
func TestOpenPoolSizeIntegration(t *testing.T) {
	defaulted := openOwnedStore(t)
	if got := defaulted.PoolStats().MaxConns; got != DefaultMaxConns {
		t.Fatalf("default pool MaxConns = %d, want %d", got, DefaultMaxConns)
	}
	sized := openOwnedStore(t, WithMaxConns(5), WithCompression(false))
	stats := sized.PoolStats()
	if stats.MaxConns != 5 {
		t.Fatalf("configured pool MaxConns = %d, want 5", stats.MaxConns)
	}
	// Open's own checks returned their connections, and nothing stays held.
	if stats.AcquiredConns != 0 {
		t.Fatalf("opened pool holds %d connections", stats.AcquiredConns)
	}
	requireNoConnectionsInUse(t, sized.db)
}

// TestOpenSmallPoolsIntegration runs startup through Open under a deadline.
// With one connection, startup migration holds it for its lock and waits
// forever for another, so Open refuses that size before dialing. The backend
// minimum opens, and the deepest nested lock path still finishes on it.
func TestOpenSmallPoolsIntegration(t *testing.T) {
	resetSharedDatabase(t)
	dsn := sharedDatabase.cfg.FormatDSN()

	for _, n := range []int{1, MinMaxConns - 1} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		started := time.Now()
		st, err := Open(ctx, dsn, WithMaxConns(n))
		cancel()
		if err == nil {
			st.Close()
			t.Fatalf("Open with %d connections succeeded, want the backend minimum refusal", n)
		}
		if !errors.Is(err, errMaxConnsRange) || time.Since(started) > 2*time.Second {
			t.Fatalf("Open with %d connections: error %v after %s, want a prompt pool size refusal", n, err, time.Since(started))
		}
	}

	openCtx, cancelOpen := context.WithTimeout(t.Context(), time.Minute)
	defer cancelOpen()
	st, err := Open(openCtx, dsn, WithMaxConns(MinMaxConns), WithCompression(false))
	if err != nil {
		t.Fatalf("Open with the %d-connection minimum: %v", MinMaxConns, err)
	}
	t.Cleanup(st.Close)
	if got := st.PoolStats().MaxConns; got != MinMaxConns {
		t.Fatalf("minimum pool MaxConns = %d, want %d", got, MinMaxConns)
	}

	// A session lock and two nested task locks hold three connections, and the
	// read inside them needs the fourth.
	ctx, cancel := context.WithTimeout(store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "small-pool"), 30*time.Second)
	defer cancel()
	release, err := st.sessionLock(ctx, "small-pool:outer")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	read := false
	err = st.WithTaskSideEffectLock(ctx, "small-pool-task", func(ctx context.Context) error {
		return st.WithTaskSideEffectLock(ctx, "small-pool-branch", func(ctx context.Context) error {
			_, err := st.GetTask(ctx, "small-pool-missing")
			if !errors.Is(err, store.ErrNotFound) {
				return err
			}
			read = true
			return nil
		})
	})
	if err != nil || !read {
		t.Fatalf("nested locks on the minimum pool: read %t err %v", read, err)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	requireNoConnectionsInUse(t, st.db)
}
