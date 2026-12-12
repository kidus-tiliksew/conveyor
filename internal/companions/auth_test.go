package companions

import (
	"errors"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// TestAuthenticateAndActor proves the fail-closed token rules and that a
// handle is attributed only after the connection is shown to register it
// (component-companions invariants 3 and 5).
func TestAuthenticateAndActor(t *testing.T) {
	f := newFixture(t)
	issued := f.create(t, "Auth", store.CompanionConnectionInput{Capabilities: []core.Capability{core.CapabilityForumParticipate}})
	connection, err := Authenticate(f.opCtx, f.st, issued.BearerToken)
	if err != nil || connection.ID != issued.ID || connection.WorkspaceID != "alpha" {
		t.Fatalf("authenticated = %+v err=%v", connection, err)
	}
	for _, refused := range []string{"", "cv_pat_x", issued.BearerToken + "x"} {
		if _, err := Authenticate(f.opCtx, f.st, refused); !errors.Is(err, store.ErrCompanionUnauthorized) {
			t.Fatalf("token %q err=%v", refused, err)
		}
	}
	if _, err := f.st.ReplaceCompanionRoster(f.opCtx, "alpha", issued.ID, []store.CompanionAgentInput{{Handle: "bot", DisplayName: "Bot"}}); err != nil {
		t.Fatal(err)
	}
	actor, err := Actor(f.opCtx, f.st, connection, "bot")
	if err != nil || actor.Role != core.ActorCompanion || actor.CompanionID != issued.ID || actor.OwnerUserID != f.operator || actor.AgentHandle != "bot" || actor.Role == core.ActorUser {
		t.Fatalf("actor = %+v err=%v", actor, err)
	}
	if _, err := Actor(f.opCtx, f.st, connection, "someone-else"); !errors.Is(err, store.ErrCompanionUnauthorized) {
		t.Fatalf("an unregistered handle err=%v", err)
	}
	if _, err := f.st.RevokeCompanionConnection(f.opCtx, "alpha", issued.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := Authenticate(f.opCtx, f.st, issued.BearerToken); !errors.Is(err, store.ErrCompanionUnauthorized) {
		t.Fatalf("a revoked token err=%v", err)
	}
}
