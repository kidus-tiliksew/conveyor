package storetest

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// runTerminalOwnerOperations covers the cross-task operation guard when the
// owning task can no longer act (component-verification-service; task
// 261215-4a0a58). An unresolved operation of a merged or closed task is passed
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
		owner := newBoundContainerFixture(t, x, shared)
		owner.runID = owner.apply(t, boundContainerStart("first", owner.subject, empty)).ID
		held := owner.apply(t, boundContainerPrepare("op-"+owner.runID, "db", empty))
		owner.apply(t, boundContainerObserve(held.ID, "dispatching"))
		if command == core.TaskMergeRecover {
			// A merge needs a completed verify order at the head. Recording one
			// stands for a verification that passed while this operation stayed
			// unresolved, as it does when its runner died.
			order, err := x.Backend.GetWorkOrder(x.Context, owner.access.WorkOrderID)
			requireOK(t, err)
			order.State = core.WorkOrderCompleted
			if order.VerificationContextID == "" {
				order.VerificationContextID = owner.contextID
			}
			requireOK(t, UpdateWorkOrder(x.Context, x.Backend, order))
		}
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
			if state != "registered" || !reflect.DeepEqual(op.History[0].PassedOverOperationIDs, []string{held.ID}) {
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
	t.Helper()
	events, err := x.Backend.ListEvents(x.Context, taskID)
	requireOK(t, err)
	var payload json.RawMessage
	for _, e := range events {
		if e.Kind == "verification.operation.prepare" {
			payload = e.Payload
		}
	}
	if payload == nil {
		t.Fatal("no verification.operation.prepare event")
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
