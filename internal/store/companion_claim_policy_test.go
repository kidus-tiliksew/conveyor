package store

import (
	"encoding/json"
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
		{"assigned to self", func(_ *CompanionConnection, s *CompanionClaimSubject, _ *CompanionClaimState) {
			s.Assignee = &core.TaskAssignee{CompanionID: "cmp_1", Name: "self"}
		}, true},
		{"assigned to self outside stages", func(c *CompanionConnection, s *CompanionClaimSubject, _ *CompanionClaimState) {
			c.AllowedStages, s.Assignee = []string{"review"}, &core.TaskAssignee{CompanionID: "cmp_1"}
		}, false},
		{"assigned to self while revoked", func(c *CompanionConnection, s *CompanionClaimSubject, _ *CompanionClaimState) {
			c.RevokedAt, s.Assignee = &revoked, &core.TaskAssignee{CompanionID: "cmp_1"}
		}, false},
		{"assigned to self with owner lost", func(_ *CompanionConnection, s *CompanionClaimSubject, st *CompanionClaimState) {
			st.OwnerEligible, s.Assignee = false, &core.TaskAssignee{CompanionID: "cmp_1"}
		}, false},
		{"assigned to another connection of the same owner", func(_ *CompanionConnection, s *CompanionClaimSubject, _ *CompanionClaimState) {
			s.Assignee = &core.TaskAssignee{CompanionID: "cmp_2", CompanionStages: []string{"implement"}}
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

// TestMemberClaimRefusalTable proves the member side of the assignment rule
// (component-work-orders invariant 10; component-companions invariant 2): a
// member assignee admits only itself, and a connection assignee refuses
// every member, its owner included, only at a stage in its allowed_stages.
func TestMemberClaimRefusalTable(t *testing.T) {
	connection := &core.TaskAssignee{CompanionID: "cmp_1", Name: "bot", CompanionStages: []string{"implement", "plan"}}
	unavailable := &core.TaskAssignee{CompanionID: "cmp_1", CompanionStages: []string{"implement"}, CompanionUnavailable: CompanionUnavailableOwner}
	for _, c := range []struct {
		name     string
		assignee *core.TaskAssignee
		user     string
		stage    core.Stage
		refusal  string
	}{
		{"unassigned", nil, "usr_a", core.StageImplement, ""},
		{"own member assignment", &core.TaskAssignee{UserID: "usr_a"}, "usr_a", core.StageImplement, ""},
		{"other member assignment", &core.TaskAssignee{UserID: "usr_a"}, "usr_b", core.StageReview, "task t1 is assigned to usr_a; only that assignee may claim its work orders"},
		{"member assignment without caller", &core.TaskAssignee{UserID: "usr_a"}, "", core.StageImplement, "task t1 is assigned to usr_a; only that assignee may claim its work orders"},
		{"connection inside stages", connection, "usr_owner", core.StageImplement, "task t1 is assigned to cmp_1; only that assignee may claim its work orders"},
		{"connection plan covers spec", connection, "usr_a", core.StageSpec, "task t1 is assigned to cmp_1; only that assignee may claim its work orders"},
		{"connection outside stages", connection, "usr_owner", core.StageReview, ""},
		{"connection with owner lost still reserves", unavailable, "usr_a", core.StageImplement, "task t1 is assigned to cmp_1; only that assignee may claim its work orders"},
		{"connection without stages", &core.TaskAssignee{CompanionID: "cmp_1"}, "usr_a", core.StageImplement, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := MemberClaimRefusal("t1", c.assignee, c.user, c.stage)
			got := ""
			if err != nil {
				got = err.Error()
			}
			if got != c.refusal {
				t.Fatalf("refusal = %q, want %q", got, c.refusal)
			}
			if reserved := AssigneeReservedFor(c.assignee, "", c.user, c.stage); reserved != (c.refusal != "") {
				t.Fatalf("AssigneeReservedFor = %v, want %v", reserved, c.refusal != "")
			}
		})
	}
	if AssigneeReservedFor(connection, "cmp_1", "", core.StageReview) {
		t.Fatal("a connection's own assignment is reserved away from it")
	}
	if !AssigneeReservedFor(connection, "cmp_2", "", core.StageImplement) || !AssigneeReservedFor(&core.TaskAssignee{UserID: "usr_owner"}, "cmp_1", "", core.StageImplement) {
		t.Fatal("another identity's assignment admits a connection")
	}
}

// TestAssigneeTargetAndPayload proves the input normalization, the
// connection assignability rule, and the exact event payload keys
// (component-task-lifecycle invariant 26; component-companions invariant 10).
func TestAssigneeTargetAndPayload(t *testing.T) {
	if target, err := NormalizeAssigneeTarget(" ", " "); err != nil || target != nil {
		t.Fatalf("clear = %+v, %v", target, err)
	}
	if _, err := NormalizeAssigneeTarget("usr_a", "cmp_1"); !errors.Is(err, ErrAssigneeAmbiguous) {
		t.Fatalf("both = %v", err)
	}
	if target, _ := NormalizeAssigneeTarget("", " cmp_1 "); target == nil || target.CompanionID != "cmp_1" || target.UserID != "" {
		t.Fatalf("connection = %+v", target)
	}
	revoked := time.Now()
	live := CompanionConnection{ID: "cmp_1", WorkspaceID: "ws", Name: "bot", Capabilities: []core.Capability{core.CapabilityClaimWork}}
	for _, c := range []struct {
		name  string
		edit  func(*CompanionConnection) bool
		want  error
		other string
	}{
		{"active claim_work holder", func(*CompanionConnection) bool { return true }, nil, ""},
		{"missing", func(*CompanionConnection) bool { return false }, ErrAssigneeCompanionNotFound, ""},
		{"foreign", func(c *CompanionConnection) bool { c.WorkspaceID = "other"; return true }, ErrAssigneeCompanionNotFound, ""},
		{"revoked", func(c *CompanionConnection) bool { c.RevokedAt = &revoked; return true }, ErrAssigneeCompanionRevoked, ""},
		{"no claim_work", func(c *CompanionConnection) bool {
			c.Capabilities = []core.Capability{core.CapabilityForumParticipate}
			return true
		}, ErrAssigneeLacksCapability, ""},
	} {
		connection := CloneCompanionConnection(live)
		found := c.edit(&connection)
		err := CompanionAssigneeRefusal(connection, found, "ws", "cmp_1")
		if (c.want == nil) != (err == nil) || (c.want != nil && !errors.Is(err, c.want)) {
			t.Fatalf("%s: refusal = %v, want %v", c.name, err, c.want)
		}
	}
	for _, c := range []struct {
		target *core.TaskAssignee
		kind   string
		keys   map[string]any
	}{
		{nil, "task.assignee.cleared", map[string]any{"assignee_user_id": ""}},
		{&core.TaskAssignee{UserID: "usr_a", Email: "a@example.test", DisplayName: "A"}, "task.assignee.set", map[string]any{"assignee_user_id": "usr_a"}},
		{&core.TaskAssignee{CompanionID: "cmp_1"}, "task.assignee.set", map[string]any{"assignee_companion_id": "cmp_1", "assignee_companion_name": "bot"}},
	} {
		kind, payload := AssignmentEventPayload(c.target, "bot")
		if kind != c.kind || len(payload) != len(c.keys) {
			t.Fatalf("payload of %+v = %s %v", c.target, kind, payload)
		}
		for key, value := range c.keys {
			if payload[key] != value {
				t.Fatalf("payload of %+v = %v", c.target, payload)
			}
		}
	}
	assignee := &core.TaskAssignee{CompanionID: "cmp_1"}
	stages := []string{"implement"}
	CompanionAssigneeFacts(assignee, CompanionConnection{ID: "cmp_1", Name: "bot", AllowedStages: stages, Capabilities: []core.Capability{core.CapabilityClaimWork}}, true, false)
	stages[0] = "review"
	if assignee.Name != "bot" || assignee.CompanionStages[0] != "implement" || assignee.CompanionUnavailable != CompanionUnavailableOwner {
		t.Fatalf("facts = %+v", assignee)
	}
	CompanionAssigneeFacts(assignee, CompanionConnection{}, false, true)
	if assignee.CompanionID != "cmp_1" || assignee.CompanionUnavailable != CompanionUnavailableMissing {
		t.Fatalf("missing connection facts = %+v", assignee)
	}
}

// TestTaskAssigneeJSONArms proves the two wire arms of an assignee: a member
// carries user_id, email, and display_name, a connection carries only
// companion_id and name, and no live read fact reaches JSON
// (component-task-lifecycle invariant 26).
func TestTaskAssigneeJSONArms(t *testing.T) {
	for _, c := range []struct {
		assignee core.TaskAssignee
		want     string
	}{
		{core.TaskAssignee{UserID: "usr_a", Email: "a@example.test", DisplayName: "A"}, `{"user_id":"usr_a","email":"a@example.test","display_name":"A"}`},
		{core.TaskAssignee{CompanionID: "cmp_1", Name: "bot", CompanionStages: []string{"implement"}, CompanionUnavailable: CompanionUnavailableRevoked}, `{"companion_id":"cmp_1","name":"bot"}`},
	} {
		raw, err := json.Marshal(c.assignee)
		if err != nil || string(raw) != c.want {
			t.Fatalf("json = %s, %v; want %s", raw, err, c.want)
		}
	}
	a := &core.TaskAssignee{CompanionID: "cmp_1", CompanionStages: []string{"implement"}}
	clone := a.Clone()
	clone.CompanionStages[0] = "review"
	if a.CompanionStages[0] != "implement" || !a.SameIdentity(clone) || a.SameIdentity(&core.TaskAssignee{UserID: "cmp_1"}) || a.AssigneeID() != "cmp_1" {
		t.Fatalf("clone or identity = %+v %+v", a, clone)
	}
}
