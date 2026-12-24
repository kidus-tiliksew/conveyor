package storetest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/gitx"
	"github.com/kidus-tiliksew/conveyor/internal/planning"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"gopkg.in/yaml.v3"
)

// runtimePlanningRevision is the fixed commit the fake snapshot API pins.
const runtimePlanningRevision = "0123456789abcdef0123456789abcdef01234567"

// runtimePlanningDeployment is a deployment whose control-plane values differ
// from everything a workspace document could carry (component-runtime).
func runtimePlanningDeployment(t *testing.T, workspace string) *config.Config {
	t.Helper()
	deployment, err := config.ParseDeployment([]byte(`workspace: `+workspace+`
database: {url: "postgres://db.invalid/conveyor"}
execution_settings:
  control_plane:
    triage: {model: deploy-triage, effort: low, timeout: 7m}
    planning:
      model: deploy-planner
      effort: high
      timeout: 9m
      exploration_output_tokens: 1234
planning_models: [deploy-planner, deploy-alternate]
repos: []
`), "runtime-planning.yaml", nil)
	if err != nil {
		t.Fatal(err)
	}
	return deployment
}

// runtimePlanningSnapshots is a deterministic gitx.SnapshotAPI: it resolves
// every base to one fixed commit and serves nothing else, so no host Git,
// forge, or network is reached.
type runtimePlanningSnapshots struct{ resolves atomic.Int64 }

func (s *runtimePlanningSnapshots) ResolveCommit(context.Context, string, string) (string, error) {
	s.resolves.Add(1)
	return runtimePlanningRevision, nil
}

func (s *runtimePlanningSnapshots) OpenArchive(context.Context, string, string) (io.ReadCloser, error) {
	return nil, errors.New("runtime planning fixture serves no archive")
}

func (s *runtimePlanningSnapshots) History(context.Context, string, string, string, int) ([]github.SnapshotCommit, error) {
	return nil, errors.New("runtime planning fixture serves no history")
}

func (s *runtimePlanningSnapshots) CommitDetail(context.Context, string, string) (github.SnapshotCommit, error) {
	return github.SnapshotCommit{}, errors.New("runtime planning fixture serves no commit detail")
}

type runtimePlanningHarness struct {
	service     *planning.Service
	snapshots   *runtimePlanningSnapshots
	credentials *atomic.Int64
}

func newRuntimePlanningHarness(x Fixture, deployment *config.Config) runtimePlanningHarness {
	snapshots := &runtimePlanningSnapshots{}
	credentials := &atomic.Int64{}
	service := &planning.Service{
		Store: x.Backend,
		Git:   gitx.NewManager(snapshots, 0),
		ConfigProvider: func(ctx context.Context) (*config.Config, error) {
			return x.Backend.RuntimeConfig(ctx, deployment)
		},
		CredentialContext: func(ctx context.Context, _ string) (context.Context, error) {
			credentials.Add(1)
			return ctx, nil
		},
	}
	return runtimePlanningHarness{service: service, snapshots: snapshots, credentials: credentials}
}

// prepareRuntimePlanningWorkspace stores GitHub repositories through the
// public configuration write, starting from a composed runtime value, and
// proves the stored document stays policy-only.
func prepareRuntimePlanningWorkspace(t *testing.T, x Fixture, deployment *config.Config) {
	t.Helper()
	st, ctx := x.Backend, x.Context
	version, err := st.WorkspaceConfig(ctx)
	requireOK(t, err)
	runtime, err := st.RuntimeConfig(ctx, deployment)
	requireOK(t, err)
	next := *runtime
	next.Repos = make([]config.Repo, len(runtime.Repos))
	for i, repo := range runtime.Repos {
		repo.URL = fmt.Sprintf("https://github.com/conveyor-conformance/%s", repo.Name)
		next.Repos[i] = repo
	}
	if len(next.Repos) == 0 {
		t.Fatal("fixture workspace has no repository to plan in")
	}
	_, err = st.UpdateWorkspaceConfig(ctx, version.Version, &next)
	requireOK(t, err)
	requirePolicyOnlyWorkspace(t, x)
}

func requirePolicyOnlyWorkspace(t *testing.T, x Fixture) config.VersionedDocument {
	t.Helper()
	stored, err := x.Backend.WorkspaceConfig(x.Context)
	requireOK(t, err)
	document := stored.Document
	if document.ExecutionSettings != nil || len(document.PlanningModels) != 0 || len(document.Routing.Stages) != 0 {
		t.Fatalf("stored workspace document is not policy-only: %+v", document)
	}
	return stored
}

// runPolicyOnlyPlanningUsesDeploymentControlPlane holds every backend to the
// runtime composition: a policy-only workspace opens a real planning session
// with the deployment's planning settings (component-planning;
// component-runtime; DEC-56(3)).
func runPolicyOnlyPlanningUsesDeploymentControlPlane(t *testing.T, x Fixture) {
	t.Setenv(config.ControlPlaneModelEnv, "")
	t.Setenv(config.PlanningModelEnv, "")
	st, ctx := x.Backend, x.Context
	deployment := runtimePlanningDeployment(t, x.Workspace)
	prepareRuntimePlanningWorkspace(t, x, deployment)
	before := requirePolicyOnlyWorkspace(t, x)

	runtime, err := st.RuntimeConfig(ctx, deployment)
	requireOK(t, err)
	if runtime.ExecutionSettings == nil || runtime.ExecutionSettings.ControlPlane.Planning.Model != "deploy-planner" ||
		runtime.Routing.Triage.Model != "deploy-triage" || runtime.Routing.Triage.Effort != "low" || runtime.Routing.Triage.TimeoutText != "7m" {
		t.Fatalf("runtime configuration lacks deployment control plane: settings=%+v triage=%+v", runtime.ExecutionSettings, runtime.Routing.Triage)
	}
	harness := newRuntimePlanningHarness(x, deployment)
	session, err := harness.service.CreateSession(ctx, planning.CreateSessionInput{})
	requireOK(t, err)
	stored, err := st.GetPlanningSession(ctx, session.ID)
	requireOK(t, err)
	primary := runtime.Repos[0].Name
	if stored.Model != "deploy-planner" || stored.Effort != "high" || stored.ExplorationOutputTokens != 1234 ||
		stored.PrimaryRepo != primary || stored.PinnedRevisions[primary] != runtimePlanningRevision || len(stored.PinnedRevisions) != 1 {
		t.Fatalf("planning session provenance = model %q effort %q cap %d primary %q pins %v", stored.Model, stored.Effort, stored.ExplorationOutputTokens, stored.PrimaryRepo, stored.PinnedRevisions)
	}
	if harness.snapshots.resolves.Load() != 1 || harness.credentials.Load() != 1 {
		t.Fatalf("pin calls=%d credential calls=%d", harness.snapshots.resolves.Load(), harness.credentials.Load())
	}
	alternate, err := harness.service.CreateSession(ctx, planning.CreateSessionInput{ModelOverride: "deploy-alternate"})
	requireOK(t, err)
	if alternate.Model != "deploy-alternate" {
		t.Fatalf("allowlisted alternate model = %q", alternate.Model)
	}
	if _, err := harness.service.CreateSession(ctx, planning.CreateSessionInput{ModelOverride: "workspace-model"}); err == nil || !strings.Contains(err.Error(), "not allowlisted") {
		t.Fatalf("unlisted model error = %v", err)
	}
	after := requirePolicyOnlyWorkspace(t, x)
	if after.Version != before.Version {
		t.Fatalf("runtime reads and planning advanced the configuration version %d -> %d", before.Version, after.Version)
	}
	updated := *runtime
	updated.MaxBounces = runtime.MaxBounces + 1
	receipt, err := st.UpdateWorkspaceConfig(ctx, after.Version, &updated)
	requireOK(t, err)
	if receipt.Version != after.Version+1 || receipt.Document.ExecutionSettings != nil || len(receipt.Document.PlanningModels) != 0 {
		t.Fatalf("update from a runtime value returned %+v", receipt)
	}
	requirePolicyOnlyWorkspace(t, x)
	if again, err := st.RuntimeConfig(ctx, deployment); err != nil || again.MaxBounces != updated.MaxBounces || again.ExecutionSettings.ControlPlane.Planning.Model != "deploy-planner" {
		t.Fatalf("runtime after update = %+v err=%v", again, err)
	}
}

// runPolicyOnlyPlanningRejectsMissingDeploymentControlPlane holds every
// backend to the actionable refusal: without deployment planning settings, or
// with an empty planning model, nothing is pinned, no credential is minted,
// and no session row exists (component-planning).
func runPolicyOnlyPlanningRejectsMissingDeploymentControlPlane(t *testing.T, x Fixture) {
	t.Setenv(config.ControlPlaneModelEnv, "")
	t.Setenv(config.PlanningModelEnv, "")
	st, ctx := x.Backend, x.Context
	deployment := runtimePlanningDeployment(t, x.Workspace)
	prepareRuntimePlanningWorkspace(t, x, deployment)
	before := requirePolicyOnlyWorkspace(t, x)
	sessions, err := st.ListPlanningSessions(ctx)
	requireOK(t, err)

	absent := *deployment
	absent.ExecutionSettings, absent.PlanningModels = nil, nil
	settings := *deployment.ExecutionSettings
	settings.ControlPlane.Planning.Model = ""
	blank := *deployment
	blank.ExecutionSettings = &settings
	for name, candidate := range map[string]*config.Config{"absent settings": &absent, "blank model": &blank} {
		harness := newRuntimePlanningHarness(x, candidate)
		_, err := harness.service.CreateSession(ctx, planning.CreateSessionInput{})
		if err == nil || !strings.Contains(err.Error(), config.PlanningControlPlaneRemedy) {
			t.Fatalf("%s: refusal = %v", name, err)
		}
		if harness.snapshots.resolves.Load() != 0 || harness.credentials.Load() != 0 {
			t.Fatalf("%s: refused creation pinned %d times and minted %d credentials", name, harness.snapshots.resolves.Load(), harness.credentials.Load())
		}
	}
	// A process override replaces a model but never supplies absent settings.
	t.Setenv(config.PlanningModelEnv, "override-planner")
	harness := newRuntimePlanningHarness(x, &absent)
	if _, err := harness.service.CreateSession(ctx, planning.CreateSessionInput{}); err == nil || !strings.Contains(err.Error(), config.PlanningControlPlaneRemedy) {
		t.Fatalf("override with absent settings: refusal = %v", err)
	}
	after, err := st.ListPlanningSessions(ctx)
	requireOK(t, err)
	if len(after) != len(sessions) {
		t.Fatalf("refused creation wrote planning sessions: before=%d after=%d", len(sessions), len(after))
	}
	if stored := requirePolicyOnlyWorkspace(t, x); stored.Version != before.Version {
		t.Fatalf("refusal advanced the configuration version %d -> %d", before.Version, stored.Version)
	}
}

// legacyWorkspaceRowKeys are the members an earlier release wrote into a
// stored workspace document: a harness registry whose argv the retired
// validation refused, two execution setups with executor detail, the
// default setup that names one, a stale top-level projection and routing,
// and review seat contents (DEC-104(1), DEC-104(2)).
const legacyWorkspaceRowKeys = `harnesses:
  - {name: codex, mcp_transport: toml_override, command: [codex, exec], probe_command: [codex, --version], probe_timeout: 10s}
setups:
  - name: other
    execution_settings:
      implementation: {harness: codex, model: other-impl, timeout: 12m}
      review: {execution: mcp, timeout: 13m}
    review: {seats: [{model: other-seat}]}
  - name: fast
    refresh_review: full
    execution_settings:
      spec: {harness: codex, model: setup-spec, model_policy: explicit, effort: high, timeout: 45m}
      implementation: {harness: codex, model_policy: bogus, effort: high, timeout: 5h}
      verify: {harness: codex, model: setup-verify, timeout: 90m}
      review: {execution: mcp, timeout: 2h, fallback_harness: codex, fallback_model: setup-fallback}
    review:
      seats:
        - {model: seat-a, harness: codex}
        - {model: seat-b}
        - {model: seat-c, effort: high}
default_setup: fast
execution_settings:
  implementation: {harness: codex, model: stale-impl, timeout: 1h}
  review: {execution: mcp, timeout: 20m}
routing:
  stages:
    implement: {model: stale-routing, harness: codex, timeout: 9m, execution: mcp}
review: {seats: [{model: stale-seat}]}
`

// runLegacyWorkspaceRowLoads holds every backend to the stored-row contract:
// a workspace row carrying legacy harness, setup, and default-setup keys
// loads through WorkspaceConfig and RuntimeConfig without validation, yields
// the stage timeouts and review seat count its named default setup declared
// with no executor detail, and is neither rewritten nor versioned by the
// reads (component-persistence; component-runtime; DEC-104(1)).
func runLegacyWorkspaceRowLoads(t *testing.T, x Fixture) {
	if x.SeedWorkspaceConfigYAML == nil || x.WorkspaceConfigYAML == nil {
		t.Fatal("conformance fixture must provide SeedWorkspaceConfigYAML and WorkspaceConfigYAML for the legacy-row case (component-persistence)")
	}
	st, ctx := x.Backend, x.Context
	before, err := st.WorkspaceConfig(ctx)
	requireOK(t, err)
	original := x.WorkspaceConfigYAML(t, ctx)
	t.Cleanup(func() { x.SeedWorkspaceConfigYAML(t, ctx, original) })
	t.Run("PersonGateBytes", func(t *testing.T) { runRetiredPlanSettingRow(t, x, original) })
	x.SeedWorkspaceConfigYAML(t, ctx, original)
	before, err = st.WorkspaceConfig(ctx)
	requireOK(t, err)
	var document map[string]any
	if err := yaml.Unmarshal([]byte(original), &document); err != nil {
		t.Fatal(err)
	}
	var legacyKeys map[string]any
	if err := yaml.Unmarshal([]byte(legacyWorkspaceRowKeys), &legacyKeys); err != nil {
		t.Fatal(err)
	}
	delete(document, "stage_timeouts")
	for key, value := range legacyKeys {
		document[key] = value
	}
	encoded, err := yaml.Marshal(document)
	requireOK(t, err)
	legacy := string(encoded)
	x.SeedWorkspaceConfigYAML(t, ctx, legacy)

	stored, err := st.WorkspaceConfig(ctx)
	if err != nil {
		t.Fatalf("legacy row failed to load: %v", err)
	}
	if stored.Version != before.Version || stored.Document.Workspace != before.Document.Workspace || len(stored.Document.Repos) != len(before.Document.Repos) {
		t.Fatalf("legacy row read = version %d workspace %q repos %d, want version %d workspace %q repos %d",
			stored.Version, stored.Document.Workspace, len(stored.Document.Repos), before.Version, before.Document.Workspace, len(before.Document.Repos))
	}
	if len(stored.Document.Review.Seats) != 3 {
		t.Fatalf("legacy row review seats = %+v, want the default setup's three", stored.Document.Review.Seats)
	}
	runtime, err := st.RuntimeConfig(ctx, x.Config)
	if err != nil {
		t.Fatalf("legacy row failed to compose: %v", err)
	}
	for stage, timeout := range map[string]string{"spec": "45m", "implement": "5h", "review": "2h", "verify": "90m"} {
		route := runtime.Routing.Stages[stage]
		if route.TimeoutText != timeout || route.Execution != config.ExecutionMCP {
			t.Fatalf("legacy row %s route = %+v, want only the default setup's %s timeout", stage, route, timeout)
		}
	}
	if len(runtime.Review.Seats) != 3 || runtime.MaxBounces != before.Document.MaxBounces {
		t.Fatalf("legacy row runtime policy = seats %d bounces %d", len(runtime.Review.Seats), runtime.MaxBounces)
	}
	if frozen := runtime.FreezePolicy(); frozen.StageTimeouts != (config.PolicyStageTimeouts{Spec: "45m", Implement: "5h", Review: "2h", Verify: "90m"}) || len(frozen.Review.Seats) != 3 {
		t.Fatalf("legacy row froze %+v", frozen)
	}
	if after := x.WorkspaceConfigYAML(t, ctx); after != legacy {
		t.Fatalf("reads rewrote the legacy row:\n%s\nwant:\n%s", after, legacy)
	}
	again, err := st.WorkspaceConfig(ctx)
	requireOK(t, err)
	if again.Version != before.Version {
		t.Fatalf("reads advanced the configuration version %d -> %d", before.Version, again.Version)
	}
}

// runRetiredPlanSettingRow holds every backend to the stored-row contract for
// the retired plan approval setting: startup reads a row that holds it and is
// otherwise current, and changes neither its bytes nor its version. A
// person's save writes the row without the setting.
func runRetiredPlanSettingRow(t *testing.T, x Fixture, original string) {
	st, ctx := x.Backend, x.Context
	var document map[string]any
	requireOK(t, yaml.Unmarshal([]byte(original), &document))
	// The members that a current row holds and a saved policy leaves out.
	execution, ok := document["execution"].(map[string]any)
	if !ok {
		t.Fatalf("stored row has no execution block:\n%s", original)
	}
	execution["first_activity_timeout"] = "5m"
	document["execution_settings"] = map[string]any{"implementation": map[string]any{"timeout": "2h"}}
	delete(document, "risk_policy")
	encoded, err := yaml.Marshal(document)
	requireOK(t, err)
	row := func(extra string) string {
		return "# kept   exactly\n" + string(encoded) + "risk_policy:   {mode: enforce, tiers: {low: {agent_reviews: 1,   human_approvals: 0" + extra +
			"}, medium: {agent_reviews: 1, human_approvals: 1}, high: {agent_reviews: 2, human_approvals: 2}}}\n"
	}
	stored := row(", auto_approve_plan: true")
	if _, legacy, err := config.ParseStoredWorkspaceDocument([]byte(stored), x.Config, "stored row"); err != nil || legacy {
		t.Fatalf("stored row legacy=%t err=%v, want a current row", legacy, err)
	}
	x.SeedWorkspaceConfigYAML(t, ctx, stored)
	before, err := st.WorkspaceConfig(ctx)
	requireOK(t, err)
	policy, err := before.Document.RiskPolicy.Resolve()
	requireOK(t, err)
	if policy != (riskpolicy.Policy{Mode: riskpolicy.ModeEnforce, Tiers: riskpolicy.DefaultTable()}) {
		t.Fatalf("stored row policy=%+v", policy)
	}
	seeded, err := st.BootstrapWorkspaceConfig(ctx, x.Config)
	requireOK(t, err)
	after, err := st.WorkspaceConfig(ctx)
	requireOK(t, err)
	if raw := x.WorkspaceConfigYAML(t, ctx); seeded || raw != stored || !reflect.DeepEqual(before, after) {
		t.Fatalf("startup changed the stored row: seeded=%t\n%s\nwant\n%s\nbefore %+v\nafter  %+v", seeded, raw, stored, before, after)
	}
	// Startup and a save parse the row: a broken one in its place is an error.
	next, err := st.RuntimeConfig(ctx, x.Config)
	requireOK(t, err)
	x.SeedWorkspaceConfigYAML(t, ctx, row(", unknown_member: true"))
	if _, err := st.BootstrapWorkspaceConfig(ctx, x.Config); err == nil {
		t.Fatal("startup accepted a row with an unknown member")
	}
	if _, err := st.UpdateWorkspaceConfig(ctx, after.Version, next); err == nil {
		t.Fatal("a save accepted a previous row with an unknown member")
	}

	// A save over the row with the setting writes the bytes and reports the
	// sections that a save over the same row without it does.
	save := func(over string, version int64) (config.UpdateReceipt, string) {
		t.Helper()
		x.SeedWorkspaceConfigYAML(t, ctx, over)
		changed := *next
		changed.MaxBounces = before.Document.MaxBounces + 1
		receipt, err := st.UpdateWorkspaceConfig(ctx, version, &changed)
		if err != nil {
			t.Fatalf("save over\n%s\nerr=%v", over, err)
		}
		if receipt.Version != version+1 {
			t.Fatalf("save moved version %d to %d, want one more", version, receipt.Version)
		}
		return receipt, x.WorkspaceConfigYAML(t, ctx)
	}
	plain, plainRow := save(row(""), after.Version)
	saved, savedRow := save(stored, plain.Version)
	if savedRow != plainRow || !slices.Equal(saved.Sections, plain.Sections) || len(saved.Sections) == 0 {
		t.Fatalf("save over the retired setting: sections=%v, want %v; row\n%s\nwant\n%s", saved.Sections, plain.Sections, savedRow, plainRow)
	}
	if strings.Contains(savedRow, "auto_approve_plan") || !strings.Contains(savedRow, "risk_policy") {
		t.Fatalf("saved row:\n%s", savedRow)
	}
}

// legacyDirectRouteWorkspaceRowKeys are the members an earlier release wrote
// without a default setup: direct routes, top-level execution settings, and
// review seats that hold every agent-stage key this release removed from the
// configuration types, including the triage route's model, model tier, and
// effort, with values the earlier validation would refuse (DEC-132(2);
// component-runtime invariants 13 to 15).
const legacyDirectRouteWorkspaceRowKeys = `execution_settings:
  control_plane:
    triage: {model: row-triage, effort: low, timeout: 3m}
    spec: {model: row-spec, effort: extreme, timeout: 31m}
  spec: {harness: "bad harness!", model: row-spec, model_policy: bogus, effort: extreme, timeout: 32m}
  implementation: {harness: codex, model: row-impl, model_policy: explicit, effort: high, timeout: 3h}
  verify: {harness: codex, model: row-verify, model_policy: harness_default, effort: high, timeout: 75m}
  review: {execution: sideways, timeout: 55m, fallback_model: row-fallback, fallback_harness: codex}
routing:
  stages:
    triage: {model: row-triage, model_tier: row-tier, effort: low, timeout: 9m, execution: in_process}
    implement: {model: row-route, model_policy: nonsense, harness: codex, effort: high, harnesses: [codex], model_tier: big, timeout: 7h, execution: in_process}
    review: {model: row-review, harness: codex, effort: high, timeout: 65m, execution: in_process}
review:
  distinct_models: true
  seats:
    - {model: row-seat-a, harness: codex, effort: high}
    - {model: row-seat-b}
`

// runLegacyDirectRouteWorkspaceRowLoads holds every backend to the stored-row
// contract for a row without a default setup: it loads through
// WorkspaceConfig and RuntimeConfig, keeps the stage timeouts, seat count,
// distinct_models, and gate defaults its execution settings and routes
// resolved to, takes triage and planning only from the deployment, and the
// reads change neither the stored bytes nor the configuration version
// (component-runtime invariants 13 to 15; component-persistence).
func runLegacyDirectRouteWorkspaceRowLoads(t *testing.T, x Fixture) {
	if x.SeedWorkspaceConfigYAML == nil || x.WorkspaceConfigYAML == nil {
		t.Fatal("conformance fixture must provide SeedWorkspaceConfigYAML and WorkspaceConfigYAML for the legacy-row case (component-persistence)")
	}
	t.Setenv(config.ControlPlaneModelEnv, "")
	t.Setenv(config.TriageModelEnv, "")
	t.Setenv(config.PlanningModelEnv, "")
	st, ctx := x.Backend, x.Context
	before, err := st.WorkspaceConfig(ctx)
	requireOK(t, err)
	original := x.WorkspaceConfigYAML(t, ctx)
	t.Cleanup(func() { x.SeedWorkspaceConfigYAML(t, ctx, original) })
	var document map[string]any
	if err := yaml.Unmarshal([]byte(original), &document); err != nil {
		t.Fatal(err)
	}
	var legacyKeys map[string]any
	if err := yaml.Unmarshal([]byte(legacyDirectRouteWorkspaceRowKeys), &legacyKeys); err != nil {
		t.Fatal(err)
	}
	// Without stage_timeouts and an execution block, the row resolves its
	// timeouts from its settings and routes and keeps the legacy gate
	// defaults.
	delete(document, "stage_timeouts")
	delete(document, "execution")
	for key, value := range legacyKeys {
		document[key] = value
	}
	encoded, err := yaml.Marshal(document)
	requireOK(t, err)
	legacy := string(encoded)
	x.SeedWorkspaceConfigYAML(t, ctx, legacy)

	stored, err := st.WorkspaceConfig(ctx)
	if err != nil {
		t.Fatalf("legacy direct-route row failed to load: %v", err)
	}
	if stored.Version != before.Version || len(stored.Document.Review.Seats) != 2 || !stored.Document.Review.DistinctModels {
		t.Fatalf("legacy direct-route row read = version %d seats %d distinct %t, want version %d, two seats, distinct models",
			stored.Version, len(stored.Document.Review.Seats), stored.Document.Review.DistinctModels, before.Version)
	}
	deployment := runtimePlanningDeployment(t, x.Workspace)
	runtime, err := st.RuntimeConfig(ctx, deployment)
	if err != nil {
		t.Fatalf("legacy direct-route row failed to compose: %v", err)
	}
	for stage, timeout := range map[string]string{"spec": "32m", "implement": "3h", "review": "55m", "verify": "75m"} {
		if route := runtime.Routing.Stages[stage]; route.TimeoutText != timeout || route.Execution != config.ExecutionMCP {
			t.Fatalf("legacy direct-route row %s route = %+v, want timeout %s over MCP", stage, route, timeout)
		}
	}
	if _, ok := runtime.Routing.Stages["triage"]; ok {
		t.Fatalf("legacy direct-route row composed a triage stage route: %+v", runtime.Routing.Stages)
	}
	if runtime.Routing.Triage.Model != "deploy-triage" || runtime.Routing.Triage.Effort != "low" || runtime.Routing.Triage.TimeoutText != "7m" ||
		runtime.ExecutionSettings == nil || runtime.ExecutionSettings.ControlPlane.Triage.Model != "deploy-triage" ||
		runtime.ExecutionSettings.ControlPlane.Planning.Model != "deploy-planner" {
		t.Fatalf("legacy direct-route row replaced the deployment control plane: triage=%+v settings=%+v", runtime.Routing.Triage, runtime.ExecutionSettings)
	}
	if len(runtime.Review.Seats) != 2 || !runtime.Review.DistinctModels || runtime.Execution.DefaultPlanState != config.DefaultPlanStateNeeded || !runtime.Execution.MergeApproval {
		t.Fatalf("legacy direct-route row runtime policy = seats %d distinct %t execution %+v", len(runtime.Review.Seats), runtime.Review.DistinctModels, runtime.Execution)
	}
	if frozen := runtime.FreezePolicy(); frozen.StageTimeouts != (config.PolicyStageTimeouts{Spec: "32m", Implement: "3h", Review: "55m", Verify: "75m"}) ||
		len(frozen.Review.Seats) != 2 || !frozen.Review.DistinctModels {
		t.Fatalf("legacy direct-route row froze %+v", frozen)
	}
	if after := x.WorkspaceConfigYAML(t, ctx); after != legacy {
		t.Fatalf("reads rewrote the legacy direct-route row:\n%s\nwant:\n%s", after, legacy)
	}
	again, err := st.WorkspaceConfig(ctx)
	requireOK(t, err)
	if again.Version != before.Version {
		t.Fatalf("reads advanced the configuration version %d -> %d", before.Version, again.Version)
	}
}
