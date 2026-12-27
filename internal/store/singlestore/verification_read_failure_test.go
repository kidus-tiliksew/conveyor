package singlestore

import (
	"context"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// verificationReadStore answers the reads of a member's verification request
// and fails, or finds nothing for, the first statement that holds fail.
func verificationReadStore(t *testing.T, fail string, failure error) (*Store, *lockConnector) {
	t.Helper()
	s, c, tx := lockStore(t, true)
	_ = tx.Rollback()
	c.statements = nil
	c.failOn, c.failWith = fail, failure
	c.answer = func(query string) [][]driver.Value {
		if strings.Contains(query, fail) {
			return nil
		}
		if strings.Contains(query, "workspace_role_bindings") && !strings.Contains(query, "FROM users") {
			return [][]driver.Value{{"operator"}}
		}
		if rows := verificationRows(query); rows != nil {
			return rows
		}
		if strings.HasPrefix(query, "SELECT 1 ") {
			return [][]driver.Value{{int64(1)}}
		}
		return nil
	}
	return s, c
}

// TestVerificationScopeTellsAFailureFromAMissingRecord: the scope check, which
// verification writes share, refuses the access only for a missing task or
// order. A failed read stays a database failure.
func TestVerificationScopeTellsAFailureFromAMissingRecord(t *testing.T) {
	access := store.VerificationAccess{TaskID: "t1", WorkOrderID: "wo1", WorkOrderAttemptID: "attempt-1"}
	command := func(s *Store, ctx context.Context) error {
		_, err := s.ApplyVerification(ctx, store.VerificationCommand{Kind: store.VerificationWriteEvidence, Access: access})
		return err
	}
	read := func(s *Store, ctx context.Context) error {
		_, err := s.ReadVerification(ctx, access, "context")
		return err
	}
	artifact := func(s *Store, ctx context.Context) error {
		_, _, err := s.ReadVerificationArtifact(ctx, access, "evidence", "artifact")
		return err
	}
	for name, act := range map[string]func(*Store, context.Context) error{"write": command, "snapshot": read, "artifact": artifact} {
		for _, table := range []string{"SELECT id FROM tasks WHERE", "FROM work_orders WHERE"} {
			for _, fault := range []struct {
				name string
				err  error
				want error
			}{
				{"missing", nil, store.ErrVerificationAccess},
				{"failed", &mysql.MySQLError{Number: 1146, Message: "Table 'demo.records' doesn't exist"}, store.ErrBackendOperation},
				{"canceled", context.Canceled, context.Canceled},
				{"retryable", &mysql.MySQLError{Number: 1205, Message: "Lock wait timeout"}, store.ErrRetryable},
			} {
				t.Run(name+"/"+table+"/"+fault.name, func(t *testing.T) {
					s, c := verificationReadStore(t, table, fault.err)
					ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor("verification-reconciler")), "demo")
					err := act(s, ctx)
					if last := c.statements[len(c.statements)-1]; !strings.Contains(last, table) {
						t.Fatalf("the last statement is %q, want %q", last, table)
					}
					if !errors.Is(err, fault.want) || fault.err != nil && errors.Is(err, store.ErrVerificationAccess) {
						t.Fatalf("err=%v, want %v", err, fault.want)
					}
				})
			}
		}
	}
}

// TestVerificationMemberReadsTellAFailureFromAMissingRecord covers the reads
// behind the scope check: the context of a page and the evidence of a detail.
func TestVerificationMemberReadsTellAFailureFromAMissingRecord(t *testing.T) {
	access := store.VerificationAccess{TaskID: "t1", UserID: "usr_1"}
	for name, read := range map[string]struct {
		statement string
		run       func(*Store, context.Context) error
	}{
		"page": {"SELECT id FROM verification_contexts", func(s *Store, ctx context.Context) error {
			_, err := s.ReadVerificationPage(ctx, access, store.VerificationPageRequest{Kind: "evidence", ContextID: "context"})
			return err
		}},
		"detail": {"SELECT e.body FROM verification_evidence", func(s *Store, ctx context.Context) error {
			_, err := s.ReadVerificationDetail(ctx, access, "context", "evidence")
			return err
		}},
	} {
		for _, fault := range []struct {
			name      string
			err, want error
		}{
			{"missing", nil, store.ErrVerificationAccess},
			{"failed", &mysql.MySQLError{Number: 1146, Message: "Table 'demo.records' doesn't exist"}, store.ErrBackendOperation},
			{"canceled", context.Canceled, context.Canceled},
		} {
			t.Run(name+"/"+fault.name, func(t *testing.T) {
				s, c := verificationReadStore(t, read.statement, fault.err)
				ctx := store.WithWorkspace(store.WithActor(t.Context(), store.Actor{ID: store.UserActorID("usr_1"), Role: core.ActorUser}), "demo")
				err := read.run(s, ctx)
				if last := c.statements[len(c.statements)-1]; !strings.Contains(last, read.statement) {
					t.Fatalf("the last statement is %q, want %q", last, read.statement)
				}
				if !errors.Is(err, fault.want) || fault.err != nil && errors.Is(err, store.ErrVerificationAccess) {
					t.Fatalf("err=%v, want %v", err, fault.want)
				}
			})
		}
	}
}
