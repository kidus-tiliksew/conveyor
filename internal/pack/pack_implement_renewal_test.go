package pack

import (
	"strings"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// TestClaimRulesImplementRenewal keeps the implement role's instruction to
// stop when the agent cannot renew its claim (component-work-orders). The
// role text wraps, so the check joins its whitespace first.
func TestClaimRulesImplementRenewal(t *testing.T) {
	bundle, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	role, err := bundle.Role(core.StageImplement)
	if err != nil {
		t.Fatal(err)
	}
	const clause = "If renewal fails, stop repository work"
	if !strings.Contains(strings.Join(strings.Fields(role), " "), clause) {
		t.Fatalf("the implement role lacks the clause %q", clause)
	}
}
