package store

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// TestVerifyClaimRepinsAuthority covers each verification record that binds
// a verify order's pins (component-work-orders, Verify authority at claim).
func TestVerifyClaimRepinsAuthority(t *testing.T) {
	sealedAt := time.Now().UTC()
	order := core.WorkOrder{ID: "task-verify-1", TaskID: "task", Stage: core.StageVerify, State: core.WorkOrderQueued}
	body := func(v any) json.RawMessage {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	context := func(id, workOrder string, sealed *time.Time) VerificationRow {
		return VerificationRow{Table: "verification_contexts", ID: id, TaskID: order.TaskID, Body: body(VerificationContext{ID: id, WorkOrderID: workOrder, SealedAt: sealed})}
	}
	operation := func(contextID, state string) VerificationRow {
		return VerificationRow{Table: "verification_operations", ID: "op-" + contextID, TaskID: order.TaskID, ContextID: contextID, State: state}
	}
	attempt := func(contextID string, recovery ...VerificationReplayAuthorization) VerificationRow {
		return VerificationRow{Table: "verification_attempts", ID: "run-" + contextID, TaskID: order.TaskID, ContextID: contextID, Body: body(VerificationAttempt{Recovery: recovery})}
	}
	withContextID := order
	withContextID.VerificationContextID = "succeeded"
	withCheckpoint := order
	withCheckpoint.Checkpoint = &core.WorkOrderCheckpoint{DecisionRequest: "grant", Verification: &core.WorkOrderVerificationCheckpoint{ContextID: "sealed"}}
	withReleaseCheckpoint := order
	withReleaseCheckpoint.Checkpoint = &core.WorkOrderCheckpoint{DecisionRequest: "operator checkpoint reached"}
	review := order
	review.Stage = core.StageReview
	implement := order
	implement.Stage = core.StageImplement
	tests := []struct {
		name  string
		order core.WorkOrder
		rows  []VerificationRow
		want  bool
	}{
		{"no records", order, nil, true},
		{"release checkpoint without verification reference", withReleaseCheckpoint, nil, true},
		{"unsealed context with resolved work", order, []VerificationRow{context("open", order.ID, nil), operation("open", "applied"), attempt("open", VerificationReplayAuthorization{ID: "recovery:used", Successor: &core.VerificationBinding{}})}, true},
		{"another order's sealed context", order, []VerificationRow{context("other", "task-verify-0", &sealedAt), operation("other", "outcome_unknown"), attempt("other", VerificationReplayAuthorization{ID: "recovery:open"})}, true},
		{"succeeded context on the order", withContextID, nil, false},
		{"verification checkpoint on the order", withCheckpoint, nil, false},
		{"sealed context of the order", order, []VerificationRow{context("sealed", order.ID, &sealedAt)}, false},
		{"unresolved operation", order, []VerificationRow{context("open", order.ID, nil), operation("open", "outcome_unknown")}, false},
		{"unconsumed recovery authorization", order, []VerificationRow{context("open", order.ID, nil), attempt("open", VerificationReplayAuthorization{ID: "recovery:open"})}, false},
		{"review seat", review, nil, false},
		{"implement order", implement, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := VerifyClaimRepinsAuthority(tt.order, tt.rows); got != tt.want {
				t.Fatalf("VerifyClaimRepinsAuthority = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestVerifiedReviewSeatPins covers the seat pin source of a task whose
// verify stage is on: which seats take the verified pins, the refusals for a
// missing, foreign, unsealed, failed, inconsistent, or malformed source, the
// explicit empty snapshots of empty authority, and the independent copy of a
// full snapshot (DEC-185(4); feature-stops-clear-themselves change 4).
func TestVerifiedReviewSeatPins(t *testing.T) {
	sealedAt := time.Now().UTC()
	task := core.Task{ID: "task", Workspace: "demo"}
	task.SetupContract.VerifyStage = true
	seat := core.WorkOrder{ID: "task-review-1", TaskID: task.ID, Stage: core.StageReview, State: core.WorkOrderQueued, VerificationContextID: "ctx"}
	pins := []core.VerificationPin{{Kind: "system_design", DocumentID: "component-a", Version: 1}, {Kind: "requirement", DocumentID: "req-a", Version: 2}}
	revisions := []core.VerificationRevision{{Repository: "repo", SHA: "head"}}
	sealed := VerificationContext{ID: "ctx", WorkspaceID: "demo", TaskID: task.ID, WorkOrderID: "task-verify-1", Revisions: revisions, GoverningPins: pins, SealedAt: &sealedAt,
		Result: &VerificationResult{Submission: VerificationSubmission{Outcome: "succeeded"}, Binding: core.VerificationBinding{ContextID: "ctx", Revisions: revisions, GoverningPins: pins}}}
	row := func(vc VerificationContext, state string) []VerificationRow {
		raw, err := json.Marshal(vc)
		if err != nil {
			t.Fatal(err)
		}
		return []VerificationRow{{Table: "verification_contexts", ID: "ctx", TaskID: task.ID, State: state, Body: raw}}
	}
	requirements := []core.ServedRequirementContext{{ID: "req-a", Title: "A", Version: 2, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Observe", AcceptanceCriteria: []core.AcceptanceCriterion{{ID: "AC-1.1", Statement: "Retain"}}}}}}
	governance := &core.GovernanceSnapshot{Designs: []core.GovernanceDesignContext{{ID: "component-a", Title: "A", Version: 1, Content: "# A\n", Governs: []core.GovernedScope{{Repository: "repo", Paths: []string{"internal/**"}}}}}, Decisions: []core.Decision{{ID: "DEC-1"}}, PendingDesignProposals: []core.PendingSystemDesignProposal{}}
	source := core.WorkOrder{ID: "task-verify-1", TaskID: task.ID, Stage: core.StageVerify, State: core.WorkOrderCompleted, VerificationContextID: "ctx", ServedRequirementSnapshot: requirements, GovernanceSnapshot: governance}

	t.Run("which seats take the verified pins", func(t *testing.T) {
		off := task
		off.SetupContract.VerifyStage = false
		unnamed := seat
		unnamed.VerificationContextID = ""
		verify := seat
		verify.Stage = core.StageVerify
		for _, tc := range []struct {
			name  string
			task  core.Task
			order core.WorkOrder
			want  bool
		}{{"named seat with verify on", task, seat, true}, {"verify off", off, seat, false}, {"unnamed seat", task, unnamed, false}, {"verify order", task, verify, false}} {
			if got := ReviewSeatTakesVerifiedPins(tc.task, tc.order); got != tc.want {
				t.Fatalf("%s: ReviewSeatTakesVerifiedPins = %v, want %v", tc.name, got, tc.want)
			}
		}
	})

	t.Run("first pin only on a seat with no pin and no claim", func(t *testing.T) {
		partial := seat
		partial.ServedRequirementSnapshot = []core.ServedRequirementContext{}
		governed := seat
		governed.GovernanceSnapshot = &core.GovernanceSnapshot{}
		digest := seat
		digest.GovernanceSnapshotDigest = "digest"
		claimed := seat
		claimed.AttemptID = "attempt"
		released := seat
		released.LastAttemptID = "attempt"
		started := seat
		started.ExecutionStartedAt = sealedAt
		for _, tc := range []struct {
			name  string
			order core.WorkOrder
			want  bool
		}{{"new seat", seat, true}, {"requirement pin", partial, false}, {"governance pin", governed, false}, {"governance digest", digest, false}, {"live attempt", claimed, false}, {"earlier attempt", released, false}, {"started", started, false}} {
			if got := ReviewSeatFirstPin(tc.order); got != tc.want {
				t.Fatalf("%s: ReviewSeatFirstPin = %v, want %v", tc.name, got, tc.want)
			}
		}
	})

	t.Run("refused sources", func(t *testing.T) {
		foreign := sealed
		foreign.TaskID = "other"
		otherWorkspace := sealed
		otherWorkspace.WorkspaceID = "elsewhere"
		failed := sealed
		failed.Result = &VerificationResult{Submission: VerificationSubmission{Outcome: "feedback"}, Binding: sealed.Result.Binding}
		unbound := sealed
		unbound.Result = &VerificationResult{Submission: VerificationSubmission{Outcome: "succeeded"}, Binding: core.VerificationBinding{ContextID: "ctx", Revisions: revisions, GoverningPins: pins[:1]}}
		noOrder := sealed
		noOrder.WorkOrderID = ""
		for _, tc := range []struct {
			name string
			rows []VerificationRow
		}{
			{"missing context", nil},
			{"foreign row", []VerificationRow{{Table: "verification_contexts", ID: "ctx", TaskID: "other", State: "sealed", Body: row(sealed, "sealed")[0].Body}}},
			{"unsealed row", row(sealed, "open")},
			{"malformed body", []VerificationRow{{Table: "verification_contexts", ID: "ctx", TaskID: task.ID, State: "sealed", Body: json.RawMessage(`{"ID":`)}}},
			{"foreign body", row(foreign, "sealed")},
			{"other workspace", row(otherWorkspace, "sealed")},
			{"failed result", row(failed, "sealed")},
			{"binding differs", row(unbound, "sealed")},
			{"no verify order", row(noOrder, "sealed")},
		} {
			if _, err := VerifiedReviewSeatContext(task, seat, tc.rows); !errors.Is(err, ErrReviewSeatVerifiedPins) {
				t.Fatalf("%s: VerifiedReviewSeatContext = %v, want ErrReviewSeatVerifiedPins", tc.name, err)
			}
		}
		vc, err := VerifiedReviewSeatContext(task, seat, row(sealed, "sealed"))
		if err != nil || vc.WorkOrderID != source.ID {
			t.Fatalf("VerifiedReviewSeatContext = %+v %v, want the sealed context", vc, err)
		}
		otherTask := source
		otherTask.TaskID = "other"
		incomplete := source
		incomplete.State = core.WorkOrderClaimed
		otherContext := source
		otherContext.VerificationContextID = "ctx-2"
		drifted := source
		drifted.ServedRequirementSnapshot = []core.ServedRequirementContext{{ID: "req-a", Version: 3}}
		review := source
		review.Stage = core.StageReview
		for _, tc := range []struct {
			name   string
			source core.WorkOrder
		}{{"another task's order", otherTask}, {"incomplete order", incomplete}, {"order of another context", otherContext}, {"order pins differ", drifted}, {"not a verify order", review}} {
			if _, _, err := VerifiedReviewSeatPins(task, seat, vc, tc.source); !errors.Is(err, ErrReviewSeatVerifiedPins) {
				t.Fatalf("%s: VerifiedReviewSeatPins = %v, want ErrReviewSeatVerifiedPins", tc.name, err)
			}
		}
		var refusal *core.Refusal
		if err := VerifiedReviewSeatSourceMissing(seat); !errors.Is(err, ErrReviewSeatVerifiedPins) || !errors.As(err, &refusal) || refusal.Code != ReviewSeatVerifiedPinsCode ||
			!strings.Contains(refusal.Message, seat.ID) || !strings.Contains(refusal.Unchanged, "did not change") || refusal.NextStep == nil || refusal.NextStep.Actor != core.RefusalOperator || !strings.Contains(refusal.NextStep.Command, seat.TaskID) {
			t.Fatalf("missing source refusal = %#v", err)
		}
	})

	t.Run("full snapshot is copied without shared data", func(t *testing.T) {
		vc, err := VerifiedReviewSeatContext(task, seat, row(sealed, "sealed"))
		if err != nil {
			t.Fatal(err)
		}
		gotRequirements, gotGovernance, err := VerifiedReviewSeatPins(task, seat, vc, source)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(gotRequirements, requirements) || !reflect.DeepEqual(gotGovernance, governance) {
			t.Fatalf("copied pins = %s %s", core.JSONPayload(gotRequirements), core.JSONPayload(gotGovernance))
		}
		if wantDigest, _ := EncodeGovernanceSnapshot(governance); func() string { d, _ := EncodeGovernanceSnapshot(gotGovernance); return d }() != wantDigest {
			t.Fatal("copied governance changes the digest")
		}
		gotRequirements[0].Statements[0].AcceptanceCriteria[0].Statement = "changed"
		gotGovernance.Designs[0].Governs[0].Paths[0] = "changed"
		if requirements[0].Statements[0].AcceptanceCriteria[0].Statement != "Retain" || governance.Designs[0].Governs[0].Paths[0] != "internal/**" {
			t.Fatal("copied pins share data with the verify order")
		}
	})

	t.Run("empty authority is an explicit empty pin", func(t *testing.T) {
		empty := sealed
		empty.GoverningPins = []core.VerificationPin{}
		empty.Result = &VerificationResult{Submission: VerificationSubmission{Outcome: "succeeded"}, Binding: core.VerificationBinding{ContextID: "ctx", Revisions: revisions, GoverningPins: []core.VerificationPin{}}}
		vc, err := VerifiedReviewSeatContext(task, seat, row(empty, "sealed"))
		if err != nil {
			t.Fatal(err)
		}
		bare := source
		bare.ServedRequirementSnapshot, bare.GovernanceSnapshot = nil, nil
		gotRequirements, gotGovernance, err := VerifiedReviewSeatPins(task, seat, vc, bare)
		if err != nil {
			t.Fatal(err)
		}
		if gotRequirements == nil || len(gotRequirements) != 0 || gotGovernance == nil || gotGovernance.Designs == nil || len(gotGovernance.Designs) != 0 {
			t.Fatalf("empty authority pins = %#v %#v, want explicit empty snapshots", gotRequirements, gotGovernance)
		}
		pinned := seat
		pinned.ServedRequirementSnapshot, pinned.GovernanceSnapshot = gotRequirements, gotGovernance
		if ReviewSeatFirstPin(pinned) {
			t.Fatal("a seat holding empty pins can be pinned again")
		}
	})
}
