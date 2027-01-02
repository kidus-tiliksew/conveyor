package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// namedClaim is the optional work order claim that a pre-claim write names.
// A caller sends both fields or neither. The guard judges only the pair that
// the call names: the connection is stateless, so a call without the pair
// cannot prove that its caller holds no claim elsewhere.
type namedClaim struct {
	WorkOrderID string
	SessionID   string
}

func (c namedClaim) named() bool { return c.WorkOrderID != "" || c.SessionID != "" }

// namedClaimFieldLimit bounds each identifier, as the MCP schemas do.
const namedClaimFieldLimit = 256

// Refusal codes for a pre-claim write that names a claim.
const (
	namedClaimLiveCode       = "named_claim_live"
	namedClaimUnverifiedCode = "named_claim_unverified"
)

// errNamedClaimIncomplete is the answer for a pair with one field missing.
var errNamedClaimIncomplete = errors.New("work_order_id and session_id must be sent together or not at all")

// newNamedClaim checks the shape of a supplied pair. An identifier must be
// nonblank, printable, free of surrounding spaces, and within the field limit,
// so a malformed pair never reaches a store read.
func newNamedClaim(workOrderID, sessionID string, workOrderSet, sessionSet bool) (namedClaim, error) {
	if !workOrderSet && !sessionSet {
		return namedClaim{}, nil
	}
	if !workOrderSet || !sessionSet {
		return namedClaim{}, errNamedClaimIncomplete
	}
	for field, value := range map[string]string{"work_order_id": workOrderID, "session_id": sessionID} {
		if err := checkNamedClaimField(field, value); err != nil {
			return namedClaim{}, err
		}
	}
	return namedClaim{WorkOrderID: workOrderID, SessionID: sessionID}, nil
}

func checkNamedClaimField(field, value string) error {
	if value == "" || strings.TrimSpace(value) != value || len(value) > namedClaimFieldLimit {
		return errors.New(field + " must be a nonblank identifier of at most 256 bytes without surrounding spaces")
	}
	for _, r := range value {
		if !unicode.IsPrint(r) || unicode.IsSpace(r) {
			return errors.New(field + " must hold printable characters without spaces")
		}
	}
	return nil
}

// formNamedClaim reads the pair from a parsed multipart write. Each field may
// appear once across the form and the query string, so a repeated or
// conflicting identity is refused rather than resolved by picking one copy.
func formNamedClaim(r *http.Request) (namedClaim, error) {
	read := func(field string) (string, bool, error) {
		values := append(append([]string(nil), r.URL.Query()[field]...), r.MultipartForm.Value[field]...)
		switch len(values) {
		case 0:
			return "", false, nil
		case 1:
			return values[0], true, nil
		}
		return "", false, errors.New(field + " must be sent once")
	}
	workOrderID, workOrderSet, err := read("work_order_id")
	if err != nil {
		return namedClaim{}, err
	}
	sessionID, sessionSet, err := read("session_id")
	if err != nil {
		return namedClaim{}, err
	}
	return newNamedClaim(workOrderID, sessionID, workOrderSet, sessionSet)
}

// mcpNamedClaim reads the pair from MCP tool arguments. A present field must
// be a string.
func mcpNamedClaim(args map[string]any) (namedClaim, error) {
	read := func(field string) (string, bool, error) {
		raw, present := args[field]
		if !present {
			return "", false, nil
		}
		value, ok := raw.(string)
		if !ok {
			return "", false, errors.New(field + " must be a string")
		}
		return value, true, nil
	}
	workOrderID, workOrderSet, err := read("work_order_id")
	if err != nil {
		return namedClaim{}, err
	}
	sessionID, sessionSet, err := read("session_id")
	if err != nil {
		return namedClaim{}, err
	}
	return newNamedClaim(workOrderID, sessionID, workOrderSet, sessionSet)
}

// refuseNamedLiveClaim refuses a pre-claim write whose call names a live work
// order claim. It reads the one named order, so the cost never grows with the
// workspace's orders. It fails closed: a named order that is missing, held by
// another session or owner, or unreadable refuses the write. A claim whose
// lease or deadline has passed, or that the caller released or submitted, is
// not live and does not refuse the write. A pair that names an order nobody
// claimed under that session is refused. A call that names no pair runs only the
// ordinary capability checks that already admitted it.
func (s *Server) refuseNamedLiveClaim(ctx context.Context, claim namedClaim) error {
	if !claim.named() {
		return nil
	}
	order, err := s.Store.GetWorkOrderWithoutSnapshots(ctx, claim.WorkOrderID)
	if errors.Is(err, store.ErrNotFound) {
		return namedClaimUnverified(err)
	}
	if err != nil {
		// A failed read is a store failure and never reads as permission.
		return err
	}
	if order.SessionID == "" {
		// The order records no session now. The pair names an ended claim
		// only when the claim event of the order's last attempt records this
		// session and the caller. An order that nobody claimed has no such
		// event, so its pair is refused.
		ended, err := s.namedClaimEnded(ctx, order, claim)
		if err != nil {
			return err
		}
		if !ended {
			return namedClaimUnverified(store.ErrWorkOrderClaimUnauthorized)
		}
		return nil
	}
	if order.SessionID != claim.SessionID {
		return namedClaimUnverified(store.ErrWorkOrderClaimUnauthorized)
	}
	if _, err := claimantOwnsOrder(ctx, order); err != nil {
		return namedClaimUnverified(err)
	}
	if liveWorkOrderClaim(order, time.Now()) {
		return core.NewRefusal(store.ErrWorkOrderClaimUnauthorized, namedClaimLiveCode,
			"This call names a live work order claim, and a work order cannot change workspace documents.",
			"Conveyor did not publish the reference document.",
			&core.RefusalStep{Actor: core.RefusalOperator, Text: "Publish the reference document with your personal credential outside a work order."})
	}
	return nil
}

// namedClaimEnded reports whether the order's last attempt was a claim by
// the caller under the named session. It reads only that task's events.
func (s *Server) namedClaimEnded(ctx context.Context, order core.WorkOrder, claim namedClaim) (bool, error) {
	claimant, ok := mcpCallerClaimant(ctx)
	if !ok || order.LastAttemptID == "" {
		return false, nil
	}
	events, err := s.Store.ListCompactEvents(ctx, order.TaskID)
	if err != nil {
		return false, err
	}
	identity := core.WorkOrderClaimIdentity{ClaimantID: claimant, SessionID: claim.SessionID}
	for i := len(events) - 1; i >= 0; i-- {
		if store.ReleasedCheckpointClaimEventMatches(events[i], order, identity) {
			return true, nil
		}
	}
	return false, nil
}

// namedClaimUnverified is the refusal for a pair that Conveyor cannot match to
// the caller's own claim. It names no other person's claim.
func namedClaimUnverified(cause error) error {
	return core.NewRefusal(cause, namedClaimUnverifiedCode,
		"This call names a work order claim that Conveyor cannot match to your own claim.",
		"Conveyor did not publish the reference document.",
		&core.RefusalStep{Actor: core.RefusalThisAgent, Text: "Send the work_order_id and session_id of your own claim, or send neither field."})
}
