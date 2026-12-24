package httpapi

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

// observingRecorder counts reads and forwards the observation writes, so a
// refresh through it records its observation in the real store.
type observingRecorder struct {
	*storetest.WorkOrderReadRecorder
	backend      store.ContextObservationStore
	observations atomic.Int64
}

func (r *observingRecorder) RecordContextObservation(ctx context.Context, lease taskops.TaskLease, observation core.ContextObservation) (core.ContextObservation, error) {
	r.observations.Add(1)
	return r.backend.RecordContextObservation(ctx, lease, observation)
}

func (r *observingRecorder) RecordInProcessContextObservation(ctx context.Context, lease taskops.TaskLease, observation core.ContextObservation) (core.ContextObservation, error) {
	return r.backend.RecordInProcessContextObservation(ctx, lease, observation)
}

// citedTextReads are the reads that return a task body, a plan, a design text,
// a whole decision record, or a whole order.
var citedTextReads = []string{"GetWorkOrder", "GetTask", "GetSpecVersion", "GetLatestSpecVersion", "GetApprovedSpecVersion", "GetSystemDesign", "GetSystemDesignVersion", "ListGovernanceDesigns", "ListDecisions", "ListWorkOrders"}

// TestCitedRefreshReads refreshes through MCP refresh_work_order_context, which
// authorizes the claim, compares the context, records the observation, and
// lists the designs. No part of it reads a task body, a plan, a design text, or
// a snapshot, and its result is the one that the full reads give.
func TestCitedRefreshReads(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		stage core.Stage
		child bool
	}{
		{"implement", core.StageImplement, false},
		{"review", core.StageReview, false},
		{"verify", core.StageVerify, false},
		{"child", core.StageImplement, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newCitedRefreshFixture(t, tc.name, tc.stage, tc.child)
			order, session := f.order(t, tc.stage), "refresh-"+tc.name+"-session"
			f.call(t, "claim_work_order", deliveryArgs(order, session, map[string]any{"client_token": session + "-token", "agent": "codex", "model": "gpt-6.1-sol", "lease_seconds": 3600}))

			// The control: get_work_order through the same recorder reads what
			// the refresh must not read, so a zero below is not a blind one.
			recorder := f.record()
			_, contractText := f.call(t, "get_work_order", deliveryArgs(order, session, nil))
			var baseline struct {
				Freshness core.ContextFreshness `json:"context_freshness"`
			}
			if err := json.Unmarshal([]byte(contractText), &baseline); err != nil {
				t.Fatal(err)
			}
			control := []string{"GetWorkOrder", "GetTask", "GetApprovedSpecVersion"}
			switch {
			case tc.child:
				control = append(control, "GetSpecVersion", "GetSystemDesignVersion", "ListGovernanceDesigns", "ListDecisions")
			case tc.stage == core.StageImplement:
				control = append(control, "GetSystemDesignVersion", "ListGovernanceDesigns", "ListDecisions")
			default:
				if recorder.SnapshotBytes() == 0 {
					t.Fatal("the control read decoded no snapshot byte")
				}
			}
			for _, method := range control {
				if recorder.Calls(method) == 0 {
					t.Fatalf("the control read made no %s call", method)
				}
			}
			if recorder.observations.Load() != 1 || !baseline.Freshness.ObservationRecorded {
				t.Fatal("the control read recorded no baseline")
			}

			// The live corpus moves: design 00 gets a second version.
			f.confirmNext(t, deliveryDesignID(0))
			recorder.Reset()
			recorder.observations.Store(0)
			_, refreshText := f.call(t, "refresh_work_order_context", deliveryArgs(order, session, map[string]any{"prior_revision": baseline.Freshness.SelectionRevision}))
			var refreshed workorder.FreshnessDelivery
			if err := json.Unmarshal([]byte(refreshText), &refreshed); err != nil {
				t.Fatal(err)
			}
			calls := map[string]int{}
			for _, method := range append([]string{"GetWorkOrderWithoutSnapshots", "GetDeliveryTask", "GetClaimDelivery", "GetLiveDeliveryMetadata", "GetDeliveryAuthority"}, citedTextReads...) {
				calls[method] = recorder.Calls(method)
			}
			snapshotBytes, observations := recorder.SnapshotBytes(), recorder.observations.Load()

			// The result first: status, revisions, and differences.
			if refreshed.BaselineRevision != baseline.Freshness.SelectionRevision || refreshed.Diagnostic != "" {
				t.Fatalf("refresh compared with %q, want the baseline %q (diagnostic %q)", refreshed.BaselineRevision, baseline.Freshness.SelectionRevision, refreshed.Diagnostic)
			}
			moved := core.ContextAuthorityDivergence{Kind: "system_design", DocumentID: deliveryDesignID(0), PinnedVersion: 1, LiveVersion: 2}
			switch tc.stage {
			case core.StageImplement:
				if refreshed.ComparisonStatus != "changed" || !refreshed.AuthorityReferenceChanged || refreshed.SelectionRevision == refreshed.BaselineRevision ||
					!reflect.DeepEqual(refreshed.PriorAuthorityReferences, []string{"system_design:" + deliveryDesignID(0) + ":v1"}) {
					t.Fatalf("implement refresh = %+v, want one changed live design", refreshed.ContextFreshness)
				}
			case core.StageReview:
				if refreshed.ComparisonStatus != "unchanged" || refreshed.AuthorityReferenceChanged || refreshed.SelectionRevision != refreshed.BaselineRevision || refreshed.AuthorityDivergenceCount != 0 {
					t.Fatalf("review refresh = %+v, want the pinned selection unchanged", refreshed.ContextFreshness)
				}
			case core.StageVerify:
				if refreshed.ComparisonStatus != core.ContextAuthorityDiverged || refreshed.SelectionRevision != refreshed.BaselineRevision ||
					!reflect.DeepEqual(refreshed.AuthorityDivergence, []core.ContextAuthorityDivergence{moved}) || refreshed.AuthorityDivergenceRemedy == "" {
					t.Fatalf("verify refresh = %+v, want the divergence %+v", refreshed.ContextFreshness, moved)
				}
			}
			if len(refreshed.Additions.Items) != 0 || len(refreshed.Removals.Items) != 0 || len(refreshed.Changes.Items) != 0 {
				t.Fatalf("refresh reports selection differences: %+v", refreshed.ContextFreshness)
			}

			// The receipt: the refresh recorded the observation it names.
			if !refreshed.ObservationRecorded || refreshed.ObservationID == "" || observations != 1 {
				t.Fatalf("refresh recorded=%t id=%q after %d writes", refreshed.ObservationRecorded, refreshed.ObservationID, observations)
			}
			f.requireObservation(t, refreshed.ObservationID, refreshed.SelectionRevision)

			// The reads: only the thin ones.
			for _, method := range citedTextReads {
				if calls[method] != 0 {
					t.Fatalf("refresh called %s %d times, want none", method, calls[method])
				}
			}
			if snapshotBytes != 0 || calls["GetWorkOrderWithoutSnapshots"] == 0 || calls["GetDeliveryTask"] != 1 {
				t.Fatalf("refresh decoded %d snapshot bytes; calls %v", snapshotBytes, calls)
			}
			pinned := tc.stage != core.StageImplement
			if (calls["GetDeliveryAuthority"] == 1) != pinned || (calls["GetLiveDeliveryMetadata"] == 0) != (tc.stage == core.StageReview) {
				t.Fatalf("refresh authority reads = %v", calls)
			}
			requireDeliveredList(t, "refresh_work_order_context", refreshText).requireDecisions(t, "refresh_work_order_context", nil, len(f.decision), core.UnlistedDecisionNote)

			// The full assembly, outside the measured window, selects the same
			// context.
			f.server.WorkOrders.Store, f.server.Store = f.store, f.store
			full, err := f.server.WorkOrders.Get(f.ctx, order, session)
			if err != nil {
				t.Fatal(err)
			}
			if full.ContextFreshness.SelectionRevision != refreshed.SelectionRevision {
				t.Fatalf("refresh selected %s, the full reads %s", refreshed.SelectionRevision, full.ContextFreshness.SelectionRevision)
			}
			if tc.child && !strings.Contains(string(core.JSONPayload(full.LineageContext.Items)), "PARENT-PLAN-SENTINEL") {
				t.Fatal("the child's context holds no parent plan text, so its refresh proved nothing")
			}
		})
	}

	// An older server's claim of a child task saved no parent descriptor. Its
	// refresh cannot compare and says so, reads no plan, and records nothing. A
	// new claim of the same child compares.
	t.Run("older child", func(t *testing.T) {
		t.Parallel()
		for _, saved := range []bool{true, false} {
			f := newCitedRefreshFixture(t, "older-child", core.StageImplement, true)
			order := f.order(t, core.StageImplement)
			const session = "older-child-session"
			if saved {
				f.call(t, "claim_work_order", deliveryArgs(order, session, map[string]any{"client_token": "new-child-token", "agent": "codex", "model": "gpt-6.1-sol", "lease_seconds": 3600}))
			} else if _, err := storetest.For(f.store).ClaimWorkOrder(f.ctx, order, core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("usr-delivery"), OwnerUserID: "usr-delivery", SessionID: session, ClientToken: "older-child-token", Agent: "codex", Model: "gpt-6.1-sol", Lease: time.Hour}); err != nil {
				t.Fatal(err)
			}
			f.call(t, "get_work_order", deliveryArgs(order, session, nil))
			recorder := f.record()
			_, refreshText := f.call(t, "refresh_work_order_context", deliveryArgs(order, session, nil))
			var refreshed workorder.FreshnessDelivery
			if err := json.Unmarshal([]byte(refreshText), &refreshed); err != nil {
				t.Fatal(err)
			}
			for _, method := range citedTextReads {
				if n := recorder.Calls(method); n != 0 {
					t.Fatalf("saved=%t: refresh called %s %d times, want none", saved, method, n)
				}
			}
			want, note := "unavailable", core.UnsavedDecisionNote
			if saved {
				want, note = "unchanged", core.UnlistedDecisionNote
			}
			if refreshed.ComparisonStatus != want || refreshed.ObservationRecorded != saved || (recorder.observations.Load() == 1) != saved {
				t.Fatalf("saved=%t: refresh status %q, recorded=%t after %d writes; want %q", saved, refreshed.ComparisonStatus, refreshed.ObservationRecorded, recorder.observations.Load(), want)
			}
			requireDeliveredList(t, "refresh_work_order_context", refreshText).requireDecisions(t, "refresh_work_order_context", nil, len(f.decision), note)
		}
	})
}

// newCitedRefreshFixture is a delivery fixture whose task can be the child of a
// parent plan. The parent plan's text holds a sentinel.
func newCitedRefreshFixture(t *testing.T, name string, stage core.Stage, child bool) *deliveryFixture {
	t.Helper()
	id := "cited-refresh-" + name
	f := newCitedDeliveryFixture(t, id, deliveryCites{plan: "DEC-11"}, func(task *core.Task) {
		if stage == core.StageVerify {
			task.SetupContract.VerifyStage = true
			task.NextStage = core.StageVerify
			task.ReviewedHeadSHA = strings.Repeat("b", 40)
		}
		if child {
			task.ParentTaskID, task.OriginSpecVersion, task.OriginSubID = id+"-parent", 1, "SUB-1"
		}
	})
	if !child {
		return f
	}
	if err := f.store.CreateTask(f.ctx, core.Task{ID: id + "-parent", Workspace: "demo", Repo: "conveyor", State: core.TaskRunning, NextStage: core.StageSpec, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	parent := "## Intent\nPARENT-PLAN-SENTINEL\n\n```````text\nquoted\n```````\n\n## Non-goals\nNothing else.\n\n```conveyor:acceptance\n- id: AC-1\n  criterion: Tests pass\n  verify: test\n  ref: ./...\n```\n\n```conveyor:decomposition\n- id: SUB-1\n  repo: conveyor\n  summary: Do the first part\n  depends_on: []\n```"
	spec, err := f.store.CreateSpecVersion(f.ctx, core.SpecVersion{TaskID: id + "-parent", Content: parent})
	if err != nil {
		t.Fatal(err)
	}
	if err = f.store.ApproveSpecVersion(f.ctx, id+"-parent", spec.Version); err != nil {
		t.Fatal(err)
	}
	return f
}

// record puts one recorder under the server and its work-order service.
func (f *deliveryFixture) record() *observingRecorder {
	recorder := &observingRecorder{WorkOrderReadRecorder: storetest.NewWorkOrderReadRecorder(f.store), backend: f.store.(store.ContextObservationStore)}
	f.server.Store, f.server.WorkOrders.Store = recorder, recorder
	return recorder
}

// confirmNext confirms a new version of a design with the same scope.
func (f *deliveryFixture) confirmNext(t *testing.T, id string) {
	t.Helper()
	next, err := f.store.ProposeSystemDesignVersion(f.ctx, core.SystemDesignVersion{DocumentID: id, Content: "# Newer\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - nowhere/**\n```\n", Origin: core.SystemDesignOriginOperator})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = f.store.ConfirmSystemDesignVersion(f.ctx, id, next.Version); err != nil {
		t.Fatal(err)
	}
}

// requireObservation finds the stored refresh event that a reply names.
func (f *deliveryFixture) requireObservation(t *testing.T, id, revision string) {
	t.Helper()
	events, err := f.store.ListEvents(f.ctx, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	matches := 0
	for _, event := range events {
		if event.Kind != "context.refresh_observed" {
			continue
		}
		var observation core.ContextObservation
		if err = json.Unmarshal(event.Payload, &observation); err != nil {
			t.Fatal(err)
		}
		if observation.ID == id && observation.SelectionRevision == revision {
			matches++
		}
	}
	if matches != 1 {
		t.Fatalf("the task holds %d refresh observations with ID %s and revision %s, want 1", matches, id, revision)
	}
}
