package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/mail"
	"strings"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

const accountUnchanged = "This request changed no account."

// errAccountNotFound answers an email address that has no account. Only the
// instance administrator reaches it, because everyone else is refused before
// the body is read.
var errAccountNotFound = core.NewRefusal(store.ErrNotFound, "account_not_found",
	"No account has this email address.", accountUnchanged,
	&core.RefusalStep{Actor: core.RefusalOperator, Text: "Check the email address and try again."})

// errAdministratorProtected keeps the instance administrator from locking the
// deployment out of its own administration.
var errAdministratorProtected = core.NewRefusal(store.ErrInstanceAdministratorProtected, "instance_administrator_protected",
	"This account is the instance administrator, and Conveyor cannot deactivate it.", accountUnchanged,
	&core.RefusalStep{Actor: core.RefusalOperator, Text: "Choose another account."})

func (s *Server) deactivateAccount(w http.ResponseWriter, r *http.Request) {
	s.changeAccountStatus(w, r, store.IdentityProvisioner.DeactivateAccount)
}

func (s *Server) reactivateAccount(w http.ResponseWriter, r *http.Request) {
	s.changeAccountStatus(w, r, store.IdentityProvisioner.ReactivateAccount)
}

// changeAccountStatus runs one account status act for the admitted
// administrator. The store checks the administrator again under its locks, so
// a caller that lost the role after admission gets the same hidden answer as
// anyone else.
func (s *Server) changeAccountStatus(w http.ResponseWriter, r *http.Request, act func(store.IdentityProvisioner, context.Context, string) (store.AccountStatusResult, error)) {
	if s.IdentityProvisioner == nil {
		http.Error(w, "account administration unavailable", http.StatusNotFound)
		return
	}
	var request struct {
		Email string `json:"email"`
	}
	if err := decodeStrictBoundedJSON(w, r, accountRouteBodyLimit, &request); err != nil {
		if errors.Is(err, errBodyTooLarge) {
			writeBodyDecodeError(w, err)
			return
		}
		writeValidationError(w, "account", errors.New("must be valid JSON with only an email field"))
		return
	}
	email := strings.ToLower(strings.TrimSpace(request.Email))
	if address, err := mail.ParseAddress(email); err != nil || address.Address != email {
		writeValidationError(w, "email", errors.New("must be a valid email address"))
		return
	}
	result, err := act(s.IdentityProvisioner, r.Context(), email)
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, result)
	case errors.Is(err, store.ErrInstanceAdministrationRequired):
		writeWorkspaceNotFound(w)
	case errors.Is(err, store.ErrNotFound):
		writeActionRefusal(w, http.StatusNotFound, errAccountNotFound)
	case errors.Is(err, store.ErrInstanceAdministratorProtected):
		writeActionRefusal(w, http.StatusConflict, errAdministratorProtected)
	default:
		writeStoreFailure(w, r, err)
	}
}
