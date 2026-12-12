package companions

import (
	"context"
	"errors"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// IsToken reports whether a presented bearer value has the Companion token
// form cv_cmp_<id>_<secret>. Only the store decides whether it is valid.
func IsToken(raw string) bool { return strings.HasPrefix(raw, store.CompanionTokenPrefix) }

// Authenticate resolves a presented Companion bearer token to its live
// connection on every request: an unknown, rotated, or revoked token, an
// inactive owner, and an owner who no longer holds operator in the
// connection's workspace are store.ErrCompanionUnauthorized, and the caller
// answers 401 and runs nothing. Any other error is a backend failure that the
// caller answers as 500 without running the handler (component-companions
// invariant 3; req-companion-connections AC-1.4, AC-2.5).
func Authenticate(ctx context.Context, companions store.CompanionStore, token string) (store.CompanionConnection, error) {
	if companions == nil || !IsToken(token) {
		return store.CompanionConnection{}, store.ErrCompanionUnauthorized
	}
	connection, err := companions.VerifyCompanionToken(ctx, token)
	if err != nil {
		return store.CompanionConnection{}, err
	}
	if !connection.Active() || connection.ID == "" || connection.WorkspaceID == "" || connection.OwnerUserID == "" {
		return store.CompanionConnection{}, store.ErrCompanionUnauthorized
	}
	return connection, nil
}

// Actor returns the typed companion actor of an authenticated connection. A
// handle is accepted only after a read shows this connection currently
// registers it; otherwise the request is refused as unauthorized and no act
// is attributed to the handle (component-companions invariant 5;
// req-accounts-and-membership AC-3.5).
func Actor(ctx context.Context, companions store.CompanionStore, connection store.CompanionConnection, handle string) (core.Actor, error) {
	handle = strings.TrimSpace(handle)
	if handle == "" {
		return core.CompanionActor(connection.ID, connection.OwnerUserID, ""), nil
	}
	agent, err := companions.GetCompanionAgent(ctx, connection.WorkspaceID, connection.ID, handle)
	if errors.Is(err, store.ErrNotFound) {
		return core.Actor{}, store.ErrCompanionUnauthorized
	}
	if err != nil {
		return core.Actor{}, err
	}
	if agent.CompanionID != connection.ID || agent.Handle != handle {
		return core.Actor{}, store.ErrCompanionUnauthorized
	}
	return core.CompanionActor(connection.ID, connection.OwnerUserID, handle), nil
}
