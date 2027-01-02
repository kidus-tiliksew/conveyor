// Package httpapi is the Phase 2 control-plane REST + SSE surface and embedded
// activity/review SPA (component-http-api). Mutations are authenticated and
// recorded with actor identity in the append-only event stream.
package httpapi

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"mime/multipart"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/kidus-tiliksew/conveyor/internal/changes"
	"github.com/kidus-tiliksew/conveyor/internal/companions"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/feedback"
	"github.com/kidus-tiliksew/conveyor/internal/forum"
	"github.com/kidus-tiliksew/conveyor/internal/mailer"
	"github.com/kidus-tiliksew/conveyor/internal/monitor"
	"github.com/kidus-tiliksew/conveyor/internal/nextaction"
	"github.com/kidus-tiliksew/conveyor/internal/notifications"
	"github.com/kidus-tiliksew/conveyor/internal/planning"
	"github.com/kidus-tiliksew/conveyor/internal/redact"
	"github.com/kidus-tiliksew/conveyor/internal/releaseinfo"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

type Server struct {
	mcpReads        mcpReadCache
	nextActionClock func() time.Time
	// documentVersions holds parsed immutable document versions for section
	// reads and search (mcp_document_cache.go).
	documentVersions mcpDocumentCache
	// mergeReadiness bounds merge-readiness reads of task detail and next
	// actions (component-http-api, Request-scoped detail reads).
	mergeReadiness mergeReadinessCache
	// attention serves the workspace attention count the badge reads from a
	// cache bounded by attentionCountReuse (attention_count.go).
	attention *attentionCountCache
	// readMemo caches the encoded bytes of repeated list reads for at most
	// readMemoLifetime, on one generation invalidated by every hub notice
	// (read_memo.go; DEC-140(3); component-next-action invariant 58).
	readMemo    *readMemo
	Store       store.Store
	Credentials CredentialVerifier
	// Release is the build-injected binary identity reported by /v1/version.
	Release                  string
	planningBundleMu         sync.Mutex
	planningBundleDispatched map[string]struct{}
	passwordLimiterOnce      sync.Once
	passwordLimiter          *passwordAttemptLimiter
	// feedbackLimiter keeps the 5-second rule of the signal route.
	// feedbackClock and feedbackKeyTimeout replace the route's clock and the
	// bound of its key check in tests.
	feedbackLimiterOnce sync.Once
	feedbackLimiter     *feedbackLimiter
	// feedbackReportLimiter keeps the 5-second rule of the report route with
	// a state of its own, so a report request and a signal of one key do not
	// delay each other (component-feedback-reports invariant 10).
	feedbackReportLimiterOnce sync.Once
	feedbackReportLimiter     *feedbackLimiter
	feedbackClock             func() time.Time
	// feedbackLinkingAsked, when set by a test, observes each report a read
	// asks the linking job for (component-feedback-reports invariant 15).
	feedbackLinkingAsked func(workspace, reportID string)
	// feedbackReportsListed, when set by a test, observes each store list
	// list_feedback_reports makes, with the page the store answered
	// (component-feedback-reports invariant 24).
	feedbackReportsListed func(query store.FeedbackReportQuery, page store.FeedbackReportPage)
	// feedbackFixAsked, when set by a test, observes each report a read asks
	// the fix check for, and feedbackFixReads each store read the fix status
	// of one answer makes (component-feedback-reports invariants 30 and 31).
	feedbackFixAsked   func(workspace, reportID string)
	feedbackFixReads   func(read string)
	feedbackKeyTimeout time.Duration
	// feedbackWork runs resolving and comparing in the background, after the
	// signal route answers and when a read finds an answer missing.
	// feedbackForge replaces the workspace App's GitHub reads in tests.
	feedbackWorkOnce sync.Once
	feedbackWork     *feedbackWorker
	// feedbackNotifications runs off-request feedback report and reply-link
	// notifications on eight shared nonblocking slots with no backlog
	// (component-operator-notifications v6 invariants 11, 14, and 20;
	// DEC-171(4)). feedbackNotificationTimeout replaces the 30-second job
	// deadline in tests.
	feedbackNotificationsOnce   sync.Once
	feedbackNotifications       *feedbackNotificationRunner
	feedbackNotificationTimeout time.Duration
	feedbackForge               feedback.Forge
	// feedbackForgeFor replaces the token-bound GitHub reads in tests that
	// exercise the installation token request.
	feedbackForgeFor func(token, identity string) feedback.Forge
	// historyCursors signs task history cursors under a key drawn once per
	// process; tests may install a codec before first use (task 261015-3721c6).
	historyCursorsOnce sync.Once
	historyCursors     *taskHistoryCursorCodec
	historyCursorsErr  error
	// taskEventStreamTicks is an extra wake source for the notify stream in
	// tests: each tick makes it read its fingerprint as a notice would.
	taskEventStreamTicks func() (<-chan time.Time, func())
	// Changes is the backend's change-notice hub. Task event streams and the
	// workspace change stream subscribe to it and read only on a notice
	// (component-http-api, "When a task stream reads"; DEC-99(1)). NewServer
	// sets it from a store that exposes Changes().
	Changes *changes.Hub
	// StreamKeepalive replaces the 25-second keep-alive ticker of every
	// stream in tests; nil selects time.NewTicker.
	StreamKeepalive func() (<-chan time.Time, func())
	// Repos is the set of valid repo names; nil skips validation.
	Repos []string
	// multipartTaskIntakeLimit overrides maxMultipartTaskIntakeBytes in tests;
	// zero selects the production bound.
	multipartTaskIntakeLimit int64
	// OnCreate is invoked with each created task's ID (the dispatcher's
	// Enqueue). Nil means tasks queue without dispatch (tests).
	OnCreate func(context.Context, string)
	// GenerateTaskTitle uses the trusted control-plane AI integration for a
	// task intake that states no title. Nil then fails closed instead of
	// persisting an untitled task (req-intake-and-triage AC-1.1, AC-1.3).
	GenerateTaskTitle func(context.Context, core.Task) (string, error)
	// OnIntervention validates fresh authoritative state and advances the gate.
	// Plan-revision decisions are committed first because their dispatched
	// work-order context is derived from the durable intervention record.
	OnIntervention func(context.Context, core.Task, core.Job, core.Intervention) error
	// OnApproveCratePlan approves one crate member's plan, named by crate ID,
	// task ID, and reason. It reports whether the approval committed, also
	// when a later step failed (req-task-plan-state AC-3.6).
	OnApproveCratePlan func(ctx context.Context, crateID, taskID, reason string) (bool, error)
	// OnMerge performs and authoritatively confirms the final forge merge.
	OnMerge func(context.Context, core.Task, core.Actor) error
	// OnGateMerge is the one-act operator merge at the merge_approval gate,
	// run as the acting operator (DEC-64(1); component-submission-merge).
	OnGateMerge func(context.Context, core.Task, core.Actor) (core.Task, error)
	// OnRecordApproval records the acting person's approval of an enforcing
	// task's reviewed head, and OnWaiveAuthorApproval records a non-author's
	// waiver of the trusted author's approval (req-risk-based-review AC-8.3,
	// AC-8.5; component-risk-review invariants 22 and 23).
	OnRecordApproval      func(ctx context.Context, task core.Task, actor core.Actor, head string) (store.ApprovalEvaluation, error)
	OnWaiveAuthorApproval func(ctx context.Context, task core.Task, actor core.Actor, head, reason string) (store.ApprovalEvaluation, bool, error)
	// OnReadKitChanges compares a task's pull request with the approved kits,
	// OnApproveKitChanges records the person's approval of that change, and
	// OnRejectKitChanges sends the task back with the person's reason.
	OnReadKitChanges    func(context.Context, core.Task) (dispatch.VerificationKitChanges, error)
	OnApproveKitChanges func(context.Context, core.Task, dispatch.VerificationKitChangeDecision) (dispatch.VerificationKitChanges, error)
	OnRejectKitChanges  func(context.Context, core.Task, dispatch.VerificationKitChangeDecision) (core.Task, error)
	OnMergeReadiness    func(context.Context, core.Task) (dispatch.MergeReadiness, error)
	// OnRiskTierRaised evaluates an enforcing task's policy status again
	// after a person raised its tier (req-risk-based-review AC-10.1).
	OnRiskTierRaised func(ctx context.Context, taskID string)
	OnConflictFix    func(context.Context, core.Task) (core.WorkOrder, error)
	// Workspace stamps created tasks.
	Workspace string
	// BearerToken authenticates mutating requests (component-http-api). An empty
	// token denies all mutations rather than silently disabling auth.
	BearerToken string
	// WorkspaceInfo is the static fallback for the display snapshot; production
	// resolves it dynamically through ConfigProvider.
	WorkspaceInfo *WorkspaceInfo
	// ConfigProvider resolves current database-backed workspace scope while
	// preserving file-backed deployment fields.
	ConfigProvider func(context.Context) (*config.Config, error)
	ConfigStore    WorkspaceConfigStore
	Workspaces     store.WorkspaceControlStore
	Memberships    store.MembershipStore
	// ActorOwners resolves an agent:<id> actor to its owner on a read
	// (req-security-boundaries AC-1.3).
	ActorOwners         store.AgentActorOwnerStore
	IdentityProvisioner store.IdentityProvisioner
	CallerIdentities    store.CallerIdentityStore
	OwnProfiles         store.OwnProfileStore
	// StagePreferences is the backend's stage preference store. Only the
	// component's own handlers in stage_preferences*.go and
	// mcp_stage_preferences*.go reach it (component-stage-preferences).
	StagePreferences store.StagePreferenceStore
	// Notifications is the backend's notification preference store
	// (component-operator-notifications).
	Notifications store.NotificationStore
	// ForumSubscriptions is the backend's Forum thread subscription store.
	// The Forum subscription routes and the thread detail read reach it
	// (component-operator-notifications v5, Public surfaces).
	ForumSubscriptions store.ForumSubscriptionStore
	// Notifier routes committed workspace events to people after the write
	// returns (component-operator-notifications invariants 13 and 14). Nil
	// routes nothing.
	Notifier            *notifications.Router
	PersonalTokens      store.PersonalAccessTokenStore
	WorkspaceGitHubApps store.WorkspaceGitHubAppStore
	GitHubApps          *github.AppClient
	// GitHubWebhooks stores the webhook secret and accepted deliveries, and
	// GitHubWebhookApplier applies each accepted delivery
	// (component-http-api, GitHub webhook receiver).
	GitHubWebhooks       store.GitHubWebhookStore
	GitHubWebhookApplier GitHubWebhookApplier
	// GitHubSilenceFallback reports whether this daemon's timed GitHub
	// silence fallback runs for a workspace (component-identity-membership;
	// req-quiet-idle-runtime AC-3.8); nil reports false.
	GitHubSilenceFallback func(workspace string) bool
	// verificationKitMemo caches exact-commit kit discovery for the workspace
	// kit registry (component-verification-kit-contract).
	verificationKitMemo   kitRegistryMemo
	appStates             manifestStates
	appSetupStates        manifestStates
	InvitationSessions    store.InvitationSessionStore
	InvitationDelivery    config.InvitationDelivery
	EnsureWorkspaceQueues func(string, *config.Config) error
	// CheckWorkspaceRestore reports why this server cannot run a workspace
	// with the given stored settings. A restore calls it under the workspace
	// lock, so it must not use the store. Nil checks nothing.
	CheckWorkspaceRestore func(workspaceID string, configYAML []byte) error
	Deployment            *config.Config
	WorkOrders            *workorder.Service
	Monitor               *monitor.Service
	Planning              *planning.Service

	// requirementInsightLocks serializes headline generation per workspace
	// and requirement in this process (feature-requirement-insights RI-5).
	requirementInsightLocks requirementInsightLocks
	// crateBriefingLocks serializes crate briefing generation per workspace
	// and crate in this process (component-crates invariant 29). Its keys
	// name the crate in the requirement field.
	crateBriefingLocks requirementInsightLocks
	// crateBriefingJobs counts the background briefing generations that
	// startCrateBriefingAfterJoin started and that have not ended
	// (component-crates invariant 36).
	crateBriefingJobs sync.WaitGroup
	// crateBriefingJobsStarted counts those starts.
	crateBriefingJobsStarted atomic.Int64

	// MailSender is the process's one outbound mail sender. A nil
	// interface means mail is disabled: invitations fall back to the
	// manual link and POST /v1/mail/test answers mail_not_configured
	// (component-email-delivery; req-outbound-email AC-3.2, AC-4.2).
	MailSender mailer.Sender

	// OAuth is the backend's OAuth store for the built-in `/mcp`
	// authorization server. OAuth is enabled only when it is set and
	// InvitationDelivery.PublicURL is a canonical origin (oauth.go;
	// req-mcp-oauth REQ-1; DEC-146(1)).
	OAuth store.OAuthStore
	// TrustedProxies are the proxies whose X-Forwarded-For header the
	// registration limiter believes (component-identity-membership
	// invariants 32 and 51). NewServer reads CONVEYOR_TRUSTED_PROXIES.
	TrustedProxies []netip.Prefix
	// oauthResolver fetches Client ID Metadata Documents; tests install
	// one with controlled DNS, dialing, and TLS (oauth_cimd.go).
	oauthResolver     *oauthMetadataResolver
	oauthResolverOnce sync.Once
	oauthLimiterOnce  sync.Once
	oauthLimiter      *oauthAttemptLimiter
	oauthCleanupMu    sync.Mutex
	oauthCleanupAt    time.Time
	// CompanionStore and Companions serve the Companion routes and the
	// Companion bearer path. Nil for a store that keeps no Companion
	// connections; the routes then answer 404 (component-companions).
	CompanionStore store.CompanionStore
	Companions     *companions.Service
	// Forum serves the Workspace Forum routes. Nil for a store that keeps
	// no Forum; the routes then answer 404 (component-forum).
	Forum *forum.Service
}

type CredentialVerifier interface {
	VerifyCredential(context.Context, string) (core.AuthenticatedCredential, error)
}

func NewServer(s store.Store) *Server {
	server := &Server{Store: s, Release: releaseinfo.Version}
	if credentials, ok := s.(CredentialVerifier); ok {
		server.Credentials = credentials
	}
	if memberships, ok := s.(store.MembershipStore); ok {
		server.Memberships = memberships
	}
	if owners, ok := s.(store.AgentActorOwnerStore); ok {
		server.ActorOwners = owners
	}
	if identities, ok := s.(store.IdentityProvisioner); ok {
		server.IdentityProvisioner = identities
	}
	if identities, ok := s.(store.CallerIdentityStore); ok {
		server.CallerIdentities = identities
	}
	if profiles, ok := s.(store.OwnProfileStore); ok {
		server.OwnProfiles = profiles
	}
	if preferences, ok := s.(store.StagePreferenceStore); ok {
		server.StagePreferences = preferences
	}
	if notifications, ok := s.(store.NotificationStore); ok {
		server.Notifications = notifications
	}
	if subscriptions, ok := s.(store.ForumSubscriptionStore); ok {
		server.ForumSubscriptions = subscriptions
	}
	if tokens, ok := s.(store.PersonalAccessTokenStore); ok {
		server.PersonalTokens = tokens
	}
	if apps, ok := s.(store.WorkspaceGitHubAppStore); ok {
		server.WorkspaceGitHubApps = apps
	}
	if hooks, ok := s.(store.GitHubWebhookStore); ok {
		server.GitHubWebhooks = hooks
	}
	if sessions, ok := s.(store.InvitationSessionStore); ok {
		server.InvitationSessions = sessions
	}
	if oauth, ok := s.(store.OAuthStore); ok {
		server.OAuth = oauth
	}
	if companionStore, ok := s.(store.CompanionStore); ok {
		server.CompanionStore = companionStore
		server.Companions = &companions.Service{Store: companionStore, Members: server.Memberships}
	}
	server.Forum = server.newForumService(s)
	server.TrustedProxies = trustedProxiesFromEnvironment()
	if source, ok := s.(interface{ Changes() *changes.Hub }); ok {
		server.Changes = source.Changes()
	}
	// The attention cache hears the same hub, so a change notice drops the
	// workspace's counted total instead of waiting out attentionCountReuse
	// (req-operator-next-action AC-2.7).
	server.attention = &attentionCountCache{}
	server.attention.subscribe(server.Changes)
	// The read memo is process-wide, so it is created once here and hears
	// the same hub: every task, work-order, or document notice drops its
	// generation (read_memo.go).
	server.readMemo = &readMemo{}
	server.readMemo.subscribe(server.Changes)
	// A merge-readiness change or expiry is announced on this daemon's hub
	// only: each daemon reads its own cache (DEC-140(3)).
	server.mergeReadiness.notify = func(workspace string) {
		server.Changes.Publish(changes.Notice{Workspace: workspace, Kind: changes.Workspace})
	}
	return server
}

func (s *Server) Handler() http.Handler {
	r := chi.NewRouter()
	// An OAuth bearer is refused on every route except /mcp before routing
	// (req-security-boundaries AC-1.4; component-http-api invariant 6).
	// An environment key is refused on every route but the signal route in the
	// same way (component-environments invariant 15; req-security-boundaries
	// AC-1.5).
	// notificationAccessLog passes every request but the notification
	// preference routes to githubAppRequestLogger unchanged, and gives
	// those two routes fixed fields and a safe correlation ID
	// (component-operator-notifications; notifications.go).
	// notificationRecoverer passes every other request to chi's Recoverer
	// unchanged, and gives those two routes the same 500 recovery with a
	// fixed panic line (component-http-api invariant 1).
	r.Use(middleware.RequestID, notificationAccessLog(githubAppRequestLogger), refuseOAuthBearerOutsideMCP, s.refuseEnvironmentKeyOutsideSignals, s.serverTiming, notificationRecoverer(middleware.Recoverer))

	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	// MCP OAuth 2.1 open routes, gated on the public URL (req-mcp-oauth
	// REQ-1, REQ-2, REQ-4; component-identity-membership invariants 50 to
	// 54). They are mounted before the dashboard catch-all, so none answers
	// dashboard HTML. The authorization page itself is the dashboard's
	// /oauth/authorize route (DEC-146(3)).
	r.Get("/.well-known/oauth-protected-resource", s.getOAuthProtectedResource)
	r.Get("/.well-known/oauth-protected-resource/mcp", s.getOAuthProtectedResource)
	r.Get("/.well-known/oauth-authorization-server", s.getOAuthAuthorizationServer)
	r.HandleFunc("/.well-known/*", notFoundJSON)
	// Each POST endpoint is mounted for every method, as /mcp is, so a
	// probe with another method gets 405 and never dashboard HTML
	// (component-http-api invariant 2).
	r.With(oauthNoStore).HandleFunc("/oauth/register", oauthPostOnly(s.registerOAuthClient))
	r.With(oauthNoStore).HandleFunc("/oauth/token", oauthPostOnly(s.exchangeOAuthToken))
	r.With(oauthNoStore).HandleFunc("/oauth/revoke", oauthPostOnly(s.revokeOAuthToken))

	r.Route("/v1", func(r chi.Router) {
		// The JSON response adapter covers the /v1 mount only; it is not
		// router-wide middleware (component-http-api v93, "Extending this
		// component").
		r.Use(compressAPIJSON)
		r.Get("/version", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, map[string]string{"version": s.Release})
		})
		// GitHub authenticates a delivery with its signature; the route
		// reads no credential (component-http-api, GitHub webhook receiver).
		r.Post("/github/webhook/{workspace}", s.receiveGitHubWebhook)
		// An environment key is the signal route's only credential, so the
		// route is outside the workspace group and its scope is the key's
		// (component-production-feedback invariant 2; req-security-boundaries
		// AC-1.5).
		r.With(s.requireFeedbackKey).Post("/feedback/signals", s.receiveFeedbackSignal)
		// The report route takes the same key check with a limiter of its
		// own, and answers a failed key check as it answers every other failed
		// store call.
		r.With(s.requireFeedbackKeyFor(s.feedbackReports, writeFeedbackReportKeyFailure)).Post("/feedback/reports", s.receiveFeedbackReports)
		r.Post("/sign-in/redeem", s.redeemSignInLink)
		r.Post("/sign-in/password", s.signInWithPassword)
		// The public reply-link routes read no credential: the link value
		// in the body gives the workspace and the crate, and both routes
		// share one set of rate tables (component-reply-links v2, Public
		// surfaces, invariants 1, 9, and 12).
		replyLinks := s.replyLinkPublicRoutes()
		r.Post("/reply/form", replyLinks.form)
		r.Post("/reply/messages", replyLinks.message)
		r.With(withoutSessionRefreshCookie, s.requireSelfServiceCredential).Post("/sign-out", s.signOutDashboardSession)
		r.With(s.requireSelfServiceCredential).Post("/password", s.setOwnPassword)
		r.With(s.requireWorkspaceAuth).Get("/workspaces", s.listWorkspaces)
		r.With(s.requireSelfServiceCredential, s.resolveOptionalWorkspaceCapability(core.CapabilityViewWorkspace)).Get("/me", s.getCallerIdentity)
		r.With(s.requireSelfServiceCredential).Put("/me", s.putOwnDisplayName)
		// Stage preferences are the credential owner's own and apply in every
		// workspace, so the routes resolve no workspace and accept a session or
		// a personal access token (component-stage-preferences; DEC-116(2)).
		r.With(s.requireSelfServiceCredential).Get("/me/stage-preferences", s.getStagePreferences)
		r.With(s.requireSelfServiceCredential).Put("/me/stage-preferences", s.putStagePreferences)
		// One global notification preference set per person, read and
		// replaced with a dashboard session or a personal access token
		// (component-operator-notifications invariant 1).
		r.With(s.requireNotificationCredential).Get("/me/notifications", s.getNotificationPreferences)
		r.With(s.requireNotificationCredential).Put("/me/notifications", s.putNotificationPreferences)
		// Instance administration (DEC-75(2), DEC-75(5)): only the deployment
		// marker owner's own user credential reaches account provisioning;
		// every other authenticated human, a workspace operator included, gets
		// the uniform 404. Workspace creation is mounted below with
		// requireWorkspaceCreation, which also admits an active operator of any
		// workspace and whose single policy function also serves /v1/me
		// can_create_workspaces (req-accounts-and-membership AC-1.4).
		r.With(s.requireInstanceAdministration).Post("/users", s.provisionIdentityUser)
		// Turning another account off and on again is the same owner-only
		// class, so nobody else learns whether an account exists.
		r.With(s.requireInstanceAdministration).Post("/users/deactivate", s.deactivateAccount)
		r.With(s.requireInstanceAdministration).Post("/users/reactivate", s.reactivateAccount)
		// The deployment owner's synchronous test send keeps the same
		// owner-only class: every other signed-in caller gets the uniform
		// 404 (req-outbound-email AC-4.2; component-email-delivery
		// invariant 9).
		r.With(s.requireInstanceAdministration).Post("/mail/test", s.sendTestMail)
		// Self-service credential routes carry no subject in the path: the owner
		// is the presented credential, so no capability applies and no request
		// can name another user's tokens (REQ-2/AC-2.1).
		r.With(s.requireSelfServiceCredential).Get("/tokens", s.listOwnPersonalAccessTokens)
		r.With(s.requireSelfServiceCredential).Post("/tokens", s.issueOwnPersonalAccessToken)
		r.With(s.requireSelfServiceCredential).Delete("/tokens/{token_id}", s.revokeOwnPersonalAccessToken)
		// OAuth consent and grant management are dashboard-session only, as
		// approved plan v1 states, and keep the owner scope of the
		// self-service class (component-identity-membership invariants 52
		// and 54).
		r.With(oauthNoStore, s.requireOAuthEnabled, refuseAuthorizationHeader, s.requireSelfServiceCredential, requireDashboardSession).Get("/oauth/authorize", s.getOAuthAuthorization)
		r.With(oauthNoStore, s.requireOAuthEnabled, refuseAuthorizationHeader, s.requireSelfServiceCredential, requireDashboardSession).Post("/oauth/authorize", s.postOAuthAuthorization)
		r.With(oauthNoStore, s.requireOAuthStore, refuseAuthorizationHeader, s.requireSelfServiceCredential, requireDashboardSession).Get("/oauth/grants", s.listOwnOAuthGrants)
		r.With(oauthNoStore, s.requireOAuthStore, refuseAuthorizationHeader, s.requireSelfServiceCredential, requireDashboardSession).Delete("/oauth/grants/{grant_id}", s.revokeOwnOAuthGrant)
		r.With(s.requireWorkspaceCreation).Post("/workspaces", s.createWorkspace)
		r.With(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityViewWorkspace)).Get("/workspaces/{workspace_id}", s.getWorkspaceRecord)
		r.With(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityViewWorkspace)).Get("/workspaces/{workspace_id}/config", s.getWorkspaceConfig)
		r.With(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityViewWorkspace)).Get("/workspaces/{workspace_id}/changes", s.streamWorkspaceChanges)
		r.With(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityManageWorkspace)).Put("/workspaces/{workspace_id}/config", s.putWorkspaceConfig)
		// The stale-context policy belongs to the workspace alone: no task
		// freezes it and no crate changes it.
		r.With(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityViewWorkspace)).Get("/workspaces/{workspace_id}/stale-context-policy", s.getStaleContextPolicy)
		r.With(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityManageWorkspace)).Put("/workspaces/{workspace_id}/stale-context-policy", s.putStaleContextPolicy)
		// Archive is an ordinary workspace act. The list and the restore form
		// their own class, because the workspace they name answers as missing
		// on every other route.
		r.With(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityManageWorkspace)).Get("/workspaces/{workspace_id}/archive-preview", s.getWorkspaceArchivePreview)
		r.With(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityManageWorkspace)).Post("/workspaces/{workspace_id}/archive", s.archiveWorkspace)
		r.With(s.requireArchivedWorkspaceClass).Get("/archived-workspaces", s.listArchivedWorkspaces)
		r.With(s.requireArchivedWorkspaceClass).Post("/archived-workspaces/{workspace_id}/restore", s.restoreWorkspace)
		r.With(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityManageWorkspace)).Post("/workspaces/{workspace_id}/github-app/manifest", s.createWorkspaceGitHubAppManifest)
		r.With(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityManageWorkspace)).Get("/workspaces/{workspace_id}/github-app/callback", s.workspaceGitHubAppCallback)
		r.With(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityManageWorkspace)).Get("/workspaces/{workspace_id}/github-app/setup", s.workspaceGitHubAppSetup)
		r.With(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityViewWorkspace)).Get("/workspaces/{workspace_id}/github-app", s.getWorkspaceGitHubApp)
		r.With(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityViewWorkspace)).Get("/workspaces/{workspace_id}/verification-kits", s.getWorkspaceVerificationKits)
		r.With(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityManageWorkspace)).Delete("/workspaces/{workspace_id}/github-app", s.deleteWorkspaceGitHubApp)
		r.With(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityManageWorkspace)).Post("/workspaces/{workspace_id}/github-app/webhook-secret", s.createWorkspaceGitHubWebhookSecret)
		r.With(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityViewWorkspace)).Get("/workspaces/{workspace_id}/members", s.listWorkspaceMembers)
		r.With(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityManageMembership)).Post("/workspaces/{workspace_id}/members", s.grantWorkspaceMembership)
		r.With(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityManageMembership)).Get("/workspaces/{workspace_id}/invitations", s.listWorkspaceInvitations)
		r.With(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityManageMembership)).Delete("/workspaces/{workspace_id}/invitations/{email}", s.revokeWorkspaceInvitation)
		r.With(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityManageMembership)).Post("/workspaces/{workspace_id}/invitations/{email}/resend", s.resendWorkspaceInvitation)
		r.With(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityManageMembership)).Delete("/workspaces/{workspace_id}/members/{user_id}", s.revokeWorkspaceMembership)
		r.With(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityManageMembership)).Post("/workspaces/{workspace_id}/members/{user_id}/recovery-link", s.sendMemberRecoveryLink)
		// Companion connections (component-companions v2, Public surfaces).
		// The operator routes take a person's manage_workspace through the
		// unchanged human guards, which refuse every Companion token. Only
		// the agents read, the roster sync, and the events feed admit a
		// Companion bearer token, each through its own path.
		r.With(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityManageWorkspace)).Get("/workspaces/{workspace_id}/companions", s.listCompanions)
		r.With(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityManageWorkspace)).Post("/workspaces/{workspace_id}/companions", s.createCompanion)
		r.With(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilitySetAssignee)).Get("/workspaces/{workspace_id}/companions/assignable", s.listAssignableCompanions)
		r.With(s.requireCompanionOrMember).Get("/workspaces/{workspace_id}/companions/agents", s.listCompanionAgents)
		r.With(s.requireCompanion).Put("/workspaces/{workspace_id}/companions/self/roster", s.replaceCompanionRoster)
		r.With(s.requireCompanion).Get("/workspaces/{workspace_id}/companions/events", s.listCompanionEvents)
		r.With(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityManageWorkspace)).Patch("/workspaces/{workspace_id}/companions/{companionID}", s.updateCompanion)
		r.With(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityManageWorkspace)).Post("/workspaces/{workspace_id}/companions/{companionID}/rotate-token", s.rotateCompanionToken)
		r.With(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityManageWorkspace)).Post("/workspaces/{workspace_id}/companions/{companionID}/rotate-webhook-secret", s.rotateCompanionWebhookSecret)
		r.With(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityManageWorkspace)).Post("/workspaces/{workspace_id}/companions/{companionID}/revoke", s.revokeCompanion)
		// Workspace Forum (component-forum v2, Public surfaces): five routes
		// admit a Companion token that holds forum_participate, and every
		// other Forum route takes a person's capability through the human
		// guards, which refuse a Companion token (forum_auth.go).
		s.mountForumRoutes(r)
		// Requirement interviews, for a person who can propose documents and for a
		// Companion token that holds run_interviews.
		s.mountInterviewRoutes(r)
		// Verification kit proposals: a person reads and proposes, and only a
		// person who can decide gates approves or rejects.
		s.mountVerificationKitProposalRoutes(r)
		// What a task's pull request does to approved kits: a member reads it,
		// and only a person who can decide gates approves it.
		s.mountVerificationKitChangeRoutes(r)
		// A person's own subscription on a Forum thread: both acts admit a
		// person's credential only, with view_workspace, and the PUT
		// carries the session's mutation proof
		// (component-operator-notifications v5, Public surfaces and
		// invariant 18; req-operator-notifications AC-6.1).
		r.With(s.forumMember()...).Get("/workspaces/{workspace_id}/forum/threads/{threadID}/subscription", s.getForumThreadSubscription)
		r.With(s.forumMember()...).Put("/workspaces/{workspace_id}/forum/threads/{threadID}/subscription", s.putForumThreadSubscription)
		r.Group(func(r chi.Router) {
			r.Use(s.requireWorkspaceAuth, s.resolveWorkspaceContext, s.requireWorkspaceCapability(core.CapabilityViewWorkspace))
			r.Get("/activity", s.listActivity)
			r.Get("/attention/tasks", s.listCallerAttentionTasks)
			r.Get("/pending-proposals", s.listPendingProposals)
			r.Get("/tasks", s.memoizedListTasks)
			r.Get("/task-operations", s.listTaskOperations)
			r.Get("/task-map", s.getTaskMap)
			r.Get("/tasks/{id}", s.getTask)
			r.Get("/tasks/{id}/next-action", s.getNextAction)
			r.Get("/tasks/{id}/observation", s.getTaskObservation)
			r.Get("/tasks/{id}/flow", s.getTaskFlow)
			r.Get("/inbox", s.listInbox)
			r.Get("/next-actions", s.listNextActions)
			r.Get("/board", s.getBoard)
			r.Get("/board/lanes", s.listBoardLanes)
			r.Get("/board/lanes/{lane}", s.getBoardLane)
			r.Get("/inbox/acts", s.listFactoryActs)
			r.Get("/tasks/{id}/jobs", s.listJobs)
			r.Get("/tasks/{id}/events", s.listEvents)
			r.Get("/tasks/{id}/events/stream", s.streamEvents)
			r.Get("/tasks/{id}/activity", s.getTaskActivity)
			r.Get("/tasks/{id}/history", s.getTaskHistory)
			r.Get("/tasks/{id}/progress-reports", s.getTaskProgressReports)
			r.Get("/tasks/{id}/verification", s.getTaskVerification)
			r.Get("/tasks/{id}/verification/contexts/{context_id}/{collection}", s.getTaskVerificationPage)
			r.Get("/tasks/{id}/verification/contexts/{context_id}/evidence/{evidence_id}", s.getTaskVerificationEvidence)
			r.Get("/tasks/{id}/verification/contexts/{context_id}/evidence/{evidence_id}/artifacts/{artifact_id}", s.getTaskVerificationEvidence)
			r.With(s.requireMutationCapability(core.CapabilityOperateGates)).Post("/tasks/{id}/verification/observations", s.recordTaskVerificationObservation)
			r.Get("/tasks/{id}/audit/{kind}/{record_id}", s.getTaskAudit)
			r.Get("/lineage/{type}/{id}", s.getLineage)
			r.Get("/lineage/{type}/{id}/impact", s.getLineageImpact)
			r.Get("/lineage/{type}/{id}/related", s.getLineageRelated)
			r.With(s.requireMutationCapability(core.CapabilityManageWorkspace)).Post("/lineage/rebuild", s.rebuildLineage)
			r.Get("/tasks/{id}/interventions", s.listInterventions)
			r.Get("/tasks/{id}/findings", s.listTaskFindings)
			r.With(s.requireMutationCapability(core.CapabilityOperateGates)).Post("/tasks/{id}/adjudicate-findings", s.adjudicateTaskFindings)
			r.Get("/tasks/{id}/spec", s.getLatestSpec)
			r.With(s.requireUserBearerAuth, s.requireWorkspaceCapability(core.CapabilityClaimWork)).Get("/tasks/{id}/worktree-cleanup", s.getWorktreeCleanupStatus)
			r.With(s.requireUserBearerAuth, s.requireWorkspaceCapability(core.CapabilityClaimWork)).Post("/tasks/{id}/worktree-cleanup", s.recordWorktreeCleanup)
			// Request-changes is the human merge-gate action. Dashboard sessions
			// retain this route through the outer CSRF proof and capability
			// boundary.
			r.With(s.requireTaskRequestChangesAuth, s.requireWorkspaceCapability(core.CapabilityRequestChanges)).Post("/tasks/{id}/request-changes", s.requestTaskChanges)
			r.Get("/reviews", s.listReviews)
			r.Get("/workspace", s.getWorkspace)
			r.Get("/work-orders", s.listWorkOrders)
			r.Get("/work-orders/{id}", s.getWorkOrder)
			r.Get("/monitor", s.getMonitorStatus)
			r.With(s.requireMutationCapability(core.CapabilityRecoverWork)).Post("/work-orders/{id}/recover", s.recoverWorkOrder)
			r.With(s.requireMutationCapability(core.CapabilityRecoverWork)).Post("/work-orders/{id}/preempt", s.preemptWorkOrder)
			r.Get("/blueprints", s.listBlueprints)
			r.Get("/requirements", s.listRequirements)
			r.With(s.requireMutationCapability(core.CapabilityProposeDocuments)).Post("/requirements", s.createRequirement)
			r.Get("/requirements/{id}", s.getRequirement)
			r.Get("/requirements/{id}/events", s.listRequirementEventPage)
			r.Get("/requirements/{id}/versions", s.listRequirementVersions)
			r.Get("/requirements/{id}/resolve/{localID}", s.resolveRequirementLocalID)
			r.Get("/requirements/{id}/checkpoint-context-candidates", s.listCheckpointContextCandidates)
			// Requirement insights (feature-requirement-insights RI-6; DEC-87
			// (6)): reads need view_workspace, generation needs create_tasks.
			r.Get("/requirements/{id}/insights/summary", s.getRequirementInsightSummary)
			r.With(s.requireMutationCapability(core.CapabilityCreateTasks)).Post("/requirements/{id}/insights/summary", s.generateRequirementInsightSummary)
			r.Get("/requirements/{id}/insights/progress", s.getRequirementInsightProgress)
			r.Get("/requirements/{id}/insights/documents", s.getRequirementInsightDocuments)
			r.With(s.requireMutationCapability(core.CapabilityProposeDocuments)).Post("/requirements/{id}/versions", s.proposeRequirementVersion)
			r.With(s.requireMutationCapability(core.CapabilityConfirmDocuments)).Post("/requirements/{id}/versions/{version}/confirm", s.confirmRequirementVersion)
			r.With(s.requireMutationCapability(core.CapabilityConfirmDocuments)).Post("/requirements/{id}/versions/{version}/dismiss", s.dismissRequirementVersion)
			r.With(s.requireMutationCapability(core.CapabilityConfirmDocuments)).Post("/requirements/{id}/archive", s.archiveRequirement)
			r.With(s.requireMutationCapability(core.CapabilityConfirmDocuments)).Post("/requirements/{id}/restore", s.restoreRequirement)
			r.With(s.requireMutationCapability(core.CapabilityManageWorkspace)).Post("/requirements/{id}/staleness/{signal}/acknowledge", s.acknowledgeRequirementStaleness)
			r.With(s.requireMutationCapability(core.CapabilityManageWorkspace)).Post("/requirements/{id}/staleness/{signal}/follow-up", s.createRequirementStalenessFollowUp)
			r.Get("/reference-documents", s.listReferenceDocuments)
			r.With(s.requireMutationCapability(core.CapabilityManageReferenceDocuments)).Post("/reference-documents", s.createReferenceDocument)
			r.Get("/reference-documents/{id}/versions", s.listReferenceDocumentVersions)
			r.With(s.requireMutationCapability(core.CapabilityManageReferenceDocuments)).Post("/reference-documents/{id}/versions", s.supersedeReferenceDocument)
			r.With(s.requireMutationCapability(core.CapabilityManageReferenceDocuments)).Delete("/reference-documents/{id}", s.deleteReferenceDocument)
			r.Get("/system-designs", s.listSystemDesigns)
			r.With(s.requireMutationCapability(core.CapabilityProposeDocuments)).Post("/system-designs", s.createSystemDesign)
			r.Get("/system-designs/{id}", s.getSystemDesign)
			r.Get("/system-designs/{id}/events", s.listSystemDesignEventPage)
			r.Get("/system-designs/{id}/versions", s.listSystemDesignVersions)
			r.With(s.requireMutationCapability(core.CapabilityProposeDocuments)).Post("/system-designs/{id}/versions", s.proposeSystemDesignVersion)
			r.With(s.requireMutationCapability(core.CapabilityConfirmDocuments)).Post("/system-designs/{id}/versions/{version}/confirm", s.confirmSystemDesignVersion)
			r.With(s.requireMutationCapability(core.CapabilityConfirmDocuments)).Post("/system-designs/{id}/versions/{version}/dismiss", s.dismissSystemDesignVersion)
			r.With(s.requireMutationCapability(core.CapabilityConfirmDocuments)).Post("/system-designs/{id}/archive", s.archiveSystemDesign)
			r.With(s.requireMutationCapability(core.CapabilityConfirmDocuments)).Post("/system-designs/{id}/restore", s.restoreSystemDesign)
			r.Get("/decisions", s.listDecisions)
			r.Get("/decision-citations", s.listDecisionCitations)
			r.With(s.requireMutationCapability(core.CapabilityProposeDocuments)).Post("/decisions", s.proposeDecision)
			r.Get("/decisions/{id}", s.getDecision)
			r.With(s.requireMutationCapability(core.CapabilityConfirmDocuments)).Post("/decisions/{id}/confirm", s.confirmDecision)
			// A decision mode: each read needs view_workspace, which this group
			// requires. Each write needs the capability that confirms a decision,
			// because a mode states which decisions skip that act. A crate's write
			// also needs create_tasks, as every crate change does.
			r.Get("/workspaces/{workspace_id}/decision-mode", s.getDecisionMode(store.DecisionModeWorkspace))
			r.Get("/crates/{id}/decision-mode", s.getDecisionMode(store.DecisionModeCrate))
			r.Get("/tasks/{id}/decision-mode", s.getDecisionMode(store.DecisionModeTask))
			r.With(s.requireMutationCapability(core.CapabilityConfirmDocuments)).Put("/workspaces/{workspace_id}/decision-mode", s.putDecisionMode(store.DecisionModeWorkspace))
			r.With(s.requireMutationCapability(core.CapabilityCreateTasks), s.requireMutationCapability(core.CapabilityConfirmDocuments)).Put("/crates/{id}/decision-mode", s.putDecisionMode(store.DecisionModeCrate))
			r.With(s.requireMutationCapability(core.CapabilityConfirmDocuments)).Put("/tasks/{id}/decision-mode", s.putDecisionMode(store.DecisionModeTask))
			r.With(s.requireMutationCapability(core.CapabilityConfirmDocuments)).Post("/decisions/{id}/dismiss", s.dismissDecision)
			r.With(s.requireMutationCapability(core.CapabilityConfirmDocuments)).Post("/decisions/{id}/adopt", s.adoptDecision)
			r.With(s.requireMutationCapability(core.CapabilityConfirmDocuments)).Post("/decisions/{id}/scope", s.setDecisionScope)
			r.With(s.requireMutationCapability(core.CapabilityConfirmDocuments)).Post("/decisions/{id}/sweep/{tier}/{document_id}/dismiss", s.dismissDecisionSupersessionSweep)
			r.Get("/planning-sessions", s.listPlanningSessions)
			r.With(s.requireMutationCapability(core.CapabilityProposeDocuments)).Post("/planning-sessions", s.createPlanningSession)
			r.Get("/planning-sessions/{id}", s.getPlanningSession)
			r.Get("/planning-sessions/{id}/messages", s.listPlanningMessages)
			r.With(s.requireMutationCapability(core.CapabilityProposeDocuments)).Post("/planning-sessions/{id}/messages", s.streamPlanningMessage)
			r.With(s.requireMutationCapability(core.CapabilityProposeDocuments)).Post("/planning-sessions/{id}/chat", s.streamPlanningMessage)
			r.With(s.requireMutationCapability(core.CapabilityProposeDocuments)).Post("/planning-sessions/{id}/abandon", s.abandonPlanningSession)
			r.Get("/planning-bundles", s.listPlanningBundles)
			r.Get("/planning-bundles/{id}", s.getPlanningBundle)
			r.With(s.requireMutationCapability(core.CapabilityConfirmDocuments)).Post("/planning-bundles/{id}/approve", s.approvePlanningBundle)
			r.With(s.requireMutationCapability(core.CapabilityConfirmDocuments)).Post("/planning-bundles/{id}/reject", s.rejectPlanningBundle)
			r.Get("/lifecycle-diagram", s.getLifecycleDiagram)
			r.Get("/workspace/config", s.getWorkspaceConfig)
			r.With(s.requireMutationCapability(core.CapabilityManageWorkspace)).Put("/workspace/config", s.putWorkspaceConfig)
			// The explicit install action shares the configuration write's
			// capability and lock (component-http-api invariants 33 and 34).
			r.With(s.requireMutationCapability(core.CapabilityManageWorkspace)).Post("/workspace/repositories/{name}/install", s.installWorkspaceRepository)
			r.With(s.requireMutationCapability(core.CapabilityCreateTasks)).Post("/tasks", s.createTask)
			// Crates: reads need view_workspace, which this group requires, and
			// every mutation needs create_tasks (component-crates invariant 3).
			r.Get("/crates", s.listCrates)
			r.Get("/crates/{id}", s.getCrate)
			r.Get("/crates/{id}/activity", s.getCrateActivity)
			r.Get("/crates/{id}/insight", s.getCrateInsight)
			r.Get("/crates/{id}/briefing", s.getCrateBriefing)
			r.With(s.requireMutationCapability(core.CapabilityCreateTasks)).Post("/crates/{id}/briefing", s.generateCrateBriefing)
			r.With(s.requireMutationCapability(core.CapabilityCreateTasks)).Post("/crates", s.createCrate)
			r.With(s.requireMutationCapability(core.CapabilityCreateTasks)).Patch("/crates/{id}", s.patchCrate)
			// Batch plan approval decides plan gates and changes no crate, so
			// it needs operate_gates (req-task-plan-state AC-3.6).
			r.With(s.requireMutationCapability(core.CapabilityOperateGates)).Post("/crates/{id}/approve-plans", s.approveCratePlans)
			// A crate's reply link: both acts need create_tasks
			// (component-reply-links invariants 2 and 4).
			r.With(s.requireMutationCapability(core.CapabilityCreateTasks)).Post("/crates/{id}/reply-link", s.createReplyLink)
			r.With(s.requireMutationCapability(core.CapabilityCreateTasks)).Delete("/crates/{id}/reply-link", s.revokeReplyLink)
			r.With(s.requireMutationCapability(core.CapabilityCreateTasks)).Put("/tasks/{id}/crate", s.setTaskCrate)
			r.With(s.requireMutationCapability(core.CapabilityCreateTasks)).Delete("/tasks/{id}/crate", s.clearTaskCrate)
			// Feedback reports: reads need view_workspace, which this group
			// requires, and every act needs create_tasks
			// (component-feedback-reports, Public surfaces; DEC-149(2)).
			r.Get("/feedback-reports", s.listFeedbackReports)
			r.Get("/feedback-reports/{id}", s.getFeedbackReport)
			r.With(s.requireMutationCapability(core.CapabilityCreateTasks)).Post("/feedback-reports/{id}/links", s.linkFeedbackReport)
			r.With(s.requireMutationCapability(core.CapabilityCreateTasks)).Delete("/feedback-reports/{id}/links/{link_id}", s.removeFeedbackReportLink)
			r.With(s.requireMutationCapability(core.CapabilityCreateTasks)).Post("/feedback-reports/{id}/close", s.closeFeedbackReport)
			r.With(s.requireMutationCapability(core.CapabilityCreateTasks)).Post("/feedback-reports/{id}/reopen", s.reopenFeedbackReport)
			r.With(s.requireMutationCapability(core.CapabilityCreateTasks)).Put("/feedback-reports/{id}/fix-task", s.setFeedbackReportFixTask)
			// Environments: reads need view_workspace, which this group
			// requires, and every mutation needs manage_workspace
			// (component-environments invariant 2).
			r.Get("/environments", s.listEnvironments)
			r.With(s.requireMutationCapability(core.CapabilityManageWorkspace), s.requirePersonOutsideClaim).Post("/environments", s.createEnvironment)
			r.Get("/environments/suggestions", s.listEnvironmentSuggestions)
			r.With(s.requireMutationCapability(core.CapabilityManageWorkspace), s.requirePersonOutsideClaim).Post("/environments/suggestions/ignore", s.ignoreEnvironmentSuggestion)
			r.With(s.requireMutationCapability(core.CapabilityManageWorkspace), s.requirePersonOutsideClaim).Patch("/environments/{id}", s.patchEnvironment)
			r.With(s.requireMutationCapability(core.CapabilityManageWorkspace), s.requirePersonOutsideClaim).Post("/environments/{id}/keys", s.issueEnvironmentKey)
			r.With(s.requireMutationCapability(core.CapabilityManageWorkspace), s.requirePersonOutsideClaim).Delete("/environments/{id}/keys/{key_id}", s.revokeEnvironmentKey)
			r.With(s.requireMutationCapability(core.CapabilityManageWorkspace), s.requirePersonOutsideClaim).Patch("/environments/{id}/auto-fix", s.setEnvironmentAutoFix)
			// Anyone who can propose documents can propose an environment change.
			// Only a workspace manager decides one, and no agent tool does.
			r.Get("/environment-proposals", s.listEnvironmentProposals)
			r.Get("/environment-proposals/{proposal_id}", s.getEnvironmentProposal)
			r.With(s.requireMutationCapability(core.CapabilityProposeDocuments)).Post("/environment-proposals", s.postEnvironmentProposal)
			r.With(s.requireMutationCapability(core.CapabilityManageWorkspace), s.requirePersonOutsideClaim).Post("/environment-proposals/{proposal_id}/decision", s.decideEnvironmentProposal)
			r.With(s.requireMutationCapability(core.CapabilityManageWorkspace)).Post("/monitor/observations", s.observeMonitorSignal)
			r.With(s.requireMutationCapability(core.CapabilityManageWorkspace)).Post("/monitor/drift/{id}/resolve", s.resolveMonitorDrift)
			r.With(s.requireMutationCapability(core.CapabilityRecoverWork)).Post("/tasks/{id}/recover", s.recoverTask)
			r.With(s.requireMutationCapability(core.CapabilityRecoverWork)).Post("/tasks/{id}/redispatch", s.redispatchTask)
			r.With(s.requireMutationCapability(core.CapabilityOperateGates)).Put("/tasks/{id}/hold", s.retiredTaskHold)
			r.With(s.requireMutationCapability(core.CapabilitySetAssignee)).Put("/tasks/{id}/assignee", s.setTaskAssignee)
			// A person's own subscription on a task: both acts need
			// view_workspace, which this group requires, and the PUT carries
			// the mutation proof (component-operator-notifications invariant
			// 16; req-operator-notifications AC-5.1).
			r.Get("/tasks/{id}/subscription", s.getTaskSubscription)
			r.With(s.requireMutationCapability(core.CapabilityViewWorkspace)).Put("/tasks/{id}/subscription", s.putTaskSubscription)
			r.With(s.requireMutationCapability(core.CapabilityOperateGates)).Post("/tasks/{id}/context", s.updateTaskContext)
			r.With(s.requireMutationCapability(core.CapabilityOperateGates)).Post("/tasks/{id}/context/proposals/{kind}/{target_id}/confirm", s.confirmTaskContextProposal)
			r.With(s.requireMutationCapability(core.CapabilityOperateGates)).Post("/tasks/{id}/context/proposals/{kind}/{target_id}/dismiss", s.dismissTaskContextProposal)
			r.With(s.requireMutationCapability(core.CapabilityOperateGates)).Post("/tasks/{id}/setup", s.changeTaskSetup)
			r.With(s.requireMutationCapability(core.CapabilityOperateGates)).Post("/tasks/{id}/policy", s.changeTaskPolicy)
			r.With(s.requireMutationCapability(core.CapabilityOperateGates)).Post("/tasks/{id}/plan", s.attachTaskPlan)
			r.With(s.requireMutationCapability(core.CapabilityOperateGates)).Post("/tasks/{id}/ack-stale", s.acknowledgeStaleContext)
			r.With(s.requireMutationCapability(core.CapabilityOperateGates)).Post("/tasks/{id}/dependencies", s.addTaskDependency)
			r.With(s.requireMutationCapability(core.CapabilityOperateGates)).Delete("/tasks/{id}/dependencies/{dependency_id}", s.removeTaskDependency)
			r.With(s.requireMutationCapability(core.CapabilityOperateGates)).Post("/tasks/{id}/review-round/retry", s.retryReviewRound)
			r.With(s.requireMutationCapability(core.CapabilityOperateGates)).Post("/tasks/{id}/review-round/seats", s.addReviewSeats)
			// A person's raise of a task's risk tier (req-risk-based-review
			// REQ-6; component-risk-review invariant 18).
			r.With(s.requireMutationCapability(core.CapabilityOperateGates)).Post("/tasks/{id}/risk-tier", s.raiseTaskRiskTier)
			r.With(s.requireMutationCapability(core.CapabilityRecoverWork)).Post("/tasks/{id}/review-round/recover", s.recoverInterruptedReviewRound)
			// A person's retry of the task's failed verification summaries. The
			// request names no pull request and carries no content.
			r.With(s.requireMutationCapability(core.CapabilityRecoverWork)).Post("/tasks/{id}/verification/deliveries/retry", s.retryVerificationDeliveries)
			r.With(s.requireMutationCapability(core.CapabilityClaimWork)).Post("/tasks/{id}/review-rounds/{round}/summaries", s.recordReviewSummary)
			r.With(s.requireMutationCapability(core.CapabilityOperateGates)).Post("/tasks/{id}/review", s.reviewTask)
			r.With(s.requireMutationCapability(core.CapabilityOperateGates)).Post("/tasks/{id}/close", s.closeTask)
			r.With(s.requireMutationCapability(core.CapabilityOperateGates)).Post("/tasks/{id}/restart", s.restartTask)
			r.With(s.requireMutationCapability(core.CapabilityOperateGates)).Post("/tasks/{id}/branch", s.attachTaskBranch)
			r.With(s.requireMutationCapability(core.CapabilityOperateGates)).Patch("/tasks/{id}", s.editTask)
			r.With(s.requireMutationCapability(core.CapabilityOperateGates)).Post("/tasks/{id}/merge", s.mergeTask)
			r.With(s.requireMutationCapability(core.CapabilityOperateGates)).Post("/tasks/{id}/approvals", s.recordTaskApproval)
			r.With(s.requireMutationCapability(core.CapabilityOperateGates)).Post("/tasks/{id}/approvals/waive-author", s.waiveTaskAuthorApproval)
			r.With(s.requireMutationCapability(core.CapabilityRecoverWork)).Post("/tasks/{id}/merge-conflict-fix", s.fixMergeConflict)
			r.Get("/artifacts", s.listArtifacts)
			r.With(s.requireMutationCapability(core.CapabilityOperateGates)).Post("/artifacts", s.uploadArtifact)
			r.With(requireExplicitArtifactWorkspace, s.requireMutationCapability(core.CapabilityManageWorkspace)).Post("/artifacts/{id}/metadata-repair", s.repairArtifactMetadata)
			r.Get("/artifacts/{id}", s.downloadArtifact)
		})
	})
	// All methods route to the handler so non-POST gets a spec-correct 405
	// (streamable-HTTP clients probe GET for an SSE stream); registering
	// only Post would let GET fall through to the SPA catch-all as 200 HTML.
	// /mcp admits a personal access token, an OAuth access token, or a
	// Companion connection token; the claim-bound delivery routes below keep
	// requireMCPAuth, which admits a personal access token only
	// (component-mcp-protocol v48 invariant 4).
	r.With(s.requireMCPEndpointAuth).HandleFunc("/mcp", s.handleMCP)
	r.With(compressAPIJSON, s.requireMCPAuth).Post("/v1/work-orders/{id}/verification/{operation}", s.verificationOrder)
	r.With(compressAPIJSON, s.requireMCPAuth).Get("/v1/work-orders/{id}/verification/{operation}", s.verificationOrder)
	r.With(compressAPIJSON, s.requireMCPAuth).Get("/v1/work-orders/{id}/pull-request-template", s.getSubmissionTemplate)
	r.With(compressAPIJSON, s.requireMCPAuth).Post("/v1/work-orders/{id}/submit-for-review", s.submitWorkOrderReview)
	r.With(compressAPIJSON, s.requireMCPAuth).Post("/v1/work-orders/{id}/verdict", s.submitWorkOrderVerdict)
	r.With(compressAPIJSON, s.requireMCPAuth).Post("/v1/work-orders/{id}/context-refresh", s.refreshWorkOrderContext)
	r.With(compressAPIJSON, s.requireMCPAuth).Post("/v1/work-orders/{id}/usage", s.reportWorkOrderUsage)
	r.Get("/", serveDashboard)
	// The SPA router owns all non-API paths; adding a client route no longer
	// requires duplicating it in the Go server.
	r.Get("/*", func(w http.ResponseWriter, request *http.Request) {
		if strings.HasPrefix(request.URL.Path, "/v1/") {
			http.NotFound(w, request)
			return
		}
		serveDashboard(w, request)
	})
	return r
}

func (s *Server) redispatchTask(w http.ResponseWriter, r *http.Request) {
	r, releaseRouting := s.holdRouting(r)
	defer releaseRouting()
	s.performTaskRedispatch(w, r, chi.URLParam(r, "id"))
}

func (s *Server) performTaskRedispatch(w http.ResponseWriter, r *http.Request, id string) {
	t, err := s.Store.GetTask(r.Context(), id)
	if err != nil {
		writeTaskReadFailure(w, r, err)
		return
	}
	// core.NextActionRedispatchRefusal states these same refusals to the next
	// action, so a choice is offered only when this route would accept it
	// (req-operator-next-action AC-1.4; component-next-action, Invariants 7).
	if t.State == core.TaskRunning {
		writeActionRefusal(w, http.StatusConflict, core.TaskAlreadyActive(t.ID))
		return
	}
	if s.refuseRedispatchAtPlanRevisionGate(w, r, id) {
		return
	}
	if t.State == core.TaskQueued {
		if err := s.Store.EnsureTaskEnqueued(r.Context(), id); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			if errors.Is(err, store.ErrTaskHeldByWorkOrder) {
				writeActionRefusal(w, http.StatusConflict, core.TaskStageHeld(err, t.ID))
				return
			}
			writeStoreFailure(w, r, err)
			return
		}
	} else {
		nextStage := core.TaskRedispatchStage(t)
		if nextStage == "" {
			writeActionRefusal(w, http.StatusConflict, core.TaskNoNextStage(t.ID))
			return
		}
		command := core.TaskRedispatchCommand(t.State)
		var transitionErr error
		if t.State == core.TaskParked {
			// A triage park records the stage in RecoveryStage and clears
			// NextStage. Recovery restores that stage as the next dispatch
			// target (component-http-api).
			_, transitionErr = taskops.New(s.Store).Perform(r.Context(), id, taskops.Command{Kind: command, NextStage: nextStage, ProjectStages: true})
		} else {
			_, transitionErr = taskops.New(s.Store).Perform(r.Context(), id, taskops.Command{Kind: command})
		}
		if transitionErr != nil {
			var invalidTransition *core.ErrInvalidTransition
			if errors.As(transitionErr, &invalidTransition) {
				writeActionRefusal(w, http.StatusConflict, core.InvalidTransitionRefusal(transitionErr, core.RecoveryOpTaskRedispatch, t.ID))
				return
			}
			writeStoreFailure(w, r, transitionErr)
			return
		}
		t.State = core.TaskQueued
		t.NextStage = nextStage
		if command == core.TaskRecover {
			t.RecoveryStage = ""
		}
	}
	// The redispatch committed: the person who took it is subscribed
	// before routing and before dispatch wakes (req-operator-notifications
	// AC-5.4).
	s.participate(r.Context(), t.Workspace, id)
	if s.OnCreate != nil {
		s.OnCreate(r.Context(), id)
	}
	s.writeRedactedTaskJSON(w, r, http.StatusAccepted, t)
}

// refuseRedispatchAtPlanRevisionGate answers the redispatch route before any
// write when the task waits on a plan-revision decision, and reports whether
// it answered. A gate that cannot be read refuses the same way, with a fixed
// text: its cause, which names the failed decode, goes only to the log. A
// store failure is not an unreadable gate, so it answers the generic 500
// (component-work-orders invariant 39 and State and failure; DEC-105(1)).
func (s *Server) refuseRedispatchAtPlanRevisionGate(w http.ResponseWriter, r *http.Request, id string) bool {
	_, pending, err := dispatch.PendingPlanRevisionGate(r.Context(), s.Store, id)
	switch {
	case errors.Is(err, store.ErrPlanRevisionGateUnreadable):
		log.Printf("httpapi: redispatch refused at unreadable plan-revision gate: request_id=%q method=%s path=%q error=%q", loggedRequestID(r), r.Method, loggedPath(r), redactedErrorLogText(err))
		writeActionRefusal(w, http.StatusConflict, core.TaskPlanRevisionRefusal(errors.New(core.TaskRedispatchPlanRevisionUnreadableRefusal), id, true))
	case err != nil:
		writeClassifiedStoreError(w, r, err, refuseSentinel(store.ErrNotFound, http.StatusNotFound, "task not found"))
	case pending:
		writeActionRefusal(w, http.StatusConflict, core.TaskPlanRevisionRefusal(errors.New(core.TaskRedispatchPlanRevisionRefusal), id, false))
	default:
		return false
	}
	return true
}

// retiredTaskHold answers the retired per-task hold route. A task carries no
// hold or other worker reservation (DEC-125(3)); the route keeps its
// authentication and capability middleware, reads no body, looks up no task,
// writes nothing, and appends no event (component-http-api).
func (s *Server) retiredTaskHold(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusGone, map[string]string{"error": taskHoldRetired, "message": taskHoldRetiredRouteMessage})
}

// assigneeAmbiguousReason is the refusal of a request that names both a
// member and a Companion connection. REST answers it with 400 and MCP
// set_assignee in band, with the same text (component-task-lifecycle
// invariant 26; component-mcp-protocol invariant 2).
const assigneeAmbiguousReason = "name assignee_user_id or assignee_companion_id, not both"

// assigneeRefusals maps the stable assignment refusals to their 400 text. A
// connection's missing claim_work names no member role.
func assigneeRefusals(companion bool) []storeRefusal {
	capability := "assignee role lacks the claim_work capability"
	if companion {
		capability = "assignee companion connection lacks the claim_work capability"
	}
	return []storeRefusal{
		refuseSentinel(store.ErrNotFound, http.StatusBadRequest, "task not found"),
		refuseSentinel(store.ErrAssigneeAmbiguous, http.StatusBadRequest, assigneeAmbiguousReason),
		refuseSentinel(store.ErrAssigneeNotMember, http.StatusBadRequest, "assignee is not an active member of the workspace"),
		refuseSentinel(store.ErrAssigneeCompanionNotFound, http.StatusBadRequest, "assignee companion connection is not in the workspace"),
		refuseSentinel(store.ErrAssigneeCompanionRevoked, http.StatusBadRequest, "assignee companion connection is revoked"),
		refuseSentinel(store.ErrAssigneeLacksCapability, http.StatusBadRequest, capability),
	}
}

// setTaskAssignee sets, changes, or clears the task's one assignee: a member
// in assignee_user_id or a Companion connection in assignee_companion_id.
// Both nonempty answer 400 before any write, and both empty clear
// (component-task-lifecycle invariant 26).
func (s *Server) setTaskAssignee(w http.ResponseWriter, r *http.Request) {
	var raw struct {
		AssigneeUserID      json.RawMessage `json:"assignee_user_id"`
		AssigneeCompanionID json.RawMessage `json:"assignee_companion_id"`
	}
	if err := decodeBoundedJSON(w, r, taskRouteBodyLimit, &raw); err != nil {
		writeBodyDecodeError(w, err)
		return
	}
	// A present ID must be a JSON string. An explicit null or any other
	// type is refused before the write, never read as a clear; an omitted
	// or empty ID is the clear (plan step 7).
	var request struct{ AssigneeUserID, AssigneeCompanionID string }
	for _, field := range []struct {
		name  string
		raw   json.RawMessage
		value *string
	}{{"assignee_user_id", raw.AssigneeUserID, &request.AssigneeUserID}, {"assignee_companion_id", raw.AssigneeCompanionID, &request.AssigneeCompanionID}} {
		if len(field.raw) == 0 {
			continue
		}
		if bytes.Equal(bytes.TrimSpace(field.raw), []byte("null")) || json.Unmarshal(field.raw, field.value) != nil {
			http.Error(w, field.name+" must be a string", http.StatusBadRequest)
			return
		}
	}
	request.AssigneeUserID, request.AssigneeCompanionID = strings.TrimSpace(request.AssigneeUserID), strings.TrimSpace(request.AssigneeCompanionID)
	if request.AssigneeUserID != "" && request.AssigneeCompanionID != "" {
		http.Error(w, assigneeAmbiguousReason, http.StatusBadRequest)
		return
	}
	// The assignment hook that holdRouting installs subscribes the committed
	// assignee, replacing an unsubscribed row, before the assignment's
	// routing runs. Clearing or changing the assignee removes no earlier
	// subscription (req-operator-notifications AC-5.3).
	r, releaseRouting := s.holdRouting(r)
	defer releaseRouting()
	task, err := taskops.New(s.Store).SetAssignee(r.Context(), chi.URLParam(r, "id"), request.AssigneeUserID, request.AssigneeCompanionID)
	if err != nil {
		writeClassifiedStoreError(w, r, err, assigneeRefusals(request.AssigneeCompanionID != "")...)
		return
	}
	s.writeRedactedTaskJSON(w, r, http.StatusOK, task)
}

func (s *Server) requireMutationCapability(capability core.Capability) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			credential, ok := store.CredentialFromContext(r.Context())
			if !ok {
				var err error
				credential, err = s.authenticateHumanCredential(w, r)
				if err != nil {
					writeCredentialVerificationError(w, r, err)
					return
				}
				ok = true
			}
			if !ok || credential.Kind != core.CredentialUser {
				w.Header().Set("WWW-Authenticate", "Bearer")
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			if !s.requireSessionMutationProof(w, r, credential) {
				return
			}
			ctx := store.WithCredential(r.Context(), credential)
			ctx = store.WithActor(ctx, store.Actor{ID: store.UserActorID(credential.OwnerUserID), Role: core.ActorUser})
			ctx = store.WithWorkspaceRoleMemo(ctx)
			if workspaceID, scoped := store.WorkspaceFromContext(ctx); scoped && s.Workspaces != nil {
				if s.Memberships == nil {
					writeWorkspaceNotFound(w)
					return
				}
				allowed, err := s.Memberships.AuthorizeWorkspace(ctx, credential.OwnerUserID, workspaceID, capability)
				if err != nil {
					writeStoreFailure(w, r, err)
					return
				}
				if !allowed {
					writeWorkspaceNotFound(w)
					return
				}
			} else {
				if credential.Scope != core.CredentialScopeOperator {
					w.Header().Set("WWW-Authenticate", "Bearer")
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				// Memory-only tests and explicit non-durable deployments retain
				// the configured-token fallback. Durable stores always expose the
				// live membership authority through NewServer.
				if s.Credentials != nil && s.Memberships != nil {
					allowed, err := s.Memberships.AuthorizeDeployment(ctx, credential.OwnerUserID, capability)
					if err != nil {
						writeStoreFailure(w, r, err)
						return
					}
					if !allowed {
						w.Header().Set("WWW-Authenticate", "Bearer")
						http.Error(w, "unauthorized", http.StatusUnauthorized)
						return
					}
				}
			}
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

func (s *Server) requireWorkspaceAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authenticated, ok := s.withHumanCredential(w, r)
		if !ok {
			return
		}
		next.ServeHTTP(w, authenticated)
	})
}

// withHumanCredential keeps the workspace-read protocol boundary authenticated
// even when an explicit memory deployment has no workspace registry
// (req-security-boundaries REQ-1; component-http-api).
func (s *Server) withHumanCredential(w http.ResponseWriter, r *http.Request) (*http.Request, bool) {
	credential, ok := store.CredentialFromContext(r.Context())
	if !ok {
		var err error
		credential, err = s.authenticateHumanCredential(w, r)
		if err != nil {
			writeCredentialVerificationError(w, r, err)
			return r, false
		}
	}
	if credential.Kind != core.CredentialUser {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return r, false
	}
	if !s.requireSessionMutationProof(w, r, credential) {
		return r, false
	}
	ctx := store.WithCredential(r.Context(), credential)
	ctx = store.WithActor(ctx, store.Actor{ID: store.UserActorID(credential.OwnerUserID), Role: core.ActorUser})
	ctx = store.WithWorkspaceRoleMemo(ctx)
	return r.WithContext(ctx), true
}

// requireSelfServiceCredential authenticates the human credential that owns a
// self-service request. It never resolves a workspace and never consults a
// capability bundle: the caller's authority over the resource is the fact that
// the resource is theirs. A verification failure that is not a refused
// credential, such as a store failure while a dashboard session is checked,
// is logged redacted with the request ID before the unchanged generic 500,
// because the rule for store failures applies before the handler too
// (DEC-105(1), (5); component-http-api invariant 16).
func (s *Server) requireSelfServiceCredential(next http.Handler) http.Handler {
	return s.selfServiceCredential(next, logCredentialVerificationFailure)
}

// logCredentialVerificationFailure is the log line of a verification failure
// that is not a refused credential.
func logCredentialVerificationFailure(r *http.Request, err error) {
	log.Printf("httpapi: credential verification failed: request_id=%q method=%s path=%q error=%q", loggedRequestID(r), r.Method, loggedPath(r), redactedErrorLogText(err))
}

// selfServiceCredential is requireSelfServiceCredential with the log line of
// a verification failure given by logFailure. A route whose log must hold
// fixed fields only passes its own (notifications.go).
func (s *Server) selfServiceCredential(next http.Handler, logFailure func(*http.Request, error)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		credential, err := s.authenticateHumanCredential(w, r)
		if err != nil {
			writeCredentialVerificationErrorLogged(w, r, err, logFailure)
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
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Server) requireWorkspaceCapability(capability core.Capability) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if s.Workspaces == nil {
				authenticated, ok := s.withHumanCredential(w, r)
				if !ok {
					return
				}
				next.ServeHTTP(w, authenticated)
				return
			}
			if s.Memberships == nil {
				writeWorkspaceNotFound(w)
				return
			}
			credential, ok := store.CredentialFromContext(r.Context())
			workspaceID, scoped := store.WorkspaceFromContext(r.Context())
			if !ok || !scoped {
				writeWorkspaceNotFound(w)
				return
			}
			allowed, err := s.Memberships.AuthorizeWorkspace(r.Context(), credential.OwnerUserID, workspaceID, capability)
			if err != nil {
				writeStoreFailure(w, r, err)
				return
			}
			if !allowed {
				writeWorkspaceNotFound(w)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// writeWorkspaceNotFound answers the one workspace-visibility refusal with
// 404 and its shared body. Every cause gets the same bytes and headers
// (req-refusal-next-step AC-1.6; DEC-19).
func writeWorkspaceNotFound(w http.ResponseWriter) {
	w.Header().Set(refusalErrorCodeHeader, workspaceNotFoundCode)
	writeJSON(w, http.StatusNotFound, errWorkspaceNotVisible.Body())
}

// MailConfigured reports whether the process has an outbound mail sender
// (component-email-delivery).
func (s *Server) MailConfigured() bool { return s.MailSender != nil }

func (s *Server) requireMCPAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		provided, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		credential, verifyErr := s.verifyCredential(r.Context(), provided)
		// Every credential is a person's, so anything else is refused like an
		// unknown one and never stamped as a user's act (component-http-api
		// invariant 4; DEC-116(1)).
		if verifyErr == nil && credential.Kind != core.CredentialUser {
			verifyErr = core.ErrInvalidCredential
		}
		if verifyErr == nil {
			// A session acts as its person, so its acts are that person's
			// (req-accounts-and-membership AC-3.2; DEC-116(2)).
			actor := store.Actor{ID: store.UserActorID(credential.OwnerUserID), Role: core.ActorUser}
			ctx := store.WithCredential(r.Context(), credential)
			ctx = store.WithActor(ctx, actor)
			ctx = store.WithWorkspaceRoleMemo(ctx)
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		if !errors.Is(verifyErr, core.ErrInvalidCredential) {
			writeCredentialVerificationError(w, r, verifyErr)
			return
		}
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	})
}

func (s *Server) authenticateUserCredential(r *http.Request) (core.AuthenticatedCredential, error) {
	// A Companion token beside a person's credential gives no person's
	// authority, in any Authorization value and however its scheme is written.
	if carriesCompanionToken(r) {
		return core.AuthenticatedCredential{}, core.ErrInvalidCredential
	}
	provided, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return core.AuthenticatedCredential{}, core.ErrInvalidCredential
	}
	return s.verifyCredential(r.Context(), provided)
}

func (s *Server) authenticateHumanCredential(w http.ResponseWriter, r *http.Request) (core.AuthenticatedCredential, error) {
	// A request that carries a Companion token never falls through to the
	// session beside it.
	if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") || carriesCompanionToken(r) {
		credential, err := s.authenticateUserCredential(r)
		if err == nil && credential.Method == "" {
			credential.Method = core.CredentialMethodBearer
		}
		return credential, err
	}
	if s.InvitationSessions == nil {
		return core.AuthenticatedCredential{}, core.ErrInvalidCredential
	}
	cookie, err := r.Cookie(dashboardSessionCookie)
	if err != nil || cookie.Value == "" {
		return core.AuthenticatedCredential{}, core.ErrInvalidCredential
	}
	credential, err := s.InvitationSessions.VerifyDashboardSession(r.Context(), cookie.Value)
	// SessionExpiresAt is nonzero only when this verification's refresh won,
	// so the cookie is re-set exactly when the stored expiry moved
	// (component-identity-membership).
	if err == nil && !credential.SessionExpiresAt.IsZero() && !holdsSessionRefreshCookie(r) {
		setDashboardSessionCookie(w, r, s.InvitationDelivery.PublicURL, cookie.Value, credential.SessionExpiresAt)
	}
	return credential, err
}

func (s *Server) requireSessionMutationProof(w http.ResponseWriter, r *http.Request, credential core.AuthenticatedCredential) bool {
	if credential.Method != core.CredentialMethodSession || r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
		return true
	}
	if r.Header.Get("X-Conveyor-CSRF") != "1" {
		http.Error(w, "CSRF proof required", http.StatusForbidden)
		return false
	}
	return s.requireRequestOrigin(w, r)
}

func (s *Server) requireRequestOrigin(w http.ResponseWriter, r *http.Request) bool {
	expectedOrigin := s.InvitationDelivery.PublicURL
	if expectedOrigin == "" {
		scheme := "http"
		if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
			scheme = "https"
		}
		expectedOrigin = scheme + "://" + r.Host
	}
	if origin := strings.TrimRight(strings.TrimSpace(r.Header.Get("Origin")), "/"); origin == "" || origin != expectedOrigin {
		http.Error(w, "invalid request origin", http.StatusForbidden)
		return false
	}
	return true
}

func (s *Server) verifyCredential(ctx context.Context, provided string) (core.AuthenticatedCredential, error) {
	if s.Credentials != nil {
		return s.Credentials.VerifyCredential(ctx, provided)
	}
	// Memory-only tests and explicit non-durable deployments have no identity
	// registry. Their configured shared token models the seeded legacy PAT.
	if s.BearerToken != "" && subtle.ConstantTimeCompare([]byte(provided), []byte(s.BearerToken)) == 1 {
		return core.AuthenticatedCredential{ID: "legacy", OwnerUserID: "local-operator", Kind: core.CredentialUser, Scope: core.CredentialScopeOperator}, nil
	}
	return core.AuthenticatedCredential{}, core.ErrInvalidCredential
}

// writeCredentialVerificationError answers a credential that was not verified.
// A refused credential is a 401. Any other error is a failure to check it, so it
// is logged and answers a generic 500.
func writeCredentialVerificationError(w http.ResponseWriter, r *http.Request, err error) {
	writeCredentialVerificationErrorLogged(w, r, err, logCredentialVerificationFailure)
}

// writeCredentialVerificationErrorLogged is writeCredentialVerificationError
// with the log line given by logFailure. It is the only place that logs the
// failure, so a request writes one line.
func writeCredentialVerificationErrorLogged(w http.ResponseWriter, r *http.Request, err error, logFailure func(*http.Request, error)) {
	if errors.Is(err, core.ErrInvalidCredential) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	logFailure(r, err)
	http.Error(w, "credential verification failed", http.StatusInternalServerError)
}

type reviewRequest struct {
	Action     core.InterventionAction `json:"action"`
	ReasonCode string                  `json:"reason_code"`
	Comment    string                  `json:"comment"`
}

type closeTaskRequest struct {
	Reason     string `json:"reason"`
	ReasonCode string `json:"reason_code"`
	Comment    string `json:"comment"`
}

type removeTaskDependencyRequest struct {
	Reason    string `json:"reason"`
	RequestID string `json:"request_id"`
}

type addTaskDependencyRequest struct {
	DependsOnTaskID string `json:"depends_on_task_id"`
	Reason          string `json:"reason"`
	RequestID       string `json:"request_id"`
}

func (s *Server) addTaskDependency(w http.ResponseWriter, r *http.Request) {
	var request addTaskDependencyRequest
	if err := decodeStrictBoundedJSON(w, r, taskRouteBodyLimit, &request); err != nil {
		writeBodyDecodeError(w, err)
		return
	}
	r, releaseRouting := s.holdRouting(r)
	defer releaseRouting()
	addCtx, outcome := store.WithMutationOutcome(r.Context())
	result, err := s.Store.AddTaskDependency(addCtx, store.DependencyAdditionRequest{
		TaskID: chi.URLParam(r, "id"), DependsOnTaskID: request.DependsOnTaskID,
		Reason: request.Reason, RequestID: request.RequestID,
	})
	// A request that commits its audit record is the person's dependency
	// action on the task, whether or not the edge already existed and
	// whether or not the response read after the commit failed. A
	// request-id replay and a failure before the commit subscribe nobody
	// (req-operator-notifications AC-5.4; component-operator-notifications
	// invariant 17).
	if outcome.Committed() {
		s.participate(r.Context(), "", chi.URLParam(r, "id"))
	}
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			http.Error(w, err.Error(), http.StatusNotFound)
		case errors.Is(err, store.ErrTaskTerminal), errors.Is(err, store.ErrTaskDependencyCycle), errors.Is(err, store.ErrTaskDependencyConflict):
			http.Error(w, err.Error(), http.StatusConflict)
		case errors.Is(err, store.ErrTaskDependencyInvalid):
			http.Error(w, store.ErrTaskDependencyInvalid.Error(), http.StatusBadRequest)
		default:
			writeStoreFailure(w, r, err)
		}
		return
	}
	s.writeRedactedTaskJSON(w, r, http.StatusOK, result)
}

func (s *Server) removeTaskDependency(w http.ResponseWriter, r *http.Request) {
	var request removeTaskDependencyRequest
	if err := decodeBoundedJSON(w, r, taskRouteBodyLimit, &request); err != nil {
		writeBodyDecodeError(w, err)
		return
	}
	r, releaseRouting := s.holdRouting(r)
	defer releaseRouting()
	removeCtx, outcome := store.WithMutationOutcome(r.Context())
	result, err := s.Store.RemoveTaskDependency(removeCtx, store.DependencyRemovalRequest{
		TaskID: chi.URLParam(r, "id"), DependsOnTaskID: chi.URLParam(r, "dependency_id"),
		Reason: request.Reason, RequestID: request.RequestID,
	})
	// A committed removal subscribes the person, also when only the
	// response read after the commit failed. A request-id replay and a
	// failure before the commit subscribe nobody
	// (component-operator-notifications invariant 17).
	if outcome.Committed() {
		s.participate(r.Context(), "", chi.URLParam(r, "id"))
	}
	if err != nil {
		writeClassifiedStoreError(w, r, err,
			refuseSentinel(store.ErrTaskDependencyInvalid, http.StatusBadRequest, store.ErrTaskDependencyInvalid.Error()),
			refuseSentinel(store.ErrDependencyEdgeNotFound, http.StatusBadRequest, store.ErrDependencyEdgeNotFound.Error()),
			refuseSentinel(store.ErrTaskDependencyConflict, http.StatusBadRequest, "request_id was already used for different dependency removal inputs"),
			refuseSentinel(store.ErrNotFound, http.StatusBadRequest, "task not found"))
		return
	}
	s.writeRedactedTaskJSON(w, r, http.StatusOK, result)
}

func (s *Server) closeTask(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	task, err := s.Store.GetTask(r.Context(), id)
	if err != nil {
		writeTaskReadFailure(w, r, err)
		return
	}
	if core.TaskTerminal(task.State) {
		writeActionRefusal(w, http.StatusConflict, core.TaskTerminalRefusal(store.ErrTaskTerminal, core.RecoveryOpClose, task.ID))
		return
	}
	var request closeTaskRequest
	if err = decodeOptionalBoundedJSON(w, r, taskRouteBodyLimit, &request); err != nil {
		writeBodyDecodeError(w, err)
		return
	}
	// Both fields are optional and counted after trimming. A reason is prose of
	// at most 255 characters, counted in runes. With no reason, a reason_code is
	// a code of at most 64 bytes. When both are blank, the operator gave no
	// reason, and the recorded reason code is `cancelled`
	// (req-task-lifecycle-and-queue REQ-8, AC-8.2; component-task-lifecycle
	// invariant 31).
	reason := strings.TrimSpace(request.Reason)
	switch {
	case utf8.RuneCountInString(reason) > 255:
		http.Error(w, "reason must be at most 255 characters", http.StatusBadRequest)
		return
	case reason == "":
		reason = strings.TrimSpace(request.ReasonCode)
		if len(reason) > 64 {
			http.Error(w, "reason_code must be at most 64 bytes", http.StatusBadRequest)
			return
		}
		if reason == "" {
			reason = "cancelled"
		}
	}
	latest, hasJob, err := s.Store.GetLatestJob(r.Context(), id)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	if !hasJob {
		latest = core.Job{}
	}
	intervention := core.Intervention{TaskID: id, JobID: latest.ID, Action: core.InterventionCancel, ReasonCode: reason, Comment: strings.TrimSpace(request.Comment)}
	if s.OnIntervention != nil {
		err = s.OnIntervention(r.Context(), task, latest, intervention)
	} else {
		_, err = taskops.New(s.Store).Cancel(r.Context(), intervention)
	}
	if err != nil {
		var invalid *core.ErrInvalidTransition
		if errors.Is(err, store.ErrTaskTerminal) || errors.Is(err, store.ErrRefusal) || errors.As(err, &invalid) {
			if refusal := taskActRefusal(err, core.RecoveryOpClose, task.ID); refusal != nil {
				writeActionRefusal(w, http.StatusConflict, refusal)
				return
			}
			if writeTypedRefusal(w, err, http.StatusConflict) {
				return
			}
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		writeStoreFailure(w, r, err)
		return
	}
	updated, err := s.Store.GetTask(r.Context(), id)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	// The cancel committed before this read, so the answer is 200 and not 202
	// (req-task-lifecycle-and-queue REQ-8; component-task-lifecycle invariant 31).
	s.writeRedactedTaskJSON(w, r, http.StatusOK, updated)
}

func (s *Server) reviewTask(w http.ResponseWriter, r *http.Request) {
	// A gate review, answering an agent question included, is the person's
	// participation in the task. Each branch that commits subscribes the
	// person once, before the barrier releases the review's routing
	// (req-operator-notifications AC-5.4; component-operator-notifications
	// invariant 17).
	r, releaseRouting := s.holdRouting(r)
	defer releaseRouting()
	id := chi.URLParam(r, "id")
	task, err := s.Store.GetTask(r.Context(), id)
	if err != nil {
		writeTaskReadFailure(w, r, err)
		return
	}
	if !reviewable(task.State) {
		http.Error(w, "task is not at a human gate", http.StatusConflict)
		return
	}
	// Only a person outside a work-order claim decides a plan approval gate.
	if task.GateKind == core.GateKindPlanApproval && requestClaimMarker(r) != "" {
		writePlanActError(w, r, planClaimRefusal("approve a plan"))
		return
	}
	_, planRevisionGate, err := dispatch.PendingPlanRevisionGate(r.Context(), s.Store, id)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	var request reviewRequest
	if err := decodeBoundedJSON(w, r, taskRouteBodyLimit, &request); err != nil {
		writeBodyDecodeError(w, err)
		return
	}
	if !request.Action.Valid() || request.Action == core.InterventionCancel {
		http.Error(w, "invalid review action", http.StatusBadRequest)
		return
	}
	if task.State == core.TaskApproved && request.Action == core.InterventionApprove {
		// Approval never merges; name the separate merge act so a CLI caller
		// can find it (req-review-gates-evidence AC-1.1; component-runtime).
		http.Error(w, fmt.Sprintf("approved tasks must use the merge operation; run `conveyor task merge %s`", task.ID), http.StatusConflict)
		return
	}
	request.ReasonCode = strings.TrimSpace(request.ReasonCode)
	if request.ReasonCode == "" || len(request.ReasonCode) > 64 {
		http.Error(w, "reason_code is required and must be at most 64 characters", http.StatusBadRequest)
		return
	}
	request.Comment = strings.TrimSpace(request.Comment)
	if planRevisionGate {
		if request.Action == core.InterventionRedirect {
			request.Comment, err = core.NormalizeWorkOrderOperatorDirection(request.Comment)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
		valid := request.Action == core.InterventionReject && request.ReasonCode == dispatch.PlanRevisionRejectedReasonCode
		valid = valid || request.Action == core.InterventionRedirect && request.ReasonCode == dispatch.PlanRevisionApprovedReasonCode
		valid = valid || request.Action == core.InterventionRedirect && request.ReasonCode == dispatch.PlanRevisionDeclinedReasonCode && request.Comment != ""
		if !valid {
			http.Error(w, "plan-revision decision requires an approved, declined-with-direction, or rejected reason code", http.StatusBadRequest)
			return
		}
	}
	checkoutCommand, checkoutAvailable, checkoutGuidance := s.checkoutState(id)
	if request.Action == core.InterventionPull && !checkoutAvailable {
		http.Error(w, checkoutGuidance, http.StatusConflict)
		return
	}
	latestJob, hasJob, err := s.Store.GetLatestJob(r.Context(), id)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	jobID := ""
	if hasJob {
		jobID = latestJob.ID
	}
	intervention := core.Intervention{
		TaskID: id, JobID: jobID, Action: request.Action,
		ReasonCode: request.ReasonCode, Comment: request.Comment,
	}
	participated := false
	participate := func() {
		if !participated {
			participated = true
			s.participate(r.Context(), task.Workspace, id)
		}
	}
	if request.Action != core.InterventionPull {
		command := core.TaskInterventionApproveReview
		switch request.Action {
		case core.InterventionReject:
			command = core.TaskInterventionReject
		case core.InterventionRedirect:
			command = core.TaskInterventionRedirect
		}
		if _, err := core.TransitionTask(task.State, command); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
	}
	if request.Action == core.InterventionApprove && (task.GateKind == core.GateKindReviewBounceLimit || task.GateKind == core.GateKindJobFailure) {
		// The approve is refused before any intervention is recorded, with the
		// predicate the next action uses to withhold it. The dispatcher applies
		// it again under the task's lock.
		if err := store.ApproveRefusal(r.Context(), s.Store, task); err != nil {
			if writeApproveRefusal(w, err) {
				return
			}
			writeStoreFailure(w, r, err)
			return
		}
	}
	// The approve act at an enforcing task's merge gate is the person's
	// counted approval: it records the approval at a ready reviewed head and
	// approves the task only when every requirement is met, so Approve only
	// never passes the count (req-risk-based-review AC-8.3, AC-8.7;
	// component-risk-review invariant 22).
	if request.Action == core.InterventionApprove && task.State == core.TaskAwaiting && task.GateKind == core.GateKindMergeApproval && task.SetupContract.Risk.Enforcing() {
		if s.OnRecordApproval == nil {
			http.Error(w, "approval recording is not configured", http.StatusNotImplemented)
			return
		}
		_, err := s.OnRecordApproval(r.Context(), task, store.ActorFromContext(r.Context()), task.ReviewedHeadSHA)
		if approvalCommitted(err) {
			participate()
		}
		if err != nil {
			s.writeApprovalOutcome(w, r, task.ID, err)
			return
		}
	}
	interventionRecorded := false
	if planRevisionGate {
		// A revision approval can make a plan order claimable immediately. Record
		// the decision before that transition so context assembly cannot observe
		// the re-entry order without its approving direction (REQ-2, AC-2.2).
		if err := s.Store.CreateIntervention(r.Context(), intervention); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			writeStoreFailure(w, r, err)
			return
		}
		interventionRecorded = true
		participate()
	}
	if s.OnIntervention != nil {
		if err := s.OnIntervention(r.Context(), task, latestJob, intervention); err != nil {
			// A failure after the intervention's first durable write still
			// subscribes the person; the answer stays the error's own
			// (component-operator-notifications invariant 17).
			var interventionCommitted *dispatch.InterventionCommittedError
			if errors.As(err, &interventionCommitted) {
				participate()
			}
			var invalidTransition *core.ErrInvalidTransition
			var riskOpen *store.PlanRiskRatingOpenError
			var notReady *dispatch.ErrGateMergeNotReady
			switch {
			case errors.As(err, &riskOpen):
				writePlanRiskRatingOpen(w, riskOpen)
			case writeApproveRefusal(w, err):
			case errors.As(err, &notReady), errors.Is(err, dispatch.ErrReviewedHeadUnavailable):
				// An approve at the merge gate on a moved head started the
				// review of the new commits and recorded nothing
				// (req-review-gates-evidence AC-4.7). The refusal names the
				// readiness cause and its next step (req-refusal-next-step
				// AC-1.1; DEC-184(2)).
				writeMergeRouteError(w, r, err, task.ID, dispatch.MergeActApprove)
			case errors.As(err, &invalidTransition):
				http.Error(w, err.Error(), http.StatusConflict)
			case github.ErrorCategory(err) != "" && !errors.Is(err, store.ErrBackendOperation):
				// A forge failure keeps its answer and its remedy.
				http.Error(w, err.Error(), http.StatusInternalServerError)
			case isOperationRefusal(err):
				// A task closed while a decision completes refuses the recovery.
				http.Error(w, err.Error(), http.StatusConflict)
			default:
				writeStoreFailure(w, r, err)
			}
			return
		}
		participate()
	}
	if !interventionRecorded {
		if err := s.Store.CreateIntervention(r.Context(), intervention); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			writeStoreFailure(w, r, err)
			return
		}
		participate()
	}
	if s.OnIntervention == nil && request.Action == core.InterventionRedirect && s.OnCreate != nil {
		s.OnCreate(r.Context(), id)
	}
	updated, err := s.Store.GetTask(r.Context(), id)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	s.writeRedactedTaskJSON(w, r, http.StatusAccepted, map[string]any{
		"task":               updated,
		"checkout_command":   checkoutCommand,
		"checkout_available": checkoutAvailable,
		"checkout_guidance":  checkoutGuidance,
	})
}

// writePlanRiskRatingOpen answers a plan approval that waits for the plan
// version's risk order under enforce: 409 with the refusal code, a plain
// message, and the open order's ID. The refusal recorded no intervention and
// changed no plan state (req-risk-based-review AC-4.8;
// component-task-lifecycle invariant 54).
func writePlanRiskRatingOpen(w http.ResponseWriter, refusal *store.PlanRiskRatingOpenError) {
	writeJSON(w, http.StatusConflict, planRiskRatingOpenBody(refusal))
}

func planRiskRatingOpenBody(refusal *store.PlanRiskRatingOpenError) map[string]any {
	return map[string]any{
		"error":              store.PlanRiskRatingOpenCode,
		"message":            "The plan cannot be approved yet. Its risk order must finish or be cancelled first.",
		"risk_work_order_id": refusal.WorkOrderID,
		"plan_version":       refusal.PlanVersion,
	}
}

// writeApproveRefusal answers an approve that store.ApproveRefusal refused:
// 409 with the refusal code and its plain sentence, which carries no
// identifier. It reports false, and writes nothing, for any other error.
func writeApproveRefusal(w http.ResponseWriter, err error) bool {
	code, message := "", ""
	switch {
	case errors.Is(err, store.ErrApproveWithoutReview):
		code, message = core.ApproveWithoutReviewCode, core.ApproveWithoutReviewRefusal
	case errors.Is(err, store.ErrAgentApprovalNeeded):
		code, message = core.AgentApprovalNeededCode, core.AgentApprovalNeededRefusal
	default:
		return false
	}
	writeJSON(w, http.StatusConflict, map[string]string{"error": code, "message": message})
	return true
}

func (s *Server) mergeTask(w http.ResponseWriter, r *http.Request) {
	// The merge act is the person's participation in the task: a merge, or
	// an approval it records short of the required count, subscribes the
	// person before the barrier releases the merge's routing. A refusal that
	// recorded nothing subscribes nobody (req-operator-notifications AC-5.4;
	// component-operator-notifications invariant 17).
	r, releaseRouting := s.holdRouting(r)
	defer releaseRouting()
	id := chi.URLParam(r, "id")
	task, err := s.Store.GetTask(r.Context(), id)
	if err != nil {
		writeTaskReadFailure(w, r, err)
		return
	}
	if task.State == core.TaskAwaiting && task.GateKind == core.GateKindMergeApproval {
		s.mergeTaskAtGate(w, r, task)
		return
	}
	if task.State != core.TaskApproved && task.State != core.TaskMerged {
		writeActionRefusal(w, http.StatusConflict, dispatch.MergeNotApprovedRefusal(errors.New("task is not approved for merge"), task.ID))
		return
	}
	if s.OnMerge == nil {
		http.Error(w, "merge operation is not configured", http.StatusNotImplemented)
		return
	}
	actor, err := store.RequireActor(r.Context())
	if err != nil {
		http.Error(w, "merge requires an authenticated operator", http.StatusForbidden)
		return
	}
	err = s.OnMerge(r.Context(), task, actor)
	if approvalCommitted(err) {
		s.participate(r.Context(), task.Workspace, id)
	}
	if err != nil {
		// A person's merge of an enforcing task short of its approvals
		// records the approval and lands nothing (req-risk-based-review
		// AC-8.7).
		var pending *dispatch.RiskApprovalPending
		if errors.As(err, &pending) {
			s.writeRiskApprovalPending(w, r, id, pending)
			return
		}
		writeMergeRouteError(w, r, err, id, dispatch.MergeActMerge)
		return
	}
	updated, err := s.Store.GetTask(r.Context(), id)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	if updated.State != core.TaskMerged {
		writeActionRefusal(w, http.StatusConflict, dispatch.MergeNotConfirmedRefusal(id))
		return
	}
	s.writeRedactedTaskJSON(w, r, http.StatusOK, updated)
}

// mergeTaskAtGate is the one-act operator merge at the merge_approval gate
// (DEC-64(1)-(6),(9)). The route's operate_gates capability check already
// ran; the act runs as the request credential's actor. A refusal names the
// readiness state and leaves the gate pending.
func (s *Server) mergeTaskAtGate(w http.ResponseWriter, r *http.Request, task core.Task) {
	if s.OnGateMerge == nil {
		http.Error(w, "merge operation is not configured", http.StatusNotImplemented)
		return
	}
	actor, err := store.RequireActor(r.Context())
	if err != nil {
		http.Error(w, "merge requires an authenticated operator", http.StatusForbidden)
		return
	}
	updated, err := s.OnGateMerge(r.Context(), task, actor)
	if approvalCommitted(err) {
		// mergeTask holds the routing barrier for this act.
		s.participate(r.Context(), task.Workspace, task.ID)
	}
	var notReady *dispatch.ErrGateMergeNotReady
	var pending *dispatch.RiskApprovalPending
	switch {
	case errors.As(err, &pending):
		// A merge short of an enforcing task's required approvals records
		// the person's approval, lands nothing, and answers what is still
		// needed (req-risk-based-review AC-8.7).
		s.writeRiskApprovalPending(w, r, task.ID, pending)
		return
	case errors.As(err, &notReady):
		// The refusal keeps the readiness state beside the shared body
		// (req-refusal-next-step AC-1.1; DEC-64(2,3)).
		writeGateNotReady(w, dispatch.GateNotReadyRefusal(notReady, task.ID, dispatch.MergeActMerge), notReady.State)
		return
	case errors.Is(err, dispatch.ErrGateMergeUnconfirmed):
		// A recorded uncertain merge keeps the refusal of its own cause.
		if writeTypedRefusal(w, err, http.StatusConflict) {
			return
		}
		writeActionRefusal(w, http.StatusConflict, dispatch.MergeNotConfirmedRefusal(task.ID))
		return
	case err != nil:
		writeMergeRouteError(w, r, err, task.ID, dispatch.MergeActMerge)
		return
	case updated.State != core.TaskMerged:
		writeActionRefusal(w, http.StatusConflict, dispatch.MergeNotConfirmedRefusal(task.ID))
		return
	}
	s.mergeReadiness.forget(r.Context(), task.ID)
	s.writeRedactedTaskJSON(w, r, http.StatusOK, updated)
}

func (s *Server) fixMergeConflict(w http.ResponseWriter, r *http.Request) {
	r, releaseRouting := s.holdRouting(r)
	defer releaseRouting()
	task, err := s.Store.GetTask(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeTaskReadFailure(w, r, err)
		return
	}
	if s.OnConflictFix == nil {
		http.Error(w, "merge conflict dispatch is not configured", http.StatusNotImplemented)
		return
	}
	order, err := s.OnConflictFix(r.Context(), task)
	if err != nil {
		// A failure after the blocked event committed still subscribes the
		// person; the answer stays the error's own (component-operator-
		// notifications invariant 17).
		var fixRecorded *dispatch.ConflictFixRecordedError
		if errors.As(err, &fixRecorded) {
			s.participate(r.Context(), task.Workspace, task.ID)
		}
		writeMergeRouteError(w, r, err, task.ID, dispatch.MergeActConflictFix)
		return
	}
	// Fixing a merge conflict is the person's participation in the task
	// (req-operator-notifications AC-5.4).
	s.participate(r.Context(), task.Workspace, task.ID)
	writeJSON(w, http.StatusAccepted, order)
}

// writeMergeRouteError answers a merge act's failure: a refusal or a forge
// failure keeps 409 and its remedy, and a store failure answers the generic 500
// (DEC-105(1); req-delivery-and-forge AC-1.4, AC-1.8). A typed refusal answers
// the shared refusal body with 409 (DEC-184(2)).
func writeMergeRouteError(w http.ResponseWriter, r *http.Request, err error, taskID string, act dispatch.MergeAct) {
	if dispatch.MergeRouteRefusal(err) {
		if writeTypedRefusal(w, err, http.StatusConflict) {
			return
		}
		if refusal := dispatch.MergeRouteRefusalFor(err, taskID, act); refusal != nil {
			var notReady *dispatch.ErrGateMergeNotReady
			if errors.As(err, &notReady) {
				writeGateNotReady(w, refusal, notReady.State)
				return
			}
			writeActionRefusal(w, http.StatusConflict, refusal)
			return
		}
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	writeStoreFailure(w, r, err)
}

func reviewable(state core.TaskState) bool {
	return state == core.TaskAwaiting || state == core.TaskApproved
}

type createTaskReq struct {
	repositoryInstallAttempt int
	attachments              []store.ArtifactUpload
	multipartIntake          bool
	// title holds the optional explicit title (req-intake-and-triage AC-1.3).
	title intakeTitleInput
	// plan holds the intake plan fields plan_state, plan, plan_base_commit,
	// plan_approved, and plan_review_seats (component-plan-state, Public
	// surfaces; req-task-plan-state AC-2.7).
	plan intakePlanInput
	// branch holds the branch and consolidation fields (req-crates AC-7.8;
	// req-task-branch-assignment AC-2.13).
	branch intakeBranchInput
	// claimMarker names the header, query, body field, or tool argument that
	// ties the request to a work-order claim, or is empty.
	claimMarker string

	Body            string               `json:"body"`
	Repo            string               `json:"repo"`
	BaseBranch      string               `json:"base_branch"`
	Source          string               `json:"source"`
	Level           core.EscalationLevel `json:"level"`
	Hold            bool                 `json:"hold"`                    // deprecated input; intake refuses true after the idempotency lookup (DEC-125(3))
	SpecApproval    *bool                `json:"spec_approval,omitempty"` // legacy alias of plan_state (component-plan-state invariant 1)
	MergeApproval   *bool                `json:"merge_approval,omitempty"`
	Setup           string               `json:"setup,omitempty"`
	DependsOn       []string             `json:"depends_on,omitempty"`
	RequirementIDs  []string             `json:"requirement_ids,omitempty"`
	SystemDesignIDs []string             `json:"system_design_ids,omitempty"`
	// CrateID names the open crate the task joins at creation. The creating
	// transaction validates it, and it attaches no requirement by itself
	// (component-crates invariant 7; req-crates AC-2.1, AC-3.1).
	CrateID string `json:"crate_id,omitempty"`
}

func (req *createTaskReq) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	for name := range fields {
		if strings.EqualFold(name, "mode") {
			return fmt.Errorf("mode is retired and must not be supplied")
		}
		switch strings.ToLower(name) {
		case "setup", "setup_contract", "policy_contract", "execution_settings", "routing", "harness", "model", "effort", "argv":
			return fmt.Errorf("%s is retired execution detail and must not be supplied", name)
		}
	}
	type request createTaskReq
	if err := json.Unmarshal(data, (*request)(req)); err != nil {
		return err
	}
	req.title = decodeIntakeTitleField(fields)
	req.plan = decodeIntakePlanFields(fields)
	req.branch = decodeIntakeBranchFields(fields)
	req.claimMarker = fieldsClaimMarker(fields)
	return nil
}

func (s *Server) createTask(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "multipart/form-data") {
		s.createTaskWithAttachments(w, r)
		return
	}
	var req createTaskReq
	if err := decodeBoundedJSON(w, r, taskCreateBodyLimit, &req); err != nil {
		writeBodyDecodeError(w, err)
		return
	}
	if marker := requestClaimMarker(r); marker != "" {
		req.claimMarker = marker
	}
	result, err := s.createTaskRecord(r.Context(), req, "", "api")
	if err != nil {
		writeTaskCreateError(w, r, err)
		return
	}
	s.writeTaskJSON(w, r, http.StatusCreated, newTaskCreateResponse(result.Task, req.Body))
}

// taskCreateResponse is the task-creation reply: the task's own fields at the
// top level, as clients have always read them, and advice on the submitted
// description when there is any.
type taskCreateResponse struct {
	core.Task
	SizeWarnings []string `json:"size_warnings,omitempty"`
}

// The reply keeps the description as the request sent it. It shows no other
// person's text, because a retry that names a stored task with another
// description is refused.
//
// newTaskCreateResponse measures the submitted body, not the stored one, so a
// repeated request gets the same advice as the first.
func newTaskCreateResponse(task core.Task, submittedBody string) taskCreateResponse {
	return taskCreateResponse{Task: task, SizeWarnings: core.TaskDescriptionWarnings(submittedBody)}
}

func (s *Server) createTaskWithAttachments(w http.ResponseWriter, r *http.Request) {
	limit := s.multipartTaskIntakeLimit
	if limit <= 0 {
		limit = maxMultipartTaskIntakeBytes
	}
	tooLarge := fmt.Sprintf("attachment task request exceeds the %d-byte multipart intake limit", limit)
	// The whole request is bounded before parsing; every refusal precedes
	// opening, validating, titling, or persisting an attachment
	// (component-artifacts "Atomic multipart intake").
	if err := parseWholeForm(w, r, limit, maxArtifactBytes); err != nil {
		if errors.Is(err, errBodyTooLarge) {
			http.Error(w, tooLarge, http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "invalid attachment task form: "+err.Error(), http.StatusBadRequest)
		return
	}
	defer r.MultipartForm.RemoveAll()
	var req createTaskReq
	if err := json.Unmarshal([]byte(r.FormValue("task")), &req); err != nil {
		http.Error(w, "invalid task metadata: "+err.Error(), http.StatusBadRequest)
		return
	}
	req.multipartIntake = true
	for _, header := range r.MultipartForm.File["attachments"] {
		upload, err := readTaskAttachment(header)
		if err != nil {
			http.Error(w, fmt.Sprintf("attachment %s: %v", safeFilename(header), err), http.StatusBadRequest)
			return
		}
		req.attachments = append(req.attachments, upload)
	}
	if marker := requestClaimMarker(r); marker != "" {
		req.claimMarker = marker
	}
	result, err := s.createTaskRecord(r.Context(), req, r.FormValue("idempotency_key"), "api")
	if err != nil {
		writeTaskCreateError(w, r, err)
		return
	}
	status := http.StatusCreated
	if !result.Created {
		status = http.StatusOK
	}
	s.writeTaskJSON(w, r, status, newTaskCreateResponse(result.Task, req.Body))
}

func readTaskAttachment(header *multipart.FileHeader) (store.ArtifactUpload, error) {
	file, err := header.Open()
	if err != nil {
		return store.ArtifactUpload{}, err
	}
	defer file.Close()
	content, err := io.ReadAll(io.LimitReader(file, maxArtifactBytes+1))
	if err != nil {
		return store.ArtifactUpload{}, err
	}
	media, err := core.ValidateArtifactMedia(header.Header.Get("Content-Type"), content)
	if err != nil {
		return store.ArtifactUpload{}, err
	}
	return store.ArtifactUpload{Name: safeFilename(header), ContentType: media, Content: content}, nil
}

// defaultTaskListLimit bounds a GET /v1/tasks request that sends no limit, so
// an unparameterized read never loads the workspace's whole history
// (component-http-api, Task list read).
const defaultTaskListLimit = 100

// listTasks serves one page of task rows under the shared filter family. The
// paging headers are always set; without limit they state the default.
func (s *Server) listTasks(w http.ResponseWriter, r *http.Request) {
	query, _, err := parseTaskOperationsQuery(r)
	if err != nil {
		writeTaskFilterParseError(w, err)
		return
	}
	if query.Limit == 0 {
		query.Limit = defaultTaskListLimit
	}
	page, err := s.readTaskPage(r.Context(), query)
	if err != nil {
		log.Printf("handle API request: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	s.writeTasks(w, r, page, query.Limit, query.Offset)
}

// writeTaskFilterParseError answers a shared-filter parse failure. GET /v1/tasks
// writes JSON invalid_input only for no_crate together with crate; other
// parse errors stay plain-text 400 (req-crates AC-9.1; component-crates
// Public surfaces).
func writeTaskFilterParseError(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrNoCrateWithCrate) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_input", "message": err.Error()})
		return
	}
	http.Error(w, err.Error(), http.StatusBadRequest)
}

func (s *Server) getTask(w http.ResponseWriter, r *http.Request) {
	t, err := s.Store.GetTask(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeTaskReadFailure(w, r, err)
		return
	}
	t.Context, err = store.TaskContextForTask(r.Context(), s.Store, t.ID)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	// This read may serve a row stored raw, so its text passes the redactor
	// without rewriting the row. A stage's delivery doesn't take this path: it
	// receives the body as submitted (req-security-boundaries REQ-3, REQ-5;
	// req-intake-and-triage AC-1.2).
	redactor, err := s.mcpReadRedactor(r.Context())
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	response, ok := s.taskResponse(w, r, t)
	if !ok {
		return
	}
	// A merged task carries its live status in each relevant environment
	// (component-production-feedback, Public surfaces; invariant 19).
	live, merged, err := s.feedbackTaskEnvironments(r.Context(), t)
	if err == nil {
		response, err = withFeedbackEnvironments(response, live, merged)
	}
	if err == nil {
		response, err = s.withEnvironmentPreviews(r.Context(), response, t.Repo)
	}
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	rendered, err := renderMCPReadItem(response, redactor)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, rendered)
}

// listJobs serves one store page of a task's jobs (DEC-105(4)).
func (s *Server) listJobs(w http.ResponseWriter, r *http.Request) {
	listed, ok := readListPage(w, r, defaultHistoryPageLimit)
	if !ok {
		return
	}
	page, err := s.Store.ListJobPage(r.Context(), chi.URLParam(r, "id"), listed.query())
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	listed.writeHeaders(w, page.Total)
	writeJSON(w, http.StatusOK, page.Jobs)
}

// listEvents serves one store page of a task's ledger under the request's
// workspace scope (DEC-105(4); component-http-api invariant 13). The task event
// window route keeps its own cursor traversal
// (req-task-lifecycle-and-queue AC-10.1).
func (s *Server) listEvents(w http.ResponseWriter, r *http.Request) {
	listed, ok := readListPage(w, r, defaultHistoryPageLimit)
	if !ok {
		return
	}
	redactor, err := s.mcpReadRedactor(r.Context())
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	snap := redact.SnapshotOf(redactor)
	if eventsETagProbe != nil {
		eventsETagProbe()
	}
	var (
		page        store.EventPage
		etag        string
		conditional bool
	)
	for range eventPageBindAttempts {
		etag, conditional, err = s.eventsPageETag(r.Context(), chi.URLParam(r, "id"), listed, snap)
		if err != nil {
			writeStoreFailure(w, r, err)
			return
		}
		if conditional && !snap.Moved() && ifNoneMatchAdmits(r.Header.Values("If-None-Match"), etag) {
			w.Header().Set("ETag", etag)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if eventsPageBoundProbe != nil {
			eventsPageBoundProbe()
		}
		page, err = s.Store.ListEventPage(r.Context(), chi.URLParam(r, "id"), listed.query())
		if err != nil {
			writeStoreFailure(w, r, err)
			return
		}
		if !conditional {
			break
		}
		bound, boundConditional, err := s.eventsPageETag(r.Context(), chi.URLParam(r, "id"), listed, snap)
		if err != nil {
			writeStoreFailure(w, r, err)
			return
		}
		if boundConditional && bound == etag {
			break
		}
		etag = ""
	}
	// This read may serve a row stored raw, so its text passes the redactor
	// without rewriting the row (req-security-boundaries REQ-5). The paging
	// headers go out only with the rows, so a failed read states no page.
	if err = s.annotateEventActorOwners(r.Context(), page.Events); err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	for index, event := range page.Events {
		if page.Events[index], err = redactEventForRead(event, redactor); err != nil {
			writeStoreFailure(w, r, fmt.Errorf("event %d: %w", event.ID, err))
			return
		}
	}
	if eventsPageRenderedProbe != nil {
		eventsPageRenderedProbe()
	}
	if snap.Moved() {
		// A registry or event change after these bytes were rendered must not
		// label them. A later conditional GET would keep the old text.
		etag = ""
	}
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	listed.writeHeaders(w, page.Total)
	writeJSON(w, http.StatusOK, page.Events)
}

func (s *Server) streamEvents(w http.ResponseWriter, r *http.Request) {
	// mode=notify is the dashboard's fingerprint stream; without mode the
	// legacy replay is unchanged (task 261015-3721c6; component-http-api).
	notify := false
	if values, present := r.URL.Query()["mode"]; present {
		if len(values) != 1 || values[0] != "notify" {
			http.Error(w, "mode must be notify or omitted", http.StatusBadRequest)
			return
		}
		notify = true
	}
	task, err := s.Store.GetTask(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeTaskReadFailure(w, r, err)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	// Subscribe before the first read, so a commit between that read and the
	// first wait still wakes the stream (component-http-api, "When a task
	// stream reads").
	wake := s.openTaskWake(taskStreamWorkspace(r.Context(), task), chi.URLParam(r, "id"), notify)
	defer wake.close()
	if notify {
		s.streamTaskEventNotifications(w, flusher, r, chi.URLParam(r, "id"), wake)
		return
	}
	stream := newTaskEventStream(s.Store, chi.URLParam(r, "id"), s.mcpReadRedactor)
	stream.annotate = s.annotateEventActorOwners
	stream.admit = s.requireOpenWorkspace
	for {
		if err := stream.poll(r.Context(), w); err != nil {
			if errors.Is(err, errTaskEventStreamRead) {
				_, _ = w.Write([]byte("event: error\ndata: {}\n\n"))
				flusher.Flush()
			}
			return
		}
		flusher.Flush()
		if _, ok := wake.wait(r.Context(), w, flusher); !ok {
			return
		}
	}
}

func (s *Server) listInterventions(w http.ResponseWriter, r *http.Request) {
	interventions, err := s.Store.ListInterventions(r.Context(), chi.URLParam(r, "id"))
	if err == nil {
		err = s.annotateInterventionActorOwners(r.Context(), interventions)
	}
	if err != nil {
		log.Printf("handle API request: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, interventions)
}

func (s *Server) getLatestSpec(w http.ResponseWriter, r *http.Request) {
	spec, ok, err := s.Store.GetLatestSpecVersion(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	if !ok {
		http.Error(w, "spec not found", http.StatusNotFound)
		return
	}
	// A plan without its child tasks would look like a plan that has none.
	task, err := s.Store.GetTask(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		writeTaskReadFailure(w, r, err)
		return
	}
	spec.MaterializedChildren = materializedChildrenForSpec(task.Children, spec.Version)
	writeJSON(w, http.StatusOK, spec)
}

func materializedChildrenForSpec(children []core.TaskRelation, version int) []core.TaskRelation {
	var result []core.TaskRelation
	for _, child := range children {
		if child.OriginSpecVersion == version {
			result = append(result, child)
		}
	}
	return result
}

type reviewItem struct {
	Task                      core.Task                             `json:"task"`
	Jobs                      []core.Job                            `json:"jobs"`
	Events                    []core.Event                          `json:"events"`
	Interventions             []core.Intervention                   `json:"interventions"`
	CheckoutCommand           string                                `json:"checkout_command,omitempty"`
	CheckoutAvailable         bool                                  `json:"checkout_available"`
	CheckoutGuidance          string                                `json:"checkout_guidance"`
	NeedsAttention            bool                                  `json:"needs_attention"`
	NextAction                *nextaction.Compact                   `json:"next_action,omitempty"`
	AtMergeGate               bool                                  `json:"at_merge_gate"`
	ForgeFailure              *store.ForgeFailure                   `json:"forge_failure,omitempty"`
	Spec                      *core.SpecVersion                     `json:"spec,omitempty"`
	WorkOrders                []workOrderActivityView               `json:"work_orders"`
	ReviewDiagnostics         []store.ReviewVerdictDiagnostic       `json:"review_diagnostics,omitempty"`
	ReviewRecovery            *store.ReviewRecoveryState            `json:"review_recovery,omitempty"`
	InterruptedReviewRecovery *store.InterruptedReviewRecoveryState `json:"interrupted_review_recovery,omitempty"`
	Stalled                   *store.StalledState                   `json:"stalled,omitempty"`
	MergeReadiness            *dispatch.MergeReadiness              `json:"merge_readiness,omitempty"`
	Attachments               []core.Artifact                       `json:"attachments"`
	VerificationEvidence      []core.Artifact                       `json:"verification_evidence"`
	// PlanActs is set on the task detail read only (component-plan-state
	// invariant 6).
	PlanActs *store.PlanActs `json:"plan_acts,omitempty"`
	// Risk is the task's risk tier and requirements; absent while the
	// task's frozen risk mode is off (req-risk-based-review REQ-11, AC-11.2).
	Risk *core.TaskRisk `json:"risk,omitempty"`
	// StaleContext and StaleContextAtClaim are set on the task detail read
	// only: each change of the task's stale context, or the difference its
	// first delivery claim saw.
	StaleContext        *core.StaleContext      `json:"stale_context,omitempty"`
	StaleContextAtClaim *core.StaleContextClaim `json:"stale_context_at_claim,omitempty"`
}

type activityItem struct {
	Task                      activityTask                          `json:"task"`
	LatestStage               core.Stage                            `json:"latest_stage,omitempty"`
	LastEventAt               time.Time                             `json:"last_event_at"`
	NeedsAttention            bool                                  `json:"needs_attention"`
	NextAction                *nextaction.Compact                   `json:"next_action,omitempty"`
	ForgeFailure              *store.ForgeFailure                   `json:"forge_failure,omitempty"`
	ReviewDiagnostics         []store.ReviewVerdictDiagnostic       `json:"review_diagnostics,omitempty"`
	ReviewRecovery            *store.ReviewRecoveryState            `json:"review_recovery,omitempty"`
	InterruptedReviewRecovery *store.InterruptedReviewRecoveryState `json:"interrupted_review_recovery,omitempty"`
	Stalled                   *store.StalledState                   `json:"stalled,omitempty"`
	StaleContext              *activityStale                        `json:"stale_context,omitempty"`
}

// activityStale is the bounded board form of a task's stale context: its
// revision, the policy, and how many saved versions changed. The task read
// carries each change.
type activityStale struct {
	Revision    string                  `json:"revision"`
	Policy      core.StaleContextPolicy `json:"policy"`
	ChangeCount int                     `json:"change_count"`
}

func activityStaleOf(stale core.StaleContext) *activityStale {
	return &activityStale{Revision: stale.Revision, Policy: stale.Policy, ChangeCount: len(stale.Changes)}
}

// activityTask is the bounded board/navigation projection. Task bodies,
// execution policy, forge state, and other detail-only fields stay on the
// per-task activity endpoint (component-http-api).
type activityTask struct {
	Supersedes      string              `json:"supersedes,omitempty"`
	SupersededBy    string              `json:"superseded_by,omitempty"`
	ID              string              `json:"id"`
	Title           string              `json:"title"`
	Repo            string              `json:"repo"`
	State           core.TaskState      `json:"state"`
	NextStage       core.Stage          `json:"next_stage,omitempty"`
	PlanState       core.PlanState      `json:"plan_state"` // component-plan-state invariant 1
	Assignee        *core.TaskAssignee  `json:"assignee,omitempty"`
	Crate           *core.TaskCrate     `json:"crate,omitempty"` // named where the row is written (component-crates)
	ReviewedHeadSHA string              `json:"reviewed_head_sha,omitempty"`
	Dependencies    []core.TaskRelation `json:"dependencies,omitempty"`
	BlockingTaskIDs []string            `json:"blocking_task_ids,omitempty"`
	Children        []core.TaskRelation `json:"children,omitempty"`
	Context         core.TaskContext    `json:"context,omitempty"`
	CreatedAt       time.Time           `json:"created_at"`
}

func summarizeActivityTask(task core.Task) activityTask {
	return activityTask{
		Supersedes: task.Supersedes, SupersededBy: task.SupersededBy,
		ID: task.ID, Title: task.Title, Repo: task.Repo, State: task.State,
		NextStage: task.NextStage, PlanState: task.PlanState, Assignee: task.Assignee, Crate: task.Crate,
		ReviewedHeadSHA: task.ReviewedHeadSHA, Dependencies: task.Dependencies,
		BlockingTaskIDs: task.BlockingTaskIDs, Children: task.Children,
		Context: task.Context, CreatedAt: task.CreatedAt,
	}
}

// The review inbox is the workspace's whole outstanding queue, so it reads the
// unfiltered workspace: an operator narrowing the board must not also narrow
// what is waiting on them.
func (s *Server) listReviews(w http.ResponseWriter, r *http.Request) {
	s.listActivityFiltered(w, r, store.TaskFilter{}, true)
}

// The board applies the shared Tasks/Board filter family through the same store
// predicate the Tasks list uses, so the two surfaces cannot narrow differently
// (AC-2.4).
func (s *Server) listActivity(w http.ResponseWriter, r *http.Request) {
	query, _, err := parseTaskOperationsQuery(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// Activity is the Board's recent projection, not the historical archive.
	// Keep the array response compatible while bounding every default read;
	// callers can walk older history through the additive page parameters.
	if query.Limit == 0 {
		query.Limit = 100
	}
	// Blueprint anchors are intent artifacts, not claimable work, so they
	// leave the Board for the Blueprints surface. The store drops them inside
	// the paged read, so X-Conveyor-Total, the limit, and the offset count
	// only the rows the Board shows (component-web-task-surfaces invariant 15;
	// req-operator-next-action AC-6.12). The member is part of the parsed
	// query the 304 tag binds, and the anchor rule reads only tasks rows,
	// which the validation read signs (invariants 17 and 18).
	query.ExcludeBlueprintAnchors = true
	s.listActivityPage(w, r, query)
}

// listCallerAttentionTasks is a bounded personal inbox. The subject comes
// only from the authenticated credential; there is deliberately no assignee
// parameter that could turn another member's attention into an existence
// oracle (DEC-19, req-260810-23b69f REQ-3). The route reads no filter, so it
// refuses every parameter but workspace_id and the page parameters instead of
// ignoring it (component-next-action invariant 24; DEC-105(2)).
func (s *Server) listCallerAttentionTasks(w http.ResponseWriter, r *http.Request) {
	values := r.URL.Query()
	for _, name := range slices.Sorted(maps.Keys(values)) {
		if name != "workspace_id" && name != "limit" && name != "offset" {
			http.Error(w, "attention takes its subject from the credential and accepts no filter: "+name, http.StatusBadRequest)
			return
		}
	}
	listed, ok := readListPage(w, r, defaultTaskListLimit)
	if !ok {
		return
	}
	credential, ok := store.CredentialFromContext(r.Context())
	if !ok || credential.OwnerUserID == "" {
		http.Error(w, "authenticated user is required", http.StatusUnauthorized)
		return
	}
	page, err := s.Store.ListCallerAttentionTaskPage(r.Context(), store.CallerAttentionQuery{
		UserID: credential.OwnerUserID, Limit: listed.Limit, Offset: listed.Offset,
	})
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	listed.writeHeaders(w, page.Total)
	s.writeActivityItems(w, r, page.Tasks, false, nil)
}

// readsUnscopedTasks reports the no-auth in-memory server that embedders use.
// It has no configured workspace, and its tasks can name none. The request
// still carries a stand-in workspace name, so the request alone cannot tell
// this server from one with workspaces.
func (s *Server) readsUnscopedTasks() bool {
	compatibilityStore, supportsUnscopedActivity := s.Store.(store.UnscopedActivityStore)
	return s.Workspace == "" && s.Workspaces == nil && supportsUnscopedActivity && compatibilityStore.SupportsUnscopedActivity()
}

// readTaskPage reads one page of the shared task filter. The no-auth
// in-memory server used by embedders predates explicit workspace resolution.
// Preserve that singleton compatibility path while production requests
// continue through the workspace-scoped store page.
func (s *Server) readTaskPage(ctx context.Context, query store.TaskOperationsQuery) (store.TaskPage, error) {
	if s.readsUnscopedTasks() {
		tasks, err := s.Store.ListTasksFiltered(ctx, query.TaskFilter)
		if err != nil {
			return store.TaskPage{}, err
		}
		total := len(tasks)
		start := min(query.Offset, total)
		end := min(start+query.Limit, total)
		return store.TaskPage{Tasks: tasks[start:end], Total: total}, nil
	}
	return s.Store.ListTaskPage(ctx, query)
}

// listActivityPage answers an unchanged Board page with 304 before it reads
// any marker, order, proposal, or next action (component-web-task-surfaces
// invariant 17). The validation read precedes the page read, so a published tag
// never certifies a page read from an earlier state.
func (s *Server) listActivityPage(w http.ResponseWriter, r *http.Request, query store.TaskOperationsQuery) {
	since, err := decodeActivityCursor(r.URL.Query().Get("since"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	now := activityClock().UTC().Truncate(time.Microsecond)
	opts, err := s.nextActionOptions(r)
	if err != nil {
		log.Printf("handle API request: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	opts.Now = now
	validation, err := s.Store.ReadActivityValidation(r.Context(), now)
	if err != nil {
		log.Printf("handle API request: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	conditional := &activityConditional{now: now, since: since, opts: opts, scope: activityValidatorScope(r.Context(), query, opts.Capabilities), validation: validation}
	tag, admitted := conditional.admits(r.Header.Get("If-None-Match"))
	page, err := s.readTaskPage(r.Context(), query)
	if err != nil {
		log.Printf("handle API request: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("X-Conveyor-Total", strconv.Itoa(page.Total))
	w.Header().Set("X-Conveyor-Limit", strconv.Itoa(query.Limit))
	w.Header().Set("X-Conveyor-Offset", strconv.Itoa(query.Offset))
	if admitted {
		w.Header().Set("X-Conveyor-Cursor", tag.cursor)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", tag.raw)
		w.Header().Set("Vary", "Accept-Encoding")
		w.WriteHeader(http.StatusNotModified)
		return
	}
	s.writeActivityItems(w, r, page.Tasks, false, conditional)
}

func (s *Server) listActivityFiltered(w http.ResponseWriter, r *http.Request, filter store.TaskFilter, reviewsOnly bool) {
	tasks, err := s.Store.ListTasksFiltered(r.Context(), filter)
	if err != nil {
		log.Printf("handle API request: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	s.writeActivityItems(w, r, tasks, reviewsOnly, nil)
}

// boardActivityRows projects tasks into activity rows from one marker and
// order read, in the given order. It returns the rows newer than since, every
// row, and the read's inputs. The rows carry crate IDs only, so a caller names
// the crates of the rows it writes.
func (s *Server) boardActivityRows(ctx context.Context, tasks []core.Task, reviewsOnly bool, since activityCursor, opts store.NextActionOptions) (items, fullItems []activityItem, inputs store.ActivityInputs, err error) {
	taskIDs := make([]string, 0, len(tasks))
	for _, task := range tasks {
		taskIDs = append(taskIDs, task.ID)
	}
	// One order selection feeds the markers and the next action
	// (component-web-task-surfaces invariant 19).
	inputs, err = s.Store.ReadActivityInputs(ctx, taskIDs, opts.Now)
	if err != nil {
		return nil, nil, store.ActivityInputs{}, err
	}
	markerByTask := make(map[string]store.ActivityMarker, len(inputs.Markers))
	for _, marker := range inputs.Markers {
		markerByTask[marker.TaskID] = marker
	}
	opts.MarkersLoaded, opts.Markers = true, inputs.Markers
	opts.OrdersLoaded, opts.Orders = true, inputs.Orders
	projected, err := store.ReadNextActions(ctx, s.Store, tasks, opts)
	if err != nil {
		return nil, nil, store.ActivityInputs{}, err
	}
	staleByTask, err := s.staleContextByTask(ctx, tasks)
	if err != nil {
		return nil, nil, store.ActivityInputs{}, err
	}
	items = make([]activityItem, 0, len(tasks))
	fullItems = make([]activityItem, 0, len(tasks))
	for _, task := range tasks {
		// Every row the store returned is projected: the Board and attention
		// reads exclude blueprint anchors inside their paged store reads, so a
		// page never holds fewer rows than its total accounts for. The review
		// inbox projection keeps anchors (component-web-task-surfaces).
		marker := markerByTask[task.ID]
		if core.TaskTerminal(task.State) {
			marker.Stalled = nil
		}
		if reviewsOnly && !reviewable(task.State) && marker.ForgeFailure == nil && marker.ReviewRecovery == nil && marker.InterruptedReviewRecovery == nil && marker.Stalled == nil && !marker.UserChangesRequested {
			continue
		}
		compact := nextaction.CompactFrom(projected[task.ID])
		item := activityItem{
			Task: summarizeActivityTask(task), LatestStage: marker.LatestStage, LastEventAt: marker.LastEventAt,
			NeedsAttention:            projected[task.ID].Actor == nextaction.ActorOperator,
			NextAction:                &compact,
			ForgeFailure:              marker.ForgeFailure,
			ReviewDiagnostics:         marker.ReviewDiagnostics,
			ReviewRecovery:            marker.ReviewRecovery,
			InterruptedReviewRecovery: marker.InterruptedReviewRecovery,
			Stalled:                   marker.Stalled,
		}
		if stale, ok := staleByTask[task.ID]; ok {
			item.StaleContext = activityStaleOf(stale)
		}
		fullItems = append(fullItems, item)
		if !since.delta || store.ActivityMarkerAfter(marker, since.frontier) {
			items = append(items, item)
		}
	}
	return items, fullItems, inputs, nil
}

// writeActivityItems projects the activity rows from one marker and order
// read. A Board read passes its conditional state, whose instant, cursor, and
// options it reuses; Reviews and Attention pass nil and keep the full-page
// ETag (component-web-task-surfaces invariant 17).
func (s *Server) writeActivityItems(w http.ResponseWriter, r *http.Request, tasks []core.Task, reviewsOnly bool, conditional *activityConditional) {
	var since activityCursor
	var opts store.NextActionOptions
	var err error
	if conditional != nil {
		since, opts = conditional.since, conditional.opts
	} else {
		if since, err = decodeActivityCursor(r.URL.Query().Get("since")); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if opts, err = s.nextActionOptions(r); err != nil {
			log.Printf("handle API request: %v", err)
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return
		}
	}
	items, fullItems, inputs, err := s.boardActivityRows(r.Context(), tasks, reviewsOnly, since, opts)
	if err != nil {
		log.Printf("handle API request: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	// The frontier is the page's maximum (at, id) tuple, so a later event with
	// a lower ID still enters the next delta (component-http-api;
	// component-persistence).
	// Each row carries its crate's current name. A rename appends a
	// workspace event, which the validation read counts, so a 304 never
	// keeps an old name (component-crates, Public surfaces).
	if err := s.nameTaskCrates(r.Context(), &items, &fullItems); err != nil {
		log.Printf("handle API request: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	cursor := encodeActivityCursor(store.ActivityFrontier(inputs.Markers))
	w.Header().Set("X-Conveyor-Cursor", cursor)
	if conditional == nil {
		writeConditionalJSON(w, r, items, fullItems)
		return
	}
	validUntil := conditional.validUntil(inputs.ValidUntil, fullItems)
	// A write that landed between the two validation reads may be half in
	// this body, so its tag must never admit a 304. No retry is attempted.
	after, err := s.Store.ReadActivityValidation(r.Context(), conditional.now)
	if err != nil {
		log.Printf("handle API request: %v", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	if after != conditional.validation {
		validUntil = conditional.now
	}
	writeJSONWithETag(w, r, items, conditional.etag(validUntil, cursor))
}

// activityConditional is one Board request's validator state: the captured
// instant, the decoded cursor and next-action options, the bound scope, and
// the validation read that precedes the page read.
type activityConditional struct {
	now        time.Time
	since      activityCursor
	opts       store.NextActionOptions
	scope      []byte
	validation store.ActivityValidation
	// covered is the digest of the encoded statement body a statement read
	// answers (statementConditional). It covers every input the body
	// reflects, including merge readiness and configuration. The Board
	// activity read leaves it nil, so its tags are unchanged.
	covered []byte
}

// activityTag is a parsed Board ETag: "a1.<valid_until micros>.<cursor>.<hex>".
type activityTag struct {
	raw        string
	validUntil time.Time
	cursor     string
	validator  string
}

const activityTagVersion = "a1"

// activityClock is the Board request clock. HTTP tests replace it to cross a
// minute boundary and deadlines inside one minute without sleeping.
var activityClock = time.Now

// activityValidatorScope binds a tag to its workspace, caller, capabilities,
// and parsed query, so a tag from another page, workspace, or capability set
// never admits a 304. The cursor is deliberately not bound: a full-page tag
// stays reusable with the returned cursor.
func activityValidatorScope(ctx context.Context, query store.TaskOperationsQuery, capabilities map[core.Capability]bool) []byte {
	workspaceID, _ := store.WorkspaceFromContext(ctx)
	credential, _ := store.CredentialFromContext(ctx)
	granted := make([]string, 0, len(nextActionCapabilities))
	for _, capability := range nextActionCapabilities {
		if capabilities[capability] {
			granted = append(granted, string(capability))
		}
	}
	scope, _ := json.Marshal(struct {
		Version      string                    `json:"version"`
		Workspace    string                    `json:"workspace"`
		User         string                    `json:"user"`
		Capabilities []string                  `json:"capabilities"`
		Query        store.TaskOperationsQuery `json:"query"`
	}{"activity-v1", workspaceID, credential.OwnerUserID, granted, query})
	return scope
}

// validator hashes the scope, the validation read, the request's UTC minute,
// the tag's valid_until, and the response cursor.
func (c *activityConditional) validator(validUntil time.Time, cursor string) string {
	hash := sha256.New()
	field := func(value []byte) {
		hash.Write(strconv.AppendInt(nil, int64(len(value)), 10))
		hash.Write([]byte{':'})
		hash.Write(value)
	}
	number := func(value int64) { field(strconv.AppendInt(nil, value, 10)) }
	field(c.scope)
	number(c.validation.EventCount)
	number(c.validation.EventMaxID)
	field(c.validation.Signature[:])
	number(c.validation.PassedDeadlines)
	number(c.now.Truncate(time.Minute).Unix())
	number(validUntil.UnixMicro())
	field([]byte(cursor))
	if c.covered != nil {
		field(c.covered)
	}
	return fmt.Sprintf("%x", hash.Sum(nil))
}

func (c *activityConditional) etag(validUntil time.Time, cursor string) string {
	return `"` + activityTagVersion + "." + strconv.FormatInt(validUntil.UnixMicro(), 10) + "." + cursor + "." + c.validator(validUntil, cursor) + `"`
}

// admits reports whether If-None-Match carries this request's Board tag: the
// form parses, the request instant is before its valid_until, the request
// cursor is compatible with the tag, and the validator recomputed from the
// current state matches.
func (c *activityConditional) admits(header string) (activityTag, bool) {
	inner, ok := strings.CutPrefix(header, `"`)
	if !ok {
		return activityTag{}, false
	}
	if inner, ok = strings.CutSuffix(inner, `"`); !ok {
		return activityTag{}, false
	}
	fields := strings.Split(inner, ".")
	if len(fields) != 4 || fields[0] != activityTagVersion {
		return activityTag{}, false
	}
	micros, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || micros <= 0 {
		return activityTag{}, false
	}
	tag := activityTag{raw: header, validUntil: time.UnixMicro(micros).UTC(), cursor: fields[2], validator: fields[3]}
	if !c.cursorCompatible(tag.cursor) || !c.now.Before(tag.validUntil) || c.validator(tag.validUntil, tag.cursor) != tag.validator {
		return activityTag{}, false
	}
	return tag, true
}

// cursorCompatible reports whether the request's decoded cursor asks for a
// body the tag certifies while the state is unchanged: a full read (an empty
// since, a zero v2 frontier, or a legacy v1 cursor), or a delta from exactly
// the frontier the tag's response returned. Any other valid frontier, older,
// newer, or in the future, takes the ordinary 200 path
// (component-web-task-surfaces invariant 17).
func (c *activityConditional) cursorCompatible(tagCursor string) bool {
	return !c.since.delta || encodeActivityCursor(c.since.frontier) == tagCursor
}

// validUntil is the earliest of the next UTC minute boundary, the review
// lease horizon, and every item's compact deadline after the instant, which
// covers a merge-conflict retry time that changes a retrying summary.
func (c *activityConditional) validUntil(reviewLease time.Time, items []activityItem) time.Time {
	until := c.now.Truncate(time.Minute).Add(time.Minute)
	if reviewLease.After(c.now) && reviewLease.Before(until) {
		until = reviewLease
	}
	for _, item := range items {
		if item.NextAction == nil || item.NextAction.Deadline == nil {
			continue
		}
		if deadline := *item.NextAction.Deadline; deadline.After(c.now) && deadline.Before(until) {
			until = deadline
		}
	}
	return until
}

// activityCursor is a decoded `since` value. A zero value, an empty cursor, a
// zero frontier, or a legacy v1 numeric cursor all read the full page; only a
// v2 cursor with a nonzero frontier selects a delta.
type activityCursor struct {
	delta    bool
	frontier store.TaskEventPosition
}

// encodeActivityCursor writes the v2 cursor: UTC Unix microseconds and the
// decimal event ID of the frontier tuple. The zero frontier encodes as 0:0.
func encodeActivityCursor(frontier store.TaskEventPosition) string {
	var micros int64
	if !frontier.At.IsZero() {
		micros = frontier.At.UTC().UnixMicro()
	}
	return base64.RawURLEncoding.EncodeToString([]byte("v2:" + strconv.FormatInt(micros, 10) + ":" + strconv.FormatInt(frontier.ID, 10)))
}

// decodeActivityCursor accepts v2 and the legacy v1 numeric cursor. A v1
// cursor cannot locate a time, so it reads the full page once and the response
// carries a v2 cursor. Malformed input, a negative time or ID, and an unknown
// version are refused.
func decodeActivityCursor(value string) (activityCursor, error) {
	if value == "" {
		return activityCursor{}, nil
	}
	invalid := fmt.Errorf("invalid activity cursor")
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return activityCursor{}, invalid
	}
	text := string(raw)
	switch {
	case strings.HasPrefix(text, "v1:"):
		id, err := strconv.ParseInt(strings.TrimPrefix(text, "v1:"), 10, 64)
		if err != nil || id < 0 {
			return activityCursor{}, invalid
		}
		return activityCursor{}, nil
	case strings.HasPrefix(text, "v2:"):
		fields := strings.Split(strings.TrimPrefix(text, "v2:"), ":")
		if len(fields) != 2 {
			return activityCursor{}, invalid
		}
		micros, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil || micros < 0 {
			return activityCursor{}, invalid
		}
		id, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || id < 0 {
			return activityCursor{}, invalid
		}
		if micros == 0 && id == 0 {
			return activityCursor{}, nil
		}
		frontier := store.TaskEventPosition{ID: id}
		if micros > 0 {
			frontier.At = time.UnixMicro(micros).UTC()
		}
		return activityCursor{delta: true, frontier: frontier}, nil
	default:
		return activityCursor{}, invalid
	}
}

func writeConditionalJSON(w http.ResponseWriter, r *http.Request, v, etagValue any) {
	etagBody, err := json.Marshal(etagValue)
	if err != nil {
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	sum := sha256.Sum256(etagBody)
	etag := fmt.Sprintf("\"%x\"", sum)
	if r.Header.Get("If-None-Match") == etag {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", etag)
		w.Header().Set("Vary", "Accept-Encoding")
		w.WriteHeader(http.StatusNotModified)
		return
	}
	writeJSONWithETag(w, r, v, etag)
}

// writeJSONWithETag writes v with a precomputed strong ETag and negotiates
// gzip. It never answers 304: the Board's conditional admission is its only
// 304, so a refused tag always receives the body (component-web-task-surfaces
// invariant 17).
func writeJSONWithETag(w http.ResponseWriter, r *http.Request, v any, etag string) {
	body, err := json.Marshal(v)
	if err != nil {
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}
	body = append(body, '\n')
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("ETag", etag)
	w.Header().Set("Vary", "Accept-Encoding")
	if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(http.StatusOK)
		zw := gzip.NewWriter(w)
		_, _ = io.Copy(zw, bytes.NewReader(body))
		_ = zw.Close()
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// Plan status is the four durable outcomes AC-1.4 names. Each is read off the
// persisted plan version and the audited task-state command that parked or
// resumed it; none is inferred when that authority is absent.
const (
	taskPlanNone        = "none"
	taskPlanPendingGate = "pending_gate"
	taskPlanApproved    = "approved"
	taskPlanRedirected  = "redirected"
)

// taskPlanStatus renders a task's execution-plan state for the Tasks view. A
// task with no plan version carries state "none" and no version, so absence is
// represented rather than filled in (AC-1.4).
type taskPlanStatus struct {
	State   string `json:"state"`
	Version int    `json:"version,omitempty"`
	// Legacy marks an unapproved pre-Phase-8.3 spec version captured by
	// migration 075, so the row reads as the historical record it is
	// by construction.
	Legacy bool `json:"legacy,omitempty"`
}

// taskChildRollup summarizes a task's materialized children. It exists only
// when children exist, so a childless task renders as having none rather than
// as a rollup of zeroes (AC-1.2).
type taskChildRollup struct {
	Total  int `json:"total"`
	Merged int `json:"merged"`
	Closed int `json:"closed"`
	Open   int `json:"open"`
}

// taskOperationsItem is the list-first Tasks view's row (component-http-api).
// Every field projects durable task, relationship, context, or plan authority;
// the view stores nothing and re-derives nothing of its own. No priority or
// declared-phase field appears here; assignee is durable task authority.
type taskOperationsItem struct {
	Task        core.Task  `json:"task"`
	LatestStage core.Stage `json:"latest_stage,omitempty"`
	LastEventAt time.Time  `json:"last_event_at"`
	// Stalled says why a row cannot move on its own, so staleness is legible
	// from the task-level surface. The authority is the same derived stalled
	// state the board and task detail read (component-http-api); only the
	// fields a list row states travel with it.
	Stalled              *taskStalledSummary `json:"stalled,omitempty"`
	NeedsAttention       bool                `json:"needs_attention"`
	NextAction           *nextaction.Compact `json:"next_action,omitempty"`
	UnsatisfiableTaskIDs []string            `json:"unsatisfiable_task_ids,omitempty"`
	ChildRollup          *taskChildRollup    `json:"child_rollup,omitempty"`
	Plan                 taskPlanStatus      `json:"plan"`
}

// taskStalledSummary is the list-scoped view of store.StalledState. The detail
// endpoints carry the whole state because they render the work order; a list
// row renders a sentence, and store.StalledState embeds a core.WorkOrder whose
// governance snapshot carries entire System Design documents — content that has
// no business repeating once per row of a whole-workspace list.
type taskStalledSummary struct {
	Needed      bool   `json:"needed"`
	Reason      string `json:"reason"`
	LastFailure string `json:"last_failure,omitempty"`
}

func taskStalledSummaryFor(stalled *store.StalledState) *taskStalledSummary {
	if stalled == nil {
		return nil
	}
	return &taskStalledSummary{Needed: stalled.Needed, Reason: stalled.Reason, LastFailure: stalled.LastFailure}
}

// listTaskOperations serves the list-first Tasks view (component-http-api).
// Dependencies, blocking edges, and children come from a bounded store page;
// attached context and plan status fold only the event kinds and latest plan
// records the projection batches for those returned tasks. The historical
// blueprint read path is not a scale precedent for this daily surface. Only
// the shared filter family, limit, and offset are read, so any other query
// parameter, including the retired group selector, is ignored. A request
// without limit reads the default page (DEC-105(4)).
func (s *Server) listTaskOperations(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	query, _, err := parseTaskOperationsQuery(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if query.Limit == 0 {
		query.Limit = defaultTaskListLimit
	}
	page, err := s.Store.ListTaskOperations(ctx, query)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	listPage{Limit: query.Limit, Offset: query.Offset, Paged: true}.writeHeaders(w, page.Total)
	taskIDs := make([]string, 0, len(page.Tasks))
	for _, task := range page.Tasks {
		taskIDs = append(taskIDs, task.ID)
	}
	opts, err := s.nextActionOptions(r)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	inputs, err := s.Store.ReadActivityInputs(ctx, taskIDs, opts.Now)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	markerByTask := make(map[string]store.ActivityMarker, len(inputs.Markers))
	for _, marker := range inputs.Markers {
		markerByTask[marker.TaskID] = marker
	}
	opts.MarkersLoaded, opts.Markers = true, inputs.Markers
	opts.OrdersLoaded, opts.Orders = true, inputs.Orders
	projected, err := store.ReadNextActions(ctx, s.Store, page.Tasks, opts)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	// (component-task-lifecycle); the view reads it, and reads the unsatisfiable edges the
	// task record itself does not carry.
	blockers, err := s.Store.ListDependencyBlockers(ctx, taskIDs)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	items, err := s.taskOperationsItems(ctx, page.Tasks, page.Events, page.Plans, markerByTask, projected, blockers)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	s.writeRedactedTaskJSON(w, r, http.StatusOK, items)
}

// taskOperationsItems assembles task-operations rows. A row carries no pull
// request; the bounded detail's summaries.pull_request and the inbox item
// state it (component-http-api, Activity and attention reads).
func (s *Server) taskOperationsItems(ctx context.Context, tasks []core.Task, events map[string][]core.Event, plans map[string]core.SpecVersion, markerByTask map[string]store.ActivityMarker, projected map[string]nextaction.NextAction, blockers map[string]store.DependencyBlockers) ([]taskOperationsItem, error) {
	// Attached documents repeat across rows; memoizing only the document reads
	// keeps the authoritative fold in store.TaskContextFromEvents.
	documents := &taskContextDocumentCache{Store: s.Store, requirements: map[string]core.Requirement{}, designs: map[string]core.SystemDesign{}}
	items := make([]taskOperationsItem, 0, len(tasks))
	for _, task := range tasks {
		taskEvents := events[task.ID]
		var err error
		task.Context, err = store.TaskContextFromEvents(ctx, documents, taskEvents)
		if err != nil {
			return nil, err
		}
		latest, hasPlan := plans[task.ID]
		marker := markerByTask[task.ID]
		if core.TaskTerminal(task.State) {
			marker.Stalled = nil
		}
		compact := nextaction.CompactFrom(projected[task.ID])
		items = append(items, taskOperationsItem{
			Task:                 task,
			LatestStage:          marker.LatestStage,
			LastEventAt:          marker.LastEventAt,
			Stalled:              taskStalledSummaryFor(marker.Stalled),
			NeedsAttention:       projected[task.ID].Actor == nextaction.ActorOperator,
			NextAction:           &compact,
			UnsatisfiableTaskIDs: blockers[task.ID].UnsatisfiableTaskIDs,
			ChildRollup:          taskChildRollupFor(task.Children),
			Plan:                 taskPlanStatusFor(task, latest, hasPlan, taskEvents),
		})
	}
	return items, nil
}

// parseTaskFilter reads the one filter family the Tasks list and the Board both
// send (AC-2.4). Both routes parse it here, so a parameter cannot mean one
// thing on one surface and another on the other. Unparseable input is rejected
// rather than dropped: a silently ignored filter reads as a workspace that
// contains the wrong rows.
func parseTaskFilter(values url.Values) (store.TaskFilter, error) {
	// Every list member repeats its parameter — `state=a&state=b` — which keeps
	// a single-valued caller byte-compatible with the historical form.
	repositories := parseTaskFilterList(values["repository"])
	if len(repositories) == 0 {
		repositories = parseTaskFilterList(values["repo"])
	}
	filter := store.TaskFilter{
		Repositories:         repositories,
		Assignee:             strings.TrimSpace(values.Get("assignee")),
		Query:                strings.TrimSpace(values.Get("q")),
		ServesRequirementIDs: parseTaskFilterList(values["serves_requirement"]),
		GoverningDesignIDs:   parseTaskFilterList(values["governing_design"]),
		// crate selects one crate's members by exact ID (component-crates,
		// Public surfaces).
		Crate: strings.TrimSpace(values.Get("crate")),
	}
	// stale selects open tasks whose saved document or decision versions
	// changed before any delivery claim.
	stale, staleErr := parseStaleFilter(values.Get("stale"))
	if staleErr != nil {
		return filter, staleErr
	}
	filter.Stale = stale
	for _, state := range parseTaskFilterList(values["state"]) {
		candidate := core.TaskState(state)
		valid := false
		for _, known := range core.TaskStates() {
			valid = valid || candidate == known
		}
		if !valid {
			return filter, fmt.Errorf("invalid task state %q", state)
		}
		filter.States = append(filter.States, candidate)
	}
	// plan_state repeats like state and takes the four plan states; any
	// other value answers 400 (component-http-api invariant 20; DEC-125(5)).
	for _, state := range parseTaskFilterList(values["plan_state"]) {
		candidate := core.PlanState(state)
		if !candidate.Valid() {
			return filter, fmt.Errorf("invalid plan_state %q", state)
		}
		filter.PlanStates = append(filter.PlanStates, candidate)
	}
	// Updated bounds select on last activity — the row's "Updated" instant —
	// and Created bounds on the persisted creation instant (AC-2.4). They are
	// separate predicates: neither is an alias for the other, each is validated
	// on its own, and a task must satisfy both when both are sent.
	var err error
	if filter.UpdatedFrom, err = parseTaskFilterInstant("updated_from", values.Get("updated_from")); err != nil {
		return filter, err
	}
	if filter.UpdatedTo, err = parseTaskFilterInstant("updated_to", values.Get("updated_to")); err != nil {
		return filter, err
	}
	if filter.CreatedFrom, err = parseTaskFilterInstant("created_from", values.Get("created_from")); err != nil {
		return filter, err
	}
	if filter.CreatedTo, err = parseTaskFilterInstant("created_to", values.Get("created_to")); err != nil {
		return filter, err
	}
	// no_crate is true or false; missing or empty leaves the filter off.
	// A repeated parameter or any other value is 400, as the feedback-report
	// no_crate parse (req-crates AC-9.1; component-crates invariant 42).
	if list, present := values["no_crate"]; present {
		switch {
		case len(list) != 1:
			return filter, fmt.Errorf("no_crate must be supplied once")
		case list[0] == "", list[0] == "false":
		case list[0] == "true":
			filter.NoCrate = true
		default:
			return filter, fmt.Errorf("no_crate must be true or false")
		}
	}
	return filter, filter.Validate()
}

// parseTaskFilterList trims a repeated parameter's values and drops the empty
// ones, so `state=` narrows nothing rather than matching nothing.
func parseTaskFilterList(raw []string) []string {
	var out []string
	for _, value := range raw {
		if value = strings.TrimSpace(value); value != "" {
			out = append(out, value)
		}
	}
	return out
}

// parseTaskFilterInstant takes an absolute RFC 3339 instant. The bound is
// resolved in the browser, where the operator's own day boundaries live, so the
// server never has to guess a timezone for "the last month".
func parseTaskFilterInstant(name, raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil
	}
	value, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("%s must be an RFC 3339 instant: %w", name, err)
	}
	return value, nil
}

func parseTaskOperationsQuery(r *http.Request) (store.TaskOperationsQuery, bool, error) {
	values := r.URL.Query()
	filter, err := parseTaskFilter(values)
	if err != nil {
		return store.TaskOperationsQuery{}, false, err
	}
	query := store.TaskOperationsQuery{TaskFilter: filter}
	page, err := parseListPage(values, 0)
	if err != nil {
		return query, false, err
	}
	query.Limit, query.Offset = page.Limit, page.Offset
	// No route reads plan text: a page states each latest plan's metadata
	// only, and a plan_text parameter is ignored like any other unknown one.
	return query, page.Paged, nil
}

// taskContextDocumentCache memoizes the requirement and design reads that
// resolve attached-context titles and versions across one list pass. Only
// those two lookups are cached: every other call reaches the real store, so
// the fold itself stays store.TaskContextFromEvents.
type taskContextDocumentCache struct {
	store.Store
	requirements map[string]core.Requirement
	designs      map[string]core.SystemDesign
}

func (c *taskContextDocumentCache) GetRequirement(ctx context.Context, id string) (core.Requirement, error) {
	if cached, ok := c.requirements[id]; ok {
		return cached, nil
	}
	document, err := c.Store.GetRequirement(ctx, id)
	if err != nil {
		return document, err
	}
	c.requirements[id] = document
	return document, nil
}

func (c *taskContextDocumentCache) GetSystemDesign(ctx context.Context, id string) (core.SystemDesign, error) {
	if cached, ok := c.designs[id]; ok {
		return cached, nil
	}
	document, err := c.Store.GetSystemDesign(ctx, id)
	if err != nil {
		return document, err
	}
	c.designs[id] = document
	return document, nil
}

func taskChildRollupFor(children []core.TaskRelation) *taskChildRollup {
	if len(children) == 0 {
		return nil
	}
	rollup := taskChildRollup{Total: len(children)}
	for _, child := range children {
		switch child.State {
		case core.TaskMerged:
			rollup.Merged++
		case core.TaskClosed:
			rollup.Closed++
		default:
			rollup.Open++
		}
	}
	return &rollup
}

// taskPlanStatusFor derives plan status from durable authority alone. Approval
// only ever lands on the newest version, so an unapproved latest version is
// still inside the gate loop; the audited task.state_changed command then
// separates a plan waiting at its gate from one the operator redirected, the
// same recognition the dispatcher's own spec-gate check performs
// (component-http-api).
func taskPlanStatusFor(task core.Task, latest core.SpecVersion, hasPlan bool, events []core.Event) taskPlanStatus {
	if !hasPlan {
		return taskPlanStatus{State: taskPlanNone}
	}
	status := taskPlanStatus{State: taskPlanApproved, Version: latest.Version, Legacy: latest.LegacyGate}
	if latest.Approved {
		return status
	}
	status.State = taskPlanPendingGate
	if task.State == core.TaskAwaiting && task.GateKind == core.GateKindPlanApproval {
		return status
	}
	// Away from the plan approval gate, an unapproved latest version waits
	// for approval only while the plan state is awaiting_approval. A version
	// an operator moved off the gate, or past triage with a state-only
	// change, does not read as pending at a later gate (component-plan-state
	// invariants 4, 5, and 7).
	if task.PlanState != "" && task.PlanState != core.PlanAwaitingApproval {
		status.State = taskPlanRedirected
		return status
	}
	if task.State == core.TaskAwaiting && task.GateKind != "" {
		return status
	}
	// A plan version is created at its gate, so pending is the state it
	// entered; a later redirect, or an operator's plan.reroute off the gate
	// (component-plan-state invariant 4), is the audited command that moves
	// it without approving it.
	status.State = taskPlanPendingGate
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind != "task.state_changed" {
			continue
		}
		var transition struct {
			Command core.TaskCommand `json:"command"`
		}
		if json.Unmarshal(events[i].Payload, &transition) != nil {
			continue
		}
		switch transition.Command {
		case core.TaskGateSpec:
			return status
		case core.TaskInterventionRedirect, core.TaskPlanReroute:
			status.State = taskPlanRedirected
			return status
		}
	}
	return status
}

func (s *Server) getTaskActivity(w http.ResponseWriter, r *http.Request) {
	// view=bounded is the dashboard's detail read; without view the complete
	// representation is unchanged for every existing caller (task
	// 261015-3721c6; component-http-api "Bounded detail view").
	bounded := false
	if values, present := r.URL.Query()["view"]; present {
		if len(values) != 1 || values[0] != "bounded" {
			http.Error(w, "view must be bounded or omitted", http.StatusBadRequest)
			return
		}
		bounded = true
	}
	id := chi.URLParam(r, "id")
	// The task, its events, and its orders are read once per request and
	// every fold takes these copies (component-http-api, Request-scoped
	// detail reads).
	readStart := s.mergeReadiness.now()
	task, err := s.Store.GetTask(r.Context(), id)
	if err != nil {
		writeTaskReadFailure(w, r, err)
		return
	}
	var mergeReadiness *dispatch.MergeReadiness
	// Readiness resolves before any other read, so every later read observes
	// whatever the hook wrote. A merge_approval gate carries the
	// side-effect-free peek, which offers the one-act merge only at MERGEABLE
	// (DEC-64(3); DEC-61).
	approved := task.State == core.TaskApproved
	gateMerge := task.State == core.TaskAwaiting && task.GateKind == core.GateKindMergeApproval
	if (approved || gateMerge) && s.OnMergeReadiness != nil {
		readiness, fresh, readinessErr := s.mergeReadiness.readObserved(r.Context(), task, s.OnMergeReadiness, readStart)
		switch {
		case readinessErr != nil && approved:
			// The merge action must never render without a successful
			// readiness read (component-http-api).
			if !dispatch.MergeRouteRefusal(readinessErr) {
				writeStoreFailure(w, r, readinessErr)
				return
			}
			http.Error(w, fmt.Sprintf("resolve merge readiness: %v", readinessErr), http.StatusServiceUnavailable)
			return
		case readinessErr != nil:
			// A failed gate peek omits merge_readiness; the projection then
			// offers no merge choice (component-http-api).
			log.Printf("httpapi: task detail merge readiness: request_id=%q task=%s error=%q", loggedRequestID(r), id, redactedErrorLogText(readinessErr))
		default:
			mergeReadiness = &readiness
			// A hook call that finished after the task read may have written
			// task state (component-submission-merge), so read it once more.
			if fresh {
				if refreshed, refreshErr := s.Store.GetTask(r.Context(), id); refreshErr == nil {
					task = refreshed
				}
			}
		}
	}
	jobs, err := s.Store.ListJobs(r.Context(), id)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	events, err := s.Store.ListEvents(r.Context(), id)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	// Recorded events can hold a secret, and the labels and summaries below cut
	// their text. A cut can split a secret so that the redactor misses it, so
	// every value this read shows comes from a redacted copy. State rules keep
	// the recorded events.
	redactor, err := s.requestRedactor(r.Context())
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	r = r.WithContext(withRequestRedactor(r.Context(), redactor))
	shownEvents, err := redactEventsForRead(events, redactor)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	contextRequirements, contextDesigns := store.ActiveTaskContextReferences(events)
	contextProposals, err := s.Store.ListTaskContextProposals(r.Context(), id, core.TaskContextProposalProposed)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	interventions, err := s.Store.ListInterventions(r.Context(), id)
	if err == nil {
		err = s.annotateInterventionActorOwners(r.Context(), interventions)
	}
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	interventions = redactInterventionsForRead(interventions, redactor)
	spec, hasSpec, err := s.Store.GetLatestSpecVersion(r.Context(), id)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	var specPointer *core.SpecVersion
	if hasSpec {
		spec.MaterializedChildren = materializedChildrenForSpec(task.Children, spec.Version)
		specPointer = &spec
	}
	// Both views strip the served-requirement and governance snapshots and
	// mark an order that held one audit_available, so the detail reads the
	// orders without either body and, in one more set read, only which pins
	// each order holds (component-web-task-surfaces invariant 22;
	// component-work-orders invariant 23).
	scoped := store.WithWorkspace(r.Context(), task.Workspace)
	workOrders, err := s.Store.ListTaskWorkOrders(scoped, id)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	auditPins, err := s.Store.ListTaskWorkOrderAuditPins(scoped, id)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	if workOrders == nil {
		workOrders = []core.WorkOrder{}
	}
	projectionOrders := nextActionOrders(workOrders)
	pendingPlanRevision := false
	if task.State == core.TaskAwaiting {
		_, pending, planErr := store.PlanRevisionGateState(task, events)
		if errors.Is(planErr, store.ErrPlanRevisionGateUnreadable) {
			pending, planErr = true, nil
		}
		if planErr != nil {
			writeStoreFailure(w, r, planErr)
			return
		}
		pendingPlanRevision = pending
	}
	for index := range workOrders {
		store.ApplyRecoveryRefusal(&workOrders[index], task, workOrders, pendingPlanRevision)
		if workOrders[index].Stage != core.StageImplement {
			continue
		}
		workOrders[index].BlockingTaskIDs = append([]string(nil), task.BlockingTaskIDs...)
		for _, dependency := range task.Dependencies {
			if dependency.State != core.TaskMerged && core.TaskTerminal(dependency.State) {
				workOrders[index].UnsatisfiableTaskIDs = append(workOrders[index].UnsatisfiableTaskIDs, dependency.ID)
			}
		}
		if len(workOrders[index].BlockingTaskIDs) > 0 {
			workOrders[index].Claimable = false
		}
	}
	// The response orders carry the task's assignee and the caller's view of
	// the assignment rule, as GET /v1/work-orders serves them. The task
	// order read does not hydrate the assignee on every backend, so it comes
	// from the task read. The next-action inputs were copied above and keep
	// the stored orders (req-task-lifecycle-and-queue AC-2.6;
	// component-work-orders invariant 10).
	for index := range workOrders {
		workOrders[index].Assignee = task.Assignee.Clone()
	}
	workOrders = projectAssigneeClaimability(r.Context(), workOrders)
	decorateWorkOrderAgentActivity(workOrders, shownEvents)
	checkoutCommand, checkoutAvailable, checkoutGuidance := checkoutStateFromHistory(id, events)
	// One metadata read serves both the task context and the checkpoint
	// citations, keyed by tier so a shared ID keeps both rows.
	metadata := store.NewDocumentMetadataSet()
	if documentIDs := taskDetailDocumentIDs(contextRequirements, contextDesigns, workOrders); len(documentIDs) > 0 {
		if metadata, err = s.Store.ListDocumentMetadata(r.Context(), documentIDs); err != nil {
			writeStoreFailure(w, r, err)
			return
		}
	}
	task.Context = taskDetailContext(contextRequirements, contextDesigns, metadata)
	task.Context.Proposals = contextProposals
	// Attachments are the operator-supplied task_context artifacts uploaded at
	// intake; the task detail view previews them below the execution plan.
	// Conveyor-generated audit transcripts are deliberately excluded — they are
	// evidence, not attachments. One task-node read serves both lists.
	artifacts, err := s.Store.ListArtifactsForLineage(r.Context(), []core.LineageNode{{Type: core.LineageTask, ID: id}})
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	attachments, verificationEvidence := taskDetailArtifacts(id, artifacts)
	stalled := store.StalledTask(workOrders)
	if core.TaskTerminal(task.State) {
		stalled = nil
	}
	// A checkpoint card lists only the pending requirement and System Design
	// revisions of the documents its citations name, so the read selects
	// those documents alone and reads nothing when no order cites one.
	var proposals []core.PendingProposal
	if documentIDs := checkpointCitedDocumentIDs(workOrders); len(documentIDs) > 0 {
		if proposals, err = s.Store.ListPendingProposalsForDocuments(r.Context(), documentIDs); err != nil {
			writeStoreFailure(w, r, err)
			return
		}
	}
	// The checkpoint cards and the next action share one read of the cited
	// decisions, so both state the same replacements and proposals (DEC-199).
	decisions, err := s.citedDecisions(r.Context(), workOrders)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	workOrderViews, err := checkpointViewsFromMetadata(workOrders, proposals, metadata, decisions)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	for index := range workOrderViews {
		workOrderViews[index].auditAvailable = auditPins[workOrderViews[index].ID].Any()
	}
	opts, err := s.detailNextActionOptions(r.Context())
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	opts.CitedDecisionsLoaded, opts.CitedDecisions = true, decisions
	action, err := store.ReadNextActionForTask(r.Context(), s.Store, task, projectionOrders, opts)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	compact := nextaction.CompactFrom(action)
	risk, err := s.taskRisk(r.Context(), task)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	stale, staleAtClaim, err := s.taskStaleContext(r.Context(), task.ID)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	item := reviewItem{
		StaleContext: stale, StaleContextAtClaim: staleAtClaim,
		Task: task, Jobs: jobs, Events: shownEvents, Interventions: interventions,
		CheckoutCommand: checkoutCommand, CheckoutAvailable: checkoutAvailable, CheckoutGuidance: checkoutGuidance,
		NeedsAttention:            action.Actor == nextaction.ActorOperator,
		NextAction:                &compact,
		AtMergeGate:               store.AtMergeGate(task, events),
		ForgeFailure:              store.LatestForgeFailure(shownEvents),
		Spec:                      specPointer,
		WorkOrders:                workOrderViews,
		ReviewDiagnostics:         store.ReviewVerdictDiagnostics(workOrders, events, time.Now().UTC()),
		ReviewRecovery:            store.ReviewRecoveryNeeded(workOrders, events),
		InterruptedReviewRecovery: store.InterruptedReviewRecoveryNeeded(task, store.CurrentReviewOrders(workOrders, events), events),
		Stalled:                   stalled,
		MergeReadiness:            mergeReadiness,
		Attachments:               attachments,
		VerificationEvidence:      verificationEvidence,
		// The plan acts come from the task and orders this read already
		// holds, with the predicates the two acts apply
		// (component-plan-state invariant 6; DEC-61).
		PlanActs: planActsPointer(store.PlanActsForStale(task, workOrders, stale != nil)),
		Risk:     risk,
	}
	if !bounded {
		if err := s.annotateEventActorOwners(r.Context(), item.Events); err != nil {
			writeStoreFailure(w, r, err)
			return
		}
		s.writeRedactedTaskJSON(w, r, http.StatusOK, taskDetailProjection{item})
		return
	}
	// Every derivation above ran on the complete ledger; the bounded view
	// changes only how events are presented and adds the summaries.
	pageEvents, eventPage, err := s.boundedTaskEventSection(r, task, events, shownEvents)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	summaries := deriveTaskDetailSummaries(shownEvents, jobs, workOrders)
	// A closing report's text passes the report route's renderer, so both
	// reads serve the same redacted, cut text (component-web-task-surfaces
	// invariant 74).
	if err := s.renderProgressReportClosings(r.Context(), summaries.ProgressReports); err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	// Plan cycles fold the complete ledger and the interventions this read
	// already holds, with no store call of their own
	// (component-web-task-surfaces invariants 26 and 67).
	summaries.PlanCycles = derivePlanCycles(shownEvents, interventions)
	if err := s.enrichReviewSeatSummaries(r.Context(), task, workOrders, events, &summaries); err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	if err := s.annotateSummaryActorOwners(r.Context(), &summaries); err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	item.Events = nil
	w.Header().Set("X-Conveyor-Detail-View", "bounded")
	s.writeRedactedTaskJSON(w, r, http.StatusOK, boundedTaskDetailProjection{reviewItem: item, events: pageEvents, eventPage: eventPage, summaries: summaries})
}

func decorateWorkOrderAgentActivity(orders []core.WorkOrder, events []core.Event) {
	byJob := make(map[string][]int, len(orders))
	for i := range orders {
		byJob[orders[i].JobID] = append(byJob[orders[i].JobID], i)
	}
	for _, event := range events {
		label := agentActivityLabel(event)
		if label == "" {
			continue
		}
		for _, index := range byJob[event.JobID] {
			if orders[index].LastAgentActivityAt.After(event.At) {
				continue
			}
			orders[index].LastAgentActivityAt = event.At
			orders[index].LastAgentActivityLabel = label
		}
	}
}

func agentActivityLabel(event core.Event) string {
	var payload map[string]any
	_ = json.Unmarshal(event.Payload, &payload)
	switch event.Kind {
	case "work_order.claimed":
		return "Work order claimed"
	case "work_order.lease_renewed":
		return "Claim lease renewed"
	case "work_order.attempt_checkpointed":
		return "Attempt worktree checkpointed"
	case "work_order.progress_reported":
		message, _ := payload["message"].(string)
		message = strings.TrimSpace(message)
		if len(message) > 120 {
			limit := 120
			for limit > 0 && !utf8.RuneStart(message[limit]) {
				limit--
			}
			message = message[:limit] + "…"
		}
		if message != "" {
			return "Progress: " + message
		}
		return "Progress reported"
	case "work_order.usage_reported":
		if payload["rate_limit"] != nil {
			return "Usage and rate-limit telemetry reported"
		}
		return "Usage telemetry reported"
	case "transcript.self_reported":
		return "Transcript uploaded"
	case "pull_request.opened":
		return "Implementation submitted for review"
	case "review.completed", "review.accepted":
		return "Review verdict submitted"
	default:
		return ""
	}
}

// taskAttachments lists the operator-supplied attachments linked to a task,
// each with a download URL the dashboard can preview. Only task_context
// artifacts are surfaced; generated audit transcripts stay out of the view.
func (s *Server) checkoutState(taskID string) (string, bool, string) {
	command, available, guidance := checkoutStateFromHistory(taskID, nil)
	return command, available, guidance
}

func checkoutStateFromHistory(taskID string, _ []core.Event) (string, bool, string) {
	// An explicit run enters the governed work-order lifecycle and resolves its
	// own dedicated checkout when implementation begins (component-http-api).
	return "conveyor run " + taskID, true, "Runs the task through its governed work-order lifecycle."
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

type requestRedactorKey struct{}

// withRequestRedactor carries the redactor of one request, so each step of a
// read that renders stored text uses the same one.
func withRequestRedactor(ctx context.Context, redactor *redact.Redactor) context.Context {
	return context.WithValue(ctx, requestRedactorKey{}, redactor)
}

// requestRedactor returns the redactor the request already built, or builds it.
func (s *Server) requestRedactor(ctx context.Context) (*redact.Redactor, error) {
	if redactor, ok := ctx.Value(requestRedactorKey{}).(*redact.Redactor); ok {
		return redactor, nil
	}
	return s.mcpReadRedactor(ctx)
}

// redactEventsForRead returns copies of a task's events with their secrets
// removed, for the steps of the task page that cut text. The recorded events
// stay as they are. Context observations keep their payload here: they can
// hold most of a task's event bytes, no step cuts their text, and the writer
// redacts the whole answer.
func redactEventsForRead(events []core.Event, redactor *redact.Redactor) ([]core.Event, error) {
	shown := make([]core.Event, len(events))
	for i, event := range events {
		if strings.HasPrefix(event.Kind, "context.") && strings.HasSuffix(event.Kind, "_observed") {
			shown[i] = event
			continue
		}
		clean, err := redactEventForRead(event, redactor)
		if err != nil {
			return nil, fmt.Errorf("event %d: %w", event.ID, err)
		}
		shown[i] = clean
	}
	return shown, nil
}

// redactInterventionsForRead returns redacted copies of interventions. An
// intervention joins its event by these fields, so both sides must read the
// same after redaction.
func redactInterventionsForRead(interventions []core.Intervention, redactor *redact.Redactor) []core.Intervention {
	shown := slices.Clone(interventions)
	for i := range shown {
		shown[i].ActorID, _ = redactor.Redact(shown[i].ActorID)
		shown[i].ReasonCode, _ = redactor.Redact(shown[i].ReasonCode)
		shown[i].Comment, _ = redactor.Redact(shown[i].Comment)
	}
	return shown
}

// redactedJSON encodes v with its secrets removed. A value with nothing to
// remove keeps its exact encoding.
func redactedJSON(v any, redactor *redact.Redactor) (json.RawMessage, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	clean, stats, err := redactor.RedactJSON(data)
	if err != nil {
		return nil, fmt.Errorf("redact response: %w", err)
	}
	if stats.Total() == 0 {
		return data, nil
	}
	return clean, nil
}

// writeRedactedTaskJSON writes a value that holds a stored task. A task keeps
// its description as its author sent it, so the answer hides secrets here and
// the stored row does not change. A stage's delivery does not use this writer.
func (s *Server) writeRedactedTaskJSON(w http.ResponseWriter, r *http.Request, code int, v any) {
	redactor, err := s.requestRedactor(r.Context())
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	target := reflect.New(reflect.TypeOf(v))
	target.Elem().Set(reflect.ValueOf(v))
	if err := s.nameTaskCrates(r.Context(), target.Interface()); err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	rendered, err := redactedJSON(target.Interface(), redactor)
	if err != nil {
		writeStoreFailure(w, r, err)
		return
	}
	writeJSON(w, code, rendered)
}

// writeJSON writes v as the JSON answer. Under the /v1 response adapter the
// body is gzip-compressed when the request negotiates gzip and the route and
// value are eligible (compressAPIJSON); every other writer encodes identity.
func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	body, finish := io.Writer(w), func() {}
	if adapter, ok := w.(apiJSONEncoder); ok {
		body, finish = adapter.beginJSON(code, v)
	}
	w.WriteHeader(code)
	_ = json.NewEncoder(body).Encode(v)
	finish()
}

// Response compression for /v1 JSON answers. The adapter is mounted on the
// /v1 mounts only and is not router-wide middleware (component-http-api
// v93, "Extending this component"). Only writeJSON opts its outbound writer
// in, so streams, downloads, direct encoders, and memo recorders keep their
// bytes. The conditional JSON families keep their own validators and their
// legacy gzip (writeJSONWithETag) unchanged.

// apiJSONEncoder is the opt-in writeJSON uses. beginJSON decides the coding
// of one JSON answer before its header commits and returns the body writer
// and the call that ends it.
type apiJSONEncoder interface {
	beginJSON(code int, v any) (io.Writer, func())
}

// apiCodingRule names a route whose writeJSON answers keep a fixed identity
// coding. unchanged keeps every answer of the route as on main, refusals
// included, with no added variation header. freshSecret, when set, reports
// whether one answer carries a fresh secret; such an answer stays identity
// and every other answer follows the ordinary rule.
type apiCodingRule struct {
	unchanged   bool
	freshSecret func(code int, header http.Header, v any) bool
}

// apiCodingRules is keyed by method and matched route pattern.
var apiCodingRules = map[string]apiCodingRule{
	// Conditional JSON families keep their tags, cursors, 304 admission, and
	// legacy gzip exactly as on main.
	"GET /v1/board":                  {unchanged: true},
	"GET /v1/tasks":                  {unchanged: true},
	"GET /v1/next-actions":           {unchanged: true},
	"GET /v1/tasks/{id}/events":      {unchanged: true},
	"GET /v1/tasks/{id}/next-action": {unchanged: true},
	"GET /v1/tasks/{id}/observation": {unchanged: true},
	"GET /v1/tasks/{id}/history":     {unchanged: true},
	"GET /v1/activity":               {unchanged: true},
	"GET /v1/reviews":                {unchanged: true},
	"GET /v1/attention/tasks":        {unchanged: true},
	// Answers that carry a fresh secret stay identity, so a secret never
	// shares a compression context with reflected request data.
	"POST /v1/tokens":                 {freshSecret: successAnswer},
	"POST /v1/environments/{id}/keys": {freshSecret: successAnswer},
	"POST /v1/workspaces/{workspace_id}/github-app/webhook-secret":       {freshSecret: successAnswer},
	"POST /v1/workspaces/{workspace_id}/github-app/manifest":             {freshSecret: successAnswer},
	"POST /v1/crates/{id}/reply-link":                                    {freshSecret: successAnswer},
	"POST /v1/workspaces/{workspace_id}/members":                         {freshSecret: carriesSignInURL},
	"POST /v1/workspaces/{workspace_id}/invitations/{email}/resend":      {freshSecret: carriesSignInURL},
	"POST /v1/workspaces/{workspace_id}/members/{user_id}/recovery-link": {freshSecret: carriesSignInURL},
	"POST /v1/sign-in/redeem":                                            {freshSecret: setsSessionCookie},
	"POST /v1/sign-in/password":                                          {freshSecret: setsSessionCookie},
	"GET /v1/workspaces/{workspace_id}/github-app":                       {freshSecret: carriesInstallationURL},
	"POST /v1/oauth/authorize":                                           {freshSecret: carriesAuthorizationCode},
	// Companion answers that issue a bearer token or a signing secret
	// (component-companions invariant 4).
	"POST /v1/workspaces/{workspace_id}/companions":                                     {freshSecret: successAnswer},
	"POST /v1/workspaces/{workspace_id}/companions/{companionID}/rotate-token":          {freshSecret: successAnswer},
	"POST /v1/workspaces/{workspace_id}/companions/{companionID}/rotate-webhook-secret": {freshSecret: successAnswer},
	"PATCH /v1/workspaces/{workspace_id}/companions/{companionID}":                      {freshSecret: carriesCompanionSecret},
}

func successAnswer(code int, _ http.Header, _ any) bool {
	return code >= 200 && code < 300
}

func carriesSignInURL(_ int, _ http.Header, v any) bool {
	switch grant := v.(type) {
	case core.MembershipGrant:
		return grant.SignInURL != ""
	case *core.MembershipGrant:
		return grant != nil && grant.SignInURL != ""
	}
	return false
}

func setsSessionCookie(code int, header http.Header, _ any) bool {
	if !successAnswer(code, header, nil) {
		return false
	}
	for _, line := range header.Values("Set-Cookie") {
		if strings.HasPrefix(line, dashboardSessionCookie+"=") {
			return true
		}
	}
	return false
}

func carriesInstallationURL(_ int, _ http.Header, v any) bool {
	result, ok := v.(map[string]any)
	if !ok {
		return false
	}
	_, present := result["installation_url"]
	return present
}

func carriesAuthorizationCode(_ int, _ http.Header, v any) bool {
	result, ok := v.(map[string]string)
	if !ok {
		return false
	}
	target, err := url.Parse(result["redirect_to"])
	if err != nil {
		// An unreadable target is treated as carrying a code.
		return result["redirect_to"] != ""
	}
	return target.Query().Has("code")
}

// compressAPIJSON mounts the /v1 response adapter.
func compressAPIJSON(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		adapter := &apiResponseWriter{base: w, request: r}
		next.ServeHTTP(adapter.wrapped(), r)
	})
}

// apiResponseWriter passes every write through unchanged. Only beginJSON
// can place a gzip writer in front of the base writer, and only for the one
// JSON body writeJSON then encodes and ends.
type apiResponseWriter struct {
	base        http.ResponseWriter
	request     *http.Request
	wroteHeader bool
}

// wrapped exposes Flusher and Hijacker only when the base writer does, so a
// handler's type assertion sees the capabilities it saw before.
func (w *apiResponseWriter) wrapped() http.ResponseWriter {
	_, flusher := w.base.(http.Flusher)
	_, hijacker := w.base.(http.Hijacker)
	switch {
	case flusher && hijacker:
		return apiFlushHijacker{w}
	case flusher:
		return apiFlusher{w}
	case hijacker:
		return apiHijacker{w}
	default:
		return w
	}
}

func (w *apiResponseWriter) Header() http.Header { return w.base.Header() }

func (w *apiResponseWriter) WriteHeader(code int) {
	if code >= 200 || code == http.StatusSwitchingProtocols {
		w.wroteHeader = true
	}
	w.base.WriteHeader(code)
}

func (w *apiResponseWriter) Write(body []byte) (int, error) {
	w.wroteHeader = true
	return w.base.Write(body)
}

func (w *apiResponseWriter) ReadFrom(source io.Reader) (int64, error) {
	w.wroteHeader = true
	if readerFrom, ok := w.base.(io.ReaderFrom); ok {
		return readerFrom.ReadFrom(source)
	}
	return io.Copy(writerOnly{w.base}, source)
}

// Unwrap lets http.NewResponseController reach the base writer.
func (w *apiResponseWriter) Unwrap() http.ResponseWriter { return w.base }

func (w *apiResponseWriter) beginJSON(code int, v any) (io.Writer, func()) {
	identity := func() (io.Writer, func()) { return w, func() {} }
	if w.wroteHeader || w.request.Method == http.MethodHead || !statusCarriesBody(code) || code == http.StatusPartialContent {
		return identity()
	}
	header := w.base.Header()
	if header.Get("Content-Encoding") != "" {
		return identity()
	}
	rule := apiCodingRules[w.request.Method+" "+routePattern(w.request)]
	if rule.unchanged || (rule.freshSecret != nil && rule.freshSecret(code, header, v)) {
		return identity()
	}
	addVary(header, "Accept-Encoding")
	if !acceptsGzip(w.request.Header.Values("Accept-Encoding")) {
		return identity()
	}
	header.Set("Content-Encoding", "gzip")
	header.Del("Content-Length")
	zw := gzipWriters.Get().(*gzip.Writer)
	zw.Reset(w)
	return zw, func() {
		_ = zw.Close()
		zw.Reset(io.Discard)
		gzipWriters.Put(zw)
	}
}

type apiFlusher struct{ *apiResponseWriter }

func (w apiFlusher) Flush() { w.base.(http.Flusher).Flush() }

type apiHijacker struct{ *apiResponseWriter }

func (w apiHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.base.(http.Hijacker).Hijack()
}

type apiFlushHijacker struct{ *apiResponseWriter }

func (w apiFlushHijacker) Flush() { w.base.(http.Flusher).Flush() }

func (w apiFlushHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.base.(http.Hijacker).Hijack()
}

var gzipWriters = sync.Pool{New: func() any { return gzip.NewWriter(io.Discard) }}

func routePattern(r *http.Request) string {
	if routeContext := chi.RouteContext(r.Context()); routeContext != nil {
		return routeContext.RoutePattern()
	}
	return ""
}

// statusCarriesBody reports whether a status can carry a body: 1xx, 204,
// 205, and 304 cannot.
func statusCarriesBody(code int) bool {
	return code >= 200 && code != http.StatusNoContent && code != http.StatusResetContent && code != http.StatusNotModified
}

// addVary merges token into the Vary header without erasing other tokens.
func addVary(header http.Header, token string) {
	for _, line := range header.Values("Vary") {
		for _, existing := range strings.Split(line, ",") {
			existing = strings.TrimSpace(existing)
			if existing == "*" || strings.EqualFold(existing, token) {
				return
			}
		}
	}
	header.Add("Vary", token)
}

// acceptsGzip negotiates gzip from every Accept-Encoding field (RFC 9110,
// section 12.5.3). Codings match case-insensitively and whole, so x-gzip is
// not gzip. An explicit gzip with weight zero or an invalid weight refuses
// gzip even when a duplicate or the wildcard offers it. A positive wildcard
// offers gzip only when no gzip token is present. An explicit identity
// weight above gzip's keeps identity, and a tie prefers gzip. Identity stays
// the fallback when nothing is acceptable; no 406 is added.
func acceptsGzip(fields []string) bool {
	var gzipWeight, wildcardWeight, identityWeight float64
	var gzipListed, gzipRefused, wildcardListed, identityListed bool
	for _, field := range fields {
		for _, member := range strings.Split(field, ",") {
			member = strings.TrimSpace(member)
			if member == "" {
				continue
			}
			coding, parameters, _ := strings.Cut(member, ";")
			coding = strings.ToLower(strings.TrimSpace(coding))
			weight, valid := 1.0, true
			if parameters != "" || strings.Contains(member, ";") {
				weight, valid = parseCodingWeight(parameters)
			}
			switch coding {
			case "gzip":
				if !valid || weight == 0 {
					gzipRefused = true
					continue
				}
				gzipListed = true
				gzipWeight = max(gzipWeight, weight)
			case "*":
				if valid && weight > 0 {
					wildcardListed = true
					wildcardWeight = max(wildcardWeight, weight)
				}
			case "identity":
				if valid {
					identityListed = true
					identityWeight = max(identityWeight, weight)
				}
			}
		}
	}
	if gzipRefused {
		return false
	}
	weight := gzipWeight
	if !gzipListed {
		if !wildcardListed {
			return false
		}
		weight = wildcardWeight
	}
	return !identityListed || identityWeight <= weight
}

// parseCodingWeight reads the single "q=" parameter of a coding. Any other
// parameter, a second parameter, or a qvalue outside RFC 9110's grammar is
// invalid.
func parseCodingWeight(parameters string) (float64, bool) {
	name, value, found := strings.Cut(strings.TrimSpace(parameters), "=")
	if !found || strings.Contains(value, ";") || !strings.EqualFold(strings.TrimSpace(name), "q") {
		return 0, false
	}
	value = strings.TrimSpace(value)
	if len(value) == 0 || len(value) > 5 || (value[0] != '0' && value[0] != '1') {
		return 0, false
	}
	if len(value) > 1 {
		if value[1] != '.' {
			return 0, false
		}
		for _, digit := range value[2:] {
			if digit < '0' || digit > '9' || (value[0] == '1' && digit != '0') {
				return 0, false
			}
		}
	}
	weight, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return 0, false
	}
	return weight, true
}

// notifyProposal routes the proposals event of a write that already
// returned success. build receives the request's workspace and the person
// who made the change, and reports false when the stored result is not a
// new pending proposal. A nil or disabled notifier reads nothing, and no
// failure reaches the response (component-operator-notifications
// invariants 11, 13, and 14).
func (s *Server) notifyProposal(ctx context.Context, build func(workspace, actorUserID string) (notifications.Event, bool)) {
	if !s.Notifier.Enabled() {
		return
	}
	workspace, ok := store.WorkspaceFromContext(ctx)
	if !ok {
		return
	}
	if event, ok := build(workspace, notifications.ActorUserID(ctx)); ok {
		s.Notifier.Notify(context.WithoutCancel(ctx), event)
	}
}
