package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/store/storetest"
	"github.com/kidus-tiliksew/conveyor/internal/testimage"
)

// relatedLedger is the task whose ledger carries the fixtures' link events.
// The projector reads an event's payload, so one ledger can record any link.
const relatedLedger = "task-ledger"

// relatedStoreCall is one store call of a related read.
type relatedStoreCall struct {
	name  string
	nodes []core.LineageNode
	links int
}

// relatedSpyStore records the four lineage reads the related read may use,
// fails the call numbered failAt, and refuses the reads it must not use.
type relatedSpyStore struct {
	store.Store
	t      *testing.T
	calls  []relatedStoreCall
	failAt int
}

var errRelatedStore = errors.New("related store failure")

func (s *relatedSpyStore) record(name string, nodes []core.LineageNode) error {
	s.calls = append(s.calls, relatedStoreCall{name: name, nodes: slices.Clone(nodes)})
	if len(nodes) == 0 {
		s.t.Errorf("store call %s has nothing to start from", name)
	}
	if s.failAt == len(s.calls) {
		return errRelatedStore
	}
	return nil
}

// relatedReadName names one kind-link read by its direction, kind, and type.
func relatedReadName(inbound bool, kind string, far core.LineageNodeType) string {
	if inbound {
		return "in " + kind + " " + string(far)
	}
	return "out " + kind + " " + string(far)
}

func (s *relatedSpyStore) ListLineageKindLinks(ctx context.Context, query core.LineageKindLinkQuery) ([]core.LineageLink, error) {
	if !query.Newest {
		s.t.Errorf("read %+v does not select the newest links", query)
	}
	if err := s.record(relatedReadName(query.Inbound, query.Kind, query.FarType), query.Nodes); err != nil {
		return nil, err
	}
	links, err := s.Store.ListLineageKindLinks(ctx, query)
	s.calls[len(s.calls)-1].links = len(links)
	return links, err
}

func (s *relatedSpyStore) ListLineageNodeStatuses(ctx context.Context, nodes []core.LineageNode) (map[core.LineageNode]core.LineageNodeStatus, error) {
	if err := s.record("statuses", nodes); err != nil {
		return nil, err
	}
	return s.Store.ListLineageNodeStatuses(ctx, nodes)
}

func (s *relatedSpyStore) ListLineageNodeRecords(ctx context.Context, nodes []core.LineageNode) (map[core.LineageNode]store.LineageNodeRecord, error) {
	if err := s.record("records", nodes); err != nil {
		return nil, err
	}
	return s.Store.ListLineageNodeRecords(ctx, nodes)
}

func (s *relatedSpyStore) ListArtifactsForLineage(ctx context.Context, nodes []core.LineageNode) ([]core.Artifact, error) {
	if err := s.record("artifacts", nodes); err != nil {
		return nil, err
	}
	return s.Store.ListArtifactsForLineage(ctx, nodes)
}

func (s *relatedSpyStore) refuse(method string) { s.t.Errorf("the related read called %s", method) }

func (s *relatedSpyStore) GetRequirementVersion(ctx context.Context, id string, version int) (core.RequirementVersion, error) {
	s.refuse("GetRequirementVersion")
	return s.Store.GetRequirementVersion(ctx, id, version)
}

func (s *relatedSpyStore) GetSystemDesignVersion(ctx context.Context, id string, version int) (core.SystemDesignVersion, error) {
	s.refuse("GetSystemDesignVersion")
	return s.Store.GetSystemDesignVersion(ctx, id, version)
}

func (s *relatedSpyStore) ListLineageNeighborhood(ctx context.Context, roots []core.LineageNode, budget core.LineageTraversalBudget) ([]core.LineageLink, error) {
	s.refuse("ListLineageNeighborhood")
	return s.Store.ListLineageNeighborhood(ctx, roots, budget)
}

func (s *relatedSpyStore) callNames() []string {
	names := make([]string, 0, len(s.calls))
	for _, call := range s.calls {
		names = append(names, call.name)
	}
	return names
}

type relatedFixture struct {
	t       *testing.T
	ctx     context.Context
	store   store.Store
	spy     *relatedSpyStore
	server  *Server
	handler http.Handler
}

func newRelatedFixture(t *testing.T) *relatedFixture {
	t.Helper()
	f := &relatedFixture{t: t, ctx: store.WithWorkspace(store.WithActor(t.Context(), store.Actor{ID: "operator-lineage-related", Role: core.ActorHuman}), "demo"), store: store.NewMemory()}
	f.spy = &relatedSpyStore{Store: f.store, t: t}
	f.server = NewServer(f.spy)
	f.server.Workspace = "demo"
	f.handler = f.server.Handler()
	f.task(relatedLedger, core.TaskRunning)
	return f
}

func (f *relatedFixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *relatedFixture) task(id string, state core.TaskState) {
	f.t.Helper()
	f.must(f.store.CreateTask(f.ctx, core.Task{ID: id, Workspace: "demo", Title: "Title " + id, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-" + id, State: state, CreatedAt: time.Now().UTC()}))
}

// event appends one event to a task's ledger, and the store projects it.
func (f *relatedFixture) event(taskID, kind string, payload map[string]any) {
	f.t.Helper()
	f.must(f.store.AppendEvent(f.ctx, core.Event{TaskID: taskID, Kind: kind, Payload: core.JSONPayload(payload)}))
}

func (f *relatedFixture) depends(taskID, dependencyID string) {
	f.t.Helper()
	f.event(relatedLedger, "task.dependency_added", map[string]any{"task_id": taskID, "depends_on_task_id": dependencyID})
}

// serve attaches a requirement to a task. Version zero records no version.
func (f *relatedFixture) serve(taskID, requirementID string, version int) {
	f.t.Helper()
	payload := map[string]any{"id": requirementID}
	if version > 0 {
		payload["version"] = version
	}
	f.event(taskID, store.TaskContextRequirementAdded, payload)
}

func (f *relatedFixture) govern(taskID, designID string, version int) {
	f.t.Helper()
	f.event(taskID, store.TaskContextDesignAdded, map[string]any{"id": designID, "version": version})
}

// cite records that one confirmed document version names decisions.
func (f *relatedFixture) cite(documentType core.LineageNodeType, id string, version int, decisions ...string) {
	f.t.Helper()
	payload := map[string]any{"version": version, "supersedes_version": 0, "cited_decision_ids": decisions}
	if documentType == core.LineageRequirement {
		payload["requirement_id"] = id
		f.event(relatedLedger, "requirement.version_confirmed", payload)
		return
	}
	payload["document_id"] = id
	f.event(relatedLedger, "system_design.version_confirmed", payload)
}

// requirement creates a requirement and confirms the given count of versions
// through the store's writers. Zero leaves only a proposed version.
func (f *relatedFixture) requirement(id string, confirmed int) {
	f.t.Helper()
	statements := []core.RequirementStatement{{ID: "REQ-1", Statement: "Relate records."}}
	_, _, err := f.store.CreateRequirement(f.ctx, core.Requirement{ID: id, Title: "Title " + id}, core.RequirementVersion{Content: "# Title " + id, Origin: core.RequirementOriginOperator, Statements: statements})
	f.must(err)
	for version := 1; version <= confirmed; version++ {
		if version > 1 {
			_, err = f.store.ProposeRequirementVersion(f.ctx, core.RequirementVersion{RequirementID: id, Content: fmt.Sprintf("# Title %s\n\nRevision %d.", id, version), Origin: core.RequirementOriginOperator, Statements: statements})
			f.must(err)
		}
		_, _, err = f.store.ConfirmRequirementVersion(f.ctx, id, version)
		f.must(err)
	}
}

// design creates a System Design and confirms one version per glob list.
func (f *relatedFixture) design(id string, globs ...[]string) {
	f.t.Helper()
	content := func(version int) string {
		body := fmt.Sprintf("# Title %s\n\nRevision %d.\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n", id, version)
		for _, glob := range globs[version-1] {
			body += "    - " + glob + "\n"
		}
		return body + "```"
	}
	_, _, err := f.store.CreateSystemDesign(f.ctx, core.SystemDesign{ID: id, Title: "Title " + id, Category: "Architecture"}, core.SystemDesignVersion{Content: content(1), Origin: core.SystemDesignOriginOperator})
	f.must(err)
	for version := 1; version <= len(globs); version++ {
		if version > 1 {
			_, err = f.store.ProposeSystemDesignVersion(f.ctx, core.SystemDesignVersion{DocumentID: id, Content: content(version), Origin: core.SystemDesignOriginOperator})
			f.must(err)
		}
		_, _, err = f.store.ConfirmSystemDesignVersion(f.ctx, id, version, version-1)
		f.must(err)
	}
}

func (f *relatedFixture) decision(supersedes string) string {
	f.t.Helper()
	decision, err := f.store.ProposeDecision(f.ctx, core.Decision{Statement: "Statement.", Context: "Related reads.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator, Supersedes: supersedes})
	f.must(err)
	_, err = f.store.ConfirmDecision(f.ctx, decision.ID)
	f.must(err)
	return decision.ID
}

func (f *relatedFixture) session(id string) {
	f.t.Helper()
	_, err := f.store.CreatePlanningSession(f.ctx, core.PlanningSession{ID: id, Title: "Title " + id, Goal: core.PlanningGoalSystemDesign})
	f.must(err)
}

// bundle creates a bundle row and the link from the session that produced it.
func (f *relatedFixture) bundle(id, sessionID string) {
	f.t.Helper()
	f.requirement("req-of-"+id, 0)
	_, err := f.store.CreatePlanningBundle(f.ctx, core.PlanningBundle{ID: id, SessionID: sessionID, Title: "Title " + id,
		Documents: []core.PlanningBundleDocument{{Kind: core.PlanningBundleRequirement, ID: "req-of-" + id, Version: 1}},
		Tasks:     []core.PlanningBundleTask{{MemberID: "one", Title: "One", Body: "Fixture", Repo: "conveyor"}}})
	f.must(err)
	f.produced(id, sessionID)
}

func (f *relatedFixture) produced(bundleID, sessionID string) {
	f.t.Helper()
	f.event(relatedLedger, "planning_session.finalized", map[string]any{"session_id": sessionID, "produced_bundle_id": bundleID})
}

// propose records that a bundle proposes one document or decision.
func (f *relatedFixture) propose(bundleID string, kind core.PlanningBundleDocumentKind, id string, version int) {
	f.t.Helper()
	f.event(relatedLedger, store.PlanningBundleFinalized, map[string]any{"bundle_id": bundleID, "documents": []map[string]any{{"kind": kind, "id": id, "version": version}}})
}

func (f *relatedFixture) order(taskID, id string, stage core.Stage) {
	f.t.Helper()
	f.must(f.store.CreateJob(f.ctx, core.Job{ID: id, TaskID: taskID, Stage: stage, State: core.JobPending}))
	f.must(storetest.CreateWorkOrder(f.ctx, f.store, core.WorkOrder{ID: id, TaskID: taskID, JobID: id, Stage: stage, State: core.WorkOrderQueued, CreatedAt: time.Now().UTC()}))
	f.event(taskID, "work_order.created", map[string]any{"id": id})
}

func (f *relatedFixture) review(taskID, orderID, verdict string, round, seat int, evidence, cited, superseded []string) {
	f.t.Helper()
	f.event(taskID, "review.completed", map[string]any{"review_work_order_id": orderID, "verdict": verdict, "review_round": round, "review_seat": seat, "evidence_ids": evidence,
		"governance_assessment": map[string]any{"cited_ids": cited, "superseded_ids": superseded}})
}

func (f *relatedFixture) evidence(taskID, name string) string {
	f.t.Helper()
	artifact, err := f.store.CreateArtifact(f.ctx, core.Artifact{Name: name, ContentType: "image/png", Role: core.ArtifactRoleVerificationEvidence, TaskID: taskID}, testimage.PNG(name))
	f.must(err)
	return artifact.ID
}

func (f *relatedFixture) get(path string) *httptest.ResponseRecorder {
	f.t.Helper()
	f.spy.calls = nil
	response := httptest.NewRecorder()
	f.handler.ServeHTTP(response, authenticatedMemoryRead(f.server, httptest.NewRequest(http.MethodGet, "/v1/lineage/"+path, nil)))
	return response
}

// Wire types name every field of the response contract, and decoding refuses
// any other field.
type relatedWireNode struct {
	Type   string         `json:"type"`
	ID     string         `json:"id"`
	Label  string         `json:"label"`
	Status map[string]any `json:"status"`
}

type relatedWireItem struct {
	Node     relatedWireNode   `json:"node"`
	LinkedAt string            `json:"linked_at"`
	Version  int               `json:"version"`
	Through  []relatedWireNode `json:"through"`
	Owner    *relatedWireNode  `json:"owner"`
	Stage    string            `json:"stage"`
	Verdict  map[string]any    `json:"verdict"`
}

type relatedWireGroup struct {
	Relation    string            `json:"relation"`
	Through     *relatedWireNode  `json:"through"`
	Total       int               `json:"total"`
	TotalCapped *bool             `json:"total_capped"`
	Items       []relatedWireItem `json:"items"`
}

type relatedWireView struct {
	Root   relatedWireNode    `json:"root"`
	Limit  int                `json:"limit"`
	Groups []relatedWireGroup `json:"groups"`
}

func (f *relatedFixture) read(path string) relatedWireView {
	f.t.Helper()
	response := f.get(path)
	if response.Code != http.StatusOK || !strings.HasPrefix(response.Header().Get("Content-Type"), "application/json") {
		f.t.Fatalf("GET %s status=%d type=%s body=%s", path, response.Code, response.Header().Get("Content-Type"), response.Body)
	}
	if strings.Contains(response.Body.String(), "null") {
		f.t.Fatalf("GET %s carries a null: %s", path, response.Body)
	}
	decoder := json.NewDecoder(response.Body)
	decoder.DisallowUnknownFields()
	var view relatedWireView
	f.must(decoder.Decode(&view))
	if view.Groups == nil {
		f.t.Fatalf("GET %s has no groups array", path)
	}
	for _, group := range view.Groups {
		if group.TotalCapped == nil || len(group.Items) == 0 || len(group.Items) > view.Limit || group.Total < len(group.Items) {
			f.t.Fatalf("GET %s group=%+v limit=%d", path, group, view.Limit)
		}
	}
	return view
}

// relatedSummary renders a view as one line per group and one per item, so a
// test states order, counts, and every optional field at once.
func relatedSummary(view relatedWireView) []string {
	name := func(node relatedWireNode) string { return node.Type + ":" + node.ID }
	status := func(values map[string]any) string {
		var parts []string
		for _, key := range []string{"state", "current_version", "archived", "outcome", "review_round", "review_seat"} {
			if value, ok := values[key]; ok {
				parts = append(parts, fmt.Sprint(value))
			}
		}
		return strings.Join(parts, "/")
	}
	lines := []string{}
	for _, group := range view.Groups {
		line := fmt.Sprintf("%s %d", group.Relation, group.Total)
		if *group.TotalCapped {
			line += "+"
		}
		if group.Through != nil {
			line += " through " + name(*group.Through)
		}
		lines = append(lines, line)
		for _, item := range group.Items {
			line := "  " + name(item.Node)
			if item.Version > 0 {
				line += fmt.Sprintf(" v%d", item.Version)
			}
			if item.Node.Status != nil {
				line += " is " + status(item.Node.Status)
			}
			for _, through := range item.Through {
				line += " through " + name(through)
			}
			if item.Owner != nil {
				line += " owner " + name(*item.Owner)
			}
			if item.Stage != "" {
				line += " stage " + item.Stage
			}
			if item.Verdict != nil {
				line += " verdict " + status(item.Verdict)
			}
			lines = append(lines, line)
		}
	}
	return lines
}

func (f *relatedFixture) want(path string, want ...string) relatedWireView {
	f.t.Helper()
	view := f.read(path)
	if got := relatedSummary(view); !slices.Equal(got, want) {
		f.t.Fatalf("GET %s\n%s\nwant\n%s", path, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	return view
}

// group returns the one group of a relation, or nil when it is absent.
func (view relatedWireView) group(relation string) *relatedWireGroup {
	for index := range view.Groups {
		if view.Groups[index].Relation == relation {
			return &view.Groups[index]
		}
	}
	return nil
}

func (group *relatedWireGroup) ids() []string {
	ids := []string{}
	if group != nil {
		for _, item := range group.Items {
			ids = append(ids, item.Node.ID)
		}
	}
	return ids
}

// relatedPopulated holds one root of each type with every relation and arm of
// the table populated, and more records than the fixtures list when spare is
// above zero.
type relatedPopulated struct {
	*relatedFixture
	cited, replaced, successor, pending string
	shot                                string
}

// newRelatedPopulated records each relation once. Spare adds that many more
// links to the kinds a history grows by, below the relations it already has.
func newRelatedPopulated(t *testing.T, spare int) relatedPopulated {
	t.Helper()
	f := relatedPopulated{relatedFixture: newRelatedFixture(t)}
	old := core.TaskMerged
	for index := range spare {
		id := fmt.Sprintf("spare-%03d", index)
		f.task(id, old)
		f.depends("task-root", id)
	}
	f.requirement("req-a", 2)
	f.design("design-a", []string{"old/**"}, []string{"new/**"})
	f.replaced = f.decision("")
	f.cited = f.decision(f.replaced)
	f.successor = f.decision(f.cited)
	f.pending = f.decision("")
	f.session("session-a")
	f.bundle("bundle-a", "session-a")
	for _, id := range []string{"task-root", "task-before", "task-after", "task-dep", "task-user", "task-sibling", "task-author", "task-parent"} {
		f.task(id, old)
	}
	for index := range spare {
		id := fmt.Sprintf("spare-%03d", index)
		f.serve(id, "req-a", 1)
		f.govern(id, "design-a", 1)
		f.event("task-root", "spec.version_created", map[string]any{"version": index + 1})
		f.event("task-root", "work_order.created", map[string]any{"id": id})
		f.review("task-root", id, "approve", 1, 1, nil, []string{f.cited}, nil)
	}

	// A new order moves the task's design pin to the current version, so the
	// orders come before the pin this fixture records.
	f.order("task-root", "order-implement", core.StageImplement)
	f.order("task-root", "order-review", core.StageReview)
	f.depends("task-root", "task-dep")
	f.depends("task-user", "task-root")
	f.event("task-root", "task.started_over", map[string]any{"successor_id": "task-after"})
	f.event("task-before", "task.started_over", map[string]any{"successor_id": "task-root"})
	f.serve("task-root", "req-a", 1)
	f.serve("task-sibling", "req-a", 2)
	f.govern("task-root", "design-a", 1)
	f.govern("task-sibling", "design-a", 2)
	f.event("task-root", "pull_request.opened", map[string]any{"repository": "conveyor", "number": 7, "base_sha": "b", "head_sha": "h"})
	f.event("task-root", "merge.confirmed", map[string]any{"repository": "conveyor", "base_sha": "b", "head_sha": "m"})
	f.event("task-root", "spec.version_created", map[string]any{"version": spare + 1})
	f.event("task-root", "requirement.serves_confirmed", map[string]any{"requirement_id": "req-a"})
	f.shot = f.evidence("task-root", "screen.png")
	f.review("task-root", "order-review", "approve", 1, 2, []string{f.shot}, []string{f.cited}, []string{f.replaced})
	f.event(relatedLedger, store.PlanningBundleApproved, map[string]any{"bundle_id": "bundle-a", "created_task_ids": []string{"task-root"}})
	f.event("task-root", "task.created", map[string]any{"parent_task_id": "task-parent", "origin_spec_version": 3})
	f.cite(core.LineageRequirement, "req-a", 1, f.cited)
	f.cite(core.LineageSystemDesign, "design-a", 1, f.cited, f.replaced)
	f.cite(core.LineageRequirement, "req-a", 2, f.cited)
	f.cite(core.LineageSystemDesign, "design-a", 2, f.cited)
	_, _, err := f.store.CreateReferenceDocument(f.ctx, core.ReferenceDocument{ID: "ref-a", Name: "Title ref-a"}, core.ReferenceDocumentVersion{Content: "# Source"})
	f.must(err)
	f.event(relatedLedger, "requirement.version_confirmed", map[string]any{"requirement_id": "req-a", "version": 2, "supersedes_version": 1, "derived_document_id": "ref-a", "derived_document_version": 1})
	f.event(relatedLedger, "requirement.version_confirmed", map[string]any{"requirement_id": "req-a", "version": 1, "supersedes_version": 0, "derived_document_id": "ref-old", "derived_document_version": 1})
	f.event(relatedLedger, "planning_session.finalized", map[string]any{"session_id": "session-a", "produced_requirement_id": "req-a", "produced_system_design_id": "design-a"})
	f.propose("bundle-old", core.PlanningBundleRequirement, "req-a", 1)
	f.propose("bundle-a", core.PlanningBundleRequirement, "req-a", 2)
	f.session("session-author")
	f.event(relatedLedger, "system_design.version_confirmed", map[string]any{"document_id": "design-a", "version": 1, "origin_task_id": "task-dep"})
	f.event(relatedLedger, "system_design.version_confirmed", map[string]any{"document_id": "design-a", "version": 2, "origin_task_id": "task-author", "origin_session_id": "session-author"})
	f.propose("bundle-old", core.PlanningBundleSystemDesign, "design-a", 1)
	f.propose("bundle-a", core.PlanningBundleSystemDesign, "design-a", 2)
	f.event(relatedLedger, "decision.proposed", map[string]any{"decision_id": f.cited, "origin_task_id": "task-author"})
	f.event(relatedLedger, "decision.proposed", map[string]any{"decision_id": f.cited, "origin_session_id": "session-author"})
	f.propose("bundle-a", core.PlanningBundleDecision, f.cited, 0)
	f.review("task-root", "order-implement", "", 0, 0, nil, nil, []string{f.cited})

	// Neither this link nor the submitted range above forms a group
	// (component-lineage invariant 45).
	f.event("task-root", "system_design.consulted", map[string]any{"document_id": "design-a", "version": 2, "delivery_task_id": "task-root"})
	// A merge judgment link is walked and forms no group either.
	f.event(relatedLedger, "system_design.merge_judged", map[string]any{"document_id": "design-a", "version": 2, "delivery_task_id": "task-root"})
	return f
}

func TestLineageRelatedRelations(t *testing.T) {
	f := newRelatedPopulated(t, 0)
	populated := map[string]bool{}
	read := func(t *testing.T, path string, want ...string) {
		t.Helper()
		f.t = t
		root, _, _ := strings.Cut(path, "/")
		f.want(path, want...)
		for _, call := range f.spy.calls {
			if call.links > 0 {
				populated[root+" "+call.name] = true
			}
		}
	}
	// The link is there to be grouped: a walk of the backing store returns it.
	t.Run("a walk returns the merge judgment link", func(t *testing.T) {
		request := httptest.NewRequest(http.MethodGet, "/v1/lineage/task/task-root?workspace_id=demo&direction=out&kind=merge_judged", nil)
		server := NewServer(f.store)
		server.Workspace = "demo"
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, authenticatedMemoryRead(server, request))
		var graph core.LineageTraversal
		if err := json.Unmarshal(response.Body.Bytes(), &graph); err != nil || response.Code != http.StatusOK {
			t.Fatalf("walk status=%d err=%v body=%s", response.Code, err, response.Body.String())
		}
		if len(graph.Links) != 1 || graph.Links[0].Kind != "merge_judged" || graph.Links[0].SrcID != "task-root" || graph.Links[0].DstType != core.LineageSystemDesignVersion || graph.Links[0].DstID != core.SystemDesignVersionLineageID("design-a", 2) {
			t.Fatalf("walked links=%+v, want the one merge judgment link", graph.Links)
		}
	})
	t.Run("task", func(t *testing.T) {
		read(t, "task/task-root/related",
			"depends_on 1", "  task:task-dep is merged",
			"needed_by 1", "  task:task-user is merged",
			"succeeded_by 1", "  task:task-after is merged",
			"succeeds 1", "  task:task-before is merged",
			"requirements 1", "  requirement:req-a v1 is 2/false",
			"designs 1", "  system_design:design-a v1 is 2/false",
			"pull_requests 1", "  pull_request:conveyor#7",
			"merged_ranges 1", "  commit_range:conveyor@b..m",
			"plan 1", "  blueprint:task-root v1 is merged",
			"work_orders 2",
			"  work_order:order-review is queued owner task:task-root stage review verdict approve/1/2",
			"  work_order:order-implement is queued owner task:task-root stage implement verdict /0/0",
			"evidence 1", "  evidence:"+f.shot,
			"origins 2",
			"  blueprint:task-parent v3 is merged",
			"  planning_bundle:bundle-a is pending owner planning_session:session-a",
			"indirect_decisions 2",
			"  decision:"+f.replaced+" is superseded through system_design:design-a",
			"  decision:"+f.cited+" is superseded through requirement:req-a through system_design:design-a",
			"sibling_tasks 1 through requirement:req-a", "  task:task-sibling is merged",
		)
	})
	t.Run("requirement", func(t *testing.T) {
		read(t, "requirement/req-a/related",
			"tasks 2", "  task:task-sibling v2 is merged", "  task:task-root v1 is merged",
			"blueprints 1", "  blueprint:task-root is merged",
			"decisions 1", "  decision:"+f.cited+" is superseded",
			"sources 1", "  reference_document:ref-a v1 is 1/false",
			"origins 2",
			"  planning_bundle:bundle-a is pending owner planning_session:session-a",
			"  planning_session:session-a is active",
		)
	})
	t.Run("system design", func(t *testing.T) {
		read(t, "system_design/design-a/related",
			"tasks 2", "  task:task-sibling v2 is merged", "  task:task-root v1 is merged",
			"decisions 1", "  decision:"+f.cited+" is superseded",
			"paths 1", "  repository_path:conveyor:new/** owner system_design:design-a",
			"origins 4",
			"  planning_bundle:bundle-a is pending owner planning_session:session-a",
			"  planning_session:session-author is active",
			"  task:task-author is merged",
			"  planning_session:session-a is active",
		)
	})
	t.Run("decision", func(t *testing.T) {
		read(t, "decision/"+f.cited+"/related",
			"superseded_by 1", "  decision:"+f.successor+" is confirmed",
			"supersedes 1", "  decision:"+f.replaced+" is superseded",
			"documents 2", "  system_design:design-a v2 is 2/false", "  requirement:req-a v2 is 2/false",
			"verdicts 2",
			"  verdict:review:order-implement is /0/0 owner task:task-root",
			"  verdict:review:order-review is approve/1/2 owner task:task-root",
			"origins 3",
			"  planning_bundle:bundle-a is pending owner planning_session:session-a",
			"  planning_session:session-author is active",
			"  task:task-author is merged",
		)
	})
	t.Run("every read of the table returned a link above", func(t *testing.T) {
		names := map[string][]string{}
		for _, relation := range relatedRelations {
			names[string(relation.root)] = append(names[string(relation.root)], relation.name)
			reads := slices.Concat(relation.reads, relation.ownerReads)
			for _, join := range []*relatedRead{relation.versionRead, relation.verdictRead} {
				if join != nil {
					reads = append(reads, *join)
				}
			}
			for _, read := range reads {
				if key := string(relation.root) + " " + relatedReadName(read.inbound, read.kind, read.far); !populated[key] {
					t.Errorf("%s: no test link for %q", relation.name, key)
				}
			}
		}
		want := map[string][]string{
			"task":          {"depends_on", "needed_by", "succeeded_by", "succeeds", "requirements", "designs", "pull_requests", "merged_ranges", "plan", "work_orders", "evidence", "origins", "indirect_decisions", "sibling_tasks"},
			"requirement":   {"tasks", "blueprints", "decisions", "sources", "origins"},
			"system_design": {"tasks", "decisions", "paths", "origins"},
			"decision":      {"superseded_by", "supersedes", "documents", "verdicts", "origins"},
		}
		if !reflect.DeepEqual(names, want) {
			t.Fatalf("relation table=%v want %v", names, want)
		}
	})
	t.Run("a record with no link has no group", func(t *testing.T) {
		f.t = t
		view := f.want("decision/" + f.pending + "/related")
		if view.Limit != 10 || view.Root.Label != "Statement." || view.Root.Status["state"] != "confirmed" {
			t.Fatalf("isolated root=%+v limit=%d", view.Root, view.Limit)
		}
	})
	t.Run("a document without a confirmed version keeps its record links", func(t *testing.T) {
		f.t = t
		f.requirement("req-draft", 0)
		f.task("task-draft", core.TaskRunning)
		f.serve("task-draft", "req-draft", 0)
		f.cite(core.LineageRequirement, "req-draft", 1, f.cited)
		f.event(relatedLedger, "planning_session.finalized", map[string]any{"session_id": "session-a", "produced_requirement_id": "req-draft"})
		f.propose("bundle-a", core.PlanningBundleRequirement, "req-draft", 1)
		view := f.want("requirement/req-draft/related", "tasks 1", "  task:task-draft is running", "origins 1", "  planning_session:session-a is active")
		if view.Root.Status["current_version"] != float64(0) || view.Root.Status["archived"] != false {
			t.Fatalf("root status=%v, want explicit zero values", view.Root.Status)
		}
		// The task's document names no version and has no current one.
		f.want("task/task-draft/related", "requirements 1", "  requirement:req-draft is 0/false", "plan 1", "  blueprint:task-draft is running")
		// A named version is read even though the document has no current one.
		f.serve("task-draft", "req-draft", 1)
		if got := f.read("task/task-draft/related").group("indirect_decisions").ids(); !slices.Equal(got, []string{f.cited}) {
			t.Fatalf("decisions of a named version=%v", got)
		}
	})
	t.Run("a listed document without a version falls back to its current one", func(t *testing.T) {
		f.t = t
		f.task("task-unversioned", core.TaskRunning)
		f.serve("task-unversioned", "req-a", 0)
		f.cite(core.LineageRequirement, "req-a", 1, "DEC-9001")
		view := f.read("task/task-unversioned/related")
		if got := view.group("indirect_decisions").ids(); !slices.Equal(got, []string{f.cited}) || view.group("requirements").Items[0].Version != 0 {
			t.Fatalf("decisions=%v requirements=%+v, want those of the current version and no version", got, view.group("requirements"))
		}
	})
}

// TestLineageRelatedHistory reproduces the component-crates report: the walk
// spends its budget on old versions, and the grouped read does not.
func TestLineageRelatedHistory(t *testing.T) {
	t.Run("more versions than the walk lists", func(t *testing.T) {
		f := newRelatedFixture(t)
		globs := make([][]string, 40)
		for index := range globs {
			globs[index] = []string{"old/**"}
		}
		current := []string{}
		for index := range 13 {
			current = append(current, fmt.Sprintf("path-%02d/**", index))
		}
		globs[39] = current
		f.design("design-long", globs...)
		f.cite(core.LineageSystemDesign, "design-long", 39, "DEC-1")
		for _, id := range []string{"task-old", "task-one", "task-two"} {
			f.task(id, core.TaskMerged)
		}
		f.govern("task-old", "design-long", 1)
		f.govern("task-one", "design-long", 40)
		f.govern("task-two", "design-long", 40)
		want := []string{"tasks 3", "  task:task-two v40 is merged", "  task:task-one v40 is merged", "  task:task-old v1 is merged", "paths 13"}
		for _, glob := range current {
			want = append(want, "  repository_path:conveyor:"+glob+" owner system_design:design-long")
		}
		f.want("system_design/design-long/related?limit=50", want...)
		// The default limit lists ten paths, and the count stays exact.
		f.want("system_design/design-long/related", want[:15]...)
	})
	t.Run("the newest 1024 confirmed versions", func(t *testing.T) {
		f := newRelatedFixture(t)
		f.design("design-window", []string{"window/**"})
		f.task("task-first", core.TaskMerged)
		f.task("task-last", core.TaskMerged)
		for version := 2; version <= 1024; version++ {
			f.cite(core.LineageSystemDesign, "design-window", version)
		}
		f.govern("task-first", "design-window", 1)
		f.govern("task-last", "design-window", 1024)
		paths := []string{"paths 1", "  repository_path:conveyor:window/** owner system_design:design-window"}
		f.want("system_design/design-window/related", append([]string{"tasks 2", "  task:task-last v1024 is merged", "  task:task-first v1 is merged"}, paths...)...)
		f.cite(core.LineageSystemDesign, "design-window", 1025)
		f.want("system_design/design-window/related", append([]string{"tasks 1+", "  task:task-last v1024 is merged"}, paths...)...)
	})
}

func TestLineageRelatedWindows(t *testing.T) {
	t.Run("event order, link time, and ties", func(t *testing.T) {
		f := newRelatedFixture(t)
		f.task("task-root", core.TaskRunning)
		zone := time.FixedZone("offset", 3*60*60)
		late, early := time.Date(2026, 12, 2, 13, 0, 0, 5, zone), time.Date(2026, 12, 1, 13, 0, 0, 0, zone)
		for _, dependency := range []struct {
			id string
			at time.Time
		}{{"task-late", late}, {"task-early", early}} {
			f.must(f.store.AppendEvent(f.ctx, core.Event{TaskID: "task-root", At: dependency.at, Kind: "task.dependency_added", Payload: core.JSONPayload(map[string]any{"depends_on_task_id": dependency.id})}))
		}
		group := f.read("task/task-root/related").group("depends_on")
		if !slices.Equal(group.ids(), []string{"task-early", "task-late"}) || group.Items[0].LinkedAt != "2026-12-01T10:00:00Z" || group.Items[1].LinkedAt != "2026-12-02T10:00:00.000000005Z" {
			t.Fatalf("depends_on=%+v, want event order and each link's own UTC time", group)
		}
		// One confirmation links every path, so the node key breaks the tie.
		f.design("design-ties", []string{"b/**", "c/**", "a/**"})
		if got := f.read("system_design/design-ties/related").group("paths").ids(); !slices.Equal(got, []string{"conveyor:a/**", "conveyor:b/**", "conveyor:c/**"}) {
			t.Fatalf("tied paths=%v", got)
		}
	})
	t.Run("1000 and 1001 links", func(t *testing.T) {
		f := newRelatedFixture(t)
		f.task("task-root", core.TaskRunning)
		for index := 1; index <= 1000; index++ {
			f.depends("task-root", fmt.Sprintf("dep-%04d", index))
		}
		check := func(capped bool, first string) {
			t.Helper()
			group := f.read("task/task-root/related?limit=3").group("depends_on")
			if group.Total != 1000 || *group.TotalCapped != capped || len(group.Items) != 3 || group.Items[0].Node.ID != first {
				t.Fatalf("depends_on total=%d capped=%v items=%v, want 1000, %v, and %s first", group.Total, *group.TotalCapped, group.ids(), capped, first)
			}
		}
		check(false, "dep-1000")
		f.depends("task-root", "dep-1001")
		check(true, "dep-1001")
	})
	t.Run("links that fold into one record count once", func(t *testing.T) {
		f := newRelatedFixture(t)
		f.task("task-root", core.TaskRunning)
		for version := 1; version <= 1000; version++ {
			f.govern("task-root", "design-many", version)
		}
		plan := []string{"plan 1", "  blueprint:task-root is running"}
		f.want("task/task-root/related", append([]string{"designs 1", "  system_design:design-many v1000"}, plan...)...)
		f.govern("task-root", "design-many", 1001)
		f.want("task/task-root/related", append([]string{"designs 1+", "  system_design:design-many v1001"}, plan...)...)
	})
	t.Run("two far types share one window", func(t *testing.T) {
		f := newRelatedFixture(t)
		decision := f.decision("")
		for index := range 600 {
			f.cite(core.LineageRequirement, fmt.Sprintf("req-%03d", index), 1, decision)
		}
		for index := range 400 {
			f.cite(core.LineageSystemDesign, fmt.Sprintf("design-%03d", index), 1, decision)
		}
		check := func(capped bool) {
			t.Helper()
			if group := f.read("decision/" + decision + "/related").group("documents"); group.Total != 1000 || *group.TotalCapped != capped || group.Items[0].Node.Type != "system_design" {
				t.Fatalf("documents total=%d capped=%v first=%+v, want 1000 and %v", group.Total, *group.TotalCapped, group.Items[0], capped)
			}
		}
		check(false)
		f.cite(core.LineageSystemDesign, "design-400", 1, decision)
		check(true)
	})
	t.Run("sibling groups share one window", func(t *testing.T) {
		f := newRelatedFixture(t)
		f.task("task-root", core.TaskRunning)
		f.serve("task-root", "req-first", 0)
		f.serve("task-root", "req-second", 0)
		serve := func(requirementID, taskID string) {
			t.Helper()
			f.task(taskID, core.TaskMerged)
			f.serve(taskID, requirementID, 0)
		}
		serve("req-first", "task-oldest")
		for index := range 996 {
			serve("req-second", fmt.Sprintf("sibling-%03d", index))
		}
		serve("req-first", "task-shared")
		f.serve("task-shared", "req-second", 0)
		// With the root's own two links the window holds 1001 links here.
		siblings := func() map[string]string {
			out := map[string]string{}
			for _, group := range f.read("task/task-root/related").Groups {
				if group.Relation == "sibling_tasks" {
					out[group.Through.ID] = fmt.Sprintf("%d %v %s", group.Total, *group.TotalCapped, group.Items[0].Node.ID)
				}
			}
			return out
		}
		// The dropped link is the root's own, the oldest of the window.
		if got, want := siblings(), map[string]string{"req-first": "2 true task-shared", "req-second": "997 true task-shared"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("siblings=%v want %v", got, want)
		}
		f.event("sibling-000", store.TaskContextRequirementRemoved, map[string]any{"id": "req-second"})
		if got, want := siblings(), map[string]string{"req-first": "2 false task-shared", "req-second": "996 false task-shared"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("siblings at the bound=%v want %v", got, want)
		}
	})
	t.Run("evidence of a cut order history is a lower bound", func(t *testing.T) {
		f := newRelatedFixture(t)
		f.task("task-root", core.TaskRunning)
		for index := range 1001 {
			id := fmt.Sprintf("order-%04d", index)
			f.event("task-root", "work_order.created", map[string]any{"id": id})
			if index == 0 || index == 1000 {
				f.review("task-root", id, "approve", 1, 1, []string{"shot-" + id}, nil, nil)
			}
		}
		view := f.read("task/task-root/related?limit=1")
		if orders, evidence := view.group("work_orders"), view.group("evidence"); orders.Total != 1000 || !*orders.TotalCapped || evidence.Total != 1 || !*evidence.TotalCapped || evidence.Items[0].Node.ID != "shot-order-1000" {
			t.Fatalf("work_orders=%+v evidence=%+v", orders, evidence)
		}
	})
}

func TestLineageRelatedAttribution(t *testing.T) {
	t.Run("the highest version wins over the newest link", func(t *testing.T) {
		f := newRelatedFixture(t)
		f.design("design-a", []string{"a/**"}, []string{"a/**"}, []string{"a/**"})
		f.task("task-a", core.TaskMerged)
		f.govern("task-a", "design-a", 3)
		f.govern("task-a", "design-a", 1)
		if group := f.read("system_design/design-a/related").group("tasks"); group.Total != 1 || group.Items[0].Version != 3 {
			t.Fatalf("design tasks=%+v", group)
		}
		for version := 1; version <= 3; version++ {
			f.event("task-a", "spec.version_created", map[string]any{"version": version})
		}
		view := f.read("task/task-a/related")
		if group := view.group("designs"); group.Total != 1 || group.Items[0].Version != 3 {
			t.Fatalf("task designs=%+v", group)
		}
		if group := view.group("plan"); group.Total != 1 || group.Items[0].Version != 3 || group.Items[0].Node.ID != "task-a" {
			t.Fatalf("plan=%+v", group)
		}
	})
	t.Run("a requirement version edge names only its own requirement", func(t *testing.T) {
		f := newRelatedFixture(t)
		f.requirement("req-a", 2)
		f.task("task-a", core.TaskMerged)
		f.task("task-bare", core.TaskMerged)
		f.serve("task-bare", "req-a", 0)
		f.serve("task-bare", "req-other", 9)
		f.serve("task-a", "req-a", 2)
		f.serve("task-a", "req-a", 1)
		f.serve("task-a", "req-other", 9)
		f.want("requirement/req-a/related", "tasks 2", "  task:task-a v2 is merged", "  task:task-bare is merged")
		view := f.read("task/task-bare/related")
		if got := relatedSummary(view)[:3]; !slices.Equal(got, []string{"requirements 2", "  requirement:req-other v9", "  requirement:req-a is 2/false"}) {
			t.Fatalf("task requirements=%v", got)
		}
	})
	t.Run("a direct record is not a sibling, listed or not", func(t *testing.T) {
		f := newRelatedFixture(t)
		f.task("task-root", core.TaskRunning)
		f.serve("task-root", "req-a", 0)
		for _, id := range []string{"task-dep-old", "task-dep-new", "task-sibling"} {
			f.task(id, core.TaskMerged)
			f.serve(id, "req-a", 0)
		}
		f.depends("task-root", "task-dep-old")
		f.depends("task-root", "task-dep-new")
		f.want("task/task-root/related?limit=1",
			"depends_on 2", "  task:task-dep-new is merged",
			"requirements 1", "  requirement:req-a",
			"plan 1", "  blueprint:task-root is running",
			"sibling_tasks 1 through requirement:req-a", "  task:task-sibling is merged")
	})
	t.Run("a direct link beyond the window hides no sibling", func(t *testing.T) {
		f := newRelatedFixture(t)
		f.task("task-root", core.TaskRunning)
		f.task("task-dep-000", core.TaskMerged)
		f.serve("task-root", "req-a", 0)
		f.serve("task-dep-000", "req-a", 0)
		f.depends("task-root", "task-dep-000")
		for index := range 1000 {
			f.depends("task-root", fmt.Sprintf("newer-%04d", index))
		}
		if got := f.read("task/task-root/related").group("sibling_tasks").ids(); !slices.Equal(got, []string{"task-dep-000"}) {
			t.Fatalf("siblings=%v, want the dependency the count cut", got)
		}
	})
	t.Run("a version, a through entry, and an owner beyond a join are left out", func(t *testing.T) {
		f := newRelatedFixture(t)
		f.requirement("req-a", 1)
		f.task("task-root", core.TaskRunning)
		f.serve("task-root", "req-a", 1)
		if version := f.read("requirement/req-a/related").group("tasks").Items[0].Version; version != 1 {
			t.Fatalf("version=%d before the join is cut", version)
		}
		for version := 1; version <= 1000; version++ {
			f.serve("task-root", "req-many", version)
		}
		if version := f.read("requirement/req-a/related").group("tasks").Items[0].Version; version != 0 {
			t.Fatalf("version=%d from a link beyond the join", version)
		}

		f.task("task-cites", core.TaskRunning)
		f.serve("task-cites", "req-a", 1)
		f.govern("task-cites", "design-many", 1)
		f.cite(core.LineageRequirement, "req-a", 1, "DEC-1")
		for index := 2; index <= 1000; index++ {
			f.cite(core.LineageSystemDesign, "design-many", 1, fmt.Sprintf("DEC-%d", index))
		}
		through := func(capped bool, want ...string) {
			t.Helper()
			group := f.read("task/task-cites/related").group("indirect_decisions")
			got := []string{}
			for _, node := range group.Items[0].Through {
				got = append(got, node.ID)
			}
			if *group.TotalCapped != capped || !slices.Equal(got, want) {
				t.Fatalf("through=%v capped=%v, want %v and %v", got, *group.TotalCapped, want, capped)
			}
		}
		through(false, "design-many")
		f.cite(core.LineageSystemDesign, "design-many", 1, "DEC-1")
		through(true, "design-many")

		f.task("task-bundles", core.TaskRunning)
		for _, bundle := range []string{"bundle-first", "bundle-second"} {
			f.event(relatedLedger, store.PlanningBundleApproved, map[string]any{"bundle_id": bundle, "created_task_ids": []string{"task-bundles"}})
		}
		f.produced("bundle-first", "session-first")
		for index := 1; index <= 999; index++ {
			f.produced("bundle-second", fmt.Sprintf("session-%04d", index))
		}
		f.want("task/task-bundles/related", "plan 1", "  blueprint:task-bundles is running", "origins 2",
			"  planning_bundle:bundle-second owner planning_session:session-0999", "  planning_bundle:bundle-first owner planning_session:session-first")
		f.produced("bundle-second", "session-1000")
		f.want("task/task-bundles/related", "plan 1", "  blueprint:task-bundles is running", "origins 2",
			"  planning_bundle:bundle-second owner planning_session:session-1000", "  planning_bundle:bundle-first")
	})
}

func TestLineageRelatedErrors(t *testing.T) {
	f := newRelatedPopulated(t, 2)
	t.Run("limit", func(t *testing.T) {
		f.t = t
		for query, limit := range map[string]int{"": 10, "?other=1": 10, "?limit=1": 1, "?limit=50": 50} {
			if view := f.read("task/task-root/related" + query); view.Limit != limit {
				t.Errorf("%q limit=%d want %d", query, view.Limit, limit)
			}
		}
		for _, query := range []string{"limit=", "limit", "limit=0", "limit=51", "limit=-1", "limit=%2B5", "limit=1.5", "limit=ten", "limit=99999999999999999999", "limit=5&limit=5", "limit=5,6", "limit=%zz"} {
			f.refused(http.StatusBadRequest, "task/task-root/related?"+query)
		}
	})
	t.Run("root", func(t *testing.T) {
		f.t = t
		supported := []core.LineageNodeType{core.LineageTask, core.LineageRequirement, core.LineageSystemDesign, core.LineageDecision}
		for _, nodeType := range []core.LineageNodeType{
			core.LineagePlanningSession, core.LineagePlanningBundle, core.LineageRequirement, core.LineageRequirementVersion, core.LineageReferenceDocument, core.LineageReferenceDocumentVersion,
			core.LineageSystemDesign, core.LineageSystemDesignVersion, core.LineageDecision, core.LineageRepositoryPath, core.LineageBlueprint, core.LineageBlueprintVersion,
			core.LineageTask, core.LineageWorkOrder, core.LineagePullRequest, core.LineageCommitRange, core.LineageEvidence, core.LineageVerdict, "feature",
		} {
			status := http.StatusBadRequest
			if slices.Contains(supported, nodeType) {
				status = http.StatusNotFound
			}
			f.refused(status, string(nodeType)+"/absent/related")
		}
		f.refused(http.StatusBadRequest, "task/%20/related")
		// A linked decision without a row is still a missing root.
		f.cite(core.LineageRequirement, "req-other", 1, "DEC-9001")
		f.refused(http.StatusNotFound, "decision/DEC-9001/related")
	})
	t.Run("another workspace", func(t *testing.T) {
		f.t = t
		foreign := store.WithWorkspace(store.WithActor(t.Context(), store.Actor{ID: "operator-foreign", Role: core.ActorHuman}), "other")
		for _, id := range []string{"task-foreign", "task-foreign-user"} {
			f.must(f.store.CreateTask(foreign, core.Task{ID: id, Workspace: "other", Title: "Secret " + id, Repo: "conveyor", BaseBranch: "main", Branch: "conveyor/task-" + id, State: core.TaskRunning, CreatedAt: time.Now().UTC()}))
		}
		f.must(f.store.AppendEvent(foreign, core.Event{TaskID: "task-foreign-user", Kind: "task.dependency_added", Payload: core.JSONPayload(map[string]any{"depends_on_task_id": "task-local"})}))
		f.refused(http.StatusNotFound, "task/task-foreign/related")
		f.task("task-local", core.TaskRunning)
		f.depends("task-local", "task-foreign")
		view := f.want("task/task-local/related", "depends_on 1", "  task:task-foreign", "plan 1", "  blueprint:task-local is running")
		if label := view.Groups[0].Items[0].Node.Label; label != "task-foreign" {
			t.Fatalf("label %q comes from another workspace", label)
		}
	})
	t.Run("access", func(t *testing.T) {
		f.t = t
		response := httptest.NewRecorder()
		f.handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/lineage/task/task-root/related", nil))
		if response.Code != http.StatusUnauthorized {
			t.Fatalf("a request without a credential answered %d: %s", response.Code, response.Body)
		}
	})
	t.Run("a failed store call returns no group", func(t *testing.T) {
		f.t = t
		for _, root := range []string{"task/task-root", "requirement/req-a", "system_design/design-a", "decision/" + f.cited} {
			f.read(root + "/related")
			calls := len(f.spy.calls)
			for failAt := 1; failAt <= calls; failAt++ {
				f.spy.failAt = failAt
				response := f.get(root + "/related")
				f.spy.failAt = 0
				if response.Code != http.StatusInternalServerError || response.Body.String() != "internal server error\n" || len(f.spy.calls) != failAt {
					t.Fatalf("%s call %d status=%d body=%s calls=%v", root, failAt, response.Code, response.Body, f.spy.callNames())
				}
			}
		}
	})
	t.Run("a listed record without a row keeps its place", func(t *testing.T) {
		f.t = t
		f.task("task-gaps", core.TaskRunning)
		f.depends("task-gaps", "task-dep")
		f.depends("task-gaps", "task-gone")
		f.depends("task-gaps", "task-user")
		f.event("task-gaps", "work_order.created", map[string]any{"id": "order-gone"})
		f.event("task-gaps", "work_order.created", map[string]any{"id": "order-older"})
		f.review("task-gaps", "order-older", "approve", 1, 1, []string{"shot-gone"}, nil, nil)
		f.serve("task-gaps", "req-gone", 2)
		f.govern("task-gaps", "design-gone", 4)
		f.cite(core.LineageRequirement, "req-gone", 2, "DEC-9002")
		f.event(relatedLedger, store.PlanningBundleApproved, map[string]any{"bundle_id": "bundle-gone", "created_task_ids": []string{"task-gaps"}})
		f.produced("bundle-gone", "session-gone")
		view := f.want("task/task-gaps/related",
			"depends_on 3", "  task:task-user is merged", "  task:task-gone", "  task:task-dep is merged",
			"requirements 1", "  requirement:req-gone v2",
			"designs 1", "  system_design:design-gone v4",
			"plan 1", "  blueprint:task-gaps is running",
			"work_orders 2", "  work_order:order-older owner task:task-gaps", "  work_order:order-gone owner task:task-gaps",
			"evidence 1", "  evidence:shot-gone",
			"origins 1", "  planning_bundle:bundle-gone owner planning_session:session-gone",
			"indirect_decisions 1", "  decision:DEC-9002 through requirement:req-gone")
		for _, group := range view.Groups {
			for _, item := range group.Items {
				if item.Node.Status == nil && item.Node.Label != item.Node.ID {
					t.Errorf("%s item %s without a row is labeled %q", group.Relation, item.Node.ID, item.Node.Label)
				}
			}
		}
		if owner := view.group("origins").Items[0].Owner; owner.Label != "session-gone" || owner.Status != nil {
			t.Errorf("owner without a row=%+v", owner)
		}
	})
	t.Run("labels and one evidence batch for listed files", func(t *testing.T) {
		f.t = t
		newest := f.evidence("task-root", "newest.png")
		f.order("task-root", "order-second", core.StageReview)
		f.review("task-root", "order-second", "approve", 2, 1, []string{newest}, nil, nil)
		view := f.read("task/task-root/related?limit=1")
		evidence := view.group("evidence")
		if evidence.Total != 2 || evidence.Items[0].Node.Label != "newest.png" {
			t.Fatalf("evidence=%+v", evidence)
		}
		batches := 0
		for _, call := range f.spy.calls {
			if call.name == "artifacts" {
				batches++
				if want := []core.LineageNode{{Type: core.LineageEvidence, ID: newest}}; !reflect.DeepEqual(call.nodes, want) {
					t.Fatalf("artifact batch=%v want %v", call.nodes, want)
				}
			}
		}
		if batches != 1 {
			t.Fatalf("artifact batches=%d calls=%v", batches, f.spy.callNames())
		}
		for relation, label := range map[string]string{
			"requirements": "Title req-a", "designs": "Title design-a", "pull_requests": "Pull request conveyor#7", "merged_ranges": "Commit range conveyor@b..m",
			"work_orders": "review work order for task-root", "indirect_decisions": "Statement.",
		} {
			if got := view.group(relation).Items[0].Node.Label; got != label {
				t.Errorf("%s label=%q want %q", relation, got, label)
			}
		}
	})
}

// refused reads a path that must answer status with no store result.
func (f *relatedFixture) refused(status int, path string) {
	f.t.Helper()
	response := f.get(path)
	if response.Code != status || strings.Contains(response.Body.String(), "groups") {
		f.t.Errorf("GET %s status=%d want %d body=%s", path, response.Code, status, response.Body)
	}
	if status == http.StatusBadRequest && len(f.spy.calls) != 0 {
		f.t.Errorf("GET %s read the store before refusing: %v", path, f.spy.callNames())
	}
}

// TestLineageRelatedReadCount holds each root type to its fixed maximum of
// store calls, whatever the size of its history (component-lineage invariant
// 46).
func TestLineageRelatedReadCount(t *testing.T) {
	small, large := newRelatedPopulated(t, 0), newRelatedPopulated(t, 60)
	for _, test := range []struct {
		root    string
		maximum int
	}{
		{"task/task-root", 24},
		{"requirement/req-a", 11},
		{"system_design/design-a", 12},
		{"decision/" + small.cited, 15},
	} {
		t.Run(test.root, func(t *testing.T) {
			small.t, large.t = t, t
			path := test.root + "/related"
			smallView, largeView := small.read(path), large.read(path)
			relations := func(view relatedWireView) (names []string, total int) {
				for _, group := range view.Groups {
					names, total = append(names, group.Relation), total+group.Total
				}
				return names, total
			}
			smallNames, smallTotal := relations(smallView)
			largeNames, largeTotal := relations(largeView)
			if !slices.Equal(smallNames, largeNames) || largeTotal < smallTotal+60 {
				t.Fatalf("histories differ in groups or not in size: %v %d, %v %d", smallNames, smallTotal, largeNames, largeTotal)
			}
			if got, want := large.spy.callNames(), small.spy.callNames(); len(got) != test.maximum || !slices.Equal(got, want) {
				t.Fatalf("large history made %d calls %v\nsmall history made %d calls %v\nwant %d", len(got), got, len(want), want, test.maximum)
			}
			returned := map[string]bool{largeView.Root.Type + ":" + largeView.Root.ID: true}
			for _, group := range largeView.Groups {
				if group.Through != nil {
					returned[group.Through.Type+":"+group.Through.ID] = true
				}
				for _, item := range group.Items {
					returned[item.Node.Type+":"+item.Node.ID] = true
					if item.Owner != nil {
						returned[item.Owner.Type+":"+item.Owner.ID] = true
					}
					if item.Node.Type == "work_order" {
						returned["verdict:"+core.VerdictLineageID(item.Node.ID)] = true
					}
					for _, through := range item.Through {
						returned[through.Type+":"+through.ID] = true
					}
				}
			}
			asked := map[string]bool{}
			for _, call := range large.spy.calls {
				if call.name != "records" && call.name != "statuses" {
					continue
				}
				for _, node := range call.nodes {
					key := string(node.Type) + ":" + node.ID
					if !returned[key] {
						t.Errorf("%s read %s, which the response does not hold", call.name, key)
					}
					if asked[call.name+key] {
						t.Errorf("%s read %s twice", call.name, key)
					}
					asked[call.name+key] = true
				}
			}
		})
	}
	t.Run("a sparse history skips empty reads", func(t *testing.T) {
		small.t = t
		small.read("decision/" + small.pending + "/related")
		if got := len(small.spy.calls); got != 11 {
			t.Fatalf("an isolated decision made %d calls %v, want its status, nine direct reads, and its label", got, small.spy.callNames())
		}
		small.requirement("req-empty", 0)
		small.read("requirement/req-empty/related")
		if got, want := small.spy.callNames(), []string{"statuses", "out serves task", "out serves blueprint", "in produced_requirement planning_session", "records"}; !slices.Equal(got, want) {
			t.Fatalf("a requirement without a current version made calls %v want %v", got, want)
		}
	})
}
