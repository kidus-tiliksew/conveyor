package singlestore

import "testing"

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
