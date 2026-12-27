package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// scopeTx answers each single-row read of the verification read scope: rows
// before the failing read are found, and the failing read returns err.
type scopeTx struct {
	pgx.Tx
	fail  string
	err   error
	reads []string
}

type scopeRow struct{ err error }

func (r scopeRow) Scan(dest ...any) error {
	if r.err == nil && len(dest) == 1 {
		if text, ok := dest[0].(*string); ok {
			*text = "found"
		}
	}
	return r.err
}

func (tx *scopeTx) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	tx.reads = append(tx.reads, sql)
	if strings.Contains(sql, tx.fail) {
		return scopeRow{tx.err}
	}
	return scopeRow{}
}

// TestVerificationReadScopeTellsAFailureFromAMissingRecord: only a record that
// is not there refuses the access. A failed read keeps its error.
func TestVerificationReadScopeTellsAFailureFromAMissingRecord(t *testing.T) {
	ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "demo")
	access := store.VerificationAccess{TaskID: "t1", WorkOrderID: "wo1"}
	for _, table := range []string{"FROM tasks", "FROM work_orders"} {
		for _, fault := range []struct {
			name      string
			err, want error
		}{
			{"missing", errNoRows, store.ErrVerificationAccess},
			{"failed", errBackendOperation, store.ErrBackendOperation},
			{"canceled", context.Canceled, context.Canceled},
			{"retryable", store.ErrRetryable, store.ErrRetryable},
		} {
			t.Run(table+"/"+fault.name, func(t *testing.T) {
				tx := &scopeTx{fail: table, err: fault.err}
				_, err := (&Store{}).verificationReadScopeTx(ctx, tx, nil, access)
				if len(tx.reads) == 0 || !strings.Contains(tx.reads[len(tx.reads)-1], table) {
					t.Fatalf("reads=%q, want the last one to read %q", tx.reads, table)
				}
				if !errors.Is(err, fault.want) || fault.name != "missing" && errors.Is(err, store.ErrVerificationAccess) {
					t.Fatalf("err=%v, want %v", err, fault.want)
				}
			})
		}
	}
}

// TestVerificationReadFailuresIntegration takes one table away while a member
// reads, so exactly the read of that table fails.
func TestVerificationReadFailuresIntegration(t *testing.T) {
	f := newVerificationReadFixture(t)
	ctx := bounded(t, f.member)
	page := func() error {
		_, err := f.s.ReadVerificationPage(ctx, f.user, store.VerificationPageRequest{Kind: "evidence", ContextID: f.contextID})
		return err
	}
	detail := func() error {
		_, err := f.s.ReadVerificationDetail(ctx, f.user, f.contextID, f.artifactEID)
		return err
	}
	artifact := func() error {
		_, _, err := f.s.ReadVerificationArtifact(ctx, f.user, f.artifactEID, f.artifactID)
		return err
	}
	for _, c := range []struct {
		name, table string
		read        func() error
	}{
		{"page context", "verification_contexts", page}, {"detail", "verification_contexts", detail}, {"artifact content", "artifacts", artifact},
	} {
		t.Run(strings.ReplaceAll(c.name, " ", "_"), func(t *testing.T) {
			if err := c.read(); err != nil {
				t.Fatalf("control: %v", err)
			}
			rename := func(from, to string) {
				t.Helper()
				if _, err := f.s.pool.Exec(t.Context(), `ALTER TABLE `+from+` RENAME TO `+to); err != nil {
					t.Fatal(err)
				}
			}
			rename(c.table, "unreadable_table")
			err := c.read()
			rename("unreadable_table", c.table)
			if !errors.Is(err, store.ErrBackendOperation) || errors.Is(err, store.ErrVerificationAccess) {
				t.Fatalf("err=%v, want the database failure", err)
			}
			if err := c.read(); err != nil {
				t.Fatalf("restored: %v", err)
			}
		})
	}
}
