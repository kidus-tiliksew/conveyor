package workorder

// Companion claim admission at the work-order service boundary
// (req-companion-connections AC-2.3, AC-2.4, AC-2.5; component-companions v2
// invariants 2, 3, and 5; component-work-orders, Claim admission). The
// service derives the Companion inputs of a claim only from the trusted
// context actor that Companion authentication installs, never from client
// input, and checks them before any side effect. Every backend repeats the
// check against locked state when it accepts the claim or renews its lease.

import (
	"context"
	"errors"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// companionClaimAdmission sets the claim's Companion inputs from the context
// actor and admits them. A claim by a person never carries Companion
// attribution, whatever its caller set. A Companion claim takes the
// connection's live configuration, a handle the connection currently
// registers, and a task that is unassigned or assigned to that connection
// (component-companions invariant 2); the owner's capabilities never admit
// it, and a task assigned to the owner refuses it.
func companionClaimAdmission(ctx context.Context, st store.Store, claim *core.WorkOrderClaim, order core.WorkOrder, task core.Task) error {
	actor := store.ActorFromContext(ctx)
	if actor.Role != core.ActorCompanion {
		claim.CompanionID, claim.AgentHandle = "", ""
		return nil
	}
	if !actor.Complete() {
		return store.WithCompanionCause(store.CompanionCauseIncomplete, store.ErrCompanionClaimRefused)
	}
	companions, ok := st.(store.CompanionStore)
	if !ok {
		return store.WithCompanionCause(store.CompanionCauseStoreUnavailable, store.ErrCompanionClaimRefused)
	}
	claim.CompanionID, claim.OwnerUserID, claim.AgentHandle = actor.CompanionID, actor.OwnerUserID, strings.TrimSpace(actor.AgentHandle)
	connection, err := companions.GetCompanionConnection(ctx, task.Workspace, actor.CompanionID)
	if errors.Is(err, store.ErrNotFound) {
		return store.ErrCompanionClaimRefused
	}
	if err != nil {
		return err
	}
	if claim.AgentHandle != "" {
		if _, err = companions.GetCompanionAgent(ctx, task.Workspace, actor.CompanionID, claim.AgentHandle); errors.Is(err, store.ErrNotFound) {
			return store.WithCompanionCause(store.CompanionCauseHandleUnknown, store.ErrCompanionClaimRefused)
		} else if err != nil {
			return err
		}
	}
	// The owner's live operator binding is read under the claim lock; here
	// the service refuses everything else before any side effect.
	state := store.CompanionClaimState{Connection: connection, Found: true, OwnerEligible: true}
	return store.CompanionClaimRefusal(state, store.CompanionClaimSubjectFor(task.Workspace, *claim, order, task.Assignee))
}

// companionRenewalAdmission binds a renewal to the claim's stored identity:
// a Companion's lease is renewed only by that same Companion, and a
// Companion never renews a person's lease. The backend rechecks the
// connection's live state under its renewal lock.
func companionRenewalAdmission(ctx context.Context, order core.WorkOrder) error {
	actor := store.ActorFromContext(ctx)
	switch {
	case actor.Role == core.ActorCompanion && (order.CompanionID == "" || actor.CompanionID != order.CompanionID):
		return store.ErrCompanionClaimRefused
	case actor.Role != core.ActorCompanion && order.CompanionID != "" && isRequestActor(actor):
		return store.ErrCompanionClaimRefused
	}
	return nil
}

// isRequestActor reports whether the actor is a person's request, as
// opposed to a system or test actor that renews on the store's behalf.
func isRequestActor(actor core.Actor) bool { return actor.Role == core.ActorUser }

// companionOrdersCommitted runs the Companion claimable hook after a
// committed write. A service without a dispatcher or hooks does nothing.
func (s *Service) companionOrdersCommitted(ctx context.Context, taskID string, orderIDs []string, source string) {
	if s.Dispatcher == nil || s.Dispatcher.Companions == nil {
		return
	}
	s.Dispatcher.Companions.OrdersCommitted(ctx, taskID, orderIDs, source)
}
