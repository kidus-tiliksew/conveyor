package store

import (
	"context"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

var _ WorkOrderTokenStore = (*volatileMemory)(nil)

// IssueWorkOrderToken implements WorkOrderTokenStore. The memory mutex
// serializes the issue with every claim of the order.
func (m *volatileMemory) IssueWorkOrderToken(ctx context.Context, issue WorkOrderTokenIssue) (IssuedWorkOrderToken, error) {
	workspace, err := CheckWorkOrderTokenIssue(ctx, issue)
	if err != nil {
		return IssuedWorkOrderToken{}, err
	}
	id, secret, digest, err := NewWorkOrderTokenMaterial()
	if err != nil {
		return IssuedWorkOrderToken{}, err
	}
	m.mu.Lock()
	defer m.unlock()
	order, ok := m.workOrders[issue.WorkOrderID]
	if !ok || m.tasks[order.TaskID].Workspace != workspace {
		return IssuedWorkOrderToken{}, fmt.Errorf("work order %s: %w", issue.WorkOrderID, ErrNotFound)
	}
	if !m.userActive(issue.IssuerUserID) {
		return IssuedWorkOrderToken{}, ErrWorkOrderTokenIneligible
	}
	now := WorkOrderTokenNow()
	attemptID, expiresAt, err := PlanWorkOrderTokenIssue(order, issue.IssuerUserID, issue.TTL, now)
	if err != nil {
		return IssuedWorkOrderToken{}, err
	}
	token := WorkOrderToken{
		ID: id, WorkspaceID: workspace, WorkOrderID: order.ID, IssuerUserID: issue.IssuerUserID,
		AttemptID: attemptID, IssuedAt: now, ExpiresAt: expiresAt,
	}
	m.putWorkOrderTokenLocked(hex.EncodeToString(digest), token)
	return IssuedWorkOrderToken{Token: token, Secret: secret}, nil
}

// ResolveWorkOrderToken implements WorkOrderTokenStore.
func (m *volatileMemory) ResolveWorkOrderToken(_ context.Context, secret string) (WorkOrderToken, error) {
	if !WellFormedWorkOrderToken(secret) {
		return WorkOrderToken{}, core.ErrInvalidCredential
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	token, ok := m.workOrderTokens[hex.EncodeToString(WorkOrderTokenDigest(secret))]
	if !ok || CheckWorkOrderTokenAuthority(m.workOrderTokenAuthority(token), time.Now()) != nil {
		return WorkOrderToken{}, core.ErrInvalidCredential
	}
	return token, nil
}

// RevokeWorkOrderToken implements WorkOrderTokenStore.
func (m *volatileMemory) RevokeWorkOrderToken(ctx context.Context, workOrderID, tokenID string) error {
	workspace, ok := WorkspaceFromContext(ctx)
	if !ok || strings.TrimSpace(workspace) == "" {
		return ErrWorkspaceRequired
	}
	m.mu.Lock()
	defer m.unlock()
	for _, digest := range m.workOrderTokensByOrder[memoryScopedKey{workspace: workspace, id: workOrderID}] {
		token := m.workOrderTokens[digest]
		if token.ID != tokenID {
			continue
		}
		if !token.Revoked() {
			token.RevokedAt = time.Now().UTC()
			m.workOrderTokens[digest] = token
		}
		return nil
	}
	return fmt.Errorf("work order token: %w", ErrNotFound)
}

// WorkOrderTokenForTest returns the stored record of one token, for tests
// that prove what the store keeps.
func (m *volatileMemory) WorkOrderTokenForTest(secret string) (WorkOrderToken, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	token, ok := m.workOrderTokens[hex.EncodeToString(WorkOrderTokenDigest(secret))]
	return token, ok
}

func (m *memory) putWorkOrderTokenLocked(digest string, token WorkOrderToken) {
	if m.workOrderTokens == nil {
		m.workOrderTokens = map[string]WorkOrderToken{}
		m.workOrderTokensByOrder = map[memoryScopedKey][]string{}
	}
	key := memoryScopedKey{workspace: token.WorkspaceID, id: token.WorkOrderID}
	m.workOrderTokens[digest] = token
	m.workOrderTokensByOrder[key] = append(m.workOrderTokensByOrder[key], digest)
}

// checkClaimWorkOrderTokenLocked runs before a claim's first write. A claim
// that a token authenticates needs that token still unbound and usable.
func (m *memory) checkClaimWorkOrderTokenLocked(workspace string, order core.WorkOrder, claim core.WorkOrderClaim, now time.Time) error {
	if claim.WorkOrderTokenID == "" {
		return nil
	}
	for _, digest := range m.workOrderTokensByOrder[memoryScopedKey{workspace: workspace, id: order.ID}] {
		token := m.workOrderTokens[digest]
		if token.ID == claim.WorkOrderTokenID && token.AttemptID == "" && WorkOrderTokenUsable(token, now) {
			return nil
		}
	}
	return ErrWorkOrderTokenBindingLost
}

// bindClaimWorkOrderTokensLocked binds the claim's own token to the new
// attempt and revokes every other unbound token of the order, so no token
// issued before this claim can claim a later requeue.
func (m *memory) bindClaimWorkOrderTokensLocked(workspace string, order core.WorkOrder, claim core.WorkOrderClaim, now time.Time) {
	for _, digest := range m.workOrderTokensByOrder[memoryScopedKey{workspace: workspace, id: order.ID}] {
		token := m.workOrderTokens[digest]
		if token.AttemptID != "" || token.Revoked() {
			continue
		}
		if claim.WorkOrderTokenID != "" && token.ID == claim.WorkOrderTokenID {
			token.AttemptID = order.AttemptID
		} else {
			token.RevokedAt = now
		}
		m.workOrderTokens[digest] = token
	}
}

// revokeIssuerWorkOrderTokensLocked revokes every live token a person
// issued, so a later reactivation restores none of them.
func (m *memory) revokeIssuerWorkOrderTokensLocked(userID string, now time.Time) {
	for digest, token := range m.workOrderTokens {
		if token.IssuerUserID == userID && !token.Revoked() {
			token.RevokedAt = now
			m.workOrderTokens[digest] = token
		}
	}
}

// checkWorkOrderTokenLocked runs under m.mu in each claim-bound command of a
// request that a work-order token authenticated, before the command changes
// anything. A revocation takes the same mutex, so it lands before the check
// or after the command.
func (m *memory) checkWorkOrderTokenLocked(ctx context.Context) error {
	binding, bound := WorkOrderTokenBindingFromContext(ctx)
	if !bound {
		return nil
	}
	if m.workOrderTokenAuthorityLocked == nil {
		return ErrWorkOrderTokenEnded
	}
	authority, found := m.workOrderTokenAuthorityLocked(binding)
	if !found {
		return ErrWorkOrderTokenEnded
	}
	return CheckWorkOrderTokenAuthority(authority, time.Now())
}

// workOrderTokenAuthority builds the live authority of one token from the
// memory maps. The caller holds m.mu.
func (m *volatileMemory) workOrderTokenAuthority(token WorkOrderToken) WorkOrderTokenAuthority {
	authority := WorkOrderTokenAuthority{Token: token, IssuerActive: m.userActive(token.IssuerUserID)}
	if binding, ok := m.memberships[memoryScopedKey{workspace: token.WorkspaceID, id: token.IssuerUserID}]; ok && !m.archivedLocked(token.WorkspaceID) {
		authority.IssuerRole = binding.Role
	}
	if order, ok := m.workOrders[token.WorkOrderID]; ok && m.tasks[order.TaskID].Workspace == token.WorkspaceID {
		authority.OrderAttemptID, authority.OrderLastAttemptID = order.AttemptID, order.LastAttemptID
	}
	return authority
}

func (m *volatileMemory) workOrderTokenAuthorityByBinding(binding WorkOrderTokenBinding) (WorkOrderTokenAuthority, bool) {
	for _, digest := range m.workOrderTokensByOrder[memoryScopedKey{workspace: binding.WorkspaceID, id: binding.WorkOrderID}] {
		if token := m.workOrderTokens[digest]; token.ID == binding.TokenID {
			return m.workOrderTokenAuthority(token), true
		}
	}
	return WorkOrderTokenAuthority{}, false
}
