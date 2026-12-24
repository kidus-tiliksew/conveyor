package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

func claimSessionScaleFixture(t *testing.T) storetest.Fixture {
	t.Helper()
	st := store.NewVolatileBackend()
	workspace := "claim-session-scale"
	ctx := store.WithActor(store.WithWorkspace(t.Context(), workspace), store.SystemActor())
	cfg := &config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}}}
	if _, err := st.BootstrapWorkspaceConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	return storetest.Fixture{Backend: st, Context: ctx, Workspace: workspace, Config: cfg}
}

// TestClaimSessionAndActivityReadsAtScale runs the claim session and
// whole-workspace activity reads over 200 snapshot-bearing orders on the
// volatile backend, seeded through the public store API
// (component-work-orders invariant 23).
func TestClaimSessionAndActivityReadsAtScale(t *testing.T) {
	storetest.RunClaimSessionAndActivityReadsAtScale(t, claimSessionScaleFixture(t), storetest.ClaimSessionScale{})
}

// TestRenewalReadsAtScale renews through workorder.Service.RenewClaimWithLease
// over 200 snapshot-bearing orders on the volatile backend
// (component-work-orders invariant 23).
func TestRenewalReadsAtScale(t *testing.T) {
	storetest.RunRenewalReads(t, claimSessionScaleFixture(t), storetest.ClaimSessionScale{}, renewThroughService)
}

// TestRenewalHolderFailure proves that a failed holder read is a refused
// renewal's answer, that a successful read decides the same loss, and that
// the caller's own session needs no holder read (component-work-orders rule 2;
// req-refusal-next-step AC-1.6).
func TestRenewalHolderFailure(t *testing.T) {
	now := time.Now().UTC()
	order := core.WorkOrder{ID: "order-1", TaskID: "task-1", State: core.WorkOrderClaimed, SessionID: "own", ClaimantID: "run:owner", LeaseExpiresAt: now.Add(time.Minute), ExecutionDeadline: now.Add(time.Hour)}
	failure := errors.New("holder read failed")
	for _, test := range []struct {
		name, session, claimant, worker string
		held                            bool
		failure                         error
		reads                           int
		want                            error
		code                            string
	}{
		{"failed read", "foreign", "run:owner", "", false, failure, 1, failure, ""},
		{"held elsewhere", "foreign", "run:owner", "", true, nil, 1, store.ErrWorkOrderClaimUnauthorized, ""},
		{"held nowhere", "foreign", "run:owner", "", false, nil, 1, store.ErrWorkOrderClaimLost, store.RefusalClaimReassigned},
		{"own session, other claimant", "own", "run:other", "", false, failure, 0, store.ErrWorkOrderClaimUnauthorized, ""},
		{"own session, other worker", "own", "run:owner", "worker", false, failure, 0, store.ErrWorkOrderClaimLost, ""},
	} {
		reads := 0
		loss := store.ClaimLoss{Op: store.OpRenew, OrderID: order.ID, Order: &order, SessionID: test.session, ClaimantID: test.claimant, WorkerID: test.worker, Now: now}
		err := store.RenewalClaimRefusal(loss, func() (bool, error) {
			reads++
			return test.held, test.failure
		})
		if !errors.Is(err, test.want) || (test.code == "" && err != test.want) || store.RefusalCode(err) != test.code {
			t.Fatalf("%s: refusal = %#v, want %v with code %q", test.name, err, test.want, test.code)
		}
		if reads != test.reads {
			t.Fatalf("%s: %d holder reads, want %d", test.name, reads, test.reads)
		}
	}
}

// renewThroughService is the renewal route MCP renew_work_order calls.
func renewThroughService(st store.Store) func(ctx context.Context, claim core.WorkOrderClaimIdentity, workOrderID string, lease time.Duration) (core.WorkOrder, error) {
	return (&workorder.Service{Store: st}).RenewClaimWithLease
}

// TestRenewalDeliveryReadsAtScale renews pinned verify and review orders
// through the renew_work_order service path, DeliverOrder included, over 200
// snapshot-bearing orders on the volatile backend (component-work-orders
// invariants 23 and 24).
// The volatile backend's own timeline count proves that no renewal copies a
// whole task timeline, including through calls it makes on itself.
func TestRenewalDeliveryReadsAtScale(t *testing.T) {
	x := claimSessionScaleFixture(t)
	storetest.RunRenewalDeliveryReads(t, x, storetest.ClaimSessionScale{TimelineReads: func() int64 { return store.MemoryTimelineReads(x.Backend) }}, renewAndDeliverThroughService)
}

// renewAndDeliverThroughService is MCP renew_work_order's service path:
// renewal, then the response DeliverOrder builds.
func renewAndDeliverThroughService(st store.Store) func(context.Context, core.WorkOrderClaimIdentity, string, time.Duration) (core.WorkOrder, json.RawMessage, string, error) {
	service := &workorder.Service{Store: st}
	return func(ctx context.Context, claim core.WorkOrderClaimIdentity, workOrderID string, lease time.Duration) (core.WorkOrder, json.RawMessage, string, error) {
		order, err := service.RenewClaimWithLease(ctx, claim, workOrderID, lease)
		if err != nil {
			return order, nil, "", err
		}
		delivery := service.DeliverOrder(ctx, order, workorder.RenewalDeliveryMode(order.State))
		if delivery.GovernanceReferences == nil {
			return delivery.WorkOrder, nil, delivery.GovernanceReferencesError, nil
		}
		references, err := json.Marshal(delivery.GovernanceReferences)
		return delivery.WorkOrder, references, delivery.GovernanceReferencesError, err
	}
}
