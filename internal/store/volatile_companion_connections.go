package store

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

var _ CompanionStore = (*volatileMemory)(nil)

// companionState mirrors the Companion tables under the memory mutex. One
// mutex hold covers validation, conflict checks, replacement, cursor
// allocation, and publication, as the companion_workspace_state row lock does
// on the durable backends (component-companions; component-persistence).
type companionState struct {
	connections map[memoryScopedKey]CompanionConnectionRecord
	// names maps workspace and exact name to the connection ID, revoked
	// connections included.
	names map[memoryScopedKey]string
	// rosters holds each connection's last roster, kept after revocation.
	rosters map[memoryScopedKey][]CompanionAgentInput
	// activeHandles maps workspace and handle to the active connection that
	// holds it.
	activeHandles map[memoryScopedKey]string
	events        map[string][]CompanionEvent
	eventIDs      map[memoryScopedKey]int64
	eventSeq      map[string]int64
}

func newCompanionState() companionState {
	return companionState{
		connections:   map[memoryScopedKey]CompanionConnectionRecord{},
		names:         map[memoryScopedKey]string{},
		rosters:       map[memoryScopedKey][]CompanionAgentInput{},
		activeHandles: map[memoryScopedKey]string{},
		events:        map[string][]CompanionEvent{},
		eventIDs:      map[memoryScopedKey]int64{},
		eventSeq:      map[string]int64{},
	}
}

func (m *volatileMemory) companionKeyLocked() []byte {
	return slices.Clone(m.gitHubAppEncryptionKey)
}

// companionOwnerEligibleLocked is the live owner rule over the identity maps.
func (m *volatileMemory) companionOwnerEligibleLocked(workspaceID, userID string) bool {
	user, ok := m.users[userID]
	binding, bound := m.memberships[memoryScopedKey{workspace: workspaceID, id: userID}]
	return ok && CompanionOwnerEligible(user.Status, binding.Role, bound)
}

// companionSummaryLocked returns the secret-free summary with the active
// roster handles.
func (m *volatileMemory) companionSummaryLocked(record CompanionConnectionRecord) CompanionConnection {
	summary := CloneCompanionConnection(record.CompanionConnection)
	summary.RosterHandles = []string{}
	if summary.Active() {
		summary.RosterHandles = CompanionRosterHandles(m.companions.rosters[memoryScopedKey{workspace: record.WorkspaceID, id: record.ID}])
	}
	return summary
}

func (m *volatileMemory) companionRecordLocked(workspaceID, companionID string) (CompanionConnectionRecord, error) {
	record, ok := m.companions.connections[memoryScopedKey{workspace: workspaceID, id: companionID}]
	if !ok {
		return CompanionConnectionRecord{}, fmt.Errorf("%w: companion connection", ErrNotFound)
	}
	return cloneCompanionRecord(record), nil
}

func (m *volatileMemory) appendCompanionAuditLocked(ctx context.Context, workspaceID string, event CompanionEventAudit, kind string, at time.Time) {
	m.appendEventLocked(WithWorkspace(ctx, workspaceID), CompanionAuditEvent(kind, workspaceID, at, event))
}

// CreateCompanionConnection implements CompanionStore.
func (m *volatileMemory) CreateCompanionConnection(ctx context.Context, workspaceID string, input CompanionConnectionInput) (IssuedCompanionConnection, error) {
	if _, err := RequireActor(ctx); err != nil {
		return IssuedCompanionConnection{}, err
	}
	workspaceID, err := NormalizeCompanionWorkspace(workspaceID)
	if err != nil {
		return IssuedCompanionConnection{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	record, issued, err := PrepareCompanionConnection(workspaceID, input, m.companionKeyLocked(), time.Now())
	if err != nil {
		return IssuedCompanionConnection{}, err
	}
	if !m.companionOwnerEligibleLocked(workspaceID, record.OwnerUserID) {
		return IssuedCompanionConnection{}, companionInvalid("owner_user_id must name an active operator of the workspace")
	}
	nameKey := memoryScopedKey{workspace: workspaceID, id: record.Name}
	if _, taken := m.companions.names[nameKey]; taken {
		return IssuedCompanionConnection{}, ErrCompanionNameConflict
	}
	m.companions.connections[memoryScopedKey{workspace: workspaceID, id: record.ID}] = cloneCompanionRecord(record)
	m.companions.names[nameKey] = record.ID
	m.appendCompanionAuditLocked(ctx, workspaceID, CompanionEventAudit{CompanionID: record.ID, OwnerUserID: record.OwnerUserID}, CompanionCreatedEvent, record.CreatedAt)
	issued.CompanionConnection = m.companionSummaryLocked(record)
	return issued, nil
}

// GetCompanionConnection implements CompanionStore.
func (m *volatileMemory) GetCompanionConnection(_ context.Context, workspaceID, companionID string) (CompanionConnection, error) {
	workspaceID, companionID, err := NormalizeCompanionTarget(workspaceID, companionID)
	if err != nil {
		return CompanionConnection{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	record, err := m.companionRecordLocked(workspaceID, companionID)
	if err != nil {
		return CompanionConnection{}, err
	}
	return m.companionSummaryLocked(record), nil
}

// ListCompanionConnections implements CompanionStore, ordered by creation
// time and ID.
func (m *volatileMemory) ListCompanionConnections(_ context.Context, workspaceID string) ([]CompanionConnection, error) {
	workspaceID, err := NormalizeCompanionWorkspace(workspaceID)
	if err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []CompanionConnection{}
	for key, record := range m.companions.connections {
		if key.workspace == workspaceID {
			out = append(out, m.companionSummaryLocked(record))
		}
	}
	SortCompanionConnections(out)
	return out, nil
}

// SortCompanionConnections orders summaries by creation time, then ID.
func SortCompanionConnections(connections []CompanionConnection) {
	slices.SortFunc(connections, func(a, b CompanionConnection) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
}

// UpdateCompanionConnection implements CompanionStore.
func (m *volatileMemory) UpdateCompanionConnection(ctx context.Context, workspaceID, companionID string, update CompanionConnectionUpdate) (IssuedCompanionConnection, error) {
	if _, err := RequireActor(ctx); err != nil {
		return IssuedCompanionConnection{}, err
	}
	workspaceID, companionID, err := NormalizeCompanionTarget(workspaceID, companionID)
	if err != nil {
		return IssuedCompanionConnection{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	current, err := m.companionRecordLocked(workspaceID, companionID)
	if err != nil {
		return IssuedCompanionConnection{}, err
	}
	result, err := ApplyCompanionUpdate(current, update, m.companionKeyLocked(), time.Now())
	if err != nil {
		return IssuedCompanionConnection{}, err
	}
	next := result.Record
	if result.OwnerChanged && !m.companionOwnerEligibleLocked(workspaceID, next.OwnerUserID) {
		return IssuedCompanionConnection{}, companionInvalid("owner_user_id must name an active operator of the workspace")
	}
	if result.NameChanged {
		if _, taken := m.companions.names[memoryScopedKey{workspace: workspaceID, id: next.Name}]; taken {
			return IssuedCompanionConnection{}, ErrCompanionNameConflict
		}
	}
	if len(result.Changed) > 0 {
		if result.NameChanged {
			delete(m.companions.names, memoryScopedKey{workspace: workspaceID, id: current.Name})
			m.companions.names[memoryScopedKey{workspace: workspaceID, id: next.Name}] = next.ID
		}
		m.companions.connections[memoryScopedKey{workspace: workspaceID, id: next.ID}] = cloneCompanionRecord(next)
		m.appendCompanionAuditLocked(ctx, workspaceID, CompanionEventAudit{CompanionID: next.ID, OwnerUserID: next.OwnerUserID, ChangedFields: result.Changed}, CompanionUpdatedEvent, next.UpdatedAt)
	}
	return IssuedCompanionConnection{CompanionConnection: m.companionSummaryLocked(next), WebhookSecret: result.WebhookSecret}, nil
}

// RotateCompanionToken implements CompanionStore.
func (m *volatileMemory) RotateCompanionToken(ctx context.Context, workspaceID, companionID string) (IssuedCompanionConnection, error) {
	if _, err := RequireActor(ctx); err != nil {
		return IssuedCompanionConnection{}, err
	}
	workspaceID, companionID, err := NormalizeCompanionTarget(workspaceID, companionID)
	if err != nil {
		return IssuedCompanionConnection{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	record, err := m.companionRecordLocked(workspaceID, companionID)
	if err != nil {
		return IssuedCompanionConnection{}, err
	}
	if !record.Active() {
		return IssuedCompanionConnection{}, companionInvalid("a revoked connection takes no rotation")
	}
	token, salt, hash, err := MintCompanionToken(record.ID)
	if err != nil {
		return IssuedCompanionConnection{}, err
	}
	record.TokenSalt, record.TokenHash, record.UpdatedAt = salt, hash, CompanionTime(time.Now())
	m.companions.connections[memoryScopedKey{workspace: workspaceID, id: record.ID}] = cloneCompanionRecord(record)
	m.appendCompanionAuditLocked(ctx, workspaceID, CompanionEventAudit{CompanionID: record.ID}, CompanionTokenRotatedEvent, record.UpdatedAt)
	return IssuedCompanionConnection{CompanionConnection: m.companionSummaryLocked(record), BearerToken: token}, nil
}

// RotateCompanionWebhookSecret implements CompanionStore. A connection
// without a webhook URL has no secret to rotate.
func (m *volatileMemory) RotateCompanionWebhookSecret(ctx context.Context, workspaceID, companionID string) (IssuedCompanionConnection, error) {
	if _, err := RequireActor(ctx); err != nil {
		return IssuedCompanionConnection{}, err
	}
	workspaceID, companionID, err := NormalizeCompanionTarget(workspaceID, companionID)
	if err != nil {
		return IssuedCompanionConnection{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	record, err := m.companionRecordLocked(workspaceID, companionID)
	if err != nil {
		return IssuedCompanionConnection{}, err
	}
	if !record.Active() {
		return IssuedCompanionConnection{}, companionInvalid("a revoked connection takes no rotation")
	}
	if !record.WebhookConfigured {
		return IssuedCompanionConnection{}, companionInvalid("the connection has no webhook URL")
	}
	secret, envelope, err := MintCompanionWebhookSecret(m.companionKeyLocked(), workspaceID, record.ID)
	if err != nil {
		return IssuedCompanionConnection{}, err
	}
	record.WebhookSecretCiphertext, record.UpdatedAt = envelope, CompanionTime(time.Now())
	m.companions.connections[memoryScopedKey{workspace: workspaceID, id: record.ID}] = cloneCompanionRecord(record)
	m.appendCompanionAuditLocked(ctx, workspaceID, CompanionEventAudit{CompanionID: record.ID}, CompanionWebhookSecretRotatedEvent, record.UpdatedAt)
	return IssuedCompanionConnection{CompanionConnection: m.companionSummaryLocked(record), WebhookSecret: secret}, nil
}

// RevokeCompanionConnection implements CompanionStore. The roster stays
// readable as history; only the active handle claims are released.
func (m *volatileMemory) RevokeCompanionConnection(ctx context.Context, workspaceID, companionID string) (CompanionConnection, error) {
	if _, err := RequireActor(ctx); err != nil {
		return CompanionConnection{}, err
	}
	workspaceID, companionID, err := NormalizeCompanionTarget(workspaceID, companionID)
	if err != nil {
		return CompanionConnection{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	record, err := m.companionRecordLocked(workspaceID, companionID)
	if err != nil {
		return CompanionConnection{}, err
	}
	if !record.Active() {
		return m.companionSummaryLocked(record), nil
	}
	now := CompanionTime(time.Now())
	record.RevokedAt, record.UpdatedAt = &now, now
	for key, holder := range m.companions.activeHandles {
		if key.workspace == workspaceID && holder == record.ID {
			delete(m.companions.activeHandles, key)
		}
	}
	m.companions.connections[memoryScopedKey{workspace: workspaceID, id: record.ID}] = cloneCompanionRecord(record)
	m.appendCompanionAuditLocked(ctx, workspaceID, CompanionEventAudit{CompanionID: record.ID}, CompanionRevokedEvent, now)
	return m.companionSummaryLocked(record), nil
}

// VerifyCompanionToken implements CompanionStore. The workspace comes from
// the located connection, never from the caller.
func (m *volatileMemory) VerifyCompanionToken(_ context.Context, token string) (CompanionConnection, error) {
	companionID, ok := ParseCompanionToken(token)
	if !ok {
		return CompanionConnection{}, ErrCompanionUnauthorized
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	var found []CompanionConnectionRecord
	for key, record := range m.companions.connections {
		if key.id == companionID {
			found = append(found, record)
		}
	}
	if len(found) != 1 {
		return CompanionConnection{}, ErrCompanionUnauthorized
	}
	record := found[0]
	if !VerifyCompanionTokenHash(record.TokenSalt, record.TokenHash, token) || !record.Active() || !m.companionOwnerEligibleLocked(record.WorkspaceID, record.OwnerUserID) {
		return CompanionConnection{}, ErrCompanionUnauthorized
	}
	return m.companionSummaryLocked(record), nil
}

// ListCompanionWebhookTargets implements CompanionStore.
func (m *volatileMemory) ListCompanionWebhookTargets(_ context.Context, workspaceID, eventType string) ([]CompanionConnection, error) {
	workspaceID, err := NormalizeCompanionWorkspace(workspaceID)
	if err != nil {
		return nil, err
	}
	if !IsCompanionEventType(eventType) {
		return nil, companionInvalid("event_type is not a companion event type")
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := []CompanionConnection{}
	for key, record := range m.companions.connections {
		if key.workspace == workspaceID && CompanionWebhookTarget(record.CompanionConnection, eventType) && m.companionOwnerEligibleLocked(workspaceID, record.OwnerUserID) {
			out = append(out, m.companionSummaryLocked(record))
		}
	}
	SortCompanionConnections(out)
	return out, nil
}

// GetCompanionWebhookSecretForUse implements CompanionStore.
func (m *volatileMemory) GetCompanionWebhookSecretForUse(_ context.Context, workspaceID, companionID string) (string, error) {
	workspaceID, companionID, err := NormalizeCompanionTarget(workspaceID, companionID)
	if err != nil {
		return "", err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	record, err := m.companionRecordLocked(workspaceID, companionID)
	if err != nil {
		return "", err
	}
	if !record.Active() || !m.companionOwnerEligibleLocked(workspaceID, record.OwnerUserID) {
		return "", ErrCompanionUnauthorized
	}
	if len(record.WebhookSecretCiphertext) == 0 {
		return "", fmt.Errorf("%w: companion webhook signing secret", ErrNotFound)
	}
	return OpenCompanionWebhookSecret(m.companionKeyLocked(), workspaceID, record.ID, record.WebhookSecretCiphertext)
}

// RecordCompanionWebhookDelivery implements CompanionStore. It changes only
// the connection's delivery summary.
func (m *volatileMemory) RecordCompanionWebhookDelivery(_ context.Context, workspaceID, companionID string, status CompanionDeliveryStatus) error {
	workspaceID, companionID, err := NormalizeCompanionTarget(workspaceID, companionID)
	if err != nil {
		return err
	}
	status, err = NormalizeCompanionDelivery(status)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	record, err := m.companionRecordLocked(workspaceID, companionID)
	if err != nil {
		return err
	}
	if !CompanionDeliveryNewer(record.LastDelivery, status) {
		return nil
	}
	record.LastDelivery = &status
	m.companions.connections[memoryScopedKey{workspace: workspaceID, id: record.ID}] = cloneCompanionRecord(record)
	return nil
}
