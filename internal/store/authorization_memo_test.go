package store

import (
	"context"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

func TestMemoizeWorkspaceRoleOneLoadPerRequest(t *testing.T) {
	// case: EVT-009
	ctx := WithWorkspaceRoleMemo(t.Context())
	loads := 0
	load := func() (core.WorkspaceRole, bool, error) {
		loads++
		return core.WorkspaceRoleOperator, true, nil
	}
	role, bound, err := MemoizeWorkspaceRole(ctx, "usr", "ws", load)
	if err != nil || !bound || role != core.WorkspaceRoleOperator || loads != 1 {
		t.Fatalf("first load role=%q bound=%t loads=%d err=%v", role, bound, loads, err)
	}
	role, bound, err = MemoizeWorkspaceRole(ctx, "usr", "ws", load)
	if err != nil || !bound || role != core.WorkspaceRoleOperator || loads != 1 {
		t.Fatalf("memoized load role=%q bound=%t loads=%d err=%v", role, bound, loads, err)
	}
	_, _, _ = MemoizeWorkspaceRole(ctx, "usr", "other", load)
	if loads != 2 {
		t.Fatalf("other workspace loads=%d, want 2", loads)
	}
}

func TestMemoizeWorkspaceRoleDiesWithRequest(t *testing.T) {
	// case: EVT-010
	loads := 0
	load := func() (core.WorkspaceRole, bool, error) {
		loads++
		return core.WorkspaceRoleViewer, true, nil
	}
	first := WithWorkspaceRoleMemo(t.Context())
	if _, _, err := MemoizeWorkspaceRole(first, "usr", "ws", load); err != nil {
		t.Fatal(err)
	}
	second := WithWorkspaceRoleMemo(context.Background())
	if _, _, err := MemoizeWorkspaceRole(second, "usr", "ws", load); err != nil {
		t.Fatal(err)
	}
	if loads != 2 {
		t.Fatalf("next request loads=%d, want 2", loads)
	}
}
