package workorder

import (
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

// TestVerificationFallbackFreeze is the freeze table of
// component-verification-service invariant 56 (AC-11.1).
func TestVerificationFallbackFreeze(t *testing.T) {
	declared := verification.Fallback{Description: "Run the changed packages' tests", Argv: []string{"./fallback.sh"}, Cwd: ".", TimeoutSeconds: 60}
	digest := verification.FallbackDigest(declared)
	manifest := &verification.Manifest{SchemaVersion: 2, Fallback: &declared}
	receipt := func(state string) verification.SelectionReceipt {
		return verification.SelectionReceipt{Fallback: &verification.FallbackReceipt{Digest: digest, State: state, Reasons: []verification.SelectionReason{}}}
	}
	baseline := strings.Repeat("b", 40)
	cases := []struct {
		name             string
		receipt          verification.SelectionReceipt
		manifest         *verification.Manifest
		discovery        string
		anyEligible      bool
		baseline         string
		frozen           bool
		state, notFrozen string
		noField          bool
	}{
		{name: "no eligible kit anywhere", receipt: receipt(verification.FallbackSelected), manifest: manifest, discovery: "present", baseline: baseline, frozen: true, state: verification.FallbackSelected},
		{name: "another repository has an eligible kit", receipt: receipt(verification.FallbackSelected), manifest: manifest, discovery: "present", anyEligible: true, baseline: baseline, state: verification.FallbackStandby},
		{name: "discovery not present", receipt: receipt(verification.FallbackSelected), manifest: manifest, discovery: "discovery_failed", baseline: baseline, state: verification.FallbackSelected},
		{name: "no baseline", receipt: receipt(verification.FallbackSelected), manifest: manifest, discovery: "present", state: verification.FallbackSelected, notFrozen: store.VerificationFallbackNoBaseline},
		{name: "invalid fallback", receipt: receipt(verification.FallbackInvalid), manifest: manifest, discovery: "present", baseline: baseline, state: verification.FallbackInvalid},
		{name: "no declaration", receipt: verification.SelectionReceipt{}, manifest: &verification.Manifest{SchemaVersion: 2}, discovery: "present", baseline: baseline, noField: true},
	}
	for _, tc := range cases {
		subject, field, notFrozen := verificationFallback(tc.receipt, tc.manifest, tc.discovery, tc.anyEligible, tc.baseline)
		if tc.noField {
			if subject != nil || field != nil || notFrozen != "" {
				t.Fatalf("%s: subject=%v field=%v notFrozen=%q", tc.name, subject, field, notFrozen)
			}
			continue
		}
		if field == nil || field.State != tc.state || notFrozen != tc.notFrozen || (subject != nil) != tc.frozen {
			t.Fatalf("%s: subject=%+v field=%+v notFrozen=%q", tc.name, subject, field, notFrozen)
		}
		if subject != nil && (subject.Subject.Kind != "fallback" || subject.Subject.ContractDigest != digest || subject.Fallback == nil || subject.Contract.ID != verification.FallbackSubjectID) {
			t.Fatalf("%s: frozen subject = %+v", tc.name, subject)
		}
	}
	// Standby never rewrites the discovered receipt it was derived from.
	r := receipt(verification.FallbackSelected)
	verificationFallback(r, manifest, "present", true, baseline)
	if r.Fallback.State != verification.FallbackSelected {
		t.Fatal("standby mutated the repository receipt")
	}
}
