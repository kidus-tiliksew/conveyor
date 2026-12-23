package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/testimage"
	"reflect"
	"sort"
	"testing"
	"time"
)

func TestListArtifactsForLineagePlanReadsOnlySelectedNodeArtifacts(t *testing.T) {
	st, ctx, workspace := newPhase61IntegrationStore(t)
	defer st.Close()
	target := core.Task{ID: core.NewTaskID(), Workspace: workspace, Repo: "conveyor", BaseBranch: "main", State: core.TaskRunning, CreatedAt: time.Now().UTC()}
	noisy := core.Task{ID: core.NewTaskID(), Workspace: workspace, Repo: "conveyor", BaseBranch: "main", State: core.TaskRunning, CreatedAt: time.Now().UTC()}
	for _, task := range []*core.Task{&target, &noisy} {
		task.Branch = "conveyor/task-" + task.ID
		if err := st.CreateTask(ctx, *task); err != nil {
			t.Fatal(err)
		}
	}
	for index := range 2 {
		if _, err := st.CreateArtifact(ctx, core.Artifact{Name: fmt.Sprintf("target-%d.txt", index), ContentType: "text/plain", TaskID: target.ID}, []byte(fmt.Sprintf("target-%d", index))); err != nil {
			t.Fatal(err)
		}
	}
	for index := range 40 {
		if _, err := st.CreateArtifact(ctx, core.Artifact{Name: fmt.Sprintf("noise-%d.txt", index), ContentType: "text/plain", TaskID: noisy.ID}, []byte(fmt.Sprintf("noise-%d", index))); err != nil {
			t.Fatal(err)
		}
	}
	var raw []byte
	if err := st.pool.QueryRow(ctx, "EXPLAIN (ANALYZE, COSTS OFF, FORMAT JSON) "+listArtifactsForLineageSQL, workspace,
		[]string{"task"}, []string{target.ID}).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var plan []struct {
		Plan explainPlanNode `json:"Plan"`
	}
	if err := json.Unmarshal(raw, &plan); err != nil || len(plan) != 1 {
		t.Fatalf("decode EXPLAIN ANALYZE plan: %v\n%s", err, raw)
	}
	var scanned []float64
	collectRelationRows(plan[0].Plan, "artifact_links", &scanned)
	if len(scanned) == 0 {
		t.Fatalf("EXPLAIN ANALYZE did not execute an artifact_links branch: %s", raw)
	}
	for _, rows := range scanned {
		if rows > 2 {
			t.Fatalf("selected task has 2 artifacts but an artifact_links plan branch read %.0f rows: %s", rows, raw)
		}
	}
}

// TestPostgresArtifactEvidenceExactTypeIntegration: the lineage read of evidence nodes
// compares the stored type exactly. A type with a parameter or in another case
// is history that no writer stores now, and the read leaves its file out.
func TestPostgresArtifactEvidenceExactTypeIntegration(t *testing.T) {
	st, ctx, workspace := newPhase61IntegrationStore(t)
	defer st.Close()
	task := core.Task{ID: core.NewTaskID(), Workspace: workspace, Repo: "conveyor", BaseBranch: "main", State: core.TaskRunning, CreatedAt: time.Now().UTC()}
	task.Branch = "conveyor/task-" + task.ID
	if err := st.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	types := []string{"image/png", "Image/PNG", "image/png; charset=binary"}
	ids := make([]string, len(types))
	nodes := make([]core.LineageNode, len(types))
	for i, contentType := range types {
		artifact, err := st.CreateArtifact(ctx, core.Artifact{Name: fmt.Sprintf("exact-%d.png", i), ContentType: "image/png", TaskID: task.ID, Role: core.ArtifactRoleVerificationEvidence}, testimage.PNG("exact type "+contentType))
		if err != nil {
			t.Fatal(err)
		}
		ids[i], nodes[i] = artifact.ID, core.LineageNode{Type: core.LineageEvidence, ID: artifact.ID}
	}
	selected := func() []string {
		t.Helper()
		artifacts, err := st.ListArtifactsForLineage(ctx, nodes)
		if err != nil {
			t.Fatal(err)
		}
		got := []string{}
		for _, artifact := range artifacts {
			got = append(got, artifact.ID)
		}
		return got
	}
	if got := selected(); !reflect.DeepEqual(got, ids) {
		t.Fatalf("evidence read=%q, want every canonical file %q", got, ids)
	}
	for i, contentType := range types {
		if _, err := st.pool.Exec(ctx, `UPDATE artifacts SET content_type=$3 WHERE workspace_id=$1 AND id=$2`, workspace, ids[i], contentType); err != nil {
			t.Fatal(err)
		}
		var stored string
		if err := st.pool.QueryRow(ctx, `SELECT content_type FROM artifacts WHERE workspace_id=$1 AND id=$2`, workspace, ids[i]).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		if stored != contentType {
			t.Fatalf("stored type=%q, want %q unmodified", stored, contentType)
		}
	}
	if got, want := selected(), ids[:1]; !reflect.DeepEqual(got, want) {
		t.Fatalf("evidence read=%q, want only the canonical file %q", got, want)
	}
}

type explainPlanNode struct {
	RelationName string            `json:"Relation Name"`
	ActualRows   float64           `json:"Actual Rows"`
	ActualLoops  float64           `json:"Actual Loops"`
	Plans        []explainPlanNode `json:"Plans"`
}

func collectRelationRows(node explainPlanNode, relation string, rows *[]float64) {
	if node.RelationName == relation && node.ActualLoops > 0 {
		*rows = append(*rows, node.ActualRows*node.ActualLoops)
	}
	for _, child := range node.Plans {
		collectRelationRows(child, relation, rows)
	}
}

func TestListLineageNeighborhoodRanksAdjacentParentsAcrossDepths(t *testing.T) {
	st, ctx, workspace := newPhase61IntegrationStore(t)
	defer st.Close()
	now := time.Now().UTC().Truncate(time.Microsecond)
	rootID := "ranking-root"
	if err := st.CreateTask(ctx, core.Task{ID: rootID, Workspace: workspace, Repo: "conveyor", BaseBranch: "main",
		Branch: "conveyor/task-" + rootID, State: core.TaskRunning, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}

	var lowEventID, highEventID int64
	for index, destination := range []*int64{&lowEventID, &highEventID} {
		if err := st.pool.QueryRow(ctx, `INSERT INTO events
			(workspace_id,task_id,kind,actor_id,actor_role,payload_json,at)
			VALUES ($1,$2,'lineage.ranking_fixture','test','system',$3,$4) RETURNING id`,
			workspace, rootID, core.JSONPayload(map[string]any{"index": index}), now.Add(time.Duration(index)*time.Second)).Scan(destination); err != nil {
			t.Fatal(err)
		}
	}
	insertLink := func(srcID, dstID, kind string, createdAt time.Time, eventID any) {
		t.Helper()
		var legacyEvent any
		if eventID == nil {
			legacyEvent = "legacy.ranking_fixture"
		}
		if _, err := st.pool.Exec(ctx, `INSERT INTO links
			(workspace_id,src_type,src_id,dst_type,dst_id,kind,created_at,created_by_event_id,legacy_created_by_event)
			VALUES ($1,'task',$2,'task',$3,$4,$5,$6,$7)`, workspace, srcID, dstID, kind, createdAt, eventID, legacyEvent); err != nil {
			t.Fatal(err)
		}
	}

	parents := []struct {
		id   string
		kind string
	}{
		{id: "ranking-parent-serves", kind: "serves"},
		{id: "ranking-parent-materializes", kind: "materializes"},
		{id: "ranking-parent-supports", kind: "supports"},
	}
	for index, parent := range parents {
		insertLink(rootID, parent.id, parent.kind, now.Add(time.Duration(index)*time.Second), lowEventID)
	}

	candidates := []struct {
		id        string
		kind      string
		createdAt time.Time
		eventID   any
		selected  bool
	}{
		{id: "ranking-depth2-serves", kind: "serves", createdAt: now.Add(10 * time.Second), eventID: highEventID, selected: true},
		{id: "ranking-depth2-earlier", kind: "materializes", createdAt: now.Add(20 * time.Second), eventID: highEventID, selected: true},
		// A materializes link without event provenance fails
		// LineageLink.Validate, so the walk never reaches this candidate and
		// the next valid candidate takes its slot (component-lineage).
		{id: "ranking-depth2-null-event", kind: "materializes", createdAt: now.Add(30 * time.Second)},
		{id: "ranking-depth2-low-event", kind: "materializes", createdAt: now.Add(30 * time.Second), eventID: lowEventID, selected: true},
		{id: "ranking-depth2-high-event", kind: "materializes", createdAt: now.Add(30 * time.Second), eventID: highEventID, selected: true},
		{id: "ranking-depth2-depends", kind: "depends_on", createdAt: now, eventID: lowEventID},
	}
	for _, candidate := range candidates {
		for _, parent := range parents {
			insertLink(parent.id, candidate.id, candidate.kind, candidate.createdAt, candidate.eventID)
		}
		insertLink(candidate.id, candidate.id+"-marker", "consulted", now.Add(time.Minute), highEventID)
	}

	// The root's own task.created projects blueprint -plans-> task, one more
	// depth-1 node ahead of every depth-2 candidate (component-lineage).
	const rootBlueprint = 1
	budget := core.LineageTraversalBudget{MaxDepth: 3, MaxNodes: 1 + rootBlueprint + len(parents) + 4, Workspace: workspace}
	links, err := st.ListLineageNeighborhood(ctx, []core.LineageNode{{Type: core.LineageTask, ID: rootID}}, budget)
	if err != nil {
		t.Fatal(err)
	}
	markers := make(map[string]bool)
	for _, link := range links {
		if link.Kind == "consulted" && link.SrcID != rootID {
			markers[link.SrcID] = true
		}
	}
	for _, candidate := range candidates {
		if markers[candidate.id] != candidate.selected {
			t.Fatalf("marker selection for %s = %v, want %v; markers=%v", candidate.id, markers[candidate.id], candidate.selected, markers)
		}
	}
	assertFetchedWalkMatchesFullWalk(t, st, ctx, []core.LineageNode{{Type: core.LineageTask, ID: rootID}}, links, budget)
}

// assertFetchedWalkMatchesFullWalk proves that the bounded neighborhood
// traverses exactly as every workspace link does (component-lineage).
func assertFetchedWalkMatchesFullWalk(t *testing.T, st *Store, ctx context.Context, roots []core.LineageNode, fetched []core.LineageLink, budget core.LineageTraversalBudget) {
	t.Helper()
	all, err := st.ListLineageLinks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want, err := core.TraverseLineage(all, roots, budget)
	if err != nil {
		t.Fatal(err)
	}
	got, err := core.TraverseLineage(fetched, roots, budget)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Nodes, want.Nodes) || !reflect.DeepEqual(got.Links, want.Links) || got.Omissions != want.Omissions ||
		got.OmittedNodes != want.OmittedNodes || !reflect.DeepEqual(got.ExhaustionReasons, want.ExhaustionReasons) {
		t.Fatalf("fetched walk differs from full walk\ngot  %+v\nwant %+v", got, want)
	}
}

// TestListLineageNeighborhoodBoundsRowsAgainstHub reads a requirement that
// serves 2,000 tasks. The returned rows stay within the fetch bound
// roots × (max(MaxNodes, MaxFanout) + 1) + MaxNodes × (MaxFanout + 1),
// whatever the hub's degree, and the fetched walk equals the full walk
// (component-lineage; req-260802-72fc68 REQ-2).
func TestListLineageNeighborhoodBoundsRowsAgainstHub(t *testing.T) {
	st, ctx, workspace := newPhase61IntegrationStore(t)
	defer st.Close()
	now := time.Now().UTC().Truncate(time.Microsecond)
	rootID := core.NewTaskID()
	if err := st.CreateTask(ctx, core.Task{ID: rootID, Workspace: workspace, Repo: "conveyor", BaseBranch: "main",
		Branch: "conveyor/task-" + rootID, State: core.TaskRunning, CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	var eventID int64
	if err := st.pool.QueryRow(ctx, `INSERT INTO events (workspace_id,task_id,kind,actor_id,actor_role,payload_json,at)
		VALUES ($1,$2,'lineage.hub_fixture','test','system','{}',$3) RETURNING id`, workspace, rootID, now).Scan(&eventID); err != nil {
		t.Fatal(err)
	}
	const hubDegree = 2000
	if _, err := st.pool.Exec(ctx, `INSERT INTO links (workspace_id,src_type,src_id,dst_type,dst_id,kind,created_at,created_by_event_id)
		SELECT $1,'requirement','req-hub','task','hub-task-'||lpad(g::text,4,'0'),'serves',$2::timestamptz + g * interval '1 millisecond',$3
		FROM generate_series(1,$4::int) g`, workspace, now, eventID, hubDegree); err != nil {
		t.Fatal(err)
	}
	if _, err := st.pool.Exec(ctx, `INSERT INTO links (workspace_id,src_type,src_id,dst_type,dst_id,kind,created_at,created_by_event_id)
		VALUES ($1,'requirement','req-hub','task',$2,'serves',$3,$4)`, workspace, rootID, now, eventID); err != nil {
		t.Fatal(err)
	}
	for _, root := range []core.LineageNode{{Type: core.LineageTask, ID: rootID}, {Type: core.LineageRequirement, ID: "req-hub"}} {
		budget := core.LineageTraversalBudget{MaxDepth: 5, MaxNodes: 32, MaxLinks: 128, Workspace: workspace}.Normalized()
		links, err := st.ListLineageNeighborhood(ctx, []core.LineageNode{root}, budget)
		if err != nil {
			t.Fatal(err)
		}
		bound := (max(budget.MaxNodes, budget.MaxFanout) + 1) + budget.MaxNodes*(budget.MaxFanout+1)
		if len(links) > bound || len(links) >= hubDegree {
			t.Fatalf("root %v fetched %d rows, bound %d against a %d-edge hub", root, len(links), bound, hubDegree)
		}
		assertFetchedWalkMatchesFullWalk(t, st, ctx, []core.LineageNode{root}, links, budget)
		graph, err := core.TraverseLineage(links, []core.LineageNode{root}, budget)
		if err != nil {
			t.Fatal(err)
		}
		if !graph.Truncated || len(graph.Nodes) > budget.MaxNodes {
			t.Fatalf("root %v hub walk=%+v", root, graph)
		}
	}
}

func TestPostgresLineageRebuildPreservesLiveShapedUnregenerableLinks(t *testing.T) {
	st, ctx, workspace := newPhase61IntegrationStore(t)
	defer st.Close()
	taskID := core.NewTaskID()
	if err := st.CreateTask(ctx, core.Task{ID: taskID, Workspace: workspace, Repo: "conveyor", BaseBranch: "main",
		Branch: "conveyor/task-" + taskID, State: core.TaskRunning, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	sibling := workspace + "-sibling"
	siblingCtx := store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), sibling)
	if _, err := st.BootstrapWorkspaceConfig(siblingCtx, &config.Config{Workspace: sibling, Repos: []config.Repo{{Name: "conveyor", Base: "main"}}}); err != nil {
		t.Fatal(err)
	}
	siblingID := core.NewTaskID()
	siblingTask := core.Task{ID: siblingID, Workspace: sibling, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-" + siblingID, State: core.TaskRunning, CreatedAt: time.Now().UTC()}
	if err := st.CreateTask(siblingCtx, siblingTask); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendEvent(siblingCtx, core.Event{TaskID: siblingTask.ID, Kind: "work_order.created", Payload: core.JSONPayload(map[string]any{"id": siblingTask.ID + "-implement-1"})}); err != nil {
		t.Fatal(err)
	}
	var siblingBefore int
	if err := st.pool.QueryRow(siblingCtx, `SELECT count(*) FROM links WHERE workspace_id=$1`, sibling).Scan(&siblingBefore); err != nil {
		t.Fatal(err)
	}
	for number := 1; number <= 53; number++ {
		var eventID int64
		if err := st.pool.QueryRow(ctx, `INSERT INTO events
			(workspace_id,task_id,kind,actor_id,actor_role,payload_json,at)
			VALUES ($1,$2,'pull_request.opened','legacy','system',$3,now()) RETURNING id`,
			workspace, taskID, core.JSONPayload(map[string]any{"number": number})).Scan(&eventID); err != nil {
			t.Fatal(err)
		}
		if _, err := st.pool.Exec(ctx, `INSERT INTO links
			(workspace_id,src_type,src_id,dst_type,dst_id,kind,created_by_event_id,created_at)
			VALUES ($1,'task',$2,'pull_request',$3,'submitted_as',$4,now())`, workspace, taskID, fmt.Sprint(number), eventID); err != nil {
			t.Fatal(err)
		}
	}
	request := core.LineageRebuildRequest{Reason: "live-shaped repair", RequestID: "postgres-preserve-53"}
	result, err := st.RebuildLineage(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	if result.PreservedUnregenerable != 53 || result.Unsupported != 53 || result.Projected == 53 {
		t.Fatalf("result=%+v", result)
	}
	var count int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM links WHERE workspace_id=$1 AND kind='submitted_as' AND dst_id !~ '#'`, workspace).Scan(&count); err != nil || count != 53 {
		t.Fatalf("preserved count=%d err=%v", count, err)
	}
	if repeated, err := st.RebuildLineage(ctx, request); err != nil || repeated != result {
		t.Fatalf("idempotent result=%+v err=%v want=%+v", repeated, err, result)
	}
	var siblingAfter int
	if err := st.pool.QueryRow(siblingCtx, `SELECT count(*) FROM links WHERE workspace_id=$1`, sibling).Scan(&siblingAfter); err != nil || siblingAfter != siblingBefore || siblingAfter == 0 {
		t.Fatalf("populated sibling before=%d after=%d err=%v", siblingBefore, siblingAfter, err)
	}
}

func TestPostgresLineageRebuildClassifiesRegeneratedLegacyKeyOnlyAsProjected(t *testing.T) {
	st, ctx, workspace := newPhase61IntegrationStore(t)
	defer st.Close()
	taskID := core.NewTaskID()
	if err := st.CreateTask(ctx, core.Task{ID: taskID, Workspace: workspace, Repo: "conveyor", BaseBranch: "main",
		Branch: "conveyor/task-" + taskID, State: core.TaskRunning, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendEvent(ctx, core.Event{TaskID: taskID, Kind: "work_order.created", Payload: core.JSONPayload(map[string]any{"id": "overlap-order"})}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.pool.Exec(ctx, `UPDATE links SET created_by_event_id=NULL,legacy_created_by_event='legacy.dispatch'
		WHERE workspace_id=$1 AND src_id=$2 AND dst_id='overlap-order' AND kind='dispatches'`, workspace, taskID); err != nil {
		t.Fatal(err)
	}
	result, err := st.RebuildLineage(ctx, core.LineageRebuildRequest{Reason: "overlap classification", RequestID: core.NewTaskID()})
	if err != nil {
		t.Fatal(err)
	}
	// The regenerated dispatches key and the task's plans edge are projected.
	if result.Projected != 2 || result.Existing != 0 || result.PreservedUnregenerable != 0 {
		t.Fatalf("overlapping legacy key was double-classified: %+v", result)
	}
}

func TestLineageRebuildCrossStoreParityIntegration(t *testing.T) {
	pg, ctx, workspace := newPhase61IntegrationStore(t)
	defer pg.Close()
	memory := store.NewMemoryWithConfig(&config.Config{Workspace: workspace, Repos: []config.Repo{{Name: "conveyor", Base: "main"}}})
	taskID := core.NewTaskID()
	task := core.Task{ID: taskID, Workspace: workspace, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-" + taskID, State: core.TaskRunning, CreatedAt: time.Now().UTC()}
	stores := []store.Store{pg, memory}
	for _, st := range stores {
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
		for _, event := range []core.Event{
			{TaskID: task.ID, Kind: "work_order.created", Payload: core.JSONPayload(map[string]any{"id": task.ID + "-implement-1"})},
			{TaskID: task.ID, Kind: "work_order.created", Payload: core.JSONPayload(map[string]any{"id": task.ID + "-implement-1"})},
			{TaskID: task.ID, Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"repository": "acme/conveyor", "number": 7, "base_sha": "base", "head_sha": "head"})},
			{TaskID: task.ID, Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]any{"number": 8})},
			// The ordinary projector can derive this historical predecessor, but
			// rebuild cannot prove it from durable requirement versions and must
			// preserve the live edge instead of dropping it.
			{TaskID: task.ID, Kind: "requirement.version_confirmed", Payload: core.JSONPayload(map[string]any{"requirement_id": "historical", "version": 2})},
		} {
			if err := st.AppendEvent(ctx, event); err != nil {
				t.Fatal(err)
			}
		}
	}
	request := core.LineageRebuildRequest{Reason: "cross-store parity", RequestID: "cross-store-1"}
	results := make([]core.LineageRebuildResult, 0, 2)
	snapshots := make([][]string, 0, 2)
	for _, st := range stores {
		result, err := st.RebuildLineage(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		repeated, err := st.RebuildLineage(ctx, request)
		if err != nil || repeated != result {
			t.Fatalf("idempotent result=%+v repeated=%+v err=%v", result, repeated, err)
		}
		if result.PreservedUnregenerable != 1 || result.Unsupported != 1 || result.Ambiguous != 1 {
			t.Fatalf("rebuild classification=%+v, want preserved=1 unsupported=1 ambiguous=1", result)
		}
		links, err := st.ListLineageLinks(ctx)
		if err != nil {
			t.Fatal(err)
		}
		keys := make([]string, 0, len(links))
		for _, link := range links {
			keys = append(keys, fmt.Sprintf("%s:%s:%s:%s:%s", link.SrcType, link.SrcID, link.Kind, link.DstType, link.DstID))
		}
		sort.Strings(keys)
		results, snapshots = append(results, result), append(snapshots, keys)
	}
	if results[0] != results[1] || fmt.Sprint(snapshots[0]) != fmt.Sprint(snapshots[1]) {
		t.Fatalf("postgres result=%+v links=%v; memory result=%+v links=%v", results[0], snapshots[0], results[1], snapshots[1])
	}
}

func postgresConformanceLegacySeed(st *Store, ctx context.Context, workspace string) func(*testing.T, string) (int, func(*testing.T)) {
	return func(t *testing.T, taskID string) (int, func(*testing.T)) {
		session, err := st.CreatePlanningSession(ctx, core.PlanningSession{ID: "session-" + core.NewTaskID(), Title: "Migrated context"})
		if err != nil {
			t.Fatal(err)
		}
		requirementID := "req-" + core.NewTaskID()
		_, _, err = st.CreateRequirement(ctx, core.Requirement{ID: requirementID, Title: "Migrated requirement"}, core.RequirementVersion{
			Content: "# Migrated context", Origin: core.RequirementOriginChat, OriginSessionID: session.ID,
			Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Preserve migrated context."}},
		})
		if err != nil {
			t.Fatal(err)
		}
		artifact, err := st.CreateArtifact(ctx, core.Artifact{Name: "migrated.txt", ContentType: "text/plain", Role: core.ArtifactRoleTaskContext, RequirementID: requirementID}, []byte("migrated context"))
		if err != nil {
			t.Fatal(err)
		}
		var eventID int64
		if err = st.pool.QueryRow(ctx, `SELECT min(id) FROM events WHERE workspace_id=$1 AND task_id=$2`, workspace, taskID).Scan(&eventID); err != nil {
			t.Fatal(err)
		}
		if _, err = st.pool.Exec(ctx, `INSERT INTO links (workspace_id,src_type,src_id,dst_type,dst_id,kind,legacy_created_by_event)
					VALUES ($1,'requirement',$2,'task',$3,'historical_feature_assignment','feature.migrated')`, workspace, requirementID, taskID); err != nil {
			t.Fatal(err)
		}
		if _, err = st.pool.Exec(ctx, `INSERT INTO links (workspace_id,src_type,src_id,dst_type,dst_id,kind,created_by_event_id)
					VALUES ($1,'task',$2,'task',$3,'legacy_event_note',$4)`, workspace, taskID, taskID+"-note", eventID); err != nil {
			t.Fatal(err)
		}
		assert := func(t *testing.T) {
			root := core.LineageNode{Type: core.LineageTask, ID: taskID}
			budget := core.LineageTraversalBudget{MaxDepth: config.DefaultLineageContextDepth, MaxNodes: config.DefaultLineageContextNodes, Workspace: workspace}
			links, err := st.ListLineageNeighborhood(ctx, []core.LineageNode{root}, budget)
			if err != nil {
				t.Fatal(err)
			}
			graph, err := core.TraverseLineage(links, []core.LineageNode{root}, budget)
			if err != nil {
				t.Fatal(err)
			}
			artifacts, err := st.ListArtifactsForLineage(ctx, graph.Nodes)
			if err != nil {
				t.Fatal(err)
			}
			selection, err := core.SelectContextArtifacts(links, []core.LineageNode{root}, artifacts, core.ContextArtifactSelectionOptions{Workspace: workspace, LocalTaskID: taskID})
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, selected := range selection.Artifacts {
				found = found || selected.ID == artifact.ID
			}
			if !found {
				t.Fatalf("migrated artifact absent from selection: %+v", selection)
			}
			links, err = st.ListLineageLinks(ctx)
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			for _, link := range links {
				if link.Kind == "historical_feature_assignment" || link.Kind == "legacy_event_note" {
					count++
				}
			}
			if count != 2 {
				t.Fatalf("retained legacy links=%d", count)
			}
		}
		return 2, assert
	}
}

func TestLineageRebuildRepairsHistoricalRequirementSupersession(t *testing.T) {
	st, ctx, workspace := newPhase61IntegrationStore(t)
	defer st.Close()
	requirementID := "req-" + core.NewTaskID()
	// Seed the durable state and immutable event payloads exactly as they
	// existed before supersedes_version was recorded by the writer.
	if _, err := st.pool.Exec(ctx, `INSERT INTO requirements
		(workspace_id,id,slug,title,current_version) VALUES ($1,$2,$2,'Historical supersession',NULL)`, workspace, requirementID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.pool.Exec(ctx, `INSERT INTO requirement_versions
		(workspace_id,requirement_id,version,content,origin,confirmed,confirmed_by,confirmed_at)
		VALUES ($1,$2,1,'confirmed v1','feature_migration',true,'legacy',now()-interval '2 minutes'),
		       ($1,$2,2,'abandoned v2','feature_migration',false,'',NULL),
		       ($1,$2,3,'confirmed v3','feature_migration',true,'legacy',now()-interval '1 minute')`, workspace, requirementID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.pool.Exec(ctx, `UPDATE requirements SET current_version=3 WHERE workspace_id=$1 AND id=$2`, workspace, requirementID); err != nil {
		t.Fatal(err)
	}
	for _, version := range []int{1, 3} {
		if _, err := st.pool.Exec(ctx, `INSERT INTO events
			(workspace_id,kind,actor_id,actor_role,payload_json,at)
			VALUES ($1,'requirement.version_confirmed','legacy','system',$2,now())`, workspace,
			core.JSONPayload(map[string]any{"workspace_id": workspace, "requirement_id": requirementID, "version": version})); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.RebuildLineage(ctx, core.LineageRebuildRequest{Reason: "repair historical requirement lineage", RequestID: core.NewTaskID()}); err != nil {
		t.Fatal(err)
	}
	wantSrc := core.RequirementVersionLineageID(requirementID, 3)
	wantDst := core.RequirementVersionLineageID(requirementID, 1)
	badDst := core.RequirementVersionLineageID(requirementID, 2)
	links, err := st.ListLineageLinks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, link := range links {
		if link.Kind != "supersedes" || link.SrcID != wantSrc {
			continue
		}
		if link.DstID == badDst {
			t.Fatalf("historical rebuild linked abandoned draft: %+v", link)
		}
		if link.DstID == wantDst {
			return
		}
	}
	t.Fatalf("historical supersession %s -> %s missing: %+v", wantSrc, wantDst, links)
}

func TestLineageProjectionRebuildIntegration(t *testing.T) {
	st, ctx, workspace := newPhase61IntegrationStore(t)
	defer st.Close()
	suffix := core.NewTaskID()
	now := time.Now().UTC()
	parent := phase61Task(workspace, "lineage-parent-"+suffix, core.TaskRunning, "")
	dependency := phase61Task(workspace, "lineage-dependency-"+suffix, core.TaskRunning, "")
	parent.CreatedAt, dependency.CreatedAt = now, now
	for _, task := range []core.Task{parent, dependency} {
		if err := st.CreateTask(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	spec, err := st.CreateSpecVersion(ctx, core.SpecVersion{
		TaskID: parent.ID, Content: "lineage parent",
		Acceptance: core.JSONPayload([]any{}), Decomposition: core.JSONPayload([]any{}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if restored, ok, getErr := st.GetSpecVersion(ctx, parent.ID, spec.Version); getErr != nil || !ok || restored.Content != spec.Content {
		t.Fatalf("exact spec=%+v ok=%t err=%v", restored, ok, getErr)
	}
	child := phase61Task(workspace, "lineage-child-"+suffix, core.TaskRunning, parent.ID)
	child.OriginSpecVersion, child.OriginSubID, child.CreatedAt = spec.Version, "SUB-1", now
	if err := st.CreateTaskWithDependencies(ctx, child, []string{dependency.ID}); err != nil {
		t.Fatal(err)
	}
	links, err := st.ListLineageLinks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"materializes": false, "depends_on": false, "versions": false}
	for _, link := range links {
		if link.DstID == child.ID || link.SrcID == child.ID || link.SrcID == parent.ID {
			want[link.Kind] = true
		}
	}
	if !want["materializes"] || !want["depends_on"] || !want["versions"] {
		t.Fatalf("missing child lineage: %+v", links)
	}
	if _, err = st.pool.Exec(ctx, `DELETE FROM links WHERE workspace_id=$1`, workspace); err != nil {
		t.Fatal(err)
	}
	if _, err = st.pool.Exec(ctx, `INSERT INTO links
		(workspace_id,src_type,src_id,dst_type,dst_id,kind,legacy_created_by_event)
		VALUES ($1,'requirement','legacy-requirement','task',$2,'historical_feature_assignment','feature.migrated')`, workspace, child.ID); err != nil {
		t.Fatal(err)
	}
	if result, rebuildErr := st.RebuildLineage(ctx, core.LineageRebuildRequest{Reason: "test", RequestID: "postgres-1"}); rebuildErr != nil || result.Projected < 3 {
		t.Fatalf("rebuild result=%+v err=%v", result, rebuildErr)
	} else if result.Existing != 1 {
		t.Fatalf("rebuild did not report preserved legacy link: %+v", result)
	}
	var preserved int
	if err = st.pool.QueryRow(ctx, `SELECT count(*) FROM links WHERE workspace_id=$1 AND kind='historical_feature_assignment'`, workspace).Scan(&preserved); err != nil || preserved != 1 {
		t.Fatalf("legacy link preserved=%d err=%v", preserved, err)
	}
	links, err = st.ListLineageLinks(ctx)
	if err != nil || len(links) < 3 {
		t.Fatalf("rebuilt links=%+v err=%v", links, err)
	}
}
