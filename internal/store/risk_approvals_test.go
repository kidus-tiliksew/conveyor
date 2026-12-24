package store

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
)

type approvalPermissionBatchCall struct {
	users      []string
	workspace  string
	capability core.Capability
}

// approvalPermissionBatchProbe answers batch permission reads with a fixed map
// and error, and records each call. Any other store method panics.
type approvalPermissionBatchProbe struct {
	Store
	answers map[string]bool
	err     error
	calls   []approvalPermissionBatchCall
}

func (p *approvalPermissionBatchProbe) AuthorizeWorkspace(context.Context, string, string, core.Capability) (bool, error) {
	panic("the batch read asked for a single answer")
}

func (p *approvalPermissionBatchProbe) AuthorizeWorkspaceUsers(_ context.Context, users []string, workspace string, capability core.Capability) (map[string]bool, error) {
	p.calls = append(p.calls, approvalPermissionBatchCall{slices.Clone(users), workspace, capability})
	return p.answers, p.err
}

func (p *approvalPermissionBatchProbe) requireOneCall(t *testing.T, users ...string) {
	t.Helper()
	if len(p.calls) != 1 || !slices.Equal(p.calls[0].users, users) || p.calls[0].workspace != "demo" || p.calls[0].capability != core.CapabilityOperateGates {
		t.Fatalf("calls = %+v, want one gate read of %v in demo", p.calls, users)
	}
}

func TestBatchPermissionWrapperResult(t *testing.T) {
	cause := errors.New("read stopped partway")
	read := func(probe *approvalPermissionBatchProbe) (map[string]bool, error) {
		st := WithCapabilityAuthorizer(nil, probe).(CapabilityAuthorizer)
		return st.AuthorizeWorkspaceUsers(t.Context(), []string{"operator", "viewer"}, "demo", core.CapabilityOperateGates)
	}
	failing := &approvalPermissionBatchProbe{answers: map[string]bool{"operator": true}, err: cause}
	got, err := read(failing)
	if got != nil {
		t.Fatalf("answers = %v beside error %v, want a nil map", got, err)
	}
	if !errors.Is(err, cause) {
		t.Fatalf("error = %v, want %v", err, cause)
	}
	failing.requireOneCall(t, "operator", "viewer")

	want := map[string]bool{"operator": true, "viewer": false}
	clean := &approvalPermissionBatchProbe{answers: maps.Clone(want)}
	got, err = read(clean)
	if err != nil || !maps.Equal(got, want) {
		t.Fatalf("clean read = %v, %v, want %v", got, err, want)
	}
	clean.requireOneCall(t, "operator", "viewer")
}

func TestBatchPermissionGatekeeperFailure(t *testing.T) {
	cause := errors.New("read stopped partway")
	task := riskTask(riskpolicy.ModeEnforce, true)
	task.Workspace = "demo"
	inputs := ApprovalBatchInputs{OrdersLoaded: true, RatingsLoaded: true, ClaimsLoaded: true, ApprovalsLoaded: true}
	evaluate := func(probe *approvalPermissionBatchProbe) (map[string]ApprovalEvaluation, error) {
		return EvaluateTaskApprovalsBatchInputs(t.Context(), probe, []core.Task{task}, inputs, nil, "prospective")
	}
	failing := &approvalPermissionBatchProbe{answers: map[string]bool{"prospective": true}, err: cause}
	got, err := evaluate(failing)
	if got != nil {
		t.Fatalf("evaluations = %v beside error %v, want none", got, err)
	}
	if !errors.Is(err, cause) {
		t.Fatalf("error = %v, want %v", err, cause)
	}
	failing.requireOneCall(t, "prospective")

	clean := &approvalPermissionBatchProbe{answers: map[string]bool{"prospective": true}}
	got, err = evaluate(clean)
	if err != nil || len(got) != 1 || !got[task.ID].Enforced {
		t.Fatalf("clean evaluation = %v, %v, want the enforcing task", got, err)
	}
	clean.requireOneCall(t, "prospective")
}
