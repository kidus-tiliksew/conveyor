package httpapi

// Admission, read, and failure-log rules of the agent connection that only
// code holds: which capability each tool needs, what a refused call may do
// first, what a read may return, and what a failed call may log
// (component-mcp-protocol; req-accounts-and-membership REQ-5;
// req-security-boundaries REQ-3). Every caller here is a person. Calls enter
// callMCPTool with a fresh request, and roles are decided by the in-memory
// membership fixtures.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/go-chi/chi/v5/middleware"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/pack"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/testimage"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

// f41292Capabilities is the expected capability of every listed tool. It is
// written by hand and never built from mcpCapabilities, so a changed mapping
// has something to disagree with.
var f41292Capabilities = map[string]core.Capability{
	"get_board":             core.CapabilityViewWorkspace,
	"get_crate":             core.CapabilityViewWorkspace,
	"get_decision":          core.CapabilityViewWorkspace,
	"get_document":          core.CapabilityViewWorkspace,
	"get_lineage":           core.CapabilityViewWorkspace,
	"get_task":              core.CapabilityViewWorkspace,
	"get_task_context":      core.CapabilityViewWorkspace,
	"get_task_status":       core.CapabilityViewWorkspace,
	"list_crates":           core.CapabilityViewWorkspace,
	"list_decisions":        core.CapabilityViewWorkspace,
	"list_document_events":  core.CapabilityViewWorkspace,
	"list_documents":        core.CapabilityViewWorkspace,
	"list_environments":     core.CapabilityViewWorkspace,
	"list_feedback_reports": core.CapabilityViewWorkspace,
	"list_operator_inbox":   core.CapabilityViewWorkspace,
	"list_repositories":     core.CapabilityViewWorkspace,
	"list_task_events":      core.CapabilityViewWorkspace,
	"list_tasks":            core.CapabilityViewWorkspace,
	"list_work_orders":      core.CapabilityViewWorkspace,
	"list_workspaces":       core.CapabilityViewWorkspace,
	"search_documents":      core.CapabilityViewWorkspace,

	"get_stage_preferences": core.CapabilityViewWorkspace,
	"set_stage_preference":  core.CapabilityViewWorkspace,

	"await_review":               core.CapabilityClaimWork,
	"claim_work_order":           core.CapabilityClaimWork,
	"get_work_order":             core.CapabilityClaimWork,
	"read_artifact":              core.CapabilityClaimWork,
	"read_review_material":       core.CapabilityClaimWork,
	"refresh_work_order_context": core.CapabilityClaimWork,
	"release_work_order":         core.CapabilityClaimWork,
	"renew_work_order":           core.CapabilityClaimWork,
	"report_progress":            core.CapabilityClaimWork,
	"report_usage":               core.CapabilityClaimWork,
	"request_plan_revision":      core.CapabilityClaimWork,
	"submit_for_review":          core.CapabilityClaimWork,
	"submit_plan":                core.CapabilityClaimWork,
	"submit_review_summary":      core.CapabilityClaimWork,
	"submit_review_verdict":      core.CapabilityClaimWork,
	"submit_risk_rating":         core.CapabilityClaimWork,
	"upload_transcript":          core.CapabilityClaimWork,

	"upload_implementer_evidence": core.CapabilityClaimWork,

	"get_evidence_schemas":             core.CapabilityViewWorkspace,
	"get_verification_context":         core.CapabilityViewWorkspace,
	"get_verification_publication":     core.CapabilityViewWorkspace,
	"read_verification_evidence":       core.CapabilityViewWorkspace,
	"prepare_verification":             core.CapabilityClaimWork,
	"prepare_verification_operation":   core.CapabilityClaimWork,
	"reconcile_verification_operation": core.CapabilityClaimWork,
	"register_verification_obligation": core.CapabilityClaimWork,
	"report_verification_outcome":      core.CapabilityClaimWork,
	"start_verification_attempt":       core.CapabilityClaimWork,
	"submit_verification":              core.CapabilityClaimWork,
	"submit_verification_evidence":     core.CapabilityClaimWork,
	"upload_verification_artifact":     core.CapabilityClaimWork,

	"create_task":         core.CapabilityCreateTasks,
	"set_assignee":        core.CapabilitySetAssignee,
	"add_task_dependency": core.CapabilityOperateGates,
	"attach_task_branch":  core.CapabilityOperateGates,
	"edit_task":           core.CapabilityOperateGates,
	"attach_task_plan":    core.CapabilityOperateGates,

	"get_forum_thread":     core.CapabilityViewWorkspace,
	"list_forum_threads":   core.CapabilityViewWorkspace,
	"list_subforums":       core.CapabilityViewWorkspace,
	"create_forum_comment": core.CapabilityForumParticipate,
	"create_forum_thread":  core.CapabilityForumParticipate,

	"create_interview": core.CapabilityProposeDocuments,
	"get_interview":    core.CapabilityProposeDocuments,
	"list_interviews":  core.CapabilityProposeDocuments,
	"save_interview":   core.CapabilityProposeDocuments,

	"propose_verification_kit": core.CapabilityProposeDocuments,

	"propose_environment_change": core.CapabilityProposeDocuments,
	"put_reference_document":     core.CapabilityManageReferenceDocuments,
	"list_environment_proposals": core.CapabilityViewWorkspace,
}

// f41292Check is one workspace authorization and its answer.
type f41292Check struct {
	user, workspace string
	capability      core.Capability
	allowed         bool
	err             error
}

// f41292Members records every workspace authorization in order and passes it to
// the wrapped fixture. failAt makes the numbered check fail with failure.
type f41292Members struct {
	store.MembershipStore
	checks  []f41292Check
	failAt  int
	failure error
	onCheck func(f41292Check)
}

func (m *f41292Members) AuthorizeWorkspace(ctx context.Context, user, workspace string, capability core.Capability) (bool, error) {
	check := f41292Check{user: user, workspace: workspace, capability: capability}
	if m.failure != nil && len(m.checks)+1 == m.failAt {
		check.err = m.failure
	} else {
		check.allowed, check.err = m.MembershipStore.AuthorizeWorkspace(ctx, user, workspace, capability)
	}
	m.checks = append(m.checks, check)
	if m.onCheck != nil {
		m.onCheck(check)
	}
	return check.allowed, check.err
}

// f41292Watch puts a recorder in front of the server's membership store.
func f41292Watch(s *Server) *f41292Members {
	members := &f41292Members{MembershipStore: s.Memberships}
	s.Memberships = members
	return members
}

// take returns the checks since the last take.
func (m *f41292Members) take() []f41292Check {
	checks := m.checks
	m.checks = nil
	return checks
}

func f41292Person(id string) core.AuthenticatedCredential {
	return core.AuthenticatedCredential{ID: "pat-" + id, OwnerUserID: id, Kind: core.CredentialUser, Scope: core.CredentialScopeUser}
}

// f41292Call runs one tool call under a fresh request of credential.
func f41292Call(t *testing.T, s *Server, credential core.AuthenticatedCredential, tool string, args map[string]any) (any, error) {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	request = request.WithContext(withCredentialActor(t.Context(), credential))
	return s.callMCPTool(request, tool, maps.Clone(args))
}

func f41292JSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func f41292Page(t *testing.T, result any, err error) mcpReadPage {
	t.Helper()
	page, ok := result.(mcpReadPage)
	if err != nil || !ok {
		t.Fatalf("read result=%T err=%v, want a page", result, err)
	}
	return page
}

func f41292IDs(t *testing.T, page mcpReadPage) []string {
	t.Helper()
	ids := []string{}
	for index := range page.Items {
		ids = append(ids, readItem(t, page, index)["id"].(string))
	}
	return ids
}

// TestMCPAdmissionF41292Tools holds the one capability table: every listed tool
// has exactly the expected capability, and each dispatcher that checks a
// capability itself asks for that same one.
func TestMCPAdmissionF41292Tools(t *testing.T) {
	t.Run("sets", func(t *testing.T) {
		f := newGovernanceAuthFixture(t)
		token := f.user("f41292-lister", core.WorkspaceRoleViewer)
		request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		request.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		f.handler.ServeHTTP(response, request)
		var listed struct {
			Result struct {
				Tools []struct {
					Name string `json:"name"`
				} `json:"tools"`
			} `json:"result"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &listed); err != nil || len(listed.Result.Tools) == 0 {
			t.Fatalf("tools/list status=%d err=%v body=%s", response.Code, err, response.Body.String())
		}
		advertised := map[string]bool{}
		for _, tool := range listed.Result.Tools {
			if advertised[tool.Name] {
				t.Errorf("%s advertised twice", tool.Name)
			}
			advertised[tool.Name] = true
			if _, ok := f41292Capabilities[tool.Name]; !ok {
				t.Errorf("%s has no expected capability in this test", tool.Name)
			}
			if _, ok := mcpCapabilities[tool.Name]; !ok {
				t.Errorf("%s missing from the capability table", tool.Name)
			}
		}
		for name := range f41292Capabilities {
			if !advertised[name] {
				t.Errorf("%s expected but not advertised", name)
			}
			if _, ok := mcpCapabilities[name]; !ok {
				t.Errorf("%s expected but not in the capability table", name)
			}
		}
		for name := range mcpCapabilities {
			if !advertised[name] {
				t.Errorf("%s not advertised", name)
			}
			if _, ok := f41292Capabilities[name]; !ok {
				t.Errorf("%s mapped but not expected", name)
			}
		}
	})

	t.Run("values", func(t *testing.T) {
		for _, name := range slices.Sorted(maps.Keys(f41292Capabilities)) {
			want := f41292Capabilities[name]
			if mapped, asked := mcpCapabilities[name], mcpCapability(name); mapped != want || asked != want {
				t.Errorf("%s want %s, table has %q and mcpCapability answers %q", name, want, mapped, asked)
			}
		}
	})

	t.Run("forum", func(t *testing.T) {
		h := newForumHarness(t)
		thread := h.thread(h.tokens[core.WorkspaceRoleExecutor], "F41292", "Body")["id"].(string)
		members := f41292Watch(h.server)
		person := f41292Person(h.users[core.WorkspaceRoleExecutor])
		for _, tool := range []struct {
			name string
			want core.Capability
			args map[string]any
		}{
			{"list_subforums", core.CapabilityViewWorkspace, map[string]any{"workspace_id": "alpha"}},
			{"list_forum_threads", core.CapabilityViewWorkspace, map[string]any{"workspace_id": "alpha"}},
			{"get_forum_thread", core.CapabilityViewWorkspace, map[string]any{"workspace_id": "alpha", "thread_id": thread}},
			{"create_forum_thread", core.CapabilityForumParticipate, map[string]any{"workspace_id": "alpha", "subforum_id": "default-general", "title": "Title", "body": "Body"}},
			{"create_forum_comment", core.CapabilityForumParticipate, map[string]any{"workspace_id": "alpha", "thread_id": thread, "body": "Reply"}},
		} {
			members.take()
			result, err := f41292Call(t, h.server, person, tool.name, tool.args)
			want := []f41292Check{{user: person.OwnerUserID, workspace: "alpha", capability: tool.want, allowed: true}}
			if checks := members.take(); !reflect.DeepEqual(checks, want) {
				t.Errorf("%s missing %s: checks=%+v", tool.name, tool.want, checks)
			}
			if err != nil || result == nil {
				t.Errorf("%s with valid arguments: result=%v err=%v", tool.name, result, err)
			}
		}
	})

	t.Run("verify", func(t *testing.T) {
		f := newGovernanceAuthFixture(t)
		f.user("f41292-verifier", core.WorkspaceRoleExecutor)
		person := f41292Person("f41292-verifier")
		members := f41292Watch(f.server)
		wants := map[string]core.Capability{
			"get_verification_context": core.CapabilityViewWorkspace, "get_evidence_schemas": core.CapabilityViewWorkspace,
			"read_verification_evidence": core.CapabilityViewWorkspace, "get_verification_publication": core.CapabilityViewWorkspace,
		}
		for _, name := range []string{
			"prepare_verification", "prepare_verification_operation", "reconcile_verification_operation",
			"register_verification_obligation", "report_verification_outcome", "start_verification_attempt",
			"submit_verification", "submit_verification_evidence", "upload_verification_artifact",
		} {
			wants[name] = core.CapabilityClaimWork
		}
		if len(wants) != 13 || len(wants) != len(verificationTools) {
			t.Fatalf("%d verification tools expected, %d registered", len(wants), len(verificationTools))
		}
		for _, name := range slices.Sorted(maps.Keys(wants)) {
			members.take()
			// Past admission each call but the schema read ends in a refusal
			// of its own, because the request names no order.
			result, err := f41292Call(t, f.server, person, name, map[string]any{"workspace_id": governanceWorkspace})
			want := []f41292Check{
				{user: person.OwnerUserID, workspace: governanceWorkspace, capability: core.CapabilityViewWorkspace, allowed: true},
				{user: person.OwnerUserID, workspace: governanceWorkspace, capability: wants[name], allowed: true},
			}
			if checks := members.take(); !reflect.DeepEqual(checks, want) {
				t.Errorf("%s missing %s: checks=%+v", name, wants[name], checks)
			}
			if name == "get_evidence_schemas" && (err != nil || result == nil) {
				t.Errorf("%s result=%v err=%v, want the schemas", name, result, err)
			}
		}
	})

	t.Run("summary", func(t *testing.T) {
		f := newGovernanceAuthFixture(t)
		f.user("f41292-author", core.WorkspaceRoleExecutor)
		person := f41292Person("f41292-author")
		members := f41292Watch(f.server)
		// The call names no task, so it ends in a refusal after admission.
		_, _ = f41292Call(t, f.server, person, "submit_review_summary", map[string]any{"workspace_id": governanceWorkspace, "review_round": float64(1)})
		want := []f41292Check{
			{user: person.OwnerUserID, workspace: governanceWorkspace, capability: core.CapabilityViewWorkspace, allowed: true},
			{user: person.OwnerUserID, workspace: governanceWorkspace, capability: core.CapabilityClaimWork, allowed: true},
		}
		if checks := members.take(); !reflect.DeepEqual(checks, want) {
			t.Fatalf("submit_review_summary missing claim_work: checks=%+v", checks)
		}
	})
}

// f41292Role is a person named by the role they hold.
type f41292Role struct {
	name   string
	person core.AuthenticatedCredential
}

// f41292RoleSetup is one server with a person who holds a capability and one
// who does not.
type f41292RoleSetup struct {
	server    *Server
	workspace string
	args      map[string]any
	// admitted lists the roles that hold the capability, lowest first.
	admitted []f41292Role
	refused  f41292Role
	// untouched fails when a refused call changed state, and applied fails
	// when an admitted call did not do its work.
	untouched func(t *testing.T)
	applied   func(t *testing.T, result any)
}

// TestMCPAdmissionF41292Roles admits a role that holds each capability and
// refuses one that lacks it, with one tool for each capability.
func TestMCPAdmissionF41292Roles(t *testing.T) {
	governance := func(t *testing.T, admitted, refused core.WorkspaceRole) (*governanceAuthFixture, f41292RoleSetup) {
		f := newGovernanceAuthFixture(t)
		f.user("f41292-in", admitted)
		f.user("f41292-out", refused)
		return f, f41292RoleSetup{
			server: f.server, workspace: governanceWorkspace,
			admitted: []f41292Role{{string(admitted), f41292Person("f41292-in")}},
			refused:  f41292Role{string(refused), f41292Person("f41292-out")},
		}
	}
	for _, row := range []struct {
		name, tool string
		capability core.Capability
		// preliminary marks a tool that resolves the workspace under
		// view_workspace before it asks for its own capability.
		preliminary bool
		setup       func(t *testing.T) f41292RoleSetup
	}{
		{name: "view", tool: "list_repositories", capability: core.CapabilityViewWorkspace, setup: func(t *testing.T) f41292RoleSetup {
			s, _ := newMCPReadFixture(t)
			setup := f41292RoleSetup{
				server: s, workspace: "demo",
				args: map[string]any{"workspace_id": "demo"},
				// Every member role holds view_workspace, so only a person
				// with no role lacks it.
				refused:   f41292Role{"nonmember", f41292Person("denied")},
				untouched: func(*testing.T) {},
				applied: func(t *testing.T, result any) {
					if page := f41292Page(t, result, nil); page.Total != 1 || readItem(t, page, 0)["name"] != "conveyor" {
						t.Fatalf("repositories=%+v", page)
					}
				},
			}
			roles := s.Memberships.(*membershipFixture).roles
			for _, role := range []core.WorkspaceRole{core.WorkspaceRoleViewer, core.WorkspaceRoleExecutor, core.WorkspaceRoleContributor, core.WorkspaceRoleMaintainer, core.WorkspaceRoleOperator} {
				roles["f41292-"+string(role)] = map[string]core.WorkspaceRole{"demo": role}
				setup.admitted = append(setup.admitted, f41292Role{string(role), f41292Person("f41292-" + string(role))})
			}
			return setup
		}},
		{name: "claim", tool: "claim_work_order", capability: core.CapabilityClaimWork, preliminary: true, setup: func(t *testing.T) f41292RoleSetup {
			f, setup := governance(t, core.WorkspaceRoleExecutor, core.WorkspaceRoleViewer)
			orderID := f.order("f41292", core.StageImplement)
			before := f.snapshot(orderID)
			setup.args = f41292ClaimArgs(orderID)
			setup.untouched = func(t *testing.T) { f.requireUnchanged("refused claim", before) }
			setup.applied = func(t *testing.T, _ any) {
				if order, err := f.store.GetWorkOrder(f.ctx, orderID); err != nil || order.State != core.WorkOrderClaimed || order.SessionID != "f41292-session" {
					t.Fatalf("claimed order=%+v err=%v", order, err)
				}
			}
			return setup
		}},
		{name: "create", tool: "create_task", capability: core.CapabilityCreateTasks, preliminary: true, setup: func(t *testing.T) f41292RoleSetup {
			f := newSessionIntakeFixture(t)
			return f41292RoleSetup{
				server: f.server, workspace: "alpha",
				args:      intakeArgs("f41292-create", nil),
				admitted:  []f41292Role{{"maintainer", f41292Person(intakeOwner(core.WorkspaceRoleMaintainer))}},
				refused:   f41292Role{"contributor", f41292Person(intakeOwner(core.WorkspaceRoleContributor))},
				untouched: func(t *testing.T) { f.requireNoSideEffects(t, "refused create", 0, 0, 0) },
				applied: func(t *testing.T, _ any) {
					if count := f.taskCount(t); count != 1 {
						t.Fatalf("tasks after an admitted create=%d", count)
					}
				},
			}
		}},
		{name: "assign", tool: "set_assignee", capability: core.CapabilitySetAssignee, preliminary: true, setup: func(t *testing.T) f41292RoleSetup {
			f, setup := governance(t, core.WorkspaceRoleMaintainer, core.WorkspaceRoleContributor)
			// The call clears the assignee, because the fixture's store holds
			// no members to assign.
			const taskID = "f41292-assigned"
			if err := f.store.CreateTask(f.ctx, core.Task{ID: taskID, Workspace: governanceWorkspace, Repo: "conveyor", State: core.TaskQueued, Assignee: &core.TaskAssignee{UserID: "f41292-in"}}); err != nil {
				t.Fatal(err)
			}
			setup.args = map[string]any{"workspace_id": governanceWorkspace, "task_id": taskID, "assignee_user_id": ""}
			setup.untouched = func(t *testing.T) {
				if task, err := f.store.GetTask(f.ctx, taskID); err != nil || task.Assignee == nil || task.Assignee.UserID != "f41292-in" {
					t.Fatalf("task after a refused assign=%+v err=%v", task, err)
				}
			}
			setup.applied = func(t *testing.T, _ any) {
				if task, err := f.store.GetTask(f.ctx, taskID); err != nil || task.Assignee != nil {
					t.Fatalf("task after an admitted assign=%+v err=%v", task, err)
				}
			}
			return setup
		}},
		{name: "gates", tool: "add_task_dependency", capability: core.CapabilityOperateGates, preliminary: true, setup: func(t *testing.T) f41292RoleSetup {
			f, setup := governance(t, core.WorkspaceRoleMaintainer, core.WorkspaceRoleContributor)
			orderID, otherID := f.order("f41292", core.StageImplement), f.order("f41292-other", core.StageImplement)
			before, other := f.snapshot(orderID), f.snapshot(otherID)
			setup.args = map[string]any{"workspace_id": governanceWorkspace, "task_id": before.task.ID, "depends_on_task_id": other.task.ID, "reason": "ordering", "request_id": "f41292-dependency"}
			setup.untouched = func(t *testing.T) { f.requireUnchanged("refused dependency", before) }
			setup.applied = func(t *testing.T, _ any) {
				task, err := f.store.GetTask(f.ctx, before.task.ID)
				if err != nil || !slices.ContainsFunc(task.Dependencies, func(relation core.TaskRelation) bool { return relation.ID == other.task.ID }) {
					t.Fatalf("dependent task=%+v err=%v", task, err)
				}
			}
			return setup
		}},
		{name: "post", tool: "create_forum_thread", capability: core.CapabilityForumParticipate, setup: func(t *testing.T) f41292RoleSetup {
			h := newForumHarness(t)
			threads := func(t *testing.T) int {
				t.Helper()
				return int(h.mcpOK(h.operator(), "list_forum_threads", map[string]any{"workspace_id": "alpha"})["total"].(float64))
			}
			return f41292RoleSetup{
				server: h.server, workspace: "alpha",
				args:     map[string]any{"workspace_id": "alpha", "subforum_id": "default-general", "title": "Title", "body": "Body"},
				admitted: []f41292Role{{"executor", f41292Person(h.users[core.WorkspaceRoleExecutor])}},
				refused:  f41292Role{"viewer", f41292Person(h.users[core.WorkspaceRoleViewer])},
				untouched: func(t *testing.T) {
					if count := threads(t); count != 0 {
						t.Fatalf("threads after a refused post=%d", count)
					}
				},
				applied: func(t *testing.T, _ any) {
					if count := threads(t); count != 1 {
						t.Fatalf("threads after an admitted post=%d", count)
					}
				},
			}
		}},
	} {
		t.Run(row.name, func(t *testing.T) {
			setup := row.setup(t)
			members := f41292Watch(setup.server)
			checks := func(person core.AuthenticatedCredential, allowed bool) []f41292Check {
				var want []f41292Check
				if row.preliminary {
					want = append(want, f41292Check{user: person.OwnerUserID, workspace: setup.workspace, capability: core.CapabilityViewWorkspace, allowed: true})
				}
				return append(want, f41292Check{user: person.OwnerUserID, workspace: setup.workspace, capability: row.capability, allowed: allowed})
			}
			refuse := func() {
				role, person := setup.refused.name, setup.refused.person
				members.take()
				result, err := f41292Call(t, setup.server, person, row.tool, setup.args)
				got := members.take()
				// The answer to the last check decides admission. A service
				// behind it can refuse the same person for its own reasons.
				if err == nil || result != nil || len(got) != 0 && got[len(got)-1].allowed {
					t.Fatalf("%s admitted to %s: result=%v err=%v checks=%+v", role, row.name, result, err, got)
				}
				if want := checks(person, false); !reflect.DeepEqual(got, want) || !errors.Is(err, errWorkspaceNotVisible) {
					t.Fatalf("%s refused %s: checks=%+v want %+v, err=%v", role, row.name, got, want, err)
				}
				setup.untouched(t)
			}
			// The refused person calls first, on state no call has changed. The
			// view row has no state to change and starts with the members.
			if row.name != "view" {
				refuse()
			}
			for _, role := range setup.admitted {
				members.take()
				result, err := f41292Call(t, setup.server, role.person, row.tool, setup.args)
				if got, want := members.take(), checks(role.person, true); err != nil || !reflect.DeepEqual(got, want) {
					t.Fatalf("%s denied %s: err=%v checks=%+v want %+v", role.name, row.name, err, got, want)
				}
				setup.applied(t, result)
			}
			if row.name == "view" {
				refuse()
			}
		})
	}
}

func f41292ClaimArgs(orderID string) map[string]any {
	return map[string]any{
		"workspace_id": governanceWorkspace, "work_order_id": orderID, "session_id": "f41292-session", "client_token": "f41292-client",
		"agent": "codex", "model": "model", "lease_seconds": float64(3600),
	}
}

// TestMCPAdmissionF41292Unknown closes a name that maps to no capability. The
// workspace is resolved first, so the answer never tells a person outside it
// which names exist.
func TestMCPAdmissionF41292Unknown(t *testing.T) {
	const unmapped = "f41292_unmapped_tool"
	setup := func(t *testing.T) (*governanceAuthFixture, *f41292Members, core.AuthenticatedCredential) {
		f := newGovernanceAuthFixture(t)
		f.user("f41292-caller", core.WorkspaceRoleOperator)
		return f, f41292Watch(f.server), f41292Person("f41292-caller")
	}
	view := func(workspace string, allowed bool) []f41292Check {
		return []f41292Check{{user: "f41292-caller", workspace: workspace, capability: core.CapabilityViewWorkspace, allowed: allowed}}
	}
	wantUnknown := fmt.Sprintf("unknown tool %q", unmapped)

	t.Run("name", func(t *testing.T) {
		f, members, person := setup(t)
		result, err := f41292Call(t, f.server, person, unmapped, map[string]any{"workspace_id": governanceWorkspace})
		if checks := members.take(); !reflect.DeepEqual(checks, view(governanceWorkspace, true)) {
			t.Fatalf("unknown reached second authorization: checks=%+v err=%v", checks, err)
		}
		if result != nil || err == nil || err.Error() != wantUnknown {
			t.Fatalf("unmapped name: result=%v err=%v, want %s", result, err, wantUnknown)
		}
		// A mapped name of the same caller passes the same place.
		if result, err = f41292Call(t, f.server, person, "list_work_orders", map[string]any{"workspace_id": governanceWorkspace}); err != nil || result == nil {
			t.Fatalf("mapped name: result=%v err=%v", result, err)
		}
	})

	t.Run("scope", func(t *testing.T) {
		f, members, person := setup(t)
		result, err := f41292Call(t, f.server, person, unmapped, map[string]any{"workspace_id": "f41292-absent"})
		if result != nil || !errors.Is(err, errWorkspaceNotVisible) {
			t.Fatalf("unknown masked missing workspace: result=%v err=%v", result, err)
		}
		if checks := members.take(); !reflect.DeepEqual(checks, view("f41292-absent", false)) {
			t.Fatalf("missing workspace: checks=%+v", checks)
		}
		// The same name in the caller's own workspace gets past resolution.
		if result, err = f41292Call(t, f.server, person, unmapped, map[string]any{"workspace_id": governanceWorkspace}); result != nil || err == nil || err.Error() != wantUnknown {
			t.Fatalf("own workspace: result=%v err=%v, want %s", result, err, wantUnknown)
		}
	})
}

// f41292WriteStore reports when a task write starts.
type f41292WriteStore struct {
	store.Store
	onWrite func()
}

func (s f41292WriteStore) CreateTaskWithDependenciesAndContext(ctx context.Context, task core.Task, dependencies []string, attached store.TaskContextInput) error {
	s.onWrite()
	return s.Store.CreateTaskWithDependenciesAndContext(ctx, task, dependencies, attached)
}

// f41292RevokedCreate files a task without a title for a maintainer. The title
// hook runs after admission and before the store write, and removes the
// maintainer's role there. It proves that order and returns the stored task.
func f41292RevokedCreate(t *testing.T) (*sessionIntakeFixture, *f41292Members, core.AuthenticatedCredential, core.Task, *int) {
	t.Helper()
	f := newSessionIntakeFixture(t)
	owner := intakeOwner(core.WorkspaceRoleMaintainer)
	person := f41292Person(owner)
	members := f41292Watch(f.server)
	steps, writes := []string{}, 0
	members.onCheck = func(check f41292Check) {
		steps = append(steps, fmt.Sprintf("%s=%v", check.capability, check.allowed))
	}
	f.titleHook = func(context.Context, core.Task) (string, error) {
		f.members.setRole(owner, "alpha", "")
		allowed, err := f.members.AuthorizeWorkspace(context.Background(), owner, "alpha", core.CapabilityViewWorkspace)
		steps = append(steps, fmt.Sprintf("revoked: view_workspace=%v err=%v", allowed, err))
		return "Generated title", nil
	}
	f.server.Store = f41292WriteStore{Store: f.store, onWrite: func() {
		writes++
		steps = append(steps, "write")
	}}
	result, err := f41292Call(t, f.server, person, "create_task", intakeArgs("f41292-admitted", nil))
	if err != nil {
		t.Fatalf("admitted create lost: err=%v steps=%q", err, steps)
	}
	want := []string{"view_workspace=true", "create_tasks=true", "revoked: view_workspace=false err=<nil>", "write"}
	if !slices.Equal(steps, want) {
		t.Fatalf("steps=%q want %q", steps, want)
	}
	created := result.(map[string]any)
	id := created["task"].(core.Task).ID
	stored, err := f.store.GetTask(store.WithWorkspace(t.Context(), "alpha"), id)
	if created["created"] != true || id == "" || err != nil || stored.ID != id {
		t.Fatalf("admitted create: result=%+v stored=%+v err=%v", created, stored, err)
	}
	members.take()
	return f, members, person, stored, &writes
}

// TestMCPAdmissionF41292Revoke lets a call that passed admission finish after
// its caller loses the role, and refuses that caller's next call.
func TestMCPAdmissionF41292Revoke(t *testing.T) {
	t.Run("current", func(t *testing.T) {
		f, _, _, _, writes := f41292RevokedCreate(t)
		if count := f.taskCount(t); count != 1 || *writes != 1 {
			t.Fatalf("tasks=%d writes=%d after the admitted create", count, *writes)
		}
	})

	t.Run("next", func(t *testing.T) {
		f, members, person, stored, writes := f41292RevokedCreate(t)
		result, err := f41292Call(t, f.server, person, "create_task", intakeArgs("f41292-next", nil))
		want := []f41292Check{{user: person.OwnerUserID, workspace: "alpha", capability: core.CapabilityViewWorkspace, allowed: false}}
		if checks := members.take(); !reflect.DeepEqual(checks, want) {
			t.Fatalf("revoked caller passed resolution: checks=%+v err=%v", checks, err)
		}
		if result != nil || !errors.Is(err, errWorkspaceNotVisible) {
			t.Fatalf("revoked caller: result=%v err=%v", result, err)
		}
		after, err := f.store.GetTask(store.WithWorkspace(t.Context(), "alpha"), stored.ID)
		if count := f.taskCount(t); err != nil || count != 1 || *writes != 1 || !reflect.DeepEqual(after, stored) {
			t.Fatalf("refused create changed state: tasks=%d writes=%d err=%v\nbefore=%+v\nafter=%+v", count, *writes, err, stored, after)
		}
	})
}

// f41292ReadArgs holds valid arguments for every read tool, written by hand.
var f41292ReadArgs = map[string]map[string]any{
	"get_board":                  {},
	"get_crate":                  {"crate_id": "crate"},
	"get_decision":               {"decision_id": "DEC-1"},
	"get_document":               {"kind": "system_design", "document_id": "component-read"},
	"get_lineage":                {"root_type": "task", "root_id": "task"},
	"get_task":                   {"task_id": "task"},
	"get_task_context":           {"task_id": "task"},
	"list_crates":                {},
	"list_decisions":             {},
	"list_document_events":       {"kind": "system_design", "document_id": "component-read"},
	"list_documents":             {"kind": "system_design"},
	"list_environments":          {},
	"list_environment_proposals": {},
	"list_feedback_reports":      {},
	"list_operator_inbox":        {},
	"list_repositories":          {},
	"list_task_events":           {"task_id": "task"},
	"list_tasks":                 {},
	"list_workspaces":            {},
	"search_documents":           {"query": "read"},
}

// f41292MemberTrap counts the two membership calls a read may make. Any other
// call reaches the nil interface and panics.
type f41292MemberTrap struct {
	store.MembershipStore
	allow bool
	views []f41292Check
	lists int
}

func (m *f41292MemberTrap) AuthorizeWorkspace(_ context.Context, user, workspace string, capability core.Capability) (bool, error) {
	m.views = append(m.views, f41292Check{user: user, workspace: workspace, capability: capability, allowed: m.allow})
	return m.allow, nil
}

func (m *f41292MemberTrap) ListWorkspacesForUser(context.Context, string) ([]core.Workspace, error) {
	m.lists++
	return []core.Workspace{{ID: "demo", Name: "Demo"}}, nil
}

// f41292StoreTrap counts task page reads. Any other store call reaches the nil
// interface and panics.
type f41292StoreTrap struct {
	store.Store
	pages int
}

func (s *f41292StoreTrap) ListTaskPage(context.Context, store.TaskOperationsQuery) (store.TaskPage, error) {
	s.pages++
	return store.TaskPage{}, nil
}

// TestMCPAdmissionF41292Required makes every read tool name its workspace, and
// refuses one that does not before it reads anything.
func TestMCPAdmissionF41292Required(t *testing.T) {
	t.Run("schema", func(t *testing.T) {
		seen := []string{}
		for _, tool := range mcpReadTools() {
			name := tool["name"].(string)
			seen = append(seen, name)
			required, _ := tool["inputSchema"].(map[string]any)["required"].([]string)
			if !slices.Contains(required, "workspace_id") {
				t.Errorf("%s read lacks required workspace_id: required=%q", name, required)
			}
		}
		slices.Sort(seen)
		if want := slices.Sorted(maps.Keys(f41292ReadArgs)); !slices.Equal(seen, want) {
			t.Errorf("read tools=%q want %q", seen, want)
		}
	})

	t.Run("call", func(t *testing.T) {
		s, _ := newMCPReadFixture(t)
		members, data, configs := &f41292MemberTrap{}, &f41292StoreTrap{}, 0
		provider := s.ConfigProvider
		s.Memberships, s.Store = members, data
		s.ConfigProvider = func(ctx context.Context) (*config.Config, error) {
			configs++
			return provider(ctx)
		}
		person := f41292Person("reader")
		// A trap that no counter expects panics, which is a read too.
		call := func(name string, args map[string]any) (result any, err error) {
			t.Helper()
			defer func() {
				if caught := recover(); caught != nil {
					t.Fatalf("%s read before workspace validation or permission: %v", name, caught)
				}
			}()
			return f41292Call(t, s, person, name, args)
		}
		for _, tool := range mcpReadTools() {
			name := tool["name"].(string)
			args, ok := f41292ReadArgs[name]
			if !ok {
				t.Fatalf("%s has no arguments in this test", name)
			}
			const want = "workspace_id is required"
			if _, _, _, err := validateMCPRead(name, args); err == nil || err.Error() != want {
				t.Fatalf("%s validation without a workspace=%v, want %s", name, err, want)
			}
			result, err := call(name, args)
			if members.lists+len(members.views)+data.pages+configs != 0 {
				t.Fatalf("%s read before workspace validation: views=%+v lists=%d pages=%d configs=%d", name, members.views, members.lists, data.pages, configs)
			}
			if result != nil || err == nil || err.Error() != want {
				t.Fatalf("%s without a workspace: result=%v err=%v, want %s", name, result, err, want)
			}

			// The same arguments with a workspace reach the permission check.
			named := maps.Clone(args)
			named["workspace_id"] = "demo"
			if _, _, _, err = validateMCPRead(name, named); err != nil {
				t.Fatalf("%s validation with a workspace: %v", name, err)
			}
			result, err = call(name, named)
			view := []f41292Check{{user: "reader", workspace: "demo", capability: core.CapabilityViewWorkspace}}
			if result != nil || !errors.Is(err, errWorkspaceNotVisible) || !reflect.DeepEqual(members.views, view) || members.lists+data.pages+configs != 0 {
				t.Fatalf("%s with a workspace: result=%v err=%v views=%+v lists=%d pages=%d configs=%d", name, result, err, members.views, members.lists, data.pages, configs)
			}
			members.views = nil
		}

		// An admitted read of each kind trips its counter, so a zero above
		// means that nothing was read.
		members.allow = true
		for _, name := range []string{"list_workspaces", "list_repositories", "list_tasks"} {
			if result, err := call(name, map[string]any{"workspace_id": "demo"}); err != nil || result == nil {
				t.Fatalf("admitted %s: result=%v err=%v", name, result, err)
			}
		}
		if members.lists != 1 || configs != 1 || data.pages != 1 {
			t.Fatalf("admitted reads: lists=%d configs=%d pages=%d, want one of each", members.lists, configs, data.pages)
		}
	})
}

// TestMCPAdmissionF41292Order fixes the order of the four read checks. The
// first row fails all four, and each later row repairs only the earliest
// failing check, so two checks that swap places change an answer.
func TestMCPAdmissionF41292Order(t *testing.T) {
	// A blank ID is not a missing one: the request context drops a credential
	// with no ID, and the class check then answers for it.
	credential := core.AuthenticatedCredential{ID: " ", Kind: retiredAgentKind, OwnerUserID: "denied", Scope: core.CredentialScopeUser}
	args := map[string]any{"workspace_id": "demo", "limit": float64(0)}
	for _, row := range []struct {
		name   string
		repair func()
		want   string
		lost   string
	}{
		{"class", func() {}, "list_repositories requires an operator-scoped user credential", "class lost to identity"},
		{"id", func() { credential.Kind = core.CredentialUser }, "list_repositories requires an identified credential", "identity lost to arguments"},
		{"args", func() { credential.ID = "denied-pat" }, "invalid limit", "arguments lost to view"},
		{"view", func() { args["limit"] = float64(1) }, errWorkspaceNotVisible.Error(), "denied read returned page"},
	} {
		// The repair runs outside the subtest, so a filtered run still
		// builds each row on the ones before it.
		row.repair()
		caller, callArgs := credential, maps.Clone(args)
		t.Run(row.name, func(t *testing.T) {
			s, _ := newMCPReadFixture(t)
			roles := s.Memberships.(*membershipFixture).roles
			members := f41292Watch(s)
			result, err := f41292Call(t, s, caller, "list_repositories", callArgs)
			if result != nil || err == nil || err.Error() != row.want {
				t.Fatalf("%s: result=%v err=%v, want %s", row.lost, result, err, row.want)
			}
			checks := members.take()
			if row.name != "view" {
				if len(checks) != 0 {
					t.Fatalf("%s refusal asked for a permission: %+v", row.name, checks)
				}
				return
			}
			view := f41292Check{user: "denied", workspace: "demo", capability: core.CapabilityViewWorkspace}
			if !errors.Is(err, errWorkspaceNotVisible) || !reflect.DeepEqual(checks, []f41292Check{view}) {
				t.Fatalf("view refusal: err=%v checks=%+v", err, checks)
			}
			// The last repair leaves no fault, and the read answers.
			roles["denied"] = map[string]core.WorkspaceRole{"demo": core.WorkspaceRoleViewer}
			result, err = f41292Call(t, s, caller, "list_repositories", callArgs)
			if page := f41292Page(t, result, err); page.Total != 1 || readItem(t, page, 0)["name"] != "conveyor" {
				t.Fatalf("granted read=%+v", page)
			}
			view.allowed = true
			if checks = members.take(); !reflect.DeepEqual(checks, []f41292Check{view}) {
				t.Fatalf("granted read checks=%+v", checks)
			}
		})
	}
}

// TestMCPAdmissionF41292Pages scopes list_workspaces to the workspace the call
// names, and rechecks every listed membership before a later page of the
// snapshot is served.
func TestMCPAdmissionF41292Pages(t *testing.T) {
	const unavailable = "snapshot unavailable: restart read"
	person := core.AuthenticatedCredential{ID: "reader-pat", OwnerUserID: "reader", Kind: core.CredentialUser, Scope: core.CredentialScopeUser}
	view := func(workspace string, allowed bool) f41292Check {
		return f41292Check{user: "reader", workspace: workspace, capability: core.CapabilityViewWorkspace, allowed: allowed}
	}
	// The reader can view demo, private, and zulu.
	setup := func(t *testing.T) (*Server, *lockedMembership, *f41292Members) {
		s, _, _, locked := newMCPCapacityFixture(t)
		locked.workspaces = append(locked.workspaces, core.Workspace{ID: "zulu", Name: "Zulu"})
		locked.setRole("reader", "zulu", core.WorkspaceRoleViewer)
		return s, locked, f41292Watch(s)
	}

	t.Run("scope", func(t *testing.T) {
		s, _, members := setup(t)
		args := map[string]any{"workspace_id": "demo", "limit": float64(1)}
		result, err := f41292Call(t, s, person, "list_workspaces", args)
		first := f41292Page(t, result, err)
		if checks := members.take(); !reflect.DeepEqual(checks, []f41292Check{view("demo", true)}) {
			t.Fatalf("first page checks=%+v", checks)
		}
		s.mcpReads.mu.Lock()
		scope := s.mcpReads.entries[first.Snapshot].workspace
		s.mcpReads.mu.Unlock()
		if scope != "demo" {
			t.Fatalf("snapshot not scoped to demo: %q", scope)
		}
		// The reader can view private, but the snapshot is not of it.
		args["snapshot"], args["workspace_id"] = first.Snapshot, "private"
		result, err = f41292Call(t, s, person, "list_workspaces", args)
		if result != nil || err == nil || err.Error() != unavailable {
			t.Fatalf("snapshot under private: result=%v err=%v", result, err)
		}
		if checks := members.take(); !reflect.DeepEqual(checks, []f41292Check{view("private", true)}) {
			t.Fatalf("private checks=%+v", checks)
		}
		args["workspace_id"] = "demo"
		result, err = f41292Call(t, s, person, "list_workspaces", args)
		if again := f41292Page(t, result, err); !reflect.DeepEqual(again, first) {
			t.Fatalf("snapshot under demo=%+v want %+v", again, first)
		}
	})

	// firstPages reads the page with demo and the page with private. Neither
	// holds zulu. It returns the arguments and the checks of the second page.
	firstPages := func(t *testing.T, s *Server, members *f41292Members) (map[string]any, []f41292Check) {
		t.Helper()
		result, err := f41292Call(t, s, person, "list_workspaces", map[string]any{"workspace_id": "demo", "limit": float64(1)})
		first := f41292Page(t, result, err)
		if first.Total != 3 || !slices.Equal(f41292IDs(t, first), []string{"demo"}) {
			t.Fatalf("first page=%+v", first)
		}
		members.take()
		next := map[string]any{"workspace_id": "demo", "limit": float64(1), "offset": float64(1), "snapshot": first.Snapshot}
		result, err = f41292Call(t, s, person, "list_workspaces", next)
		if second := f41292Page(t, result, err); second.Total != 3 || !slices.Equal(f41292IDs(t, second), []string{"private"}) {
			t.Fatalf("second page=%+v", second)
		}
		return next, members.take()
	}

	t.Run("recheck", func(t *testing.T) {
		s, locked, members := setup(t)
		next, served := firstPages(t, s, members)
		locked.setRole("reader", "zulu", "")
		result, err := f41292Call(t, s, person, "list_workspaces", next)
		if result != nil || err == nil || err.Error() != unavailable {
			t.Fatalf("stale page survived zulu removal: result=%v err=%v", result, err)
		}
		// Both reads of the snapshot asked about zulu, which neither page
		// holds: the first was allowed, and the second was not.
		for allowed, checks := range map[bool][]f41292Check{true: served, false: members.take()} {
			want := []f41292Check{view("demo", true), view("demo", true), view("private", true), view("zulu", allowed)}
			if !reflect.DeepEqual(checks, want) {
				t.Fatalf("recheck checks=%+v want %+v", checks, want)
			}
		}
	})

	t.Run("fresh", func(t *testing.T) {
		s, locked, members := setup(t)
		firstPages(t, s, members)
		locked.setRole("reader", "zulu", "")
		result, err := f41292Call(t, s, person, "list_workspaces", map[string]any{"workspace_id": "demo"})
		fresh := f41292Page(t, result, err)
		if fresh.Total != 2 || !slices.Equal(f41292IDs(t, fresh), []string{"demo", "private"}) {
			t.Fatalf("fresh list retained zulu: %+v", fresh)
		}
		if checks := members.take(); !reflect.DeepEqual(checks, []f41292Check{view("demo", true)}) {
			t.Fatalf("fresh list checks=%+v", checks)
		}
	})
}

// f41292TaskReads counts task reads that succeed.
type f41292TaskReads struct {
	store.Store
	found int
}

func (s *f41292TaskReads) GetTask(ctx context.Context, id string) (core.Task, error) {
	task, err := s.Store.GetTask(ctx, id)
	if err == nil {
		s.found++
	}
	return task, err
}

// f41292Secrets counts lookups of the stored secrets the redactor needs.
type f41292Secrets struct {
	mcpReadSecretFixture
	lookups int
}

func (s *f41292Secrets) ListGitHubAppKeysForRedaction(ctx context.Context) ([]string, error) {
	s.lookups++
	return s.mcpReadSecretFixture.ListGitHubAppKeysForRedaction(ctx)
}

// TestMCPAdmissionF41292Redactor returns no item when the read found one but
// cannot load the secrets to remove from it.
func TestMCPAdmissionF41292Redactor(t *testing.T) {
	captureStandardLog(t)
	s, ctx := newMCPReadFixture(t)
	if err := s.Store.CreateTask(ctx, core.Task{ID: "f41292-redactor", Workspace: "demo", State: core.TaskClosed, Body: "safe-prefix private-value-for-test"}); err != nil {
		t.Fatal(err)
	}
	reads := &f41292TaskReads{Store: s.Store}
	s.Store = reads
	args := map[string]any{"workspace_id": "demo", "task_id": "f41292-redactor"}

	broken := &f41292Secrets{mcpReadSecretFixture: mcpReadSecretFixture{fail: true}}
	s.WorkOrders = &workorder.Service{Store: s.Store, RedactionSecrets: broken}
	result, err := f41292Call(t, s, f41292Person("reader"), "get_task", args)
	if result != nil {
		t.Fatalf("failed redactor returned item: result=%s err=%v", f41292JSON(t, result), err)
	}
	if err == nil || err.Error() != "read redaction unavailable" {
		t.Fatalf("failed redactor err=%v", err)
	}
	if reads.found == 0 || broken.lookups != 1 {
		t.Fatalf("task reads=%d secret lookups=%d, want a found task and one failed lookup", reads.found, broken.lookups)
	}

	working := &f41292Secrets{}
	s.WorkOrders.RedactionSecrets = working
	result, err = f41292Call(t, s, f41292Person("reader"), "get_task", args)
	body, _ := readItem(t, f41292Page(t, result, err), 0)["body"].(string)
	if body != "safe-prefix [REDACTED:exact]" || working.lookups != 1 {
		t.Fatalf("working redactor body=%q lookups=%d", body, working.lookups)
	}
}

// TestMCPAdmissionF41292Items keeps credentials and file bytes out of what a
// read returns. The list reads have no artifact item today: an agent meets an
// artifact as a reference in its claimed order, and its bytes come only from
// read_artifact. The task rule holds for the returned page. Inside the server
// the item still carries the submitted text, and rendering removes the secret.
func TestMCPAdmissionF41292Items(t *testing.T) {
	t.Run("task", func(t *testing.T) {
		const secret = "private-value-for-test"
		s, ctx := newMCPReadFixture(t)
		s.WorkOrders = &workorder.Service{Store: s.Store, RedactionSecrets: mcpReadSecretFixture{}}
		if err := s.Store.CreateTask(ctx, core.Task{ID: "f41292-secret", Workspace: "demo", State: core.TaskQueued, Title: "title-prefix " + secret, Body: "body-prefix " + secret}); err != nil {
			t.Fatal(err)
		}
		for tool, fields := range map[string][]string{"list_tasks": {"title"}, "get_task": {"title", "body"}} {
			args := map[string]any{"workspace_id": "demo"}
			if tool == "get_task" {
				args["task_id"] = "f41292-secret"
			}
			raw, err := s.mcpReadItems(ctx, tool, args)
			if err != nil || len(raw) != 1 {
				t.Fatalf("%s raw items=%v err=%v", tool, raw, err)
			}
			result, err := f41292Call(t, s, f41292Person("reader"), tool, args)
			page := f41292Page(t, result, err)
			if strings.Contains(f41292JSON(t, page), secret) {
				t.Fatalf("task leaked credential: %s page=%s", tool, f41292JSON(t, page))
			}
			item := readItem(t, page, 0)
			for _, field := range fields {
				if submitted := raw[0].(map[string]any)[field]; submitted != field+"-prefix "+secret {
					t.Fatalf("%s raw %s=%v, want the submitted text", tool, field, submitted)
				}
				if item[field] != field+"-prefix [REDACTED:exact]" {
					t.Fatalf("%s %s=%v, want the marker after the prefix", tool, field, item[field])
				}
			}
		}
	})

	t.Run("repo", func(t *testing.T) {
		s, ctx := newMCPReadFixture(t)
		configured, err := s.ConfigProvider(ctx)
		if err != nil || len(configured.Repos) != 1 || !strings.Contains(configured.Repos[0].URL, "private-password") || configured.Repos[0].Checkout != "/private/local/path" {
			t.Fatalf("configured repositories=%+v err=%v", configured, err)
		}
		args := map[string]any{"workspace_id": "demo"}
		want := map[string]any{"name": "conveyor", "base_branch": "main"}
		raw, err := s.mcpReadItems(ctx, "list_repositories", args)
		if err != nil || !reflect.DeepEqual(raw, []any{want}) {
			t.Fatalf("repository exposed extra key: raw=%v err=%v", raw, err)
		}
		result, err := f41292Call(t, s, f41292Person("reader"), "list_repositories", args)
		page := f41292Page(t, result, err)
		if item := readItem(t, page, 0); page.Total != 1 || !reflect.DeepEqual(item, want) {
			t.Fatalf("repository exposed extra key: item=%v", item)
		}
	})

	content := testimage.PNG("f41292")
	artifact := func(t *testing.T) (*governanceAuthFixture, core.AuthenticatedCredential, core.Artifact, map[string]any) {
		t.Helper()
		f := newGovernanceAuthFixture(t)
		f.user("f41292-reader", core.WorkspaceRoleExecutor)
		orderID := f.order("f41292", core.StageImplement)
		created, err := f.store.CreateArtifact(f.ctx, core.Artifact{Name: "design.png", ContentType: "image/png", TaskID: f.snapshot(orderID).task.ID}, content)
		if err != nil {
			t.Fatal(err)
		}
		f.claimRun(orderID, "f41292-reader", "f41292-session")
		return f, f41292Person("f41292-reader"), created, map[string]any{"workspace_id": governanceWorkspace, "work_order_id": orderID, "session_id": "f41292-session"}
	}

	t.Run("reference", func(t *testing.T) {
		f, person, created, args := artifact(t)
		prompts, err := pack.Load("../../pack")
		if err != nil {
			t.Fatal(err)
		}
		f.server.WorkOrders.Pack = prompts
		result, err := f41292Call(t, f.server, person, "get_work_order", args)
		if err != nil {
			t.Fatal(err)
		}
		contract := f41292JSON(t, result)
		for _, encoded := range []string{
			string(content), base64.StdEncoding.EncodeToString(content), base64.RawStdEncoding.EncodeToString(content),
			base64.URLEncoding.EncodeToString(content), base64.RawURLEncoding.EncodeToString(content),
		} {
			// The JSON form of raw bytes is escaped, so compare that form.
			if escaped := strings.Trim(f41292JSON(t, encoded), `"`); strings.Contains(contract, escaped) {
				t.Fatalf("contract carried artifact bytes: %s", contract)
			}
		}
		var decoded struct {
			Artifacts []map[string]any `json:"artifacts"`
		}
		if err = json.Unmarshal([]byte(contract), &decoded); err != nil || len(decoded.Artifacts) != 1 {
			t.Fatalf("contract artifacts=%v err=%v", decoded.Artifacts, err)
		}
		reference := decoded.Artifacts[0]
		if reference["id"] != created.ID || reference["read_tool"] != "read_artifact" {
			t.Fatalf("artifact reference=%v", reference)
		}
		allowed := []string{"content_type", "created_at", "id", "name", "read_tool", "role", "size_bytes", "task_id", "work_order_id", "workspace"}
		if keys := slices.Sorted(maps.Keys(reference)); !slices.Equal(keys, allowed) {
			t.Fatalf("artifact reference keys=%q want %q", keys, allowed)
		}
	})

	t.Run("bytes", func(t *testing.T) {
		f, person, created, args := artifact(t)
		args["artifact_id"] = created.ID
		result, err := f41292Call(t, f.server, person, "read_artifact", args)
		if err != nil {
			t.Fatal(err)
		}
		var read struct {
			Artifact core.Artifact `json:"artifact"`
			Encoding string        `json:"encoding"`
			Data     string        `json:"data"`
		}
		if err = json.Unmarshal([]byte(f41292JSON(t, result)), &read); err != nil {
			t.Fatal(err)
		}
		data, err := base64.StdEncoding.DecodeString(read.Data)
		if err != nil || read.Encoding != "base64" || read.Artifact.ID != created.ID || !slices.Equal(data, content) {
			t.Fatalf("artifact payload mismatch: id=%s encoding=%q bytes=%d want %d err=%v", read.Artifact.ID, read.Encoding, len(data), len(content), err)
		}
	})
}

// TestMCPAdmissionF41292Failure separates a failed membership lookup by tool: a
// read answers as if the workspace were missing, and a lifecycle tool answers
// the store's error, so its caller can retry.
func TestMCPAdmissionF41292Failure(t *testing.T) {
	sentinel := errors.New("f41292 membership lookup failed")

	t.Run("read", func(t *testing.T) {
		s, _ := newMCPReadFixture(t)
		members := f41292Watch(s)
		members.failAt, members.failure = 1, sentinel
		args := map[string]any{"workspace_id": "demo"}
		result, err := f41292Call(t, s, f41292Person("reader"), "list_repositories", args)
		if result != nil || err == nil || errors.Is(err, sentinel) || strings.Contains(err.Error(), sentinel.Error()) || !errors.Is(err, errWorkspaceNotVisible) {
			t.Fatalf("read exposed store failure: result=%v err=%v", result, err)
		}
		want := []f41292Check{{user: "reader", workspace: "demo", capability: core.CapabilityViewWorkspace, err: sentinel}}
		if checks := members.take(); !reflect.DeepEqual(checks, want) {
			t.Fatalf("failed read checks=%+v", checks)
		}
		members.failure = nil
		result, err = f41292Call(t, s, f41292Person("reader"), "list_repositories", args)
		if page := f41292Page(t, result, err); page.Total != 1 || readItem(t, page, 0)["name"] != "conveyor" {
			t.Fatalf("healthy read=%+v", page)
		}
	})

	t.Run("claim", func(t *testing.T) {
		f := newGovernanceAuthFixture(t)
		f.user("f41292-claimant", core.WorkspaceRoleExecutor)
		person := f41292Person("f41292-claimant")
		orderID := f.order("f41292", core.StageImplement)
		before := f.snapshot(orderID)
		members := f41292Watch(f.server)
		// The first check resolves the workspace, and the second asks for
		// claim_work.
		for failAt, capability := range []core.Capability{core.CapabilityViewWorkspace, core.CapabilityClaimWork} {
			members.failAt, members.failure = failAt+1, sentinel
			result, err := f41292Call(t, f.server, person, "claim_work_order", f41292ClaimArgs(orderID))
			if !errors.Is(err, sentinel) || result != nil {
				t.Fatalf("claim lost store error: check=%s result=%v err=%v", capability, result, err)
			}
			checks := members.take()
			last := f41292Check{user: person.OwnerUserID, workspace: governanceWorkspace, capability: capability, err: sentinel}
			if len(checks) != failAt+1 || !reflect.DeepEqual(checks[failAt], last) {
				t.Fatalf("failed %s checks=%+v", capability, checks)
			}
			f.requireUnchanged("failed "+string(capability), before)
		}
		members.failure = nil
		if _, err := f41292Call(t, f.server, person, "claim_work_order", f41292ClaimArgs(orderID)); err != nil {
			t.Fatalf("healthy claim: %v", err)
		}
		if order, err := f.store.GetWorkOrder(f.ctx, orderID); err != nil || order.State != core.WorkOrderClaimed {
			t.Fatalf("healthy claim order=%+v err=%v", order, err)
		}
	})
}

// f41292LogField reads the quoted error of the one failure line.
var f41292LogField = regexp.MustCompile(` error=(".*")$`)

// f41292FailedCall sends one claim over /mcp whose membership lookup fails with
// cause, and returns the physical lines logged meanwhile.
func f41292FailedCall(t *testing.T, cause string) []string {
	t.Helper()
	f := newGovernanceAuthFixture(t)
	token := f.user("f41292-logger", core.WorkspaceRoleExecutor)
	members := f41292Watch(f.server)
	members.failAt, members.failure = 1, errors.New(cause)
	body := f41292JSON(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "claim_work_order", "arguments": f41292ClaimArgs("f41292-order")}})
	request := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set(middleware.RequestIDHeader, "req-f41292")
	captured := captureStandardLog(t)
	response := httptest.NewRecorder()
	f.handler.ServeHTTP(response, request)
	if _, isError := decodeMCPToolText(t, response.Body.Bytes()); response.Code != http.StatusOK || !isError {
		t.Fatalf("failed claim status=%d body=%s", response.Code, response.Body.String())
	}
	return strings.Split(strings.TrimSuffix(captured.String(), "\n"), "\n")
}

// f41292FailureLine returns the one line that reports the failed call.
func f41292FailureLine(t *testing.T, lines []string) string {
	t.Helper()
	var found []string
	for _, line := range lines {
		if strings.HasPrefix(line, "mcp: tool call failed: ") && strings.Contains(line, `request_id="req-f41292"`) {
			found = append(found, line)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d failure lines, want one", len(found))
	}
	return found[0]
}

// f41292LoggedError returns the error text of a failure line with its quoting
// removed.
func f41292LoggedError(t *testing.T, logged string) string {
	t.Helper()
	match := f41292LogField.FindStringSubmatch(logged)
	if match == nil {
		t.Fatalf("log has no quoted error: %q", logged)
	}
	text, err := strconv.Unquote(match[1])
	if err != nil {
		t.Fatalf("logged error %s: %v", match[1], err)
	}
	return text
}

// TestMCPAdmissionF41292Log bounds what a failed call writes to the log: no
// secret, one physical line, and at most 2048 bytes of error text. It replaces
// the process logger, so it must not run in parallel.
func TestMCPAdmissionF41292Log(t *testing.T) {
	const token = "ghp_Conformance0123456789abcdefABCDEF"
	const secret = "safe-prefix " + token + "\nsecond half "
	padding := strings.Repeat("padding ", 16)

	t.Run("secret", func(t *testing.T) {
		lines := f41292FailedCall(t, secret+padding)
		if strings.Contains(strings.Join(lines, "\n"), token) {
			t.Fatalf("log exposed token: %d lines logged", len(lines))
		}
		logged := f41292FailureLine(t, lines)
		for _, want := range []string{`request_id="req-f41292"`, `tool="claim_work_order"`, "safe-prefix ", "REDACTED"} {
			if !strings.Contains(logged, want) {
				t.Fatalf("log %q lacks %q", logged, want)
			}
		}
	})

	t.Run("line", func(t *testing.T) {
		lines := f41292FailedCall(t, secret+padding)
		// Both halves of the error belong to the failure line, with the
		// break between them escaped.
		if logged := f41292FailureLine(t, lines); !strings.Contains(logged, "safe-prefix ") || !strings.Contains(logged, `\nsecond half `) {
			t.Fatalf("tool error split log: %q", logged)
		}
		if holding := slices.DeleteFunc(lines, func(line string) bool { return !strings.Contains(line, "second half ") }); len(holding) != 1 {
			t.Fatalf("tool error split log: %d lines hold its second half", len(holding))
		}
	})

	t.Run("bound", func(t *testing.T) {
		const limit = 2048
		// Plain words, which no secret pattern matches.
		words := strings.Repeat("padding ", limit)
		for _, row := range []struct{ name, cause, want string }{
			{"at the limit", words[:limit], words[:limit]},
			{"ASCII overflow", words[:limit] + "TAIL", words[:limit]},
			{"rune across the cut", words[:limit-1] + "é TAIL", words[:limit-1]},
		} {
			text := f41292LoggedError(t, f41292FailureLine(t, f41292FailedCall(t, row.cause)))
			if len(text) > limit {
				t.Fatalf("error exceeded 2048 bytes: %s logged %d", row.name, len(text))
			}
			if text != row.want || !utf8.ValidString(text) || strings.Contains(text, "TAIL") {
				t.Fatalf("%s: logged %d bytes ending %q, want %d", row.name, len(text), text[max(0, len(text)-16):], len(row.want))
			}
		}
	})
}
