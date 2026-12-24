package store

import (
	"context"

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
	StagePreferenceStore
	NotificationStore
	ForumSubscriptionStore
	CrateStore
	EnvironmentStore
	FeedbackStore
	ReportStore
	ReplyLinkStore
	OAuthStore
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
	GetWorkspaceGitHubAppStatus(context.Context, string) (core.WorkspaceGitHubAppStatus, error)
	GetWorkspaceGitHubAppForUse(context.Context, string) (core.WorkspaceGitHubAppCredential, error)
	DeleteWorkspaceGitHubApp(context.Context, string) error
}
