package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// ClaimSessionReader is the read surface of the claim session check. Neither
// read selects an authority snapshot or another order's row
// (component-work-orders invariant 23).
type ClaimSessionReader interface {
	GetWorkOrderWithoutSnapshots(ctx context.Context, id string) (core.WorkOrder, error)
	OtherWorkOrderHoldsSession(ctx context.Context, workOrderID, sessionID string) (bool, error)
}

// ResolveClaimSession binds a presented session to one order of the bound
// workspace. It returns the order, without snapshots, when the order's
// projected session is the presented non-empty session. Otherwise it answers
// ErrWorkOrderClaimUnauthorized when another order of the workspace holds the
// session and ErrWorkOrderClaimLost when none does or the session is empty;
// an empty session answers without a read. These are the answers the former
// scan of ListWorkOrders gave (component-mcp-protocol, Claim-bound
// authorization; component-work-orders invariant 23).
func ResolveClaimSession(ctx context.Context, st ClaimSessionReader, workOrderID, sessionID string) (core.WorkOrder, error) {
	order, _, err := resolveClaimSession(ctx, st, workOrderID, sessionID)
	return order, err
}

// resolveClaimSession is ResolveClaimSession that also returns the row its
// read found when the answer is ErrWorkOrderClaimLost, or nil when the read
// found no order or did not run.
func resolveClaimSession(ctx context.Context, st ClaimSessionReader, workOrderID, sessionID string) (core.WorkOrder, *core.WorkOrder, error) {
	if sessionID == "" {
		return core.WorkOrder{}, nil, ErrWorkOrderClaimLost
	}
	order, err := st.GetWorkOrderWithoutSnapshots(ctx, workOrderID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		// A failed read is a store failure and never reads as a lost claim
		// (DEC-105(1)).
		return core.WorkOrder{}, nil, err
	}
	if err == nil && order.SessionID == sessionID {
		return order, nil, nil
	}
	var found *core.WorkOrder
	if err == nil {
		found = &order
	}
	held, err := st.OtherWorkOrderHoldsSession(ctx, workOrderID, sessionID)
	if err != nil {
		return core.WorkOrder{}, nil, err
	}
	if held {
		return core.WorkOrder{}, nil, ErrWorkOrderClaimUnauthorized
	}
	return core.WorkOrder{}, found, ErrWorkOrderClaimLost
}

// ResolveReleaseSession is ResolveClaimSession for release_work_order. It
// makes the same reads in the same order and returns the same order and the
// same ErrWorkOrderClaimUnauthorized. Where ResolveClaimSession answers
// ErrWorkOrderClaimLost, it names the one cause that the row it read shows
// (feature-refusal-next-step change 2). An unknown order keeps the generic
// answer, because an order of another workspace reads the same (AC-1.6;
// DEC-19). Other tools keep ResolveClaimSession.
func ResolveReleaseSession(ctx context.Context, st ClaimSessionReader, workOrderID, sessionID, claimantID string) (core.WorkOrder, error) {
	order, found, err := resolveClaimSession(ctx, st, workOrderID, sessionID)
	if err == nil || !errors.Is(err, ErrWorkOrderClaimLost) {
		return order, err
	}
	return core.WorkOrder{}, ClaimLoss{Op: OpRelease, OrderID: workOrderID, Order: found, SessionID: sessionID, ClaimantID: claimantID, Now: time.Now().UTC(), Cause: err}.Refusal()
}

// ResolveEvidenceSession is ResolveClaimSession for the implementer evidence
// upload. It makes the same reads in the same order and returns the same
// order. Where the row it read belongs to no other claimant, it names the one
// cause that row shows, as ResolveReleaseSession does. An unknown order and an
// order another claimant holds keep the generic answers, so a refusal never
// tells a caller about another person's claim (component-mcp-protocol).
func ResolveEvidenceSession(ctx context.Context, st ClaimSessionReader, workOrderID, sessionID, claimantID string) (core.WorkOrder, error) {
	if sessionID == "" {
		return core.WorkOrder{}, ErrWorkOrderClaimLost
	}
	order, err := st.GetWorkOrderWithoutSnapshots(ctx, workOrderID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return core.WorkOrder{}, err
	}
	if err == nil && order.SessionID == sessionID {
		return order, nil
	}
	found := err == nil
	held, err := st.OtherWorkOrderHoldsSession(ctx, workOrderID, sessionID)
	if err != nil {
		return core.WorkOrder{}, err
	}
	generic := ErrWorkOrderClaimLost
	if held {
		generic = ErrWorkOrderClaimUnauthorized
	}
	if !found || claimantID == "" || order.WorkerID != "" || order.ClaimantID != "" && order.ClaimantID != claimantID {
		return core.WorkOrder{}, generic
	}
	if held || order.SessionID != "" {
		return core.WorkOrder{}, implementerEvidenceClaimLoss(EvidenceCodeSession, order.TaskID, generic)
	}
	return core.WorkOrder{}, implementerEvidenceEndedClaim(order, generic)
}

// RenewalClaimRefusal answers a renewal that found no claim of the caller,
// after the store's own cancelled, preempted, and checkpoint refusals. A
// session that another order holds, and another claimant on the order's own
// session, get the bare ErrWorkOrderClaimUnauthorized that every other claim
// act gives, so the answer names no holder (component-work-orders rule 2;
// req-refusal-next-step AC-1.6). Every other loss keeps ClaimLoss.Refusal.
// heldElsewhere runs only when the projected order holds another session or
// none, and its failure is the answer.
func RenewalClaimRefusal(loss ClaimLoss, heldElsewhere func() (bool, error)) error {
	if loss.Order == nil || strings.TrimSpace(loss.SessionID) == "" {
		return loss.Refusal()
	}
	if loss.Now.IsZero() {
		loss.Now = time.Now().UTC()
	}
	order := ProjectWorkOrderAt(*loss.Order, loss.Now)
	if order.SessionID == loss.SessionID {
		if order.ClaimantID != loss.ClaimantID {
			return ErrWorkOrderClaimUnauthorized
		}
		return loss.Refusal()
	}
	held, err := heldElsewhere()
	if err != nil {
		return err
	}
	if held {
		return ErrWorkOrderClaimUnauthorized
	}
	return loss.Refusal()
}

// GetWorkOrderWithoutSnapshots reads one order of the selected workspace as
// GetWorkOrder does, with both authority snapshots and the assignee cleared,
// as the durable backends' activityWorkOrderColumns read returns it.
func (m *memory) GetWorkOrderWithoutSnapshots(ctx context.Context, id string) (core.WorkOrder, error) {
	order, err := m.GetWorkOrder(ctx, id)
	if err != nil {
		return core.WorkOrder{}, err
	}
	order.Assignee = nil
	return withoutAuthoritySnapshots(order), nil
}

// OtherWorkOrderHoldsSession scans the selected workspace's orders with the
// read-time projection, as the durable backends' predicate does in SQL.
func (m *memory) OtherWorkOrderHoldsSession(ctx context.Context, workOrderID, sessionID string) (bool, error) {
	if sessionID == "" {
		return false, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.otherWorkOrderHoldsSessionLocked(ctx, workOrderID, sessionID, time.Now().UTC()), nil
}

// otherWorkOrderHoldsSessionLocked is the scan of OtherWorkOrderHoldsSession
// at now. The caller holds m.mu, for reading or for writing.
func (m *memory) otherWorkOrderHoldsSessionLocked(ctx context.Context, workOrderID, sessionID string, now time.Time) bool {
	selected, scoped := WorkspaceFromContext(ctx)
	scoped = scoped && selected != ""
	for id, order := range m.workOrders {
		if id == workOrderID || order.SessionID != sessionID {
			continue
		}
		if scoped && m.tasks[order.TaskID].Workspace != selected {
			continue
		}
		if ProjectWorkOrderAt(order, now).SessionID == sessionID {
			return true
		}
	}
	return false
}

// GetWorkOrderGovernancePin projects the order's stored pin through
// core.GovernanceReferencePin, as the durable backends project it in SQL.
func (m *memory) GetWorkOrderGovernancePin(ctx context.Context, id string) (*core.GovernanceSnapshot, error) {
	order, err := m.GetWorkOrder(ctx, id)
	if err != nil || order.GovernanceSnapshot == nil {
		return nil, err
	}
	pin := core.GovernanceReferencePin(*order.GovernanceSnapshot)
	return &pin, nil
}

// GetTaskRepository reads one task's repository in the selected workspace, as
// the durable backends' single-column read does.
func (m *memory) GetTaskRepository(ctx context.Context, id string) (string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	task, ok := m.tasks[id]
	if selected, present := WorkspaceFromContext(ctx); ok && present && selected != "" && task.Workspace != selected {
		ok = false
	}
	if !ok {
		return "", fmt.Errorf("%w: task %s", ErrNotFound, id)
	}
	return task.Repo, nil
}
