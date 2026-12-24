package postgres

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// pgPermissionBatchProbe answers one batch permission query with scripted
// rows. It stands in for the pool and for the inspection transaction, so both
// readers run their own query path without a database.
type pgPermissionBatchProbe struct {
	pgx.Tx
	rows     *pgPermissionBatchRows
	queryErr error
	queries  int
}

// Query returns rows beside an error, as pgx does.
func (p *pgPermissionBatchProbe) Query(context.Context, string, ...any) (pgx.Rows, error) {
	p.queries++
	return p.rows, p.queryErr
}

// pgPermissionBatchRows delivers operator rows for one person and records each
// call in order.
type pgPermissionBatchRows struct {
	pgx.Rows
	count   int
	scanErr error // returned by the last row's scan
	iterErr error
	steps   []string
}

func (r *pgPermissionBatchRows) Next() bool {
	if r.count == 0 {
		r.steps = append(r.steps, "end")
		return false
	}
	r.count--
	r.steps = append(r.steps, "next")
	return true
}

func (r *pgPermissionBatchRows) Scan(dest ...any) error {
	r.steps = append(r.steps, "scan")
	if r.count == 0 && r.scanErr != nil {
		return r.scanErr
	}
	*dest[0].(*string) = "operator"
	*dest[1].(*core.WorkspaceRole) = core.WorkspaceRoleOperator
	return nil
}

func (r *pgPermissionBatchRows) Err() error {
	r.steps = append(r.steps, "err")
	return r.iterErr
}

func (r *pgPermissionBatchRows) Close() { r.steps = append(r.steps, "close") }

type pgBatchPermissionRead func(context.Context, *pgPermissionBatchProbe) (map[string]bool, error)

func TestPGBatchPermissionFailure(t *testing.T) {
	runPGBatchPermissionFailures(t, func(ctx context.Context, probe *pgPermissionBatchProbe) (map[string]bool, error) {
		st := &Store{boundary: boundaryDB{q: probe}}
		return st.AuthorizeWorkspaceUsers(ctx, []string{"operator"}, "demo", core.CapabilityOperateGates)
	})
}

func TestPGInspectionBatchPermissionFailure(t *testing.T) {
	runPGBatchPermissionFailures(t, func(ctx context.Context, probe *pgPermissionBatchProbe) (map[string]bool, error) {
		membership := verificationReadMembership{tx: newBoundaryTx(probe)}
		return membership.AuthorizeWorkspaceUsers(ctx, []string{"operator"}, "demo", core.CapabilityOperateGates)
	})
}

// runPGBatchPermissionFailures fails the read at each point. Every case then
// repeats the read without the failure, which proves that the same row allows
// the person and so that a partial map would have carried that answer.
func runPGBatchPermissionFailures(t *testing.T, read pgBatchPermissionRead) {
	cause := context.Canceled
	for _, tc := range []struct {
		name  string
		probe pgPermissionBatchProbe
		steps []string
	}{
		{"Query", pgPermissionBatchProbe{rows: &pgPermissionBatchRows{count: 1}, queryErr: cause}, []string{"close"}},
		{"Scan", pgPermissionBatchProbe{rows: &pgPermissionBatchRows{count: 2, scanErr: cause}}, []string{"next", "scan", "next", "scan", "close"}},
		{"Iteration", pgPermissionBatchProbe{rows: &pgPermissionBatchRows{count: 1, iterErr: cause}}, []string{"next", "scan", "end", "err", "close"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := read(t.Context(), &tc.probe)
			if got != nil {
				t.Fatalf("answers = %v beside error %v, want a nil map", got, err)
			}
			if !errors.Is(err, cause) {
				t.Fatalf("error = %v, want %v", err, cause)
			}
			if tc.probe.queries != 1 || !slices.Equal(tc.probe.rows.steps, tc.steps) {
				t.Fatalf("queries = %d, steps = %v, want 1 and %v", tc.probe.queries, tc.probe.rows.steps, tc.steps)
			}

			clean := &pgPermissionBatchProbe{rows: &pgPermissionBatchRows{count: 1}}
			got, err = read(t.Context(), clean)
			if err != nil || !maps.Equal(got, map[string]bool{"operator": true}) {
				t.Fatalf("clean read = %v, %v, want the operator allowed", got, err)
			}
			if want := []string{"next", "scan", "end", "err", "close"}; clean.queries != 1 || !slices.Equal(clean.rows.steps, want) {
				t.Fatalf("clean read: queries = %d, steps = %v, want 1 and %v", clean.queries, clean.rows.steps, want)
			}
		})
	}
}
