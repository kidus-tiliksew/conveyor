package store

import (
	"context"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// The inputs of GrantWorkspaceRole that a store can refuse. The set is closed,
// so a caller can answer each one with a text of its own.
const (
	GrantInputActor      = "actor"
	GrantInputEmail      = "email"
	GrantInputRole       = "role"
	GrantInputCredential = "credential"
)

// GrantInputError refuses one input of GrantWorkspaceRole. Every other error of
// that call, apart from the sentinels it documents, is a store failure, so a
// caller must not answer it as bad input. The message is fixed and repeats no
// submitted value.
type GrantInputError struct {
	Field string
	// cause keeps the sentinel of a refused actor matchable.
	cause error
}

func (e *GrantInputError) Error() string {
	switch e.Field {
	case GrantInputActor:
		return "an actor is required"
	case GrantInputEmail:
		return "email must be a valid normalized address"
	case GrantInputRole:
		return "role must be viewer, executor, contributor, maintainer, or operator"
	case GrantInputCredential:
		return "authenticated user credential is required"
	}
	return "invalid grant input"
}

func (e *GrantInputError) Unwrap() error { return e.cause }

// ValidateGrantInput checks a grant before any store takes a lock, so every
// store refuses the same first input. It returns the normalized email and the
// credential that the grant is recorded under.
func ValidateGrantInput(ctx context.Context, email string, role core.WorkspaceRole) (string, core.AuthenticatedCredential, error) {
	var credential core.AuthenticatedCredential
	if _, err := RequireActor(ctx); err != nil {
		return "", credential, &GrantInputError{Field: GrantInputActor, cause: err}
	}
	normalized, err := normalizeIdentityEmail(email)
	if err != nil {
		return "", credential, &GrantInputError{Field: GrantInputEmail}
	}
	switch role {
	case core.WorkspaceRoleViewer, core.WorkspaceRoleExecutor, core.WorkspaceRoleContributor, core.WorkspaceRoleMaintainer, core.WorkspaceRoleOperator:
	default:
		return "", credential, &GrantInputError{Field: GrantInputRole}
	}
	credential, ok := CredentialFromContext(ctx)
	if !ok {
		return "", credential, &GrantInputError{Field: GrantInputCredential}
	}
	return normalized, credential, nil
}
