package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// Companion claim eligibility at the locked store boundary
// (req-companion-connections AC-2.3, AC-2.4, AC-2.5; component-companions v2
// invariants 2, 3, and 5; component-work-orders, Claim admission). Every
// backend runs CompanionClaimRefusal under the same lock or transaction that
// accepts the claim or renews its lease, so a revocation, an owner demotion,
// an assignment, or a configuration change that commits first is seen by the
// claim, and one that commits later sees the claim.

// CompanionHookOwnerRead names the point in a Companion claim or renewal
// check right after the backend has read its connection owner's live
// eligibility and before it decides. A conformance test pauses there to
// commit an owner demotion between the read and the claim's commit.
const CompanionHookOwnerRead = "companion_owner_read"

type companionClaimTestHookKey struct{}

// WithCompanionClaimTestHook installs a test hook that every backend's
// Companion claim and renewal check runs at each named point.
func WithCompanionClaimTestHook(ctx context.Context, hook func(stage string) error) context.Context {
	return context.WithValue(ctx, companionClaimTestHookKey{}, hook)
}

// RunCompanionClaimTestHook runs the installed hook, if any; without one it
// does nothing.
func RunCompanionClaimTestHook(ctx context.Context, stage string) error {
	hook, _ := ctx.Value(companionClaimTestHookKey{}).(func(string) error)
	if hook == nil {
		return nil
	}
	return hook(stage)
}

// ErrCompanionClaimRefused is the refusal of a Companion claim or renewal
// that the connection's live state does not admit. It names no secret.
var ErrCompanionClaimRefused = errors.New("companion claim refused")

func companionClaimRefused(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrCompanionClaimRefused}, args...)...)
}

// CompanionClaimState is the live state a backend reads for one Companion
// claim inside its claim lock or transaction: the connection with its active
// roster handles, whether it exists, and whether its owner is still an active
// operator of the workspace.
type CompanionClaimState struct {
	Connection    CompanionConnection
	Found         bool
	OwnerEligible bool
}

// CompanionClaimSubject names what a Companion claim or renewal asks for: the
// connection, the owner snapshot from the trusted credential, the optional
// agent handle, the order's stage, and the task's current assignee.
type CompanionClaimSubject struct {
	WorkspaceID string
	CompanionID string
	OwnerUserID string
	AgentHandle string
	Stage       core.Stage
	Assignee    *core.TaskAssignee
}

// CompanionStageName maps a work-order stage to the allowed_stages name that
// admits it: the stage spec is admitted by the name plan, and every other
// admitted stage by its own name (component-companions invariant 2). A stage
// outside the Companion vocabulary maps to "".
func CompanionStageName(stage core.Stage) string {
	if stage == core.StageSpec {
		return "plan"
	}
	if core.IsCompanionStage(string(stage)) && stage != "plan" {
		return string(stage)
	}
	return ""
}

// CompanionStageAllows reports whether allowed admits a work order of
// stage. An empty allowlist admits nothing.
func CompanionStageAllows(allowed []string, stage core.Stage) bool {
	name := CompanionStageName(stage)
	return name != "" && slices.Contains(allowed, name)
}

// CompanionClaimRefusal decides one Companion claim or renewal from the live
// state read under the claim lock. It refuses a missing, foreign, or revoked
// connection; an owner who is no longer an active operator or who differs
// from the trusted owner snapshot; a connection without claim_work; a stage
// outside allowed_stages; a task with any assignee, the owning operator
// included; and an agent handle the connection does not currently register.
// The owner's own capabilities never widen the decision.
func CompanionClaimRefusal(state CompanionClaimState, subject CompanionClaimSubject) error {
	connection := state.Connection
	companionID := strings.TrimSpace(subject.CompanionID)
	if !state.Found || connection.ID != companionID || connection.WorkspaceID != subject.WorkspaceID {
		return companionClaimRefused("the companion connection is not in this workspace")
	}
	if !connection.Active() {
		return companionClaimRefused("the companion connection is revoked")
	}
	if !state.OwnerEligible || connection.OwnerUserID != strings.TrimSpace(subject.OwnerUserID) {
		return companionClaimRefused("the companion connection's owner is not an active operator of the workspace")
	}
	if !slices.Contains(connection.Capabilities, core.CapabilityClaimWork) {
		return companionClaimRefused("the companion connection does not hold claim_work")
	}
	if !CompanionStageAllows(connection.AllowedStages, subject.Stage) {
		return companionClaimRefused("stage %s is outside the companion connection's allowed stages", subject.Stage)
	}
	if subject.Assignee != nil {
		return companionClaimRefused("the task is assigned to a person, so no companion connection may claim its work orders")
	}
	if handle := strings.TrimSpace(subject.AgentHandle); handle != "" && !slices.Contains(connection.RosterHandles, handle) {
		return companionClaimRefused("agent handle %s is not registered by this companion connection", handle)
	}
	return nil
}

// ClaimCallerRefusal binds a claim command to its caller under the lock or
// transaction that runs the command (component-mcp-protocol v48 invariant
// 8). A Companion actor reaches only an order whose stored Companion
// attribution names its own connection and whose claimant is its owner's
// run:<owner>. A person never reaches an order that stores a Companion
// attribution. So a person cannot use a Companion's claim, a Companion cannot
// use a person's claim, and one connection cannot use another's, the same
// owner's and session included. Other actors, such as the system, are not
// claim holders and pass unchanged.
func ClaimCallerRefusal(ctx context.Context, order core.WorkOrder) error {
	actor := ActorFromContext(ctx)
	switch actor.Role {
	case core.ActorCompanion:
		if order.CompanionID == "" || order.CompanionID != actor.CompanionID || order.ClaimantID != core.TaskRunClaimantID(actor.OwnerUserID) {
			return ErrWorkOrderClaimUnauthorized
		}
	case core.ActorUser:
		if order.CompanionID != "" {
			return ErrWorkOrderClaimUnauthorized
		}
	}
	return nil
}

// CompanionRenewalSubject builds the subject of a renewal from the stored
// claim attribution, never from caller input.
func CompanionRenewalSubject(workspaceID string, order core.WorkOrder, assignee *core.TaskAssignee) CompanionClaimSubject {
	return CompanionClaimSubject{WorkspaceID: workspaceID, CompanionID: order.CompanionID, OwnerUserID: order.OwnerUserID, AgentHandle: order.AgentHandle, Stage: order.Stage, Assignee: assignee}
}

// CompanionClaimSubjectFor builds the subject of a claim from the trusted
// claim inputs the service set.
func CompanionClaimSubjectFor(workspaceID string, claim core.WorkOrderClaim, order core.WorkOrder, assignee *core.TaskAssignee) CompanionClaimSubject {
	return CompanionClaimSubject{WorkspaceID: workspaceID, CompanionID: claim.CompanionID, OwnerUserID: claim.OwnerUserID, AgentHandle: claim.AgentHandle, Stage: order.Stage, Assignee: assignee}
}

// memoryCompanionPolicy is the check a memory claim or renewal runs under
// the memory mutex. The plain memory store keeps no Companion tables, so it
// refuses every Companion claim; the volatile backend passes its own check.
type memoryCompanionPolicy func(subject CompanionClaimSubject) error

func refuseMemoryCompanionClaim(CompanionClaimSubject) error {
	return companionClaimRefused("this store keeps no companion connections")
}

// companionClaimStateLocked reads the live Companion claim state from the
// volatile tables. The caller holds m.mu.
func (m *volatileMemory) companionClaimStateLocked(workspaceID, companionID string) CompanionClaimState {
	record, ok := m.companions.connections[memoryScopedKey{workspace: workspaceID, id: strings.TrimSpace(companionID)}]
	if !ok {
		return CompanionClaimState{}
	}
	return CompanionClaimState{
		Connection:    m.companionSummaryLocked(record),
		Found:         true,
		OwnerEligible: m.companionOwnerEligibleLocked(workspaceID, record.OwnerUserID),
	}
}

// companionPolicyLocked returns the check a claim or renewal runs under the
// memory mutex; the test hook runs after the owner read, still under it.
func (m *volatileMemory) companionPolicyLocked(ctx context.Context) memoryCompanionPolicy {
	return func(subject CompanionClaimSubject) error {
		state := m.companionClaimStateLocked(subject.WorkspaceID, subject.CompanionID)
		if err := RunCompanionClaimTestHook(ctx, CompanionHookOwnerRead); err != nil {
			return err
		}
		return CompanionClaimRefusal(state, subject)
	}
}

// ClaimWorkOrderCommand runs the memory claim with the volatile Companion
// check under the same mutex hold that accepts the claim, inside the task's
// side-effect lock as the base memory claim takes it.
func (m *volatileMemory) ClaimWorkOrderCommand(ctx context.Context, lifecycleLease taskops.TaskLease, id string, claim core.WorkOrderClaim) (core.WorkOrder, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.WorkOrder{}, err
	}
	return m.claimUnderTaskLock(ctx, id, func(locked context.Context) (core.WorkOrder, error) {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.claimWorkOrderLocked(locked, lifecycleLease, id, claim, m.companionPolicyLocked(locked))
	})
}

// RenewWorkerClaimCommand runs the memory renewal with the volatile
// Companion recheck under the same mutex hold that extends the lease.
func (m *volatileMemory) RenewWorkerClaimCommand(ctx context.Context, taskLease taskops.TaskLease, workOrderID string, claim core.WorkOrderClaimIdentity, lease time.Duration) (core.WorkOrder, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.WorkOrder{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.renewWorkerClaimLocked(ctx, taskLease, workOrderID, claim, lease, m.companionPolicyLocked(ctx))
}
