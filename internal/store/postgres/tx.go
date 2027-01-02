package postgres

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// begin opens a translating transaction on the pool.
func (s *Store) begin(ctx context.Context) (pgx.Tx, error) {
	s.notePeerUse()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, translateDriverError(err)
	}
	return s.checkedTx(ctx, s.newNoticeTx(newBoundaryTx(tx)))
}

// beginOn opens a translating transaction on a pinned connection.
func (s *Store) beginOn(ctx context.Context, conn *pgxpool.Conn) (pgx.Tx, error) {
	s.notePeerUse()
	tx, err := conn.Begin(ctx)
	if err != nil {
		return nil, translateDriverError(err)
	}
	return s.checkedTx(ctx, s.newNoticeTx(newBoundaryTx(tx)))
}

// beginInTaskSession opens a translating transaction on the connection that
// holds the caller's WithTaskSideEffectLock when the context carries one, and
// on the pool otherwise. PostgreSQL advisory locks are re-entrant within one
// session, so a transaction on the held connection may take the same
// task-operation key. A transaction on another pooled session would wait for
// its own caller's session lock and never acquire it (component-persistence
// invariant 6). The held connection stays owned by withAdvisoryLock, which
// unlocks and releases it exactly once after the callback returns.
func (s *Store) beginInTaskSession(ctx context.Context) (pgx.Tx, error) {
	if conn, ok := ctx.Value(sideEffectConnKey{}).(*pgxpool.Conn); ok {
		return s.beginOn(ctx, conn)
	}
	return s.begin(ctx)
}

// beginWith opens a translating transaction with explicit options.
func (s *Store) beginWith(ctx context.Context, options pgx.TxOptions) (pgx.Tx, error) {
	s.notePeerUse()
	tx, err := s.pool.BeginTx(ctx, options)
	if err != nil {
		return nil, translateDriverError(err)
	}
	if options.AccessMode == pgx.ReadOnly {
		// A read-only transaction cannot lock a row. It checks the token
		// without the lock, as its reads change nothing.
		return s.checkedTxWith(ctx, s.newNoticeTx(newBoundaryTx(tx)), false)
	}
	return s.checkedTx(ctx, s.newNoticeTx(newBoundaryTx(tx)))
}

// checkedTx checks the request's work-order token, when it has one, before the
// transaction does anything else. A refused token rolls the transaction back.
func (s *Store) checkedTx(ctx context.Context, tx pgx.Tx) (pgx.Tx, error) {
	return s.checkedTxWith(ctx, tx, true)
}

func (s *Store) checkedTxWith(ctx context.Context, tx pgx.Tx, lock bool) (pgx.Tx, error) {
	if err := checkWorkOrderTokenInTxMode(ctx, tx, lock); err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	return tx, nil
}
