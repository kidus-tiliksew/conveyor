package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kidus-tiliksew/conveyor/internal/config"
	"github.com/kidus-tiliksew/conveyor/internal/core"
	"github.com/kidus-tiliksew/conveyor/internal/dispatch"
	"github.com/kidus-tiliksew/conveyor/internal/riskpolicy"
	"github.com/kidus-tiliksew/conveyor/internal/store"
	"github.com/kidus-tiliksew/conveyor/internal/trigger/github"
	"github.com/kidus-tiliksew/conveyor/internal/verification"
	"github.com/kidus-tiliksew/conveyor/internal/workorder"
)

// These tests hold the agent delivery rules that only code states: what a
// personal access token reaches, the forced transcript name, the methods and
// IDs of the verification route, the submission template, the tools that take
// no tier, and the Forum post bound over the agent connection
// (component-mcp-protocol, Rules 1 to 5 and 8).

// fa2ddeReached holds every route behind the workspace capability guard, by
// the capabilities its own guards ask for, in order. The workspace resolver
// asks for view_workspace before all of them, and the test adds that call. The
// table is written by hand: nothing here is read from the router or from the
// role table.
var fa2ddeReached = []struct {
	guards []core.Capability
	routes string
}{
	{[]core.Capability{core.CapabilityViewWorkspace}, `
		GET /v1/workspaces/{workspace_id}
		GET /v1/workspaces/{workspace_id}/config
		GET /v1/workspaces/{workspace_id}/changes
		GET /v1/workspaces/{workspace_id}/github-app
		GET /v1/workspaces/{workspace_id}/verification-kits
		GET /v1/workspaces/{workspace_id}/verification-kits/proposals
		GET /v1/workspaces/{workspace_id}/verification-kits/proposals/{proposal_id}
		GET /v1/workspaces/{workspace_id}/tasks/{task_id}/verification-kit-changes
		GET /v1/workspaces/{workspace_id}/members
		GET /v1/workspaces/{workspace_id}/companions/agents
		GET /v1/workspaces/{workspace_id}/forum/subforums
		GET /v1/workspaces/{workspace_id}/forum/members
		GET /v1/workspaces/{workspace_id}/forum/threads
		GET /v1/workspaces/{workspace_id}/forum/threads/{threadID}
		POST /v1/workspaces/{workspace_id}/forum/threads/{threadID}/read
		GET /v1/workspaces/{workspace_id}/forum/threads/{threadID}/subscription
		PUT /v1/workspaces/{workspace_id}/forum/threads/{threadID}/subscription
		GET /v1/activity
		GET /v1/attention/tasks
		GET /v1/pending-proposals
		GET /v1/tasks
		GET /v1/task-operations
		GET /v1/task-map
		GET /v1/tasks/{id}
		GET /v1/tasks/{id}/next-action
		GET /v1/tasks/{id}/observation
		GET /v1/tasks/{id}/flow
		GET /v1/tasks/{id}/jobs
		GET /v1/tasks/{id}/events
		GET /v1/tasks/{id}/events/stream
		GET /v1/tasks/{id}/activity
		GET /v1/tasks/{id}/history
		GET /v1/tasks/{id}/progress-reports
		GET /v1/tasks/{id}/verification
		GET /v1/tasks/{id}/verification/contexts/{context_id}/{collection}
		GET /v1/tasks/{id}/verification/contexts/{context_id}/evidence/{evidence_id}
		GET /v1/tasks/{id}/verification/contexts/{context_id}/evidence/{evidence_id}/artifacts/{artifact_id}
		GET /v1/tasks/{id}/audit/{kind}/{record_id}
		GET /v1/tasks/{id}/interventions
		GET /v1/tasks/{id}/findings
		GET /v1/tasks/{id}/spec
		GET /v1/tasks/{id}/subscription
		GET /v1/tasks/{id}/decision-mode
		GET /v1/workspaces/{workspace_id}/decision-mode
		GET /v1/inbox
		GET /v1/inbox/acts
		GET /v1/next-actions
		GET /v1/board
		GET /v1/board/lanes
		GET /v1/board/lanes/{lane}
		GET /v1/lineage/{type}/{id}
		GET /v1/lineage/{type}/{id}/impact
		GET /v1/lineage/{type}/{id}/related
		GET /v1/reviews
		GET /v1/workspace
		GET /v1/workspace/config
		GET /v1/work-orders
		GET /v1/work-orders/{id}
		GET /v1/monitor
		GET /v1/blueprints
		GET /v1/requirements
		GET /v1/requirements/{id}
		GET /v1/requirements/{id}/events
		GET /v1/requirements/{id}/versions
		GET /v1/requirements/{id}/resolve/{localID}
		GET /v1/requirements/{id}/checkpoint-context-candidates
		GET /v1/requirements/{id}/insights/summary
		GET /v1/requirements/{id}/insights/progress
		GET /v1/requirements/{id}/insights/documents
		GET /v1/reference-documents
		GET /v1/reference-documents/{id}/versions
		GET /v1/system-designs
		GET /v1/system-designs/{id}
		GET /v1/system-designs/{id}/events
		GET /v1/system-designs/{id}/versions
		GET /v1/decisions
		GET /v1/decisions/{id}
		GET /v1/decision-citations
		GET /v1/planning-sessions
		GET /v1/planning-sessions/{id}
		GET /v1/planning-sessions/{id}/messages
		GET /v1/planning-bundles
		GET /v1/planning-bundles/{id}
		GET /v1/lifecycle-diagram
		GET /v1/crates
		GET /v1/crates/{id}
		GET /v1/crates/{id}/activity
		GET /v1/crates/{id}/insight
		GET /v1/crates/{id}/briefing
		GET /v1/crates/{id}/decision-mode
		GET /v1/feedback-reports
		GET /v1/feedback-reports/{id}
		GET /v1/environments
		GET /v1/environments/suggestions
		GET /v1/environment-proposals
		GET /v1/environment-proposals/{proposal_id}
		GET /v1/artifacts
		GET /v1/artifacts/{id}`},
	{[]core.Capability{core.CapabilityManageWorkspace}, `
		PUT /v1/workspaces/{workspace_id}/config
		POST /v1/workspaces/{workspace_id}/github-app/manifest
		GET /v1/workspaces/{workspace_id}/github-app/callback
		GET /v1/workspaces/{workspace_id}/github-app/setup
		DELETE /v1/workspaces/{workspace_id}/github-app
		POST /v1/workspaces/{workspace_id}/github-app/webhook-secret
		GET /v1/workspaces/{workspace_id}/companions
		POST /v1/workspaces/{workspace_id}/companions
		PATCH /v1/workspaces/{workspace_id}/companions/{companionID}
		POST /v1/workspaces/{workspace_id}/companions/{companionID}/rotate-token
		POST /v1/workspaces/{workspace_id}/companions/{companionID}/rotate-webhook-secret
		POST /v1/workspaces/{workspace_id}/companions/{companionID}/revoke`},
	{[]core.Capability{core.CapabilityManageMembership}, `
		POST /v1/workspaces/{workspace_id}/members
		DELETE /v1/workspaces/{workspace_id}/members/{user_id}
		POST /v1/workspaces/{workspace_id}/members/{user_id}/recovery-link
		GET /v1/workspaces/{workspace_id}/invitations
		DELETE /v1/workspaces/{workspace_id}/invitations/{email}
		POST /v1/workspaces/{workspace_id}/invitations/{email}/resend`},
	{[]core.Capability{core.CapabilityClaimWork}, `
		POST /v1/workspaces/{workspace_id}/work-orders/{id}/tokens
		DELETE /v1/workspaces/{workspace_id}/work-orders/{id}/tokens/{token_id}`},
	{[]core.Capability{core.CapabilitySetAssignee}, `
		GET /v1/workspaces/{workspace_id}/companions/assignable`},
	{[]core.Capability{core.CapabilityViewWorkspace, core.CapabilityViewWorkspace}, `
		PUT /v1/tasks/{id}/subscription`},
	{[]core.Capability{core.CapabilityViewWorkspace, core.CapabilityManageWorkspace}, `
		POST /v1/workspaces/{workspace_id}/forum/subforums
		PATCH /v1/workspaces/{workspace_id}/forum/subforums/{subforumID}
		POST /v1/workspaces/{workspace_id}/forum/subforums/{subforumID}/archive
		POST /v1/lineage/rebuild
		POST /v1/requirements/{id}/staleness/{signal}/acknowledge
		POST /v1/requirements/{id}/staleness/{signal}/follow-up
		PUT /v1/workspace/config
		POST /v1/workspace/repositories/{name}/install
		POST /v1/environments
		POST /v1/environments/suggestions/ignore
		PATCH /v1/environments/{id}
		PATCH /v1/environments/{id}/auto-fix
		POST /v1/environment-proposals/{proposal_id}/decision
		POST /v1/environments/{id}/keys
		DELETE /v1/environments/{id}/keys/{key_id}
		POST /v1/monitor/observations
		POST /v1/monitor/drift/{id}/resolve
		POST /v1/artifacts/{id}/metadata-repair`},
	{[]core.Capability{core.CapabilityViewWorkspace, core.CapabilityForumParticipate}, `
		POST /v1/workspaces/{workspace_id}/forum/threads
		POST /v1/workspaces/{workspace_id}/forum/threads/{threadID}/comments`},
	{[]core.Capability{core.CapabilityViewWorkspace, core.CapabilityForumModerate}, `
		PATCH /v1/workspaces/{workspace_id}/forum/threads/{threadID}
		POST /v1/workspaces/{workspace_id}/forum/threads/{threadID}/links
		DELETE /v1/workspaces/{workspace_id}/forum/threads/{threadID}/links/{linkID}
		POST /v1/workspaces/{workspace_id}/forum/threads/{threadID}/export-planning`},
	{[]core.Capability{core.CapabilityViewWorkspace, core.CapabilityForumModerate, core.CapabilityCreateTasks}, `
		POST /v1/workspaces/{workspace_id}/forum/threads/{threadID}/graduate/task`},
	{[]core.Capability{core.CapabilityViewWorkspace, core.CapabilityClaimWork}, `
		GET /v1/tasks/{id}/worktree-cleanup
		POST /v1/tasks/{id}/worktree-cleanup
		POST /v1/tasks/{id}/review-rounds/{round}/summaries`},
	{[]core.Capability{core.CapabilityViewWorkspace, core.CapabilityConfirmDocuments, core.CapabilityCreateTasks}, `
		GET /v1/workspaces/{workspace_id}/interviews/{id}/build
		POST /v1/workspaces/{workspace_id}/interviews/{id}/build`},
	{[]core.Capability{core.CapabilityViewWorkspace, core.CapabilityRequestChanges}, `
		POST /v1/tasks/{id}/request-changes`},
	{[]core.Capability{core.CapabilityViewWorkspace, core.CapabilityProposeDocuments}, `
		POST /v1/workspaces/{workspace_id}/interviews
		GET /v1/workspaces/{workspace_id}/interviews
		GET /v1/workspaces/{workspace_id}/interviews/{id}
		PUT /v1/workspaces/{workspace_id}/interviews/{id}
		GET /v1/workspaces/{workspace_id}/interviews/{id}/documents
		GET /v1/workspaces/{workspace_id}/interviews/{id}/decisions
		POST /v1/workspaces/{workspace_id}/verification-kits/proposals
		POST /v1/environment-proposals
		POST /v1/requirements
		POST /v1/requirements/{id}/versions
		POST /v1/system-designs
		POST /v1/system-designs/{id}/versions
		POST /v1/decisions
		POST /v1/planning-sessions
		POST /v1/planning-sessions/{id}/messages
		POST /v1/planning-sessions/{id}/chat
		POST /v1/planning-sessions/{id}/abandon`},
	{[]core.Capability{core.CapabilityViewWorkspace, core.CapabilityConfirmDocuments}, `
		POST /v1/requirements/{id}/versions/{version}/confirm
		POST /v1/requirements/{id}/versions/{version}/dismiss
		POST /v1/requirements/{id}/archive
		POST /v1/requirements/{id}/restore
		POST /v1/system-designs/{id}/versions/{version}/confirm
		POST /v1/system-designs/{id}/versions/{version}/dismiss
		POST /v1/system-designs/{id}/archive
		POST /v1/system-designs/{id}/restore
		POST /v1/decisions/{id}/confirm
		POST /v1/decisions/{id}/dismiss
		POST /v1/decisions/{id}/adopt
		POST /v1/decisions/{id}/scope
		POST /v1/decisions/{id}/sweep/{tier}/{document_id}/dismiss
		POST /v1/planning-bundles/{id}/approve
		POST /v1/planning-bundles/{id}/reject
		PUT /v1/workspaces/{workspace_id}/decision-mode
		PUT /v1/tasks/{id}/decision-mode`},
	{[]core.Capability{core.CapabilityViewWorkspace, core.CapabilityCreateTasks, core.CapabilityConfirmDocuments}, `
		PUT /v1/crates/{id}/decision-mode`},
	{[]core.Capability{core.CapabilityViewWorkspace, core.CapabilityManageReferenceDocuments}, `
		POST /v1/reference-documents
		POST /v1/reference-documents/{id}/versions
		DELETE /v1/reference-documents/{id}`},
	{[]core.Capability{core.CapabilityViewWorkspace, core.CapabilitySetAssignee}, `
		PUT /v1/tasks/{id}/assignee`},
	{[]core.Capability{core.CapabilityViewWorkspace, core.CapabilityCreateTasks}, `
		POST /v1/tasks
		PUT /v1/tasks/{id}/crate
		DELETE /v1/tasks/{id}/crate
		POST /v1/requirements/{id}/insights/summary
		POST /v1/crates
		PATCH /v1/crates/{id}
		POST /v1/crates/{id}/briefing
		POST /v1/crates/{id}/reply-link
		DELETE /v1/crates/{id}/reply-link
		POST /v1/feedback-reports/{id}/links
		DELETE /v1/feedback-reports/{id}/links/{link_id}
		POST /v1/feedback-reports/{id}/close
		POST /v1/feedback-reports/{id}/reopen
		PUT /v1/feedback-reports/{id}/fix-task`},
	{[]core.Capability{core.CapabilityViewWorkspace, core.CapabilityRecoverWork}, `
		POST /v1/work-orders/{id}/recover
		POST /v1/work-orders/{id}/preempt
		POST /v1/tasks/{id}/recover
		POST /v1/tasks/{id}/redispatch
		POST /v1/tasks/{id}/review-round/recover
		POST /v1/tasks/{id}/verification/deliveries/retry
		POST /v1/tasks/{id}/merge-conflict-fix`},
	{[]core.Capability{core.CapabilityViewWorkspace, core.CapabilityOperateGates}, `
		POST /v1/tasks/{id}/verification/observations
		POST /v1/tasks/{id}/adjudicate-findings
		PUT /v1/tasks/{id}/hold
		POST /v1/tasks/{id}/context
		POST /v1/tasks/{id}/context/proposals/{kind}/{target_id}/confirm
		POST /v1/tasks/{id}/context/proposals/{kind}/{target_id}/dismiss
		POST /v1/tasks/{id}/setup
		POST /v1/tasks/{id}/policy
		POST /v1/tasks/{id}/plan
		POST /v1/tasks/{id}/dependencies
		DELETE /v1/tasks/{id}/dependencies/{dependency_id}
		POST /v1/tasks/{id}/review-round/retry
		POST /v1/tasks/{id}/review-round/seats
		POST /v1/tasks/{id}/risk-tier
		POST /v1/tasks/{id}/review
		POST /v1/tasks/{id}/close
		POST /v1/tasks/{id}/restart
		POST /v1/tasks/{id}/branch
		PATCH /v1/tasks/{id}
		POST /v1/tasks/{id}/merge
		POST /v1/tasks/{id}/approvals
		POST /v1/tasks/{id}/approvals/waive-author
		POST /v1/crates/{id}/approve-plans
		POST /v1/workspaces/{workspace_id}/verification-kits/proposals/{proposal_id}/decision
		POST /v1/workspaces/{workspace_id}/tasks/{task_id}/verification-kit-changes/approval
		POST /v1/workspaces/{workspace_id}/tasks/{task_id}/verification-kit-changes/rejection
		POST /v1/artifacts`},
}

// fa2ddeAllMethods are the methods of a route mounted for every method.
const fa2ddeAllMethods = "CONNECT DELETE GET HEAD OPTIONS PATCH POST PUT TRACE QUERY"

// fa2ddeLeftOut holds every other route, by the reason that the workspace
// capability guard does not hold it. ANY names a route mounted for every
// method.
var fa2ddeLeftOut = []struct{ reason, routes string }{
	{"only a Companion connection token opens it", `
		PUT /v1/workspaces/{workspace_id}/companions/self/roster
		GET /v1/workspaces/{workspace_id}/companions/events`},
	{"it serves the credential owner's own records", `
		POST /v1/sign-out
		POST /v1/password
		GET /v1/me
		PUT /v1/me
		GET /v1/me/stage-preferences
		PUT /v1/me/stage-preferences
		GET /v1/me/notifications
		PUT /v1/me/notifications
		GET /v1/tokens
		POST /v1/tokens
		DELETE /v1/tokens/{token_id}
		GET /v1/oauth/authorize
		POST /v1/oauth/authorize
		GET /v1/oauth/grants
		DELETE /v1/oauth/grants/{grant_id}`},
	{"it selects no workspace", `
		POST /v1/users
		POST /v1/users/deactivate
		POST /v1/users/reactivate
		POST /v1/mail/test
		GET /v1/workspaces
		POST /v1/workspaces`},
	{"it is public or takes a credential of its own kind", `
		GET /healthz
		GET /v1/version
		GET /
		GET /*
		GET /.well-known/oauth-protected-resource
		GET /.well-known/oauth-protected-resource/mcp
		GET /.well-known/oauth-authorization-server
		ANY /.well-known/*
		ANY /oauth/register
		ANY /oauth/token
		ANY /oauth/revoke
		POST /v1/sign-in/redeem
		POST /v1/sign-in/password
		POST /v1/reply/form
		POST /v1/reply/messages
		POST /v1/github/webhook/{workspace}
		POST /v1/feedback/signals
		POST /v1/feedback/reports`},
	{"its handler checks the tool or the claim", `
		ANY /mcp
		GET /v1/work-orders/{id}/verification/{operation}
		POST /v1/work-orders/{id}/verification/{operation}
		GET /v1/work-orders/{id}/pull-request-template
		POST /v1/work-orders/{id}/submit-for-review
		POST /v1/work-orders/{id}/verdict
		POST /v1/work-orders/{id}/context-refresh
		POST /v1/work-orders/{id}/usage`},
}

// fa2ddeRoles names, for each capability, the lowest role that holds it and
// the highest role that lacks it. The empty role is a person outside the
// workspace.
var fa2ddeRoles = map[core.Capability]struct{ holds, lacks core.WorkspaceRole }{
	core.CapabilityViewWorkspace:            {core.WorkspaceRoleViewer, ""},
	core.CapabilityClaimWork:                {core.WorkspaceRoleExecutor, core.WorkspaceRoleViewer},
	core.CapabilityRequestChanges:           {core.WorkspaceRoleExecutor, core.WorkspaceRoleViewer},
	core.CapabilityForumParticipate:         {core.WorkspaceRoleExecutor, core.WorkspaceRoleViewer},
	core.CapabilityProposeDocuments:         {core.WorkspaceRoleContributor, core.WorkspaceRoleExecutor},
	core.CapabilityCreateTasks:              {core.WorkspaceRoleMaintainer, core.WorkspaceRoleContributor},
	core.CapabilitySetAssignee:              {core.WorkspaceRoleMaintainer, core.WorkspaceRoleContributor},
	core.CapabilityOperateGates:             {core.WorkspaceRoleMaintainer, core.WorkspaceRoleContributor},
	core.CapabilityRecoverWork:              {core.WorkspaceRoleMaintainer, core.WorkspaceRoleContributor},
	core.CapabilityManageReferenceDocuments: {core.WorkspaceRoleMaintainer, core.WorkspaceRoleContributor},
	core.CapabilityForumModerate:            {core.WorkspaceRoleMaintainer, core.WorkspaceRoleContributor},
	core.CapabilityConfirmDocuments:         {core.WorkspaceRoleOperator, core.WorkspaceRoleMaintainer},
	core.CapabilityManageMembership:         {core.WorkspaceRoleOperator, core.WorkspaceRoleMaintainer},
	core.CapabilityManageWorkspace:          {core.WorkspaceRoleOperator, core.WorkspaceRoleMaintainer},
}

// fa2ddeGrant is one capability question and its answer.
type fa2ddeGrant struct {
	Owner, Workspace string
	Capability       core.Capability
	Allowed          bool
}

// fa2ddeMemberships records every capability question put to a
// membershipFixture. It answers no to question number refuse, counted from 1,
// so a test can take away one grant of several that one role holds.
type fa2ddeMemberships struct {
	*membershipFixture
	refuse int
	grants []fa2ddeGrant
}

func (m *fa2ddeMemberships) AuthorizeWorkspace(ctx context.Context, userID, workspaceID string, capability core.Capability) (bool, error) {
	allowed, err := m.membershipFixture.AuthorizeWorkspace(ctx, userID, workspaceID, capability)
	allowed = allowed && len(m.grants)+1 != m.refuse
	m.grants = append(m.grants, fa2ddeGrant{userID, workspaceID, capability, allowed})
	return allowed, err
}

func (m *fa2ddeMemberships) AuthorizeDeployment(ctx context.Context, userID string, capability core.Capability) (bool, error) {
	allowed, err := m.membershipFixture.AuthorizeDeployment(ctx, userID, capability)
	m.grants = append(m.grants, fa2ddeGrant{userID, "(deployment)", capability, allowed})
	return allowed, err
}

func fa2ddeOwner(role core.WorkspaceRole) string {
	if role == "" {
		return "outsider"
	}
	return "owner-" + string(role)
}

// fa2ddeRouter holds the walked middleware chain of every route.
type fa2ddeRouter struct {
	memberships *fa2ddeMemberships
	chains      map[string]chi.Middlewares
}

func newFa2ddeRouter(t *testing.T) *fa2ddeRouter {
	t.Helper()
	backend := store.NewVolatileBackend()
	t.Cleanup(backend.Close)
	roles := map[string]map[string]core.WorkspaceRole{}
	credentials := staticCredentialVerifier{}
	for _, role := range []core.WorkspaceRole{"", core.WorkspaceRoleViewer, core.WorkspaceRoleExecutor, core.WorkspaceRoleContributor, core.WorkspaceRoleMaintainer, core.WorkspaceRoleOperator} {
		owner := fa2ddeOwner(role)
		if role != "" {
			roles[owner] = map[string]core.WorkspaceRole{"alpha": role}
		}
		credentials["pat-"+owner] = core.AuthenticatedCredential{ID: "pat_" + owner, OwnerUserID: owner, Kind: core.CredentialUser, Scope: core.CredentialScopeUser}
	}
	r := &fa2ddeRouter{chains: map[string]chi.Middlewares{},
		memberships: &fa2ddeMemberships{membershipFixture: &membershipFixture{workspaces: []core.Workspace{{ID: "alpha"}}, roles: roles}}}
	server := NewServer(backend)
	server.Workspaces, server.Memberships, server.Credentials = r.memberships, r.memberships, credentials
	if err := chi.Walk(server.Handler().(chi.Routes), func(method, route string, _ http.Handler, middlewares ...func(http.Handler) http.Handler) error {
		key := method + " " + route
		if _, twice := r.chains[key]; twice {
			t.Errorf("the walk names %s twice", key)
		}
		r.chains[key] = slices.Clone(middlewares)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return r
}

// fa2ddeGuards expands the two tables. It returns the guards of each reached
// route, and fails unless the tables and the walk name the same routes.
func (r *fa2ddeRouter) fa2ddeGuards(t *testing.T) map[string][]core.Capability {
	t.Helper()
	guards, named := map[string][]core.Capability{}, map[string]bool{}
	name := func(key string) {
		if named[key] {
			t.Errorf("the route table names %s twice", key)
		}
		named[key] = true
	}
	lines := func(routes string) []string {
		return strings.FieldsFunc(routes, func(char rune) bool { return char == '\n' || char == '\t' })
	}
	for _, group := range fa2ddeReached {
		for _, key := range lines(group.routes) {
			name(key)
			guards[key] = group.guards
		}
	}
	for _, group := range fa2ddeLeftOut {
		for _, line := range lines(group.routes) {
			method, pattern, _ := strings.Cut(line, " ")
			methods := []string{method}
			if method == "ANY" {
				methods = strings.Fields(fa2ddeAllMethods)
			}
			for _, each := range methods {
				name(each + " " + pattern)
			}
		}
	}
	if len(r.chains) == 0 || len(guards) == 0 {
		t.Fatalf("the walk found %d routes and the table names %d workspace routes, want some of each", len(r.chains), len(guards))
	}
	for _, key := range slices.Sorted(maps.Keys(r.chains)) {
		if !named[key] {
			t.Errorf("the route table does not name %s: add the route to fa2ddeReached with its capabilities, or to fa2ddeLeftOut with the reason it is left out", key)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(named)) {
		if r.chains[key] == nil {
			t.Errorf("the route table names %s, which the router does not mount: remove it, or name the route that replaced it", key)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
	return guards
}

var fa2ddeParam = regexp.MustCompile(`\{([^}:]+)[^}]*\}`)

// admit sends a real bearer request of owner through the route's own
// middleware chain to a counting endpoint, so it observes admission alone. A
// handler's own 404 cannot look like a refusal.
func (r *fa2ddeRouter) admit(key, owner string, refuse int) (*httptest.ResponseRecorder, int, []fa2ddeGrant) {
	method, pattern, _ := strings.Cut(key, " ")
	params := chi.NewRouteContext()
	path := fa2ddeParam.ReplaceAllStringFunc(pattern, func(param string) string {
		name, value := fa2ddeParam.FindStringSubmatch(param)[1], "x"
		if name == "workspace_id" {
			value = "alpha"
		}
		params.URLParams.Add(name, value)
		return value
	})
	request := httptest.NewRequest(method, path, strings.NewReader(`{}`))
	request = request.WithContext(context.WithValue(request.Context(), chi.RouteCtxKey, params))
	request.Header.Set("Authorization", "Bearer pat-"+owner)
	request.Header.Set("X-Workspace-ID", "alpha")
	hits := 0
	response := httptest.NewRecorder()
	r.memberships.refuse, r.memberships.grants = refuse, nil
	r.chains[key].HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		w.WriteHeader(http.StatusNoContent)
	}).ServeHTTP(response, request)
	return response, hits, r.memberships.grants
}

// fa2ddeGrants is the exact question sequence for owner: the resolver's
// view_workspace and then each guard, up to and including question refused,
// counted from 1. A refused of 0 allows them all.
func fa2ddeGrants(owner string, guards []core.Capability, refused int) []fa2ddeGrant {
	var want []fa2ddeGrant
	for index, capability := range append([]core.Capability{core.CapabilityViewWorkspace}, guards...) {
		want = append(want, fa2ddeGrant{owner, "alpha", capability, index+1 != refused})
		if index+1 == refused {
			break
		}
	}
	return want
}

// TestFa2ddeReach proves that a personal access token reaches each workspace
// route exactly when its owner's role holds the route's capabilities
// (req-accounts-and-membership REQ-3 and REQ-5;
// component-mcp-protocol, Rule 3).
func TestFa2ddeReach(t *testing.T) {
	router := newFa2ddeRouter(t)
	guards := router.fa2ddeGuards(t)
	routes := slices.Sorted(maps.Keys(guards))
	// The role must hold every guard of the route. The last one alone can name a
	// lower role than an earlier one needs.
	holder := func(key string) string {
		for _, capability := range guards[key] {
			role := fa2ddeRoles[capability].holds
			if !slices.ContainsFunc(guards[key], func(guard core.Capability) bool { return !core.RoleAllows(role, guard) }) {
				return fa2ddeOwner(role)
			}
		}
		t.Fatalf("no role of the table holds every guard of %s", key)
		return ""
	}

	t.Run("allow", func(t *testing.T) {
		for _, key := range routes {
			if response, hits, _ := router.admit(key, holder(key), 0); hits != 1 || response.Code != http.StatusNoContent {
				t.Fatalf("%s as %s: allowed endpoint hits %d, want 1 (status %d, want %d)", key, holder(key), hits, response.Code, http.StatusNoContent)
			}
		}
	})

	t.Run("grants", func(t *testing.T) {
		for _, key := range routes {
			want := fa2ddeGrants(holder(key), guards[key], 0)
			if _, _, grants := router.admit(key, holder(key), 0); !reflect.DeepEqual(grants, want) {
				t.Fatalf("%s: wrong capability sequence %+v, want %+v", key, grants, want)
			}
		}
	})

	t.Run("deny", func(t *testing.T) {
		requireRefused := func(key, owner string, refuse, refused int) {
			t.Helper()
			response, hits, grants := router.admit(key, owner, refuse)
			if hits != 0 {
				t.Fatalf("%s as %s: missing grant reached endpoint: hits %d, want 0", key, owner, hits)
			}
			if response.Code != http.StatusNotFound || response.Body.String() != canonicalWorkspaceNotFoundBody() || response.Header().Get(refusalErrorCodeHeader) != workspaceNotFoundCode {
				t.Fatalf("%s as %s: refusal = %d %q code %q, want the 404 of an unknown workspace", key, owner, response.Code, response.Body, response.Header().Get(refusalErrorCodeHeader))
			}
			if want := fa2ddeGrants(owner, guards[key], refused); !reflect.DeepEqual(grants, want) {
				t.Fatalf("%s as %s: refused after %+v, want %+v", key, owner, grants, want)
			}
		}
		for _, key := range routes {
			sequence := guards[key]
			// A role that lacks the route's last capability is refused at the
			// first one it lacks: view_workspace for a person outside the
			// workspace, and otherwise the first capability above it.
			lacks := fa2ddeRoles[sequence[len(sequence)-1]].lacks
			refused := 1 + slices.IndexFunc(sequence, func(capability core.Capability) bool {
				return capability != core.CapabilityViewWorkspace && !core.RoleAllows(lacks, capability)
			})
			requireRefused(key, fa2ddeOwner(lacks), 0, refused+1)
			// Each question counts by itself, also where one role holds all
			// of them.
			for question := 1; question <= len(sequence)+1; question++ {
				requireRefused(key, holder(key), question, question)
			}
		}
	})
}

const (
	fa2ddeSession = "held-session"
	fa2ddeHead    = "1111111111111111111111111111111111111111"
	fa2ddeBase    = "2222222222222222222222222222222222222222"
	fa2ddePlan    = "## What changes\nNothing for people.\n\n## Approach\nPlan it.\n\n## Files touched\n- internal/plain.go\n\n## Ordering\n1. Submit.\n\n## Risks\n- Drift.\n\n## Done criteria\n- It is stored."
)

// fa2ddeDelivery serves one alpha task to personal access tokens of every
// role. The order of its next stage is claimed by the executor under
// fa2ddeSession.
type fa2ddeDelivery struct {
	ctx        context.Context
	st         store.Store
	handler    http.Handler
	dispatcher *dispatch.Dispatcher
	task       core.Task
	orderID    string
}

// newFa2ddeDelivery freezes manual plan approval and the enforce risk mode
// on the task, and also on each task that intake creates.
func newFa2ddeDelivery(t *testing.T, stage core.Stage) *fa2ddeDelivery {
	t.Helper()
	st := store.NewMemory()
	f := &fa2ddeDelivery{st: st, ctx: store.WithWorkspace(store.WithActor(t.Context(), store.SystemActor()), "alpha")}
	risk := riskpolicy.Policy{Mode: riskpolicy.ModeEnforce, Tiers: riskpolicy.DefaultTable()}
	cfg := &config.Config{Workspace: "alpha", MaxBounces: 3, WorkOrderQueueTimeout: time.Hour, Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)}, RiskPolicy: riskpolicy.SettingsFor(risk),
		Repos: []config.Repo{{Name: "app", URL: "https://github.com/acme/app.git", GitHub: "acme/app", Base: "main"}},
		Routing: config.Routing{Stages: map[string]config.StageRoute{
			"spec":      {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"},
			"implement": {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"},
			"review":    {Execution: config.ExecutionMCP, Timeout: time.Hour, TimeoutText: "1h"},
		}}}
	f.task = core.Task{ID: "fa2dde-delivery", Workspace: "alpha", Repo: "app", Title: "Deliver the change", Source: "fa2dde", BaseBranch: "main", Branch: "conveyor/task-fa2dde-delivery",
		PolicyVersion: 1, SpecApproval: true, State: core.TaskQueued, NextStage: stage, CreatedAt: time.Now().UTC()}
	f.task.SetupContract = config.PolicyContract{MaxBounces: 3, Review: config.ReviewPanel{Seats: make([]config.ReviewSeat, 1)}, Risk: &risk}
	requireOKHTTP(t, st.CreateTask(f.ctx, f.task))
	if stage == core.StageReview {
		// A review claim reads the diff of the comparison that the submission recorded.
		requireOKHTTP(t, st.AppendEvent(f.ctx, core.Event{TaskID: f.task.ID, Kind: "pull_request.opened", Payload: core.JSONPayload(map[string]string{"base_sha": fa2ddeBase, "head_sha": fa2ddeHead})}))
	}
	f.dispatcher = dispatch.New(st, cfg, nil)
	f.dispatcher.DisableMemoryQueueForTest()
	requireOKHTTP(t, f.dispatcher.DispatchNow(f.ctx, f.task.ID))

	provider := func(context.Context) (*config.Config, error) { return cfg, nil }
	server := NewServer(st)
	memberships := &membershipFixture{workspaces: []core.Workspace{{ID: "alpha"}}, roles: map[string]map[string]core.WorkspaceRole{}}
	credentials := staticCredentialVerifier{}
	for _, name := range []string{"viewer", "executor", "second", "operator", "outsider"} {
		credentials["pat-"+name] = core.AuthenticatedCredential{ID: "pat_" + name, OwnerUserID: name, Kind: core.CredentialUser, Scope: core.CredentialScopeUser}
	}
	for name, role := range map[string]core.WorkspaceRole{"viewer": core.WorkspaceRoleViewer, "executor": core.WorkspaceRoleExecutor, "second": core.WorkspaceRoleExecutor, "operator": core.WorkspaceRoleOperator} {
		memberships.roles[name] = map[string]core.WorkspaceRole{"alpha": role}
	}
	server.Workspaces, server.Memberships, server.Credentials = memberships, memberships, credentials
	server.ConfigProvider = provider
	server.GenerateTaskTitle = func(context.Context, core.Task) (string, error) { return "Generated title", nil }
	server.WorkOrders = &workorder.Service{Store: st, Dispatcher: f.dispatcher, PublicURL: "https://conveyor.example", ConfigProvider: provider,
		DiscoverDocumentationPolicy: func(_ context.Context, _, revision string) github.DocumentationPolicyDiscovery {
			return github.DocumentationPolicyDiscovery{Revision: revision, State: "absent"}
		},
		DiscoverRiskDeclaration: func(context.Context, string, string) riskpolicy.DeclarationInput {
			return riskpolicy.DeclarationInput{State: riskpolicy.DeclarationAbsent}
		},
		SubmissionPR: func(context.Context, string, string) (github.SubmissionPullRequest, error) {
			pr := github.SubmissionPullRequest{Number: 7, URL: "https://github.com/acme/app/pull/7"}
			pr.Head.SHA, pr.Head.Ref = fa2ddeHead, f.task.Branch
			pr.Base.SHA, pr.Base.Ref = fa2ddeBase, "main"
			return pr, nil
		},
		SubmissionChangedPaths: func(context.Context, *config.Config, core.Task) ([]string, error) {
			return []string{".github/workflows/ci.yml"}, nil
		},
		ReviewDiffBetween:     func(context.Context, string, string, string) (string, error) { return "diff", nil },
		ReconcileSubmissionPR: func(context.Context, string, github.SubmissionPullRequest, string) error { return nil },
		SubmissionPRWait:      func(context.Context, time.Duration) error { return nil },
	}
	f.handler = server.Handler()

	orders, err := st.ListTaskWorkOrders(f.ctx, f.task.ID)
	requireOKHTTP(t, err)
	if len(orders) != 1 || orders[0].Stage != stage {
		t.Fatalf("dispatched orders = %+v, want one %s order", orders, stage)
	}
	f.orderID = orders[0].ID
	f.claim(t, "executor", f.orderID, fa2ddeSession)
	return f
}

func (f *fa2ddeDelivery) claim(t *testing.T, name, orderID, session string) {
	t.Helper()
	mcpToolText(t, f.handler, "pat-"+name, "claim_work_order", map[string]any{"workspace_id": "alpha", "work_order_id": orderID, "session_id": session,
		"client_token": "token-" + session, "agent": "codex", "model": "model-" + name, "lease_seconds": 3600})
}

// claimed is args with the executor's claim on the fixture's order.
func (f *fa2ddeDelivery) claimed(args map[string]any) map[string]any {
	full := map[string]any{"workspace_id": "alpha", "work_order_id": f.orderID, "session_id": fa2ddeSession}
	maps.Copy(full, args)
	return full
}

// tier returns the stored ratings of a task without the identity and time
// that differ between two fixtures, and the tier that counts now.
func (f *fa2ddeDelivery) tier(t *testing.T, taskID string) ([]core.RiskRating, riskpolicy.Tier) {
	t.Helper()
	ratings, err := f.st.ListTaskRiskRatings(f.ctx, taskID)
	requireOKHTTP(t, err)
	setter, _ := core.RiskTierOf(ratings)
	for index := range ratings {
		ratings[index].TaskID, ratings[index].CreatedAt = "", time.Time{}
	}
	return ratings, setter.Tier
}

// TestFa2ddeUploadName proves that a file name that the caller sends with a
// transcript changes nothing. The text cases are in internal/workorder.
func TestFa2ddeUploadName(t *testing.T) {
	const text = "a plain transcript"
	upload := func(extra map[string]any) (core.Artifact, core.Artifact, string) {
		t.Helper()
		f := newFa2ddeDelivery(t, core.StageImplement)
		args := f.claimed(map[string]any{"transcript": text})
		maps.Copy(args, extra)
		answer, isError := mcpToolCall(t, f.handler, "pat-executor", "upload_transcript", args)
		if isError {
			t.Fatalf("caller filename changed upload result: upload_transcript with %v refused: %s", extra, answer)
		}
		var returned core.Artifact
		requireOKHTTP(t, json.Unmarshal([]byte(answer), &returned))
		stored, content, err := f.st.GetArtifact(f.ctx, returned.ID)
		requireOKHTTP(t, err)
		if want := f.orderID + "-self-reported-transcript.txt"; returned.Name != want || stored.Name != want {
			t.Fatalf("caller filename changed upload result: returned %q and stored %q with %v, want %q", returned.Name, stored.Name, extra, want)
		}
		returned.CreatedAt, stored.CreatedAt = time.Time{}, time.Time{}
		return returned, stored, string(content)
	}
	returned, stored, content := upload(nil)
	if content != text {
		t.Fatalf("stored transcript = %q, want %q", content, text)
	}
	named, namedStored, namedContent := upload(map[string]any{"filename": "../../etc/passwd"})
	if !reflect.DeepEqual(named, returned) || !reflect.DeepEqual(namedStored, stored) || namedContent != content {
		t.Fatalf("caller filename changed upload result: %+v stored as %+v, want %+v stored as %+v", named, namedStored, returned, stored)
	}
}

// fa2ddeEntryCounter counts the verification service's own first read, so a
// test sees whether a request entered the service at all.
type fa2ddeEntryCounter struct {
	store.Backend
	entries int
}

func (c *fa2ddeEntryCounter) GetWorkOrder(ctx context.Context, id string) (core.WorkOrder, error) {
	c.entries++
	return c.Backend.GetWorkOrder(ctx, id)
}

// fa2ddeVerification is a claimed verify order whose context has one run with
// evidence, a staged upload and a prepared operation, and which has a
// publication.
type fa2ddeVerification struct {
	server     *Server
	ctx        context.Context
	backend    store.Backend
	counter    *fa2ddeEntryCounter
	order      core.WorkOrder
	contextID  string
	runID      string
	evidenceID string
	artifactID string
}

const fa2ddeStaged = "staged but not finished"

func newFa2ddeVerification(t *testing.T) *fa2ddeVerification {
	t.Helper()
	server, ctx, id := verificationHTTPFixture(t)
	backend := server.Store.(store.Backend)
	f := &fa2ddeVerification{server: server, ctx: ctx, backend: backend, counter: &fa2ddeEntryCounter{Backend: backend}, evidenceID: "fa2dde-evidence"}
	server.WorkOrders.Store = f.counter
	order, err := backend.GetWorkOrder(ctx, id)
	requireOKHTTP(t, err)
	f.order = order
	var prepared store.VerificationSnapshot
	f.post(t, "prepare_verification", workorder.VerificationPrepareRequest{RequestKey: "seed"}, &prepared)
	f.contextID = prepared.Contexts[0].ID

	contract := verification.Exercise{ID: "observe", Kind: "script", Argv: []string{"fixture"}, TimeoutSeconds: 30, RequiredAssertions: []verification.Assertion{}, RetryPolicy: "reconciliation_required",
		Operations:      []verification.Operation{{ID: "step", TargetBinding: "fixture"}},
		EvidenceOutputs: []verification.EvidenceOutput{{Type: "state_observation", SchemaVersion: 1, MinimumItems: 1}}}
	var registered, started store.VerificationReceipt
	f.post(t, "register_verification_obligation", workorder.VerificationObligationRequest{ContextID: f.contextID, ObligationID: "observe", Description: "Observe the fixture",
		Sources: []workorder.VerificationSource{{DocumentID: "req-fixture", Version: 1, SectionID: "REQ-1"}}, Contract: contract}, &registered)
	subject := core.VerificationSubject{Kind: "ordinary", ObligationID: "observe", ContractDigest: registered.Digest}
	f.post(t, "start_verification_attempt", workorder.VerificationStartRequest{ContextID: f.contextID, StartKey: "start", Subject: subject,
		EffectiveActions: []core.VerificationPermission{}, EffectivePermissions: []verification.Permission{}, SafeInputs: map[string]json.RawMessage{}, Environment: fa2ddeEnvironment(),
		Coverage: store.VerificationCoverage{ObligationIDs: []string{"observe"}, Justification: "Fixture coverage", Sources: []store.VerificationCoverageSource{{
			Source: store.VerificationCoverageReference{DocumentID: "req-fixture", Version: 1, SectionID: "REQ-1"}, Disposition: "covered", Explanation: "The fixture covers it", Subjects: []core.VerificationSubject{subject}}}}}, &started)
	run := started.ID
	f.runID = run
	content := []byte("captured fixture output")
	f.artifactID = fmt.Sprintf("%x", sha256.Sum256(content))
	first := 0
	f.post(t, "upload_verification_artifact", workorder.VerificationArtifactRequest{ContextID: f.contextID, RunID: run, UploadID: "output", Index: &first, Content: content}, nil)
	f.post(t, "upload_verification_artifact", workorder.VerificationArtifactRequest{ContextID: f.contextID, RunID: run, UploadID: "output",
		Finalize: &workorder.VerificationArtifactFinalize{Name: "output.txt", ContentType: "text/plain", SizeBytes: int64(len(content)), SHA256: f.artifactID}}, nil)
	f.post(t, "upload_verification_artifact", workorder.VerificationArtifactRequest{ContextID: f.contextID, RunID: run, UploadID: "staged", Index: &first, Content: []byte(fa2ddeStaged)}, nil)
	at := time.Now().UTC().Format(time.RFC3339Nano)
	envelope := core.VerificationEvidence{SchemaVersion: 1, ID: f.evidenceID, SubmissionKey: "captured", Type: "state_observation", CapturedAt: at,
		CapturedBy:  core.VerificationCaptureActor{Identity: "fixture", Kind: "tool", Version: "1", Attribution: "self_reported"},
		WorkspaceID: "demo", TaskID: order.TaskID, WorkOrderID: id, WorkOrderAttemptID: order.AttemptID, ContextID: f.contextID, RunID: run, Subject: subject,
		Revisions: prepared.Contexts[0].Revisions, GoverningPins: prepared.Contexts[0].GoverningPins, SafeInputs: map[string]json.RawMessage{}, Environment: fa2ddeEnvironment(),
		Artifacts: []core.VerificationArtifactReference{{ArtifactID: f.artifactID, SHA256: f.artifactID, MediaType: "text/plain"}},
		Payload:   core.JSONPayload(core.StateObservationPayload{Target: "fixture", Method: "read", CapturedAt: at, Value: core.JSONPayload("observed")})}
	f.post(t, "submit_verification_evidence", map[string]any{"context_id": f.contextID, "run_id": run, "submission_key": "captured", "evidence": []any{envelope}}, nil)
	f.post(t, "prepare_verification_operation", workorder.VerificationOperationRequest{ContextID: f.contextID, RunID: run, Action: "prepare", Key: "logical-action", StepID: "step", Target: "fixture",
		InputDigest: fmt.Sprintf("%x", sha256.Sum256([]byte("{}")))}, nil)
	// A pull request on a task with evidence makes the publication.
	requireOKHTTP(t, backend.RecordVerificationPullRequest(ctx, core.Event{TaskID: order.TaskID, JobID: id, Kind: "pull_request.opened",
		Payload: core.JSONPayload(map[string]any{"repository": "org/repo", "number": 7, "head_sha": order.HeadSHA})}))
	return f
}

func fa2ddeEnvironment() core.VerificationEnvironment {
	return core.VerificationEnvironment{Target: "fixture", OS: "unknown", Architecture: "unknown", Runtime: "unknown", Deployment: "unknown"}
}

// claimed is input with the claim, the order and the workspace.
func (f *fa2ddeVerification) claimed(t *testing.T, input any) map[string]any {
	t.Helper()
	args := map[string]any{}
	requireOKHTTP(t, json.Unmarshal(core.JSONPayload(input), &args))
	args["workspace_id"], args["work_order_id"], args["session_id"], args["client_token"] = "demo", f.order.ID, "session", "token"
	return args
}

// call serves one request on the verification route of the fixture's order
// under the demo workspace header. A GET sends args as its query and a POST
// as its body. It returns the answer and the number of service entries.
func (f *fa2ddeVerification) call(method, operation string, args map[string]any) (*httptest.ResponseRecorder, int) {
	path := "/v1/work-orders/" + f.order.ID + "/verification/" + strings.ReplaceAll(operation, "_", "-")
	raw, _ := json.Marshal(args)
	if method == http.MethodGet {
		query := url.Values{}
		for key, value := range args {
			query.Set(key, fmt.Sprint(value))
		}
		path, raw = path+"?"+query.Encode(), nil
	}
	request := httptest.NewRequest(method, path, bytes.NewReader(raw))
	params := chi.NewRouteContext()
	params.URLParams.Add("id", f.order.ID)
	params.URLParams.Add("operation", strings.ReplaceAll(operation, "_", "-"))
	request = request.WithContext(context.WithValue(f.ctx, chi.RouteCtxKey, params))
	request.Header.Set("X-Workspace-ID", "demo")
	f.counter.entries = 0
	response := httptest.NewRecorder()
	f.server.verificationOrder(response, request)
	return response, f.counter.entries
}

// post sends one accepted write and decodes its answer into result.
func (f *fa2ddeVerification) post(t *testing.T, operation string, input, result any) {
	t.Helper()
	response, _ := f.call(http.MethodPost, operation, f.claimed(t, input))
	if response.Code != http.StatusOK {
		t.Fatalf("POST %s = %d %s, want 200", operation, response.Code, response.Body)
	}
	if result != nil {
		requireOKHTTP(t, json.Unmarshal(response.Body.Bytes(), result))
	}
}

// fa2ddeRecords is everything that a verification request can change. A
// staged upload has no read of its own: its use shows in the events, and
// requireStagedUpload reads it back at the end of a test.
type fa2ddeRecords struct {
	Verification store.VerificationSnapshot
	Upload       []byte
	Task         core.Task
	Jobs         []core.Job
	Orders       []core.WorkOrder
	Artifacts    []core.Artifact
	Events       []core.Event
}

func (f *fa2ddeVerification) access() store.VerificationAccess {
	return store.VerificationAccess{TaskID: f.order.TaskID, WorkOrderID: f.order.ID, WorkOrderAttemptID: f.order.AttemptID, ClientToken: "token",
		Claim: core.WorkOrderClaimIdentity{ClaimantID: f.order.ClaimantID, SessionID: "session"}}
}

func (f *fa2ddeVerification) snapshot(t *testing.T, contextID string) store.VerificationSnapshot {
	t.Helper()
	snapshot, err := f.backend.ReadVerification(f.ctx, f.access(), contextID)
	requireOKHTTP(t, err)
	return snapshot
}

func (f *fa2ddeVerification) records(t *testing.T) fa2ddeRecords {
	t.Helper()
	records := fa2ddeRecords{Verification: f.snapshot(t, f.contextID)}
	var err error
	_, records.Upload, err = f.backend.ReadVerificationArtifact(f.ctx, f.access(), f.evidenceID, f.artifactID)
	requireOKHTTP(t, err)
	records.Task, err = f.backend.GetTask(f.ctx, f.order.TaskID)
	requireOKHTTP(t, err)
	records.Jobs, err = f.backend.ListJobs(f.ctx, f.order.TaskID)
	requireOKHTTP(t, err)
	records.Orders, err = f.backend.ListTaskWorkOrdersStored(f.ctx, f.order.TaskID)
	requireOKHTTP(t, err)
	records.Artifacts, err = f.backend.ListArtifacts(f.ctx)
	requireOKHTTP(t, err)
	records.Events, err = f.backend.ListEvents(f.ctx, f.order.TaskID)
	requireOKHTTP(t, err)
	return records
}

// requireStagedUpload finishes the staged upload. Finishing checks its size
// and digest, so it proves that no earlier request touched it.
func (f *fa2ddeVerification) requireStagedUpload(t *testing.T) {
	t.Helper()
	f.post(t, "upload_verification_artifact", workorder.VerificationArtifactRequest{ContextID: f.contextID, RunID: f.runID, UploadID: "staged",
		Finalize: &workorder.VerificationArtifactFinalize{Name: "staged.txt", ContentType: "text/plain", SizeBytes: int64(len(fa2ddeStaged)), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(fa2ddeStaged)))}}, nil)
}

var (
	fa2ddeVerificationReads  = []string{"get_verification_context", "get_evidence_schemas", "read_verification_evidence", "get_verification_publication"}
	fa2ddeVerificationWrites = []string{"prepare_verification_operation", "reconcile_verification_operation", "submit_verification", "prepare_verification", "register_verification_obligation",
		"start_verification_attempt", "report_verification_outcome", "submit_verification_evidence", "upload_verification_artifact"}
)

// TestFa2ddeMethods proves that the verification route serves GET for the
// four reads, and answers 405 to a GET on each write with nothing changed.
func TestFa2ddeMethods(t *testing.T) {
	listed := slices.Sorted(slices.Values(verificationTools))
	if want := slices.Sorted(slices.Values(slices.Concat(fa2ddeVerificationReads, fa2ddeVerificationWrites))); !slices.Equal(listed, want) {
		t.Fatalf("verification operations = %v, want the four reads and nine writes %v: name a new operation as a read or a write", listed, want)
	}

	t.Run("read", func(t *testing.T) {
		f := newFa2ddeVerification(t)
		stored := f.snapshot(t, f.contextID)
		if len(stored.Contexts) != 1 || len(stored.Attempts) != 1 || len(stored.Evidence) != 1 || len(stored.Operations) != 1 || len(stored.Publications) != 1 {
			t.Fatalf("seeded %d contexts, %d runs, %d evidence, %d operations and %d publications, want 1 of each", len(stored.Contexts), len(stored.Attempts), len(stored.Evidence), len(stored.Operations), len(stored.Publications))
		}
		for _, read := range []struct {
			name, operation string
			input           map[string]any
			want            any
		}{
			{"context", "get_verification_context", map[string]any{"context_id": f.contextID}, stored},
			{"schemas", "get_evidence_schemas", map[string]any{}, core.VerificationEvidenceSchemas()},
			{"evidence", "read_verification_evidence", map[string]any{"context_id": f.contextID, "evidence_id": f.evidenceID}, stored.Evidence[0]},
			{"publication", "get_verification_publication", map[string]any{"context_id": f.contextID}, stored.Publications},
		} {
			response, _ := f.call(http.MethodGet, read.operation, f.claimed(t, read.input))
			if response.Code != http.StatusOK {
				t.Fatalf("GET %s missing: %s = %d %s, want 200", read.name, read.operation, response.Code, response.Body)
			}
			var got, want any
			requireOKHTTP(t, json.Unmarshal(response.Body.Bytes(), &got))
			requireOKHTTP(t, json.Unmarshal(core.JSONPayload(read.want), &want))
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("GET %s = %v, want the stored %v", read.operation, got, want)
			}
		}
	})

	t.Run("write", func(t *testing.T) {
		f := newFa2ddeVerification(t)
		for _, operation := range fa2ddeVerificationWrites {
			input := map[string]any{}
			requireOKHTTP(t, json.Unmarshal(core.JSONPayload(workorder.VerificationRequestType(operation)), &input))
			if operation == "prepare_verification" {
				input["request_key"] = "after-get"
			} else {
				input["context_id"] = f.contextID
			}
			args := f.claimed(t, input)
			before := f.records(t)
			response, entries := f.call(http.MethodGet, operation, args)
			if response.Code != http.StatusMethodNotAllowed {
				t.Fatalf("GET write not 405: %s = %d %s", operation, response.Code, response.Body)
			}
			after := f.records(t)
			if !reflect.DeepEqual(after.Events, before.Events) {
				t.Fatalf("GET changed stored events: %s left %d events, want %d", operation, len(after.Events), len(before.Events))
			}
			if !reflect.DeepEqual(after, before) || entries != 0 {
				t.Fatalf("GET %s changed the store or entered the service: changed=%t entries=%d", operation, !reflect.DeepEqual(after, before), entries)
			}
			// The same operation by POST enters the service, so the 405 came
			// from the method alone.
			response, entries = f.call(http.MethodPost, operation, args)
			if response.Code == http.StatusMethodNotAllowed || entries == 0 {
				t.Fatalf("POST %s = %d with %d service entries, want at least one entry", operation, response.Code, entries)
			}
			if operation == "prepare_verification" {
				f.requireFreshContext(t, response, before)
			}
		}
		f.requireStagedUpload(t)
	})
}

// requireFreshContext checks that an accepted prepare stored a new context.
func (f *fa2ddeVerification) requireFreshContext(t *testing.T, response *httptest.ResponseRecorder, before fa2ddeRecords) {
	t.Helper()
	var prepared store.VerificationSnapshot
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &prepared) != nil || len(prepared.Contexts) != 1 {
		t.Fatalf("POST prepare_verification = %d %s, want 200 with one context", response.Code, response.Body)
	}
	id := prepared.Contexts[0].ID
	if stored := f.snapshot(t, id); id == f.contextID || len(stored.Contexts) != 1 || stored.Contexts[0].ID != id {
		t.Fatalf("POST prepare_verification stored %+v, want a new context", stored.Contexts)
	}
	if after := f.records(t); len(after.Events) <= len(before.Events) {
		t.Fatalf("POST prepare_verification left %d events, want more than %d", len(after.Events), len(before.Events))
	}
}

// TestFa2ddeIDs proves that the verification route refuses an order ID or a
// workspace ID that differs from the path or the workspace header. No header
// names an order, so none is sent.
func TestFa2ddeIDs(t *testing.T) {
	const refused = "verification access refused\n"
	for _, tc := range []struct{ name, method, operation, what, field string }{
		{"getOrder", http.MethodGet, "get_verification_context", "GET order", "work_order_id"},
		{"postOrder", http.MethodPost, "prepare_verification", "POST order", "work_order_id"},
		{"getWorkspace", http.MethodGet, "get_verification_context", "GET workspace", "workspace_id"},
		{"postWorkspace", http.MethodPost, "prepare_verification", "POST workspace", "workspace_id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFa2ddeVerification(t)
			input := map[string]any{"context_id": f.contextID}
			if tc.method == http.MethodPost {
				input = map[string]any{"request_key": "after-mismatch"}
			}
			args := f.claimed(t, input)
			mismatched := maps.Clone(args)
			mismatched[tc.field] = "another-id"
			before := f.records(t)
			response, entries := f.call(tc.method, tc.operation, mismatched)
			if response.Code != http.StatusNotFound || entries != 0 {
				t.Fatalf("%s mismatch escaped exact refusal: %s %s = %d with %d service entries, want 404 with 0", tc.what, tc.method, tc.operation, response.Code, entries)
			}
			if body := response.Body.String(); body != refused {
				t.Fatalf("refusal disclosed unexpected bytes: %s %s = %q, want %q", tc.method, tc.operation, body, refused)
			}
			if after := f.records(t); !reflect.DeepEqual(after, before) {
				t.Fatalf("ID refusal changed store: %s %s left %d events, want %d", tc.method, tc.operation, len(after.Events), len(before.Events))
			}

			response, entries = f.call(tc.method, tc.operation, args)
			if response.Code != http.StatusOK || entries == 0 {
				t.Fatalf("matching %s %s = %d with %d service entries, want 200 with at least one", tc.method, tc.operation, response.Code, entries)
			}
			if tc.method == http.MethodPost {
				f.requireFreshContext(t, response, before)
			} else {
				var read store.VerificationSnapshot
				requireOKHTTP(t, json.Unmarshal(response.Body.Bytes(), &read))
				if len(read.Contexts) != 1 || read.Contexts[0].ID != f.contextID {
					t.Fatalf("matching GET read contexts %+v, want %s", read.Contexts, f.contextID)
				}
			}
			f.requireStagedUpload(t)
		})
	}
}

// TestFa2ddeTemplate proves who reads the pull request template: no one
// without claim_work, no session but the claim's own, and the claim's session
// with every field (req-accounts-and-membership REQ-4).
func TestFa2ddeTemplate(t *testing.T) {
	f := newFa2ddeDelivery(t, core.StageImplement)
	read := func(name, workspace, session string) *httptest.ResponseRecorder {
		query := url.Values{"workspace_id": {workspace}, "session_id": {session}}
		return riskRequest(f.handler, http.MethodGet, "pat-"+name, "/v1/work-orders/"+f.orderID+"/pull-request-template?"+query.Encode(), "")
	}
	requireHeld := func(t *testing.T) workorder.PullRequestTemplate {
		t.Helper()
		response := read("executor", "alpha", fa2ddeSession)
		if response.Code != http.StatusOK {
			t.Fatalf("the claim's own session = %d %s, want 200", response.Code, response.Body)
		}
		var template workorder.PullRequestTemplate
		requireOKHTTP(t, json.Unmarshal(response.Body.Bytes(), &template))
		return template
	}

	t.Run("hidden", func(t *testing.T) {
		unknown := read("executor", "absent", fa2ddeSession)
		if unknown.Code != http.StatusNotFound || unknown.Body.String() != canonicalWorkspaceNotFoundBody() || unknown.Header().Get(refusalErrorCodeHeader) != workspaceNotFoundCode {
			t.Fatalf("an unknown workspace = %d %q code %q, want the workspace 404", unknown.Code, unknown.Body, unknown.Header().Get(refusalErrorCodeHeader))
		}
		for _, name := range []string{"viewer", "outsider"} {
			got := read(name, "alpha", fa2ddeSession)
			if got.Code != unknown.Code || got.Body.String() != unknown.Body.String() || got.Header().Get(refusalErrorCodeHeader) != unknown.Header().Get(refusalErrorCodeHeader) {
				t.Fatalf("%s differs from unknown workspace: %d %q code %q, want %d %q code %q", name, got.Code, got.Body, got.Header().Get(refusalErrorCodeHeader),
					unknown.Code, unknown.Body, unknown.Header().Get(refusalErrorCodeHeader))
			}
		}
		requireHeld(t)
	})

	t.Run("claim", func(t *testing.T) {
		for _, caller := range []struct{ name, session string }{{"executor", "another-session"}, {"second", fa2ddeSession}} {
			if got := read(caller.name, "alpha", caller.session); got.Code != http.StatusConflict {
				t.Fatalf("other session did not get 409: %s with %q = %d %s", caller.name, caller.session, got.Code, got.Body)
			}
		}
		requireHeld(t)
	})

	t.Run("held", func(t *testing.T) {
		template := requireHeld(t)
		for _, field := range []struct{ name, got, want string }{
			{"task", template.TaskID, f.task.ID},
			{"repository", template.Repository, "acme/app"},
			{"repository URL", template.RepositoryURL, "https://github.com/acme/app.git"},
			{"branch", template.Branch, f.task.Branch},
			{"base", template.Base, "main"},
			{"title", template.Title, f.task.Title},
		} {
			if field.got != field.want {
				t.Fatalf("template %s mismatch: %q, want %q", field.name, field.got, field.want)
			}
		}
		for _, marker := range []string{"<!-- conveyor:task-link -->", "Conveyor task [`" + f.task.ID + "`](https://conveyor.example/w/alpha/tasks/" + f.task.ID + ")"} {
			if !strings.Contains(template.Body, marker) {
				t.Fatalf("template body %q lacks %q", template.Body, marker)
			}
		}
		// The task source means nothing to a person who reads the pull request.
		if strings.Contains(template.Body, "Source:") {
			t.Fatalf("template body %q names the task source", template.Body)
		}
	})
}

// TestFa2ddeTier proves that create_task, submit_plan and submit_for_review
// take no tier, by argument or by plan text: only a rating sets one
// (req-risk-based-review REQ-2 and REQ-4).
func TestFa2ddeTier(t *testing.T) {
	// raise shows that the reads below see a tier once a person sets it.
	raise := func(t *testing.T, f *fa2ddeDelivery, taskID string) {
		t.Helper()
		if response := postRiskTier(f.handler, "pat-operator", taskID, `{"tier":"medium","reason":"A person raised it."}`); response.Code != http.StatusOK {
			t.Fatalf("raise = %d %s, want 200", response.Code, response.Body)
		}
		if ratings, tier := f.tier(t, taskID); tier != riskpolicy.TierMedium || len(ratings) == 0 {
			t.Fatalf("tier after a person's raise = %q with %d ratings, want medium", tier, len(ratings))
		}
	}

	t.Run("schema", func(t *testing.T) {
		f := newFa2ddeDelivery(t, core.StageImplement)
		response := riskRequest(f.handler, http.MethodPost, "pat-executor", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
		var listed struct {
			Result struct {
				Tools []struct {
					Name        string `json:"name"`
					InputSchema struct {
						Properties           map[string]any `json:"properties"`
						AdditionalProperties any            `json:"additionalProperties"`
					} `json:"inputSchema"`
				} `json:"tools"`
			} `json:"result"`
		}
		requireOKHTTP(t, json.Unmarshal(response.Body.Bytes(), &listed))
		found := map[string]bool{}
		for _, tool := range listed.Result.Tools {
			_, advertised := tool.InputSchema.Properties["tier"]
			switch tool.Name {
			case "create_task", "submit_plan", "submit_for_review":
				if advertised {
					t.Fatalf("tool advertises tier: %s", tool.Name)
				}
				if tool.InputSchema.AdditionalProperties != false {
					t.Fatalf("tool schema not closed: %s additionalProperties = %v, want false", tool.Name, tool.InputSchema.AdditionalProperties)
				}
			case "submit_risk_rating":
				if !advertised {
					t.Fatal("submit_risk_rating advertises no tier, so this check cannot see one")
				}
			default:
				continue
			}
			found[tool.Name] = true
		}
		if len(found) != 4 {
			t.Fatalf("tools/list names %v, want create_task, submit_plan, submit_for_review and submit_risk_rating", found)
		}
	})

	// Each case below runs a control with no tier argument and a second call
	// that sends one, each on its own fixture.
	t.Run("create", func(t *testing.T) {
		create := func(extra map[string]any) (*fa2ddeDelivery, string) {
			t.Helper()
			f := newFa2ddeDelivery(t, core.StageImplement)
			args := map[string]any{"workspace_id": "alpha", "repo": "app", "title": "A new task", "body": "Add the thing.", "idempotency_key": "fa2dde-create"}
			maps.Copy(args, extra)
			answer, isError := mcpToolCall(t, f.handler, "pat-operator", "create_task", args)
			if isError {
				t.Fatalf("create_task did not ignore tier: %v refused: %s", extra, answer)
			}
			var created struct {
				Task    core.Task `json:"task"`
				Created bool      `json:"created"`
			}
			requireOKHTTP(t, json.Unmarshal([]byte(answer), &created))
			if !created.Created || created.Task.ID == "" {
				t.Fatalf("create_task = %s, want a new task", answer)
			}
			return f, created.Task.ID
		}
		control, controlID := create(nil)
		f, id := create(map[string]any{"tier": "high"})
		wantRatings, wantTier := control.tier(t, controlID)
		if ratings, tier := f.tier(t, id); !reflect.DeepEqual(ratings, wantRatings) || tier != wantTier || tier != "" {
			t.Fatalf("create_task did not ignore tier: ratings %+v and tier %q, want %+v and none", ratings, tier, wantRatings)
		}
		raise(t, f, id)
	})

	t.Run("plan", func(t *testing.T) {
		submit := func(extra map[string]any) *fa2ddeDelivery {
			t.Helper()
			f := newFa2ddeDelivery(t, core.StageSpec)
			args := f.claimed(map[string]any{"markdown": fa2ddePlan, "decomposition": []any{}})
			maps.Copy(args, extra)
			if answer, isError := mcpToolCall(t, f.handler, "pat-executor", "submit_plan", args); isError {
				t.Fatalf("submit_plan did not ignore tier: %v refused: %s", extra, answer)
			}
			if plan, stored, err := f.st.GetLatestSpecVersion(f.ctx, f.task.ID); err != nil || !stored || plan.Content != fa2ddePlan {
				t.Fatalf("stored plan = %q stored=%t err=%v, want the submitted plan", plan.Content, stored, err)
			}
			return f
		}
		control, f := submit(nil), submit(map[string]any{"tier": "high"})
		wantRatings, wantTier := control.tier(t, control.task.ID)
		if ratings, tier := f.tier(t, f.task.ID); !reflect.DeepEqual(ratings, wantRatings) || tier != wantTier || tier != "" {
			t.Fatalf("submit_plan did not ignore tier: ratings %+v and tier %q, want %+v and none", ratings, tier, wantRatings)
		}
		raise(t, f, f.task.ID)
	})

	t.Run("review", func(t *testing.T) {
		submit := func(extra map[string]any) *fa2ddeDelivery {
			t.Helper()
			f := newFa2ddeDelivery(t, core.StageImplement)
			args := f.claimed(map[string]any{"head_sha": fa2ddeHead})
			maps.Copy(args, extra)
			if answer, isError := mcpToolCall(t, f.handler, "pat-executor", "submit_for_review", args); isError {
				t.Fatalf("submit_for_review did not ignore tier: %v refused: %s", extra, answer)
			}
			if order, err := f.st.GetWorkOrder(f.ctx, f.orderID); err != nil || order.State != core.WorkOrderSubmitted {
				t.Fatalf("order after submission = %s err=%v, want submitted", order.State, err)
			}
			return f
		}
		control, f := submit(nil), submit(map[string]any{"tier": "high"})
		// The changed workflow file sets a path rating of its own.
		wantRatings, wantTier := control.tier(t, control.task.ID)
		if len(wantRatings) != 1 || wantRatings[0].Source != core.RiskSourcePathRule || wantTier != riskpolicy.TierMedium {
			t.Fatalf("control ratings %+v and tier %q, want one path rating of medium", wantRatings, wantTier)
		}
		if ratings, tier := f.tier(t, f.task.ID); !reflect.DeepEqual(ratings, wantRatings) || tier != wantTier {
			t.Fatalf("submit_for_review did not ignore tier: ratings %+v and tier %q, want %+v and %q", ratings, tier, wantRatings, wantTier)
		}
	})

	t.Run("rating", func(t *testing.T) {
		f := newFa2ddeDelivery(t, core.StageSpec)
		markdown := strings.Replace(fa2ddePlan, "- Drift.", "- Drift.\n\nTier: high", 1)
		var submitted struct {
			RiskOrder string `json:"risk_work_order_id"`
		}
		requireOKHTTP(t, json.Unmarshal([]byte(mcpToolText(t, f.handler, "pat-executor", "submit_plan", f.claimed(map[string]any{"markdown": markdown, "decomposition": []any{}}))), &submitted))
		if plan, stored, err := f.st.GetLatestSpecVersion(f.ctx, f.task.ID); err != nil || !stored || !strings.Contains(plan.Content, "\nTier: high\n") {
			t.Fatalf("stored plan = %q stored=%t err=%v, want the line Tier: high kept as text", plan.Content, stored, err)
		}
		if ratings, tier := f.tier(t, f.task.ID); len(ratings) != 0 || tier != "" {
			t.Fatalf("plan text set ratings %+v and tier %q, want none", ratings, tier)
		}
		f.claim(t, "second", submitted.RiskOrder, "risk-session")
		mcpToolText(t, f.handler, "pat-second", "submit_risk_rating", map[string]any{"workspace_id": "alpha", "work_order_id": submitted.RiskOrder, "session_id": "risk-session", "tier": "medium", "reason": "Rated from the plan."})
		if ratings, tier := f.tier(t, f.task.ID); len(ratings) != 1 || ratings[0].Source != core.RiskSourceRiskAgent || ratings[0].Tier != riskpolicy.TierMedium || !ratings[0].PlanPending || tier != "" {
			t.Fatalf("rated or approved tier differs from independent rating: before approval ratings %+v and tier %q, want one pending medium and none counted", ratings, tier)
		}
		f.approvePlan(t)
		if ratings, tier := f.tier(t, f.task.ID); len(ratings) != 1 || ratings[0].PlanPending || tier != riskpolicy.TierMedium {
			t.Fatalf("rated or approved tier differs from independent rating: after approval ratings %+v and tier %q, want medium", ratings, tier)
		}
	})
}

// approvePlan records a person's approval through the dispatcher's gate path.
func (f *fa2ddeDelivery) approvePlan(t *testing.T) {
	t.Helper()
	task, err := f.st.GetTask(f.ctx, f.task.ID)
	requireOKHTTP(t, err)
	latest, _, err := f.st.GetLatestJob(f.ctx, f.task.ID)
	requireOKHTTP(t, err)
	approval := core.Intervention{TaskID: f.task.ID, JobID: latest.ID, Action: core.InterventionApprove, ReasonCode: "plan-approved"}
	requireOKHTTP(t, f.dispatcher.HandleIntervention(f.ctx, task, latest, approval))
	requireOKHTTP(t, f.st.CreateIntervention(f.ctx, approval))
}

// TestFa2ddePacing proves that the two Forum create tools meet the same post
// bound as the REST routes. The bound counts posts and not time, so one full
// claim is enough (req-forum REQ-5).
func TestFa2ddePacing(t *testing.T) {
	const session = "pacing-session"
	type attempt struct {
		status  int
		isError bool
		code    string
	}
	// full returns a harness whose executor claim has made its three posts,
	// one of them over MCP by tool, and the attempts that follow.
	full := func(t *testing.T, tool string) (rest, mcp func(kind string) attempt) {
		t.Helper()
		h := newForumHarness(t)
		token := h.tokens[core.WorkspaceRoleExecutor]
		order := h.claim(h.users[core.WorkspaceRoleExecutor], "", session)
		threadID := h.thread(token, "Pacing", "Body")["id"].(string)
		args := func(kind string, overMCP bool) map[string]any {
			fields := map[string]any{"body": "claimed", "work_order_id": order.ID, "session_id": session}
			if kind == "thread" {
				fields["subforum_id"], fields["title"] = "default-general", "Claimed"
			} else if overMCP {
				fields["thread_id"] = threadID
			}
			if overMCP {
				fields["workspace_id"] = "alpha"
			}
			return fields
		}
		tools := map[string]string{"thread": mcpForumCreateThread, "comment": mcpForumCreateComment}
		paths := map[string]string{"thread": forumBase + "/threads", "comment": forumBase + "/threads/" + threadID + "/comments"}
		for _, kind := range []string{"thread", "comment"} {
			payload, _ := json.Marshal(args(kind, false))
			h.want(http.StatusCreated, token, http.MethodPost, paths[kind], string(payload))
		}
		h.mcpOK(token, tools[tool], args(tool, true))
		posts, events := h.committedPosts(), h.forumEvents("alpha")
		attributed := 0
		for _, event := range events {
			var audit store.ForumEventAudit
			requireOKHTTP(t, json.Unmarshal(event.Payload, &audit))
			if audit.OriginWorkOrderID == order.ID {
				attributed++
			}
		}
		if attributed != 3 {
			t.Fatalf("%d posts name the claim's order, want 3", attributed)
		}
		requireNothingPosted := func(what string) {
			t.Helper()
			if after := h.committedPosts(); len(after) != len(posts) || !reflect.DeepEqual(h.forumEvents("alpha"), events) {
				t.Fatalf("%s left %d posts and %d events, want %d and %d", what, len(after), len(h.forumEvents("alpha")), len(posts), len(events))
			}
		}
		rest = func(kind string) attempt {
			t.Helper()
			payload, _ := json.Marshal(args(kind, false))
			response := h.do(token, http.MethodPost, paths[kind], string(payload))
			var body map[string]any
			requireOKHTTP(t, json.Unmarshal(response.Body.Bytes(), &body))
			code, _ := body["error"].(string)
			if response.Code == http.StatusTooManyRequests {
				requireNothingPosted("a refused REST " + kind)
			}
			return attempt{response.Code, response.Code != http.StatusCreated, code}
		}
		mcp = func(kind string) attempt {
			t.Helper()
			answer := h.mcpCall(token, tools[kind], args(kind, true))
			code, _, _ := strings.Cut(answer.text, ":")
			if answer.isError {
				requireNothingPosted("a refused MCP " + kind)
			}
			return attempt{answer.status, answer.isError, code}
		}
		return rest, mcp
	}
	requireREST := func(t *testing.T, kind string, got attempt) {
		t.Helper()
		if want := (attempt{http.StatusTooManyRequests, true, "claim_post_limit_reached"}); got != want {
			t.Fatalf("fourth REST %s = %+v, want %+v", kind, got, want)
		}
	}

	// The third post comes from the other tool, so the tool under test makes
	// only the fourth.
	for kind, other := range map[string]string{"thread": "comment", "comment": "thread"} {
		t.Run(kind, func(t *testing.T) {
			rest, mcp := full(t, other)
			requireREST(t, kind, rest(kind))
			if got := mcp(kind); !got.isError {
				t.Fatalf("fourth MCP %s escaped REST limit: %+v, want the refusal that REST gives", kind, got)
			}
		})
	}

	t.Run("both", func(t *testing.T) {
		rest, mcp := full(t, "comment")
		for _, kind := range []string{"thread", "comment"} {
			want := rest(kind)
			requireREST(t, kind, want)
			if got := mcp(kind); got.code != want.code {
				t.Fatalf("MCP code differs from REST 429 claim_post_limit_reached: %s = %q, want %q", kind, got.code, want.code)
			}
		}
	})
}
