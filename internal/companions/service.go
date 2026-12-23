package companions

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// Refusals the service adds to the store's sentinels. The HTTP adapter maps
// each to its wire code (approved plan, Wire contract).
var (
	// ErrRevoked is a change to a revoked connection: 409 companion_revoked.
	ErrRevoked = errors.New("companion connection is revoked")
	// ErrNotFound is a missing connection in an authorized workspace: 404
	// companion_not_found.
	ErrNotFound = errors.New("companion connection not found")
)

// FieldError is a 422 validation_failed refusal naming one request field
// with a plain explanation. It never holds a submitted value. Code names a
// cause that a client can branch on, and is empty for every other refusal
// (DEC-255).
type FieldError struct {
	Field   string
	Message string
	Code    string
}

func (e *FieldError) Error() string {
	return "companion request is invalid: " + e.Field + ": " + e.Message
}

// Is lets errors.Is match the store's validation sentinel.
func (e *FieldError) Is(target error) bool { return target == store.ErrCompanionValidation }

func fieldError(field string, err error) error {
	message := strings.TrimPrefix(err.Error(), store.ErrCompanionValidation.Error()+": ")
	if message == err.Error() || message == "" {
		message = "the value is not valid"
	}
	return &FieldError{Field: field, Message: message}
}

// SigningKeyMessage is the explanation of a refused webhook secret while the
// process key is not configured (component-companions invariant 4).
const SigningKeyMessage = "webhook signing encryption is not configured"

// Connection is the C record of the wire contract: no token, salt, hash,
// ciphertext, or signing secret.
type Connection struct {
	ID                     string   `json:"id"`
	WorkspaceID            string   `json:"workspace_id"`
	Name                   string   `json:"name"`
	Status                 string   `json:"status"`
	OwnerUserID            string   `json:"owner_user_id"`
	OwnerDisplayName       string   `json:"owner_display_name"`
	Capabilities           []string `json:"capabilities"`
	AllowedStages          []string `json:"allowed_stages"`
	SubscribedEventTypes   []string `json:"subscribed_event_types"`
	WebhookURL             *string  `json:"webhook_url"`
	WebhookConfigured      bool     `json:"webhook_configured"`
	LastDeliveryHTTPStatus *int     `json:"last_delivery_http_status"`
	LastDeliveryErrorClass *string  `json:"last_delivery_error_class"`
	LastDeliveryAt         *string  `json:"last_delivery_at"`
	LastDeliveryID         *string  `json:"last_delivery_id"`
	RevokedAt              *string  `json:"revoked_at"`
	CreatedAt              string   `json:"created_at"`
	UpdatedAt              string   `json:"updated_at"`
	Agents                 []Agent  `json:"agents"`
}

// Agent is the A record of the wire contract.
type Agent struct {
	CompanionID   string `json:"companion_id"`
	CompanionName string `json:"companion_name"`
	Handle        string `json:"handle"`
	DisplayName   string `json:"display_name"`
	RoleSummary   string `json:"role_summary"`
	IsAdmin       bool   `json:"is_admin"`
}

// Issued is a connection with the secrets one response returns once.
type Issued struct {
	Connection    Connection
	BearerToken   string
	WebhookSecret string
}

// Members reads a workspace's members for owner display names. The store's
// MembershipStore satisfies it.
type Members interface {
	ListWorkspaceMembers(ctx context.Context, requesterUserID, workspaceID string) ([]core.WorkspaceMembership, error)
}

// Service runs the Companion REST operations over the store. Every read
// propagates query, scan, and iteration errors and returns no partial
// result.
type Service struct {
	Store   store.CompanionStore
	Members Members
}

func timeText(at time.Time) string { return at.UTC().Format(time.RFC3339Nano) }

// AgentOf converts a stored roster entry.
func AgentOf(agent store.CompanionAgent) Agent {
	return Agent{CompanionID: agent.CompanionID, CompanionName: agent.CompanionName, Handle: agent.Handle, DisplayName: agent.DisplayName, RoleSummary: agent.RoleSummary, IsAdmin: agent.IsAdmin}
}

// AgentsOf converts a roster, always to a non-nil slice.
func AgentsOf(agents []store.CompanionAgent) []Agent {
	out := make([]Agent, 0, len(agents))
	for _, agent := range agents {
		out = append(out, AgentOf(agent))
	}
	return out
}

func connectionOf(connection store.CompanionConnection, ownerName string, agents []Agent) Connection {
	out := Connection{
		ID: connection.ID, WorkspaceID: connection.WorkspaceID, Name: connection.Name, Status: "active",
		OwnerUserID: connection.OwnerUserID, OwnerDisplayName: ownerName,
		Capabilities: []string{}, AllowedStages: append([]string{}, connection.AllowedStages...), SubscribedEventTypes: append([]string{}, connection.SubscribedEventTypes...),
		WebhookConfigured: connection.WebhookConfigured, CreatedAt: timeText(connection.CreatedAt), UpdatedAt: timeText(connection.UpdatedAt), Agents: []Agent{},
	}
	for _, capability := range connection.Capabilities {
		out.Capabilities = append(out.Capabilities, string(capability))
	}
	if connection.WebhookURL != "" {
		webhookURL := connection.WebhookURL
		out.WebhookURL = &webhookURL
	}
	if delivery := connection.LastDelivery; delivery != nil {
		at, id := timeText(delivery.At), delivery.DeliveryID
		out.LastDeliveryAt, out.LastDeliveryID = &at, &id
		if delivery.HTTPStatus != 0 {
			status := delivery.HTTPStatus
			out.LastDeliveryHTTPStatus = &status
		}
		if delivery.ErrorClass != "" {
			class := delivery.ErrorClass
			out.LastDeliveryErrorClass = &class
		}
	}
	if connection.RevokedAt != nil {
		at := timeText(*connection.RevokedAt)
		out.Status, out.RevokedAt = "revoked", &at
		return out
	}
	// Each nested agent carries the enclosing record's name, so one answer
	// never shows two names for one connection.
	for _, agent := range agents {
		agent.CompanionName = connection.Name
		out.Agents = append(out.Agents, agent)
	}
	return out
}

// ownerNames maps each member's user ID to its display name.
func (s *Service) ownerNames(ctx context.Context, requesterUserID, workspaceID string) (map[string]string, error) {
	names := map[string]string{}
	if s.Members == nil {
		return names, nil
	}
	members, err := s.Members.ListWorkspaceMembers(ctx, requesterUserID, workspaceID)
	if err != nil {
		return nil, err
	}
	for _, member := range members {
		names[member.UserID] = member.DisplayName
	}
	return names, nil
}

// agentsByConnection groups the workspace's active roster by connection.
func (s *Service) agentsByConnection(ctx context.Context, workspaceID string) (map[string][]Agent, error) {
	agents, err := s.Store.ListCompanionAgents(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	grouped := map[string][]Agent{}
	for _, agent := range agents {
		grouped[agent.CompanionID] = append(grouped[agent.CompanionID], AgentOf(agent))
	}
	return grouped, nil
}

// List returns every connection of the workspace, revoked ones included.
func (s *Service) List(ctx context.Context, requesterUserID, workspaceID string) ([]Connection, error) {
	connections, err := s.Store.ListCompanionConnections(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	names, err := s.ownerNames(ctx, requesterUserID, workspaceID)
	if err != nil {
		return nil, err
	}
	agents, err := s.agentsByConnection(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	out := make([]Connection, 0, len(connections))
	for _, connection := range connections {
		out = append(out, connectionOf(connection, names[connection.OwnerUserID], agents[connection.ID]))
	}
	return out, nil
}

// projection is what an answer needs beyond the store's write result: the
// workspace's owner display names and its active roster. A mutation reads it
// before its write (preflight), so every answer is built without a read after
// the write: a failed read refuses the request before anything is written or
// minted, and an issued token or signing secret is never lost to a later
// read. The writes these answers follow change neither member names nor the
// roster, so the preflight and the committed record describe one state.
type projection struct {
	names  map[string]string
	agents map[string][]Agent
}

// project reads the projection. A query, scan, or iteration error is
// returned with no partial projection.
func (s *Service) project(ctx context.Context, requesterUserID, workspaceID string) (projection, error) {
	names, err := s.ownerNames(ctx, requesterUserID, workspaceID)
	if err != nil {
		return projection{}, err
	}
	agents, err := s.agentsByConnection(ctx, workspaceID)
	if err != nil {
		return projection{}, err
	}
	return projection{names: names, agents: agents}, nil
}

// record builds the complete C record of a committed connection.
func (p projection) record(connection store.CompanionConnection) Connection {
	return connectionOf(connection, p.names[connection.OwnerUserID], p.agents[connection.ID])
}

// issued builds the answer of a committed write from its result and the
// preflight projection; it reads nothing.
func (p projection) issued(issued store.IssuedCompanionConnection) Issued {
	return Issued{Connection: p.record(issued.CompanionConnection), BearerToken: issued.BearerToken, WebhookSecret: issued.WebhookSecret}
}

// CreateInput is a validated create request.
type CreateInput struct {
	Name                 string
	Capabilities         []string
	AllowedStages        []string
	SubscribedEventTypes []string
	WebhookURL           string
}

func capabilitiesOf(values []string) []core.Capability {
	out := make([]core.Capability, 0, len(values))
	for _, value := range values {
		out = append(out, core.Capability(value))
	}
	return out
}

// validateFields checks each present field with the store's own validators
// first, so a refusal names its field before any write
// (component-companions invariant 9).
func validateFields(name *string, capabilities, stages, eventTypes *[]string, webhookURL *string) error {
	if name != nil {
		if _, err := store.NormalizeCompanionName(*name); err != nil {
			return fieldError("name", err)
		}
	}
	if capabilities != nil {
		if _, err := store.NormalizeCompanionCapabilities(capabilitiesOf(*capabilities)); err != nil {
			return fieldError("capabilities", err)
		}
	}
	if stages != nil {
		if _, err := store.NormalizeCompanionStages(*stages); err != nil {
			return fieldError("allowed_stages", err)
		}
	}
	if eventTypes != nil {
		if _, err := store.NormalizeCompanionEventTypes(*eventTypes); err != nil {
			return fieldError("subscribed_event_types", err)
		}
	}
	if webhookURL != nil {
		if _, err := store.NormalizeCompanionWebhookURL(*webhookURL); err != nil {
			return fieldError("webhook_url", err)
		}
	}
	return nil
}

// storeError maps a store refusal of a write to the service's refusals.
// signingField names the field a missing process key refuses.
func storeError(err error, signingField string) error {
	var field *FieldError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &field):
		return err
	case errors.Is(err, store.ErrCompanionSigningKeyUnavailable):
		return &FieldError{Field: signingField, Message: SigningKeyMessage, Code: "signing_key_unavailable"}
	case errors.Is(err, store.ErrNotFound):
		return ErrNotFound
	case errors.Is(err, store.ErrCompanionValidation):
		message := strings.TrimPrefix(err.Error(), store.ErrCompanionValidation.Error()+": ")
		if strings.Contains(message, "owner_user_id") {
			return &FieldError{Field: "owner_user_id", Message: message}
		}
		return &FieldError{Field: "request", Message: message}
	}
	return err
}

// Create stores a connection owned by the creating operator.
func (s *Service) Create(ctx context.Context, operatorUserID, workspaceID string, input CreateInput) (Issued, error) {
	if err := validateFields(&input.Name, &input.Capabilities, &input.AllowedStages, &input.SubscribedEventTypes, &input.WebhookURL); err != nil {
		return Issued{}, err
	}
	answer, err := s.project(ctx, operatorUserID, workspaceID)
	if err != nil {
		return Issued{}, err
	}
	issued, err := s.Store.CreateCompanionConnection(ctx, workspaceID, store.CompanionConnectionInput{
		Name: input.Name, OwnerUserID: operatorUserID, Capabilities: capabilitiesOf(input.Capabilities),
		AllowedStages: input.AllowedStages, SubscribedEventTypes: input.SubscribedEventTypes, WebhookURL: input.WebhookURL,
	})
	if err != nil {
		return Issued{}, storeError(err, "webhook_url")
	}
	return answer.issued(issued), nil
}

// UpdateInput is a partial update; a nil field keeps its value. A
// WebhookURL pointing at "" removes the URL.
type UpdateInput struct {
	Name                 *string
	OwnerUserID          *string
	Capabilities         *[]string
	AllowedStages        *[]string
	SubscribedEventTypes *[]string
	WebhookURL           *string
}

func (u UpdateInput) empty() bool {
	return u.Name == nil && u.OwnerUserID == nil && u.Capabilities == nil && u.AllowedStages == nil && u.SubscribedEventTypes == nil && u.WebhookURL == nil
}

// requireActive reads the connection and refuses a revoked one.
func (s *Service) requireActive(ctx context.Context, workspaceID, companionID string) error {
	connection, err := s.Store.GetCompanionConnection(ctx, workspaceID, companionID)
	if errors.Is(err, store.ErrNotFound) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if !connection.Active() {
		return ErrRevoked
	}
	return nil
}

// revokedRefusal turns a store validation refusal into ErrRevoked when the
// connection was revoked between the service read and the store write.
func (s *Service) revokedRefusal(ctx context.Context, workspaceID, companionID string, err error) error {
	if !errors.Is(err, store.ErrCompanionValidation) {
		return err
	}
	if current := s.requireActive(ctx, workspaceID, companionID); errors.Is(current, ErrRevoked) {
		return ErrRevoked
	}
	return err
}

// Update applies a partial update. Only the store decides owner eligibility,
// under its lock: the client cannot authorize ownership.
func (s *Service) Update(ctx context.Context, operatorUserID, workspaceID, companionID string, input UpdateInput) (Issued, error) {
	if input.empty() {
		return Issued{}, &FieldError{Field: "request", Message: "the update names no field"}
	}
	if err := validateFields(input.Name, input.Capabilities, input.AllowedStages, input.SubscribedEventTypes, input.WebhookURL); err != nil {
		return Issued{}, err
	}
	if input.OwnerUserID != nil && strings.TrimSpace(*input.OwnerUserID) == "" {
		return Issued{}, &FieldError{Field: "owner_user_id", Message: "owner_user_id is required"}
	}
	if err := s.requireActive(ctx, workspaceID, companionID); err != nil {
		return Issued{}, err
	}
	answer, err := s.project(ctx, operatorUserID, workspaceID)
	if err != nil {
		return Issued{}, err
	}
	if input.OwnerUserID != nil && s.Members != nil {
		// An eligible owner is an active operator, so a member of the
		// workspace the preflight listed; anyone else is refused before the
		// write, and the answer always names the owner it stores.
		if _, member := answer.names[strings.TrimSpace(*input.OwnerUserID)]; !member {
			return Issued{}, &FieldError{Field: "owner_user_id", Message: "owner_user_id must name an active operator of the workspace"}
		}
	}
	update := store.CompanionConnectionUpdate{Name: input.Name, OwnerUserID: input.OwnerUserID, AllowedStages: input.AllowedStages, SubscribedEventTypes: input.SubscribedEventTypes, WebhookURL: input.WebhookURL}
	if input.Capabilities != nil {
		capabilities := capabilitiesOf(*input.Capabilities)
		update.Capabilities = &capabilities
	}
	issued, err := s.Store.UpdateCompanionConnection(ctx, workspaceID, companionID, update)
	if err != nil {
		return Issued{}, storeError(s.revokedRefusal(ctx, workspaceID, companionID, err), "webhook_url")
	}
	issued.BearerToken = ""
	return answer.issued(issued), nil
}

// RotateToken replaces the bearer token; the previous one is refused at once.
func (s *Service) RotateToken(ctx context.Context, operatorUserID, workspaceID, companionID string) (Issued, error) {
	if err := s.requireActive(ctx, workspaceID, companionID); err != nil {
		return Issued{}, err
	}
	answer, err := s.project(ctx, operatorUserID, workspaceID)
	if err != nil {
		return Issued{}, err
	}
	issued, err := s.Store.RotateCompanionToken(ctx, workspaceID, companionID)
	if err != nil {
		return Issued{}, storeError(s.revokedRefusal(ctx, workspaceID, companionID, err), "webhook_secret")
	}
	issued.WebhookSecret = ""
	return answer.issued(issued), nil
}

// RotateWebhookSecret replaces the signing secret. A connection without a
// URL, or a process without the key, is refused on webhook_secret.
func (s *Service) RotateWebhookSecret(ctx context.Context, operatorUserID, workspaceID, companionID string) (Issued, error) {
	if err := s.requireActive(ctx, workspaceID, companionID); err != nil {
		return Issued{}, err
	}
	answer, err := s.project(ctx, operatorUserID, workspaceID)
	if err != nil {
		return Issued{}, err
	}
	issued, err := s.Store.RotateCompanionWebhookSecret(ctx, workspaceID, companionID)
	if err != nil {
		err = s.revokedRefusal(ctx, workspaceID, companionID, err)
		var field *FieldError
		if mapped := storeError(err, "webhook_secret"); errors.As(mapped, &field) && field.Field == "request" {
			return Issued{}, &FieldError{Field: "webhook_url", Message: field.Message}
		} else {
			return Issued{}, mapped
		}
	}
	issued.BearerToken = ""
	return answer.issued(issued), nil
}

// Revoke revokes the connection. A repeat returns the same revoked state and
// appends no audit.
func (s *Service) Revoke(ctx context.Context, operatorUserID, workspaceID, companionID string) (Connection, error) {
	answer, err := s.project(ctx, operatorUserID, workspaceID)
	if err != nil {
		return Connection{}, err
	}
	connection, err := s.Store.RevokeCompanionConnection(ctx, workspaceID, companionID)
	if err != nil {
		return Connection{}, storeError(err, "request")
	}
	return answer.record(connection), nil
}

// Agents lists the active roster entries of the workspace.
func (s *Service) Agents(ctx context.Context, workspaceID string) ([]Agent, error) {
	agents, err := s.Store.ListCompanionAgents(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	return AgentsOf(agents), nil
}

// ReplaceRoster replaces the authenticated companion's roster atomically.
// A handle another active connection holds, or one repeated in the request,
// is store.ErrCompanionHandleConflict and keeps the previous roster.
func (s *Service) ReplaceRoster(ctx context.Context, workspaceID, companionID string, agents []store.CompanionAgentInput) ([]Agent, error) {
	if _, err := store.NormalizeCompanionRoster(agents); err != nil {
		if errors.Is(err, store.ErrCompanionHandleConflict) {
			return nil, err
		}
		return nil, fieldError("agents", err)
	}
	replaced, err := s.Store.ReplaceCompanionRoster(ctx, workspaceID, companionID, agents)
	if err != nil {
		if errors.Is(err, store.ErrCompanionHandleConflict) || errors.Is(err, store.ErrCompanionUnauthorized) {
			return nil, err
		}
		return nil, storeError(err, "agents")
	}
	out := AgentsOf(replaced)
	slices.SortFunc(out, func(a, b Agent) int { return strings.Compare(a.Handle, b.Handle) })
	return out, nil
}

// EventPage is one page of the feed in the wire schema.
type EventPage struct {
	Events     []WireEvent `json:"events"`
	NextCursor string      `json:"next_cursor"`
}

// Events reads the companion's permitted events strictly after the cursor.
func (s *Service) Events(ctx context.Context, workspaceID, companionID, after string, limit int) (EventPage, error) {
	page, err := s.Store.ListCompanionEvents(ctx, workspaceID, companionID, after, limit)
	if err != nil {
		return EventPage{}, err
	}
	out := EventPage{Events: make([]WireEvent, 0, len(page.Events)), NextCursor: page.NextCursor}
	for _, event := range page.Events {
		out.Events = append(out.Events, WireEventOf(event))
	}
	return out, nil
}
