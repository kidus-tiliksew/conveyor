package storetest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"gopkg.in/yaml.v3"
)

func runEmptyProjections(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	empty := func(value any, err error) {
		t.Helper()
		requireOK(t, err)
		if reflect.ValueOf(value).Len() != 0 {
			t.Fatalf("fresh fixture returned nonempty %T", value)
		}
	}
	missing := func(_ any, err error) {
		t.Helper()
		if err == nil {
			t.Fatal("missing resource returned success")
		}
	}
	empty(st.ListActivityMarkers(ctx))
	empty(st.ListActivityMarkersForTasks(ctx, []string{"absent"}))
	empty(st.ListCheckpointContextCandidates(ctx, "absent"))
	empty(st.ListDependentTaskIDs(ctx, "absent"))
	empty(st.ListGovernanceDesigns(ctx, "conveyor"))
	empty(st.ListJobs(ctx, "absent"))
	empty(st.ListPlanningBundles(ctx))
	empty(st.ListRequirementDeliveryEventsForTasks(ctx, []string{"absent"}))
	empty(st.ListRequirementDeliveryLineageByRequirement(ctx, nil, core.LineageTraversalBudget{Workspace: x.Workspace, MaxDepth: 5, MaxNodes: 32}))
	empty(st.ListRequirementEvents(ctx, "absent"))
	empty(st.ListRequirementEventsForRequirements(ctx, nil))
	empty(st.ListRequirementVersionSummaries(ctx, []store.DocumentVersionSelection{{ID: "absent", CurrentVersion: 1}}))
	empty(st.ListSystemDesignEvents(ctx, "absent"))
	empty(st.ListSystemDesignVersionSummaries(ctx, []store.DocumentVersionSelection{{ID: "absent", CurrentVersion: 1}}))
	empty(st.ListActiveSystemDesignDriftCounts(ctx))
	empty(st.ListWorkOrders(ctx))
	empty(st.ListWorkOrdersForTasks(ctx, []string{"absent"}))
	empty(st.ListLineageNodeRecords(ctx, nil))
	records, err := st.ListLineageContextRecords(ctx, nil)
	requireOK(t, err)
	if len(records.Tasks) != 0 || len(records.Requirements) != 0 {
		t.Fatal("empty lineage request returned unrelated records")
	}
	missing(st.GetReferenceDocument(ctx, "absent"))
	missing(st.GetReferenceDocumentVersion(ctx, "absent", 1))
	missing(st.GetSystemDesignVersion(ctx, "absent", 1))
	missing(st.GetTranscript(ctx, "absent"))
	if _, found, err := st.GetLatestJob(ctx, "absent"); err != nil || found {
		t.Fatalf("missing latest job found=%v err=%v", found, err)
	}
	if _, found, err := st.GetSpecVersion(ctx, "absent", 1); err != nil || found {
		t.Fatalf("missing spec found=%v err=%v", found, err)
	}
	if _, found, err := st.GetTaskByIntakeKey(ctx, "absent"); err != nil || found {
		t.Fatalf("missing intake found=%v err=%v", found, err)
	}
	exists, err := st.RequirementExists(ctx, "absent")
	requireOK(t, err)
	if exists {
		t.Fatal("missing requirement exists")
	}
	page, err := st.ListTaskPage(ctx, store.TaskOperationsQuery{Limit: 10})
	requireOK(t, err)
	if page.Total != 0 || len(page.Tasks) != 0 {
		t.Fatal("fresh task page is nonempty")
	}
	attention, err := st.ListCallerAttentionTaskPage(ctx, store.CallerAttentionQuery{UserID: "absent", Limit: 10})
	requireOK(t, err)
	if attention.Total != 0 || len(attention.Tasks) != 0 {
		t.Fatal("unknown caller has attention tasks")
	}
}

func runProjectionReads(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	order := newAggregateOrder(t, x)
	jobs, err := st.ListJobs(ctx, order.TaskID)
	requireOK(t, err)
	if len(jobs) != 1 || jobs[0].ID != order.JobID {
		t.Fatal("job list lost created job")
	}
	job, found, err := st.GetLatestJob(ctx, order.TaskID)
	requireOK(t, err)
	if !found || job.ID != order.JobID {
		t.Fatal("latest job differs")
	}
	job.TokensIn = 42
	requireOK(t, st.UpdateJob(ctx, job))
	job, _, err = st.GetLatestJob(ctx, order.TaskID)
	requireOK(t, err)
	if job.TokensIn != 42 {
		t.Fatal("job update missing")
	}
	requireOK(t, st.UpsertTranscript(ctx, core.Transcript{JobID: job.ID, URI: "https://example.test/transcript"}))
	transcript, err := st.GetTranscript(ctx, job.ID)
	requireOK(t, err)
	if transcript.URI != "https://example.test/transcript" {
		t.Fatal("transcript round trip differs")
	}
	events, err := st.ListEvents(ctx, order.TaskID)
	requireOK(t, err)
	if len(events) == 0 {
		t.Fatal("task has no events")
	}
	tail, err := st.ListEventsAfter(ctx, order.TaskID, events[len(events)-1].ID)
	requireOK(t, err)
	if len(tail) != 0 {
		t.Fatal("event cursor repeated its boundary")
	}
	count, err := st.CountEventsSinceHumanIntervention(ctx, order.TaskID, "task.created")
	requireOK(t, err)
	if count != 1 {
		t.Fatalf("creation count=%d", count)
	}
	requireOK(t, st.AppendEvent(ctx, core.Event{TaskID: order.TaskID, Kind: "merge.confirmed", Payload: core.JSONPayload(map[string]any{"commit_sha": "fixture-head"})}))
	delivery, err := st.ListRequirementDeliveryEventsForTasks(ctx, []string{order.TaskID})
	requireOK(t, err)
	if len(delivery[order.TaskID]) != 1 {
		t.Fatal("delivery event missing from batch")
	}
	foreign, err := st.ListRequirementDeliveryEventsForTasks(store.WithWorkspace(ctx, x.Workspace+"-foreign"), []string{order.TaskID})
	requireOK(t, err)
	if len(foreign) != 0 {
		t.Fatal("delivery events crossed workspace boundary")
	}
	nodes := []core.LineageNode{{Type: core.LineageTask, ID: order.TaskID}}
	labels, err := st.ListLineageNodeRecords(ctx, nodes)
	requireOK(t, err)
	if len(labels) != 1 {
		t.Fatal("selected task label missing")
	}
	contextRecords, err := st.ListLineageContextRecords(ctx, nodes)
	requireOK(t, err)
	if len(contextRecords.Tasks) != 1 {
		t.Fatal("selected task context missing")
	}
	callbackError := errors.New("fixture callback")
	for range 2 {
		if err := st.WithTaskSideEffectLock(ctx, order.TaskID, func(context.Context) error { return callbackError }); !errors.Is(err, callbackError) {
			t.Fatal("side-effect lock did not return callback error or release")
		}
	}
	requireOK(t, st.ValidateTaskDependencies(ctx, []string{order.TaskID}))
	if err := st.ValidateTaskDependencies(ctx, []string{"absent"}); err == nil {
		t.Fatal("missing dependency accepted")
	}
	closed := core.Task{ID: core.NewTaskID(), Workspace: x.Workspace, Title: "Closed dependency", Repo: "conveyor", BaseBranch: "main", State: core.TaskMerged, CreatedAt: time.Now().UTC()}
	closed.Branch = "conveyor/task-" + closed.ID
	requireOK(t, st.CreateTask(ctx, closed))
	elsewhere := store.WithWorkspace(ctx, x.Workspace+"-dependencies")
	_, err = st.BootstrapWorkspaceConfig(elsewhere, &config.Config{Workspace: x.Workspace + "-dependencies", Repos: x.Config.Repos})
	requireOK(t, err)
	for name, refused := range map[string]struct {
		ctx context.Context
		ids []string
	}{
		"missing": {ctx, []string{"absent"}}, "empty": {ctx, []string{""}}, "duplicate": {ctx, []string{order.TaskID, order.TaskID}},
		"closed": {ctx, []string{closed.ID}}, "of another workspace": {elsewhere, []string{order.TaskID}},
	} {
		if err := st.ValidateTaskDependencies(refused.ctx, refused.ids); !errors.Is(err, store.ErrRefusal) || errors.Is(err, store.ErrBackendOperation) {
			t.Fatalf("a dependency that is %s: err=%v, want a refusal", name, err)
		}
	}
}

func runWorkspaceControl(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	workspaces, err := st.ListWorkspaces(ctx)
	requireOK(t, err)
	if len(workspaces) != 1 || workspaces[0].ID != x.Workspace {
		t.Fatal("workspace isolation failed")
	}
	workspace, err := st.GetWorkspace(ctx, x.Workspace)
	requireOK(t, err)
	if workspace.ID != x.Workspace {
		t.Fatal("workspace read differs")
	}
	seeded, err := st.BootstrapWorkspaceConfig(ctx, x.Config)
	requireOK(t, err)
	if seeded {
		t.Fatal("workspace bootstrap was not idempotent")
	}
	version, err := st.WorkspaceConfig(ctx)
	requireOK(t, err)
	next := *x.Config
	next.MaxBounces = 7
	receipt, err := st.UpdateWorkspaceConfig(ctx, version.Version, &next)
	requireOK(t, err)
	if receipt.Version != version.Version+1 {
		t.Fatal("configuration version did not advance")
	}
	if _, err := st.UpdateWorkspaceConfig(ctx, version.Version, &next); !errors.Is(err, config.ErrVersionConflict) {
		t.Fatalf("stale configuration error=%v", err)
	}
	runtime, err := st.RuntimeConfig(ctx, x.Config)
	requireOK(t, err)
	if runtime.MaxBounces != 7 {
		t.Fatal("runtime missed stored workspace configuration")
	}
	if st.Log() == nil {
		t.Fatal("backend has no event-log handle")
	}
	// Log behavior belongs to logtest; these reconciliation reads verify
	// that an empty store creates no lifecycle or queue work on startup.
	for name, run := range map[string]func(context.Context) (int, error){"queued": st.ReconcileQueuedTasks, "blueprints": st.ReconcileBlueprintClosures, "forge": st.ReconcileGitHubLifecycles} {
		count, err := run(ctx)
		requireOK(t, err)
		if count != 0 {
			t.Fatalf("empty %s reconciliation=%d", name, count)
		}
	}
	// RuntimeConfig composes deployment control-plane settings into a
	// policy-only workspace on every backend (runtime_planning.go).
	t.Run("PolicyOnlyPlanningUsesDeploymentControlPlane", func(t *testing.T) { runPolicyOnlyPlanningUsesDeploymentControlPlane(t, x) })
	t.Run("PolicyOnlyPlanningRejectsMissingDeploymentControlPlane", func(t *testing.T) {
		runPolicyOnlyPlanningRejectsMissingDeploymentControlPlane(t, x)
	})
	t.Run("BootstrapAndCredentialLifecycleActorsExplicit", func(t *testing.T) { runBootstrapAndCredentialLifecycleActorsExplicit(t, x) })
	// A stored row an earlier release wrote with harness and setup keys
	// still loads unchanged on every backend (runtime_planning.go).
	t.Run("LegacyWorkspaceRowLoads", func(t *testing.T) { runLegacyWorkspaceRowLoads(t, x) })
	// A stored row whose direct routes, execution settings, and seats
	// still hold every removed agent-stage key loads unchanged on every
	// backend (runtime_planning.go).
	t.Run("LegacyDirectRouteWorkspaceRowLoads", func(t *testing.T) { runLegacyDirectRouteWorkspaceRowLoads(t, x) })
	t.Run("RiskModeBootstrap", func(t *testing.T) { runRiskModeBootstrap(t, x) })
}

// runRiskModeBootstrap holds every backend to one rule for a deployment file and
// a stored row whose risk policy names no mode. The startup import stores a new
// row with mode record and the full table. A file with an invalid mode stores no
// row. A row that already exists without a mode loads as record, and startup
// keeps its bytes until a person saves it.
func runRiskModeBootstrap(t *testing.T, x Fixture) {
	st := x.Backend
	const custom = "{low: {agent_reviews: 2, human_approvals: 0}, medium: {agent_reviews: 3, human_approvals: 1}, high: {agent_reviews: 4, human_approvals: 2}}"
	record := func(tiers riskpolicy.Table) *riskpolicy.Settings {
		return riskpolicy.SettingsFor(riskpolicy.Policy{Mode: riskpolicy.ModeRecord, Tiers: tiers})
	}
	customTable := riskpolicy.Table{
		Low: riskpolicy.Requirement{AgentReviews: 2}, Medium: riskpolicy.Requirement{AgentReviews: 3, HumanApprovals: 1}, High: riskpolicy.Requirement{AgentReviews: 4, HumanApprovals: 2},
	}
	// start imports a deployment file as the server does: it loads the file and
	// reaches the store only when the load succeeds.
	start := func(t *testing.T, workspace, policy string) (context.Context, *config.Config, bool, error) {
		t.Helper()
		ctx := store.WithActor(store.WithWorkspace(context.Background(), workspace), store.SystemActor())
		path := filepath.Join(t.TempDir(), "conveyor.yaml")
		document := "workspace: " + workspace + "\ndatabase: {url: \"postgres://db.invalid/conveyor\"}\nexecution_settings: {control_plane: {triage: {model: deploy-triage}}}\nrepos: []\n" + policy
		requireOK(t, os.WriteFile(path, []byte(document), 0o600))
		deployment, err := config.LoadDeployment(path, nil)
		if err != nil {
			return ctx, nil, false, err
		}
		seeded, err := st.BootstrapWorkspaceConfig(ctx, deployment)
		return ctx, deployment, seeded, err
	}
	for _, tc := range []struct {
		name, policy string
		want         *riskpolicy.Settings
	}{
		{"no-policy", "", nil},
		{"null-policy", "risk_policy: null\n", nil},
		{"empty-object", "risk_policy: {}\n", record(riskpolicy.DefaultTable())},
		{"tiers-only", "risk_policy: {tiers: " + custom + "}\n", record(customTable)},
	} {
		t.Run("NewRow/"+tc.name, func(t *testing.T) {
			workspace := x.Workspace + "-risk-" + tc.name
			ctx, _, seeded, err := start(t, workspace, "risk_policy: {mode: strict}\n")
			if err == nil || seeded {
				t.Fatalf("invalid mode seeded=%t err=%v, want a refused file", seeded, err)
			}
			if _, err := st.GetWorkspace(ctx, workspace); err == nil {
				t.Fatal("a refused file left a workspace")
			}
			ctx, deployment, seeded, err := start(t, workspace, tc.policy)
			requireOK(t, err)
			if !seeded {
				t.Fatal("the valid file seeded no workspace")
			}
			// This read decodes the row and fills in no policy value.
			row, err := st.WorkspaceConfig(ctx)
			requireOK(t, err)
			if row.Document.Workspace != workspace || !reflect.DeepEqual(row.Document.RiskPolicy, tc.want) {
				t.Fatalf("new row for %q holds risk policy %+v, want %+v", row.Document.Workspace, row.Document.RiskPolicy, tc.want)
			}
			runtime, err := st.RuntimeConfig(ctx, deployment)
			requireOK(t, err)
			if !reflect.DeepEqual(runtime.RiskPolicy, tc.want) {
				t.Fatalf("new row loads risk policy %+v, want %+v", runtime.RiskPolicy, tc.want)
			}
		})
	}

	if x.SeedWorkspaceConfigYAML == nil || x.WorkspaceConfigYAML == nil {
		t.Fatal("conformance fixture must provide SeedWorkspaceConfigYAML and WorkspaceConfigYAML for the existing-row case")
	}
	ctx := x.Context
	original := x.WorkspaceConfigYAML(t, ctx)
	t.Cleanup(func() { x.SeedWorkspaceConfigYAML(t, ctx, original) })
	for _, tc := range []struct {
		name string
		// extra holds the members that the seeded row adds to the fixture row.
		extra string
		raw   *riskpolicy.Settings
		want  *riskpolicy.Settings
	}{
		{"EmptyObject", "risk_policy: {}\n", &riskpolicy.Settings{}, record(riskpolicy.DefaultTable())},
		{"TiersOnly", "risk_policy: {tiers: " + custom + "}\n", &riskpolicy.Settings{Tiers: record(customTable).Tiers}, record(customTable)},
		{"EmptyObjectBesideOldFields", "harnesses: [{name: codex}]\nrisk_policy: {}\n", &riskpolicy.Settings{}, record(riskpolicy.DefaultTable())},
	} {
		t.Run("ExistingRow/"+tc.name, func(t *testing.T) {
			var document, extra map[string]any
			requireOK(t, yaml.Unmarshal([]byte(original), &document))
			requireOK(t, yaml.Unmarshal([]byte(tc.extra), &extra))
			for key, value := range extra {
				document[key] = value
			}
			encoded, err := yaml.Marshal(document)
			requireOK(t, err)
			seeded := string(encoded)
			x.SeedWorkspaceConfigYAML(t, ctx, seeded)
			before, err := st.WorkspaceConfig(ctx)
			requireOK(t, err)
			if !reflect.DeepEqual(before.Document.RiskPolicy, tc.raw) {
				t.Fatalf("seeded row reads risk policy %+v, want %+v as written", before.Document.RiskPolicy, tc.raw)
			}
			for start := 1; start <= 2; start++ {
				created, err := st.BootstrapWorkspaceConfig(ctx, x.Config)
				requireOK(t, err)
				if created {
					t.Fatalf("start %d created the workspace again", start)
				}
				if after := x.WorkspaceConfigYAML(t, ctx); after != seeded {
					t.Fatalf("start %d rewrote the row:\n%s\nwant:\n%s", start, after, seeded)
				}
			}
			runtime, err := st.RuntimeConfig(ctx, x.Config)
			requireOK(t, err)
			if !reflect.DeepEqual(runtime.RiskPolicy, tc.want) {
				t.Fatalf("row loads risk policy %+v, want %+v", runtime.RiskPolicy, tc.want)
			}
			unchanged, err := st.WorkspaceConfig(ctx)
			requireOK(t, err)
			if !reflect.DeepEqual(unchanged, before) {
				t.Fatalf("startup changed the record to %+v, want %+v", unchanged, before)
			}

			receipt, err := st.UpdateWorkspaceConfig(ctx, before.Version, runtime)
			requireOK(t, err)
			saved, err := st.WorkspaceConfig(ctx)
			requireOK(t, err)
			if receipt.Version != before.Version+1 || saved.Version != receipt.Version || !reflect.DeepEqual(saved.Document.RiskPolicy, tc.want) {
				t.Fatalf("save stored version %d risk policy %+v, want version %d and %+v", saved.Version, saved.Document.RiskPolicy, before.Version+1, tc.want)
			}
		})
	}
}

// runBootstrapAndCredentialLifecycleActorsExplicit proves startup and
// credential-lifecycle writes carry explicit actors on every backend: a
// workspace creation without an actor is refused and leaves no workspace,
// the same creation under the explicit system actor records that actor,
// bootstrap and rotation succeed from an explicit system context, and a
// personal access token issued under a bare credential keeps its derived
// user attribution (component-persistence, Actor context).
func runBootstrapAndCredentialLifecycleActorsExplicit(t *testing.T, x Fixture) {
	st := x.Backend
	bare := store.WithWorkspace(context.Background(), x.Workspace)
	refused := x.Workspace + "-noactor"
	if _, err := st.CreateWorkspace(store.WithWorkspace(context.Background(), refused), refused, "No actor", &config.Config{Workspace: refused}); !errors.Is(err, store.ErrMissingActor) {
		t.Fatalf("actorless workspace creation error=%v", err)
	}
	if _, err := st.GetWorkspace(store.WithActor(store.WithWorkspace(context.Background(), refused), store.SystemActor()), refused); err == nil {
		t.Fatal("refused workspace creation left a workspace")
	}
	created := x.Workspace + "-system"
	systemCtx := store.WithActor(store.WithWorkspace(context.Background(), created), store.SystemActor())
	if _, err := st.CreateWorkspace(systemCtx, created, "System", &config.Config{Workspace: created}); err != nil {
		t.Fatal(err)
	}
	if x.WorkspaceEvents != nil {
		events, err := x.WorkspaceEvents(systemCtx, "workspace.created")
		requireOK(t, err)
		if len(events) != 1 || events[0].ActorID != core.SystemActorID || events[0].ActorRole != core.ActorSystem {
			t.Fatalf("workspace.created events=%+v", events)
		}
	}
	identity := config.FirstOperatorIdentity{OrganizationName: "Conformance", Email: "actor-owner@example.test", DisplayName: "Owner"}
	bootstrapCtx := store.WithActor(bare, store.SystemActor())
	if _, err := st.BootstrapIdentity(bootstrapCtx, identity, "actor-bootstrap"); err != nil {
		t.Fatal(err)
	}
	if rotated, err := st.BootstrapIdentity(bootstrapCtx, identity, "actor-rotated"); err != nil || !rotated {
		t.Fatalf("bootstrap rotation rotated=%t err=%v", rotated, err)
	}
	owner, err := st.VerifyPersonalAccessToken(bootstrapCtx, "actor-rotated")
	requireOK(t, err)
	credentialOnly := store.WithCredential(bare, core.AuthenticatedCredential{ID: "actor-pat", OwnerUserID: owner.ID, Kind: core.CredentialUser, Scope: core.CredentialScopeOperator})
	issued, err := st.IssueOwnPersonalAccessToken(credentialOnly, owner.ID, "actor-explicit")
	requireOK(t, err)
	if verified, err := st.VerifyPersonalAccessToken(bootstrapCtx, issued.Value); err != nil || verified.ID != owner.ID {
		t.Fatalf("issued token verifies as %+v err=%v", verified, err)
	}
}

// runMonitorPullRequestEvents holds all backends to the monitor's narrow read
// contract (component-monitor-drift; component-verification-strategy).
func runMonitorPullRequestEvents(t *testing.T, x Fixture) {
	st, ctx := x.Backend, x.Context
	first, second, excluded := newAggregateTask(t, x), newAggregateTask(t, x), newAggregateTask(t, x)
	at := time.Date(2026, 9, 23, 0, 0, 0, 0, time.UTC)
	for _, event := range []core.Event{
		{TaskID: first.ID, Kind: "pull_request.opened", At: at.Add(time.Second), Payload: core.JSONPayload(map[string]any{"number": 2})},
		{TaskID: first.ID, Kind: "pull_request.opened", At: at, Payload: core.JSONPayload(map[string]any{"number": 1})},
		{TaskID: first.ID, Kind: "pull_request.opened", At: at, Payload: core.JSONPayload(map[string]any{"number": 3})},
		{TaskID: first.ID, Kind: "merge.confirmed", At: at.Add(time.Second), Payload: core.JSONPayload(map[string]any{"marker": "late"})},
		{TaskID: first.ID, Kind: "merge.confirmed", At: at, Payload: core.JSONPayload(map[string]any{"marker": "first"})},
		{TaskID: first.ID, Kind: "merge.confirmed", At: at, Payload: core.JSONPayload(map[string]any{"marker": "second"})},
		{TaskID: excluded.ID, Kind: "merge.confirmed", At: at, Payload: core.JSONPayload(map[string]any{"marker": "excluded"})},
		{TaskID: second.ID, Kind: "pull_request.opened", At: at, Payload: core.JSONPayload(map[string]any{"number": 4})},
		{TaskID: excluded.ID, Kind: "pull_request.opened", At: at, Payload: core.JSONPayload(map[string]any{"number": 5})},
	} {
		requireOK(t, st.AppendEvent(ctx, event))
	}
	ids := []string{second.ID, first.ID, first.ID, "absent"}
	got, err := st.ListMonitorPullRequestEventsForTasks(ctx, ids)
	requireOK(t, err)
	if len(got) != 2 || len(got[first.ID]) != 3 || len(got[second.ID]) != 1 {
		t.Fatalf("candidate/kind filter returned %v", got)
	}
	for _, id := range []string{first.ID, second.ID} {
		all, err := st.ListEvents(ctx, id)
		requireOK(t, err)
		var want []core.Event
		for _, event := range all {
			if event.Kind == "pull_request.opened" {
				want = append(want, event)
			}
		}
		if !reflect.DeepEqual(got[id], want) {
			t.Fatalf("batch events differ from ordered ledger: got=%v want=%v", got[id], want)
		}
	}
	for _, foreign := range []bool{false, true} {
		readCtx := ctx
		if foreign {
			readCtx = store.WithWorkspace(ctx, x.Workspace+"-foreign")
		}
		candidates := ids
		if !foreign {
			candidates = nil
		}
		empty, err := st.ListMonitorPullRequestEventsForTasks(readCtx, candidates)
		requireOK(t, err)
		if len(empty) != 0 {
			t.Fatalf("empty or foreign read returned %v", empty)
		}
	}
	// The requirement-delivery batch read keeps the same (at,id) order and
	// task and workspace isolation, kept from the retired TaskEventOrdering
	// suite (component-persistence: event ordering, recency and live streams).
	delivery, err := st.ListRequirementDeliveryEventsForTasks(ctx, ids)
	requireOK(t, err)
	ledger, err := st.ListEvents(ctx, first.ID)
	requireOK(t, err)
	var gotIDs, wantIDs []int64
	for _, event := range ledger {
		if event.Kind == "merge.confirmed" {
			wantIDs = append(wantIDs, event.ID)
		}
	}
	for _, event := range delivery[first.ID] {
		gotIDs = append(gotIDs, event.ID)
	}
	if len(delivery) != 1 || len(wantIDs) != 3 || !reflect.DeepEqual(gotIDs, wantIDs) {
		t.Fatalf("requirement-delivery batch IDs=%v of %v, want the ordered ledger IDs %v", gotIDs, delivery, wantIDs)
	}
	foreign, err := st.ListRequirementDeliveryEventsForTasks(store.WithWorkspace(ctx, x.Workspace+"-foreign"), ids)
	requireOK(t, err)
	if len(foreign) != 0 {
		t.Fatalf("foreign requirement-delivery read returned %v", foreign)
	}
}
