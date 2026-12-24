package store_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/httpapi"
	"github.com/kidus-tiliksew/conveyor/internal/queue"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	githubtrigger "github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

func TestMemoryConformance(t *testing.T) {
	storetest.RunAll(t, storetest.Factory{
		ClaimService: func(st store.Store, cfg *config.Config) func(context.Context, string, core.WorkOrderClaim) (core.WorkOrder, error) {
			service := &workorder.Service{Store: st, ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil }}
			return service.Claim
		},
		ListPage: func(st store.Store) func(context.Context, store.LiveWorkOrderQuery, func(context.Context, []core.WorkOrder) []core.WorkOrder) ([]core.WorkOrder, int, error) {
			service := &workorder.Service{Store: st}
			return func(ctx context.Context, q store.LiveWorkOrderQuery, project func(context.Context, []core.WorkOrder) []core.WorkOrder) ([]core.WorkOrder, int, error) {
				page, err := service.ListPage(ctx, q, project)
				return page.Items, page.Total, err
			}
		},
		UsageService: func(st store.Store) storetest.UsageServiceFuncs {
			service := &workorder.Service{Store: st}
			return storetest.UsageServiceFuncs{
				Report: func(ctx context.Context, id, session string, usage store.WorkOrderUsage) (core.WorkOrder, error) {
					return service.ReportUsage(ctx, id, session, workorder.UsageReport{TokensIn: usage.TokensIn, TokensOut: usage.TokensOut,
						CacheReadTokens: usage.CacheReadTokens, CacheWriteTokens: usage.CacheWriteTokens, CostUSD: usage.CostUSD, Model: usage.ResolvedModel, RateLimit: usage.RateLimit})
				},
				Progress: service.Progress,
			}
		},
		ReviewSweep: func(ctx context.Context, st store.Store, cfg *config.Config, head string, now time.Time) (int, error) {
			service := &workorder.Service{
				Store:          st,
				ConfigProvider: func(context.Context) (*config.Config, error) { return cfg, nil },
				ReviewTarget: func(context.Context, string, string) (githubtrigger.ReviewTarget, error) {
					return githubtrigger.ReviewTarget{Number: 7, HeadSHA: head}, nil
				},
			}
			return service.SweepAutomaticReviewRecovery(ctx, now)
		},
		Capabilities: storetest.Capabilities{Identity: true, Membership: true, Tokens: true},
		New: func(t *testing.T, repos []config.Repo) storetest.Fixture {
			t.Helper()
			st := store.NewVolatileBackend()
			t.Cleanup(st.Close)
			workspace := "conformance-" + core.NewTaskID()
			ctx := store.WithActor(store.WithWorkspace(t.Context(), workspace), store.SystemActor())
			cfg := &config.Config{Workspace: workspace, Repos: repos, Routing: config.Routing{Stages: map[string]config.StageRoute{
				"implement": {Timeout: time.Hour}, "review": {Execution: config.ExecutionMCP, Timeout: time.Hour},
			}}}
			if _, err := st.BootstrapWorkspaceConfig(ctx, cfg); err != nil {
				t.Fatal(err)
			}
			return storetest.Fixture{Backend: st, Context: ctx, Workspace: workspace, Config: cfg, ArtifactRepairEvents: func(ctx context.Context) ([]core.Event, error) { return st.ListEvents(ctx, "") }, WorkspaceEvents: func(ctx context.Context, kindPrefix string) ([]core.Event, error) {
				// The volatile ledger keeps taskless events of every workspace
				// in one list. An event whose payload names another
				// workspace_id belongs to that workspace's ledger.
				ws, _ := store.WorkspaceFromContext(ctx)
				events, err := st.ListEvents(ctx, "")
				var out []core.Event
				for _, event := range events {
					var scope struct {
						WorkspaceID string `json:"workspace_id"`
					}
					if json.Unmarshal(event.Payload, &scope) == nil && scope.WorkspaceID != "" && scope.WorkspaceID != ws {
						continue
					}
					if strings.HasPrefix(event.Kind, kindPrefix) {
						out = append(out, event)
					}
				}
				return out, err
			}, SeedHistoricalLink: func(t *testing.T, _ context.Context, link core.LineageLink) {
				store.SeedLineageLinkForTest(t, st, link)
			}, SeedArtifact: func(t *testing.T, ctx context.Context, a core.Artifact, b []byte) {
				store.SeedArtifactMetadataForTest(t, st, ctx, a, b)
			}, ArtifactRowCounts: func(t *testing.T, _ context.Context, workspace, id string) (int, int) {
				return store.ArtifactRowCountsForTest(t, st, workspace, id)
			}, ArtifactOwnerReason: func(kind storetest.ArtifactOwnerKind, workspace, _ string) string {
				if kind == storetest.ArtifactOwnerTask {
					return "verification evidence task does not belong to workspace " + workspace
				}
				return "artifact attachment does not belong to workspace " + workspace
			}, SeedEvents: func(t *testing.T, ctx context.Context, base int64, events []core.Event) []core.Event {
				return store.SeedEventsForTest(t, st, ctx, base, events)
			}, SeedWorkspaceConfigYAML: func(t *testing.T, _ context.Context, raw string) {
				store.SeedWorkspaceConfigYAMLForTest(t, st, workspace, raw)
			}, WorkspaceConfigYAML: func(t *testing.T, _ context.Context) string {
				return store.WorkspaceConfigYAMLForTest(t, st, workspace)
			}, SeedTaskIntakeKey: func(t *testing.T, _ context.Context, taskID, key string) bool {
				return store.SeedTaskIntakeKeyForTest(t, st, taskID, key)
			}, RestoreSupersededDeliveries: func(t *testing.T, _ context.Context, taskID string) {
				store.RestoreSupersededDeliveriesForTest(t, st, taskID)
			}, SummaryWorker: func(st store.Store, cfg *config.Config, forge storetest.SummaryForge) queue.Registration {
				d := dispatch.New(st, cfg, nil)
				d.ReadVerificationPR, d.WriteVerificationPR = forge.Read, forge.Write
				d.WorkspaceGitHubApps, d.GitHubApps = forge.Apps, forge.Client
				for _, registration := range d.Registrations(nil) {
					if registration.Kind == (queue.VerificationPublicationArgs{}).Kind() {
						return registration
					}
				}
				panic("the daemon registers no verification summary job")
			}, RestoreHistoricalDelivery: func(t *testing.T, _ context.Context, taskID string, generation int, state, errorClass string, next *time.Time) {
				store.RestoreHistoricalDeliveryForTest(t, st, taskID, generation, state, errorClass, next)
			}, SeedForeignVerificationOperation: func(t *testing.T, _ context.Context, taskID string) {
				store.SeedForeignVerificationOperationForTest(t, st, taskID)
			}, SeedStoredTaskHold: func(t *testing.T, _ context.Context, taskID string) {
				store.SeedStoredTaskHoldForTest(t, st, taskID)
			}, SeedLegacySpecGate: func(t *testing.T, _ context.Context, taskID string, version int) {
				store.SeedLegacySpecGateForTest(t, st, taskID, version)
			}, SeedLifecycleCorrectionEdge: func(t *testing.T, ctx context.Context, event core.Event) core.Event {
				event.ID = 1
				return store.SeedEventsForTest(t, st, ctx, 0, []core.Event{event})[0]
			}, SeedStoredStaleWorkOrder: func(t *testing.T, _ context.Context, orderID string, exhausted bool, scheduledAt time.Time) {
				store.SeedStoredStaleWorkOrderForTest(t, st, orderID, exhausted, scheduledAt)
			}, ClaimIdentities: func(ctx context.Context, taskID string) ([]store.ClaimIdentity, error) {
				return store.ClaimIdentitiesForTest(st, ctx, taskID), nil
			}, SeedClaimRulePins: func(t *testing.T, _ context.Context, orderID string, pins storetest.ClaimRulePins) {
				store.SeedClaimRulePinsForTest(t, st, orderID, pins.Model, pins.Harness, pins.Effort, pins.HarnessConfig)
			}, StoredClaimRulePins: func(t *testing.T, _ context.Context, orderID string) storetest.ClaimRulePins {
				var pins storetest.ClaimRulePins
				pins.Model, pins.Harness, pins.Effort, pins.HarnessConfig = store.StoredClaimRulePinsForTest(t, st, orderID)
				return pins
			}, SeedRiskRating: func(t *testing.T, ctx context.Context, rating core.RiskRating) {
				store.SeedRiskRatingForTest(t, st, ctx, rating)
			}, SeedVerificationAttemptAuthorization: func(t *testing.T, ctx context.Context, attemptID, authorizationID string) {
				store.SeedVerificationAttemptAuthorizationForTest(t, st, ctx, attemptID, authorizationID)
			}, SeedHistoricalVerification: func(t *testing.T, ctx context.Context, seed storetest.HistoricalVerificationSeed) {
				paths, values := [][]string{}, []json.RawMessage{}
				for _, v := range seed.Set {
					paths, values = append(paths, v.Path), append(values, v.Value)
				}
				store.SeedHistoricalVerificationForTest(t, st, ctx, seed.Table, seed.ID, paths, values, seed.OrderID, seed.Checkpoint)
			}, ReadVerificationOperationBody: func(t *testing.T, ctx context.Context, id string) json.RawMessage {
				return store.VerificationOperationBodyForTest(t, st, ctx, id)
			}, SeedDashboardSessionTimes: func(t *testing.T, _ context.Context, sessionID string, lastUsedAgo, expiresIn time.Duration) {
				store.SeedDashboardSessionTimesForTest(t, st, sessionID, lastUsedAgo, expiresIn)
			}, DashboardSessionTimes: func(t *testing.T, _ context.Context, sessionID string) (time.Time, time.Time) {
				return store.DashboardSessionTimesForTest(t, st, sessionID)
			}, SeedCredentialLastUsed: func(t *testing.T, _ context.Context, credentialID string, lastUsedAgo time.Duration) {
				store.SeedCredentialLastUsedForTest(t, st, credentialID, lastUsedAgo)
			}, SeedStoredAgentCredential: func(t *testing.T, _ context.Context, userID, label string, revoked bool) (string, string) {
				return store.SeedStoredAgentCredentialForTest(t, st, userID, label, revoked)
			}, CredentialLastUsed: func(t *testing.T, _ context.Context, credentialID string) time.Time {
				return store.CredentialLastUsedForTest(t, st, credentialID)
			}, OAuthDeploymentEvents: func(t *testing.T, _ context.Context) []core.Event {
				return store.OAuthDeploymentEventsForTest(t, st)
			}, DeploymentEvents: func(t *testing.T, _ context.Context, kindPrefix string) []core.Event {
				return store.DeploymentEventsForTest(t, st, kindPrefix)
			}, ReactivateUser: func(t *testing.T, _ context.Context, userID string) {
				store.ReactivateUserForTest(t, st, userID)
			}, RevocationSnapshot: func(t *testing.T, _ context.Context, email string) []storetest.RevocationRow {
				var rows []storetest.RevocationRow
				for _, row := range store.RevocationRowsForTest(t, st, email) {
					rows = append(rows, storetest.RevocationRow(row))
				}
				return rows
			}, AccountTokenRows: func(t *testing.T, _ context.Context, userID string) []string {
				return store.AccountTokenRowsForTest(t, st, userID)
			}, AgeOAuthRecord: func(t *testing.T, _ context.Context, table storetest.OAuthTable, id string, by time.Duration) {
				store.AgeOAuthRecordForTest(t, st, string(table), id, by)
			}, OAuthStoredRows: func(t *testing.T, ctx context.Context) []storetest.OAuthStoredRow {
				var rows []storetest.OAuthStoredRow
				for _, row := range store.OAuthStoredRowsForTest(ctx, t, st) {
					rows = append(rows, storetest.OAuthStoredRow{Table: storetest.OAuthTable(row.Table), ID: row.ID, Digest: row.Digest, Text: row.Text})
				}
				return rows
			}, AgeEnvironmentKey: func(t *testing.T, ctx context.Context, keyID string, by time.Duration) {
				store.AgeEnvironmentKeyForTest(t, st, ctx, keyID, by)
			}, StoredEnvironmentKey: func(t *testing.T, ctx context.Context, keyID string) storetest.EnvironmentStoredKey {
				digest, text := store.StoredEnvironmentKeyForTest(t, st, ctx, keyID)
				return storetest.EnvironmentStoredKey{Digest: digest, Text: text}
			}, CloseFeedbackReport: func(t *testing.T, ctx context.Context, reportID string, at time.Time) {
				store.CloseFeedbackReportForTest(t, st, ctx, reportID, at)
			}, SeedFeedbackReportLink: func(t *testing.T, ctx context.Context, link store.FeedbackReportLink) {
				store.SeedFeedbackReportLinkForTest(t, st, ctx, link)
			}, ImplementerEvidenceRows: func(t *testing.T, _ context.Context) storetest.ImplementerEvidenceRows {
				staging, blobs, links := store.ImplementerEvidenceRowsForTest(t, st, workspace)
				return storetest.ImplementerEvidenceRows{Staging: staging, Blobs: blobs, Links: links}
			}, DrainFeedbackReportReadCopies: func() uint64 {
				return store.DrainFeedbackReportReadCopiesForTest(st)
			}, PlanActAtomicFault: func(_ *testing.T, ctx context.Context, request storetest.PlanActAtomicFaultRequest) storetest.PlanActAtomicFault {
				armed, ran := store.PlanActAtomicFaultForTest(ctx, request.TaskID, request.Step == storetest.PlanActAtomicLifecycle, request.Selected, request.To)
				return storetest.PlanActAtomicFault{Backend: st, Context: armed, Err: store.ErrPlanActAtomicForTest, Remove: func(*testing.T) {}, RequireRan: func(t *testing.T) {
					t.Helper()
					if runs, problem := ran(); runs != 1 || problem != "" {
						t.Fatalf("the injected fault ran %d times, want 1; %s", runs, problem)
					}
				}}
			}, PlanActAtomicRows: func(_ *testing.T, _ context.Context, taskID string) []storetest.PlanActAtomicRow {
				var rows []storetest.PlanActAtomicRow
				for _, record := range store.PlanActAtomicRowsForTest(st, taskID) {
					rows = append(rows, storetest.PlanActAtomicRow(record))
				}
				return rows
			}, SeedPlanActAtomicReplay: func(_ *testing.T, _ context.Context, replay storetest.PlanActAtomicReplay) {
				store.SeedPlanActAtomicReplayForTest(st, workspace, replay.Policy, replay.PolicyResult, replay.Attach, replay.AttachResult)
			}, LineageHTTP: func(*testing.T) http.Handler {
				// The shared-token operator fixture (component-lineage).
				server := httpapi.NewServer(st)
				server.Credentials = nil
				server.Workspace, server.BearerToken = workspace, storetest.LineageHTTPToken
				return server.Handler()
			}}
		},
	})
}

// TestMemoryFreshDeploymentBootstrap runs the empty-deployment DEC-75 cases
// against a new volatile backend per case (component-identity-membership).
func TestMemoryFreshDeploymentBootstrap(t *testing.T) {
	storetest.RunFreshDeploymentBootstrap(t, storetest.FreshDeployment{
		Open: func(t *testing.T) store.Backend {
			st := store.NewVolatileBackend()
			t.Cleanup(st.Close)
			return st
		},
		Deactivate: func(t *testing.T, st store.Backend, userID string) {
			deactivator, ok := st.(interface {
				DeactivateIdentityUser(context.Context, string) (core.IdentityUser, error)
			})
			if !ok {
				t.Fatal("volatile backend lacks account deactivation")
			}
			ctx := store.WithActor(t.Context(), store.Actor{ID: "system", Role: core.ActorSystem})
			if _, err := deactivator.DeactivateIdentityUser(ctx, userID); err != nil {
				t.Fatal(err)
			}
		},
	})
}
