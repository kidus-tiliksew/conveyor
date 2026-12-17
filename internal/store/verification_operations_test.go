package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

// The public lifecycle cannot start a second attempt for this subject while
// an operation is unresolved. Seed that defensive collision directly to check
// its refusal class without weakening the start or frozen-input checks.
func TestUnresolvedOperationDigestRefusal(t *testing.T) {
	subject := core.VerificationSubject{Kind: "ordinary", ObligationID: "fixture", ContractDigest: "digest"}
	inputs := map[string]json.RawMessage{}
	digest := verificationHash(verificationJSON(inputs))
	cases := []struct {
		name      string
		oldDigest string
		want      error
		code      string
		field     string
	}{
		{name: "same digest", oldDigest: digest, want: ErrVerificationState, code: VerificationCodeOperationUnresolved, field: "step_id"},
		{name: "changed digest", oldDigest: strings.Repeat("a", 64), want: ErrVerificationConflict, code: VerificationCodeOperationUnresolved, field: "step_id"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			vc := VerificationContext{ID: "context", TaskID: "task", WorkOrderID: "verify", WorkOrderAttemptID: "claim"}
			contract := verification.Exercise{RetryPolicy: "reconciliation_required", Operations: []verification.Operation{{ID: "step", TargetBinding: "fixture"}}}
			obligation := VerificationObligation{ID: "fixture", ContextID: vc.ID, Digest: subject.ContractDigest, Contract: contract}
			attempt := VerificationAttempt{ID: "run", ContextID: vc.ID, WorkOrderAttemptID: "claim", Subject: subject, SafeInputs: inputs, State: "running"}
			old := VerificationOperation{ID: "held", Key: "old-key", SubjectKey: verificationSubjectKey(subject), StepID: "step", Target: "fixture", InputDigest: tc.oldDigest}
			rows := []VerificationRow{
				verificationRow("verification_contexts", vc.ID, "task", vc.ID, "", "", "open", vc),
				verificationRow("verification_obligations", vc.ID+":fixture", "task", vc.ID, "", "", "", obligation),
				verificationRow("verification_attempts", attempt.ID, "task", vc.ID, attempt.ID, "", "running", attempt),
				verificationRow("verification_operations", old.ID, "task", vc.ID, "old-run", old.Key, "registered", old),
			}
			command := VerificationCommand{Kind: VerificationPrepareOperation, ContextID: vc.ID, RunID: attempt.ID, Key: "new-key", Access: VerificationAccess{TaskID: "task", WorkOrderID: "verify", WorkOrderAttemptID: "claim"}, Operation: &VerificationOperation{StepID: "step", Target: "fixture", InputDigest: digest}}
			var mutation VerificationMutation
			err := verificationOperationMutation(context.Background(), nil, command, rows, "claim:worker", time.Now(), redact.New(nil), &mutation)
			var refusal *VerificationRefusal
			if !errors.Is(err, tc.want) || !errors.As(err, &refusal) || refusal.Code != tc.code || refusal.Field != tc.field || refusal.Rule == "" || refusal.Remedy == "" {
				t.Fatalf("refusal = %v; want %v and an unresolved-operation remedy", err, tc.want)
			}
			if len(mutation.Rows) != 0 {
				t.Fatalf("refusal staged rows: %+v", mutation.Rows)
			}
		})
	}
}

func TestVerificationResourceScope(t *testing.T) {
	container := "docker-id:" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		name string
		a, b []core.VerificationPermission
		want bool
	}{
		{"distinct loopback", []core.VerificationPermission{{Kind: "network", Binding: "api", Target: "http://127.0.0.1:8001"}}, []core.VerificationPermission{{Kind: "network", Binding: "api", Target: "http://127.0.0.1:8002"}}, false},
		{"same loopback", []core.VerificationPermission{{Kind: "network", Binding: "api", Target: "http://127.0.0.1:8001"}}, []core.VerificationPermission{{Kind: "network", Binding: "api", Target: "http://127.0.0.1:8001"}}, true},
		{"external", []core.VerificationPermission{{Kind: "network", Binding: "api", Target: "http://192.0.2.1:8001"}}, []core.VerificationPermission{{Kind: "network", Binding: "api", Target: "http://127.0.0.1:8002"}}, true},
		{"mixed external and loopback", []core.VerificationPermission{{Kind: "network", Binding: "api", Target: "http://127.0.0.1:8001"}, {Kind: "network", Binding: "api", Target: "http://192.0.2.1:8001"}}, []core.VerificationPermission{{Kind: "network", Binding: "api", Target: "http://127.0.0.1:8002"}}, true},
		{"legacy", nil, []core.VerificationPermission{{Kind: "network", Binding: "api", Target: "http://127.0.0.1:8002"}}, true},
		{"container ports", []core.VerificationPermission{{Kind: "container_use", Binding: "api", Target: container}, {Kind: "database", Binding: "api", Target: "postgres://127.0.0.1:5432"}}, []core.VerificationPermission{{Kind: "container_use", Binding: "api", Target: container}, {Kind: "database", Binding: "api", Target: "postgres://127.0.0.1:5433"}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := verificationResourcesOverlap(verificationTargetResources(tc.a, "api"), verificationTargetResources(tc.b, "api")); got != tc.want {
				t.Fatalf("overlap = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestVerificationResourceLegacyAndMalformed(t *testing.T) {
	for _, tc := range []struct {
		a, b []string
		want bool
	}{
		{[]string{"http://[::1]:8080"}, []string{"tcp-loopback:8080"}, true},
		{[]string{"not-a-target"}, []string{"tcp-loopback:8081"}, true},
		{[]string{"tcp-loopback:8080"}, []string{"tcp-loopback:8081"}, false},
	} {
		if got := verificationResourcesOverlap(tc.a, tc.b); got != tc.want {
			t.Fatalf("%v %v: got %v", tc.a, tc.b, got)
		}
	}
}

type legacyOperationScope struct{ row VerificationRow }

func (s legacyOperationScope) VerificationOperationByKey(context.Context, string) (VerificationRow, bool, error) {
	return VerificationRow{}, false, nil
}

func (s legacyOperationScope) UnresolvedVerificationOperations(context.Context, string, string, string) ([]ForeignVerificationOperation, error) {
	return []ForeignVerificationOperation{{Row: s.row, OwnerState: core.TaskRunning}}, nil
}

type ownerStateOperationScope struct{ foreign ForeignVerificationOperation }

func (s ownerStateOperationScope) VerificationOperationByKey(context.Context, string) (VerificationRow, bool, error) {
	return VerificationRow{}, false, nil
}

func (s ownerStateOperationScope) UnresolvedVerificationOperations(context.Context, string, string, string) ([]ForeignVerificationOperation, error) {
	return []ForeignVerificationOperation{s.foreign}, nil
}

// TestTerminalOwnerStates checks every owner state against the cross-task
// guard (DEC-177). A merged or closed owner is passed over and recorded; a
// live owner and an owner row that is missing still refuse. The conformance
// suite covers both terminal states on every backend.
func TestTerminalOwnerStates(t *testing.T) {
	old := VerificationOperation{SubjectKey: "ordinary:fixture", StepID: "step", Target: "api", InputDigest: "digest"}
	row := verificationRow("verification_operations", "held", "owner", "context", "run", "old", "dispatching", old)
	for _, tc := range []struct {
		state      core.TaskState
		passedOver bool
	}{
		{core.TaskMerged, true},
		{core.TaskClosed, true},
		{core.TaskRunning, false},
		{core.TaskParked, false},
		{"", false},
	} {
		var out VerificationMutation
		scope := ownerStateOperationScope{ForeignVerificationOperation{Row: row, OwnerState: tc.state}}
		err := verificationForeignOperationConflicts(context.Background(), scope, VerificationCommand{Key: "new", Access: VerificationAccess{TaskID: "other"}}, old, &out)
		if tc.passedOver {
			want := []VerificationPassedOverOperation{{OperationID: row.ID, OwnerTaskID: "owner", OwnerTaskState: tc.state, OperationState: "dispatching"}}
			if err != nil || !reflect.DeepEqual(out.PassedOverOperations, want) {
				t.Fatalf("owner %q: err=%v passed=%+v, want %+v", tc.state, err, out.PassedOverOperations, want)
			}
			continue
		}
		var refusal *VerificationRefusal
		if !errors.Is(err, ErrVerificationState) || !errors.As(err, &refusal) || refusal.Code != VerificationCodeOperationHeldByAnotherTask || len(out.PassedOverOperations) != 0 {
			t.Fatalf("owner %q: err=%v passed=%+v, want held-by-another-task refusal", tc.state, err, out.PassedOverOperations)
		}
	}
}

func TestForeignLegacyOperationBlocksScopedTarget(t *testing.T) {
	old := VerificationOperation{SubjectKey: "ordinary:fixture", StepID: "step", Target: "api", InputDigest: "digest"}
	row := verificationRow("verification_operations", "legacy", "holder", "context", "run", "old", "registered", old)
	current := VerificationOperation{SubjectKey: old.SubjectKey, StepID: old.StepID, Target: old.Target, InputDigest: old.InputDigest, TargetResources: []string{"http://127.0.0.1:8002"}}
	err := verificationForeignOperationConflicts(context.Background(), legacyOperationScope{row}, VerificationCommand{Key: "new", Access: VerificationAccess{TaskID: "other"}}, current, nil)
	var refusal *VerificationRefusal
	if !errors.Is(err, ErrVerificationState) || !errors.As(err, &refusal) || refusal.Code != VerificationCodeOperationHeldByAnotherTask {
		t.Fatalf("legacy operation refusal = %v", err)
	}
}

func TestOperationReplayAcrossGoverningVersions(t *testing.T) {
	binding := func(id string, version int) core.VerificationBinding {
		return core.VerificationBinding{
			ContextID:     id,
			Revisions:     []core.VerificationRevision{{Repository: "fixture", SHA: strings.Repeat("a", 40)}},
			GoverningPins: []core.VerificationPin{{Kind: "requirement", DocumentID: "req-fixture", Version: version}},
		}
	}
	for _, tc := range []struct {
		name, contextID, digest, state, code, field string
		version                                     int
	}{
		{"unchanged", "prior", "original", "completed", "", "", 2},
		{"pins", "prior", "original", "completed", "verification_operation_authority_changed", "context_id", 3},
		{"inputs", "prior", "changed", "completed", "verification_operation_inputs_changed", "input_digest", 2},
		{"both", "prior", "changed", "completed", "verification_operation_authority_and_inputs_changed", "context_id", 3},
		{"missing", "", "changed", "completed", "verification_operation_binding_missing", "context_id", 3},
		{"uncertain", "prior", "original", "outcome_unknown", "verification_operation_outcome_unresolved", "key", 2},
		{"uncertain drift", "prior", "original", "unknown", "verification_operation_authority_changed", "context_id", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := VerificationOperation{Original: binding(tc.contextID, 2), InputDigest: "original"}
			next := VerificationOperation{Original: binding("current", tc.version), InputDigest: tc.digest}
			err := checkOperationReplay(old, next, tc.state, false)
			if tc.code == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			var refusal *VerificationRefusal
			if !errors.As(err, &refusal) || refusal.Code != tc.code || refusal.Field != tc.field || refusal.HTTPStatus() != 409 {
				t.Fatalf("got %v, want conflict %s at %s", err, tc.code, tc.field)
			}
			if tc.state != "completed" && !strings.Contains(strings.ToLower(refusal.Remedy), "reconcile") {
				t.Fatalf("missing reconciliation guidance: %v", err)
			}
		})
	}
}

// The lifecycle normally blocks unresolved attempts before prepare. Synthetic
// rows exercise the defensive ordering without relaxing that admission rule.
func TestPrepareSameKeyRefusalPrecedence(t *testing.T) {
	subject := core.VerificationSubject{Kind: "ordinary", ObligationID: "fixture", ContractDigest: "digest"}
	inputs := map[string]json.RawMessage{}
	digest := verificationHash(verificationJSON(inputs))
	for _, tc := range []struct {
		name, code, field, state string
		change                   func(*VerificationOperation)
	}{
		{"identity before policy and inputs", VerificationCodeOperationIdentityMismatch, "key", "completed", func(o *VerificationOperation) { o.StepID = "other"; o.RetryPolicy = "other"; o.InputDigest = "changed" }},
		{"policy before missing binding and inputs", VerificationCodeOperationPolicyMismatch, "key", "completed", func(o *VerificationOperation) {
			o.RetryPolicy = "other"
			o.Original.ContextID = ""
			o.InputDigest = "changed"
		}},
		{"missing binding before changed inputs", VerificationCodeOperationBindingMissing, "context_id", "completed", func(o *VerificationOperation) { o.Original.ContextID = ""; o.InputDigest = "changed" }},
		{"authority and inputs before unresolved", VerificationCodeOperationAuthorityAndInputsChanged, "context_id", "outcome_unknown", func(o *VerificationOperation) { o.Original.BaselineSHA = "different"; o.InputDigest = "changed" }},
		{"authority before unresolved", VerificationCodeOperationAuthorityChanged, "context_id", "outcome_unknown", func(o *VerificationOperation) { o.Original.BaselineSHA = "different" }},
		{"inputs before unresolved", VerificationCodeOperationInputsChanged, "input_digest", "outcome_unknown", func(o *VerificationOperation) { o.InputDigest = "changed" }},
		{"unresolved blocks successor", VerificationCodeOperationOutcomeUnresolved, "key", "outcome_unknown", func(*VerificationOperation) {}},
		{"registered blocks successor", VerificationCodeOperationOutcomeUnresolved, "key", "registered", func(*VerificationOperation) {}},
		{"dispatching blocks successor", VerificationCodeOperationOutcomeUnresolved, "key", "dispatching", func(*VerificationOperation) {}},
		{"unknown blocks successor", VerificationCodeOperationOutcomeUnresolved, "key", "unknown", func(*VerificationOperation) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vc := VerificationContext{ID: "context", TaskID: "task", WorkOrderID: "verify", WorkOrderAttemptID: "claim"}
			contract := verification.Exercise{RetryPolicy: "reconciliation_required", Operations: []verification.Operation{{ID: "step", TargetBinding: "fixture"}}}
			obligation := VerificationObligation{ID: "fixture", ContextID: vc.ID, Digest: subject.ContractDigest, Contract: contract}
			attempt := VerificationAttempt{ID: "run", ContextID: vc.ID, WorkOrderAttemptID: "claim", Subject: subject, SafeInputs: inputs, State: "running"}
			old := VerificationOperation{ID: "old", ContextID: vc.ID, RunID: "old-run", Key: "key", SubjectKey: verificationSubjectKey(subject), StepID: "step", Target: "fixture", InputDigest: digest, RetryPolicy: contract.RetryPolicy, Original: core.VerificationBinding{ContextID: "old-context"}}
			tc.change(&old)
			rows := []VerificationRow{
				verificationRow("verification_contexts", vc.ID, "task", vc.ID, "", "", "open", vc),
				verificationRow("verification_obligations", vc.ID+":fixture", "task", vc.ID, "", "", "", obligation),
				verificationRow("verification_attempts", attempt.ID, "task", vc.ID, attempt.ID, "", "running", attempt),
				verificationRow("verification_operations", old.ID, "task", vc.ID, old.RunID, old.Key, tc.state, old),
			}
			command := VerificationCommand{Kind: VerificationPrepareOperation, ContextID: vc.ID, RunID: attempt.ID, Key: old.Key, Access: VerificationAccess{TaskID: "task", WorkOrderID: "verify", WorkOrderAttemptID: "claim"}, Operation: &VerificationOperation{StepID: "step", Target: "fixture", InputDigest: digest}}
			var mutation VerificationMutation
			err := verificationOperationMutation(context.Background(), nil, command, rows, "claim:worker", time.Now(), redact.New(nil), &mutation)
			var refusal *VerificationRefusal
			if !errors.As(err, &refusal) || refusal.Code != tc.code || refusal.Field != tc.field || !errors.Is(err, ErrVerificationConflict) && !errors.Is(err, ErrVerificationState) {
				t.Fatalf("prepare = %v, want %s at %s", err, tc.code, tc.field)
			}
			if len(mutation.Rows) != 0 || mutation.Receipt.DispatchAuthorized {
				t.Fatalf("refusal staged a successor or dispatch: %+v", mutation)
			}
		})
	}
}
