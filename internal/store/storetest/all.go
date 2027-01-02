package storetest

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"net/http"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
)

// Capabilities describe behavior, not merely satisfaction of Go interfaces.
// A production backend must exercise every capability (DEC-38).
type Capabilities struct {
	Identity, Membership, Tokens bool
}

type ArtifactListStatementContract uint8

const (
	ArtifactListStatementsUnspecified ArtifactListStatementContract = iota
	ArtifactListStatementsExactlyTwo
)

type Fixture struct {
	ReopenVerification func(*testing.T) store.Backend
	Backend            store.Backend
	Context            context.Context
	Workspace          string
	Config             *config.Config
	SeedLegacy         func(*testing.T, string) (int, func(*testing.T))

	RestoreSupersededDeliveries func(*testing.T, context.Context, string)
	// RestoreHistoricalDelivery sets one superseded delivery generation of a
	// task back to state, error class and retry time, as releases before the
	// supersede rule left older generations; no command writes such a row.
	RestoreHistoricalDelivery func(t *testing.T, ctx context.Context, taskID string, generation int, state, errorClass string, nextAttemptAt *time.Time)
	// DeliveryPassSkipsHeldKeys is set by a backend whose delivery commands
	// hold per-pull-request locks a reconcile pass can skip.
	DeliveryPassSkipsHeldKeys bool
	// HoldDeliveryKey takes one pull request's delivery lock in a transaction
	// of its own and returns once it holds the lock; release ends that
	// transaction. A backend that sets DeliveryPassSkipsHeldKeys provides it.
	HoldDeliveryKey func(t *testing.T, ctx context.Context, key string) (release func())
	// HoldTaskRow locks one task's row the same way, as an evidence write does
	// before it asks for the pull request's delivery lock.
	HoldTaskRow func(t *testing.T, ctx context.Context, taskID string) (release func())
	// SummaryWorker returns the daemon's registration of the verification
	// summary job over st, with GitHub and its App replaced by forge. storetest
	// cannot import dispatch, because dispatch tests import storetest. The
	// verification summary cases require it and never skip.
	SummaryWorker func(st store.Store, cfg *config.Config, forge SummaryForge) queue.Registration
	// SeedForeignVerificationOperation stores one more operation row for a
	// task whose payload does not decode, so a read that decoded another
	// task's operations fails.
	SeedForeignVerificationOperation func(t *testing.T, ctx context.Context, taskID string)
	DrainReadQueries                 func() map[string]uint64
	ArtifactListStatements           ArtifactListStatementContract

	// SeedHistoricalLink inserts one retained, non-projector-owned link row
	// exactly as historical migrations left it, such as migration 046's
	// historical_feature_assignment with legacy feature.migrated provenance.
	// No public writer accepts a link (component-lineage), so each backend
	// seeds it directly in its test binary.
	SeedHistoricalLink   func(*testing.T, context.Context, core.LineageLink)
	SeedArtifact         func(*testing.T, context.Context, core.Artifact, []byte)
	ArtifactRepairEvents func(context.Context) ([]core.Event, error)
	// ArtifactRowCounts counts the stored files and the stored links of one
	// file ID in one workspace, each with its own read, so a link without its
	// file still counts. The ArtifactPermissions cases require it and never
	// skip.
	ArtifactRowCounts func(t *testing.T, ctx context.Context, workspace, id string) (artifacts, links int)
	// ArtifactOwnerReason is the text the backend gives for a file whose owner
	// of kind, named id, is not in workspace. The stores word it differently.
	ArtifactOwnerReason func(kind ArtifactOwnerKind, workspace, id string) string
	// WorkspaceEvents returns the bound workspace's events without a task
	// whose kind starts with kindPrefix, ascending by (at, id). Shared cases
	// use it where no public read exposes a workspace event kind, such as
	// decision supersession sweep transitions.
	WorkspaceEvents func(ctx context.Context, kindPrefix string) ([]core.Event, error)
	// SeedEvents inserts test-only task events with controlled immutable IDs
	// and recorded times, modelling SingleStore's per-aggregator
	// AUTO_INCREMENT ranges. Each event's ID is a positive relative rank added
	// to base; a zero base selects a fresh one far above every existing event
	// ID. An empty TaskID seeds a workspace-level event such as a proposal.
	// The stored events are returned. Committed rows are never rewritten.
	SeedEvents func(t *testing.T, ctx context.Context, base int64, events []core.Event) []core.Event
	// DeactivateUser marks one account inactive by a direct write, for a
	// backend without a DeactivateIdentityUser method, such as SingleStore.
	// The cases need it to turn off the instance administrator, which
	// DeactivateAccount refuses, and to leave no event.
	DeactivateUser func(t *testing.T, ctx context.Context, userID string)
	// ReactivateUser marks one deactivated account active again by a direct
	// write that leaves no event, and fails unless exactly one deactivated
	// account changed. The InvitationSessions and AccountDeactivation cases
	// require it and never skip.
	ReactivateUser func(t *testing.T, ctx context.Context, userID string)
	// SeedTaskIntakeKey writes key as one task's intake key directly, without
	// the command's uniqueness check, as a SingleStore row an older writer
	// could leave. It reports whether the backend stored the key: a backend
	// whose schema refuses a duplicate key, as PostgreSQL's unique index
	// does, proves the refusal and reports false.
	SeedTaskIntakeKey func(t *testing.T, ctx context.Context, taskID, key string) bool
	// SeedStoredTaskHold sets one task's stored historical hold column to
	// true, modelling a row written before the hold retirement (DEC-125(3)).
	// No public writer can; each backend seeds it directly in its test
	// binary. The hold-retirement cases require it and never skip.
	SeedStoredTaskHold func(t *testing.T, ctx context.Context, taskID string)
	// SeedLegacySpecGate marks one stored plan version as a legacy
	// materializing version, as the migration that captured the versions then
	// at the gate did. No public writer can; each backend seeds it directly in
	// its test binary. The legacy crate approval cases require it.
	SeedLegacySpecGate func(t *testing.T, ctx context.Context, taskID string, version int)
	// SeedStoredStaleWorkOrder sets one stored order to the retired stale
	// value, as a row the retired queue clock left would read. With exhausted
	// it also stores the automatic-recovery exhaustion that clock could leave
	// (retry_suppressed with reason automatic recovery exhausted, a count of
	// two, a window started an hour ago, and no next automatic recovery
	// time), and a non-zero scheduledAt stores that next automatic recovery
	// time. No command writes stale any more (component-work-orders
	// invariant 5).
	SeedStoredStaleWorkOrder func(t *testing.T, ctx context.Context, orderID string, exhausted bool, scheduledAt time.Time)
	// SeedStoredArchive marks one live document of the bound workspace archived
	// with no archive effects, as an earlier release left it: its open flags and
	// open drift stay open. tier is a decision sweep tier. The write fails
	// unless exactly one live document changed. Every public archive applies the
	// effects now, so each test binary seeds the row directly. The archive
	// repair and repeat cases require it and never skip.
	SeedStoredArchive func(t *testing.T, ctx context.Context, tier, documentID string)
	// SeedLifecycleCorrectionEdge appends one task or work-order event whose
	// edge no lifecycle command would record, and returns it as stored. Every
	// public writer checks its edge, so each test binary seeds it directly. The
	// LifecycleCorrections cases require it and never skip.
	SeedLifecycleCorrectionEdge func(t *testing.T, ctx context.Context, event core.Event) core.Event
	// ClaimIdentities returns every row that the claim-identity ledger holds
	// for one task of the bound workspace, in no stated order. No public read
	// exposes the ledger, because it holds client-token hashes, so each test
	// binary supplies it. The WorkOrderClaimRules cases require it and never
	// skip (component-work-orders).
	ClaimIdentities func(ctx context.Context, taskID string) ([]store.ClaimIdentity, error)
	// SeedClaimRulePins writes the four stored execution pins of one order
	// and nothing else, and StoredClaimRulePins returns them as stored. A
	// public read derives the effort pin from the harness configuration, so
	// only a read of the stored values shows a pin that a requeue left. The
	// WorkOrderClaimRules cases require both and never skip
	// (component-work-orders).
	SeedClaimRulePins   func(t *testing.T, ctx context.Context, orderID string, pins ClaimRulePins)
	StoredClaimRulePins func(t *testing.T, ctx context.Context, orderID string) ClaimRulePins
	// SeedRiskRating inserts one numbered risk rating row and its risk.rated
	// event, modelling a rating with source reviewer that a review verdict
	// recorded before verdicts stopped stating a tier. No public writer
	// accepts that source (component-review invariant 13), so each test
	// binary seeds it directly. The recorded reviewer rating case requires it
	// and never skips (req-risk-based-review AC-5.6).
	SeedRiskRating func(t *testing.T, ctx context.Context, rating core.RiskRating)
	// SeedVerificationAttemptAuthorization sets one stored attempt's
	// ReplayAuthorizationID, modelling a row that an ungated start wrote
	// before ungated starts stopped recording the caller's ID. No public
	// writer can, so each test binary seeds it directly. The retry gate's
	// legacy-row case requires it and never skips
	// (component-verification-service invariant 19).
	SeedVerificationAttemptAuthorization func(t *testing.T, ctx context.Context, attemptID, authorizationID string)
	// SeedHistoricalVerification replaces the stored JSON body of one existing
	// verification attempt or context row and, when the seed names an order,
	// that work order's stored checkpoint. It models records an earlier
	// release wrote while server grants existed: an attempt's GrantID and
	// GrantSnapshot and a sealed missing_grant ground. No public writer writes
	// either any more, so each test binary seeds them directly. The historical
	// grant cases require it and never skip (DEC-175(4)).
	SeedHistoricalVerification    func(t *testing.T, ctx context.Context, seed HistoricalVerificationSeed)
	ReadVerificationOperationBody func(t *testing.T, ctx context.Context, id string) json.RawMessage
	// SeedWorkspaceConfigYAML replaces the bound workspace's stored
	// configuration document with raw YAML without changing its version,
	// modelling a row an earlier release wrote, and WorkspaceConfigYAML
	// returns the stored document's bytes. No public writer or read exposes
	// either, so each test binary supplies both. The WorkspaceControl
	// legacy-row case requires them and never skips (component-persistence).
	SeedWorkspaceConfigYAML func(t *testing.T, ctx context.Context, raw string)
	WorkspaceConfigYAML     func(t *testing.T, ctx context.Context) string
	// LineageHTTP returns the real httpapi handler over Backend, bound to
	// Workspace and accepting LineageHTTPToken as its operator bearer, so the
	// Lineage suite reads GET /v1/lineage/{type}/{id}. storetest cannot
	// import internal/httpapi, because httpapi tests import storetest, so
	// each conformance entry point constructs it
	// (component-verification-strategy; component-lineage). The
	// dependency-removal case requires it and never skips. The TaskMap suite
	// reads GET /v1/task-map through the same handler and requires it too.
	LineageHTTP func(t *testing.T) http.Handler
	// VerificationClaimReads observes the tasks whose verification rows
	// ReconcileVerificationClaims reads in Workspace and returns a reader of
	// the task IDs seen so far, in read order. The durable backends read
	// through internal SQL, so each test binary installs its backend's read
	// observer; durable backends must provide it. The volatile backend reads
	// in-process and leaves it nil (component-persistence).
	VerificationClaimReads func(t *testing.T) func() []string
	// SeedDashboardSessionTimes sets one dashboard session's stored last use
	// and expiry relative to the backend's own clock, and
	// DashboardSessionTimes returns that stored pair. No public writer or
	// read exposes either, so each test binary supplies both. The
	// InvitationSessions/SessionRefresh cases require them and never skip
	// (component-identity-membership).
	SeedDashboardSessionTimes func(t *testing.T, ctx context.Context, sessionID string, lastUsedAgo, expiresIn time.Duration)
	DashboardSessionTimes     func(t *testing.T, ctx context.Context, sessionID string) (lastUsedAt, expiresAt time.Time)
	// SeedCredentialLastUsed sets one bearer credential's stored last use
	// relative to the backend's own clock, and CredentialLastUsed returns
	// it, zero when unset. No public writer sets it and no public read
	// exposes a stored agent row's, so each test binary supplies both. The
	// Tokens/CredentialUseStamp cases require them and never skip
	// (component-identity-membership).
	SeedCredentialLastUsed func(t *testing.T, ctx context.Context, credentialID string, lastUsedAgo time.Duration)
	CredentialLastUsed     func(t *testing.T, ctx context.Context, credentialID string) time.Time
	// SeedStoredAgentCredential writes one user_tokens row of kind agent, as
	// the retired class stored it, and returns its ID and presented value. No
	// public writer can, so each test binary supplies it by raw SQL or its own
	// state. revoked sets revoked_at. The Tokens/RetiredAgentCredential cases
	// require it and never skip (DEC-116(3); component-identity-membership
	// invariant 35).
	SeedStoredAgentCredential func(t *testing.T, ctx context.Context, userID, label string, revoked bool) (id, value string)
	// DrainReadBytes drains the backend's read ledger and returns the bytes
	// received per read label. Production-capable backends must provide it;
	// the volatile backend transfers no bytes and leaves it nil
	// (component-persistence, Metrics and database read accounting).
	DrainReadBytes func() map[string]uint64
	// DrainReadRows drains the same read ledger and returns the rows received
	// per read label, so a suite can bound the rows one read transfers. A
	// backend that transfers no rows leaves it nil.
	DrainReadRows func() map[string]uint64
	// OAuthDeploymentEvents returns the deployment audit events whose kind
	// starts with identity.oauth_, ascending by (at, id). AgeOAuthRecord moves
	// every stored time of one OAuth row back by the given duration.
	// OAuthStoredRows returns every row of the four OAuth tables. No public
	// read exposes the deployment ledger, a stored digest, or a stored time,
	// so each test binary supplies all three. The OAuth cases require them
	// and never skip (req-mcp-oauth; component-identity-membership
	// invariants 36 and 51 to 54).
	OAuthDeploymentEvents func(t *testing.T, ctx context.Context) []core.Event
	AgeOAuthRecord        func(t *testing.T, ctx context.Context, table OAuthTable, id string, by time.Duration)
	OAuthStoredRows       func(t *testing.T, ctx context.Context) []OAuthStoredRow
	// DeploymentEvents returns the deployment audit events whose kind starts
	// with kindPrefix, ascending by time and then ID. The prefix is literal
	// text, and an empty prefix selects every deployment event. No public read
	// exposes the deployment ledger, so each test binary supplies the reader.
	// The InvitationSessions cases require it and never skip.
	DeploymentEvents func(t *testing.T, ctx context.Context, kindPrefix string) []core.Event
	// RevocationSnapshot returns every stored identity row that belongs to
	// email: its accounts, their sessions and role bindings, and the email's
	// invitations and sign-in links, ordered by table and key. No public read
	// exposes link or session rows, so each test binary supplies it. The
	// InvitationSessions cases require it and never skip.
	RevocationSnapshot func(t *testing.T, ctx context.Context, email string) []RevocationRow
	// AccountTokenRows returns every stored access token of one account as text
	// that holds each stored column, digests included, ordered by ID. No public
	// read exposes a digest, so each test binary supplies it. A failure message
	// never prints a row. The AccountDeactivation cases require it.
	AccountTokenRows func(t *testing.T, ctx context.Context, userID string) []string
	// AwaitIdentityWait returns once the database reports that an identity
	// write waits, in the statement that wait names, for a transaction that an
	// account status act holds open. It fails when done closes first. The
	// in-memory backend reports the wait through its own test hook and leaves
	// it nil.
	AwaitIdentityWait func(t *testing.T, ctx context.Context, wait IdentityWait, done <-chan struct{})
	// AgeEnvironmentKey moves one environment key's stored last use back by
	// the given duration, and StoredEnvironmentKey returns the key's stored
	// row. No public writer or read exposes either, so each test binary
	// supplies both. The Environments cases require them and never skip
	// (component-environments invariants 11 and 14).
	AgeEnvironmentKey    func(t *testing.T, ctx context.Context, keyID string, by time.Duration)
	StoredEnvironmentKey func(t *testing.T, ctx context.Context, keyID string) EnvironmentStoredKey
	// CloseFeedbackReport writes one stored report as closed at the given
	// time, by the given user, with a reason. Closing is an act of a sibling
	// task that no backend offers yet, so each test binary supplies it. The
	// FeedbackReports cases require it and never skip
	// (component-feedback-reports invariant 7).
	CloseFeedbackReport func(t *testing.T, ctx context.Context, reportID string, at time.Time)
	// SeedFeedbackReportLink writes one stored link of a report as given,
	// such as a link a user confirmed or removed. Confirming and removing are
	// acts of a sibling task that no backend offers yet, so each test binary
	// supplies it. The FeedbackReportLinking cases require it and never skip
	// (component-feedback-reports invariants 11 and 17).
	SeedFeedbackReportLink func(t *testing.T, ctx context.Context, link store.FeedbackReportLink)
	// DrainFeedbackReportReadCopies answers what the backend's report reads
	// kept since the previous drain: the references a list kept for its
	// page, and the report records, links, and notes copied out.
	// The volatile backend, which keeps no read ledger, supplies it, so the
	// ReadWorkBoundedByThePage case counts its work too.
	DrainFeedbackReportReadCopies func() uint64
	// ImplementerEvidenceRows returns every staging row, stored file, and link
	// of the bound workspace, however it was written. No public read exposes
	// staging, so each test binary supplies it. The ImplementerEvidence cases
	// require it and never skip (component-artifacts).
	ImplementerEvidenceRows func(t *testing.T, ctx context.Context) ImplementerEvidenceRows
	// AwaitImplementerEvidenceWait returns once the database reports that an
	// upload waits for the task-operation lock of taskID, and fails when done
	// closes first. The in-memory backend reports the wait through its own
	// step and leaves it nil.
	AwaitImplementerEvidenceWait func(t *testing.T, ctx context.Context, taskID string, done <-chan struct{})
	// SetMapFinishedTimes stores when each named finished task of the bound
	// workspace last changed, reads the times back, and fails on a difference.
	// No public writer sets a row's time, so each durable test binary supplies
	// it. The volatile backend derives the time from its ledger and leaves it
	// nil. The TaskMapFinishedBound cases require it on a durable backend.
	SetMapFinishedTimes func(t *testing.T, ctx context.Context, times map[string]time.Time)
	// AwaitWorkspaceLockWait returns once the database reports that a command
	// waits for the lock that an archive of workspace holds, and fails when
	// done closes first. The in-memory backend reports the wait through the
	// archive's own locking step and leaves it nil.
	AwaitWorkspaceLockWait func(t *testing.T, ctx context.Context, workspace string, done <-chan struct{})
	// PlanActAtomicFault makes the next plan act on one task fail at one step.
	// PlanActAtomicRows returns every stored record of one task, or, for an
	// empty task ID, the workspace's own records that a plan act can reach.
	// Its tables come in a fixed order: the task, its plan versions, orders,
	// events, jobs, risk records, and replay records. SeedPlanActAtomicReplay
	// stores a replay record with a blank reason, as an earlier release did. No
	// public writer or read offers any of them, so each test binary supplies
	// all three. The PlanStateActs cases require them and never skip.
	PlanActAtomicFault      func(t *testing.T, ctx context.Context, request PlanActAtomicFaultRequest) PlanActAtomicFault
	PlanActAtomicRows       func(t *testing.T, ctx context.Context, taskID string) []PlanActAtomicRow
	SeedPlanActAtomicReplay func(t *testing.T, ctx context.Context, replay PlanActAtomicReplay)
}

// IdentityWait names the lock that an identity write waits for while an
// account status act holds its locks.
type IdentityWait string

const (
	IdentityWaitAct       IdentityWait = "another account status act"
	IdentityWaitEmail     IdentityWait = "the email address"
	IdentityWaitWorkspace IdentityWait = "the workspace"
	IdentityWaitAccount   IdentityWait = "the account"
)

// The tables a RevocationRow comes from.
const (
	RevocationUsers       = "users"
	RevocationSessions    = "dashboard_sessions"
	RevocationBindings    = "workspace_role_bindings"
	RevocationInvitations = "workspace_membership_invitations"
	RevocationLinks       = "invitation_signin_tokens"
)

// RevocationRow is one stored identity row. ID is the row's own ID, or the
// workspace of a binding or an invitation. Value is an account's status or the
// role of a binding or an invitation. ExpiresAt and RedeemedAt belong to a
// sign-in link, and a zero RedeemedAt is an unused link. Record holds every
// stored column, digests included, so two reads compare whole rows; a failure
// message never prints it.
type RevocationRow struct {
	Table, ID, UserID, Value string
	ExpiresAt, RedeemedAt    time.Time
	Record                   string
}

// requireStoredTaskHoldSeed returns the fixture's historical hold seed or
// fails the case; a fixture without it cannot prove the retirement.
func requireStoredTaskHoldSeed(t *testing.T, seed func(*testing.T, context.Context, string)) func(*testing.T, context.Context, string) {
	t.Helper()
	if seed == nil {
		t.Fatal("conformance fixture must provide SeedStoredTaskHold for the hold-retirement cases (DEC-125(3))")
	}
	return seed
}

// Factory creates an isolated backend and workspace on every call. Cleanup
// belongs to the supplied testing.T. Repository names are fixture inputs.
type Factory struct {
	New               func(*testing.T, []config.Repo) Fixture
	Capabilities      Capabilities
	ProductionCapable bool
	// ReviewSweep is workorder.Service.SweepAutomaticReviewRecovery. storetest
	// cannot import workorder: workorder tests import storetest.
	ReviewSweep ReviewSweepFunc
	// ClaimService is workorder.Service.Claim. storetest cannot import
	// workorder: workorder tests import storetest. The claim-failure stall
	// case requires it and never skips.
	ClaimService ClaimServiceFunc
	// UsageService is workorder.Service.ReportUsage and Progress over a
	// store, for the same reason. The overlapping-report cases require it and
	// never skip.
	UsageService func(store.Store) UsageServiceFuncs
	// ListPage is workorder.Service.ListPage over a store, for the same
	// reason. The queue re-entry case requires it and never skips.
	ListPage ListPageFunc
}

func (f Factory) fresh(t *testing.T, repos []config.Repo) Fixture {
	t.Helper()
	if repos == nil {
		repos = []config.Repo{{Name: "conveyor", URL: "https://example.test/conveyor", Base: "main"}, {Name: "app", URL: "https://example.test/app", Base: "main"}}
	}
	x := f.New(t, repos)
	if x.Backend == nil || x.Context == nil || x.Workspace == "" || x.Config == nil {
		t.Fatal("factory must return a backend, workspace context and configuration")
	}
	if workspace, ok := store.WorkspaceFromContext(x.Context); !ok || workspace != x.Workspace {
		t.Fatal("factory workspace does not match its context")
	}
	return x
}

// RunAll is the common conformance entry point for the memory, PostgreSQL,
// and SingleStore backends. component-verification-strategy owns its
// orchestration and method coverage check; each domain component owns its own
// cases, and logtest stays separate.
func RunAll(t *testing.T, factory Factory) {
	t.Helper()
	started := time.Now()
	t.Cleanup(func() { t.Logf("RunAll elapsed=%s", time.Since(started)) })
	if err := factory.validate(); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	run := func(name string, fn func(*testing.T)) {
		if _, ok := suiteMethods[name]; !ok {
			t.Fatalf("suite %s has no method declaration", name)
		}
		if seen[name] {
			t.Fatalf("suite %s was registered twice", name)
		}
		seen[name] = true
		t.Run(name, fn)
	}
	t.Cleanup(func() {
		for name := range suiteMethods {
			if !seen[name] {
				t.Errorf("declared suite %s was not registered", name)
			}
		}
	})
	requirements := func(t *testing.T, repos []config.Repo) RequirementFixture {
		x := factory.fresh(t, repos)
		return RequirementFixture{x.Backend, x.Context, x.Workspace}
	}
	run("ListPages", func(t *testing.T) { runListPages(t, factory.fresh(t, nil)) })
	run("CorpusWindow", func(t *testing.T) { runCorpusWindow(t, factory.fresh(t, nil)) })
	run("HistoryLinksWindow", func(t *testing.T) { runHistoryLinksWindow(t, factory.fresh(t, nil)) })
	run("PlanningHistoryWindows", func(t *testing.T) { runPlanningHistoryWindows(t, factory.fresh(t, nil)) })
	run("DecisionCitationWindow", func(t *testing.T) { runDecisionCitationWindow(t, factory.fresh(t, nil)) })
	run("CitedDelivery", func(t *testing.T) { runCitedDelivery(t, factory.fresh(t, nil)) })
	run("NextAction", func(t *testing.T) {
		x := factory.fresh(t, nil)
		RunNextActionConformance(t, x.Backend, x.Context)
	})
	run("Blueprint", func(t *testing.T) {
		RunBlueprintConformance(t, func(t *testing.T, repos []config.Repo) BlueprintFixture {
			x := factory.fresh(t, repos)
			return BlueprintFixture{x.Backend, x.Context, x.Workspace, x.SeedStoredTaskHold}
		})
	})
	run("WorkspaceArchive", func(t *testing.T) { runWorkspaceArchive(t, factory) })
	run("ChangeNotices", func(t *testing.T) { RunChangeNoticeConformance(t, factory.fresh(t, nil)) })
	run("Crates", func(t *testing.T) { runCrates(t, factory) })
	run("StaleContext", func(t *testing.T) { runStaleContext(t, factory.fresh(t, nil)) })
	run("DecisionModes", func(t *testing.T) { runDecisionModes(t, factory) })
	run("Interviews", func(t *testing.T) { runInterviews(t, factory) })
	run("InterviewBuild", func(t *testing.T) { runInterviewBuild(t, factory) })
	run("VerificationKitProposals", func(t *testing.T) { runVerificationKitProposals(t, factory) })
	run("Environments", func(t *testing.T) { runEnvironments(t, factory) })
	run("EnvironmentProposals", func(t *testing.T) { runEnvironmentProposals(t, factory) })
	run("ReplyLinks", func(t *testing.T) { runReplyLinks(t, factory) })
	run("Companions", func(t *testing.T) { runCompanions(t, factory) })
	run("CompanionClaimEligibility", func(t *testing.T) { runCompanionClaimEligibilitySuite(t, factory) })
	run("CompanionAssignmentCascade", func(t *testing.T) { runCompanionAssignmentCascadeSuite(t, factory) })
	run("Forum", func(t *testing.T) { runForum(t, factory) })
	run("ForumSubscriptions", func(t *testing.T) { runForumSubscriptions(t, factory) })
	run("Feedback", func(t *testing.T) { runFeedback(t, factory) })
	run("FeedbackStatus", func(t *testing.T) { runFeedbackStatus(t, factory) })
	run("FeedbackReports", func(t *testing.T) { runFeedbackReports(t, factory) })
	run("FeedbackReportLinking", func(t *testing.T) { runFeedbackReportLinking(t, factory) })
	run("FeedbackReportActs", func(t *testing.T) { runFeedbackReportActs(t, factory) })
	run("FeedbackReportFixCheck", func(t *testing.T) { runFeedbackReportFixCheck(t, factory) })
	run("AutoFix", func(t *testing.T) { runAutoFix(t, factory) })
	run("FeedbackReportReplyMessages", func(t *testing.T) { runFeedbackReportReplyMessages(t, factory) })
	run("OAuth", func(t *testing.T) { runOAuth(t, factory) })
	run("AccountDeactivation", func(t *testing.T) { runAccountDeactivation(t, factory) })
	run("MemberRecoveryLink", func(t *testing.T) { runMemberRecoveryLink(t, factory) })
	run("Notifications", func(t *testing.T) {
		if !factory.Capabilities.Identity || !factory.Capabilities.Membership {
			t.Skip("factory does not report this capability")
		}
		runNotifications(t, factory.fresh(t, nil))
	})
	run("OverlappingReports", func(t *testing.T) { runOverlappingReports(t, factory.fresh(t, nil), factory.UsageService) })
	run("ClaimFailureStall", func(t *testing.T) {
		x := factory.fresh(t, nil)
		runClaimFailureStall(t, x, factory.ClaimService)
		t.Run("ClaimRulesHistory", func(t *testing.T) { runClaimRulesFailureHistory(t, x, factory.ClaimService) })
	})
	run("QueueReentry", func(t *testing.T) { runQueueReentry(t, factory) })
	run("TaskStartOver", func(t *testing.T) { runTaskStartOver(t, factory) })
	run("ManualAssignmentPosition", func(t *testing.T) { runManualAssignmentPosition(t, factory) })
	run("AnsweredStopClock", func(t *testing.T) { runAnsweredStopClock(t, factory) })
	run("OperatorRecoveryTargets", func(t *testing.T) { runOperatorRecoveryTargets(t, factory) })
	run("MutationOutcomes", func(t *testing.T) { runMutationOutcomes(t, factory) })
	run("TaskEdit", func(t *testing.T) { runTaskEditConformance(t, factory) })
	run("StartOverSubscriptions", func(t *testing.T) { runStartOverSubscriptions(t, factory) })
	run("TaskMap", func(t *testing.T) { RunTaskMapConformance(t, factory.fresh(t, taskMapRepos())) })
	run("TaskMapFinishedBound", func(t *testing.T) { RunTaskMapFinishedBound(t, factory) })
	run("TaskUpdatedRange", func(t *testing.T) { RunTaskUpdatedRangeConformance(t, factory.fresh(t, nil)) })
	run("ActivityValidation", func(t *testing.T) { RunActivityValidationConformance(t, factory.fresh(t, nil)) })
	run("DocumentationGate", func(t *testing.T) { runDocumentationGate(t, factory.fresh(t, nil)) })
	run("FeatureRetirement", func(t *testing.T) { RunFeatureRetirementConformance(t, factory.fresh(t, nil)) })
	run("Requirements", func(t *testing.T) { RunRequirementConformance(t, requirements) })
	run("Lineage", func(t *testing.T) {
		RunLineageConformance(t, func(t *testing.T, repos []config.Repo) LineageFixture {
			x := factory.fresh(t, repos)
			foreign := x.Workspace + "-other"
			ctx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), foreign)
			if _, err := x.Backend.BootstrapWorkspaceConfig(ctx, &config.Config{Workspace: foreign, Repos: repos}); err != nil {
				t.Fatal(err)
			}
			return LineageFixture{Store: x.Backend, Context: x.Context, ForeignContext: ctx, Workspace: x.Workspace, SeedLegacy: x.SeedLegacy, SeedHistoricalLink: x.SeedHistoricalLink, HTTP: x.LineageHTTP, SeedEvents: x.SeedEvents,
				DrainReadQueries: x.DrainReadQueries, DrainReadRows: x.DrainReadRows}
		})
	})
	for _, suite := range []struct {
		name string
		run  func(*testing.T, store.Store, context.Context)
	}{
		{"PlanRevision", RunPlanRevisionConformance},
		{"ReferenceDocuments", RunReferenceDocumentConformance},
	} {
		run(suite.name, func(t *testing.T) { x := factory.fresh(t, nil); suite.run(t, x.Backend, x.Context) })
	}
	run("PlanningBundles", func(t *testing.T) {
		RunPlanningBundleConformance(t, func(t *testing.T) (store.Store, context.Context, string) {
			x := factory.fresh(t, nil)
			return x.Backend, x.Context, x.Workspace
		})
	})
	run("SystemDesignDrift", func(t *testing.T) {
		RunSystemDesignDriftConformance(t, func(t *testing.T) (store.Store, context.Context, string) {
			x := factory.fresh(t, nil)
			return x.Backend, x.Context, x.Workspace
		})
	})
	run("AutomaticPublicationRecovery", func(t *testing.T) {
		x := factory.fresh(t, nil)
		RunAutomaticPublicationRecoveryConformance(t, x.Backend, x.Context, x.Workspace, factory.ReviewSweep)
	})
	run("RiskRatings", func(t *testing.T) {
		RunRiskRatingConformance(t, factory.fresh(t, nil))
	})
	run("HeadRiskOrders", func(t *testing.T) {
		RunHeadRiskOrderConformance(t, factory.fresh(t, nil))
	})
	run("PlanRiskOrders", func(t *testing.T) {
		RunPlanRiskOrderConformance(t, factory.fresh(t, nil))
	})
	run("PlanStateActs", func(t *testing.T) { RunPlanStateActConformance(t, factory.fresh(t, nil)) })
	run("PlanAttachReady", func(t *testing.T) { RunPlanAttachReadyConformance(t, factory.fresh(t, nil)) })
	run("LifecycleCorrections", func(t *testing.T) { runLifecycleCorrections(t, factory) })
	run("LifecycleRules", func(t *testing.T) { RunLifecycleRules(t, factory.fresh(t, nil)) })
	run("TaskApprovals", func(t *testing.T) {
		RunTaskApprovalConformance(t, factory.fresh(t, nil))
	})
	run("ReviewPolicyStatuses", func(t *testing.T) {
		RunReviewPolicyStatusConformance(t, factory.fresh(t, nil))
	})
	for _, suite := range []struct {
		name    string
		enabled bool
		run     func(*testing.T, Fixture)
	}{
		{"BoardConformance", true, runBoardConformance},
		{"TaskOperationsPagination", true, runTaskPagination},
		{"ReconcileReads", true, runReconcileReads},
		{"TaskDetailReads", true, func(t *testing.T, x Fixture) {
			runTaskDetailReads(t, x)
			runTriageIntakeRetryKey(t, factory)
		}},
		{"ActivityMarkerReviewRounds", true, RunActivityMarkerReviewRoundsConformance},
		{"RequirementDetailReads", true, runRequirementDetailReads},
		{"ArtifactRepair", true, runArtifactRepair},
		{"ArtifactPermissions", true, runArtifactPermissions},
		{"ImplementerEvidence", true, runImplementerEvidence},
		{"Verification", true, func(t *testing.T, x Fixture) {
			runVerification(t, x)
			runVerificationSummaryRetry(t, func(t *testing.T) Fixture { return factory.fresh(t, nil) })
		}},
		{"WorkOrders", true, runWorkOrders},
		{"CheckStatusDeadline", true, runCheckStatusDeadline},
		{"VerificationKitChanges", true, runVerificationKitChanges},
		{"GateRefresh", true, runGateRefresh},
		{"GateProofAtomic", true, runGateProofAtomic},
		{"ContextFreshness", true, runContextFreshness},
		{"ReviewSummary", true, runReviewSummary},
		{"ReviewFailFast", true, runReviewFailFast},
		{"ReviewDecisionSeat", true, runReviewDecisionSeat},
		{"FindingLedger", true, runFindingLedger},
		{"AdvisoryPolish", true, runAdvisoryPolish},
		{"SeatApprovalCoverage", true, runSeatApprovalCoverage},
		{"RequirementInsight", true, RunRequirementInsightConformance},
		{"Decisions", true, runDecisions},
		{"DecisionLifecycle", true, runDecisionLifecycle},
		{"TaskDecisions", true, runTaskDecisions},
		{"Monitor", true, runMonitor},
		{"EmptyProjections", true, runEmptyProjections},
		{"ProjectionReads", true, runProjectionReads},
		{"MonitorPullRequestEvents", true, runMonitorPullRequestEvents},
		{"EventRecency", true, runEventRecency},
		{"WorkspaceControl", true, runWorkspaceControl},
		{"RepositoryInstall", true, runRepositoryInstall},
		{"CommandRefusals", true, runCommandRefusals},
		{"ApprovalRefresh", true, runApprovalRefresh},
		{"PlanningReads", true, runPlanningReads},
		{"Membership", factory.Capabilities.Membership, runMembership},
		{"InvitationSessions", factory.Capabilities.Identity && factory.Capabilities.Membership, runInvitationSessions},
		{"Tokens", factory.Capabilities.Tokens, runTokens},
		{"StagePreferences", factory.Capabilities.Identity && factory.Capabilities.Membership, runStagePreferences},
		{"GitHubApps", factory.Capabilities.Tokens, runGitHubApps},
	} {
		run(suite.name, func(t *testing.T) {
			if !suite.enabled {
				t.Skip("factory does not report this capability")
			}
			suite.run(t, factory.fresh(t, nil))
		})
	}
}

func (f Factory) validate() error {
	if f.New == nil {
		return fmt.Errorf("conformance factory is required")
	}
	if f.ProductionCapable && f.Capabilities != (Capabilities{Identity: true, Membership: true, Tokens: true}) {
		return fmt.Errorf("production backend must support identity, membership and tokens")
	}
	return nil
}

// HistoricalVerificationSeed is one SeedHistoricalVerification write. Table is
// verification_attempts or verification_contexts, and each Set entry writes
// Value at its key Path inside that row's stored body, creating the last key
// when absent. A non-empty OrderID replaces that work order's stored
// checkpoint with Checkpoint.
type HistoricalVerificationSeed struct {
	Table, ID  string
	Set        []HistoricalVerificationValue
	OrderID    string
	Checkpoint json.RawMessage
}

// HistoricalVerificationValue is one JSON value at a key path of a stored body.
// Each key holds only ASCII letters and underscores.
type HistoricalVerificationValue struct {
	Path  []string
	Value json.RawMessage
}
