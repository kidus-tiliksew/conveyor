package core

import (
	"errors"
	"strings"
)

// SystemActorID is the canonical identity of background work that no
// credential initiates (component-persistence, Actor context).
const SystemActorID = "conveyor"

// ErrMissingActor reports an event write whose context carries no complete
// typed actor. Every recorded event names its actor explicitly
// (req-accounts-and-membership REQ-3); no writer substitutes a default.
var ErrMissingActor = errors.New("event actor is required")

// CompanionActorIDPrefix opens the ID of every companion actor:
// companion:<companion id>.
const CompanionActorIDPrefix = "companion:"

// Actor is the typed identity recorded on every event: a user, agent,
// worker, companion, or system actor (req-accounts-and-membership REQ-3).
// Only a companion actor carries CompanionID, OwnerUserID, and AgentHandle
// (req-accounts-and-membership AC-3.5).
type Actor struct {
	ID          string
	Role        ActorRole
	CompanionID string `json:"companion_id,omitempty"`
	OwnerUserID string `json:"owner_user_id,omitempty"`
	AgentHandle string `json:"agent_handle,omitempty"`
}

// Complete reports whether the actor names both an identity and a role. A
// companion actor must also name its companion and its owning operator.
func (a Actor) Complete() bool {
	if strings.TrimSpace(a.ID) == "" || strings.TrimSpace(string(a.Role)) == "" {
		return false
	}
	if a.Role == ActorCompanion {
		return strings.TrimSpace(a.CompanionID) != "" && strings.TrimSpace(a.OwnerUserID) != ""
	}
	return true
}

// CompanionActor returns the typed companion actor of a Companion connection
// credential: the connection's ID, its owning operator's user ID, and an
// optional agent handle. The constructor checks no roster: the caller must
// pass a handle only after it verified that this connection currently
// registers it (component-companions invariant 5). Blank IDs yield an
// incomplete actor, which every event writer refuses.
func CompanionActor(companionID, ownerUserID, agentHandle string) Actor {
	companionID = strings.TrimSpace(companionID)
	actor := Actor{Role: ActorCompanion, CompanionID: companionID, OwnerUserID: strings.TrimSpace(ownerUserID), AgentHandle: strings.TrimSpace(agentHandle)}
	if companionID != "" {
		actor.ID = CompanionActorIDPrefix + companionID
	}
	return actor
}

// SystemActor returns an explicit system actor. Without an argument it is the
// canonical conveyor identity; a nonblank internal subsystem ID such as
// "dispatcher" or "queue:<job-id>" replaces that identity and keeps the
// system role. Background work binds it where the work starts, never as a
// default inside a store method or request middleware.
func SystemActor(subsystem ...string) Actor {
	id := SystemActorID
	if len(subsystem) > 0 {
		if value := strings.TrimSpace(subsystem[0]); value != "" {
			id = value
		}
	}
	return Actor{ID: id, Role: ActorSystem}
}
