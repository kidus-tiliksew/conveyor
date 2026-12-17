package storetest

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

// runTerminalOwnerOperations covers the cross-task operation guard when the
// owning task can no longer act (component-verification-service; task
// 261215-4a0a58; DEC-177). An unresolved operation of a closed task is passed
// over: another task prepares the same subject, step, and target, the owner's
// operation stays unchanged, and the preparing task's event records what it
// passed over. A live owner, running or parked, still refuses, and the
// logical-key guard still refuses a terminal owner's key.
func runTerminalOwnerOperations(t *testing.T, x Fixture) {
	empty := map[string]json.RawMessage{}
	// holdOperation leaves a dispatching operation on a new task's bound
	// target, then moves that task with command unless command is empty.
	holdOperation := func(t *testing.T, shared string, command core.TaskCommand, want core.TaskState) (verificationFixture, store.VerificationReceipt) {
		t.Helper()
		var owner verificationFixture
		if command == core.TaskMergeRecover {
			owner = newVerificationFixture(t, x, true)
			owner.apply(t, store.VerificationCommand{Kind: store.VerificationSeal, Submission: &store.VerificationSubmission{Outcome: "succeeded", Coverage: verificationFixtureCoverage(owner.snapshot(t))}})
			requireOK(t, ProjectTaskNextStage(x.Context, x.Backend, owner.access.TaskID, core.StageVerify))
			now := time.Now().UTC()
			id := owner.access.TaskID + "-verify-2"
			job := core.Job{ID: id, TaskID: owner.access.TaskID, Stage: core.StageVerify, State: core.JobPending}
			order := core.WorkOrder{ID: id, JobID: id, TaskID: owner.access.TaskID, Stage: core.StageVerify, State: core.WorkOrderQueued, HeadSHA: owner.revisions[0].SHA, QueueEnteredAt: now, QueueDeadline: now.Add(time.Hour), CreatedAt: now}
			_, err := CreateStageWorkOrder(x.Context, x.Backend, job, order)
			requireOK(t, err)
			claim := core.WorkOrderClaim{ClaimantID: core.TaskRunClaimantID("worker"), SessionID: "verification-2", ClientToken: "verification-fixture-token-2", Lease: time.Hour, ExecutionTimeout: time.Hour, Requirements: []core.ServedRequirementContext{{ID: "req-fixture", Version: 1, Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Observe the state", AcceptanceCriteria: []core.AcceptanceCriterion{{ID: "AC-1.1", Statement: "Retain the observation"}}}}}}}
			order, err = ClaimWorkOrder(x.Context, x.Backend, id, claim)
			requireOK(t, err)
			owner.access = store.VerificationAccess{TaskID: order.TaskID, WorkOrderID: order.ID, WorkOrderAttemptID: order.AttemptID, ClientToken: claim.ClientToken, Claim: core.WorkOrderClaimIdentity{ClaimantID: claim.ClaimantID, SessionID: claim.SessionID}}
			owner.contextID = ""
			context := owner.apply(t, store.VerificationCommand{Kind: store.VerificationCreateContext, Key: "prepare", Context: &store.VerificationContext{Revisions: owner.revisions, GoverningPins: owner.pins, Discovery: []json.RawMessage{core.JSONPayload(map[string]any{"repository": owner.revisions[0].Repository, "revision": owner.revisions[0].SHA, "state": "no_manifest"})}}})
			owner.contextID = context.ID
			owner.apply(t, store.VerificationCommand{Kind: store.VerificationRecordSelection, Selection: &store.VerificationSelection{Receipt: verification.SelectionReceipt{SchemaVersion: 1, Stage: "verify", ContextPins: []verification.Pin{{Kind: "requirement", DocumentID: "req-fixture", Version: 1}}, Kits: []verification.KitReceipt{}}, Subjects: []store.VerificationSubjectContract{}}})
			owner.subject = recoveryFixtureRegister(t, &owner, boundContainerObligation("bound-"+owner.access.TaskID))
		} else {
			owner = newBoundContainerFixture(t, x, shared)
		}
		owner.runID = owner.apply(t, boundContainerStart("first", owner.subject, empty)).ID
		held := owner.apply(t, boundContainerPrepare("op-"+owner.runID, "db", empty))
		owner.apply(t, boundContainerObserve(held.ID, "dispatching"))
		if command != "" {
			_, err := taskops.New(x.Backend).Perform(x.Context, owner.access.TaskID, taskops.Command{Kind: command})
			requireOK(t, err)
			task, err := x.Backend.GetTask(x.Context, owner.access.TaskID)
			requireOK(t, err)
			if task.State != want {
				t.Fatalf("owner state = %s, want %s", task.State, want)
			}
		}
		return owner, held
	}
	t.Run("TerminalOwnerOperationIsPassedOver", func(t *testing.T) {
		for _, tc := range []struct {
			command core.TaskCommand
			state   core.TaskState
		}{
			{core.TaskCancel, core.TaskClosed},
			{core.TaskMergeRecover, core.TaskMerged},
		} {
			owner, held := holdOperation(t, "", tc.command, tc.state)
			before := x.ReadVerificationOperationBody(t, owner.ctx, held.ID)
			v := newBoundContainerFixture(t, x, "bound-"+owner.access.TaskID)
			v.runID = v.apply(t, boundContainerStart("first", v.subject, empty)).ID
			// The owner's logical key stays refused as access.
			refuseUnchanged(t, &v, boundContainerPrepare("op-"+owner.runID, "db", empty), store.ErrVerificationAccess)
			receipt := v.apply(t, boundContainerPrepare("op-"+v.runID, "db", empty))
			if receipt.State != "registered" {
				t.Fatalf("%s: prepare receipt = %+v", tc.state, receipt)
			}
			if after := x.ReadVerificationOperationBody(t, owner.ctx, held.ID); !operationBodyEqual(t, before, after) {
				t.Fatalf("%s: passing over changed the owner's operation", tc.state)
			}
			want := []store.VerificationPassedOverOperation{{OperationID: held.ID, OwnerTaskID: owner.access.TaskID, OwnerTaskState: tc.state, OperationState: "dispatching"}}
			if got := passedOverInPrepareEvent(t, x, v.access.TaskID); !reflect.DeepEqual(got, want) {
				t.Fatalf("%s: event passed_over_operations = %+v, want %+v", tc.state, got, want)
			}
			op, state := boundContainerOperation(t, &v, receipt.ID)
			if state != "registered" || !reflect.DeepEqual(op.History[0].PassedOverOperations, want) {
				t.Fatalf("%s: registration history = %+v", tc.state, op.History)
			}
		}
	})
	t.Run("TerminalOwnerWithChangedInputIsPassedOver", func(t *testing.T) {
		owner, held := holdOperation(t, "", core.TaskCancel, core.TaskClosed)
		v := newBoundContainerFixture(t, x, "bound-"+owner.access.TaskID)
		changed := map[string]json.RawMessage{"case_id": json.RawMessage(`"b"`)}
		v.runID = v.apply(t, boundContainerStart("changed", v.subject, changed)).ID
		v.apply(t, boundContainerPrepare("op-"+v.runID, "db", changed))
		if got := passedOverInPrepareEvent(t, x, v.access.TaskID); len(got) != 1 || got[0].OperationID != held.ID {
			t.Fatalf("event passed_over_operations = %+v", got)
		}
	})
	t.Run("LiveOwnerStillRefuses", func(t *testing.T) {
		for _, tc := range []struct {
			command core.TaskCommand
			state   core.TaskState
		}{
			{"", core.TaskRunning},
			{core.TaskTriagePark, core.TaskParked},
		} {
			owner, _ := holdOperation(t, "", tc.command, tc.state)
			v := newBoundContainerFixture(t, x, "bound-"+owner.access.TaskID)
			v.runID = v.apply(t, boundContainerStart("first", v.subject, empty)).ID
			err := refuseUnchanged(t, &v, boundContainerPrepare("op-"+v.runID, "db", empty), store.ErrVerificationState)
			requireOperationRefusal(t, err, store.VerificationCodeOperationHeldByAnotherTask, "step_id", owner.access.TaskID)
			v.apply(t, boundContainerTerminate())
			changed := map[string]json.RawMessage{"case_id": json.RawMessage(`"b"`)}
			v.runID = v.apply(t, boundContainerStart("changed", v.subject, changed)).ID
			err = refuseUnchanged(t, &v, boundContainerPrepare("op-"+v.runID, "db", changed), store.ErrVerificationConflict)
			requireOperationRefusal(t, err, store.VerificationCodeOperationHeldByAnotherTask, "step_id", owner.access.TaskID)
		}
	})
	t.Run("LiveOwnerBesideTerminalOwnerStillRefuses", func(t *testing.T) {
		closed, _ := holdOperation(t, "", core.TaskCancel, core.TaskClosed)
		shared := "bound-" + closed.access.TaskID
		live, _ := holdOperation(t, shared, "", core.TaskRunning)
		v := newBoundContainerFixture(t, x, shared)
		v.runID = v.apply(t, boundContainerStart("first", v.subject, empty)).ID
		err := refuseUnchanged(t, &v, boundContainerPrepare("op-"+v.runID, "db", empty), store.ErrVerificationState)
		requireOperationRefusal(t, err, store.VerificationCodeOperationHeldByAnotherTask, "step_id", live.access.TaskID)
	})
}

// passedOverInPrepareEvent returns the passed_over_operations of the task's
// latest verification.operation.prepare event.
func passedOverInPrepareEvent(t *testing.T, x Fixture, taskID string) []store.VerificationPassedOverOperation {
	return passedOverInEvent(t, x, taskID, "verification.operation.prepare")
}

func passedOverInEvent(t *testing.T, x Fixture, taskID, kind string) []store.VerificationPassedOverOperation {
	t.Helper()
	events, err := x.Backend.ListEvents(x.Context, taskID)
	requireOK(t, err)
	var payload json.RawMessage
	for _, e := range events {
		if e.Kind == kind {
			payload = e.Payload
		}
	}
	if payload == nil {
		t.Fatalf("no %s event", kind)
	}
	var body struct {
		Passed []store.VerificationPassedOverOperation `json:"passed_over_operations"`
	}
	if err := json.Unmarshal(payload, &body); err != nil {
		t.Fatal(err)
	}
	return body.Passed
}

// operationBodyEqual compares two stored operation bodies as JSON values, so
// a backend's key order does not matter.
func operationBodyEqual(t *testing.T, a, b json.RawMessage) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal(a, &x); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &y); err != nil {
		t.Fatal(err)
	}
	return reflect.DeepEqual(x, y)
}
