package storetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/dbmetrics"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// ClaimSessionSnapshotBytes is the design body every snapshot-bearing order
// of the claim session fixtures pins. A read that decodes even one snapshot
// reports at least this many bytes.
const ClaimSessionSnapshotBytes = 64 << 10

// ClaimSessionScaleOrders is the number of snapshot-bearing orders that
// RunClaimSessionAndActivityReadsAtScale adds beside its named, holder, and
// template orders: 200 orders of 64 KiB, about 13 MB that a workspace-wide
// or snapshot-bearing read would decode.
const ClaimSessionScaleOrders = 200

// ClaimSessionGovernance returns the governance snapshot the claim session
// fixtures pin: one design body of ClaimSessionSnapshotBytes.
func ClaimSessionGovernance() core.GovernanceSnapshot {
	return core.GovernanceSnapshot{
		Designs:                []core.GovernanceDesignContext{{ID: "component-claim-session-fixture", Title: "Claim session fixture", Category: "component", Version: 1, Content: strings.Repeat("g", ClaimSessionSnapshotBytes), Governs: []core.GovernedScope{}}},
		Decisions:              []core.Decision{},
		PendingDesignProposals: []core.PendingSystemDesignProposal{},
	}
}

// ClaimSessionRequirements returns the served-requirement snapshot the claim
// session fixtures pin.
func ClaimSessionRequirements() []core.ServedRequirementContext {
	return []core.ServedRequirementContext{{ID: "req-claim-session-fixture", Version: 1, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Check the session"}}}}
}

// LegacyClaimSessionAnswer is the answer the claim session check of
// Server.authorizeClaimantSession gave before it moved to
// store.ResolveClaimSession: it reads the named order through GetWorkOrder
// and, when the order is missing or its session differs, scans every order
// ListWorkOrders returns for another order holding the non-empty session. It
// returns nil when the named order holds the session. Tests compare the
// current answer with it over the same rows.
func LegacyClaimSessionAnswer(ctx context.Context, st store.Store, workOrderID, sessionID string) error {
	order, err := st.GetWorkOrder(ctx, workOrderID)
	if err != nil || order.SessionID == "" || order.SessionID != sessionID {
		orders, listErr := st.ListWorkOrders(ctx)
		if listErr != nil {
			return listErr
		}
		for _, candidate := range orders {
			if sessionID != "" && candidate.ID != workOrderID && candidate.SessionID == sessionID {
				return store.ErrWorkOrderClaimUnauthorized
			}
		}
		return store.ErrWorkOrderClaimLost
	}
	return nil
}

// WorkOrderReadRecorder wraps a store and records, for every work-order read
// it serves, the call, the rows returned, and the encoded bytes of the
// served-requirement and governance snapshots those rows carry. A durable
// backend fills a snapshot field only by decoding its selected column, so
// zero snapshot bytes means no read selected a snapshot body.
type WorkOrderReadRecorder struct {
	store.Store

	mu            sync.Mutex
	calls         map[string]int
	rows          int
	snapshotBytes int
}

// NewWorkOrderReadRecorder wraps st.
func NewWorkOrderReadRecorder(st store.Store) *WorkOrderReadRecorder {
	return &WorkOrderReadRecorder{Store: st, calls: map[string]int{}}
}

// Reset clears every count.
func (r *WorkOrderReadRecorder) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls, r.rows, r.snapshotBytes = map[string]int{}, 0, 0
}

// Calls returns the number of calls of one recorded method.
func (r *WorkOrderReadRecorder) Calls(method string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls[method]
}

// Rows returns the number of work orders the recorded reads returned.
func (r *WorkOrderReadRecorder) Rows() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rows
}

// SnapshotBytes returns the encoded snapshot bytes the recorded reads
// returned.
func (r *WorkOrderReadRecorder) SnapshotBytes() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.snapshotBytes
}

func (r *WorkOrderReadRecorder) record(method string, orders []core.WorkOrder) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls[method]++
	r.rows += len(orders)
	r.snapshotBytes += encodedSnapshotBytes(orders)
}

func encodedSnapshotBytes(orders []core.WorkOrder) int {
	total := 0
	for _, order := range orders {
		if order.ServedRequirementSnapshot != nil {
			encoded, _ := json.Marshal(order.ServedRequirementSnapshot)
			total += len(encoded)
		}
		if order.GovernanceSnapshot != nil {
			encoded, _ := json.Marshal(order.GovernanceSnapshot)
			total += len(encoded)
		}
	}
	return total
}

func (r *WorkOrderReadRecorder) GetWorkOrder(ctx context.Context, id string) (core.WorkOrder, error) {
	order, err := r.Store.GetWorkOrder(ctx, id)
	var rows []core.WorkOrder
	if err == nil {
		rows = []core.WorkOrder{order}
	}
	r.record("GetWorkOrder", rows)
	return order, err
}

func (r *WorkOrderReadRecorder) GetWorkOrderWithoutSnapshots(ctx context.Context, id string) (core.WorkOrder, error) {
	order, err := r.Store.GetWorkOrderWithoutSnapshots(ctx, id)
	var rows []core.WorkOrder
	if err == nil {
		rows = []core.WorkOrder{order}
	}
	r.record("GetWorkOrderWithoutSnapshots", rows)
	return order, err
}

// GetWorkOrderGovernancePin records the pin read; the reference projection
// carries no snapshot body, so it adds no snapshot bytes.
func (r *WorkOrderReadRecorder) GetWorkOrderGovernancePin(ctx context.Context, id string) (*core.GovernanceSnapshot, error) {
	pin, err := r.Store.GetWorkOrderGovernancePin(ctx, id)
	r.record("GetWorkOrderGovernancePin", nil)
	return pin, err
}

// The thin delivery reads are counted beside the full reads they replace, so a
// test can prove which of the two a path used.
func (r *WorkOrderReadRecorder) GetClaimDelivery(ctx context.Context, workOrderID, attemptID string) (core.ClaimDelivery, bool, error) {
	r.record("GetClaimDelivery", nil)
	return r.Store.GetClaimDelivery(ctx, workOrderID, attemptID)
}

func (r *WorkOrderReadRecorder) GetDeliveryTask(ctx context.Context, id string) (core.Task, error) {
	r.record("GetDeliveryTask", nil)
	return r.Store.GetDeliveryTask(ctx, id)
}

func (r *WorkOrderReadRecorder) GetLiveDeliveryMetadata(ctx context.Context, repository string, attached map[string]int) (store.DeliveryDesigns, error) {
	r.record("GetLiveDeliveryMetadata", nil)
	return r.Store.GetLiveDeliveryMetadata(ctx, repository, attached)
}

func (r *WorkOrderReadRecorder) GetDeliveryAuthority(ctx context.Context, workOrderID string) (store.DeliveryAuthority, error) {
	r.record("GetDeliveryAuthority", nil)
	return r.Store.GetDeliveryAuthority(ctx, workOrderID)
}

// The reads below return a task body, a plan, a design text, or a whole
// decision record.
func (r *WorkOrderReadRecorder) GetSpecVersion(ctx context.Context, taskID string, version int) (core.SpecVersion, bool, error) {
	r.record("GetSpecVersion", nil)
	return r.Store.GetSpecVersion(ctx, taskID, version)
}

func (r *WorkOrderReadRecorder) GetLatestSpecVersion(ctx context.Context, taskID string) (core.SpecVersion, bool, error) {
	r.record("GetLatestSpecVersion", nil)
	return r.Store.GetLatestSpecVersion(ctx, taskID)
}

func (r *WorkOrderReadRecorder) GetApprovedSpecVersion(ctx context.Context, taskID string) (core.SpecVersion, bool, error) {
	r.record("GetApprovedSpecVersion", nil)
	return r.Store.GetApprovedSpecVersion(ctx, taskID)
}

func (r *WorkOrderReadRecorder) GetSystemDesign(ctx context.Context, id string) (core.SystemDesign, error) {
	r.record("GetSystemDesign", nil)
	return r.Store.GetSystemDesign(ctx, id)
}

func (r *WorkOrderReadRecorder) GetSystemDesignVersion(ctx context.Context, id string, version int) (core.SystemDesignVersion, error) {
	r.record("GetSystemDesignVersion", nil)
	return r.Store.GetSystemDesignVersion(ctx, id, version)
}

func (r *WorkOrderReadRecorder) ListGovernanceDesigns(ctx context.Context, repository string) ([]core.GovernanceDesignContext, error) {
	r.record("ListGovernanceDesigns", nil)
	return r.Store.ListGovernanceDesigns(ctx, repository)
}

func (r *WorkOrderReadRecorder) ListDecisions(ctx context.Context) ([]core.Decision, error) {
	r.record("ListDecisions", nil)
	return r.Store.ListDecisions(ctx)
}

// GetTask, GetTaskRepository, and the event reads are counted so a test can
// prove which task and timeline reads a path makes.
func (r *WorkOrderReadRecorder) GetTask(ctx context.Context, id string) (core.Task, error) {
	task, err := r.Store.GetTask(ctx, id)
	r.record("GetTask", nil)
	return task, err
}

func (r *WorkOrderReadRecorder) GetTaskRepository(ctx context.Context, id string) (string, error) {
	repository, err := r.Store.GetTaskRepository(ctx, id)
	r.record("GetTaskRepository", nil)
	return repository, err
}

func (r *WorkOrderReadRecorder) ListEvents(ctx context.Context, taskID string) ([]core.Event, error) {
	events, err := r.Store.ListEvents(ctx, taskID)
	r.record("ListEvents", nil)
	return events, err
}

func (r *WorkOrderReadRecorder) ListCompactEvents(ctx context.Context, taskID string) ([]core.Event, error) {
	events, err := r.Store.ListCompactEvents(ctx, taskID)
	r.record("ListCompactEvents", nil)
	return events, err
}

func (r *WorkOrderReadRecorder) ListTaskContextEvents(ctx context.Context, taskID string) ([]core.Event, error) {
	events, err := r.Store.ListTaskContextEvents(ctx, taskID)
	r.record("ListTaskContextEvents", nil)
	return events, err
}

func (r *WorkOrderReadRecorder) ListTaskDesignContextEvents(ctx context.Context, taskID string) ([]core.Event, error) {
	events, err := r.Store.ListTaskDesignContextEvents(ctx, taskID)
	r.record("ListTaskDesignContextEvents", nil)
	return events, err
}

func (r *WorkOrderReadRecorder) OtherWorkOrderHoldsSession(ctx context.Context, workOrderID, sessionID string) (bool, error) {
	held, err := r.Store.OtherWorkOrderHoldsSession(ctx, workOrderID, sessionID)
	r.record("OtherWorkOrderHoldsSession", nil)
	return held, err
}

func (r *WorkOrderReadRecorder) ListWorkOrders(ctx context.Context) ([]core.WorkOrder, error) {
	orders, err := r.Store.ListWorkOrders(ctx)
	r.record("ListWorkOrders", orders)
	return orders, err
}

func (r *WorkOrderReadRecorder) ListLiveWorkOrders(ctx context.Context) ([]core.WorkOrder, error) {
	orders, err := r.Store.ListLiveWorkOrders(ctx)
	r.record("ListLiveWorkOrders", orders)
	return orders, err
}

func (r *WorkOrderReadRecorder) ListLiveWorkOrderPage(ctx context.Context, query store.LiveWorkOrderQuery) ([]core.WorkOrder, int, error) {
	orders, total, err := r.Store.ListLiveWorkOrderPage(ctx, query)
	r.record("ListLiveWorkOrderPage", orders)
	return orders, total, err
}

func (r *WorkOrderReadRecorder) ListWorkOrdersForTasks(ctx context.Context, taskIDs []string) ([]core.WorkOrder, error) {
	orders, err := r.Store.ListWorkOrdersForTasks(ctx, taskIDs)
	r.record("ListWorkOrdersForTasks", orders)
	return orders, err
}

func (r *WorkOrderReadRecorder) ListTaskWorkOrders(ctx context.Context, taskID string) ([]core.WorkOrder, error) {
	orders, err := r.Store.ListTaskWorkOrders(ctx, taskID)
	r.record("ListTaskWorkOrders", orders)
	return orders, err
}

func (r *WorkOrderReadRecorder) ListTaskWorkOrdersStored(ctx context.Context, taskID string) ([]core.WorkOrder, error) {
	orders, err := r.Store.ListTaskWorkOrdersStored(ctx, taskID)
	r.record("ListTaskWorkOrdersStored", orders)
	return orders, err
}

func (r *WorkOrderReadRecorder) ListTaskWorkOrdersSnapshot(ctx context.Context, taskID string) ([]core.WorkOrder, error) {
	orders, err := r.Store.ListTaskWorkOrdersSnapshot(ctx, taskID)
	r.record("ListTaskWorkOrdersSnapshot", orders)
	return orders, err
}

func (r *WorkOrderReadRecorder) ReadActivityInputs(ctx context.Context, taskIDs []string, now time.Time) (store.ActivityInputs, error) {
	inputs, err := r.Store.ReadActivityInputs(ctx, taskIDs, now)
	r.record("ReadActivityInputs", inputs.Orders)
	return inputs, err
}

// claimSessionOrder creates one verify order and claims it under session with
// both snapshots pinned, or leaves it queued when session is empty.
func claimSessionOrder(t *testing.T, x Fixture, session string, lease time.Duration) core.WorkOrder {
	t.Helper()
	order := newAggregateOrder(t, x, core.StageVerify)
	if session == "" {
		return order
	}
	governance := ClaimSessionGovernance()
	claimed, err := ClaimWorkOrder(x.Context, x.Backend, order.ID, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("claim-session"), SessionID: session, ClientToken: session, Lease: lease, ExecutionTimeout: time.Hour, Requirements: ClaimSessionRequirements(), Governance: &governance})
	requireOK(t, err)
	return claimed
}

func sameClaimSessionAnswer(got, want error) bool {
	if want == nil {
		return got == nil
	}
	return errors.Is(got, want)
}

// runClaimSessionReads proves the two snapshot-free reads of the claim
// session check and the answers ResolveClaimSession derives from them on
// every backend (component-work-orders invariant 23).
func runClaimSessionReads(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	suffix := core.NewTaskID()
	named := claimSessionOrder(t, x, "named-"+suffix, time.Hour)
	holder := claimSessionOrder(t, x, "holder-"+suffix, time.Hour)
	expired := claimSessionOrder(t, x, "expired-"+suffix, time.Millisecond)
	queued := claimSessionOrder(t, x, "", 0)

	// Another workspace's order holds its own session.
	foreignWorkspace := x.Workspace + "-claim-session-foreign"
	foreignCtx := store.WithWorkspace(ctx, foreignWorkspace)
	_, err := st.BootstrapWorkspaceConfig(foreignCtx, &config.Config{Workspace: foreignWorkspace, Repos: x.Config.Repos})
	requireOK(t, err)
	foreign := claimSessionOrder(t, Fixture{Backend: st, Context: foreignCtx, Workspace: foreignWorkspace, Config: x.Config}, "foreign-"+suffix, time.Hour)
	time.Sleep(20 * time.Millisecond) // the expired order's lease passes

	holds := func(ctx context.Context, workOrderID, sessionID string) bool {
		t.Helper()
		held, err := st.OtherWorkOrderHoldsSession(ctx, workOrderID, sessionID)
		requireOK(t, err)
		return held
	}
	for _, test := range []struct {
		name               string
		ctx                context.Context
		workOrder, session string
		want               bool
	}{
		{"no other holder", ctx, named.ID, "nobody-" + suffix, false},
		{"another order holds the session", ctx, named.ID, holder.SessionID, true},
		{"a missing order and another holder", ctx, "missing-" + suffix, holder.SessionID, true},
		{"only the named order holds the session", ctx, named.ID, named.SessionID, false},
		{"empty session", ctx, named.ID, "", false},
		{"empty session on a queued order", ctx, queued.ID, "", false},
		{"only another workspace's order holds the session", ctx, named.ID, foreign.SessionID, false},
		{"this workspace's holder is foreign to the other workspace", foreignCtx, foreign.ID, holder.SessionID, false},
		{"the other workspace's own holder", foreignCtx, "missing-" + suffix, foreign.SessionID, true},
		{"the holder's lease expired", ctx, named.ID, expired.SessionID, false},
	} {
		if got := holds(test.ctx, test.workOrder, test.session); got != test.want {
			t.Fatalf("OtherWorkOrderHoldsSession %s (%s, %q) = %v, want %v", test.name, test.workOrder, test.session, got, test.want)
		}
	}

	// GetWorkOrderWithoutSnapshots is GetWorkOrder with both snapshots and
	// the assignee cleared, with the same not-found answer.
	for _, id := range []string{named.ID, holder.ID, expired.ID, queued.ID} {
		full, err := st.GetWorkOrder(ctx, id)
		requireOK(t, err)
		got, err := st.GetWorkOrderWithoutSnapshots(ctx, id)
		requireOK(t, err)
		if id != queued.ID && (full.GovernanceSnapshot == nil || len(full.GovernanceSnapshot.Designs[0].Content) != ClaimSessionSnapshotBytes) {
			t.Fatalf("GetWorkOrder(%s) lost the pinned governance snapshot", id)
		}
		if n := encodedSnapshotBytes([]core.WorkOrder{got}); n != 0 {
			t.Fatalf("GetWorkOrderWithoutSnapshots(%s) decoded %d snapshot bytes, want 0", id, n)
		}
		full.Assignee = nil
		requireSameOrders(t, "GetWorkOrderWithoutSnapshots("+id+")", []core.WorkOrder{got}, withoutSnapshots([]core.WorkOrder{full}))
	}
	if expiredRead, err := st.GetWorkOrderWithoutSnapshots(ctx, expired.ID); err != nil || expiredRead.SessionID != "" || expiredRead.State != core.WorkOrderQueued {
		t.Fatalf("expired claim read = state %s session %q err %v, want the projected queued order without a session", expiredRead.State, expiredRead.SessionID, err)
	}
	for _, missing := range []struct {
		ctx context.Context
		id  string
	}{{ctx, "missing-" + suffix}, {ctx, foreign.ID}, {foreignCtx, named.ID}} {
		_, fullErr := st.GetWorkOrder(missing.ctx, missing.id)
		_, err := st.GetWorkOrderWithoutSnapshots(missing.ctx, missing.id)
		if !errors.Is(err, store.ErrNotFound) || !errors.Is(fullErr, store.ErrNotFound) {
			t.Fatalf("GetWorkOrderWithoutSnapshots(%s) err=%v, GetWorkOrder err=%v, want both not found", missing.id, err, fullErr)
		}
	}

	// ResolveClaimSession answers as the former ListWorkOrders scan did. The
	// other workspace's holder is compared with the durable scan's answer,
	// which never read another workspace's rows.
	for _, test := range []struct {
		name               string
		workOrder, session string
		want               error
		legacy             bool
	}{
		{"own session", named.ID, named.SessionID, nil, true},
		{"mismatched session", named.ID, "nobody-" + suffix, store.ErrWorkOrderClaimLost, true},
		{"foreign session", named.ID, holder.SessionID, store.ErrWorkOrderClaimUnauthorized, true},
		{"missing order", "missing-" + suffix, "nobody-" + suffix, store.ErrWorkOrderClaimLost, true},
		{"missing order with a held session", "missing-" + suffix, holder.SessionID, store.ErrWorkOrderClaimUnauthorized, true},
		{"empty session", named.ID, "", store.ErrWorkOrderClaimLost, true},
		{"expired own claim", expired.ID, expired.SessionID, store.ErrWorkOrderClaimLost, true},
		{"another workspace's session", named.ID, foreign.SessionID, store.ErrWorkOrderClaimLost, false},
	} {
		if test.legacy {
			if legacy := LegacyClaimSessionAnswer(ctx, st, test.workOrder, test.session); !sameClaimSessionAnswer(legacy, test.want) {
				t.Fatalf("legacy answer for %s = %v, want %v", test.name, legacy, test.want)
			}
		}
		order, err := store.ResolveClaimSession(ctx, st, test.workOrder, test.session)
		if !sameClaimSessionAnswer(err, test.want) {
			t.Fatalf("ResolveClaimSession %s = %v, want %v", test.name, err, test.want)
		}
		if test.want == nil && (order.ID != test.workOrder || order.SessionID != test.session || order.ClaimantID != named.ClaimantID || encodedSnapshotBytes([]core.WorkOrder{order}) != 0) {
			t.Fatalf("ResolveClaimSession %s returned %+v", test.name, order)
		}
	}
}

// ClaimSessionScale configures RunClaimSessionAndActivityReadsAtScale for one
// backend.
type ClaimSessionScale struct {
	// Seed adds count snapshot-bearing orders to the bound workspace by
	// copying the queued template order and then writing governance and
	// served, the encoded snapshots, into every order of the workspace. A
	// durable backend seeds with set-based SQL; nil seeds through the public
	// store API, for the volatile backend.
	Seed func(t *testing.T, ctx context.Context, template core.WorkOrder, count int, governance, served []byte)
	// DrainReadBytes drains the backend's read ledger and returns the bytes
	// received per read label. Durable backends provide it; nil skips the
	// byte bounds.
	DrainReadBytes func() map[string]uint64
	// TimelineReads returns how many whole task timelines the backend has
	// copied, counted inside the backend, where a wrapper cannot see calls
	// the backend makes on itself. The volatile backend provides it; nil
	// skips the check.
	TimelineReads func() int64
}

// RenewFunc is workorder.Service.RenewClaimWithLease over the given store.
// storetest cannot import workorder, because workorder tests import
// storetest, so each test binary supplies it.
type RenewFunc func(st store.Store) func(ctx context.Context, claim core.WorkOrderClaimIdentity, workOrderID string, lease time.Duration) (core.WorkOrder, error)

// seedClaimSessionScale adds ClaimSessionScaleOrders snapshot-bearing orders
// to the bound workspace beside the queued template order.
func seedClaimSessionScale(t *testing.T, x Fixture, scale ClaimSessionScale, template core.WorkOrder, suffix string) {
	t.Helper()
	if scale.Seed != nil {
		governanceJSON, err := json.Marshal(ClaimSessionGovernance())
		requireOK(t, err)
		servedJSON, err := json.Marshal(ClaimSessionRequirements())
		requireOK(t, err)
		scale.Seed(t, x.Context, template, ClaimSessionScaleOrders, governanceJSON, servedJSON)
	} else {
		for i := range ClaimSessionScaleOrders {
			claimSessionOrder(t, x, fmt.Sprintf("seed-%s-%d", suffix, i), time.Hour)
		}
	}
	full, err := x.Backend.ListWorkOrders(x.Context)
	requireOK(t, err)
	if len(full) < ClaimSessionScaleOrders+2 || encodedSnapshotBytes(full) < ClaimSessionScaleOrders*ClaimSessionSnapshotBytes {
		t.Fatalf("fixture holds %d orders and %d snapshot bytes, want at least %d orders and %d bytes", len(full), encodedSnapshotBytes(full), ClaimSessionScaleOrders+2, ClaimSessionScaleOrders*ClaimSessionSnapshotBytes)
	}
}

// RunClaimSessionAndActivityReadsAtScale seeds ClaimSessionScaleOrders orders
// that each pin a ClaimSessionSnapshotBytes governance snapshot, wraps the
// store in a WorkOrderReadRecorder, and requires the claim session check and
// the whole-workspace activity reads to make no ListWorkOrders call, decode
// zero snapshot bytes, and answer as before over the same rows. With
// DrainReadBytes it also bounds the bytes each read receives from the
// database, measured under a test read label (component-work-orders invariant
// 23; component-web-task-surfaces invariant 19).
func RunClaimSessionAndActivityReadsAtScale(t *testing.T, x Fixture, scale ClaimSessionScale) {
	ctx := x.Context
	suffix := core.NewTaskID()
	named := claimSessionOrder(t, x, "named-"+suffix, time.Hour)
	holder := claimSessionOrder(t, x, "holder-"+suffix, time.Hour)
	template := claimSessionOrder(t, x, "", 0)
	seedClaimSessionScale(t, x, scale, template, suffix)
	drain := func() map[string]uint64 {
		if scale.DrainReadBytes == nil {
			return nil
		}
		return scale.DrainReadBytes()
	}
	if scale.DrainReadBytes != nil {
		// The counter sees the snapshot bodies whenever a read selects them.
		drain()
		if _, err := x.Backend.ListWorkOrders(dbmetrics.WithReadLabel(ctx, "claim-session-scale-full")); err != nil {
			t.Fatal(err)
		}
		if got := drain()["claim-session-scale-full"]; got < ClaimSessionScaleOrders*ClaimSessionSnapshotBytes {
			t.Fatalf("the full read received %d bytes, want at least the %d seeded snapshot bytes", got, ClaimSessionScaleOrders*ClaimSessionSnapshotBytes)
		}
	}

	recorder := NewWorkOrderReadRecorder(x.Backend)
	for _, test := range []struct {
		name, workOrder, session string
		want                     error
	}{
		{"own", named.ID, named.SessionID, nil},
		{"mismatched", named.ID, "nobody-" + suffix, store.ErrWorkOrderClaimLost},
		{"missing", "missing-" + suffix, "nobody-" + suffix, store.ErrWorkOrderClaimLost},
		{"foreign", named.ID, holder.SessionID, store.ErrWorkOrderClaimUnauthorized},
		{"missing-foreign", "missing-" + suffix, holder.SessionID, store.ErrWorkOrderClaimUnauthorized},
		{"empty", named.ID, "", store.ErrWorkOrderClaimLost},
	} {
		legacy := LegacyClaimSessionAnswer(ctx, x.Backend, test.workOrder, test.session)
		if !sameClaimSessionAnswer(legacy, test.want) {
			t.Fatalf("%s: legacy answer %v, want %v", test.name, legacy, test.want)
		}
		recorder.Reset()
		drain()
		label := "claim-session-scale-" + test.name
		_, err := store.ResolveClaimSession(dbmetrics.WithReadLabel(ctx, label), recorder, test.workOrder, test.session)
		if !sameClaimSessionAnswer(err, legacy) {
			t.Fatalf("%s: ResolveClaimSession = %v, want the legacy answer %v", test.name, err, legacy)
		}
		if recorder.Calls("ListWorkOrders") != 0 || recorder.SnapshotBytes() != 0 || recorder.Rows() > 1 {
			t.Fatalf("%s: ListWorkOrders calls %d, snapshot bytes %d, rows %d; want 0, 0, at most the named order", test.name, recorder.Calls("ListWorkOrders"), recorder.SnapshotBytes(), recorder.Rows())
		}
		if test.session == "" && (recorder.Calls("GetWorkOrderWithoutSnapshots") != 0 || recorder.Calls("OtherWorkOrderHoldsSession") != 0) {
			t.Fatalf("empty session read the store")
		}
		if bytes := drain(); bytes != nil {
			got := bytes[label]
			if got >= ClaimSessionSnapshotBytes || (test.session != "" && got == 0) {
				t.Fatalf("%s: the session check received %d bytes, want more than 0 and fewer than one %d-byte snapshot", test.name, got, ClaimSessionSnapshotBytes)
			}
			t.Logf("%s: session check received %d bytes", test.name, got)
		}
	}

	// The whole-workspace activity reads decode no snapshot byte and return
	// the full read's orders without snapshots and the task-scoped read's
	// markers.
	bound := uint64(ClaimSessionScaleOrders * ClaimSessionSnapshotBytes / 8)
	full, err := x.Backend.ListWorkOrders(ctx)
	requireOK(t, err)
	now := time.Now().UTC()
	recorder.Reset()
	drain()
	inputs, err := recorder.ReadActivityInputs(dbmetrics.WithReadLabel(ctx, "claim-session-scale-inputs"), nil, now)
	requireOK(t, err)
	if bytes := drain(); bytes != nil {
		if got := bytes["claim-session-scale-inputs"]; got == 0 || got >= bound {
			t.Fatalf("ReadActivityInputs(nil) received %d bytes, want more than 0 and fewer than %d", got, bound)
		} else {
			t.Logf("ReadActivityInputs(nil) received %d bytes", got)
		}
	}
	if recorder.SnapshotBytes() != 0 || len(inputs.Orders) != len(full) {
		t.Fatalf("ReadActivityInputs(nil) returned %d orders with %d snapshot bytes, want %d orders and 0 bytes", len(inputs.Orders), recorder.SnapshotBytes(), len(full))
	}
	requireSameOrders(t, "ReadActivityInputs(nil).Orders", inputs.Orders, withoutSnapshots(full))
	taskIDs := make([]string, 0, len(inputs.Markers))
	for _, marker := range inputs.Markers {
		taskIDs = append(taskIDs, marker.TaskID)
	}
	scoped, err := x.Backend.ReadActivityInputs(ctx, taskIDs, now)
	requireOK(t, err)
	requireSameMarkers(t, "ReadActivityInputs(nil).Markers", inputs.Markers, scoped.Markers)
	if !inputs.ValidUntil.Equal(scoped.ValidUntil) {
		t.Fatalf("whole-workspace horizon %s, task-scoped horizon %s", inputs.ValidUntil, scoped.ValidUntil)
	}
	drain()
	markers, err := recorder.ListActivityMarkers(dbmetrics.WithReadLabel(ctx, "claim-session-scale-markers"))
	requireOK(t, err)
	if bytes := drain(); bytes != nil {
		if got := bytes["claim-session-scale-markers"]; got == 0 || got >= bound {
			t.Fatalf("ListActivityMarkers received %d bytes, want more than 0 and fewer than %d", got, bound)
		} else {
			t.Logf("ListActivityMarkers received %d bytes", got)
		}
	}
	if recorder.Calls("ListWorkOrders") != 0 {
		t.Fatalf("activity reads called ListWorkOrders %d times", recorder.Calls("ListWorkOrders"))
	}
	requireSameMarkers(t, "ListActivityMarkers", markers, inputs.Markers)
}

func requireSameMarkers(t *testing.T, label string, got, want []store.ActivityMarker) {
	t.Helper()
	gotJSON, err := json.Marshal(got)
	requireOK(t, err)
	wantJSON, err := json.Marshal(want)
	requireOK(t, err)
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("%s differs:\ngot  %s\nwant %s", label, gotJSON, wantJSON)
	}
}

// RenewWorkerClaimCommand records the order a renewal command returns, so a
// refusal that returned a snapshot-bearing order would count.
func (r *WorkOrderReadRecorder) RenewWorkerClaimCommand(ctx context.Context, lease taskops.TaskLease, workOrderID string, claim core.WorkOrderClaimIdentity, duration time.Duration) (core.WorkOrder, error) {
	order, err := r.Store.RenewWorkerClaimCommand(ctx, lease, workOrderID, claim, duration)
	var rows []core.WorkOrder
	if order.ID != "" {
		rows = []core.WorkOrder{order}
	}
	r.record("RenewWorkerClaimCommand", rows)
	return order, err
}

// renewalAnswer is one refused renewal of RunRenewalReads. With an empty
// code the answer must be want itself: no refusal, code, or detail.
type renewalAnswer struct {
	name      string
	workOrder string
	claim     core.WorkOrderClaimIdentity
	want      error
	code      string
	// reads counts the service's target reads, holder reads, and renewal
	// commands. Nil means one target read and one command.
	reads *[3]int
}

// RunRenewalReads renews through renew, workorder.Service.RenewClaimWithLease,
// over a WorkOrderReadRecorder in a workspace that holds
// ClaimSessionScaleOrders snapshot-bearing orders. A session that another
// order holds, and another claimant on the order's own session, must get the
// bare ErrWorkOrderClaimUnauthorized, for a missing order too, and a missing
// order with an unheld session the bare ErrWorkOrderClaimLost
// (component-work-orders rule 2; req-refusal-next-step AC-1.6). Every other
// refusal keeps its cause and code, and a cancelled, preempted, or
// checkpoint-released order answers so even while another order holds the
// session. Every refusal must decode zero snapshot bytes, make no
// ListWorkOrders call, and change no stable order or event. With
// DrainReadBytes each refusal must also receive fewer bytes than one snapshot
// from the database, which bounds the command's own reads. A renewal of the
// own live claim must extend the lease without passing the fixed execution
// deadline, keep the attempt, persist the lease, and keep both snapshots in
// the stored row while answering with the snapshot-free order; a renewal of
// the same claim's submitted or completed order returns that order with its
// snapshots (req-delegated-execution AC-1.1).
func RunRenewalReads(t *testing.T, x Fixture, scale ClaimSessionScale, renew RenewFunc) {
	st, ctx := x.Backend, x.Context
	suffix := core.NewTaskID()
	claimant := core.TaskRunClaimantID("claim-session")
	live := claimSessionOrder(t, x, "live-"+suffix, time.Hour)
	holder := claimSessionOrder(t, x, "holder-"+suffix, time.Hour)
	recorder := NewWorkOrderReadRecorder(st)
	known, err := recorder.ListWorkOrders(ctx)
	requireOK(t, err)
	if recorder.Calls("ListWorkOrders") != 1 || recorder.Rows() != len(known) || len(known) < 2 || recorder.SnapshotBytes() < 2*ClaimSessionSnapshotBytes {
		t.Fatalf("the recorder counted %d list calls, %d rows, and %d snapshot bytes for %d known orders", recorder.Calls("ListWorkOrders"), recorder.Rows(), recorder.SnapshotBytes(), len(known))
	}
	expired := claimSessionOrder(t, x, "expired-"+suffix, time.Millisecond)
	released := claimSessionOrder(t, x, "released-"+suffix, time.Hour)
	_, err = ReleaseWorkerClaim(ctx, st, released.ID, "", core.WorkOrderRelease{SessionID: released.SessionID, Reason: "fixture released", Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased})
	requireOK(t, err)
	checkpoint := claimSessionOrder(t, x, "checkpoint-"+suffix, time.Hour)
	_, err = ReleaseWorkerClaim(ctx, st, checkpoint.ID, "", core.WorkOrderRelease{SessionID: checkpoint.SessionID, Reason: core.WorkOrderReleaseReasonOperatorCheckpointReached, Cause: core.WorkOrderReleaseCauseOperatorAction, Outcome: core.WorkOrderOutcomeReleased})
	requireOK(t, err)
	// newPlanRevisionFixture files its task in a repository that this
	// workspace does not hold, so the approved plan is built here.
	planned := lifecycleRulesTask(t, x, func(task *core.Task) { task.PlanState = core.PlanAwaitingApproval })
	plan, err := st.CreateSpecVersion(ctx, core.SpecVersion{TaskID: planned.ID, Content: "approved plan", Acceptance: core.JSONPayload([]any{}), Decomposition: core.JSONPayload([]any{}), CreatedAt: planned.CreatedAt})
	requireOK(t, err)
	requireOK(t, st.ApproveSpecVersion(ctx, planned.ID, plan.Version))
	revision, err := ClaimWorkOrder(ctx, st, seedQueuedTaskOrder(t, x, planned, planned.CreatedAt, planned.CreatedAt).ID, core.WorkOrderClaim{ClaimantID: claimant, SessionID: "plan-revision-" + suffix, ClientToken: "plan-revision-" + suffix, Lease: time.Hour, ExecutionTimeout: 2 * time.Hour})
	requireOK(t, err)
	_, err = requestPlanRevision(ctx, st, revision.TaskID, revision.ID, "", revision.SessionID, "the approved plan contradicts the code")
	requireOK(t, err)
	preempted := claimSessionOrder(t, x, "preempted-"+suffix, time.Hour)
	_, err = taskops.ExecuteWorkOrder(ctx, st, preempted.TaskID, core.WorkOrderCmdPreempt, func(lease taskops.TaskLease) (store.WorkOrderPreemptResult, error) {
		return st.PreemptWorkOrderCommand(ctx, lease, store.WorkOrderPreemptRequest{WorkOrderID: preempted.ID, RequestID: "preempt-" + suffix, Reason: "fixture preempt"})
	})
	requireOK(t, err)
	cancelled := claimSessionOrder(t, x, "cancelled-"+suffix, time.Hour)
	_, err = taskops.New(st).Cancel(ctx, core.Intervention{TaskID: cancelled.TaskID, Action: core.InterventionCancel, ReasonCode: "obsolete"})
	requireOK(t, err)
	submitted := claimSessionOrder(t, x, "submitted-"+suffix, time.Hour)
	submitted.State = core.WorkOrderSubmitted
	requireOK(t, UpdateWorkOrder(ctx, st, submitted))
	completed := claimSessionOrder(t, x, "completed-"+suffix, time.Hour)
	completed.State = core.WorkOrderCompleted
	requireOK(t, UpdateWorkOrder(ctx, st, completed, core.WorkOrderCmdSubmitVerification))
	// Another workspace's order holds its own session.
	outsideWorkspace := x.Workspace + "-renewal-outside"
	outsideCtx := store.WithWorkspace(ctx, outsideWorkspace)
	_, err = st.BootstrapWorkspaceConfig(outsideCtx, &config.Config{Workspace: outsideWorkspace, Repos: x.Config.Repos})
	requireOK(t, err)
	outside := claimSessionOrder(t, Fixture{Backend: st, Context: outsideCtx, Workspace: outsideWorkspace, Config: x.Config}, "outside-"+suffix, time.Hour)
	seedClaimSessionScale(t, x, scale, claimSessionOrder(t, x, "", 0), suffix)
	time.Sleep(20 * time.Millisecond) // the expired order's lease passes

	drain := func() map[string]uint64 {
		if scale.DrainReadBytes == nil {
			return nil
		}
		return scale.DrainReadBytes()
	}
	renewThrough := renew(recorder)
	identity := func(session string) core.WorkOrderClaimIdentity {
		return core.WorkOrderClaimIdentity{ClaimantID: claimant, SessionID: session}
	}
	type orderRecord struct {
		Order  core.WorkOrder
		Events []core.Event
	}
	record := func(t *testing.T, order core.WorkOrder) orderRecord {
		t.Helper()
		stored, err := st.GetWorkOrder(ctx, order.ID)
		requireOK(t, err)
		events, err := st.ListEvents(ctx, order.TaskID)
		requireOK(t, err)
		return orderRecord{stored, events}
	}
	// unchanged holds the orders and events that no refused renewal may
	// change. The expired order is not among them, because its clock can
	// persist.
	unchanged := map[string]orderRecord{}
	for _, order := range []core.WorkOrder{live, holder, released, checkpoint, revision, preempted, cancelled} {
		unchanged[order.ID] = record(t, order)
	}
	answers := map[string]error{}
	refuse := func(test renewalAnswer) {
		t.Run(test.name, func(t *testing.T) {
			recorder.Reset()
			drain()
			label := "renewal-refusal-" + test.name
			order, err := renewThrough(dbmetrics.WithReadLabel(ctx, label), test.claim, test.workOrder, time.Hour)
			received := drain()
			answers[test.name] = err
			if !errors.Is(err, test.want) {
				t.Fatalf("%s renewal = %v, want %v", test.name, err, test.want)
			}
			var typed *core.Refusal
			if test.code == "" && (err != test.want || err.Error() != test.want.Error() || errors.As(err, &typed)) {
				t.Fatalf("%s renewal = %#v, want the bare %q", test.name, err, test.want)
			}
			if code := store.RefusalCode(err); code != test.code {
				t.Fatalf("%s renewal code = %q, want %q", test.name, code, test.code)
			}
			for _, hidden := range []string{holder.ID, holder.TaskID, holder.SessionID, outside.ID, outside.TaskID, outside.SessionID, live.SessionID, claimant} {
				if strings.Contains(err.Error(), hidden) {
					t.Fatalf("%s renewal text %q names %s", test.name, err, hidden)
				}
			}
			if !reflect.DeepEqual(order, core.WorkOrder{}) {
				t.Fatalf("%s renewal returned %+v with its refusal", test.name, order)
			}
			want := [3]int{1, 0, 1}
			if test.reads != nil {
				want = *test.reads
			}
			if got := [3]int{recorder.Calls("GetWorkOrderWithoutSnapshots"), recorder.Calls("OtherWorkOrderHoldsSession"), recorder.Calls("RenewWorkerClaimCommand")}; got != want || recorder.Calls("GetWorkOrder") != 0 {
				t.Fatalf("%s renewal made %v target reads, holder reads, and commands and %d full reads, want %v and 0", test.name, got, recorder.Calls("GetWorkOrder"), want)
			}
			if recorder.Calls("ListWorkOrders") != 0 || recorder.SnapshotBytes() != 0 {
				t.Fatalf("%s renewal made %d ListWorkOrders calls and decoded %d snapshot bytes, want 0 and 0", test.name, recorder.Calls("ListWorkOrders"), recorder.SnapshotBytes())
			}
			if received != nil {
				if got := received[label]; got >= ClaimSessionSnapshotBytes {
					t.Fatalf("%s renewal received %d bytes from the database, want fewer than one %d-byte snapshot", test.name, got, ClaimSessionSnapshotBytes)
				}
				t.Logf("%s renewal refusal received %d bytes", test.name, received[label])
			}
			for _, id := range []string{live.ID, holder.ID, test.workOrder} {
				if before, ok := unchanged[id]; ok {
					if after := record(t, before.Order); !reflect.DeepEqual(after, before) {
						t.Fatalf("%s renewal changed order %s or its events: lease %s and %d events, want lease %s and %d events", test.name, id, after.Order.LeaseExpiresAt, len(after.Events), before.Order.LeaseExpiresAt, len(before.Events))
					}
				}
			}
		})
	}
	lost, unauthorized := store.ErrWorkOrderClaimLost, store.ErrWorkOrderClaimUnauthorized
	missing, otherClaimant := "missing-"+suffix, core.TaskRunClaimantID("other")
	noReads, missReads := &[3]int{}, &[3]int{1, 1, 0}
	for _, test := range []renewalAnswer{
		{name: "mismatched", workOrder: live.ID, claim: identity("nobody-" + suffix), want: lost, code: store.RefusalClaimReassigned},
		{name: "foreign", workOrder: live.ID, claim: identity(holder.SessionID), want: unauthorized},
		{name: "other-claimant", workOrder: live.ID, claim: core.WorkOrderClaimIdentity{ClaimantID: otherClaimant, SessionID: live.SessionID}, want: unauthorized},
		{name: "other-unheld", workOrder: live.ID, claim: core.WorkOrderClaimIdentity{ClaimantID: otherClaimant, SessionID: "nobody-" + suffix}, want: lost},
		{name: "worker", workOrder: live.ID, claim: core.WorkOrderClaimIdentity{WorkerID: "worker-" + suffix, ClaimantID: claimant, SessionID: live.SessionID}, want: lost},
		{name: "stale-holder", workOrder: live.ID, claim: identity(expired.SessionID), want: lost, code: store.RefusalClaimReassigned},
		{name: "outside", workOrder: live.ID, claim: identity(outside.SessionID), want: lost, code: store.RefusalClaimReassigned},
		{name: "missing", workOrder: missing, claim: identity(live.SessionID), want: unauthorized, reads: missReads},
		{name: "missing-free", workOrder: missing, claim: identity("nobody-" + suffix), want: lost, reads: missReads},
		{name: "blank-id", workOrder: "  ", claim: identity(holder.SessionID), want: store.ErrNotFound, code: store.RefusalOrderIDRequired, reads: &[3]int{1, 0, 0}},
		{name: "empty", workOrder: live.ID, claim: identity(""), want: lost, code: store.RefusalSessionRequired, reads: noReads},
		{name: "blank", workOrder: live.ID, claim: identity("  "), want: lost, code: store.RefusalSessionRequired, reads: noReads},
		{name: "expired", workOrder: expired.ID, claim: identity(expired.SessionID), want: lost, code: store.RefusalLeaseExpired},
		{name: "released", workOrder: released.ID, claim: identity(released.SessionID), want: lost, code: store.RefusalClaimNotHeld},
		{name: "checkpoint", workOrder: checkpoint.ID, claim: identity(checkpoint.SessionID), want: store.ErrWorkOrderReleasedAtCheckpoint, code: store.RefusalReleasedAtCheckpoint},
		{name: "plan-revision", workOrder: revision.ID, claim: identity(revision.SessionID), want: store.ErrWorkOrderReleasedAtCheckpoint, code: store.RefusalReleasedAtCheckpoint},
		{name: "preempted", workOrder: preempted.ID, claim: identity(preempted.SessionID), want: store.ErrWorkOrderPreempted, code: store.RefusalClaimPreempted},
		{name: "cancelled", workOrder: cancelled.ID, claim: identity(cancelled.SessionID), want: store.ErrWorkOrderCancelled, code: store.RefusalOrderCancelled},
	} {
		refuse(test)
	}
	// A holder in another workspace reads exactly as a session nobody holds.
	if !reflect.DeepEqual(answers["outside"], answers["mismatched"]) {
		t.Fatalf("outside renewal = %#v, want the mismatched answer %#v", answers["outside"], answers["mismatched"])
	}
	for _, name := range []string{"empty", "blank"} {
		var refusal *core.Refusal
		if !errors.As(answers[name], &refusal) || refusal.Message != "The call has no session_id." || refusal.Unchanged != "This call did not extend a lease." ||
			refusal.NextStep == nil || refusal.NextStep.Actor != core.RefusalThisAgent || refusal.NextStep.Text != "Send the session_id that claimed work order "+live.ID+"." ||
			refusal.NextStep.Tool != `renew_work_order({"work_order_id":"`+live.ID+`"})` {
			t.Fatalf("%s renewal refusal = %+v", name, refusal)
		}
	}
	// Each stopped session now also holds another order: a renewal of the
	// live order shows that it does, and the stopped order keeps its stop.
	for _, stop := range []struct {
		name  string
		order core.WorkOrder
		want  error
		code  string
	}{
		{"checkpoint-held", checkpoint, store.ErrWorkOrderReleasedAtCheckpoint, store.RefusalReleasedAtCheckpoint},
		{"preempted-held", preempted, store.ErrWorkOrderPreempted, store.RefusalClaimPreempted},
		{"cancelled-held", cancelled, store.ErrWorkOrderCancelled, store.RefusalOrderCancelled},
	} {
		claimSessionOrder(t, x, stop.order.SessionID, time.Hour)
		refuse(renewalAnswer{name: stop.name + "-elsewhere", workOrder: live.ID, claim: identity(stop.order.SessionID), want: unauthorized})
		refuse(renewalAnswer{name: stop.name, workOrder: stop.order.ID, claim: identity(stop.order.SessionID), want: stop.want, code: stop.code})
	}

	// The same claim's submitted or completed order is acknowledged with the
	// stored order.
	for _, concluded := range []core.WorkOrder{submitted, completed} {
		t.Run(string(concluded.State), func(t *testing.T) {
			acknowledged, err := renewThrough(ctx, identity(concluded.SessionID), concluded.ID, time.Hour)
			if err != nil {
				t.Fatalf("%s-order renewal: %v", concluded.State, err)
			}
			// The reply names the pin by its digest and carries no snapshot. The
			// stored order keeps both.
			stored, err := st.GetWorkOrder(ctx, concluded.ID)
			requireOK(t, err)
			if stored.GovernanceSnapshot == nil || len(stored.GovernanceSnapshot.Designs[0].Content) != ClaimSessionSnapshotBytes || stored.ServedRequirementSnapshot == nil {
				t.Fatalf("stored %s order lost its snapshots", concluded.State)
			}
			if acknowledged.ID != concluded.ID || acknowledged.State != concluded.State || acknowledged.AttemptID != concluded.AttemptID || acknowledged.SessionID != concluded.SessionID ||
				encodedSnapshotBytes([]core.WorkOrder{acknowledged}) != 0 || acknowledged.GovernanceSnapshotDigest == "" || acknowledged.GovernanceSnapshotDigest != stored.GovernanceSnapshotDigest {
				t.Fatalf("%s-order renewal returned %s in state %s with %d snapshot bytes and digest %q, want the order without snapshots", concluded.State, acknowledged.ID, acknowledged.State, encodedSnapshotBytes([]core.WorkOrder{acknowledged}), acknowledged.GovernanceSnapshotDigest)
			}
		})
	}

	// The own live claim renews: the lease grows up to the fixed execution
	// deadline, the attempt stays, the lease persists, and both snapshots stay.
	before, err := st.GetWorkOrder(ctx, live.ID)
	requireOK(t, err)
	renewed, err := renewThrough(ctx, identity(live.SessionID), live.ID, 10*time.Hour)
	requireOK(t, err)
	if !renewed.ExecutionDeadline.Equal(before.ExecutionDeadline) || renewed.ExecutionDeadline.IsZero() || !renewed.LeaseExpiresAt.Equal(before.ExecutionDeadline) || renewed.AttemptID != before.AttemptID || renewed.State != core.WorkOrderClaimed {
		t.Fatalf("renewal = lease %s deadline %s attempt %s state %s; want the lease capped at the fixed deadline %s and attempt %s", renewed.LeaseExpiresAt, renewed.ExecutionDeadline, renewed.AttemptID, renewed.State, before.ExecutionDeadline, before.AttemptID)
	}
	beforeShort, err := st.GetWorkOrder(ctx, live.ID)
	requireOK(t, err)
	eventsBefore, err := st.ListEvents(ctx, live.TaskID)
	requireOK(t, err)
	// The review folds and the marker reads find a claim by its job alone
	// (store.MarkerReviewJobs), so every store must record a claim on the
	// job of the order it claims, with that order as its payload, and name
	// no other order in it.
	var liveClaims int
	for _, event := range eventsBefore {
		if event.Kind != "work_order.claimed" {
			continue
		}
		var claimed struct {
			ID                string `json:"id"`
			JobID             string `json:"job_id"`
			ReviewWorkOrderID string `json:"review_work_order_id"`
		}
		requireOK(t, json.Unmarshal(event.Payload, &claimed))
		if claimed.ID == "" || event.JobID == "" || event.JobID != claimed.JobID || claimed.ReviewWorkOrderID != "" {
			t.Fatalf("claim event on job %q names order %q of job %q (review_work_order_id %q); a claim belongs to its order through its job alone", event.JobID, claimed.ID, claimed.JobID, claimed.ReviewWorkOrderID)
		}
		if claimed.ID == live.ID {
			liveClaims++
			if event.JobID != live.JobID {
				t.Fatalf("claim event job %q, want the claimed order's job %q", event.JobID, live.JobID)
			}
		}
	}
	if liveClaims == 0 {
		t.Fatal("the live order's claim recorded no claim event")
	}
	unrenewed := record(t, live)
	_ = drain()
	recorder.Reset()
	short, err := renewThrough(dbmetrics.WithReadLabel(ctx, "renewal-success"), identity(live.SessionID), live.ID, time.Minute)
	requireOK(t, err)
	if recorder.SnapshotBytes() != 0 || recorder.Calls("ListWorkOrders") != 0 {
		t.Fatalf("successful renewal decoded %d snapshot bytes and made %d list calls", recorder.SnapshotBytes(), recorder.Calls("ListWorkOrders"))
	}
	if bytes := drain(); bytes != nil && bytes["renewal-success"] >= ClaimSessionSnapshotBytes {
		t.Fatalf("successful renewal received %d bytes", bytes["renewal-success"])
	}
	// The readers that saw no change for a refusal see this renewal.
	if after := record(t, live); !after.Order.LeaseExpiresAt.Equal(short.LeaseExpiresAt) || after.Order.LeaseExpiresAt.Equal(unrenewed.Order.LeaseExpiresAt) || len(after.Events) != len(unrenewed.Events)+1 {
		t.Fatalf("the renewal left lease %s and %d events, want lease %s and one event more than %d", after.Order.LeaseExpiresAt, len(after.Events), short.LeaseExpiresAt, len(unrenewed.Events))
	}
	if after := record(t, holder); !reflect.DeepEqual(after, unchanged[holder.ID]) {
		t.Fatalf("the live order's renewal changed the holder's order or events: lease %s and %d events", after.Order.LeaseExpiresAt, len(after.Events))
	}
	if !short.LeaseExpiresAt.Before(before.ExecutionDeadline) || !short.ExecutionDeadline.Equal(before.ExecutionDeadline) {
		t.Fatalf("one-minute renewal = lease %s deadline %s, want a lease before the fixed deadline %s", short.LeaseExpiresAt, short.ExecutionDeadline, before.ExecutionDeadline)
	}
	stored, err := st.GetWorkOrder(ctx, live.ID)
	requireOK(t, err)
	if !stored.LeaseExpiresAt.Equal(short.LeaseExpiresAt) || !stored.ExecutionDeadline.Equal(before.ExecutionDeadline) || stored.SessionID != live.SessionID {
		t.Fatalf("stored renewal = lease %s deadline %s session %q, want lease %s deadline %s", stored.LeaseExpiresAt, stored.ExecutionDeadline, stored.SessionID, short.LeaseExpiresAt, before.ExecutionDeadline)
	}
	if !stored.UpdatedAt.Equal(short.UpdatedAt) {
		t.Fatalf("stored renewal update time %s, want returned %s", stored.UpdatedAt, short.UpdatedAt)
	}
	beforeShort.LeaseExpiresAt, stored.LeaseExpiresAt = time.Time{}, time.Time{}
	beforeShort.UpdatedAt, stored.UpdatedAt = time.Time{}, time.Time{}
	if !reflect.DeepEqual(beforeShort, stored) {
		t.Fatal("renewal changed fields other than lease and update times")
	}
	eventsAfter, err := st.ListEvents(ctx, live.TaskID)
	requireOK(t, err)
	if len(eventsAfter) < len(eventsBefore) {
		t.Fatal("renewal removed earlier events")
	}
	var renewals int
	for _, event := range eventsAfter[len(eventsBefore):] {
		if event.Kind != "work_order.lease_renewed" {
			continue
		}
		renewals++
		var payload struct {
			ID                string    `json:"id"`
			ReviewWorkOrderID string    `json:"review_work_order_id"`
			LeaseExpiresAt    time.Time `json:"lease_expires_at"`
		}
		requireOK(t, json.Unmarshal(event.Payload, &payload))
		if !payload.LeaseExpiresAt.Equal(short.LeaseExpiresAt) {
			t.Fatalf("renewal event lease %s, want %s", payload.LeaseExpiresAt, short.LeaseExpiresAt)
		}
		// The review folds and the marker reads find a renewal by its job
		// alone (store.MarkerReviewJobs), so every store must record
		// it on the job of the order it renews, and its payload names no
		// order.
		if live.JobID == "" || event.JobID != live.JobID {
			t.Fatalf("renewal event job %q, want the renewed order's job %q", event.JobID, live.JobID)
		}
		if payload.ID != "" || payload.ReviewWorkOrderID != "" {
			t.Fatalf("renewal event payload names an order (id %q, review_work_order_id %q); a renewal belongs to its order through its job alone", payload.ID, payload.ReviewWorkOrderID)
		}
	}
	if renewals != 1 {
		t.Fatalf("got %d renewal events, want one", renewals)
	}
	if stored.GovernanceSnapshot == nil || len(stored.GovernanceSnapshot.Designs[0].Content) != ClaimSessionSnapshotBytes || len(stored.ServedRequirementSnapshot) != 1 {
		t.Fatal("renewal lost the order's pinned snapshots")
	}
	if n := encodedSnapshotBytes([]core.WorkOrder{short}); n != 0 {
		t.Fatalf("the renewal answered with %d snapshot bytes, want the snapshot-free order", n)
	}
	if n := encodedSnapshotBytes([]core.WorkOrder{renewed}); n != 0 {
		t.Fatalf("the capped renewal answered with %d snapshot bytes, want the snapshot-free order", n)
	}
}
