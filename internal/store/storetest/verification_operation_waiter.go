package storetest

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

// RunVerificationOperationWaiter exercises the live-owner guard after a
// concurrent operation commits while another task is waiting for its lock.
func RunVerificationOperationWaiter(t *testing.T, x Fixture, interleave func(*testing.T, context.Context, store.VerificationCommand, context.Context, store.VerificationCommand) (error, error)) {
	t.Helper()
	for _, revival := range []bool{false, true} {
		name := "prepare"
		if revival {
			name = "dispatch-revival"
		}
		t.Run(name, func(t *testing.T) {
			owner := newVerificationFixture(t, x, true)
			waiter := newVerificationFixture(t, x, true)
			obligation := store.VerificationObligation{ID: "waiter-" + name, Description: "Observe the test state", Sources: []store.VerificationCitation{{DocumentID: "req-fixture", Version: 1, SectionID: "AC-1.1"}}, Contract: verification.Exercise{ID: "waiter", Kind: "script", Argv: []string{"true"}, TimeoutSeconds: 30, RequiredAssertions: []verification.Assertion{}, RetryPolicy: "safe_to_replay", SafetyBasis: "read-only observation", Operations: []verification.Operation{{ID: "step", TargetBinding: "fixture"}}}}
			owner.subject = recoveryFixtureRegister(t, &owner, obligation)
			waiter.subject = recoveryFixtureRegister(t, &waiter, obligation)
			owner.start(t, "owner-start")
			waiter.start(t, "waiter-start")
			operation := func(key string) store.VerificationCommand {
				return store.VerificationCommand{Kind: store.VerificationPrepareOperation, Key: key, Operation: &store.VerificationOperation{StepID: "step", Target: "fixture", InputDigest: verificationSHA([]byte("{}"))}}
			}
			waitCommand := operation("waiter-" + waiter.runID)
			if revival {
				prior := waiter.apply(t, waitCommand)
				waiter.apply(t, store.VerificationCommand{Kind: store.VerificationObserveOperation, Operation: &store.VerificationOperation{ID: prior.ID}, Observation: &store.VerificationOperationObservation{State: "dispatching", Source: "runner", CapturedAt: time.Now().UTC()}})
				waiter.apply(t, store.VerificationCommand{Kind: store.VerificationReconcileOperation, Operation: &store.VerificationOperation{ID: prior.ID}, Observation: &store.VerificationOperationObservation{State: "not_applied", Source: "provider", CapturedAt: time.Now().UTC()}})
				waitCommand = store.VerificationCommand{Kind: store.VerificationObserveOperation, Operation: &store.VerificationOperation{ID: prior.ID}, Observation: &store.VerificationOperationObservation{State: "dispatching", Source: "runner", CapturedAt: time.Now().UTC()}}
			}
			before := verificationPublicState(t, &waiter)
			ownerErr, waiterErr := interleave(t, owner.ctx, owner.command(operation("owner-"+owner.runID)), waiter.ctx, waiter.command(waitCommand))
			if ownerErr != nil || !errors.Is(waiterErr, store.ErrVerificationState) {
				t.Fatalf("owner error = %v, waiter error = %v; want success and live-owner refusal", ownerErr, waiterErr)
			}
			if after := verificationPublicState(t, &waiter); !reflect.DeepEqual(before, after) {
				t.Fatal("refused waiter changed its task state or history")
			}
			if got := owner.snapshot(t).Operations; len(got) != 1 || len(got[0].History) != 1 || got[0].History[0].State != "registered" {
				t.Fatalf("owner operations = %+v, want one registered operation", got)
			}
		})
	}
}
