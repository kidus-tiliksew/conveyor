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
