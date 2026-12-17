package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// AC-3.4, AC-11.2: a same-key retry recovers retained evidence without the
// old delta base, because the baseline probe guards only a new launch.
func TestKitFallbackRecoveryWithoutBaseline(t *testing.T) {
	backoff := kitUploadBackoff
	kitUploadBackoff = 10 * time.Millisecond
	t.Cleanup(func() { kitUploadBackoff = backoff })

	f := newKitFallbackRecoveryFixture(t)
	if err := os.WriteFile(f.modePath, core.JSONPayload(map[string]any{"result": kitFallbackPassing}), 0600); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	subject := f.snapshot.Selections[0].Subjects[0]
	f.evidenceUnavailable = true
	if err := f.v.run(t.Context(), subject, root); err == nil || !strings.Contains(err.Error(), "retained") {
		t.Fatalf("initial transport failure: %v", err)
	}
	spoolDir := filepath.Join(root, "run", "spool")
	entries, err := os.ReadDir(spoolDir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("initial run retained no evidence: %v %v", entries, err)
	}
	// The same checkout head now lacks the old delta base.
	missing := strings.Repeat("d", 40)
	f.snapshot.Contexts[0].BaselineSHA = missing
	f.v.snapshot = f.snapshot
	f.v.snapshot.Attempts = slices.Clone(f.snapshot.Attempts)
	f.evidenceUnavailable = false
	uploadsBefore := f.uploads
	err = f.v.run(t.Context(), subject, root)
	if err == nil || !strings.Contains(err.Error(), "already exists") || !strings.Contains(err.Error(), "retained evidence retried without relaunch") {
		t.Fatalf("recovery without baseline: %v", err)
	}
	if f.starts != 1 {
		t.Fatalf("recovery launched %d attempts, want 1", f.starts)
	}
	if f.uploads <= uploadsBefore {
		t.Fatalf("recovery uploaded no retained evidence: %d", f.uploads)
	}
	if entries, err = os.ReadDir(spoolDir); err != nil || len(entries) != 0 {
		t.Fatalf("spool not drained after recovery: %v %v", entries, err)
	}
	if len(f.snapshot.Evidence) == 0 {
		t.Fatal("recovery recorded no evidence")
	}
}
