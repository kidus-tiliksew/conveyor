package store

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// TestWorkOrderTokenAdmitsOrder holds the rule that ends a token with its
// order: every state but a queued order for an unbound token, and the exact
// live attempt for a bound one, refuses it.
// case: AC-6.2
func TestWorkOrderTokenAdmitsOrder(t *testing.T) {
	now := time.Now().UTC()
	live := now.Add(time.Minute)
	unbound := WorkOrderToken{ID: "wot_a", WorkOrderID: "order", ExpiresAt: now.Add(time.Hour)}
	bound := unbound
	bound.AttemptID = "attempt-1"
	claimed := core.WorkOrder{ID: "order", State: core.WorkOrderClaimed, AttemptID: "attempt-1", LeaseExpiresAt: live}
	for _, test := range []struct {
		name  string
		token WorkOrderToken
		order core.WorkOrder
		want  bool
	}{
		{"unbound on queued", unbound, core.WorkOrder{ID: "order", State: core.WorkOrderQueued}, true},
		{"unbound on claimed", unbound, claimed, false},
		{"bound on its live attempt", bound, claimed, true},
		{"bound on another attempt", bound, core.WorkOrder{ID: "order", State: core.WorkOrderClaimed, AttemptID: "attempt-2", LeaseExpiresAt: live}, false},
		{"bound on a lost lease", bound, core.WorkOrder{ID: "order", State: core.WorkOrderClaimed, AttemptID: "attempt-1", LeaseExpiresAt: now.Add(-time.Second)}, false},
		{"bound after release", bound, core.WorkOrder{ID: "order", State: core.WorkOrderQueued, LastAttemptID: "attempt-1"}, false},
		{"bound after submission", bound, core.WorkOrder{ID: "order", State: core.WorkOrderSubmitted, AttemptID: "attempt-1"}, false},
		{"bound after completion", bound, core.WorkOrder{ID: "order", State: core.WorkOrderCompleted, AttemptID: "attempt-1"}, false},
		{"bound after cancellation", bound, core.WorkOrder{ID: "order", State: core.WorkOrderCancelled, AttemptID: "attempt-1"}, false},
		{"bound after timeout", bound, core.WorkOrder{ID: "order", State: core.WorkOrderTimedOut, AttemptID: "attempt-1"}, false},
		{"unbound after cancellation", unbound, core.WorkOrder{ID: "order", State: core.WorkOrderCancelled}, false},
		{"another order", bound, core.WorkOrder{ID: "other", State: core.WorkOrderClaimed, AttemptID: "attempt-1", LeaseExpiresAt: live}, false},
		{"revoked", WorkOrderToken{ID: "wot_a", WorkOrderID: "order", AttemptID: "attempt-1", ExpiresAt: now.Add(time.Hour), RevokedAt: now}, claimed, false},
		{"expired", WorkOrderToken{ID: "wot_a", WorkOrderID: "order", AttemptID: "attempt-1", ExpiresAt: now}, claimed, false},
	} {
		if got := WorkOrderTokenAdmitsOrder(test.token, test.order, now); got != test.want {
			t.Errorf("%s: admits=%v, want %v", test.name, got, test.want)
		}
	}
}

// TestPlanWorkOrderTokenIssue holds the issue rule: a queued order gets an
// unbound token, only the claimant's own live claim gets a bound one, and the
// lifetime stops at the execution deadline.
// case: AC-6.3
func TestPlanWorkOrderTokenIssue(t *testing.T) {
	now := WorkOrderTokenNow()
	claimant := core.TaskRunClaimantID("usr_a")
	deadline := now.Add(10 * time.Minute)
	claimed := core.WorkOrder{State: core.WorkOrderClaimed, AttemptID: "attempt-1", ClaimantID: claimant, LeaseExpiresAt: now.Add(time.Minute), ExecutionDeadline: deadline}
	for _, test := range []struct {
		name    string
		order   core.WorkOrder
		issuer  string
		ttl     time.Duration
		attempt string
		expires time.Time
		err     error
	}{
		{"queued default", core.WorkOrder{State: core.WorkOrderQueued}, "usr_a", 0, "", now.Add(DefaultWorkOrderTokenTTL), nil},
		{"stored stale reads as queued", core.WorkOrder{State: core.WorkOrderStale}, "usr_a", 0, "", now.Add(DefaultWorkOrderTokenTTL), nil},
		{"queued shortest", core.WorkOrder{State: core.WorkOrderQueued}, "usr_a", time.Second, "", now.Add(time.Second), nil},
		{"own claim cut at the deadline", claimed, "usr_a", time.Hour, "attempt-1", deadline, nil},
		{"another person's claim", claimed, "usr_b", 0, "", time.Time{}, ErrWorkOrderTokenIneligible},
		{"Companion claim", core.WorkOrder{State: core.WorkOrderClaimed, AttemptID: "attempt-1", ClaimantID: claimant, CompanionID: "cmp", LeaseExpiresAt: now.Add(time.Minute)}, "usr_a", 0, "", time.Time{}, ErrWorkOrderTokenIneligible},
		{"lost lease", core.WorkOrder{State: core.WorkOrderClaimed, AttemptID: "attempt-1", ClaimantID: claimant, LeaseExpiresAt: now.Add(-time.Second)}, "usr_a", 0, "", time.Time{}, ErrWorkOrderTokenIneligible},
		{"passed deadline", core.WorkOrder{State: core.WorkOrderQueued, ExecutionDeadline: now}, "usr_a", 0, "", time.Time{}, ErrWorkOrderTokenIneligible},
		{"submitted", core.WorkOrder{State: core.WorkOrderSubmitted}, "usr_a", 0, "", time.Time{}, ErrWorkOrderTokenIneligible},
		{"completed", core.WorkOrder{State: core.WorkOrderCompleted}, "usr_a", 0, "", time.Time{}, ErrWorkOrderTokenIneligible},
	} {
		attempt, expires, err := PlanWorkOrderTokenIssue(test.order, test.issuer, test.ttl, now)
		if !errors.Is(err, test.err) || attempt != test.attempt || !expires.Equal(test.expires) {
			t.Errorf("%s: attempt=%q expires=%s err=%v, want %q %s %v", test.name, attempt, expires, err, test.attempt, test.expires, test.err)
		}
	}
	for _, ttl := range []time.Duration{-time.Second, time.Millisecond, MaxWorkOrderTokenTTL + time.Second} {
		if _, _, err := PlanWorkOrderTokenIssue(core.WorkOrder{State: core.WorkOrderQueued}, "usr_a", ttl, now); err == nil {
			t.Errorf("lifetime %s was accepted", ttl)
		}
	}
}

// TestWorkOrderTokenMaterial proves that the secret has its reserved shape,
// that only its digest identifies it, and that the public ID shares nothing
// with it.
func TestWorkOrderTokenMaterial(t *testing.T) {
	id, secret, digest, err := NewWorkOrderTokenMaterial()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(secret, core.WorkOrderTokenPrefix) || !WellFormedWorkOrderToken(secret) || len(digest) != 32 || string(WorkOrderTokenDigest(secret)) != string(digest) {
		t.Fatalf("secret shape or digest is wrong: id=%s digest=%d bytes", id, len(digest))
	}
	if strings.Contains(secret, strings.TrimPrefix(id, workOrderTokenIDPrefix)) {
		t.Fatal("the public ID is part of the secret")
	}
	for _, malformed := range []string{"", core.WorkOrderTokenPrefix, secret + "A", secret[:len(secret)-1], "cv_pat_" + secret[4:], secret[:10] + "+" + secret[11:]} {
		if WellFormedWorkOrderToken(malformed) {
			t.Errorf("%q counts as well formed", malformed)
		}
	}
}
