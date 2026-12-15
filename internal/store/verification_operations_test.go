package store

import (
	"context"
	"encoding/json"
	"errors"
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
	}{
		{name: "same digest", oldDigest: digest, want: ErrVerificationState},
		{name: "changed digest", oldDigest: strings.Repeat("a", 64), want: ErrVerificationConflict},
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
			if !errors.Is(err, tc.want) || !errors.As(err, &refusal) || refusal.Code != VerificationCodeOperationUnresolved || refusal.Field != "step_id" || refusal.Rule == "" || refusal.Remedy == "" {
				t.Fatalf("refusal = %v; want %v and an unresolved-operation remedy", err, tc.want)
			}
			if len(mutation.Rows) != 0 {
				t.Fatalf("refusal staged rows: %+v", mutation.Rows)
			}
		})
	}
}
