package core

import "testing"

func TestSystemActorConstructor(t *testing.T) {
	if got := SystemActor(); got != (Actor{ID: "conveyor", Role: ActorSystem}) || !got.Complete() {
		t.Fatalf("canonical system actor = %+v", got)
	}
	for _, subsystem := range []string{"dispatcher", "queue:job-1", "system"} {
		if got := SystemActor(subsystem); got != (Actor{ID: subsystem, Role: ActorSystem}) {
			t.Fatalf("SystemActor(%q) = %+v", subsystem, got)
		}
	}
	if got := SystemActor("  "); got.ID != SystemActorID || got.Role != ActorSystem {
		t.Fatalf("blank subsystem = %+v, want canonical identity", got)
	}
	if got := SystemActor(" dispatcher "); got.ID != "dispatcher" {
		t.Fatalf("subsystem whitespace retained: %+v", got)
	}
	for _, actor := range []Actor{{}, {ID: "conveyor"}, {Role: ActorSystem}, {ID: " ", Role: ActorSystem}} {
		if actor.Complete() {
			t.Fatalf("incomplete actor %+v reported complete", actor)
		}
	}
}

// TestCompanionActor proves the typed companion actor carries its companion,
// owning operator, and optional handle, is complete only with both IDs, and
// leaves the historical actor roles readable (req-accounts-and-membership
// REQ-3, AC-3.5; component-companions invariant 5).
func TestCompanionActor(t *testing.T) {
	actor := CompanionActor(" cmp_1 ", " usr_op ", " reviewer-bot ")
	want := Actor{ID: "companion:cmp_1", Role: ActorCompanion, CompanionID: "cmp_1", OwnerUserID: "usr_op", AgentHandle: "reviewer-bot"}
	if actor != want || !actor.Complete() {
		t.Fatalf("companion actor = %+v complete=%v, want %+v", actor, actor.Complete(), want)
	}
	if ActorCompanion != "companion" {
		t.Fatalf("companion role label = %q", ActorCompanion)
	}
	if noHandle := CompanionActor("cmp_1", "usr_op", ""); !noHandle.Complete() || noHandle.AgentHandle != "" {
		t.Fatalf("companion actor without handle = %+v", noHandle)
	}
	for _, incomplete := range []Actor{
		CompanionActor("", "usr_op", "bot"),
		CompanionActor("cmp_1", " ", "bot"),
		{ID: "companion:cmp_1", Role: ActorCompanion, OwnerUserID: "usr_op"},
		{ID: "companion:cmp_1", Role: ActorCompanion, CompanionID: "cmp_1"},
	} {
		if incomplete.Complete() {
			t.Fatalf("incomplete companion actor %+v reported complete", incomplete)
		}
	}
	// Historical roles keep their persisted labels and stay complete
	// without companion fields.
	for role, label := range map[ActorRole]string{ActorUser: "human", ActorAgent: "agent", ActorWorker: "runner", ActorSystem: "system"} {
		if string(role) != label {
			t.Fatalf("role %q persisted label = %q, want %q", role, string(role), label)
		}
		if !(Actor{ID: "x", Role: role}).Complete() {
			t.Fatalf("historical %q actor is incomplete", role)
		}
	}
}
