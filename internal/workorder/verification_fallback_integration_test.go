package workorder_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/testsupport/vk10fixture"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
)

func TestPrepareVerificationTwoRepoFallback(t *testing.T) {
	taskFallback := verification.Fallback{
		Description:    "Run the task repository fallback checks.",
		Argv:           []string{"./scripts/task-fallback.sh", "--changed"},
		Cwd:            ".",
		TimeoutSeconds: 120,
	}
	taskDigest := verification.FallbackDigest(taskFallback)
	taskManifestYAML := `schema_version: 2
kits: []
fallback:
  description: Run the task repository fallback checks.
  argv: ["./scripts/task-fallback.sh", "--changed"]
  cwd: .
  timeout_seconds: 120
`
	taskFiles := []vk10fixture.TwoRepoFile{
		{Path: ".conveyor/kits/manifest.yaml", Content: []byte(taskManifestYAML), Mode: 0600},
		{Path: "scripts/task-fallback.sh", Content: []byte("#!/bin/sh\nexit 0\n"), Mode: 0755},
	}

	assertDiscoveryPresent := func(t *testing.T, snap store.VerificationSnapshot) {
		t.Helper()
		if len(snap.Contexts) != 1 {
			t.Fatalf("contexts = %d, want 1", len(snap.Contexts))
		}
		vc := snap.Contexts[0]
		if len(vc.Revisions) != 2 || len(vc.Discovery) != 2 {
			t.Fatalf("two-repo revisions=%d discovery=%d, want 2 each", len(vc.Revisions), len(vc.Discovery))
		}
		seen := map[string]string{}
		for _, raw := range vc.Discovery {
			var d struct {
				Repository string `json:"repository"`
				State      string `json:"state"`
			}
			if err := json.Unmarshal(raw, &d); err != nil {
				t.Fatalf("unmarshal discovery: %v", err)
			}
			seen[d.Repository] = d.State
		}
		if seen["conveyor"] != "present" || seen["other"] != "present" {
			t.Fatalf("discovery states = %+v, want present for both repos", seen)
		}
	}

	t.Run("FreezesTaskFallbackIgnoresOtherValidFallback", func(t *testing.T) {
		b := store.NewVolatileBackend()
		t.Cleanup(b.Close)

		otherFallback := verification.Fallback{
			Description:    "Run the other repository fallback checks.",
			Argv:           []string{"./scripts/other-fallback.sh", "--changed"},
			Cwd:            ".",
			TimeoutSeconds: 90,
		}
		otherDigest := verification.FallbackDigest(otherFallback)
		if taskDigest == otherDigest {
			t.Fatal("fixture digests must differ")
		}
		otherManifestYAML := `schema_version: 2
kits: []
fallback:
  description: Run the other repository fallback checks.
  argv: ["./scripts/other-fallback.sh", "--changed"]
  cwd: .
  timeout_seconds: 90
`
		otherFiles := []vk10fixture.TwoRepoFile{
			{Path: ".conveyor/kits/manifest.yaml", Content: []byte(otherManifestYAML), Mode: 0600},
			{Path: "scripts/other-fallback.sh", Content: []byte("#!/bin/sh\nexit 0\n"), Mode: 0755},
		}

		tf := vk10fixture.NewTwoRepoFixture(t, b, taskFiles, otherFiles)
		if tf.WorkOrder().BaselineSHA != tf.TaskBase {
			t.Fatalf("verify baseline = %q, want %q", tf.WorkOrder().BaselineSHA, tf.TaskBase)
		}
		snap := tf.PrepareVerification("two-repo-task-fallback")
		assertDiscoveryPresent(t, snap)
		if snap.Contexts[0].BaselineSHA != tf.TaskBase {
			t.Fatalf("context baseline = %q, want %q", snap.Contexts[0].BaselineSHA, tf.TaskBase)
		}
		if len(snap.Selections) != 1 {
			t.Fatalf("selections = %d, want 1", len(snap.Selections))
		}
		sel := snap.Selections[0]
		if sel.FallbackNotFrozen != "" {
			t.Fatalf("fallback_not_frozen = %q, want empty", sel.FallbackNotFrozen)
		}
		if sel.Receipt.Fallback == nil || sel.Receipt.Fallback.State != verification.FallbackSelected || sel.Receipt.Fallback.Digest != taskDigest {
			t.Fatalf("receipt fallback = %+v, want selected digest %s (other %s)", sel.Receipt.Fallback, taskDigest, otherDigest)
		}
		if len(sel.Subjects) != 1 {
			t.Fatalf("subjects = %+v, want exactly 1 frozen task fallback subject", sel.Subjects)
		}
		subj := sel.Subjects[0]
		if subj.Subject.Kind != "fallback" || subj.Subject.ContractDigest != taskDigest {
			t.Fatalf("frozen subject = %+v, want fallback digest %s", subj.Subject, taskDigest)
		}
		if subj.Fallback == nil || subj.Fallback.Description != taskFallback.Description || !reflect.DeepEqual(subj.Fallback.Argv, taskFallback.Argv) || subj.Fallback.TimeoutSeconds != taskFallback.TimeoutSeconds {
			t.Fatalf("frozen fallback contract = %+v, want %+v", subj.Fallback, taskFallback)
		}
		if subj.Contract.ID != verification.FallbackSubjectID || !reflect.DeepEqual(subj.Contract.Argv, taskFallback.Argv) {
			t.Fatalf("frozen exercise contract = %+v", subj.Contract)
		}

		persisted := tf.Context(snap.Contexts[0].ID)
		if len(persisted.Selections) != 1 || persisted.Selections[0].Receipt.Fallback == nil || persisted.Selections[0].Receipt.Fallback.State != verification.FallbackSelected || len(persisted.Selections[0].Subjects) != 1 || persisted.Selections[0].Subjects[0].Subject.ContractDigest != taskDigest {
			t.Fatalf("persisted selection = %+v", persisted.Selections)
		}
	})

	t.Run("StandbyWhenOtherEligibleKit", func(t *testing.T) {
		b := store.NewVolatileBackend()
		t.Cleanup(b.Close)

		otherManifestYAML := `schema_version: 2
kits:
  - id: other-kit
    name: Other repo kit
    description: Verifies the additional repository.
    version: "1"
    path: .conveyor/kits/other-kit
    governing_pins:
      requirements:
        - document_id: req-verification-kits
          version: 1
      system_designs: []
    exercises:
      - id: observe
        description: Runs the other repository exercise.
        stages: [verify]
        kind: script
        argv: ["./check.sh"]
        cwd: .
        timeout_seconds: 60
        prerequisites: []
        permissions: []
        inputs: []
        required_assertions:
          - id: observed
            description: Observation completed.
        retry_policy: safe_to_replay
        safety_basis: Reads disposable fixture only.
        operations: []
        evidence_outputs: []
        supports: []
`
		otherFiles := []vk10fixture.TwoRepoFile{
			{Path: ".conveyor/kits/manifest.yaml", Content: []byte(otherManifestYAML), Mode: 0600},
			{Path: ".conveyor/kits/other-kit/check.sh", Content: []byte("#!/bin/sh\nexit 0\n"), Mode: 0755},
		}

		tf := vk10fixture.NewTwoRepoFixture(t, b, taskFiles, otherFiles)
		snap := tf.PrepareVerification("two-repo-standby")
		assertDiscoveryPresent(t, snap)
		if len(snap.Selections) != 1 {
			t.Fatalf("selections = %d, want 1", len(snap.Selections))
		}
		sel := snap.Selections[0]
		if sel.FallbackNotFrozen != "" {
			t.Fatalf("fallback_not_frozen = %q, want empty", sel.FallbackNotFrozen)
		}
		if sel.Receipt.Fallback == nil || sel.Receipt.Fallback.State != verification.FallbackStandby || sel.Receipt.Fallback.Digest != taskDigest {
			t.Fatalf("receipt fallback = %+v, want standby digest %s", sel.Receipt.Fallback, taskDigest)
		}
		if len(sel.Receipt.Kits) != 1 || sel.Receipt.Kits[0].KitID != "other-kit" || sel.Receipt.Kits[0].Eligibility != "eligible" {
			t.Fatalf("receipt kits = %+v, want eligible other-kit", sel.Receipt.Kits)
		}
		if len(sel.Subjects) != 1 || sel.Subjects[0].Subject.Kind != "kit" || sel.Subjects[0].Subject.KitID != "other-kit" || sel.Subjects[0].Subject.ExerciseID != "observe" {
			t.Fatalf("subjects = %+v, want only eligible other-kit subject", sel.Subjects)
		}

		persisted := tf.Context(snap.Contexts[0].ID)
		if len(persisted.Selections) != 1 || persisted.Selections[0].Receipt.Fallback == nil || persisted.Selections[0].Receipt.Fallback.State != verification.FallbackStandby || len(persisted.Selections[0].Subjects) != 1 || persisted.Selections[0].Subjects[0].Subject.Kind != "kit" {
			t.Fatalf("persisted selection = %+v", persisted.Selections)
		}
	})
}
