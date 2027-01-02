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
// outside allowed_stages; a task assigned to a member, the owning operator
// included, or to another connection; and an agent handle the connection does not currently register.
// The owner's own capabilities never widen the decision.
func CompanionClaimRefusal(state CompanionClaimState, subject CompanionClaimSubject) error {
	connection := state.Connection
	companionID := strings.TrimSpace(subject.CompanionID)
	if !state.Found || connection.ID != companionID || connection.WorkspaceID != subject.WorkspaceID {
		return companionClaimRefused("the companion connection is not in this workspace")
	}
	if !connection.Active() {
		return WithCompanionCause(CompanionCauseRevoked, companionClaimRefused("the companion connection is revoked"))
	}
	if !state.OwnerEligible || connection.OwnerUserID != strings.TrimSpace(subject.OwnerUserID) {
		return WithCompanionCause(CompanionCauseOwnerInactive, companionClaimRefused("the companion connection's owner is not an active operator of the workspace"))
	}
	if !slices.Contains(connection.Capabilities, core.CapabilityClaimWork) {
		return WithCompanionCause(CompanionCauseCapabilityMissing, companionClaimRefused("the companion connection does not hold claim_work"))
	}
	if !CompanionStageAllows(connection.AllowedStages, subject.Stage) {
		return WithCompanionCause(CompanionCauseStageDenied, companionClaimRefused("%s", CompanionStageRefusalText(subject.Stage)))
	}
	// A connection reaches only an unassigned task or a task assigned to
	// itself. A member assignee, the owning operator included, and another
	// connection refuse it (component-companions invariant 2).
	if subject.Assignee != nil && subject.Assignee.CompanionID != companionID {
		return WithCompanionCause(CompanionCauseAssigned, companionClaimRefused("%s", assignedRefusalText(subject.Assignee)))
	}
	if handle := strings.TrimSpace(subject.AgentHandle); handle != "" && !slices.Contains(connection.RosterHandles, handle) {
		return WithCompanionCause(CompanionCauseHandleUnknown, companionClaimRefused("agent handle %s is not registered by this companion connection", handle))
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
	return WithCompanionCause(CompanionCauseStoreUnavailable, companionClaimRefused("this store keeps no companion connections"))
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
	if err := m.checkWorkOrderTokenLocked(ctx); err != nil {
		return core.WorkOrder{}, err
	}
	return m.renewWorkerClaimLocked(ctx, taskLease, workOrderID, claim, lease, m.companionPolicyLocked(ctx))
}

// assignedRefusalText is the refusal text of a claim the assignment
// reserves to another identity. The dashboard matches its shape, so it
// keeps the assigned ID and never a display name (req-task-lifecycle-and-queue
// AC-2.3).
func assignedRefusalText(assignee *core.TaskAssignee) string {
	return fmt.Sprintf("task is assigned to %s; only that assignee may claim its work orders", assignee.AssigneeID())
}

// CompanionStageRefusalText is the refusal text of a Companion claim, and of
// the read that projects it, for an order whose stage is outside the
// connection's allowed_stages (component-companions invariant 2).
func CompanionStageRefusalText(stage core.Stage) string {
	return fmt.Sprintf("stage %s is outside the companion connection's allowed stages", stage)
}

// AssignedClaimRefusalText is the text a read projects for an order that the
// caller cannot claim because of the task's assignee
// (req-task-lifecycle-and-queue AC-2.6).
func AssignedClaimRefusalText(assignee *core.TaskAssignee) string {
	return assignedRefusalText(assignee)
}

// MemberClaimRefusal decides a member's claim against the task's assignee
// (component-work-orders invariant 10; component-companions invariant 2).
// A task assigned to another member refuses it. A task assigned to a
// Companion connection refuses it when the order's stage is in that
// connection's allowed_stages, read when the claim is judged, and admits it
// as an unassigned task's order at any other stage. The connection's owner
// is a member like any other here: it gains nothing from the assignment.
func MemberClaimRefusal(taskID string, assignee *core.TaskAssignee, userID string, stage core.Stage) error {
	switch {
	case assignee == nil:
		return nil
	case assignee.IsCompanion():
		if !CompanionStageAllows(assignee.CompanionStages, stage) {
			return nil
		}
	case assignee.UserID == strings.TrimSpace(userID) && assignee.UserID != "":
		return nil
	}
	return &memberAssignedError{text: fmt.Sprintf("task %s is assigned to %s; only that assignee may claim its work orders", taskID, assignee.AssigneeID())}
}

// memberAssignedError is MemberClaimRefusal's error. Its text is the
// sentence the dashboard matches; its type lets a claim site code it
// without reading the text.
type memberAssignedError struct{ text string }

func (e *memberAssignedError) Error() string { return e.text }

// AssigneeReservedFor reports whether the task's assignee reserves an order
// of stage away from a caller. companionID is the calling connection, or ""
// for a member whose user ID is userID. It is the read-side twin of
// MemberClaimRefusal and of the assignee clause of CompanionClaimRefusal, so
// reads and claims share one rule; it grants no claim.
func AssigneeReservedFor(assignee *core.TaskAssignee, companionID, userID string, stage core.Stage) bool {
	if assignee == nil {
		return false
	}
	if companionID = strings.TrimSpace(companionID); companionID != "" {
		return assignee.CompanionID != companionID
	}
	return MemberClaimRefusal("", assignee, userID, stage) != nil
}

// NormalizeAssigneeTarget turns the two assignment inputs into the one
// requested assignee: nil when both are empty (a clear), a member, or a
// connection. Two nonempty inputs are refused with ErrAssigneeAmbiguous
// (component-task-lifecycle invariant 26).
func NormalizeAssigneeTarget(userID, companionID string) (*core.TaskAssignee, error) {
	userID, companionID = strings.TrimSpace(userID), strings.TrimSpace(companionID)
	switch {
	case userID != "" && companionID != "":
		return nil, fmt.Errorf("name assignee_user_id or assignee_companion_id, not both: %w", ErrAssigneeAmbiguous)
	case companionID != "":
		return &core.TaskAssignee{CompanionID: companionID}, nil
	case userID != "":
		return &core.TaskAssignee{UserID: userID}, nil
	}
	return nil, nil
}

// CompanionAssigneeRefusal decides whether a connection, read under its row
// lock in the assignment's transaction, may become a task's assignee: it
// must exist in the task's workspace, be unrevoked, and hold claim_work
// (req-task-lifecycle-and-queue AC-2.5; component-companions invariant 10).
// A connection of another workspace is as missing as an unknown one.
func CompanionAssigneeRefusal(connection CompanionConnection, found bool, workspaceID, companionID string) error {
	if !found || connection.ID != companionID || connection.WorkspaceID != workspaceID {
		return fmt.Errorf("assignee companion connection %s is not in workspace %s: %w", companionID, workspaceID, ErrAssigneeCompanionNotFound)
	}
	if !connection.Active() {
		return fmt.Errorf("assignee companion connection %s is revoked: %w", companionID, ErrAssigneeCompanionRevoked)
	}
	if !slices.Contains(connection.Capabilities, core.CapabilityClaimWork) {
		return fmt.Errorf("assignee companion connection %s lacks %s capability in workspace %s: %w", companionID, core.CapabilityClaimWork, workspaceID, ErrAssigneeLacksCapability)
	}
	return nil
}

// CompanionAssigneeFacts fills the live read facts of an assigned
// connection from its record and its owner's eligibility: the name, a copy
// of allowed_stages, and whether the connection is unavailable to claim
// (revoked, without claim_work, or with an owner who is not an active
// operator). A connection that no longer exists keeps its ID and reads as
// unavailable, so a reservation is never turned into an unassigned task.
func CompanionAssigneeFacts(assignee *core.TaskAssignee, connection CompanionConnection, found, ownerEligible bool) {
	if assignee == nil || !assignee.IsCompanion() {
		return
	}
	if !found {
		assignee.Name, assignee.CompanionStages, assignee.CompanionUnavailable = "", nil, CompanionUnavailableMissing
		return
	}
	assignee.Name = connection.Name
	assignee.CompanionStages = append([]string(nil), connection.AllowedStages...)
	switch {
	case !connection.Active():
		assignee.CompanionUnavailable = CompanionUnavailableRevoked
	case !slices.Contains(connection.Capabilities, core.CapabilityClaimWork):
		assignee.CompanionUnavailable = CompanionUnavailableNoClaimWork
	case !ownerEligible:
		assignee.CompanionUnavailable = CompanionUnavailableOwner
	default:
		assignee.CompanionUnavailable = ""
	}
}

// Reasons an assigned connection cannot claim now, held in
// core.TaskAssignee.CompanionUnavailable (component-companions invariants 3
// and 10).
const (
	CompanionUnavailableMissing     = "the assigned companion connection no longer exists"
	CompanionUnavailableRevoked     = "the assigned companion connection is revoked"
	CompanionUnavailableNoClaimWork = "the assigned companion connection does not hold claim_work"
	CompanionUnavailableOwner       = "the assigned companion connection's owner is not an active operator of the workspace"
)

// AssignmentEventPayload is the payload of a task.assignee.set or
// task.assignee.cleared event a command appends. A member set carries only
// assignee_user_id; a connection set carries assignee_companion_id and the
// connection's name at that moment in assignee_companion_name; a clear
// carries an empty assignee_user_id (component-task-lifecycle invariant 26).
func AssignmentEventPayload(target *core.TaskAssignee, companionName string) (string, map[string]any) {
	switch {
	case target == nil:
		return "task.assignee.cleared", map[string]any{"assignee_user_id": ""}
	case target.IsCompanion():
		return "task.assignee.set", map[string]any{"assignee_companion_id": target.CompanionID, "assignee_companion_name": companionName}
	default:
		return "task.assignee.set", map[string]any{"assignee_user_id": target.UserID}
	}
}

// AssigneeRow is one task's assignee as a backend's read of the task row and
// its joined member or connection columns returns it. The member arm is set
// when MemberFound; the connection arm when CompanionID is not empty.
type AssigneeRow struct {
	UserID      string
	MemberFound bool
	Email       string
	DisplayName string

	CompanionID    string
	CompanionFound bool
	Name           string
	Capabilities   []byte
	AllowedStages  []byte
	Revoked        bool
	OwnerStatus    string
	OwnerRole      string
	OwnerBound     bool
}

// Assignee decodes the row into the task's assignee. A member whose binding
// is gone reads as no assignee, as every backend read did before
// connections. A connection keeps its ID even when its row is gone, so a
// reservation never turns into an unassigned task; it then reads as
// unavailable. A stored list that does not decode is an error, and the read
// returns no partial result.
func (r AssigneeRow) Assignee() (*core.TaskAssignee, error) {
	if r.CompanionID != "" {
		assignee := &core.TaskAssignee{CompanionID: r.CompanionID}
		if !r.CompanionFound {
			CompanionAssigneeFacts(assignee, CompanionConnection{}, false, false)
			return assignee, nil
		}
		capabilities, err := DecodeCompanionList(r.Capabilities, CompanionCapabilityAdmitted)
		if err != nil {
			return nil, fmt.Errorf("decode companion connection %s capabilities: %w", r.CompanionID, err)
		}
		stages, err := DecodeCompanionList(r.AllowedStages, CompanionStageAdmitted)
		if err != nil {
			return nil, fmt.Errorf("decode companion connection %s allowed stages: %w", r.CompanionID, err)
		}
		connection := CompanionConnection{ID: r.CompanionID, Name: r.Name, Capabilities: capabilities, AllowedStages: stages}
		if r.Revoked {
			revoked := time.Time{}
			connection.RevokedAt = &revoked
		}
		CompanionAssigneeFacts(assignee, connection, true, CompanionOwnerEligible(r.OwnerStatus, core.WorkspaceRole(r.OwnerRole), r.OwnerBound))
		return assignee, nil
	}
	if r.UserID == "" || !r.MemberFound {
		return nil, nil
	}
	return &core.TaskAssignee{UserID: r.UserID, Email: r.Email, DisplayName: r.DisplayName}, nil
}
