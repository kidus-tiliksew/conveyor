package store

import (
	"encoding/json"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// A snapshot pinned before the decision fields existed must encode to the bytes
// it was stored as, because its digest names it.
func TestLegacyGovernancePinKeepsItsDigest(t *testing.T) {
	const stored = `{"designs":[],"decisions":[{"id":"DEC-1","statement":"S.","context":"C.","alternatives_rejected":"A.","status":"confirmed","origin":"operator","confirmed_by":"user:one","confirmed_at":"2026-01-02T03:04:05Z","dismissed_at":"0001-01-01T00:00:00Z","sweep":{"clean":true,"entries":[]},"workspace":"demo","created_at":"2026-01-01T00:00:00Z"}],"pending_design_proposals":[]}`
	var snapshot core.GovernanceSnapshot
	if err := json.Unmarshal([]byte(stored), &snapshot); err != nil {
		t.Fatal(err)
	}
	if _, content := EncodeGovernanceSnapshot(&snapshot); string(content) != stored {
		t.Fatalf("encoded pin\n%s\nwant\n%s", content, stored)
	}
	if !snapshot.Decisions[0].IsActive() {
		t.Fatal("a pinned confirmed decision is no longer authority")
	}
}
