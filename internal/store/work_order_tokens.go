package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

// Work-order tokens let a person hand one work order to a worker sandbox
// without handing over their own credential. The store keeps only the
// SHA-256 digest of each token and its non-secret scope. Whether a token
// still works is decided from that scope and the live order on every use, so
// every order transition that ends or replaces an attempt ends its tokens in
// the same commit, without a sweep.

const (
	// DefaultWorkOrderTokenTTL is the lifetime of a token whose issuer names
	// none.
	DefaultWorkOrderTokenTTL = 30 * time.Minute
	// MaxWorkOrderTokenTTL bounds every token's lifetime.
	MaxWorkOrderTokenTTL = time.Hour
	// workOrderTokenIDPrefix starts the public ID, which is not a secret.
	workOrderTokenIDPrefix = "wot_"
	// workOrderTokenSecretBytes is the random part of a token's secret.
	workOrderTokenSecretBytes = 32
)

var (
	// ErrWorkOrderTokenIneligible refuses an issue for an order that is not
	// queued and not the issuer's own live claim, or whose deadline leaves no
	// lifetime.
	ErrWorkOrderTokenIneligible = errors.New("work order token: the order is not queued and is not your own live claim")
	// ErrWorkOrderTokenBindingLost refuses a claim whose token was revoked,
	// expired, or already bound between admission and the claim's write. The
	// claim then changes nothing.
	ErrWorkOrderTokenBindingLost = errors.New("work order token: the token no longer admits this claim")
)

// WorkOrderToken is the stored, non-secret record of one token.
// AttemptID is empty while the token waits for the claim of a queued order,
// and names the claim's attempt after it.
type WorkOrderToken struct {
	ID           string    `json:"token_id"`
	WorkspaceID  string    `json:"workspace_id"`
	WorkOrderID  string    `json:"work_order_id"`
	IssuerUserID string    `json:"issuer_user_id"`
	AttemptID    string    `json:"attempt_id,omitempty"`
	IssuedAt     time.Time `json:"issued_at"`
	ExpiresAt    time.Time `json:"expires_at"`
	RevokedAt    time.Time `json:"revoked_at,omitzero"`
}

// Revoked reports whether the token was revoked.
func (t WorkOrderToken) Revoked() bool { return !t.RevokedAt.IsZero() }

// WorkOrderTokenIssue asks for one token. The workspace comes from the
// context. TTL zero takes DefaultWorkOrderTokenTTL.
type WorkOrderTokenIssue struct {
	WorkOrderID  string
	IssuerUserID string
	TTL          time.Duration
}

// IssuedWorkOrderToken is the only value that ever holds a token's secret.
type IssuedWorkOrderToken struct {
	Token  WorkOrderToken
	Secret string
}

// WorkOrderTokenStore persists work-order tokens. Every backend applies the
// same rules through the helpers in this file.
type WorkOrderTokenStore interface {
	// IssueWorkOrderToken issues one token for an order of the context's
	// workspace. It serializes with the order's claim: a queued order gets
	// an unbound token, the issuer's own live claim gets a token bound to its
	// attempt, and any other order is refused with
	// ErrWorkOrderTokenIneligible. An order outside the workspace answers
	// ErrNotFound.
	IssueWorkOrderToken(context.Context, WorkOrderTokenIssue) (IssuedWorkOrderToken, error)
	// ResolveWorkOrderToken finds the token whose secret is presented, by its
	// digest alone. An unknown, revoked, or expired token, or one whose issuer
	// is no longer active, answers core.ErrInvalidCredential. The caller still
	// judges the live order with WorkOrderTokenAdmitsOrder.
	ResolveWorkOrderToken(context.Context, string) (WorkOrderToken, error)
	// RevokeWorkOrderToken revokes the token of the exact workspace, order,
	// and token ID. A repeated revocation succeeds and changes nothing. A
	// tuple that names no token answers ErrNotFound.
	RevokeWorkOrderToken(ctx context.Context, workOrderID, tokenID string) error
}

// NewWorkOrderTokenMaterial returns a fresh public ID, secret, and the digest
// that is the only stored form of the secret. The ID and the secret come
// from separate random reads, so one never reveals the other.
func NewWorkOrderTokenMaterial() (id, secret string, digest []byte, err error) {
	idBytes := make([]byte, 16)
	if _, err = rand.Read(idBytes); err != nil {
		return "", "", nil, fmt.Errorf("work order token id: %w", err)
	}
	secretBytes := make([]byte, workOrderTokenSecretBytes)
	if _, err = rand.Read(secretBytes); err != nil {
		return "", "", nil, fmt.Errorf("work order token secret: %w", err)
	}
	secret = core.WorkOrderTokenPrefix + base64.RawURLEncoding.EncodeToString(secretBytes)
	return workOrderTokenIDPrefix + hex.EncodeToString(idBytes), secret, WorkOrderTokenDigest(secret), nil
}

// WorkOrderTokenDigest is the stored lookup key of a token's secret.
func WorkOrderTokenDigest(secret string) []byte {
	sum := sha256.Sum256([]byte(secret))
	return sum[:]
}

// WellFormedWorkOrderToken reports whether value has the exact shape that
// NewWorkOrderTokenMaterial gives, so a malformed value is refused without a
// lookup.
func WellFormedWorkOrderToken(value string) bool {
	body, ok := strings.CutPrefix(value, core.WorkOrderTokenPrefix)
	if !ok || len(body) != base64.RawURLEncoding.EncodedLen(workOrderTokenSecretBytes) {
		return false
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(body)
	return err == nil && len(decoded) == workOrderTokenSecretBytes
}

// WorkOrderTokenTTL returns the lifetime an issue asks for, or an error when
// it is outside one second to MaxWorkOrderTokenTTL.
func WorkOrderTokenTTL(requested time.Duration) (time.Duration, error) {
	if requested == 0 {
		return DefaultWorkOrderTokenTTL, nil
	}
	if requested < time.Second || requested > MaxWorkOrderTokenTTL {
		return 0, fmt.Errorf("ttl_seconds must be between 1 and %d", int(MaxWorkOrderTokenTTL/time.Second))
	}
	return requested, nil
}

// PlanWorkOrderTokenIssue decides an issue against the order read under the
// order's lock. It returns the attempt the token binds to, empty for a queued
// order, and the token's expiry: the requested lifetime, cut at the order's
// execution deadline when it has one.
func PlanWorkOrderTokenIssue(order core.WorkOrder, issuerUserID string, ttl time.Duration, now time.Time) (attemptID string, expiresAt time.Time, err error) {
	ttl, err = WorkOrderTokenTTL(ttl)
	if err != nil {
		return "", time.Time{}, err
	}
	// A stored stale order reads and claims as queued, so it takes a token
	// as a queued order does.
	order = NormalizeLegacyStaleWorkOrder(order, now)
	switch {
	case order.State == core.WorkOrderQueued && order.AttemptID == "":
	case order.State == core.WorkOrderClaimed && order.CompanionID == "" && order.ClaimantID == core.TaskRunClaimantID(issuerUserID) &&
		order.AttemptID != "" && order.LeaseExpiresAt.After(now):
		attemptID = order.AttemptID
	default:
		return "", time.Time{}, ErrWorkOrderTokenIneligible
	}
	expiresAt = now.Add(ttl).UTC()
	if !order.ExecutionDeadline.IsZero() && order.ExecutionDeadline.Before(expiresAt) {
		expiresAt = order.ExecutionDeadline.UTC()
	}
	// Every backend keeps microseconds, so the returned expiry is the stored one.
	expiresAt = expiresAt.Truncate(time.Microsecond)
	if !expiresAt.After(now) {
		return "", time.Time{}, ErrWorkOrderTokenIneligible
	}
	return attemptID, expiresAt, nil
}

// WorkOrderTokenNow is the issue time every backend stores: UTC with
// microseconds.
func WorkOrderTokenNow() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }

// WorkOrderTokenUsable reports whether the stored token itself still works
// at now: it is not revoked and has not expired. The expiry instant itself
// already fails.
func WorkOrderTokenUsable(token WorkOrderToken, now time.Time) bool {
	return !token.Revoked() && now.Before(token.ExpiresAt)
}

// WorkOrderTokenAdmitsOrder reports whether the token admits a call on the
// live order at now. An unbound token works only while its order is queued,
// and only to claim it. A bound token works only while its exact attempt
// holds a live claim. Any release, requeue, expiry, timeout, preemption,
// submission, or closure changes the order's state or attempt, so the token
// stops working in the commit of that transition.
func WorkOrderTokenAdmitsOrder(token WorkOrderToken, order core.WorkOrder, now time.Time) bool {
	if !WorkOrderTokenUsable(token, now) || token.WorkOrderID != order.ID {
		return false
	}
	if token.AttemptID == "" {
		return order.State == core.WorkOrderQueued && order.AttemptID == ""
	}
	return order.State == core.WorkOrderClaimed && order.AttemptID == token.AttemptID && order.LeaseExpiresAt.After(now)
}

// CheckWorkOrderTokenIssue checks an issue's fields before any store access.
func CheckWorkOrderTokenIssue(ctx context.Context, issue WorkOrderTokenIssue) (string, error) {
	workspace, ok := WorkspaceFromContext(ctx)
	if !ok || strings.TrimSpace(workspace) == "" {
		return "", ErrWorkspaceRequired
	}
	if strings.TrimSpace(issue.WorkOrderID) == "" || strings.TrimSpace(issue.IssuerUserID) == "" {
		return "", fmt.Errorf("%w: work order token issue names no order or issuer", ErrNotFound)
	}
	if _, err := WorkOrderTokenTTL(issue.TTL); err != nil {
		return "", err
	}
	return workspace, nil
}

// ErrWorkOrderTokenEnded refuses a store call made under a work-order token
// that no longer works: it was revoked or expired, its issuer is inactive or
// may no longer claim work in the workspace, or its order moved on to another
// attempt. The call changes nothing.
var ErrWorkOrderTokenEnded = errors.New("work order token: this token no longer admits its order")

// WorkOrderTokenBinding names the token that authenticated a request. A
// context that carries one makes every store transaction of that request
// check the token again before it reads or writes, so a revocation that
// commits after the request's first check still stops its later writes.
type WorkOrderTokenBinding struct {
	TokenID     string
	WorkspaceID string
	WorkOrderID string
}

type workOrderTokenBindingKey struct{}

// WithWorkOrderTokenBinding returns ctx bound to one token.
func WithWorkOrderTokenBinding(ctx context.Context, binding WorkOrderTokenBinding) context.Context {
	return context.WithValue(ctx, workOrderTokenBindingKey{}, binding)
}

// WithoutWorkOrderTokenBinding returns ctx with no token binding, for a
// transaction that checks its token itself in a fixed lock order.
func WithoutWorkOrderTokenBinding(ctx context.Context) context.Context {
	return context.WithValue(ctx, workOrderTokenBindingKey{}, WorkOrderTokenBinding{})
}

// WorkOrderTokenBindingFromContext returns the token a context is bound to.
func WorkOrderTokenBindingFromContext(ctx context.Context) (WorkOrderTokenBinding, bool) {
	binding, ok := ctx.Value(workOrderTokenBindingKey{}).(WorkOrderTokenBinding)
	return binding, ok && binding.TokenID != ""
}

// WorkOrderTokenAuthority is what a store reads about one token in a single
// statement: the token, its issuer's status and live role in the token's
// workspace, and the order's current and last attempt.
type WorkOrderTokenAuthority struct {
	Token              WorkOrderToken
	IssuerActive       bool
	IssuerRole         core.WorkspaceRole
	OrderAttemptID     string
	OrderLastAttemptID string
}

// CheckWorkOrderTokenAuthority is the one rule every store applies when it
// resolves a token and inside each transaction of a bound request. A bound
// token works while its attempt is the order's current or last attempt, so a
// request whose own write just ended the attempt can still finish its
// follow-up reads, and a later attempt never revives it. A claim that ends
// an attempt is refused by the claim checks of each command.
func CheckWorkOrderTokenAuthority(authority WorkOrderTokenAuthority, now time.Time) error {
	token := authority.Token
	if !WorkOrderTokenUsable(token, now) || !authority.IssuerActive || !core.RoleAllows(authority.IssuerRole, core.CapabilityClaimWork) {
		return ErrWorkOrderTokenEnded
	}
	if token.AttemptID != "" && token.AttemptID != authority.OrderAttemptID && token.AttemptID != authority.OrderLastAttemptID {
		return ErrWorkOrderTokenEnded
	}
	return nil
}
