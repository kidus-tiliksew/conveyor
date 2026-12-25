package postgres

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
)

type verificationWaitTraceKey struct{}
type verificationWaitTrace struct {
	once sync.Once
	pid  chan uint32
}
type verificationWaitTracer struct{}

func (verificationWaitTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	trace, ok := ctx.Value(verificationWaitTraceKey{}).(*verificationWaitTrace)
	if ok && len(data.Args) == 1 {
		if key, ok := data.Args[0].(string); ok && strings.HasPrefix(key, "conveyor:verification:") {
			trace.once.Do(func() { trace.pid <- conn.PgConn().PID() })
		}
	}
	return ctx
}
func (verificationWaitTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestVerificationOperationWaiterReadCommittedIntegration(t *testing.T) {
	// This test changes the pool's default isolation and tracer.
	base := newInstalledIdentityStore(t, 0)
	cfg := base.pool.Config()
	cfg.ConnConfig.RuntimeParams["default_transaction_isolation"] = "repeatable read"
	cfg.ConnConfig.Tracer = verificationWaitTracer{}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	st := newStore(pool)
	t.Cleanup(st.Close)
	var defaultIsolation string
	if err := pool.QueryRow(t.Context(), "SHOW default_transaction_isolation").Scan(&defaultIsolation); err != nil || defaultIsolation != "repeatable read" {
		t.Fatalf("fixture default isolation = %q, error = %v", defaultIsolation, err)
	}
	workspace := "verification-waiter-" + core.NewTaskID()
	ctx := store.WithActor(store.WithWorkspace(t.Context(), workspace), store.SystemActor())
	config := &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}}
	if _, err := st.BootstrapWorkspaceConfig(ctx, config); err != nil {
		t.Fatal(err)
	}
	storetest.RunVerificationOperationWaiter(t, storetest.Fixture{Backend: st, Context: ctx, Workspace: workspace, Config: config}, func(t *testing.T, ownerCtx context.Context, owner store.VerificationCommand, waiterCtx context.Context, waiter store.VerificationCommand) (error, error) {
		ownerCtx, cancelOwner := context.WithTimeout(ownerCtx, 30*time.Second)
		waiterCtx, cancelWaiter := context.WithTimeout(waiterCtx, 30*time.Second)
		ownerTrace := &verificationWaitTrace{pid: make(chan uint32, 1)}
		waiterTrace := &verificationWaitTrace{pid: make(chan uint32, 1)}
		ownerCtx = context.WithValue(ownerCtx, verificationWaitTraceKey{}, ownerTrace)
		waiterCtx = context.WithValue(waiterCtx, verificationWaitTraceKey{}, waiterTrace)
		held, release := make(chan struct{}, 1), make(chan struct{})
		ownerCtx = store.WithVerificationFault(ownerCtx, func(step string) error {
			if step == "event" {
				held <- struct{}{}
				select {
				case <-release:
				case <-ownerCtx.Done():
					return ownerCtx.Err()
				}
			}
			return nil
		})
		var wg sync.WaitGroup
		defer func() { cancelOwner(); cancelWaiter(); wg.Wait() }()
		ownerDone, waiterDone := make(chan error, 1), make(chan error, 1)
		wg.Add(1)
		go func() { defer wg.Done(); _, err := st.ApplyVerification(ownerCtx, owner); ownerDone <- err }()
		select {
		case <-held:
		case err := <-ownerDone:
			t.Fatalf("owner finished before holding its transaction: %v", err)
		case <-ownerCtx.Done():
			t.Fatal("owner did not reach its staged operation")
		}
		ownerPID := <-ownerTrace.pid
		wg.Add(1)
		go func() { defer wg.Done(); _, err := st.ApplyVerification(waiterCtx, waiter); waiterDone <- err }()
		var waiterPID uint32
		select {
		case waiterPID = <-waiterTrace.pid:
		case err := <-waiterDone:
			t.Fatalf("waiter finished before acquiring the workspace lock: %v", err)
		case <-waiterCtx.Done():
			t.Fatal("waiter did not reach the workspace lock")
		}
		if wait := awaitChildCancelBlocked(t, waiterCtx, pool, waiterPID, ownerPID, waiterDone); wait != "Lock/advisory" {
			t.Fatalf("waiter blocked on %s, want Lock/advisory", wait)
		}
		close(release)
		var ownerErr, waiterErr error
		select {
		case ownerErr = <-ownerDone:
		case <-ownerCtx.Done():
			t.Fatal("owner did not commit")
		}
		select {
		case waiterErr = <-waiterDone:
		case <-waiterCtx.Done():
			t.Fatal("waiter did not finish")
		}
		return ownerErr, waiterErr
	})
}
