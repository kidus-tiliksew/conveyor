package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// Companion connection persistence (component-companions v2;
// req-companion-connections REQ-1 to REQ-4; req-security-boundaries AC-1.7,
// AC-2.9). This file holds the backend-neutral contract: the records, the
// validation every backend runs before any mutation, the minting of
// identifiers and secrets, and the audit events. The three backends store
// what these helpers build.

// Workspace audit events of Companion connections (component-companions,
// Public surfaces). Each payload carries identifiers only and never a secret
// value.
const (
	CompanionCreatedEvent              = "companion.created"
	CompanionUpdatedEvent              = "companion.updated"
	CompanionTokenRotatedEvent         = "companion.token_rotated"
	CompanionWebhookSecretRotatedEvent = "companion.webhook_secret_rotated"
	CompanionRevokedEvent              = "companion.revoked"
	CompanionRosterSyncedEvent         = "companion.roster_synced"
)

// CompanionAuditEventKinds lists every Companion workspace audit kind.
var CompanionAuditEventKinds = []string{
	CompanionCreatedEvent, CompanionUpdatedEvent, CompanionTokenRotatedEvent,
	CompanionWebhookSecretRotatedEvent, CompanionRevokedEvent, CompanionRosterSyncedEvent,
}

// Companion wakeup event types (req-companion-connections AC-4.1;
// component-companions invariant 7).
const (
	CompanionEventForumThreadCreated  = "forum.thread_created"
	CompanionEventForumCommentCreated = "forum.comment_created"
	CompanionEventWorkOrderClaimable  = "work_order.claimable"
	CompanionEventGateResolved        = "gate.resolved"
)

var companionEventTypes = []string{
	CompanionEventForumThreadCreated, CompanionEventForumCommentCreated,
	CompanionEventWorkOrderClaimable, CompanionEventGateResolved,
}

// CompanionEventTypes returns the confirmed wakeup event types in a fresh
// slice.
func CompanionEventTypes() []string { return slices.Clone(companionEventTypes) }

// IsCompanionEventType reports whether eventType is a confirmed wakeup event
// type.
func IsCompanionEventType(eventType string) bool {
	return slices.Contains(companionEventTypes, eventType)
}

// Sentinels of the Companion store. The HTTP layer maps them: name and
// handle conflicts to 409 (handle_conflict for a roster), validation to 422
// validation_failed, an invalid cursor to 400 invalid_cursor, and a refused
// credential to 401 (component-companions invariants 3, 6, and 9, State and
// failure). An unknown connection is ErrNotFound.
var (
	ErrCompanionNameConflict   = errors.New("companion connection name is already used in this workspace")
	ErrCompanionHandleConflict = errors.New("companion agent handle is already registered in this workspace")
	ErrCompanionInvalidCursor  = errors.New("companion event cursor is malformed or out of range")
	ErrCompanionUnauthorized   = errors.New("companion credential is refused")
	ErrCompanionValidation     = errors.New("companion request is invalid")
	// ErrCompanionSigningKeyUnavailable reports that the process key that
	// CONVEYOR_GITHUB_APP_KEY_ENCRYPTION_KEY supplies is not configured, or
	// does not open a stored signing secret. A request that would store a
	// signing secret without the key stores nothing (component-companions
	// invariant 4).
	ErrCompanionSigningKeyUnavailable = errors.New("companion webhook signing key is not available")
)

func companionInvalid(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrCompanionValidation}, args...)...)
}

// Bounds of user input (component-companions v2 invariant 9). A character is
// one Unicode code point.
const (
	CompanionNameMaxRunes        = 120
	CompanionWebhookURLMaxRunes  = 2048
	CompanionRosterMaxAgents     = 200
	CompanionDisplayNameMaxRunes = 120
	CompanionRoleSummaryMaxRunes = 1000
	CompanionHandleMaxBytes      = 40
)

// Bounds of values the server builds. These are implementation limits, not
// requirements on user input.
const (
	CompanionEventPayloadMaxBytes = 16384
	CompanionErrorClassMaxBytes   = 64
	CompanionServerIDMaxBytes     = 128
	CompanionEventDefaultLimit    = 50
	CompanionEventMaxLimit        = 200
)

// CompanionHandlePattern is the roster handle rule (component-companions
// invariant 6).
var CompanionHandlePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

var (
	companionServerIDPattern   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)
	companionErrorClassPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_]{0,63}$`)
	companionIDPattern         = regexp.MustCompile(`^cmp_[0-9a-f]{24}$`)
)

// CompanionDeliveryStatus is the last outbound webhook delivery of a
// connection: its HTTP status, a bounded error class, the time, and the
// delivery ID. ErrorClass never holds raw network error text.
type CompanionDeliveryStatus struct {
	HTTPStatus int       `json:"http_status,omitempty"`
	ErrorClass string    `json:"error_class,omitempty"`
	At         time.Time `json:"at"`
	DeliveryID string    `json:"delivery_id"`
}

// CompanionConnection is the secret-free view of a connection. No field
// holds a bearer token, a salt, a hash, or a signing secret
// (req-security-boundaries AC-2.9). RosterHandles holds the active roster
// handles and is empty for a revoked connection.
type CompanionConnection struct {
	ID                   string                   `json:"id"`
	WorkspaceID          string                   `json:"workspace_id"`
	Name                 string                   `json:"name"`
	OwnerUserID          string                   `json:"owner_user_id"`
	Capabilities         []core.Capability        `json:"capabilities"`
	AllowedStages        []string                 `json:"allowed_stages"`
	SubscribedEventTypes []string                 `json:"subscribed_event_types"`
	WebhookURL           string                   `json:"webhook_url,omitempty"`
	WebhookConfigured    bool                     `json:"webhook_configured"`
	LastDelivery         *CompanionDeliveryStatus `json:"last_delivery,omitempty"`
	RevokedAt            *time.Time               `json:"revoked_at,omitempty"`
	CreatedAt            time.Time                `json:"created_at"`
	UpdatedAt            time.Time                `json:"updated_at"`
	RosterHandles        []string                 `json:"roster_handles"`
}

// Active reports whether the connection is not revoked.
func (c CompanionConnection) Active() bool { return c.RevokedAt == nil }

// IssuedCompanionConnection is a connection with the one-time secrets that a
// create, update, or rotation minted. Only that response carries them, once.
type IssuedCompanionConnection struct {
	CompanionConnection
	BearerToken   string `json:"bearer_token,omitempty"`
	WebhookSecret string `json:"webhook_secret,omitempty"`
}

// CompanionConnectionRecord is a stored connection with its credential
// material. No route serves it, and the credential fields never serialize.
type CompanionConnectionRecord struct {
	CompanionConnection
	TokenSalt               []byte `json:"-"`
	TokenHash               []byte `json:"-"`
	WebhookSecretCiphertext []byte `json:"-"`
}

// CompanionConnectionInput is a create request. OwnerUserID is the creating
// operator (req-companion-connections AC-1.1).
type CompanionConnectionInput struct {
	Name                 string
	OwnerUserID          string
	Capabilities         []core.Capability
	AllowedStages        []string
	SubscribedEventTypes []string
	WebhookURL           string
}

// CompanionConnectionUpdate is a partial update. A nil field keeps its value.
// A WebhookURL that points at "" removes the URL and deletes the signing
// secret.
type CompanionConnectionUpdate struct {
	Name                 *string
	OwnerUserID          *string
	Capabilities         *[]core.Capability
	AllowedStages        *[]string
	SubscribedEventTypes *[]string
	WebhookURL           *string
}

// CompanionAgentInput is one roster entry that a connection submits.
type CompanionAgentInput struct {
	Handle      string `json:"handle"`
	DisplayName string `json:"display_name"`
	RoleSummary string `json:"role_summary"`
	IsAdmin     bool   `json:"is_admin"`
}

// CompanionAgent is one registered agent of an active connection
// (req-companion-connections AC-3.3).
type CompanionAgent struct {
	CompanionID   string `json:"companion_id"`
	CompanionName string `json:"companion_name"`
	Handle        string `json:"handle"`
	DisplayName   string `json:"display_name"`
	RoleSummary   string `json:"role_summary"`
	IsAdmin       bool   `json:"is_admin"`
}

// CompanionEventPayload is the typed allowlist of an event payload: entity
// identifiers and routing metadata only, never a body or a secret
// (component-companions invariant 7).
type CompanionEventPayload struct {
	SubforumID       string   `json:"subforum_id,omitempty"`
	ThreadID         string   `json:"thread_id,omitempty"`
	CommentID        string   `json:"comment_id,omitempty"`
	TaskID           string   `json:"task_id,omitempty"`
	WorkOrderID      string   `json:"work_order_id,omitempty"`
	Stage            string   `json:"stage,omitempty"`
	MentionedHandles []string `json:"mentioned_handles,omitempty"`
	ActorType        string   `json:"actor_type,omitempty"`
	// ParentCommentID, AgentHandle, HumansOnly, and MaxAgentRounds are
	// routing metadata of a Forum event only: the parent of a nested reply,
	// the verified handle of a Companion author, the thread's humans_only,
	// and the sub-forum's max_agent_rounds as stored when the post committed.
	// Every Forum event carries HumansOnly and MaxAgentRounds, false and 0
	// included, so both are pointers; an event of another type carries none
	// of the four (component-companions v4 invariant 7;
	// req-companion-connections AC-4.1).
	ParentCommentID string `json:"parent_comment_id,omitempty"`
	AgentHandle     string `json:"agent_handle,omitempty"`
	HumansOnly      *bool  `json:"humans_only,omitempty"`
	MaxAgentRounds  *int   `json:"max_agent_rounds,omitempty"`
}

// CompanionEventInput is an event to record. An empty EventID gets a minted
// one; a repeated EventID returns the stored event.
type CompanionEventInput struct {
	EventID    string
	EventType  string
	OccurredAt time.Time
	Payload    CompanionEventPayload
}

// CompanionEvent is one recorded wakeup event with its workspace cursor.
type CompanionEvent struct {
	EventID     string                `json:"event_id"`
	Seq         int64                 `json:"seq"`
	EventType   string                `json:"event_type"`
	WorkspaceID string                `json:"workspace_id"`
	OccurredAt  time.Time             `json:"occurred_at"`
	Payload     CompanionEventPayload `json:"payload"`
}

// CompanionEventPage is one ascending page of the events feed. NextCursor is
// the cursor of the last event returned, or the request cursor when the page
// is empty.
type CompanionEventPage struct {
	Events     []CompanionEvent `json:"events"`
	NextCursor string           `json:"next_cursor"`
}

// CompanionStore persists Companion connections, their rosters, and their
// wakeup events (component-companions; component-persistence). Every
// mutation runs in one transaction with its audit event and requires a
// complete context actor. Writers serialize on the workspace's
// companion_workspace_state row. An unknown connection is ErrNotFound.
type CompanionStore interface {
	// CreateCompanionConnection stores a validated connection with a new
	// salted bearer verifier and, when a webhook URL is set, an encrypted
	// signing secret, and appends companion.created. It returns the bearer
	// token and the signing secret once.
	CreateCompanionConnection(ctx context.Context, workspaceID string, input CompanionConnectionInput) (IssuedCompanionConnection, error)
	// GetCompanionConnection and ListCompanionConnections serve secret-free
	// summaries, revoked connections included.
	GetCompanionConnection(ctx context.Context, workspaceID, companionID string) (CompanionConnection, error)
	ListCompanionConnections(ctx context.Context, workspaceID string) ([]CompanionConnection, error)
	// UpdateCompanionConnection applies a partial update and appends
	// companion.updated. Setting a URL where none was set mints a signing
	// secret, returned once; removing the URL deletes the secret.
	UpdateCompanionConnection(ctx context.Context, workspaceID, companionID string, update CompanionConnectionUpdate) (IssuedCompanionConnection, error)
	// RotateCompanionToken replaces the bearer verifier, so the previous
	// token is refused at once, and returns the new token once.
	RotateCompanionToken(ctx context.Context, workspaceID, companionID string) (IssuedCompanionConnection, error)
	// RotateCompanionWebhookSecret replaces the signing secret and returns
	// the new secret once.
	RotateCompanionWebhookSecret(ctx context.Context, workspaceID, companionID string) (IssuedCompanionConnection, error)
	// RevokeCompanionConnection stamps the connection revoked, releases its
	// active handles, and keeps its records. Revoking a revoked connection
	// writes nothing.
	RevokeCompanionConnection(ctx context.Context, workspaceID, companionID string) (CompanionConnection, error)
	// VerifyCompanionToken resolves a presented bearer token to its live
	// connection. A revoked connection, an inactive owner, or an owner who is
	// no longer an operator of the workspace is ErrCompanionUnauthorized
	// (component-companions invariant 3).
	VerifyCompanionToken(ctx context.Context, token string) (CompanionConnection, error)
	// ReplaceCompanionRoster replaces the connection's roster atomically. A
	// handle another active connection holds is ErrCompanionHandleConflict,
	// and the previous roster stays (req-companion-connections AC-3.2).
	ReplaceCompanionRoster(ctx context.Context, workspaceID, companionID string, agents []CompanionAgentInput) ([]CompanionAgent, error)
	// ListCompanionAgents lists the roster entries of active connections.
	ListCompanionAgents(ctx context.Context, workspaceID string) ([]CompanionAgent, error)
	// GetCompanionAgent reads one handle of an active connection.
	GetCompanionAgent(ctx context.Context, workspaceID, companionID, handle string) (CompanionAgent, error)
	// AppendCompanionEvent records an event under the next workspace cursor.
	// It requires a complete context actor, as every mutation does.
	AppendCompanionEvent(ctx context.Context, workspaceID string, event CompanionEventInput) (CompanionEvent, error)
	// ListCompanionEvents reads the connection's subscribed events strictly
	// after the cursor, in ascending order (req-companion-connections
	// AC-4.3).
	ListCompanionEvents(ctx context.Context, workspaceID, companionID, after string, limit int) (CompanionEventPage, error)
	// ListCompanionWebhookTargets lists the active connections with a live
	// owner, a webhook URL, and a subscription to eventType.
	ListCompanionWebhookTargets(ctx context.Context, workspaceID, eventType string) ([]CompanionConnection, error)
	// GetCompanionWebhookSecretForUse decrypts the signing secret for a new
	// delivery job after fresh revocation and owner checks. Only this method
	// returns the secret.
	GetCompanionWebhookSecretForUse(ctx context.Context, workspaceID, companionID string) (string, error)
	// RecordCompanionWebhookDelivery records the last delivery summary on
	// the connection and changes nothing else. A summary older than the
	// stored one changes nothing, so a delayed result never replaces a newer
	// one.
	RecordCompanionWebhookDelivery(ctx context.Context, workspaceID, companionID string, status CompanionDeliveryStatus) error
}

// CompanionTime truncates to the microsecond that every backend stores.
func CompanionTime(at time.Time) time.Time { return at.UTC().Truncate(time.Microsecond) }

func companionRandomHex(size int) (string, error) {
	random := make([]byte, size)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("generate companion identifier: %w", err)
	}
	return hex.EncodeToString(random), nil
}

// NewCompanionID mints cmp_<24 hex characters> from 12 random bytes.
func NewCompanionID() (string, error) {
	suffix, err := companionRandomHex(12)
	if err != nil {
		return "", err
	}
	return "cmp_" + suffix, nil
}

// ValidCompanionID reports whether id has the minted connection ID form.
func ValidCompanionID(id string) bool { return companionIDPattern.MatchString(id) }

// NewCompanionEventID mints evt_<32 hex characters> from 16 random bytes.
func NewCompanionEventID() (string, error) {
	suffix, err := companionRandomHex(16)
	if err != nil {
		return "", err
	}
	return "evt_" + suffix, nil
}

// companionRunes counts the code points of a user value. Invalid UTF-8 and
// NUL, which a PostgreSQL text column cannot hold, are refused on every
// backend alike.
func companionRunes(value string) (int, bool) {
	if !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
		return 0, false
	}
	return utf8.RuneCountInString(value), true
}

// NormalizeCompanionName trims surrounding whitespace and checks 1 to 120
// code points of valid UTF-8 (component-companions invariant 9).
func NormalizeCompanionName(name string) (string, error) {
	name = strings.TrimSpace(name)
	count, ok := companionRunes(name)
	if !ok {
		return "", companionInvalid("name must be valid UTF-8 without NUL")
	}
	if count < 1 || count > CompanionNameMaxRunes {
		return "", companionInvalid("name must hold 1 to %d characters", CompanionNameMaxRunes)
	}
	return name, nil
}

// NormalizeCompanionWebhookURL accepts "" (no webhook) or an absolute HTTPS
// URL of at most 2,048 code points with a host and no user information.
// Delivery-time SSRF checks belong to the webhook sender.
func NormalizeCompanionWebhookURL(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	count, ok := companionRunes(raw)
	if !ok {
		return "", companionInvalid("webhook_url must be valid UTF-8")
	}
	if count > CompanionWebhookURLMaxRunes {
		return "", companionInvalid("webhook_url must hold at most %d characters", CompanionWebhookURLMaxRunes)
	}
	if strings.TrimSpace(raw) != raw {
		return "", companionInvalid("webhook_url must not have surrounding whitespace")
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.Hostname() == "" || parsed.User != nil || parsed.Opaque != "" {
		return "", companionInvalid("webhook_url must be an absolute https URL with a host and no user information")
	}
	return raw, nil
}

// NormalizeCompanionCapabilities returns the canonical unique subset of the
// Companion ceiling in ceiling order. Any other capability is refused
// (req-companion-connections AC-2.1).
func NormalizeCompanionCapabilities(capabilities []core.Capability) ([]core.Capability, error) {
	for _, capability := range capabilities {
		if !core.IsCompanionCapability(capability) {
			return nil, companionInvalid("capability is outside the companion set (forum_participate, claim_work, request_changes, run_interviews)")
		}
	}
	out := []core.Capability{}
	for _, admitted := range core.CompanionCapabilities() {
		if slices.Contains(capabilities, admitted) {
			out = append(out, admitted)
		}
	}
	return out, nil
}

// NormalizeCompanionStages returns the canonical unique subset of the
// admitted stage names. Absent and empty both mean no stage, which admits no
// claim (component-companions invariant 2).
func NormalizeCompanionStages(stages []string) ([]string, error) {
	for _, stage := range stages {
		if !core.IsCompanionStage(stage) {
			return nil, companionInvalid("allowed_stages may name only plan, implement, verify, review, and risk")
		}
	}
	out := []string{}
	for _, admitted := range core.CompanionStages() {
		if slices.Contains(stages, admitted) {
			out = append(out, admitted)
		}
	}
	return out, nil
}

// NormalizeCompanionEventTypes returns the canonical unique subset of the
// confirmed wakeup event types.
func NormalizeCompanionEventTypes(eventTypes []string) ([]string, error) {
	for _, eventType := range eventTypes {
		if !IsCompanionEventType(eventType) {
			return nil, companionInvalid("subscribed_event_types may name only the companion event types")
		}
	}
	out := []string{}
	for _, admitted := range companionEventTypes {
		if slices.Contains(eventTypes, admitted) {
			out = append(out, admitted)
		}
	}
	return out, nil
}

// NormalizeCompanionRoster validates a whole roster before any mutation: at
// most 200 agents, each handle matching the handle rule and unique in the
// roster, a display_name of 1 to 120 code points, and a role_summary of at
// most 1,000 code points (component-companions invariants 6 and 9). A handle
// repeated inside the roster is ErrCompanionHandleConflict. The result is
// sorted by handle.
func NormalizeCompanionRoster(agents []CompanionAgentInput) ([]CompanionAgentInput, error) {
	if len(agents) > CompanionRosterMaxAgents {
		return nil, companionInvalid("a roster holds at most %d agents", CompanionRosterMaxAgents)
	}
	seen := make(map[string]bool, len(agents))
	out := make([]CompanionAgentInput, 0, len(agents))
	for _, agent := range agents {
		if !CompanionHandlePattern.MatchString(agent.Handle) {
			return nil, companionInvalid("handle must match %s", CompanionHandlePattern.String())
		}
		displayCount, ok := companionRunes(agent.DisplayName)
		if !ok || strings.TrimSpace(agent.DisplayName) == "" || displayCount > CompanionDisplayNameMaxRunes {
			return nil, companionInvalid("display_name must hold 1 to %d characters of valid UTF-8", CompanionDisplayNameMaxRunes)
		}
		summaryCount, ok := companionRunes(agent.RoleSummary)
		if !ok || summaryCount > CompanionRoleSummaryMaxRunes {
			return nil, companionInvalid("role_summary must hold at most %d characters of valid UTF-8", CompanionRoleSummaryMaxRunes)
		}
		if seen[agent.Handle] {
			return nil, fmt.Errorf("%w: the roster repeats a handle", ErrCompanionHandleConflict)
		}
		seen[agent.Handle] = true
		out = append(out, agent)
	}
	slices.SortFunc(out, func(a, b CompanionAgentInput) int { return strings.Compare(a.Handle, b.Handle) })
	return out, nil
}

func normalizeCompanionOwner(ownerUserID string) (string, error) {
	ownerUserID = strings.TrimSpace(ownerUserID)
	if ownerUserID == "" {
		return "", companionInvalid("owner_user_id is required")
	}
	if _, ok := companionRunes(ownerUserID); !ok || len(ownerUserID) > 255 {
		return "", companionInvalid("owner_user_id is malformed")
	}
	return ownerUserID, nil
}

// NormalizeCompanionWorkspace and NormalizeCompanionTarget check the scope
// arguments of every method.
func NormalizeCompanionWorkspace(workspaceID string) (string, error) {
	workspaceID = strings.TrimSpace(workspaceID)
	if workspaceID == "" {
		return "", ErrWorkspaceRequired
	}
	return workspaceID, nil
}

// NormalizeCompanionTarget returns the trimmed workspace and connection IDs.
// A connection ID of another form is ErrNotFound, since no row can hold it.
func NormalizeCompanionTarget(workspaceID, companionID string) (string, string, error) {
	workspaceID, err := NormalizeCompanionWorkspace(workspaceID)
	if err != nil {
		return "", "", err
	}
	companionID = strings.TrimSpace(companionID)
	if !ValidCompanionID(companionID) {
		return "", "", fmt.Errorf("%w: companion connection", ErrNotFound)
	}
	return workspaceID, companionID, nil
}

// PrepareCompanionConnection validates input and builds the record to store
// and the one-time secrets to return. The signing secret is sealed with key;
// without a usable key a request with a webhook URL fails here, before any
// write (component-companions invariant 4).
func PrepareCompanionConnection(workspaceID string, input CompanionConnectionInput, key []byte, now time.Time) (CompanionConnectionRecord, IssuedCompanionConnection, error) {
	name, err := NormalizeCompanionName(input.Name)
	if err != nil {
		return CompanionConnectionRecord{}, IssuedCompanionConnection{}, err
	}
	owner, err := normalizeCompanionOwner(input.OwnerUserID)
	if err != nil {
		return CompanionConnectionRecord{}, IssuedCompanionConnection{}, err
	}
	capabilities, err := NormalizeCompanionCapabilities(input.Capabilities)
	if err != nil {
		return CompanionConnectionRecord{}, IssuedCompanionConnection{}, err
	}
	stages, err := NormalizeCompanionStages(input.AllowedStages)
	if err != nil {
		return CompanionConnectionRecord{}, IssuedCompanionConnection{}, err
	}
	eventTypes, err := NormalizeCompanionEventTypes(input.SubscribedEventTypes)
	if err != nil {
		return CompanionConnectionRecord{}, IssuedCompanionConnection{}, err
	}
	webhookURL, err := NormalizeCompanionWebhookURL(input.WebhookURL)
	if err != nil {
		return CompanionConnectionRecord{}, IssuedCompanionConnection{}, err
	}
	id, err := NewCompanionID()
	if err != nil {
		return CompanionConnectionRecord{}, IssuedCompanionConnection{}, err
	}
	now = CompanionTime(now)
	record := CompanionConnectionRecord{CompanionConnection: CompanionConnection{
		ID: id, WorkspaceID: workspaceID, Name: name, OwnerUserID: owner,
		Capabilities: capabilities, AllowedStages: stages, SubscribedEventTypes: eventTypes,
		WebhookURL: webhookURL, WebhookConfigured: webhookURL != "",
		CreatedAt: now, UpdatedAt: now, RosterHandles: []string{},
	}}
	issued := IssuedCompanionConnection{}
	if webhookURL != "" {
		secret, envelope, err := MintCompanionWebhookSecret(key, workspaceID, id)
		if err != nil {
			return CompanionConnectionRecord{}, IssuedCompanionConnection{}, err
		}
		record.WebhookSecretCiphertext, issued.WebhookSecret = envelope, secret
	}
	token, salt, hash, err := MintCompanionToken(id)
	if err != nil {
		return CompanionConnectionRecord{}, IssuedCompanionConnection{}, err
	}
	record.TokenSalt, record.TokenHash, issued.BearerToken = salt, hash, token
	issued.CompanionConnection = record.CompanionConnection
	return record, issued, nil
}

// CompanionUpdateResult is what ApplyCompanionUpdate decided: the record to
// store, the fields that changed, and a signing secret it minted.
type CompanionUpdateResult struct {
	Record        CompanionConnectionRecord
	Changed       []string
	WebhookSecret string
	NameChanged   bool
	OwnerChanged  bool
}

// ApplyCompanionUpdate validates update against the stored record. A revoked
// connection takes no update. Setting a URL on a connection without one mints
// a signing secret; removing the URL deletes it; changing a configured URL
// keeps it (component-companions, Public surfaces).
func ApplyCompanionUpdate(current CompanionConnectionRecord, update CompanionConnectionUpdate, key []byte, now time.Time) (CompanionUpdateResult, error) {
	if !current.Active() {
		return CompanionUpdateResult{}, companionInvalid("a revoked connection takes no update")
	}
	next := cloneCompanionRecord(current)
	result := CompanionUpdateResult{}
	if update.Name != nil {
		name, err := NormalizeCompanionName(*update.Name)
		if err != nil {
			return CompanionUpdateResult{}, err
		}
		if name != next.Name {
			next.Name, result.NameChanged = name, true
			result.Changed = append(result.Changed, "name")
		}
	}
	if update.OwnerUserID != nil {
		owner, err := normalizeCompanionOwner(*update.OwnerUserID)
		if err != nil {
			return CompanionUpdateResult{}, err
		}
		if owner != next.OwnerUserID {
			next.OwnerUserID, result.OwnerChanged = owner, true
			result.Changed = append(result.Changed, "owner_user_id")
		}
	}
	if update.Capabilities != nil {
		capabilities, err := NormalizeCompanionCapabilities(*update.Capabilities)
		if err != nil {
			return CompanionUpdateResult{}, err
		}
		if !slices.Equal(capabilities, next.Capabilities) {
			next.Capabilities = capabilities
			result.Changed = append(result.Changed, "capabilities")
		}
	}
	if update.AllowedStages != nil {
		stages, err := NormalizeCompanionStages(*update.AllowedStages)
		if err != nil {
			return CompanionUpdateResult{}, err
		}
		if !slices.Equal(stages, next.AllowedStages) {
			next.AllowedStages = stages
			result.Changed = append(result.Changed, "allowed_stages")
		}
	}
	if update.SubscribedEventTypes != nil {
		eventTypes, err := NormalizeCompanionEventTypes(*update.SubscribedEventTypes)
		if err != nil {
			return CompanionUpdateResult{}, err
		}
		if !slices.Equal(eventTypes, next.SubscribedEventTypes) {
			next.SubscribedEventTypes = eventTypes
			result.Changed = append(result.Changed, "subscribed_event_types")
		}
	}
	if update.WebhookURL != nil {
		webhookURL, err := NormalizeCompanionWebhookURL(*update.WebhookURL)
		if err != nil {
			return CompanionUpdateResult{}, err
		}
		switch {
		case webhookURL == next.WebhookURL:
		case webhookURL == "":
			next.WebhookURL, next.WebhookConfigured, next.WebhookSecretCiphertext = "", false, nil
			result.Changed = append(result.Changed, "webhook_url")
		case next.WebhookURL == "" || len(next.WebhookSecretCiphertext) == 0:
			secret, envelope, err := MintCompanionWebhookSecret(key, next.WorkspaceID, next.ID)
			if err != nil {
				return CompanionUpdateResult{}, err
			}
			next.WebhookURL, next.WebhookConfigured, next.WebhookSecretCiphertext = webhookURL, true, envelope
			result.WebhookSecret = secret
			result.Changed = append(result.Changed, "webhook_url")
		default:
			next.WebhookURL = webhookURL
			result.Changed = append(result.Changed, "webhook_url")
		}
	}
	if len(result.Changed) > 0 {
		next.UpdatedAt = CompanionTime(now)
	}
	result.Record = next
	return result, nil
}

func cloneCompanionRecord(record CompanionConnectionRecord) CompanionConnectionRecord {
	record.CompanionConnection = CloneCompanionConnection(record.CompanionConnection)
	record.TokenSalt = slices.Clone(record.TokenSalt)
	record.TokenHash = slices.Clone(record.TokenHash)
	record.WebhookSecretCiphertext = slices.Clone(record.WebhookSecretCiphertext)
	return record
}

// CloneCompanionConnection deep-copies a summary, so no caller shares a
// slice or pointer with stored state.
func CloneCompanionConnection(connection CompanionConnection) CompanionConnection {
	connection.Capabilities = append([]core.Capability{}, connection.Capabilities...)
	connection.AllowedStages = append([]string{}, connection.AllowedStages...)
	connection.SubscribedEventTypes = append([]string{}, connection.SubscribedEventTypes...)
	connection.RosterHandles = append([]string{}, connection.RosterHandles...)
	if connection.LastDelivery != nil {
		delivery := *connection.LastDelivery
		connection.LastDelivery = &delivery
	}
	if connection.RevokedAt != nil {
		at := *connection.RevokedAt
		connection.RevokedAt = &at
	}
	return connection
}

// NormalizeCompanionDelivery checks a delivery summary that the webhook
// sender builds: an HTTP status of 0 or 100 to 599, an error class token of
// at most 64 lowercase ASCII bytes, a delivery ID of at most 128 ASCII bytes,
// and a time.
func NormalizeCompanionDelivery(status CompanionDeliveryStatus) (CompanionDeliveryStatus, error) {
	if status.HTTPStatus != 0 && (status.HTTPStatus < 100 || status.HTTPStatus > 599) {
		return CompanionDeliveryStatus{}, companionInvalid("http_status is out of range")
	}
	if status.ErrorClass != "" && !companionErrorClassPattern.MatchString(status.ErrorClass) {
		return CompanionDeliveryStatus{}, companionInvalid("error_class must be a lowercase token of at most %d bytes", CompanionErrorClassMaxBytes)
	}
	if !companionServerIDPattern.MatchString(status.DeliveryID) {
		return CompanionDeliveryStatus{}, companionInvalid("delivery_id must be at most %d ASCII bytes", CompanionServerIDMaxBytes)
	}
	if status.At.IsZero() {
		return CompanionDeliveryStatus{}, companionInvalid("delivery time is required")
	}
	status.At = CompanionTime(status.At)
	return status, nil
}

// NormalizeCompanionEvent checks an event before it is recorded: a confirmed
// type, an ID of at most 128 ASCII bytes, identifier fields of at most 128
// ASCII bytes, handles that match the handle rule, and an encoded payload of
// at most 16,384 bytes. Nothing is cut: an oversized event is refused whole.
func NormalizeCompanionEvent(event CompanionEventInput, now time.Time) (CompanionEventInput, []byte, error) {
	if !IsCompanionEventType(event.EventType) {
		return CompanionEventInput{}, nil, companionInvalid("event_type is not a companion event type")
	}
	if event.EventID == "" {
		id, err := NewCompanionEventID()
		if err != nil {
			return CompanionEventInput{}, nil, err
		}
		event.EventID = id
	}
	if !companionServerIDPattern.MatchString(event.EventID) {
		return CompanionEventInput{}, nil, companionInvalid("event_id must be at most %d ASCII bytes", CompanionServerIDMaxBytes)
	}
	payload := event.Payload
	for _, value := range []string{payload.SubforumID, payload.ThreadID, payload.CommentID, payload.ParentCommentID, payload.TaskID, payload.WorkOrderID, payload.ActorType} {
		if value != "" && !companionServerIDPattern.MatchString(value) {
			return CompanionEventInput{}, nil, companionInvalid("payload identifiers must be at most %d ASCII bytes", CompanionServerIDMaxBytes)
		}
	}
	if payload.AgentHandle != "" && !CompanionHandlePattern.MatchString(payload.AgentHandle) {
		return CompanionEventInput{}, nil, companionInvalid("agent_handle must match %s", CompanionHandlePattern.String())
	}
	forumEvent := event.EventType == CompanionEventForumThreadCreated || event.EventType == CompanionEventForumCommentCreated
	if !forumEvent && (payload.ParentCommentID != "" || payload.AgentHandle != "" || payload.HumansOnly != nil || payload.MaxAgentRounds != nil) {
		return CompanionEventInput{}, nil, companionInvalid("parent_comment_id, agent_handle, humans_only, and max_agent_rounds belong to Forum events only")
	}
	if payload.MaxAgentRounds != nil && (*payload.MaxAgentRounds < 0 || *payload.MaxAgentRounds > ForumMaxAgentRoundsLimit) {
		return CompanionEventInput{}, nil, companionInvalid("max_agent_rounds must be 0 to %d", ForumMaxAgentRoundsLimit)
	}
	payload = CloneCompanionEventPayload(payload)
	if payload.Stage != "" && !core.ValidWorkOrderStage(core.Stage(payload.Stage)) {
		return CompanionEventInput{}, nil, companionInvalid("payload stage is not a work-order stage")
	}
	for _, handle := range payload.MentionedHandles {
		if !CompanionHandlePattern.MatchString(handle) {
			return CompanionEventInput{}, nil, companionInvalid("mentioned_handles must match %s", CompanionHandlePattern.String())
		}
	}
	event.Payload = payload
	encoded, err := json.Marshal(payload)
	if err != nil {
		return CompanionEventInput{}, nil, err
	}
	if len(encoded) > CompanionEventPayloadMaxBytes {
		return CompanionEventInput{}, nil, companionInvalid("payload exceeds %d bytes", CompanionEventPayloadMaxBytes)
	}
	if event.OccurredAt.IsZero() {
		event.OccurredAt = now
	}
	event.OccurredAt = CompanionTime(event.OccurredAt)
	return event, encoded, nil
}

// CloneCompanionEventPayload deep-copies a payload, so no caller shares the
// handle slice or an optional value with a stored event.
func CloneCompanionEventPayload(payload CompanionEventPayload) CompanionEventPayload {
	payload.MentionedHandles = slices.Clone(payload.MentionedHandles)
	if payload.HumansOnly != nil {
		value := *payload.HumansOnly
		payload.HumansOnly = &value
	}
	if payload.MaxAgentRounds != nil {
		value := *payload.MaxAgentRounds
		payload.MaxAgentRounds = &value
	}
	return payload
}

// DecodeCompanionEventPayload reads a stored payload.
func DecodeCompanionEventPayload(raw []byte) (CompanionEventPayload, error) {
	var payload CompanionEventPayload
	if len(raw) == 0 {
		return payload, nil
	}
	err := json.Unmarshal(raw, &payload)
	return payload, err
}

// ParseCompanionCursor reads an after cursor: "" is the start, and any other
// value is a decimal cursor of at most the workspace high-water mark. A
// malformed or future cursor is ErrCompanionInvalidCursor
// (component-companions, State and failure).
func ParseCompanionCursor(after string, highWater int64) (int64, error) {
	if after == "" {
		return 0, nil
	}
	if len(after) > 19 || strings.TrimLeft(after, "0123456789") != "" || (len(after) > 1 && after[0] == '0') {
		return 0, ErrCompanionInvalidCursor
	}
	cursor, err := strconv.ParseInt(after, 10, 64)
	if err != nil || cursor < 0 || cursor > highWater {
		return 0, ErrCompanionInvalidCursor
	}
	return cursor, nil
}

// CompanionEventLimit applies the default of 50 and the cap of 200.
func CompanionEventLimit(limit int) int {
	switch {
	case limit <= 0:
		return CompanionEventDefaultLimit
	case limit > CompanionEventMaxLimit:
		return CompanionEventMaxLimit
	}
	return limit
}

// CompanionEventPageOf builds a page from the events read after cursor.
func CompanionEventPageOf(events []CompanionEvent, cursor int64) CompanionEventPage {
	if events == nil {
		events = []CompanionEvent{}
	}
	next := cursor
	if len(events) > 0 {
		next = events[len(events)-1].Seq
	}
	return CompanionEventPage{Events: events, NextCursor: strconv.FormatInt(next, 10)}
}

// CompanionDeliveryNewer reports whether status may replace stored: no
// summary is stored yet, or status is not older than it.
func CompanionDeliveryNewer(stored *CompanionDeliveryStatus, status CompanionDeliveryStatus) bool {
	return stored == nil || !status.At.Before(stored.At)
}

// CompanionWebhookTarget reports whether connection receives eventType: it
// is active, has a webhook URL, and subscribes to the type. The caller also
// checks the live owner.
func CompanionWebhookTarget(connection CompanionConnection, eventType string) bool {
	return connection.Active() && connection.WebhookConfigured && slices.Contains(connection.SubscribedEventTypes, eventType)
}

// CompanionEventAudit is the IDs-only payload of every Companion audit event.
type CompanionEventAudit struct {
	// WorkspaceID scopes the task-less event to its workspace in every
	// ledger, the volatile one included.
	WorkspaceID   string   `json:"workspace_id"`
	CompanionID   string   `json:"companion_id"`
	OwnerUserID   string   `json:"owner_user_id,omitempty"`
	ChangedFields []string `json:"changed_fields,omitempty"`
	Handles       []string `json:"handles,omitempty"`
}

// CompanionAuditEvent builds one task-less workspace audit event. Its payload
// holds no secret, salt, hash, or ciphertext (component-companions, Public
// surfaces).
func CompanionAuditEvent(kind, workspaceID string, at time.Time, audit CompanionEventAudit) core.Event {
	audit.WorkspaceID = workspaceID
	if audit.Handles != nil {
		audit.Handles = slices.Clone(audit.Handles)
	}
	return core.Event{Kind: kind, At: CompanionTime(at), Payload: core.JSONPayload(audit)}
}

// CompanionRosterHandles returns the handles of a normalized roster.
func CompanionRosterHandles(agents []CompanionAgentInput) []string {
	handles := make([]string, 0, len(agents))
	for _, agent := range agents {
		handles = append(handles, agent.Handle)
	}
	return handles
}

// CompanionAgentsOf builds the read entries of a normalized roster.
func CompanionAgentsOf(connection CompanionConnection, agents []CompanionAgentInput) []CompanionAgent {
	out := make([]CompanionAgent, 0, len(agents))
	for _, agent := range agents {
		out = append(out, CompanionAgent{CompanionID: connection.ID, CompanionName: connection.Name, Handle: agent.Handle, DisplayName: agent.DisplayName, RoleSummary: agent.RoleSummary, IsAdmin: agent.IsAdmin})
	}
	return out
}

// EncodeCompanionList stores a canonical list as JSON text.
func EncodeCompanionList[T ~string](values []T) []byte {
	if values == nil {
		values = []T{}
	}
	encoded, _ := json.Marshal(values)
	return encoded
}

// DecodeCompanionList reads a stored list and keeps only admitted values, so
// a stored value outside the current vocabulary never widens authority.
func DecodeCompanionList[T ~string](raw []byte, admitted func(T) bool) ([]T, error) {
	values := []T{}
	if len(raw) == 0 {
		return values, nil
	}
	var stored []T
	if err := json.Unmarshal(raw, &stored); err != nil {
		return nil, err
	}
	for _, value := range stored {
		if admitted(value) && !slices.Contains(values, value) {
			values = append(values, value)
		}
	}
	return values, nil
}

// CompanionCapabilityAdmitted, CompanionStageAdmitted, and
// CompanionEventTypeAdmitted are the decode filters of stored lists.
func CompanionCapabilityAdmitted(capability core.Capability) bool {
	return core.IsCompanionCapability(capability)
}
func CompanionStageAdmitted(stage string) bool         { return core.IsCompanionStage(stage) }
func CompanionEventTypeAdmitted(eventType string) bool { return IsCompanionEventType(eventType) }

// CompanionOwnerEligible is the live owner rule: an active account that holds
// exactly the operator role in the workspace (component-companions invariant
// 3; req-companion-connections AC-2.5).
func CompanionOwnerEligible(status string, role core.WorkspaceRole, bound bool) bool {
	return bound && status == "active" && role == core.WorkspaceRoleOperator
}

// CompanionClaimAttribution returns the three work_orders values a claim
// stores. Only a Companion claim sets them; a claim by a person stores none,
// also when OwnerUserID names that person for the assignee check
// (component-companions; component-work-orders).
func CompanionClaimAttribution(claim core.WorkOrderClaim) (companionID, ownerUserID, agentHandle string) {
	companionID = strings.TrimSpace(claim.CompanionID)
	if companionID == "" {
		return "", "", ""
	}
	return companionID, strings.TrimSpace(claim.OwnerUserID), strings.TrimSpace(claim.AgentHandle)
}

// ApplyCompanionClaimAttribution sets the stored claim attribution of order.
func ApplyCompanionClaimAttribution(order *core.WorkOrder, claim core.WorkOrderClaim) {
	order.CompanionID, order.OwnerUserID, order.AgentHandle = CompanionClaimAttribution(claim)
}
