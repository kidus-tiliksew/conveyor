package store

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/eventlog"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
)

// Backend is the complete store contract required by daemon and host CLI
// wiring. Each durable backend owns its own relational schema and
// transactions (DEC-51; component-persistence). Optional capability discovery is not deployment
// validation.
type Backend interface {
	ContextObservationStore
	VerificationStore
	Store
	monitor.Store
	IdentityProvisioner
	CallerIdentityStore
	OwnProfileStore
	MembershipStore
	InvitationSessionStore
	redact.SecretSource
	WorkspaceGitHubAppStore
	GitHubWebhookStore
	PersonalAccessTokenStore
	AgentActorOwnerStore
	WorkspaceControlStore
	WorkspaceArchiveStore
	StagePreferenceStore
	NotificationStore
	ForumSubscriptionStore
	CrateStore
	DecisionModeStore
	InterviewStore
	InterviewBuildStore
	VerificationKitProposalStore
	EnvironmentStore
	EnvironmentProposalStore
	FeedbackStore
	ReportStore
	ReplyLinkStore
	OAuthStore
	WorkOrderTokenStore
	CompanionStore
	ForumStore
	Close()
	ConfigureGitHubAppKeyEncryptionKey([]byte)
	BootstrapIdentity(context.Context, config.FirstOperatorIdentity, string) (bool, error)
	BootstrapWorkspaceConfig(context.Context, *config.Config) (bool, error)
	RuntimeConfig(context.Context, *config.Config) (*config.Config, error)
	WorkspaceConfig(context.Context) (config.VersionedDocument, error)
	UpdateWorkspaceConfig(context.Context, int64, *config.Config) (config.UpdateReceipt, error)
	VerifyPersonalAccessToken(context.Context, string) (core.IdentityUser, error)
	VerifyCredential(context.Context, string) (core.AuthenticatedCredential, error)
	ReconcileQueuedTasks(context.Context) (int, error)
	ReconcileBlueprintClosures(context.Context) (int, error)
	// RecordLifecycleHistoryCorrections audits the bound workspace's lifecycle
	// history and appends one task.history_corrected event for each violation
	// that has none. It returns how many it appended, and appends all or none.
	RecordLifecycleHistoryCorrections(context.Context) (int, error)
	Log() eventlog.Store
	// Changes is the hub on which the backend publishes committed change
	// notices (component-persistence, Change notices; DEC-99(1)).
	Changes() *changes.Hub
	// EnablePeers turns on cross-daemon change notification and reports
	// whether the backend notifies other daemons itself. False means the
	// daemon tails each workspace on the peer schedule (DEC-99(2), (3)).
	EnablePeers(context.Context) bool
}

// WorkspaceGitHubAppStore owns encrypted app identity and secret-free status.
// Only GetWorkspaceGitHubAppForUse returns the private key (DEC-59).
type WorkspaceGitHubAppStore interface {
	StoreWorkspaceGitHubApp(context.Context, string, core.WorkspaceGitHubAppCredential) (core.WorkspaceGitHubAppStatus, error)
	RecordWorkspaceGitHubAppInstallation(context.Context, string, int64, int64, string) (core.WorkspaceGitHubAppStatus, error)
	// RecordGitHubInstallationFacts records the account name and events of one
	// signed installation message. A message that arrives before setup is held
	// and stays out of every read until setup records the same installation. A
	// message for another installation, App or connection changes nothing and is
	// no error.
	RecordGitHubInstallationFacts(context.Context, string, core.GitHubInstallationFacts) error
	GetWorkspaceGitHubAppStatus(context.Context, string) (core.WorkspaceGitHubAppStatus, error)
	GetWorkspaceGitHubAppForUse(context.Context, string) (core.WorkspaceGitHubAppCredential, error)
	DeleteWorkspaceGitHubApp(context.Context, string) error
}

// GitHubInstallationRecord is what a store keeps about an App's installation.
// PendingID names the installation that Account and Events belong to while
// setup has not recorded one, and it is zero otherwise.
type GitHubInstallationRecord struct {
	InstallationID int64
	PendingID      int64
	Account        string
	Events         []string
}

// AfterSetup returns the record that setup leaves for installationID, with the
// owner setup resolved, or an empty owner when the installation covers no
// repository. Values that a message supplied for the same installation stay,
// because GitHub often sends that message before setup finishes. Values of any
// other installation go.
func (r GitHubInstallationRecord) AfterSetup(installationID int64, owner string) GitHubInstallationRecord {
	next := GitHubInstallationRecord{InstallationID: installationID, Account: owner}
	switch {
	case r.InstallationID == installationID:
		next.Events = r.Events
		if owner == "" {
			next.Account = r.Account
		}
	case r.InstallationID == 0 && r.PendingID == installationID:
		next.Events = r.Events
		if r.Account != "" {
			next.Account = r.Account
		}
	}
	return next
}

// CheckGitHubInstallationFacts is the first step of every store's facts write.
// It refuses a context that is not bound to the named workspace before any
// access, and facts that name no App or installation.
func CheckGitHubInstallationFacts(ctx context.Context, workspace string, facts core.GitHubInstallationFacts) error {
	if err := CheckSecretReaderWorkspace(ctx, workspace, ErrNotFound); err != nil {
		return err
	}
	if _, err := RequireActor(ctx); err != nil {
		return err
	}
	if facts.AppID <= 0 || facts.InstallationID <= 0 {
		return errors.New("GitHub installation facts name no App or installation")
	}
	return nil
}

// EncodeGitHubInstallationEvents returns the stored form of the events. Nil
// stays NULL, so unknown events never read back as a known empty list.
func EncodeGitHubInstallationEvents(events []string) (*string, error) {
	if events == nil {
		return nil, nil
	}
	raw, err := json.Marshal(events)
	if err != nil {
		return nil, err
	}
	encoded := string(raw)
	return &encoded, nil
}

// DecodeGitHubInstallationEvents reads the stored form back.
func DecodeGitHubInstallationEvents(encoded *string) ([]string, error) {
	if encoded == nil {
		return nil, nil
	}
	events := []string{}
	if err := json.Unmarshal([]byte(*encoded), &events); err != nil {
		return nil, errors.New("stored GitHub installation events are unreadable")
	}
	return events, nil
}
