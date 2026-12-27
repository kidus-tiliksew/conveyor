package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"regexp"
	"strings"

	"github.com/go-chi/chi/v5"
	"gopkg.in/yaml.v3"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

var workspaceIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

const provisionedAccountDeactivatedError = "provisioned account is deactivated"

type createWorkspaceRequest struct {
	ID       string          `json:"id"`
	Name     string          `json:"name"`
	Document json.RawMessage `json:"document,omitempty"`
}

// createWorkspaceDocument is the partial policy document accepted at
// creation. Execution detail is refused before decoding (DEC-56(2)).
type createWorkspaceDocument struct {
	Workspace                 *string                 `json:"workspace,omitempty"`
	MaxBounces                *int                    `json:"max_bounces,omitempty"`
	WorkOrderQueueTimeoutText *string                 `json:"work_order_queue_timeout,omitempty"`
	Recovery                  *config.RecoveryPolicy  `json:"recovery,omitempty"`
	StageTimeouts             *map[string]string      `json:"stage_timeouts,omitempty"`
	Repos                     *[]config.Repo          `json:"repos,omitempty"`
	Review                    *config.ReviewPanel     `json:"review,omitempty"`
	Execution                 *config.ExecutionPolicy `json:"execution,omitempty"`
	Monitor                   *config.MonitorConfig   `json:"monitor,omitempty"`
	AutoCrateBranch           *bool                   `json:"auto_crate_branch,omitempty"`
}

// canCreateWorkspaces is the single workspace-creation policy. It admits
// POST /v1/workspaces through requireWorkspaceCreation and computes the
// can_create_workspaces field of /v1/me, so the two cannot disagree. It reads
// only the credential owner, never a selected workspace, query, header, or
// credential scope. It admits the active instance-administration principal
// or a workspace creator, an active account holding an operator binding in at
// least one workspace (req-accounts-and-membership AC-1.4; DEC-75(2)). The
// owner check runs first: its error is returned without consulting the
// workspace-creator check, so an ownership failure never falls through to a
// grant, and its success admits the owner even without bindings. Only after
// it refuses does AuthorizeDeployment answer for manage_workspace, which every
// backend grants only to an active account with an operator binding anywhere
// (component-http-api, component-identity-membership).
func (s *Server) canCreateWorkspaces(ctx context.Context, userID string) (bool, error) {
	if s.Memberships == nil {
		return false, nil
	}
	owner, err := s.Memberships.AuthorizeInstanceAdministration(ctx, userID)
	if err != nil || owner {
		return owner, err
	}
	return s.Memberships.AuthorizeDeployment(ctx, userID, core.CapabilityManageWorkspace)
}

// requireWorkspaceCreation admits POST /v1/workspaces for a human whose
// creation right canCreateWorkspaces confirms (DEC-75(2), DEC-75(5);
// component-http-api).
func (s *Server) requireWorkspaceCreation(next http.Handler) http.Handler {
	return s.requireHumanAdministration("authorize workspace creation", s.canCreateWorkspaces, next)
}

// requireInstanceAdministration admits only the instance-administration
// principal: the active owner of the deployment marker, presenting its own
// user credential of any scope. Account provisioning stays on this owner-only
// check and does not widen with workspace creation
// (req-accounts-and-membership AC-1.3, AC-4.3; DEC-75(2), DEC-75(5)).
func (s *Server) requireInstanceAdministration(next http.Handler) http.Handler {
	return s.requireHumanAdministration("authorize instance administration", func(ctx context.Context, userID string) (bool, error) {
		if s.Memberships == nil {
			return false, nil
		}
		return s.Memberships.AuthorizeInstanceAdministration(ctx, userID)
	}, next)
}

// requireHumanAdministration is the shared pipeline of the human
// administration mounts. Credential-class refusals keep 401 and session proof
// keeps 403. The credential and its user actor are stamped before authorize
// runs with the credential owner; an authority error answers a generic 500,
// and every refused authenticated human receives the uniform 404 before the
// handler parses a subject or writes anything (DEC-75(5); component-http-api).
func (s *Server) requireHumanAdministration(operation string, authorize func(context.Context, string) (bool, error), next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		credential, err := s.authenticateHumanCredential(w, r)
		if err != nil {
			// A failed read decides nothing about the credential, so it is a
			// server error and never a refusal.
			writeAdministrationCredentialError(w, r, err)
			return
		}
		if credential.Kind != core.CredentialUser {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if !s.requireSessionMutationProof(w, r, credential) {
			return
		}
		ctx := store.WithCredential(r.Context(), credential)
		ctx = store.WithActor(ctx, store.Actor{ID: store.UserActorID(credential.OwnerUserID), Role: core.ActorUser})
		allowed, err := authorize(ctx, credential.OwnerUserID)
		if err != nil {
			writeStoreFailure(w, r, fmt.Errorf("%s: %w", operation, err))
			return
		}
		if !allowed {
			writeWorkspaceNotFound(w)
			return
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// writeAdministrationCredentialError answers a credential that an
// administration route did not verify. These routes answer a failed check with
// the one generic error of every other store failure.
func writeAdministrationCredentialError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, core.ErrInvalidCredential) {
		writeCredentialVerificationError(w, r, err)
		return
	}
	writeStoreFailure(w, r, err)
}

// provisionIdentityUser answers the same acknowledgement for a new, an
// existing active, and an existing deactivated account. It never returns
// stored account fields, and the deactivated case is a no-op: the store
// refuses it before redeeming any invitation (DEC-75(6)).
func (s *Server) provisionIdentityUser(w http.ResponseWriter, r *http.Request) {
	if s.IdentityProvisioner == nil {
		http.Error(w, "user provisioning unavailable", http.StatusNotFound)
		return
	}
	var request struct {
		Email       string `json:"email"`
		DisplayName string `json:"display_name"`
	}
	reader, err := boundedJSONReader(w, r, accountRouteBodyLimit)
	if err != nil {
		writeBodyTooLarge(w)
		return
	}
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		writeValidationError(w, "user", errors.New("must be valid JSON with only email and display_name fields"))
		return
	}
	normalizedEmail := strings.ToLower(strings.TrimSpace(request.Email))
	address, err := mail.ParseAddress(normalizedEmail)
	if err != nil || address.Address != normalizedEmail || !strings.Contains(normalizedEmail, "@") {
		writeValidationError(w, "email", errors.New("must be a valid email address"))
		return
	}
	if strings.TrimSpace(request.DisplayName) == "" {
		writeValidationError(w, "display_name", errors.New("is required"))
		return
	}
	// An account whose invitation would lower a last operator is left as it was,
	// like a deactivated one, and the one answer tells nothing about either.
	if _, err := s.IdentityProvisioner.ProvisionIdentityUser(r.Context(), request.Email, request.DisplayName); err != nil && err.Error() != provisionedAccountDeactivatedError && !errors.Is(err, store.ErrLastWorkspaceOperator) {
		writeStoreFailure(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, provisioningAcknowledgement)
}

// provisioningAcknowledgement is the only provisioning success body.
var provisioningAcknowledgement = map[string]bool{"accepted": true}

// writeWorkspaceMembershipPage answers a workspace, member or invitation list
// with every row, or with the requested page and the total in the paging
// headers. A page is an array even when it holds no row. A list without limit
// keeps its order and its bytes (DEC-197(4); component-http-api).
func writeWorkspaceMembershipPage[T any](w http.ResponseWriter, page listPage, items []T) {
	total := len(items)
	if page.Paged {
		start := min(page.Offset, total)
		n := min(page.Limit, total-start)
		items = items[start : start+n]
		if items == nil {
			items = []T{}
		}
	}
	page.writeHeaders(w, total)
	writeJSON(w, http.StatusOK, items)
}

// listWorkspaces reads the page only after the checks that hide a workspace,
// so a bad page never changes a hidden answer (DEC-197(5);
// component-http-api).
func (s *Server) listWorkspaces(w http.ResponseWriter, r *http.Request) {
	if s.Workspaces == nil {
		page, ok := readListPage(w, r, 0)
		if !ok {
			return
		}
		items := []core.Workspace{}
		if s.Workspace != "" {
			items = append(items, core.Workspace{ID: s.Workspace, Name: s.Workspace, ConfigVersion: 1})
		}
		writeWorkspaceMembershipPage(w, page, items)
		return
	}
	if s.Memberships == nil {
		writeWorkspaceNotFound(w)
		return
	}
	credential, ok := store.CredentialFromContext(r.Context())
	if !ok {
		writeWorkspaceNotFound(w)
		return
	}
	page, ok := readListPage(w, r, 0)
	if !ok {
		return
	}
	items, err := s.Memberships.ListWorkspacesForUser(r.Context(), credential.OwnerUserID)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	writeWorkspaceMembershipPage(w, page, items)
}

func (s *Server) listWorkspaceMembers(w http.ResponseWriter, r *http.Request) {
	page, ok := readListPage(w, r, 0)
	if !ok {
		return
	}
	if s.Memberships == nil {
		writeWorkspaceMembershipPage(w, page, []core.WorkspaceMembership{})
		return
	}
	credential, _ := store.CredentialFromContext(r.Context())
	workspaceID, _ := store.WorkspaceFromContext(r.Context())
	items, err := s.Memberships.ListWorkspaceMembers(r.Context(), credential.OwnerUserID, workspaceID)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	writeWorkspaceMembershipPage(w, page, items)
}

// listWorkspaceInvitations reads the pending invitations of the resolved
// workspace behind the named manage-membership capability. Invitation rows exist
// only while unredeemed, so the response says nothing about whether any address
// has an account (REQ-1/AC-1.3, REQ-3/AC-3.2).
func (s *Server) listWorkspaceInvitations(w http.ResponseWriter, r *http.Request) {
	page, ok := readListPage(w, r, 0)
	if !ok {
		return
	}
	if s.Memberships == nil {
		writeWorkspaceMembershipPage(w, page, []core.WorkspaceInvitation{})
		return
	}
	workspaceID, _ := store.WorkspaceFromContext(r.Context())
	items, err := s.Memberships.ListWorkspaceInvitations(r.Context(), workspaceID)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	if items == nil {
		items = []core.WorkspaceInvitation{}
	}
	writeWorkspaceMembershipPage(w, page, items)
}

func (s *Server) grantWorkspaceMembership(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Email string             `json:"email"`
		Role  core.WorkspaceRole `json:"role"`
	}
	reader, err := boundedJSONReader(w, r, accountRouteBodyLimit)
	if err != nil {
		writeBodyTooLarge(w)
		return
	}
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		writeValidationError(w, "membership", err)
		return
	}
	workspaceID, _ := store.WorkspaceFromContext(r.Context())
	result, err := s.Memberships.GrantWorkspaceRole(r.Context(), request.Email, workspaceID, request.Role)
	if err != nil {
		if field, message, refused := grantInputRefusal(err); refused {
			writeValidationError(w, field, errors.New(message))
			return
		}
		writeMembershipError(w, r, err)
		return
	}
	// Only an invitation receives a sign-in link. A grant to an existing
	// active account reports the binding without sign_in_url or delivery and
	// issues nothing; an operator sends an existing member a link with the
	// recovery route (component-identity-membership).
	if result.Invitation && s.InvitationSessions != nil {
		delivery, err := s.issueAndDeliverSignInLink(r, workspaceID, result.Email, store.SignInLinkInvitation)
		if err != nil {
			// The invitation is stored and stays pending. The operator sends
			// the link again with a resend.
			writeSignInLinkError(w, r, err)
			return
		}
		result.SignInURL, result.Delivery = delivery.SignInURL, delivery.Delivery
	}
	writeJSON(w, http.StatusCreated, result)
}

func (s *Server) revokeWorkspaceMembership(w http.ResponseWriter, r *http.Request) {
	workspaceID, _ := store.WorkspaceFromContext(r.Context())
	if err := s.Memberships.RevokeWorkspaceRole(r.Context(), chi.URLParam(r, "user_id"), workspaceID); err != nil {
		writeMembershipError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// grantInputRefusal returns the field and the fixed message of a grant input
// that the store refused. An unknown field is not an input the caller can
// correct, so it stays a failure.
func grantInputRefusal(err error) (field, message string, refused bool) {
	var input *store.GrantInputError
	if !errors.As(err, &input) {
		return "", "", false
	}
	switch input.Field {
	case store.GrantInputActor:
		return input.Field, "an actor is required", true
	case store.GrantInputEmail:
		return input.Field, "email must be a valid normalized address", true
	case store.GrantInputRole:
		return input.Field, "role must be viewer, executor, contributor, maintainer, or operator", true
	case store.GrantInputCredential:
		return input.Field, "authenticated user credential is required", true
	}
	return "", "", false
}

// writeMembershipError answers an error of a role change or removal: the sole
// operator keeps the role, a missing workspace or member gets the one hidden
// answer, and anything else is a store failure.
func writeMembershipError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, store.ErrLastWorkspaceOperator):
		writeJSON(w, http.StatusConflict, map[string]string{
			"error":   "last_workspace_operator",
			"message": "cannot demote the sole workspace operator; grant another operator first",
		})
	case errors.Is(err, store.ErrNotFound):
		writeWorkspaceNotFound(w)
	default:
		writeStoreFailure(w, r, err)
	}
}

func (s *Server) revokeWorkspaceInvitation(w http.ResponseWriter, r *http.Request) {
	workspaceID, _ := store.WorkspaceFromContext(r.Context())
	if err := s.Memberships.RevokeWorkspaceInvitation(r.Context(), chiURLParamEmail(r), workspaceID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeWorkspaceNotFound(w)
			return
		}
		writeStoreFailure(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) getWorkspaceRecord(w http.ResponseWriter, r *http.Request) {
	id, _ := store.WorkspaceFromContext(r.Context())
	if s.Workspaces == nil {
		writeJSON(w, http.StatusOK, core.Workspace{ID: id, Name: id, ConfigVersion: 1})
		return
	}
	item, err := s.Workspaces.GetWorkspace(r.Context(), id)
	if err != nil {
		writeWorkspaceReadError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

// writeWorkspaceReadError answers a failed read of one workspace record. Only a
// missing workspace gets the hidden answer, so an outage never reads as one.
func writeWorkspaceReadError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, store.ErrNotFound) {
		writeWorkspaceNotFound(w)
		return
	}
	writeStoreFailure(w, r, err)
}

func (s *Server) createWorkspace(w http.ResponseWriter, r *http.Request) {
	if s.Workspaces == nil || s.Deployment == nil {
		http.Error(w, "workspace creation unavailable", http.StatusNotFound)
		return
	}
	body, readErr := readBoundedBody(w, r, workspaceDocumentBodyLimit)
	if errors.Is(readErr, errBodyTooLarge) {
		writeBodyTooLarge(w)
		return
	}
	if readErr != nil {
		writeValidationError(w, "workspace", bodyReadCause(readErr))
		return
	}
	// Creation refuses client-local execution detail exactly as the
	// configuration PUT does, before decoding, queue registration, or
	// persistence (DEC-56(2); component-http-api).
	var raw any
	if err := json.Unmarshal(body, &raw); err != nil {
		writeValidationError(w, "workspace", err)
		return
	}
	if field := forbiddenExecutionField(raw); field != "" {
		writeValidationError(w, field, fmt.Errorf("%s is retired execution detail and must not be supplied", field))
		return
	}
	// auto_crate_branch must be true or false wherever the decoder would
	// read it, in every key spelling and repeat, before any decode or
	// persistence, so a null can never become omission (req-crates AC-7.5;
	// component-runtime invariant 18).
	if invalidAutoCrateBranchIn(body) {
		writeValidationError(w, "auto_crate_branch", errors.New("auto_crate_branch must be true or false"))
		return
	}
	var request createWorkspaceRequest
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		writeValidationError(w, "workspace", err)
		return
	}
	request.ID, request.Name = strings.TrimSpace(request.ID), strings.TrimSpace(request.Name)
	if !workspaceIDPattern.MatchString(request.ID) {
		writeValidationError(w, "id", errors.New("id must be a lowercase slug of 1-63 letters, digits, or hyphens"))
		return
	}
	if request.Name == "" || len(request.Name) > 200 {
		writeValidationError(w, "name", errors.New("name is required and must be at most 200 characters"))
		return
	}
	base := *s.Deployment
	base.Workspace = request.ID
	// The candidate starts from the deployment's policy projection, so even
	// a legacy deployment value contributes no execution detail.
	document := base.PolicyDocument()
	document.Workspace = request.ID
	if len(request.Document) != 0 && string(request.Document) != "null" {
		var partial createWorkspaceDocument
		partialDecoder := json.NewDecoder(bytes.NewReader(request.Document))
		partialDecoder.DisallowUnknownFields()
		if decodeErr := partialDecoder.Decode(&partial); decodeErr != nil {
			writeValidationError(w, "document", decodeErr)
			return
		}
		if partial.Workspace != nil && *partial.Workspace != "" && *partial.Workspace != request.ID {
			writeValidationError(w, "document.workspace", errors.New("document workspace must match id"))
			return
		}
		if partial.MaxBounces != nil {
			document.MaxBounces = *partial.MaxBounces
		}
		if partial.WorkOrderQueueTimeoutText != nil {
			document.WorkOrderQueueTimeoutText = *partial.WorkOrderQueueTimeoutText
		}
		if partial.Recovery != nil {
			document.Recovery = *partial.Recovery
		}
		if partial.StageTimeouts != nil {
			for stage, timeout := range *partial.StageTimeouts {
				document.StageTimeouts[stage] = timeout
			}
		}
		if partial.Repos != nil {
			document.Repos = *partial.Repos
		}
		if partial.Review != nil {
			if len(partial.Review.Seats) == 0 {
				writeValidationError(w, "review", errors.New("review.seats must contain at least one seat"))
				return
			}
			document.Review = *partial.Review
		}
		if partial.Execution != nil {
			document.Execution = *partial.Execution
		}
		if partial.Monitor != nil {
			document.Monitor = *partial.Monitor
		}
		if partial.AutoCrateBranch != nil {
			document.AutoCrateBranch = *partial.AutoCrateBranch
		}
	}
	data, marshalErr := yaml.Marshal(document)
	if marshalErr != nil {
		writeValidationError(w, "document", marshalErr)
		return
	}
	next, err := config.ParseWorkspaceDocument(data, &base, "workspace creation")
	if err != nil {
		writeValidationError(w, validationField(err), err)
		return
	}
	if s.EnsureWorkspaceQueues != nil {
		if err := s.EnsureWorkspaceQueues(request.ID, next); err != nil {
			writeStoreFailure(w, r, err)
			return
		}
	}
	created, err := s.Workspaces.CreateWorkspace(r.Context(), request.ID, request.Name, next)
	if errors.Is(err, store.ErrWorkspaceConflict) {
		// One answer for an ID or normalized-name collision for every admitted
		// creator; it names neither field nor the hidden workspace
		// (req-accounts-and-membership AC-1.5; DEC-75(7)).
		writeJSON(w, http.StatusConflict, map[string]any{"error": "workspace_conflict", "message": "workspace could not be created"})
		return
	}
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) resolveWorkspaceContext(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pathID := strings.TrimSpace(chi.URLParam(r, "workspace_id"))
		queryID := strings.TrimSpace(r.URL.Query().Get("workspace_id"))
		headerID := strings.TrimSpace(r.Header.Get("X-Workspace-ID"))
		if queryID != "" && headerID != "" && queryID != headerID {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "workspace_conflict", "message": "workspace query and header disagree"})
			return
		}
		if pathID != "" && ((queryID != "" && queryID != pathID) || (headerID != "" && headerID != pathID)) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "workspace_conflict", "message": "path workspace conflicts with supplied context"})
			return
		}
		explicit := pathID
		if explicit == "" {
			explicit = queryID
			if explicit == "" {
				explicit = headerID
			}
		}
		// A request that names its workspace checks that one binding through
		// the request's role memo, so the capability check that follows reads
		// no row again. Unknown and non-member workspaces stay one 404.
		ctx := store.WithWorkspaceRoleMemo(r.Context())
		var items []core.Workspace
		if s.Workspaces != nil {
			if s.Memberships == nil {
				writeWorkspaceNotFound(w)
				return
			}
			credential, ok := store.CredentialFromContext(ctx)
			if !ok {
				writeWorkspaceNotFound(w)
				return
			}
			if explicit != "" {
				member, err := s.Memberships.AuthorizeWorkspace(ctx, credential.OwnerUserID, explicit, core.CapabilityViewWorkspace)
				if err != nil {
					writeStoreFailure(w, r, err)
					return
				}
				if !member {
					writeWorkspaceNotFound(w)
					return
				}
				next.ServeHTTP(w, r.WithContext(store.WithWorkspace(ctx, explicit)))
				return
			}
			var err error
			items, err = s.Memberships.ListWorkspacesForUser(ctx, credential.OwnerUserID)
			if err != nil {
				writeStoreFailure(w, r, err)
				return
			}
		} else {
			fallback := s.Workspace
			if fallback == "" && s.Deployment != nil {
				fallback = s.Deployment.Workspace
			}
			if fallback == "" {
				fallback = "test"
			}
			items = []core.Workspace{{ID: fallback, Name: fallback}}
		}
		if explicit == "" {
			switch len(items) {
			case 0:
				writeJSON(w, http.StatusConflict, map[string]string{"error": "workspace_unavailable", "message": "create a workspace first"})
				return
			case 1:
				explicit = items[0].ID
			default:
				writeJSON(w, http.StatusConflict, map[string]string{"error": "workspace_required", "message": "explicit workspace context is required"})
				return
			}
		}
		found := false
		for _, item := range items {
			if item.ID == explicit {
				found = true
				break
			}
		}
		if !found {
			writeWorkspaceNotFound(w)
			return
		}
		next.ServeHTTP(w, r.WithContext(store.WithWorkspace(ctx, explicit)))
	})
}
