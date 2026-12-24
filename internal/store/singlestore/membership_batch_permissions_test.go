package singlestore

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// s2PermissionBatchProbe delivers operator rows for one person and records
// each call in order.
type s2PermissionBatchProbe struct {
	count    int
	scanErr  error // returned by the last row's scan
	iterErr  error
	closeErr error
	steps    []string
}

func (r *s2PermissionBatchProbe) Next() bool {
	if r.count == 0 {
		r.steps = append(r.steps, "end")
		return false
	}
	r.count--
	r.steps = append(r.steps, "next")
	return true
}

func (r *s2PermissionBatchProbe) Scan(dest ...any) error {
	r.steps = append(r.steps, "scan")
	if r.count == 0 && r.scanErr != nil {
		return r.scanErr
	}
	*dest[0].(*string) = "operator"
	*dest[1].(*core.WorkspaceRole) = core.WorkspaceRoleOperator
	return nil
}

func (r *s2PermissionBatchProbe) Err() error {
	r.steps = append(r.steps, "err")
	return r.iterErr
}

func (r *s2PermissionBatchProbe) Close() error {
	r.steps = append(r.steps, "close")
	return r.closeErr
}

func readS2PermissionProbe(rows *s2PermissionBatchProbe) (map[string]bool, error) {
	return readS2BatchPermissions(rows, map[string]bool{"operator": false}, core.CapabilityOperateGates)
}

// requireS2OperatorAllowed reads the same operator row to its end, which
// proves that a partial map would have allowed the person.
func requireS2OperatorAllowed(t *testing.T, rows *s2PermissionBatchProbe) {
	t.Helper()
	got, err := readS2PermissionProbe(rows)
	if err != nil || !maps.Equal(got, map[string]bool{"operator": true}) {
		t.Fatalf("clean read = %v, %v, want the operator allowed", got, err)
	}
	if want := []string{"next", "scan", "end", "err", "close"}; !slices.Equal(rows.steps, want) {
		t.Fatalf("clean read: steps = %v, want %v", rows.steps, want)
	}
}

func TestS2BatchPermissionFailure(t *testing.T) {
	cause := context.Canceled
	t.Run("Query", func(t *testing.T) {
		read := func(failure error) (map[string]bool, int, error) {
			st, connector, ctx := scriptedStore(t)
			queries := 0
			connector.script(func(string) error { queries++; return failure }, nil)
			got, err := st.AuthorizeWorkspaceUsers(ctx, []string{"operator"}, "demo", core.CapabilityOperateGates)
			return got, queries, err
		}
		got, queries, err := read(cause)
		if got != nil {
			t.Fatalf("answers = %v beside error %v, want a nil map", got, err)
		}
		if !errors.Is(err, cause) || queries != 1 {
			t.Fatalf("error = %v after %d queries, want %v after 1", err, queries, cause)
		}
		got, queries, err = read(nil)
		if err != nil || queries != 1 || !maps.Equal(got, map[string]bool{"operator": false}) {
			t.Fatalf("empty stream = %v, %v after %d queries, want a refusal after 1", got, err, queries)
		}
	})
	for _, tc := range []struct {
		name  string
		rows  s2PermissionBatchProbe
		steps []string
	}{
		{"Scan", s2PermissionBatchProbe{count: 2, scanErr: cause}, []string{"next", "scan", "next", "scan", "close"}},
		{"Iteration", s2PermissionBatchProbe{count: 1, iterErr: cause}, []string{"next", "scan", "end", "err", "close"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := readS2PermissionProbe(&tc.rows)
			if got != nil {
				t.Fatalf("answers = %v beside error %v, want a nil map", got, err)
			}
			if !errors.Is(err, cause) {
				t.Fatalf("error = %v, want %v", err, cause)
			}
			if !slices.Equal(tc.rows.steps, tc.steps) {
				t.Fatalf("steps = %v, want %v", tc.rows.steps, tc.steps)
			}
			requireS2OperatorAllowed(t, &s2PermissionBatchProbe{count: 1})
		})
	}
	// A close failure after every row was read takes no answer away.
	t.Run("CloseOnly", func(t *testing.T) {
		requireS2OperatorAllowed(t, &s2PermissionBatchProbe{count: 1, closeErr: errors.New("close failed")})
	})
}
