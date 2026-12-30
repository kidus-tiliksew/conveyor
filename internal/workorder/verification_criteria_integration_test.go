package workorder_test

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/testsupport/vk10fixture"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

// Preparation freezes a kit that pins only an acceptance criterion, in every
// repository of the context, and the receipt names the criterion.
//
// case: req-verification-kits AC-2.5
func TestPrepareVerificationSelectsByCriterion(t *testing.T) {
	kit := func(id, criterion string) string {
		return fmt.Sprintf(`  - id: %s
    name: Criterion kit
    description: Checks one acceptance criterion.
    version: "1"
    path: .conveyor/kits/%s
    governing_pins:
      acceptance_criteria: [{document_id: req-verification-kits, version: 1, acceptance_criterion_id: %s}]
    exercises:
      - id: observe
        description: Observes the criterion.
        stages: [verify]
        kind: script
        argv: ["./check.sh"]
        cwd: .
        timeout_seconds: 60
        required_assertions: [{id: observed, description: The criterion holds.}]
        retry_policy: safe_to_replay
        safety_basis: Reads disposable fixture only.
        operations: []
        supports: [{document_id: req-verification-kits, version: 1, acceptance_criterion_id: %s}]
`, id, id, criterion, criterion)
	}
	files := func(kits map[string]string) []vk10fixture.TwoRepoFile {
		var manifest strings.Builder
		manifest.WriteString("schema_version: 2\nkits:\n")
		out := []vk10fixture.TwoRepoFile{}
		for id, criterion := range kits {
			manifest.WriteString(kit(id, criterion))
			out = append(out, vk10fixture.TwoRepoFile{Path: ".conveyor/kits/" + id + "/check.sh", Content: []byte("#!/bin/sh\nexit 0\n"), Mode: 0755})
		}
		return append(out, vk10fixture.TwoRepoFile{Path: ".conveyor/kits/manifest.yaml", Content: []byte(manifest.String()), Mode: 0600})
	}
	b := store.NewVolatileBackend()
	t.Cleanup(b.Close)
	tf := vk10fixture.NewTwoRepoFixture(t, b, files(map[string]string{"served": "AC-3.1", "absent": "AC-3.9"}), files(map[string]string{"other": "AC-3.1"}))
	snapshot := tf.PrepareVerification("criterion")
	pin := func(id string) verification.Pin {
		return verification.Pin{Kind: verification.PinAcceptanceCriterion, DocumentID: "req-verification-kits", Version: 1, AcceptanceCriterionID: id}
	}
	for step, read := range map[string]store.VerificationSnapshot{"prepared": snapshot, "read again": tf.Context(snapshot.Contexts[0].ID)} {
		selection := read.Selections[0]
		if !reflect.DeepEqual(selection.Receipt.ContextCriteria, []verification.Pin{pin("AC-3.1")}) {
			t.Fatalf("%s: context criteria %+v", step, selection.Receipt.ContextCriteria)
		}
		for _, p := range selection.Receipt.ContextPins {
			if p.AcceptanceCriterionID != "" {
				t.Fatalf("%s: a criterion entered the document pins: %+v", step, p)
			}
		}
		got := map[string]string{}
		for _, k := range selection.Receipt.Kits {
			got[k.KitID] = k.Eligibility
			for _, reason := range k.Reasons {
				got[k.KitID] += " " + reason.Code + " " + reason.Pin.AcceptanceCriterionID
			}
		}
		if want := map[string]string{"served": "eligible", "other": "eligible", "absent": "ineligible pin_not_authoritative AC-3.9"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: kits %v, want %v", step, got, want)
		}
		if len(selection.Subjects) != 2 {
			t.Fatalf("%s: subjects %+v", step, selection.Subjects)
		}
	}
}
