package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
	"gopkg.in/yaml.v3"
)

func newKitFallbackRecoveryFixture(t *testing.T) *kitFallbackFixture {
	t.Helper()
	f := newKitFallbackFixture(t, 30)
	declared := *f.snapshot.Selections[0].Subjects[0].Fallback
	manifest := struct {
		SchemaVersion int                   `yaml:"schema_version"`
		Kits          []verification.Kit    `yaml:"kits"`
		Fallback      verification.Fallback `yaml:"fallback"`
	}{
		SchemaVersion: 2,
		Kits:          []verification.Kit{},
		Fallback:      declared,
	}
	data, err := yaml.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	manifestDir := filepath.Join(f.v.root, ".conveyor", "kits")
	if err := os.MkdirAll(manifestDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(manifestDir, "manifest.yaml"), data, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := localKitGit(t.Context(), f.v.root, "add", ".conveyor/kits/manifest.yaml"); err != nil {
		t.Fatal(err)
	}
	if _, err := localKitGit(t.Context(), f.v.root, "-c", "user.name=f", "-c", "user.email=f@example.invalid", "commit", "-q", "-m", "fallback manifest"); err != nil {
		t.Fatal(err)
	}
	headBytes, err := localKitGit(t.Context(), f.v.root, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	head := strings.TrimSpace(string(headBytes))
	f.order.HeadSHA = head
	f.v.order.HeadSHA = head
	f.snapshot.Contexts[0].BaselineSHA = head
	f.snapshot.Contexts[0].Revisions[0].SHA = head
	f.snapshot.Attempts = nil
	f.v.snapshot = f.snapshot
	return f
}

func TestKitFallbackSameKeyRecoveryAttributionSizeRefusal(t *testing.T) {
	backoff := kitUploadBackoff
	kitUploadBackoff = 10 * time.Millisecond
	t.Cleanup(func() { kitUploadBackoff = backoff })

	for _, tc := range []struct {
		name         string
		exit         int
		reportSent   bool
		offline      bool
		refuseReport bool
		wantSpool    int
		wantOutcome  string
	}{
		{name: "both retained", wantOutcome: "blocked"},
		{name: "report already accepted", reportSent: true, wantOutcome: "blocked"},
		{name: "nonzero exit takes precedence", exit: 3},
		{name: "transport still offline", offline: true, wantSpool: 2},
		{name: "execution report refused", refuseReport: true, wantSpool: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newKitFallbackRecoveryFixture(t)
			if err := os.WriteFile(f.modePath, core.JSONPayload(map[string]any{"result": kitFallbackPassing, "exit": tc.exit}), 0600); err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			subject := f.snapshot.Selections[0].Subjects[0]
			f.onEvidence = func() { f.evidenceUnavailable = !tc.reportSent || f.uploads > 0 }
			if err := f.v.run(t.Context(), subject, root); err == nil || !strings.Contains(err.Error(), "retained") {
				t.Fatalf("initial transport failure: %v", err)
			}
			checkSpool := func(want int) {
				t.Helper()
				entries, err := os.ReadDir(filepath.Join(root, "run", "spool"))
				if err != nil || len(entries) != want {
					t.Fatalf("want %d retained batches, got %v: %v", want, entries, err)
				}
			}
			checkSpool(2 - f.uploads)
			f.evidenceUnavailable = tc.offline
			// Force the server-stamped envelope over the limit only on the
			// chosen upload. The runner still sees a locally valid result.
			f.onEvidence = func() {
				if tc.refuseReport || f.uploads > 0 {
					f.evidenceActor = strings.Repeat("a", core.MaxVerificationEvidenceBytes)
				}
			}
			f.v.snapshot = f.snapshot
			f.v.snapshot.Attempts = slices.Clone(f.snapshot.Attempts)
			err := f.v.run(t.Context(), subject, root)
			if err == nil || f.starts != 1 || f.outcome != tc.wantOutcome {
				t.Fatalf("starts=%d outcome=%q err=%v", f.starts, f.outcome, err)
			}
			if tc.wantOutcome == "blocked" && f.explanation != core.FallbackResultTooLarge {
				t.Fatalf("blocked reason: %q", f.explanation)
			}
			if tc.refuseReport && !strings.Contains(err.Error(), store.VerificationCodeEvidenceTooLarge) {
				t.Fatalf("report refusal lost: %v", err)
			}
			checkSpool(tc.wantSpool)
		})
	}
}

func TestKitFallbackSizeRefusalSurvivesFailedOutcome(t *testing.T) {
	backoff := kitUploadBackoff
	kitUploadBackoff = 10 * time.Millisecond
	t.Cleanup(func() { kitUploadBackoff = backoff })

	for _, replay := range []bool{false, true} {
		name := "initial upload"
		if replay {
			name = "replay"
		}
		t.Run(name, func(t *testing.T) {
			f := newKitFallbackRecoveryFixture(t)
			if err := os.WriteFile(f.modePath, core.JSONPayload(map[string]any{"result": kitFallbackPassing}), 0600); err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			subject := f.snapshot.Selections[0].Subjects[0]
			if replay {
				f.evidenceUnavailable = true
				if err := f.v.run(t.Context(), subject, root); err == nil || !strings.Contains(err.Error(), "retained") {
					t.Fatalf("initial transport failure: %v", err)
				}
				if entries, err := os.ReadDir(filepath.Join(root, "run", "spool")); err != nil || len(entries) != 2 {
					t.Fatalf("initial retained spool: %v %v", entries, err)
				}
				f.evidenceUnavailable = false
			}
			f.refuseOutcome = true
			// The execution report uploads normally; the fallback result is
			// refused by the server as too large after attribution.
			f.onEvidence = func() {
				if f.uploads > 0 {
					f.evidenceActor = strings.Repeat("a", core.MaxVerificationEvidenceBytes)
				}
			}
			f.v.snapshot = f.snapshot
			f.v.snapshot.Attempts = slices.Clone(f.snapshot.Attempts)
			if err := f.v.run(t.Context(), subject, root); err == nil {
				t.Fatal("failed outcome write returned success")
			}
			if f.starts != 1 || f.outcome != "" {
				t.Fatalf("after failed outcome: starts=%d outcome=%q", f.starts, f.outcome)
			}
			if entries, err := os.ReadDir(filepath.Join(root, "run", "spool")); err != nil || len(entries) != 0 {
				t.Fatalf("spool not empty after refusal and failed outcome: %v %v", entries, err)
			}
			if len(f.snapshot.Evidence) != 1 {
				t.Fatalf("size-refused result was recorded: %d evidence records", len(f.snapshot.Evidence))
			}
			// A same-key retry still reports the pending blocked outcome
			// without relaunching or re-uploading evidence.
			f.refuseOutcome = false
			f.v.snapshot = f.snapshot
			f.v.snapshot.Attempts = slices.Clone(f.snapshot.Attempts)
			err := f.v.run(t.Context(), subject, root)
			if err == nil || !strings.Contains(err.Error(), core.FallbackResultTooLarge) {
				t.Fatalf("same-key retry: %v", err)
			}
			if f.starts != 1 || f.outcome != "blocked" || f.explanation != core.FallbackResultTooLarge {
				t.Fatalf("retry outcome: starts=%d outcome=%q explanation=%q", f.starts, f.outcome, f.explanation)
			}
			if entries, err := os.ReadDir(filepath.Join(root, "run", "spool")); err != nil || len(entries) != 0 {
				t.Fatalf("spool not empty after retry: %v %v", entries, err)
			}
		})
	}
}

func TestKitFallbackRecoveryEnvironmentChangeOutranksSizeRefusal(t *testing.T) {
	backoff := kitUploadBackoff
	kitUploadBackoff = 10 * time.Millisecond
	t.Cleanup(func() { kitUploadBackoff = backoff })

	f := newKitFallbackRecoveryFixture(t)
	if err := os.WriteFile(f.modePath, core.JSONPayload(map[string]any{"result": kitFallbackPassing, "touch": "changed-source"}), 0600); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	subject := f.snapshot.Selections[0].Subjects[0]
	f.evidenceUnavailable = true
	if err := f.v.run(t.Context(), subject, root); err == nil || !strings.Contains(err.Error(), "retained") {
		t.Fatalf("initial transport failure: %v", err)
	}
	// Restore the checkout before the same-key retry, as an operator would.
	if err := os.Remove(filepath.Join(f.v.root, "changed-source")); err != nil {
		t.Fatal(err)
	}
	f.evidenceUnavailable = false
	f.onEvidence = func() {
		if f.uploads > 0 {
			f.evidenceActor = strings.Repeat("a", core.MaxVerificationEvidenceBytes)
		}
	}
	f.v.snapshot = f.snapshot
	f.v.snapshot.Attempts = slices.Clone(f.snapshot.Attempts)
	err := f.v.run(t.Context(), subject, root)
	if err == nil || !strings.Contains(err.Error(), "source checkout") {
		t.Fatalf("recovery outcome: %v", err)
	}
	if f.starts != 1 || f.outcome != "blocked" || f.explanation != kitExecutionEnvironmentChangeExplanation {
		t.Fatalf("starts=%d outcome=%q explanation=%q", f.starts, f.outcome, f.explanation)
	}
	if len(f.snapshot.Evidence) != 1 || f.snapshot.Evidence[0].Envelope.Environment.Attributes["source_state"] != "changed" {
		t.Fatalf("recorded execution environment: %+v", f.snapshot.Evidence)
	}
	if entries, err := os.ReadDir(filepath.Join(root, "run", "spool")); err != nil || len(entries) != 0 {
		t.Fatalf("spool not empty after recovery: %v %v", entries, err)
	}
}

func TestKitFallbackRecoveryRecordedEnvironmentPrecedence(t *testing.T) {
	exit := 0
	for _, tc := range []struct {
		name        string
		attributes  map[string]string
		toolVersion string
		want        string
	}{
		{"unchanged", map[string]string{"tool_sha256_before": "a", "tool_sha256_after": "a", "toolchain_after": "unchanged"}, "sha256:a", core.FallbackResultTooLarge},
		{"source changed", map[string]string{"source_state": "changed", "tool_sha256_before": "a", "tool_sha256_after": "a"}, "sha256:a", kitExecutionEnvironmentChangeExplanation},
		{"toolchain changed", map[string]string{"toolchain_after": "changed", "tool_sha256_before": "a", "tool_sha256_after": "a"}, "sha256:a", kitExecutionEnvironmentChangeExplanation},
		{"tool digest changed", map[string]string{"tool_sha256_before": "a", "tool_sha256_after": "b"}, "sha256:a", kitExecutionEnvironmentChangeExplanation},
		{"tool digest unknown", map[string]string{"tool_sha256_before": "a", "tool_sha256_after": "unknown"}, "sha256:a", kitExecutionEnvironmentChangeExplanation},
		{"tool version fallback unchanged", map[string]string{"tool_sha256_after": "a"}, "sha256:a", core.FallbackResultTooLarge},
		{"tool version fallback changed", map[string]string{"tool_sha256_after": "b"}, "sha256:a", kitExecutionEnvironmentChangeExplanation},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot := store.VerificationSnapshot{
				Attempts: []store.VerificationAttempt{{ID: "run", State: "running"}},
				Evidence: []store.VerificationEvidenceRecord{{Envelope: core.VerificationEvidence{
					RunID:       "run",
					Type:        "execution_report",
					Environment: core.VerificationEnvironment{Attributes: tc.attributes},
					Payload:     core.JSONPayload(core.ExecutionReportPayload{ExitCode: &exit, ToolVersion: tc.toolVersion}),
				}}},
			}
			report, explanation := fallbackRecoveryRefusalOutcome(snapshot, "run")
			if report == nil || explanation != tc.want {
				t.Fatalf("report=%v explanation=%q want %q", report, explanation, tc.want)
			}
		})
	}
}
