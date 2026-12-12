package store

import (
	"errors"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// TestCompanionClaimRefusalTable proves every rule of the locked Companion
// claim decision in one table: the stage map with plan admitting spec for
// every admitted stage, the empty allowlist, every assignee, the capability,
// the handle, revocation, the owner rule, and the workspace binding
// (component-companions v2 invariants 2, 3, and 5).
func TestCompanionClaimRefusalTable(t *testing.T) {
	revoked := time.Now()
	live := CompanionConnection{ID: "cmp_1", WorkspaceID: "ws", OwnerUserID: "usr_op", Capabilities: []core.Capability{core.CapabilityClaimWork},
		AllowedStages: []string{"plan", "implement", "verify", "review", "risk"}, RosterHandles: []string{"bot"}}
	subject := CompanionClaimSubject{WorkspaceID: "ws", CompanionID: "cmp_1", OwnerUserID: "usr_op", Stage: core.StageImplement}
	with := func(edit func(*CompanionConnection, *CompanionClaimSubject, *CompanionClaimState)) (CompanionClaimState, CompanionClaimSubject) {
		state := CompanionClaimState{Connection: CloneCompanionConnection(live), Found: true, OwnerEligible: true}
		s := subject
		edit(&state.Connection, &s, &state)
		return state, s
	}
	for _, c := range []struct {
		name  string
		edit  func(*CompanionConnection, *CompanionClaimSubject, *CompanionClaimState)
		admit bool
	}{
		{"spec through plan", func(_ *CompanionConnection, s *CompanionClaimSubject, _ *CompanionClaimState) {
			s.Stage = core.StageSpec
		}, true},
		{"implement", func(*CompanionConnection, *CompanionClaimSubject, *CompanionClaimState) {}, true},
		{"verify", func(_ *CompanionConnection, s *CompanionClaimSubject, _ *CompanionClaimState) {
			s.Stage = core.StageVerify
		}, true},
		{"review", func(_ *CompanionConnection, s *CompanionClaimSubject, _ *CompanionClaimState) {
			s.Stage = core.StageReview
		}, true},
		{"risk", func(_ *CompanionConnection, s *CompanionClaimSubject, _ *CompanionClaimState) {
			s.Stage = core.StageRisk
		}, true},
		{"registered handle", func(_ *CompanionConnection, s *CompanionClaimSubject, _ *CompanionClaimState) { s.AgentHandle = "bot" }, true},
		{"spec without plan", func(c *CompanionConnection, s *CompanionClaimSubject, _ *CompanionClaimState) {
			c.AllowedStages, s.Stage = []string{"implement"}, core.StageSpec
		}, false},
		{"empty allowlist", func(c *CompanionConnection, _ *CompanionClaimSubject, _ *CompanionClaimState) { c.AllowedStages = nil }, false},
		{"stage name spec is not plan", func(c *CompanionConnection, s *CompanionClaimSubject, _ *CompanionClaimState) {
			c.AllowedStages, s.Stage = []string{"spec"}, core.StageSpec
		}, false},
		{"assigned to owner", func(_ *CompanionConnection, s *CompanionClaimSubject, _ *CompanionClaimState) {
			s.Assignee = &core.TaskAssignee{UserID: "usr_op"}
		}, false},
		{"assigned to another user", func(_ *CompanionConnection, s *CompanionClaimSubject, _ *CompanionClaimState) {
			s.Assignee = &core.TaskAssignee{UserID: "usr_other"}
		}, false},
		{"no claim_work", func(c *CompanionConnection, _ *CompanionClaimSubject, _ *CompanionClaimState) {
			c.Capabilities = []core.Capability{core.CapabilityForumParticipate, core.CapabilityRequestChanges}
		}, false},
		{"unregistered handle", func(_ *CompanionConnection, s *CompanionClaimSubject, _ *CompanionClaimState) {
			s.AgentHandle = "other"
		}, false},
		{"revoked", func(c *CompanionConnection, _ *CompanionClaimSubject, _ *CompanionClaimState) { c.RevokedAt = &revoked }, false},
		{"owner not eligible", func(_ *CompanionConnection, _ *CompanionClaimSubject, st *CompanionClaimState) {
			st.OwnerEligible = false
		}, false},
		{"owner snapshot differs", func(_ *CompanionConnection, s *CompanionClaimSubject, _ *CompanionClaimState) {
			s.OwnerUserID = "usr_other"
		}, false},
		{"other workspace", func(_ *CompanionConnection, s *CompanionClaimSubject, _ *CompanionClaimState) {
			s.WorkspaceID = "other"
		}, false},
		{"missing", func(_ *CompanionConnection, _ *CompanionClaimSubject, st *CompanionClaimState) { st.Found = false }, false},
		{"other connection", func(_ *CompanionConnection, s *CompanionClaimSubject, _ *CompanionClaimState) {
			s.CompanionID = "cmp_2"
		}, false},
	} {
		state, s := with(c.edit)
		err := CompanionClaimRefusal(state, s)
		if c.admit && err != nil {
			t.Fatalf("%s: refused: %v", c.name, err)
		}
		if !c.admit && !errors.Is(err, ErrCompanionClaimRefused) {
			t.Fatalf("%s: err=%v, want ErrCompanionClaimRefused", c.name, err)
		}
	}
	for stage, name := range map[core.Stage]string{core.StageSpec: "plan", core.StageImplement: "implement", core.StageVerify: "verify", core.StageReview: "review", core.StageRisk: "risk", "plan": "", "merge": ""} {
		if got := CompanionStageName(stage); got != name {
			t.Fatalf("stage %s maps to %q, want %q", stage, got, name)
		}
	}
	if err := refuseMemoryCompanionClaim(subject); !errors.Is(err, ErrCompanionClaimRefused) {
		t.Fatalf("the plain memory store admitted a Companion claim: %v", err)
	}
}
