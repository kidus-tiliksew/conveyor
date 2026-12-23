package core

import (
	"testing"
	"time"
)

// TestClaimRulesDerived gives ClaimableAt orders whose stored Claimable value
// contradicts their state, and requires the answer to follow the state, the
// suppression, and the retry time alone (component-work-orders).
func TestClaimRulesDerived(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	for _, row := range []struct {
		name  string
		order WorkOrder
		want  bool
	}{
		{"queued with a false value", WorkOrder{State: WorkOrderQueued, Claimable: false}, true},
		{"suppressed with a true value", WorkOrder{State: WorkOrderQueued, Claimable: true, RetrySuppressed: true}, false},
		{"retry time ahead with a true value", WorkOrder{State: WorkOrderQueued, Claimable: true, NextRetryAt: now.Add(time.Second)}, false},
		{"retry time reached with a false value", WorkOrder{State: WorkOrderQueued, Claimable: false, NextRetryAt: now}, true},
		{"claimed with a true value", WorkOrder{State: WorkOrderClaimed, Claimable: true}, false},
	} {
		if got := row.order.ClaimableAt(now); got != row.want {
			t.Errorf("%s: ClaimableAt = %t, want %t", row.name, got, row.want)
		}
	}
}
