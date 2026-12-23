package httpapi

// Route permissions that only the route table and its handlers state. Every
// request goes through Server.Handler with a personal token, an explicit
// workspace and a live role (req-accounts-and-membership REQ-2, REQ-4, REQ-5;
// component-http-api rules 5 and 6). Each refusal is checked by its status,
// its exact body, the permissions the request asked for, and whole stored
// records.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/docsection"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/taskops"
)

// The permissions a request asks for before its handler runs. Workspace
// resolution asks for view_workspace, and the workspace route group asks for
// it again, so a group that drops its own check shows only here.
var (
	taskRouteRulesResolved = []core.Capability{core.CapabilityViewWorkspace}
	taskRouteRulesGrouped  = []core.Capability{core.CapabilityViewWorkspace, core.CapabilityViewWorkspace}
)

// taskRouteRulesMembers records, in order, each permission asked for in the
// fixture workspace. A check in another workspace is not recorded.
type taskRouteRulesMembers struct {
	store.MembershipStore
	mu    sync.Mutex
	asked []core.Capability
}

func (m *taskRouteRulesMembers) AuthorizeWorkspace(ctx context.Context, userID, workspaceID string, capability core.Capability) (bool, error) {
	if workspaceID == governanceWorkspace {
		m.mu.Lock()
		m.asked = append(m.asked, capability)
		m.mu.Unlock()
	}
	return m.MembershipStore.AuthorizeWorkspace(ctx, userID, workspaceID, capability)
}

type taskRouteRulesFixture struct {
	*governanceAuthFixture
	recorder *taskRouteRulesMembers
}

func newTaskRouteRulesFixture(t *testing.T) *taskRouteRulesFixture {
	t.Helper()
	f := &taskRouteRulesFixture{governanceAuthFixture: newGovernanceAuthFixture(t)}
	f.recorder = &taskRouteRulesMembers{MembershipStore: f.members}
	f.server.Memberships = f.recorder
	return f
}

// withhold takes one permission from a user whose role grants it, and
// returns the act that gives it back.
func (f *taskRouteRulesFixture) withhold(userID string, capability core.Capability) (restore func()) {
	f.recorder.MembershipStore = withheldCapability{lockedMemberships: f.members, userID: userID, capability: capability}
	return func() { f.recorder.MembershipStore = f.members }
}

type taskRouteRulesAnswer struct {
	status int
	body   string
	asked  []core.Capability
}

func (f *taskRouteRulesFixture) send(token, method, path, body, ifMatch string) taskRouteRulesAnswer {
	f.t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("X-Workspace-ID", governanceWorkspace)
	if ifMatch != "" {
		request.Header.Set("If-Match", ifMatch)
	}
	f.recorder.mu.Lock()
	f.recorder.asked = nil
	f.recorder.mu.Unlock()
	response := httptest.NewRecorder()
	f.handler.ServeHTTP(response, request)
	f.recorder.mu.Lock()
	defer f.recorder.mu.Unlock()
	return taskRouteRulesAnswer{status: response.Code, body: response.Body.String(), asked: slices.Clone(f.recorder.asked)}
}

// requireRefused checks the one answer that every permission refusal gives,
// and that the request asked for exactly these permissions. It does not stop
// the test, so the stored records are checked after a wrong answer too.
func (f *taskRouteRulesFixture) requireRefused(label string, answer taskRouteRulesAnswer, asked ...core.Capability) {
	f.t.Helper()
	if answer.status != http.StatusNotFound {
		f.t.Errorf("%s: status=%d, want 404", label, answer.status)
	}
	if want := canonicalWorkspaceNotFoundBody(); answer.body != want {
		f.t.Errorf("%s: body=%q, want exactly %q", label, answer.body, want)
	}
	if !slices.Equal(answer.asked, asked) {
		f.t.Errorf("%s: asked for %v, want exactly %v", label, answer.asked, asked)
	}
}

// requireAsked checks the permissions asked for before the handler. A later
// read of the handler can ask for more.
func (f *taskRouteRulesFixture) requireAsked(label string, answer taskRouteRulesAnswer, asked ...core.Capability) {
	f.t.Helper()
	if len(answer.asked) < len(asked) || !slices.Equal(answer.asked[:len(asked)], asked) {
		f.t.Errorf("%s: asked for %v, want first %v", label, answer.asked, asked)
	}
}

func (f *taskRouteRulesFixture) requireAdmitted(label string, answer taskRouteRulesAnswer, asked ...core.Capability) {
	f.t.Helper()
	f.requireAsked(label, answer, asked...)
	if answer.status != http.StatusOK {
		f.t.Fatalf("%s: status=%d body=%s, want 200", label, answer.status, answer.body)
	}
}

// taskRouteRulesClone copies a value and everything it points to, so a
// snapshot shares no memory with the store.
func taskRouteRulesClone(value reflect.Value) reflect.Value {
	out := reflect.New(value.Type()).Elem()
	out.Set(value)
	switch value.Kind() {
	case reflect.Pointer:
		if !value.IsNil() {
			target := reflect.New(value.Type().Elem())
			target.Elem().Set(taskRouteRulesClone(value.Elem()))
			out.Set(target)
		}
	case reflect.Interface:
		if !value.IsNil() {
			out.Set(taskRouteRulesClone(value.Elem()))
		}
	case reflect.Slice:
		if !value.IsNil() {
			out.Set(reflect.MakeSlice(value.Type(), value.Len(), value.Len()))
			for i := range value.Len() {
				out.Index(i).Set(taskRouteRulesClone(value.Index(i)))
			}
		}
	case reflect.Map:
		if !value.IsNil() {
			out.Set(reflect.MakeMapWithSize(value.Type(), value.Len()))
			for _, key := range value.MapKeys() {
				out.SetMapIndex(key, taskRouteRulesClone(value.MapIndex(key)))
			}
		}
	case reflect.Struct:
		for i := range value.NumField() {
			if value.Type().Field(i).IsExported() {
				out.Field(i).Set(taskRouteRulesClone(value.Field(i)))
			}
		}
	}
	return out
}

func taskRouteRulesCopy[T any](value T) T {
	return taskRouteRulesClone(reflect.ValueOf(&value).Elem()).Interface().(T)
}

// taskRouteRulesRecords holds whole stored records by name.
type taskRouteRulesRecords map[string]any

// records reads every record of a task and of the workspace's documents that
// a route in this file can change, with their events.
func (f *taskRouteRulesFixture) records(taskID string) taskRouteRulesRecords {
	f.t.Helper()
	out := taskRouteRulesRecords{}
	keep := func(name string) func(any, error) {
		return func(value any, err error) {
			f.t.Helper()
			if err != nil {
				f.t.Fatalf("read %s: %v", name, err)
			}
			out[name] = taskRouteRulesCopy(value)
		}
	}
	keep("task")(f.store.GetTask(f.ctx, taskID))
	keep("context")(store.TaskContextForTask(f.ctx, f.store, taskID))
	keep("design pins")(f.store.ListTaskContextDesignPins(f.ctx, []string{taskID}, []string{governanceDesignID}))
	keep("proposals")(f.store.ListTaskContextProposals(f.ctx, taskID, ""))
	keep("jobs")(f.store.ListJobs(f.ctx, taskID))
	keep("orders")(f.store.ListTaskWorkOrders(f.ctx, taskID))
	keep("interventions")(f.store.ListInterventions(f.ctx, taskID))
	spec, _, err := f.store.GetLatestSpecVersion(f.ctx, taskID)
	keep("spec")(spec, err)
	keep("events")(f.store.ListEvents(f.ctx, taskID))
	keep("requirements")(f.store.ListRequirements(f.ctx, true))
	for _, item := range out["requirements"].([]core.Requirement) {
		keep("versions of " + item.ID)(f.store.ListRequirementVersions(f.ctx, item.ID))
	}
	keep("designs")(f.store.ListSystemDesigns(f.ctx, true))
	for _, item := range out["designs"].([]core.SystemDesign) {
		keep("versions of " + item.ID)(f.store.ListSystemDesignVersions(f.ctx, item.ID))
	}
	keep("decisions")(f.store.ListDecisions(f.ctx))
	keep("pending documents")(f.store.ListPendingProposals(f.ctx))
	keep("document events")(f.store.ListEvents(f.ctx, ""))
	keep("links")(f.store.ListLineageLinks(f.ctx))
	return out
}

func (r taskRouteRulesRecords) changed(after taskRouteRulesRecords) []string {
	names := []string{}
	for name := range r {
		if !reflect.DeepEqual(r[name], after[name]) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// requireUnchangedRecords compares the task's records and its workspace's
// documents with an earlier snapshot.
func (f *taskRouteRulesFixture) requireUnchangedRecords(label, taskID string, before taskRouteRulesRecords) {
	f.t.Helper()
	after := f.records(taskID)
	for _, name := range before.changed(after) {
		f.t.Errorf("%s changed the stored %s:\nbefore=%+v\nafter=%+v", label, name, before[name], after[name])
	}
}

// requireSeeded proves that a snapshot watches real data: an empty record
// cannot show a lost or changed row.
func (f *taskRouteRulesFixture) requireSeeded(records taskRouteRulesRecords, names ...string) {
	f.t.Helper()
	for _, name := range names {
		value := reflect.ValueOf(records[name])
		if !value.IsValid() || value.IsZero() || (value.Kind() == reflect.Slice || value.Kind() == reflect.Map) && value.Len() == 0 {
			f.t.Fatalf("the snapshot holds no %s", name)
		}
	}
}

// requireChanged proves that the snapshot sees the write a refusal must not
// make.
func (f *taskRouteRulesFixture) requireChanged(label, taskID string, before taskRouteRulesRecords, names ...string) taskRouteRulesRecords {
	f.t.Helper()
	after := f.records(taskID)
	changed := before.changed(after)
	for _, name := range names {
		if !slices.Contains(changed, name) {
			f.t.Fatalf("%s changed %v, want a change of %s", label, changed, name)
		}
	}
	return after
}

func (f *taskRouteRulesFixture) confirmDocuments() {
	f.t.Helper()
	if _, _, err := f.store.ConfirmRequirementVersion(f.ctx, governanceReqID, 1); err != nil {
		f.t.Fatal(err)
	}
	if _, _, err := f.store.ConfirmSystemDesignVersion(f.ctx, governanceDesignID, 1); err != nil {
		f.t.Fatal(err)
	}
}

func taskRouteRulesJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data) + "\n"
}

// seedHistory gives a task a job, events, an intervention and a plan.
func (f *taskRouteRulesFixture) seedHistory() (taskID string) {
	f.t.Helper()
	orderID := f.order("history", core.StageImplement)
	taskID = "gov-task-history"
	if err := f.store.CreateIntervention(f.ctx, core.Intervention{TaskID: taskID, JobID: orderID, Action: core.InterventionApprove, ReasonCode: "seeded", Comment: "seeded decision"}); err != nil {
		f.t.Fatal(err)
	}
	return taskID
}

// Reading a task's jobs, events, interventions and plan needs only
// view_workspace (req-accounts-and-membership REQ-2, REQ-4).
func TestTaskRouteRulesReads(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ name, holds string }{
		{"jobs", `"id":"gov-order-history"`},
		{"events", `"kind":"task.created"`},
		{"interventions", `"comment":"seeded decision"`},
		{"spec", `"content":"approved plan"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newTaskRouteRulesFixture(t)
			viewer, outsider := f.user("usr_viewer", core.WorkspaceRoleViewer), f.user("usr_outsider", "")
			taskID := f.seedHistory()
			path := "/v1/tasks/" + taskID + "/" + test.name
			before := f.records(taskID)
			f.requireSeeded(before, "task", "jobs", "events", "interventions", "spec")

			read := f.send(viewer, http.MethodGet, path, "", "")
			f.requireAdmitted("viewer", read, taskRouteRulesGrouped...)
			if want := taskRouteRulesJSON(t, before[test.name]); read.body != want || !strings.Contains(read.body, test.holds) {
				t.Errorf("viewer: body=%s, want the stored records %s with %s", read.body, want, test.holds)
			}

			f.requireRefused("outsider", f.send(outsider, http.MethodGet, path, "", ""), taskRouteRulesResolved...)
			f.requireUnchangedRecords("the reads", taskID, before)
		})
	}
}

// Reading the lifecycle diagram needs only view_workspace.
func TestTaskRouteRulesDiagram(t *testing.T) {
	t.Parallel()
	f := newTaskRouteRulesFixture(t)
	viewer, outsider := f.user("usr_viewer", core.WorkspaceRoleViewer), f.user("usr_outsider", "")
	taskID := f.seedHistory()
	before := f.records(taskID)
	f.requireSeeded(before, "task", "events")

	read := f.send(viewer, http.MethodGet, "/v1/lifecycle-diagram", "", "")
	f.requireAdmitted("viewer", read, taskRouteRulesGrouped...)
	if diagram := core.LifecycleStateDiagram(); diagram == "" || read.body != taskRouteRulesJSON(t, map[string]string{"mermaid": diagram}) {
		t.Errorf("viewer: body=%s, want the lifecycle diagram", read.body)
	}

	f.requireRefused("outsider", f.send(outsider, http.MethodGet, "/v1/lifecycle-diagram", "", ""), taskRouteRulesResolved...)
	f.requireUnchangedRecords("the reads", taskID, before)
}

// Editing a task's context needs operate_gates, and a refused edit leaves
// every link and pin (component-task-lifecycle rule 6; component-http-api
// rule 5).
func TestTaskRouteRulesEdit(t *testing.T) {
	t.Parallel()
	f := newTaskRouteRulesFixture(t)
	contributor, maintainer := f.user("usr_contributor", core.WorkspaceRoleContributor), f.user("usr_maintainer", core.WorkspaceRoleMaintainer)
	f.confirmDocuments()
	const keptID = "req-route-rules-kept"
	if _, _, err := f.store.CreateRequirement(f.ctx, core.Requirement{ID: keptID, Title: "Kept"}, core.RequirementVersion{Content: "# Kept", Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Keep other links."}}, Origin: core.RequirementOriginOperator}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.store.ConfirmRequirementVersion(f.ctx, keptID, 1); err != nil {
		t.Fatal(err)
	}
	f.order("edit", core.StageImplement)
	const taskID = "gov-task-edit"
	if _, err := f.store.UpdateTaskContext(f.ctx, taskID, store.TaskContextChange{Add: store.TaskContextInput{RequirementIDs: []string{governanceReqID, keptID}, DesignIDs: []string{governanceDesignID}}}); err != nil {
		t.Fatal(err)
	}
	path, removal := "/v1/tasks/"+taskID+"/context", `{"remove":{"requirement_ids":["`+governanceReqID+`"]}}`
	edit := append(slices.Clone(taskRouteRulesGrouped), core.CapabilityOperateGates)
	before := f.records(taskID)
	f.requireSeeded(before, "context", "design pins", "events", "links")
	attached := before["context"].(core.TaskContext)
	if len(attached.Requirements) != 2 || len(attached.Designs) != 1 || attached.Designs[0].Version != 1 {
		t.Fatalf("context=%+v, want two requirements and one pinned design", attached)
	}

	f.requireRefused("contributor", f.send(contributor, http.MethodPost, path, removal, ""), edit...)
	f.requireUnchangedRecords("contributor", taskID, before)

	restore := f.withhold("usr_maintainer", core.CapabilityOperateGates)
	f.requireRefused("maintainer without operate_gates", f.send(maintainer, http.MethodPost, path, removal, ""), edit...)
	f.requireUnchangedRecords("maintainer without operate_gates", taskID, before)

	restore()
	admitted := f.send(maintainer, http.MethodPost, path, removal, "")
	f.requireAdmitted("maintainer", admitted, edit...)
	after := f.requireChanged("maintainer", taskID, before, "context", "events", "links")
	want := taskRouteRulesCopy(attached)
	want.Requirements = slices.DeleteFunc(want.Requirements, func(item core.TaskRequirementContext) bool { return item.ID == governanceReqID })
	if len(want.Requirements) != 1 || !reflect.DeepEqual(after["context"], want) || admitted.body != taskRouteRulesJSON(t, want) {
		t.Errorf("maintainer: context=%+v body=%s, want only the removal %+v", after["context"], admitted.body, want)
	}
	if !reflect.DeepEqual(before["design pins"], after["design pins"]) {
		t.Errorf("maintainer: design pins=%+v, want %+v", after["design pins"], before["design pins"])
	}
	removed := func(link core.LineageLink) bool {
		return link.DstType == core.LineageTask && link.DstID == taskID &&
			(link.SrcID == governanceReqID || link.SrcID == core.RequirementVersionLineageID(governanceReqID, 1))
	}
	if links := slices.DeleteFunc(taskRouteRulesCopy(before["links"].([]core.LineageLink)), removed); !reflect.DeepEqual(after["links"], links) {
		t.Errorf("maintainer: links=%+v, want the unrelated links %+v", after["links"], links)
	}
}

// Confirming a context proposal that was dismissed, or one on a cancelled
// task, answers 409 and changes nothing (component-http-api rule 10). An
// equal pending proposal on an open task is confirmed. A cancel deletes the
// task's pending proposals, so the cancelled task holds none.
func TestTaskRouteRulesProposal(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name          string
		setUp         func(f *taskRouteRulesFixture, taskID string) error
		taskState     core.TaskState
		proposals     []core.TaskContextProposalState
		code, message string
	}{
		{"dismissed", func(f *taskRouteRulesFixture, taskID string) error {
			_, err := f.store.DismissTaskContextProposal(f.ctx, taskID, core.TaskContextProposalRequirement, governanceReqID)
			return err
		}, core.TaskRunning, []core.TaskContextProposalState{core.TaskContextProposalDismissed}, "invalid_proposal_transition", "invalid task context proposal transition: cannot transition dismissed proposal to confirmed"},
		{"cancelled", func(f *taskRouteRulesFixture, taskID string) error {
			_, err := taskops.New(f.store).Cancel(f.ctx, core.Intervention{TaskID: taskID, Action: core.InterventionCancel, ReasonCode: "obsolete"})
			return err
		}, core.TaskClosed, []core.TaskContextProposalState{}, "task_terminal", "task context proposals can only be decided while the task is open"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newTaskRouteRulesFixture(t)
			maintainer := f.user("usr_maintainer", core.WorkspaceRoleMaintainer)
			f.confirmDocuments()
			const closedID, openID = "gov-task-closed", "gov-task-open"
			for _, name := range []string{"closed", "open"} {
				f.order(name, core.StageImplement)
				if _, _, err := f.store.ProposeTaskContext(f.ctx, core.TaskContextProposalInput{TaskID: "gov-task-" + name, TargetKind: core.TaskContextProposalRequirement, TargetID: governanceReqID, Source: core.TaskContextProposalTriage, Justification: "REQ-1 governs the task."}); err != nil {
					t.Fatal(err)
				}
			}
			if proposed := f.records(closedID)["proposals"].([]core.TaskContextProposal); len(proposed) != 1 || proposed[0].State != core.TaskContextProposalProposed {
				t.Fatalf("proposals=%+v, want one pending proposal", proposed)
			}
			if err := test.setUp(f, closedID); err != nil {
				t.Fatal(err)
			}
			confirm := func(taskID string) taskRouteRulesAnswer {
				return f.send(maintainer, http.MethodPost, "/v1/tasks/"+taskID+"/context/proposals/requirement/"+governanceReqID+"/confirm", "", "")
			}
			decide := append(slices.Clone(taskRouteRulesGrouped), core.CapabilityOperateGates)

			before := f.records(closedID)
			f.requireSeeded(before, "task", "events")
			states := []core.TaskContextProposalState{}
			for _, proposal := range before["proposals"].([]core.TaskContextProposal) {
				states = append(states, proposal.State)
			}
			if task := before["task"].(core.Task); task.State != test.taskState || !slices.Equal(states, test.proposals) {
				t.Fatalf("task state=%s proposals=%v, want %s and %v", task.State, states, test.taskState, test.proposals)
			}
			refused := confirm(closedID)
			if want := taskRouteRulesJSON(t, map[string]string{"error": test.code, "message": test.message}); refused.status != http.StatusConflict || refused.body != want {
				t.Errorf("status=%d body=%q, want 409 and exactly %q", refused.status, refused.body, want)
			}
			f.requireAsked("conflict", refused, decide...)
			f.requireUnchangedRecords("conflict", closedID, before)

			pending := f.records(openID)
			f.requireSeeded(pending, "task", "proposals", "events")
			if open := pending["context"].(core.TaskContext); len(open.Requirements) != 0 || len(open.Proposals) != 1 {
				t.Fatalf("open context=%+v, want one pending proposal and no requirement", open)
			}
			f.requireAdmitted("open proposal", confirm(openID), decide...)
			after := f.requireChanged("open proposal", openID, pending, "proposals", "context", "events")
			decided := after["proposals"].([]core.TaskContextProposal)
			if len(decided) != 1 || decided[0].State != core.TaskContextProposalConfirmed || decided[0].DecidedBy != store.UserActorID("usr_maintainer") {
				t.Errorf("open proposal=%+v, want the maintainer's confirmation", decided)
			}
			if added := after["context"].(core.TaskContext); len(added.Requirements) != 1 || added.Requirements[0].ID != governanceReqID || added.Requirements[0].Version != 1 || len(added.Proposals) != 0 {
				t.Errorf("open context=%+v, want the confirmed requirement", added)
			}
			events := after["events"].([]core.Event)
			if at := slices.IndexFunc(events, func(event core.Event) bool { return event.Kind == "task.context_proposal_confirmed" }); at < 0 || events[at].ID != decided[0].DecisionEventID ||
				!slices.ContainsFunc(events, func(event core.Event) bool { return event.Kind == store.TaskContextRequirementAdded }) {
				t.Errorf("open events=%+v, want the decision and the added requirement", events)
			}
		})
	}
}

// taskRouteRulesPending is one pending document decision with the citation of
// the confirmed authority it changes.
type taskRouteRulesPending struct {
	citation map[string]any
	stored   core.WorkOrderAuthorityConflictCitation
	// item is the route of the pending item, before /confirm or /dismiss.
	item, ifMatch string
	// settled reports whether the records hold the decision by this person.
	settled func(records taskRouteRulesRecords, confirmed bool, by string) bool
}

func (f *taskRouteRulesFixture) pendingRequirement() taskRouteRulesPending {
	f.t.Helper()
	f.confirmDocuments()
	next, err := f.store.ProposeRequirementVersion(f.ctx, core.RequirementVersion{
		RequirementID: governanceReqID, Origin: core.RequirementOriginOperator,
		Content:    "# Governance\n\n```conveyor:requirements\n- id: REQ-1\n  statement: Keep claims exact and short.\n```",
		Statements: []core.RequirementStatement{{ID: "REQ-1", Statement: "Keep claims exact and short."}},
	})
	if err != nil || next.Version != 2 {
		f.t.Fatalf("proposed requirement version=%+v err=%v", next, err)
	}
	return taskRouteRulesPending{
		citation: map[string]any{"document_id": governanceReqID, "cited_version": 1, "statement_or_section_id": "REQ-1"},
		stored:   core.WorkOrderAuthorityConflictCitation{DocumentID: governanceReqID, CitedVersion: 1, StatementOrSectionID: "REQ-1"},
		item:     "/v1/requirements/" + governanceReqID + "/versions/2", ifMatch: `"1"`,
		settled: func(records taskRouteRulesRecords, confirmed bool, by string) bool {
			document, versions := records["requirements"].([]core.Requirement)[0], records["versions of "+governanceReqID].([]core.RequirementVersion)
			if len(versions) != 2 || !versions[0].Confirmed || versions[0].Version != 1 || versions[1].Version != 2 {
				return false
			}
			if confirmed {
				return document.CurrentVersion == 2 && versions[1].Confirmed && versions[1].ConfirmedBy == by && !versions[1].Retired
			}
			return document.CurrentVersion == 1 && versions[1].Retired && versions[1].RetiredBy == by && !versions[1].Confirmed
		},
	}
}

func (f *taskRouteRulesFixture) pendingDesign() taskRouteRulesPending {
	f.t.Helper()
	// The governance design has no section, so this fixture cites its own.
	// An outline names a section by its position, and a release keeps a clause
	// that names a heading. This heading is both, so the release stores the
	// outline ID as sent.
	const id, governs = "design-route-rules", "\n\n```conveyor:governs\n- repo: conveyor\n  paths:\n    - internal/httpapi/**\n```"
	document, first, err := f.store.CreateSystemDesign(f.ctx, core.SystemDesign{ID: id, Title: "Route rules", Category: "Architecture"}, core.SystemDesignVersion{Content: "# Route rules\n\n## S1\n\nA person confirms a design." + governs, Origin: core.SystemDesignOriginOperator})
	if err != nil {
		f.t.Fatal(err)
	}
	if _, _, err = f.store.ConfirmSystemDesignVersion(f.ctx, document.ID, first.Version); err != nil {
		f.t.Fatal(err)
	}
	next, err := f.store.ProposeSystemDesignVersion(f.ctx, core.SystemDesignVersion{DocumentID: id, Content: "# Route rules\n\n## S1\n\nAn operator confirms a design." + governs, Origin: core.SystemDesignOriginOperator})
	if err != nil || next.Version != 2 {
		f.t.Fatalf("proposed design version=%+v err=%v", next, err)
	}
	_, sections := docsection.Parse(first.Content)
	at := slices.IndexFunc(sections, func(section docsection.Section) bool { return section.Heading == "S1" })
	if at < 0 {
		f.t.Fatalf("outline=%+v, want the section S1", sections)
	}
	return taskRouteRulesPending{
		citation: map[string]any{"document_id": id, "cited_version": 1, "statement_or_section_id": sections[at].ID},
		stored:   core.WorkOrderAuthorityConflictCitation{DocumentID: id, CitedVersion: 1, StatementOrSectionID: "s1"},
		item:     "/v1/system-designs/" + id + "/versions/2", ifMatch: `"1"`,
		settled: func(records taskRouteRulesRecords, confirmed bool, by string) bool {
			designs, versions := records["designs"].([]core.SystemDesign), records["versions of "+id].([]core.SystemDesignVersion)
			at := slices.IndexFunc(designs, func(design core.SystemDesign) bool { return design.ID == id })
			if at < 0 || len(versions) != 2 || !versions[0].Confirmed || versions[0].Version != 1 || versions[1].Version != 2 {
				return false
			}
			if confirmed {
				return designs[at].CurrentVersion == 2 && versions[1].Confirmed && versions[1].ConfirmedBy == by && !versions[1].Dismissed
			}
			return designs[at].CurrentVersion == 1 && versions[1].Dismissed && versions[1].DismissedBy == by && !versions[1].Confirmed
		},
	}
}

func (f *taskRouteRulesFixture) pendingDecision() taskRouteRulesPending {
	f.t.Helper()
	current, err := f.store.ProposeDecision(f.ctx, core.Decision{Statement: "Keep the queue order.\n\n1. New work waits.", Context: "Fixture.", AlternativesRejected: "None.", Origin: core.DecisionOriginOperator})
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err = f.store.ConfirmDecision(f.ctx, current.ID); err != nil {
		f.t.Fatal(err)
	}
	next, err := f.store.ProposeDecision(f.ctx, core.Decision{Statement: "Change the queue order.\n\n1. Old work waits.", Context: "Fixture.", AlternativesRejected: "None.", Supersedes: current.ID, Origin: core.DecisionOriginOperator})
	if err != nil || next.ID == current.ID {
		f.t.Fatalf("proposed decision=%+v err=%v", next, err)
	}
	return taskRouteRulesPending{
		citation: map[string]any{"document_id": current.ID, "statement_or_section_id": "1"},
		stored:   core.WorkOrderAuthorityConflictCitation{DocumentID: current.ID, StatementOrSectionID: "1"},
		item:     "/v1/decisions/" + next.ID,
		settled: func(records taskRouteRulesRecords, confirmed bool, by string) bool {
			decisions := records["decisions"].([]core.Decision)
			if len(decisions) != 2 || decisions[0].ID != current.ID || decisions[1].ID != next.ID {
				return false
			}
			if confirmed {
				return decisions[0].Status == core.DecisionSuperseded && decisions[0].SupersededBy == next.ID && decisions[1].Status == core.DecisionConfirmed && decisions[1].ConfirmedBy == by
			}
			return decisions[0].Status == core.DecisionConfirmed && decisions[0].SupersededBy == "" && decisions[1].Status == core.DecisionDismissed && decisions[1].DismissedBy == by
		},
	}
}

// Confirming and dismissing a document needs confirm_documents also when a
// checkpoint cites the document: a citation grants no right to confirm
// (req-260820-394cac REQ-5; req-accounts-and-membership REQ-2).
func TestTaskRouteRulesCheckpoint(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		pending func(f *taskRouteRulesFixture) taskRouteRulesPending
		confirm bool
	}{
		{"reqConfirm", (*taskRouteRulesFixture).pendingRequirement, true},
		{"reqDismiss", (*taskRouteRulesFixture).pendingRequirement, false},
		{"designConfirm", (*taskRouteRulesFixture).pendingDesign, true},
		{"designDismiss", (*taskRouteRulesFixture).pendingDesign, false},
		{"decisionConfirm", (*taskRouteRulesFixture).pendingDecision, true},
		{"decisionDismiss", (*taskRouteRulesFixture).pendingDecision, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newTaskRouteRulesFixture(t)
			executor, operator := f.user("usr_executor", core.WorkspaceRoleExecutor), f.user("usr_operator", core.WorkspaceRoleOperator)
			pending := test.pending(f)
			const taskID, session, request = "gov-task-checkpoint", "checkpoint-session", "Decide the conflict."
			orderID := f.order("checkpoint", core.StageImplement)
			f.claimRun(orderID, "usr_executor", session)
			if text, isErr := f.call(executor, "release_work_order", map[string]any{
				"workspace_id": governanceWorkspace, "work_order_id": orderID, "session_id": session, "reason": core.WorkOrderReleaseReasonOperatorCheckpointReached,
				"checkpoint": map[string]any{"decision_request": request, "class": core.WorkOrderCheckpointClassAuthorityConflict, "citations": []any{pending.citation}},
			}); isErr {
				t.Fatalf("release: %s", text)
			}
			order, err := f.store.GetWorkOrder(f.ctx, orderID)
			if err != nil {
				t.Fatal(err)
			}
			if want := (core.WorkOrderCheckpoint{DecisionRequest: request, Class: core.WorkOrderCheckpointClassAuthorityConflict, Citations: []core.WorkOrderAuthorityConflictCitation{pending.stored}}); order.State != core.WorkOrderQueued || order.SessionID != "" || order.Checkpoint == nil || !reflect.DeepEqual(*order.Checkpoint, want) {
				t.Fatalf("order=%+v checkpoint=%+v, want a released order with %+v", order, order.Checkpoint, want)
			}

			act, ifMatch := "/dismiss", ""
			if test.confirm {
				act, ifMatch = "/confirm", pending.ifMatch
			}
			decide := append(slices.Clone(taskRouteRulesGrouped), core.CapabilityConfirmDocuments)
			before := f.records(taskID)
			f.requireSeeded(before, "orders", "events", "pending documents", "document events", "links")

			restore := f.withhold("usr_operator", core.CapabilityConfirmDocuments)
			f.requireRefused("operator without confirm_documents", f.send(operator, http.MethodPost, pending.item+act, "", ifMatch), decide...)
			f.requireUnchangedRecords("operator without confirm_documents", taskID, before)

			restore()
			f.requireAdmitted("operator", f.send(operator, http.MethodPost, pending.item+act, "", ifMatch), decide...)
			after := f.requireChanged("operator", taskID, before, "pending documents", "document events")
			if !pending.settled(after, test.confirm, store.UserActorID("usr_operator")) {
				t.Errorf("operator: requirements=%+v designs=%+v decisions=%+v changed=%v, want the stored decision", after["requirements"], after["designs"], after["decisions"], before.changed(after))
			}
		})
	}
}

// Changing the recovery bound and window needs manage_workspace on both
// configuration routes (req-bounded-automatic-recovery REQ-5;
// req-accounts-and-membership REQ-2).
func TestTaskRouteRulesRecovery(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, path string
		asked      []core.Capability
	}{
		{"current", "/v1/workspace/config", append(slices.Clone(taskRouteRulesGrouped), core.CapabilityManageWorkspace)},
		{"scoped", "/v1/workspaces/" + governanceWorkspace + "/config", append(slices.Clone(taskRouteRulesResolved), core.CapabilityManageWorkspace)},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newTaskRouteRulesFixture(t)
			maintainer, operator := f.user("usr_maintainer", core.WorkspaceRoleMaintainer), f.user("usr_operator", core.WorkspaceRoleOperator)
			document := contextualWorkspaceDocument()
			document.Recovery = config.DefaultRecoveryPolicy()
			backend := &fakeWorkspaceConfigStore{record: config.VersionedDocument{Document: document, Version: 7}}
			f.server.ConfigStore = backend
			f.server.Deployment = &config.Config{Workspace: governanceWorkspace, Database: config.Database{Backend: "memory"}}
			const body = `{"document":{"recovery":{"automatic_recoveries":3,"window":"6h"}}}`
			before := taskRouteRulesCopy(backend.record)
			if stored := before.Document.Recovery; stored.AutomaticRecoveries != 2 || stored.WindowText != "24h" {
				t.Fatalf("stored recovery=%+v, want 2 in 24h", stored)
			}

			f.requireRefused("maintainer", f.send(maintainer, http.MethodPut, test.path, body, `"7"`), test.asked...)
			if backend.updates != 0 || !reflect.DeepEqual(backend.record, before) {
				t.Errorf("maintainer changed the stored configuration: updates=%d\nbefore=%+v\nafter=%+v", backend.updates, before, backend.record)
			}

			f.requireAdmitted("operator", f.send(operator, http.MethodPut, test.path, body, `"7"`), test.asked...)
			if stored := backend.record.Document.Recovery; backend.updates != 1 || backend.record.Version != 8 || stored.AutomaticRecoveries != 3 || stored.WindowText != "6h" {
				t.Errorf("operator: updates=%d version=%d recovery=%+v, want one update to version 8 with 3 in 6h", backend.updates, backend.record.Version, stored)
			}
		})
	}
}
