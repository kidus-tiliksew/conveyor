package store

import (
	"context"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"slices"
	"time"
)

type workspaceAppRecord struct {
	status core.WorkspaceGitHubAppStatus
	sealed gitHubAppKeyRecord
	// webhook is the sealed webhook secret, absent until one is set
	// (component-identity-membership, The webhook secret).
	webhook      *gitHubAppKeyRecord
	webhookSetAt time.Time
	// pendingInstallationID names the installation that the account and events
	// in status belong to while setup has not recorded one.
	pendingInstallationID int64
}

// gitHubWebhookDelivery is one recorded delivery. verifiedConnectedAt is the
// App connection it was verified under, and zero when it does not count.
type gitHubWebhookDelivery struct {
	receivedAt, verifiedConnectedAt time.Time
}

// visible is the status every read returns. It hides values held for an
// installation that setup has not recorded, and it shares no memory with the
// stored record.
func (r workspaceAppRecord) visible() core.WorkspaceGitHubAppStatus {
	status := r.status
	if r.pendingInstallationID != 0 {
		status.InstallationAccount, status.InstallationEvents = "", nil
	}
	status.InstallationEvents = slices.Clone(status.InstallationEvents)
	if status.InstallationRecordedAt != nil {
		at := *status.InstallationRecordedAt
		status.InstallationRecordedAt = &at
	}
	return status
}

func (m *volatileMemory) StoreWorkspaceGitHubApp(ctx context.Context, id string, app core.WorkspaceGitHubAppCredential) (core.WorkspaceGitHubAppStatus, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.WorkspaceGitHubAppStatus{}, err
	}
	if err := ValidateWorkspaceGitHubApp(id, app); err != nil {
		return core.WorkspaceGitHubAppStatus{}, err
	}
	m.lock()
	defer m.unlock()
	if _, ok := m.workspaces[id]; !ok {
		return core.WorkspaceGitHubAppStatus{}, ErrNotFound
	}
	sealed, err := m.sealGitHubAppKey("workspace-app:"+id, app.PrivateKey, app.AppSlug)
	if err != nil {
		return core.WorkspaceGitHubAppStatus{}, err
	}
	kind := "workspace.github_app_connected"
	replaced, ok := m.workspaceGitHubApps[id]
	if ok {
		kind = "workspace.github_app_replaced"
	}
	clock := m.gitHubAppClock
	if clock == nil {
		clock = time.Now
	}
	connectedAt, err := NextGitHubAppConnectedAt(ctx, clock, replaced.status.ConnectedAt)
	if err != nil {
		return core.WorkspaceGitHubAppStatus{}, err
	}
	status := core.WorkspaceGitHubAppStatus{Connected: true, WorkspaceID: id, AppID: app.AppID, AppSlug: app.AppSlug, ClientID: app.ClientID, ConnectedBy: ActorFromContext(ctx).ID, ConnectedAt: connectedAt}
	if m.workspaceGitHubApps == nil {
		m.workspaceGitHubApps = map[string]workspaceAppRecord{}
	}
	record := workspaceAppRecord{status: status, sealed: sealed}
	if app.WebhookSecret != "" {
		// A replacement App without a conversion secret drops the earlier one.
		webhook, sealErr := m.sealGitHubAppKey(string(GitHubWebhookSecretAAD(id)), app.WebhookSecret, app.AppSlug)
		if sealErr != nil {
			return core.WorkspaceGitHubAppStatus{}, sealErr
		}
		record.webhook, record.webhookSetAt = &webhook, status.ConnectedAt
	}
	m.workspaceGitHubApps[id] = record
	m.workspaceEventLocked(ctx, id, core.Event{Kind: kind, Payload: core.JSONPayload(WorkspaceGitHubAppEvent(status))})
	redact.RegisterSecret(app.PrivateKey, time.Time{})
	if app.WebhookSecret != "" {
		redact.RegisterSecret(app.WebhookSecret, time.Time{})
	}
	redact.BumpGitHubAppKeyGeneration()
	return status, nil
}
func (m *volatileMemory) RecordWorkspaceGitHubAppInstallation(ctx context.Context, id string, appID, installationID int64, account string) (core.WorkspaceGitHubAppStatus, error) {
	if _, err := RequireActor(ctx); err != nil {
		return core.WorkspaceGitHubAppStatus{}, err
	}
	m.lock()
	defer m.unlock()
	r, ok := m.workspaceGitHubApps[id]
	if !ok {
		return core.WorkspaceGitHubAppStatus{}, ErrNotFound
	}
	if r.status.AppID != appID {
		return core.WorkspaceGitHubAppStatus{}, ErrGitHubAppChanged
	}
	if installationID <= 0 {
		return core.WorkspaceGitHubAppStatus{}, ErrNotFound
	}
	now := time.Now().UTC()
	next := GitHubInstallationRecord{InstallationID: r.status.InstallationID, PendingID: r.pendingInstallationID, Account: r.status.InstallationAccount, Events: r.status.InstallationEvents}.AfterSetup(installationID, account)
	r.status.InstallationID = next.InstallationID
	r.status.InstallationAccount = next.Account
	r.status.InstallationEvents = next.Events
	r.status.InstallationRecordedAt = &now
	r.pendingInstallationID = next.PendingID
	m.workspaceGitHubApps[id] = r
	m.workspaceEventLocked(ctx, id, core.Event{Kind: "workspace.github_app_installation_recorded", Payload: core.JSONPayload(WorkspaceGitHubAppEvent(r.status))})
	return r.visible(), nil
}

func (m *volatileMemory) RecordGitHubInstallationFacts(ctx context.Context, id string, facts core.GitHubInstallationFacts) error {
	if err := CheckGitHubInstallationFacts(ctx, id, facts); err != nil {
		return err
	}
	m.lock()
	defer m.unlock()
	r, ok := m.workspaceGitHubApps[id]
	if !ok || r.status.AppID != facts.AppID || !r.status.ConnectedAt.Equal(facts.ConnectedAt) {
		return nil
	}
	switch {
	case r.status.InstallationID == facts.InstallationID:
		if facts.Account != "" {
			r.status.InstallationAccount = facts.Account
		}
	case r.status.InstallationID == 0 && facts.BeforeSetup:
		r.pendingInstallationID = facts.InstallationID
		r.status.InstallationAccount = facts.Account
	default:
		return nil
	}
	r.status.InstallationEvents = slices.Clone(facts.Events)
	m.workspaceGitHubApps[id] = r
	return nil
}
func (m *volatileMemory) GetWorkspaceGitHubAppStatus(_ context.Context, id string) (core.WorkspaceGitHubAppStatus, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if _, ok := m.workspaces[id]; !ok {
		return core.WorkspaceGitHubAppStatus{}, ErrNotFound
	}
	return m.workspaceGitHubApps[id].visible(), nil
}
func (m *volatileMemory) GetWorkspaceGitHubAppForUse(ctx context.Context, id string) (core.WorkspaceGitHubAppCredential, error) {
	if err := CheckSecretReaderWorkspace(ctx, id, ErrNotFound); err != nil {
		return core.WorkspaceGitHubAppCredential{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	r, ok := m.workspaceGitHubApps[id]
	if !ok {
		return core.WorkspaceGitHubAppCredential{}, ErrNotFound
	}
	pem, err := m.openGitHubAppKey(r.sealed)
	if err != nil {
		return core.WorkspaceGitHubAppCredential{}, err
	}
	redact.RegisterSecret(pem, time.Time{})
	return core.WorkspaceGitHubAppCredential{WorkspaceGitHubAppStatus: r.visible(), PrivateKey: pem}, nil
}
func (m *volatileMemory) DeleteWorkspaceGitHubApp(ctx context.Context, id string) error {
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	m.lock()
	defer m.unlock()
	if id == "" {
		return ErrNotFound
	}
	r, ok := m.workspaceGitHubApps[id]
	if !ok {
		return nil
	}
	delete(m.workspaceGitHubApps, id)
	m.workspaceEventLocked(ctx, id, core.Event{Kind: "workspace.github_app_disconnected", Payload: core.JSONPayload(WorkspaceGitHubAppEvent(r.visible()))})
	redact.BumpGitHubAppKeyGeneration()
	return nil
}

func (m *volatileMemory) SetWorkspaceGitHubWebhookSecret(ctx context.Context, id, secret string) (time.Time, error) {
	if _, err := RequireActor(ctx); err != nil {
		return time.Time{}, err
	}
	if err := ValidateGitHubWebhookSecret(id, secret); err != nil {
		return time.Time{}, err
	}
	m.lock()
	defer m.unlock()
	r, ok := m.workspaceGitHubApps[id]
	if !ok {
		return time.Time{}, ErrNotFound
	}
	sealed, err := m.sealGitHubAppKey(string(GitHubWebhookSecretAAD(id)), secret, r.status.AppSlug)
	if err != nil {
		return time.Time{}, err
	}
	at := time.Now().UTC()
	r.webhook, r.webhookSetAt = &sealed, at
	m.workspaceGitHubApps[id] = r
	m.workspaceEventLocked(ctx, id, core.Event{Kind: GitHubWebhookSecretSetEvent, Payload: core.JSONPayload(GitHubWebhookSecretEvent(id, r.status.AppID, at))})
	redact.RegisterSecret(secret, time.Time{})
	return at, nil
}

func (m *volatileMemory) GetWorkspaceGitHubWebhookSecretForUse(ctx context.Context, id string) (string, time.Time, error) {
	if err := CheckSecretReaderWorkspace(ctx, id, ErrNotFound); err != nil {
		return "", time.Time{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	r, ok := m.workspaceGitHubApps[id]
	if !ok || r.webhook == nil || m.archivedLocked(id) {
		return "", time.Time{}, ErrNotFound
	}
	secret, err := m.openGitHubAppKey(*r.webhook)
	if err != nil {
		return "", time.Time{}, err
	}
	redact.RegisterSecret(secret, time.Time{})
	return secret, r.status.ConnectedAt, nil
}

func (m *volatileMemory) RecordGitHubWebhookDelivery(ctx context.Context, id, deliveryID, event string, receivedAt, verifiedAt time.Time) (bool, error) {
	if err := CheckSecretReaderWorkspace(ctx, id, ErrNotFound); err != nil {
		return false, err
	}
	if err := ValidateGitHubWebhookDelivery(id, deliveryID, event); err != nil {
		return false, err
	}
	m.lock()
	defer m.unlock()
	if _, ok := m.workspaces[id]; !ok {
		return false, ErrNotFound
	}
	if m.gitHubWebhookDeliveries == nil {
		m.gitHubWebhookDeliveries = map[string]map[string]gitHubWebhookDelivery{}
	}
	deliveries := m.gitHubWebhookDeliveries[id]
	if deliveries == nil {
		deliveries = map[string]gitHubWebhookDelivery{}
		m.gitHubWebhookDeliveries[id] = deliveries
	}
	if _, seen := deliveries[deliveryID]; seen {
		return false, nil
	}
	delivery := gitHubWebhookDelivery{receivedAt: receivedAt.UTC().Truncate(time.Microsecond)}
	if at := GitHubDeliveryConnection(verifiedAt, m.workspaceGitHubApps[id].status.ConnectedAt); at != nil {
		delivery.verifiedConnectedAt = *at
	}
	deliveries[deliveryID] = delivery
	return true, nil
}

func (m *volatileMemory) ForgetGitHubWebhookDelivery(ctx context.Context, id, deliveryID string) error {
	if err := CheckSecretReaderWorkspace(ctx, id, ErrNotFound); err != nil {
		return err
	}
	m.lock()
	defer m.unlock()
	delete(m.gitHubWebhookDeliveries[id], deliveryID)
	return nil
}

func (m *volatileMemory) GitHubWebhookStatus(ctx context.Context, id string) (core.GitHubWebhookStatus, error) {
	if err := CheckSecretReaderWorkspace(ctx, id, ErrNotFound); err != nil {
		return core.GitHubWebhookStatus{}, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if _, ok := m.workspaces[id]; !ok {
		return core.GitHubWebhookStatus{}, ErrNotFound
	}
	var status core.GitHubWebhookStatus
	r, ok := m.workspaceGitHubApps[id]
	if !ok {
		return status, nil
	}
	if r.webhook != nil {
		at := r.webhookSetAt
		status.SecretConfigured, status.SecretSetAt = true, &at
	}
	for _, delivery := range m.gitHubWebhookDeliveries[id] {
		if delivery.verifiedConnectedAt.IsZero() || !delivery.verifiedConnectedAt.Equal(r.status.ConnectedAt) || delivery.receivedAt.Before(r.status.ConnectedAt) {
			continue
		}
		if status.LastDeliveryAt == nil || delivery.receivedAt.After(*status.LastDeliveryAt) {
			last := delivery.receivedAt
			status.LastDeliveryAt = &last
		}
	}
	return status, nil
}
