package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
)

var ErrGitHubAppChanged = errors.New("workspace GitHub App changed; restart connection in workspace settings")

func ValidateWorkspaceGitHubApp(workspace string, app core.WorkspaceGitHubAppCredential) error {
	if strings.TrimSpace(workspace) == "" || app.AppID <= 0 || strings.TrimSpace(app.AppSlug) == "" || strings.TrimSpace(app.ClientID) == "" || strings.TrimSpace(app.PrivateKey) == "" {
		return errors.New("workspace GitHub App identity is incomplete")
	}
	return nil
}

// gitHubAppClockWait is the longest time that a connection waits for the clock.
// The workspace stays locked during the wait.
const gitHubAppClockWait = time.Second

// gitHubAppClockPause is the time between two clock readings of that wait.
const gitHubAppClockPause = 20 * time.Microsecond

// NextGitHubAppConnectedAt returns the connection time of an App that is being
// stored. The caller holds the workspace lock and passes the replaced
// connection's time, or the zero time when no App is stored.
//
// The connection time names the connection a webhook delivery was verified
// under, so no two connections of a workspace can share one. The databases keep
// microseconds. The function therefore waits until the clock shows a later
// microsecond than both the replaced connection and its own first reading. The
// first reading also covers a connection that was deleted a moment ago, which
// the caller can no longer see. It never invents a time ahead of the clock,
// because a delivery received before that time would not count.
func NextGitHubAppConnectedAt(ctx context.Context, clock func() time.Time, replaced time.Time) (time.Time, error) {
	reading := func() time.Time { return clock().UTC().Truncate(time.Microsecond) }
	last := reading()
	if replaced.After(last) {
		last = replaced
	}
	stalled := time.NewTimer(gitHubAppClockWait)
	defer stalled.Stop()
	for {
		if at := reading(); at.After(last) {
			return at, nil
		}
		select {
		case <-ctx.Done():
			return time.Time{}, ctx.Err()
		case <-stalled.C:
			return time.Time{}, fmt.Errorf("the clock did not pass the previous GitHub App connection: %w", ErrRetryable)
		case <-time.After(gitHubAppClockPause):
		}
	}
}

// GitHubDeliveryConnection returns the connection to store with a delivery.
// verifiedAt is the connection whose secret verified the delivery, and
// connectedAt is the current one, read under the workspace lock. It returns nil
// when they differ or no App is connected, and such a delivery never counts.
func GitHubDeliveryConnection(verifiedAt, connectedAt time.Time) *time.Time {
	if verifiedAt.IsZero() || !verifiedAt.Equal(connectedAt) {
		return nil
	}
	at := connectedAt.UTC()
	return &at
}

// CheckSecretReaderWorkspace is the first step of every reader that returns a
// stored secret in plaintext. It compares the workspace the caller names with
// the workspace bound to ctx, so a wrong or missing binding is refused before
// any lock, query, or decryption. A context without a binding is
// ErrWorkspaceRequired, and another workspace is ErrNotFound. An empty ID under
// a binding answers emptyID, because the readers differ there. The comparison
// is exact: a reader that accepts a padded ID trims it before the call. The
// webhook status and the delivery writes start with the same check, because they
// read or change the secret's and the deliveries' own workspace only.
func CheckSecretReaderWorkspace(ctx context.Context, workspaceID string, emptyID error) error {
	bound, ok := WorkspaceFromContext(ctx)
	if !ok {
		return ErrWorkspaceRequired
	}
	if workspaceID == "" {
		return emptyID
	}
	if workspaceID != bound {
		return ErrNotFound
	}
	return nil
}

func WorkspaceGitHubAppEvent(app core.WorkspaceGitHubAppStatus) map[string]any {
	return map[string]any{"workspace_id": app.WorkspaceID, "app_id": app.AppID, "app_slug": app.AppSlug, "installation_id": app.InstallationID, "installation_account": app.InstallationAccount}
}

// GitHubWebhookSecretSetEvent is the metadata-only workspace event a webhook
// secret write appends. Its payload never carries the secret.
const GitHubWebhookSecretSetEvent = "workspace.github_webhook_secret_set"

// GitHubWebhookStore owns the workspace's webhook secret and its accepted
// deliveries (req-quiet-idle-runtime AC-3.2, AC-3.3, AC-3.6;
// component-identity-membership, The webhook secret). Only
// GetWorkspaceGitHubWebhookSecretForUse returns the secret. That reader and the
// three delivery methods refuse a caller that is bound to another workspace or
// to none, before they read or write anything.
type GitHubWebhookStore interface {
	// SetWorkspaceGitHubWebhookSecret seals and stores the secret for a
	// workspace with a connected App; ErrNotFound without one.
	SetWorkspaceGitHubWebhookSecret(ctx context.Context, workspace, secret string) (time.Time, error)
	// GetWorkspaceGitHubWebhookSecretForUse returns the plaintext secret and
	// the connection time of the App it belongs to, from one read;
	// ErrNotFound when the workspace has none.
	GetWorkspaceGitHubWebhookSecretForUse(ctx context.Context, workspace string) (secret string, connectedAt time.Time, err error)
	// RecordGitHubWebhookDelivery records one accepted delivery and reports
	// false, writing nothing, when the ID is already recorded. verifiedAt is
	// the connection time that came with the secret that verified it. The
	// delivery counts in the status only while that connection is current,
	// and its ID is recorded either way.
	RecordGitHubWebhookDelivery(ctx context.Context, workspace, deliveryID, event string, receivedAt, verifiedAt time.Time) (bool, error)
	// ForgetGitHubWebhookDelivery removes one delivery so a redelivery of a
	// delivery whose application failed is accepted again.
	ForgetGitHubWebhookDelivery(ctx context.Context, workspace, deliveryID string) error
	// GitHubWebhookStatus reports the secret's presence and the time of the
	// last delivery accepted since the current App was connected. Without an
	// App no delivery counts.
	GitHubWebhookStatus(ctx context.Context, workspace string) (core.GitHubWebhookStatus, error)
}

// ValidateGitHubWebhookSecret refuses an empty or oversized secret.
func ValidateGitHubWebhookSecret(workspace, secret string) error {
	if strings.TrimSpace(workspace) == "" || strings.TrimSpace(secret) == "" || len(secret) > 1024 {
		return errors.New("GitHub webhook secret is incomplete")
	}
	return nil
}

// ValidateGitHubWebhookDelivery refuses a delivery without an ID or event.
func ValidateGitHubWebhookDelivery(workspace, deliveryID, event string) error {
	if strings.TrimSpace(workspace) == "" || strings.TrimSpace(deliveryID) == "" || strings.TrimSpace(event) == "" || len(deliveryID) > 255 || len(event) > 255 {
		return errors.New("GitHub webhook delivery is incomplete")
	}
	return nil
}

// GitHubWebhookSecretAAD is the additional data that binds a sealed webhook
// secret to its workspace, distinct from the App private key's.
func GitHubWebhookSecretAAD(workspace string) []byte {
	return []byte("workspace-webhook-secret:" + workspace)
}

// GitHubWebhookSecretEvent is the metadata-only payload of the secret event.
func GitHubWebhookSecretEvent(workspace string, appID int64, at time.Time) map[string]any {
	return map[string]any{"workspace_id": workspace, "app_id": appID, "set_at": at.UTC().Format(time.RFC3339Nano)}
}
