package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
	"gopkg.in/yaml.v3"
)

// TestKitVerifyParallelFallbackIsolationAndEnv proves with the real CLI runner
// fixture under --parallel 2 that:
//   - with one ordinary subject and a real fallback projection, the fallback
//     starts only after the ordinary subject reports its outcome, and
//   - only the fallback child receives CONVEYOR_FALLBACK_BASE,
//     CONVEYOR_FALLBACK_HEAD, and CONVEYOR_FALLBACK_RESULT.
func TestKitVerifyParallelFallbackIsolationAndEnv(t *testing.T) {
	child, err := filepath.Abs("testdata/verification-kit-runner/fallback_child.py")
	if err != nil {
		t.Fatal(err)
	}
	ordinaryEnvPath := filepath.Join(t.TempDir(), "ordinary-env.json")
	ordinaryScript := fmt.Sprintf(
		`python3 -c 'import json, os, sys; json.dump({k: (k in os.environ) for k in ("CONVEYOR_FALLBACK_BASE", "CONVEYOR_FALLBACK_HEAD", "CONVEYOR_FALLBACK_RESULT")}, open(sys.argv[1], "w"))' %q && sleep 0.15`,
		ordinaryEnvPath,
	)
	ordinary := kitShellExercise("ordinary", ordinaryScript)

	f := newKitExecutionFixture(t, ordinary)
	f.mu.Lock()
	f.uniqueRuns = true
	f.order.LeaseExpiresAt = time.Now().Add(10 * time.Minute)
	f.order.ExecutionDeadline = time.Now().Add(10 * time.Minute)
	f.snapshot.Attempts = nil
	baseline := f.order.HeadSHA
	f.mu.Unlock()

	modePath := filepath.Join(t.TempDir(), "mode.json")
	if err := os.WriteFile(modePath, []byte(fmt.Sprintf(`{"result":%q}`, kitFallbackPassing)), 0600); err != nil {
		t.Fatal(err)
	}
	declared := verification.Fallback{
		Description:    "Runs the fixture fallback",
		Argv:           []string{"python3", child, modePath},
		Cwd:            ".",
		TimeoutSeconds: 30,
	}
	manifest := fmt.Sprintf(`schema_version: 2
kits:
  - id: sample
    name: Sample
    description: Sample kit
    version: "1"
    path: kits/sample
    governing_pins:
      requirements: [{document_id: req-sample, version: 1}]
    exercises:
      - id: observe
        description: Observe sample
        stages: [verify]
        kind: script
        argv: ["./check.sh"]
        cwd: .
        timeout_seconds: 10
        required_assertions: []
        retry_policy: safe_to_replay
        safety_basis: read-only
        operations: []
fallback:
  description: %q
  argv: [%q, %q, %q]
  cwd: .
  timeout_seconds: %d
`, declared.Description, declared.Argv[0], declared.Argv[1], declared.Argv[2], declared.TimeoutSeconds)

	if err := os.WriteFile(filepath.Join(f.v.root, ".conveyor/kits/manifest.yaml"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := localKitGit(t.Context(), f.v.root, "add", ".conveyor/kits/manifest.yaml"); err != nil {
		t.Fatal(err)
	}
	if _, err := localKitGit(t.Context(), f.v.root, "commit", "-qm", "schema 2 manifest with fallback"); err != nil {
		t.Fatal(err)
	}
	headOut, err := localKitGit(t.Context(), f.v.root, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	head := strings.TrimSpace(string(headOut))

	receipt, err := validateLocalKits(t.Context(), f.v.root, "verify", nil)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Fallback == nil || receipt.Fallback.State != verification.FallbackSelected || receipt.Fallback.Digest != verification.FallbackDigest(declared) {
		t.Fatalf("unexpected fallback receipt: %+v", receipt.Fallback)
	}
	fallbackSubject := core.VerificationSubject{Kind: "fallback", ContractDigest: receipt.Fallback.Digest}
	ordinarySubject := core.VerificationSubject{Kind: "ordinary", ObligationID: ordinary.ID, ContractDigest: f.snapshot.Obligations[0].Digest}

	f.mu.Lock()
	f.order.HeadSHA = head
	f.snapshot.Contexts[0].BaselineSHA = baseline
	f.snapshot.Contexts[0].Revisions[0].SHA = head
	f.snapshot.Selections = []store.VerificationSelection{{
		Receipt: receipt,
		Subjects: []store.VerificationSubjectContract{{
			Subject:  fallbackSubject,
			Contract: declared.Exercise(),
			Fallback: &declared,
		}},
	}}
	f.v.order = f.order
	f.v.snapshot = f.snapshot
	f.mu.Unlock()

	dir := t.TempDir()
	cfgBytes, err := yaml.Marshal(config.Config{})
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, cfgBytes, 0600); err != nil {
		t.Fatal(err)
	}
	coverage := store.VerificationCoverage{
		ObligationIDs: []string{ordinary.ID},
		Justification: "ordinary obligation and fallback cover verify",
		Sources: []store.VerificationCoverageSource{{
			Source:      store.VerificationCoverageReference{DocumentID: "fixture", Version: 1, SectionID: "REQ-1"},
			Disposition: "covered",
			Explanation: "ordinary and fallback",
			Subjects:    []core.VerificationSubject{ordinarySubject, fallbackSubject},
		}},
	}
	coveragePath := filepath.Join(dir, "coverage.json")
	if err := os.WriteFile(coveragePath, core.JSONPayload(coverage), 0600); err != nil {
		t.Fatal(err)
	}
	attemptRoot := filepath.Join(dir, "attempts")
	options := kitVerifyOptions{
		configPath:   cfgPath,
		configSource: "flag",
		coveragePath: coveragePath,
		attemptRoot:  attemptRoot,
		parallel:     2,
	}

	if err := verifyKits(t.Context(), f.v.rpc, f.v.root, "task", options, &f.output); err != nil {
		t.Fatalf("verifyKits: %v\n%s", err, f.output.String())
	}

	events := f.eventLog()
	if !slices.Equal(events, []string{"start:ordinary", "outcome:ordinary", "start:", "outcome:"}) {
		t.Fatalf("fallback started before ordinary reported outcome: %v", events)
	}
	f.mu.Lock()
	started := slices.Clone(f.started)
	evidence := slices.Clone(f.snapshot.Evidence)
	outcome := f.outcome
	f.mu.Unlock()
	if outcome != "succeeded" || len(started) != 2 || started[0].Subject.Kind != "ordinary" || started[1].Subject.Kind != "fallback" {
		t.Fatalf("outcome=%q started=%+v", outcome, started)
	}

	ordinaryEnvBytes, err := os.ReadFile(ordinaryEnvPath)
	if err != nil {
		t.Fatal(err)
	}
	var ordinarySeen map[string]bool
	if err := json.Unmarshal(ordinaryEnvBytes, &ordinarySeen); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"CONVEYOR_FALLBACK_BASE", "CONVEYOR_FALLBACK_HEAD", "CONVEYOR_FALLBACK_RESULT"} {
		if ordinarySeen[key] {
			t.Fatalf("ordinary child received fallback key %s: %v", key, ordinarySeen)
		}
	}

	fallbackEnvBytes, err := os.ReadFile(filepath.Join(attemptRoot, "run-2", "fallback-env.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fallbackSeen map[string]string
	if err := json.Unmarshal(fallbackEnvBytes, &fallbackSeen); err != nil {
		t.Fatal(err)
	}
	resolvedAttemptRoot, err := filepath.EvalSymlinks(attemptRoot)
	if err != nil {
		t.Fatal(err)
	}
	wantResult := filepath.Join(resolvedAttemptRoot, "run-2.fallback", core.FallbackResultFile)
	if fallbackSeen["CONVEYOR_FALLBACK_BASE"] != baseline || fallbackSeen["CONVEYOR_FALLBACK_HEAD"] != head || fallbackSeen["CONVEYOR_FALLBACK_RESULT"] != wantResult {
		t.Fatalf("fallback child env = %v, want base=%q head=%q result=%q", fallbackSeen, baseline, head, wantResult)
	}

	fallbackObservations := 0
	for _, rec := range evidence {
		if rec.Envelope.Subject == fallbackSubject && rec.Envelope.Type == "state_observation" {
			fallbackObservations++
		}
	}
	if fallbackObservations != 1 {
		t.Fatalf("fallback state_observation count = %d, want 1", fallbackObservations)
	}
}
