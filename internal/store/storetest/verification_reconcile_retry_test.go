package storetest

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestReconcileVerificationDeliveriesRetry proves the conformance retry of a
// busy reconcile pass with fake passes: only a busy result runs the pass
// again, the run and time bounds stop it with the last error, and an earlier
// caller deadline or a cancellation holds.
func TestReconcileVerificationDeliveriesRetry(t *testing.T) {
	other := errors.New("store unavailable")
	wrappedBusy := fmt.Errorf("reconcile: %w", store.ErrVerificationDeliveryBusy)
	cases := []struct {
		name    string
		results []error
		runs    int
		want    error
	}{
		{name: "success runs once", results: []error{nil}, runs: 1, want: nil},
		{name: "another error returns at once", results: []error{other, nil}, runs: 1, want: other},
		{name: "busy runs again until success", results: []error{store.ErrVerificationDeliveryBusy, store.ErrVerificationDeliveryBusy, nil}, runs: 3, want: nil},
		{name: "wrapped busy runs again", results: []error{wrappedBusy, nil}, runs: 2, want: nil},
		{name: "another error after busy returns at once", results: []error{store.ErrVerificationDeliveryBusy, other, nil}, runs: 2, want: other},
		{name: "the run bound returns the last busy error", results: []error{store.ErrVerificationDeliveryBusy, store.ErrVerificationDeliveryBusy, store.ErrVerificationDeliveryBusy, store.ErrVerificationDeliveryBusy, wrappedBusy, nil}, runs: verificationDeliveryBusyRuns, want: wrappedBusy},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runs := 0
			err := retryVerificationDeliveryBusy(context.Background(), func(context.Context) error {
				err := tc.results[runs]
				runs++
				return err
			})
			if err != tc.want {
				t.Fatalf("retry returned %v, want %v", err, tc.want)
			}
			if runs != tc.runs {
				t.Fatalf("retry ran the pass %d times, want %d", runs, tc.runs)
			}
		})
	}

	t.Run("a cancellation after busy returns the busy error", func(t *testing.T) {
		parent, cancel := context.WithCancel(context.Background())
		defer cancel()
		runs := 0
		err := retryVerificationDeliveryBusy(parent, func(context.Context) error {
			runs++
			cancel()
			return wrappedBusy
		})
		if err != wrappedBusy || runs != 1 {
			t.Fatalf("retry after a cancellation returned %v after %d runs, want the busy error after one run", err, runs)
		}
	})

	t.Run("the pass gets the 30 second bound", func(t *testing.T) {
		start := time.Now()
		var deadline time.Time
		var ok bool
		requireOK(t, retryVerificationDeliveryBusy(context.Background(), func(ctx context.Context) error {
			deadline, ok = ctx.Deadline()
			return nil
		}))
		if !ok || deadline.Before(start.Add(verificationDeliveryBusyTimeout)) || deadline.After(time.Now().Add(verificationDeliveryBusyTimeout)) {
			t.Fatalf("pass deadline %v (set %t), want %s after the call", deadline, ok, verificationDeliveryBusyTimeout)
		}
	})

	t.Run("an earlier caller deadline holds", func(t *testing.T) {
		earlier := time.Now().Add(verificationDeliveryBusyTimeout / 3)
		parent, cancel := context.WithDeadline(context.Background(), earlier)
		defer cancel()
		var deadline time.Time
		requireOK(t, retryVerificationDeliveryBusy(parent, func(ctx context.Context) error {
			deadline, _ = ctx.Deadline()
			return nil
		}))
		if !deadline.Equal(earlier) {
			t.Fatalf("pass deadline %v, want the caller's %v", deadline, earlier)
		}
	})
}
